package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// MediaGateReleaseBindingName is the CDP Runtime.addBinding function invoked by the injected
	// cloud media gate on the first trusted user gesture inside a gated tab.
	MediaGateReleaseBindingName = "__angeMediaGateRelease"

	defaultMediaGateSetupTimeout  = 2500 * time.Millisecond
	defaultMediaGateDisarmTimeout = 1500 * time.Millisecond
	defaultMediaGateSubframeLimit = 450 * time.Millisecond
)

// TabMediaGateController is an optional capability on Inspector / TabController implementations
// that installs and revokes the pre-interaction media autoplay gate on cloud browser tabs.
type TabMediaGateController interface {
	ArmTabMediaGate(ctx context.Context, tabID string, onReleased func(tabID string)) error
	DisarmTabMediaGate(ctx context.Context, tabID string) error
}

type gateRPCResp struct {
	result json.RawMessage
	err    error
}

type cdpProtocolError struct {
	Method  string
	Code    int
	Message string
}

func (e *cdpProtocolError) Error() string {
	return fmt.Sprintf("cdp %s error (%d): %s", e.Method, e.Code, e.Message)
}

type gateEvent struct {
	sessionID string
	method    string
	params    json.RawMessage
}

type tabMediaGateSession struct {
	client     *Client
	tabID      string
	token      string
	gateJS     string
	ws         *wsConn
	onReleased func(tabID string)

	nextID    atomic.Int64
	pendingMu sync.Mutex
	pending   map[int]chan gateRPCResp
	closedErr error

	scriptMu       sync.Mutex
	mainScriptID   string
	oopifScriptIDs map[string]string // sessionID -> Page.ScriptIdentifier
	armedOOPiFs    map[string]bool

	events chan gateEvent
	done   chan struct{}

	releaseOnce sync.Once
	disarmOnce  sync.Once
	closeOnce   sync.Once
}

func (gs *tabMediaGateSession) closeSocket(cause error) {
	gs.closeOnce.Do(func() {
		if cause == nil {
			cause = errors.New("media gate session closed")
		}
		_ = gs.ws.writeFrame(0x8, nil)
		_ = gs.ws.Close()

		gs.pendingMu.Lock()
		gs.closedErr = cause
		for id, ch := range gs.pending {
			ch <- gateRPCResp{err: cause}
			delete(gs.pending, id)
		}
		gs.pendingMu.Unlock()

		close(gs.done)
		if gs.client != nil {
			gs.client.removeGateIfMatch(gs.tabID, gs)
		}
	})
}

func (gs *tabMediaGateSession) startLoops(initialSeq int64) {
	gs.nextID.Store(initialSeq)
	go gs.readLoop()
	go gs.eventLoop()
}

func (gs *tabMediaGateSession) readLoop() {
	for {
		msg, err := gs.ws.readTextMessage()
		if err != nil {
			gs.closeSocket(err)
			return
		}
		var env rpcEnvelope
		if err := json.Unmarshal(msg, &env); err != nil {
			continue
		}
		if env.ID == 0 && env.Method != "" {
			select {
			case gs.events <- gateEvent{
				sessionID: env.SessionID,
				method:    env.Method,
				params:    env.Params,
			}:
			case <-gs.done:
				return
			default:
			}
			continue
		}
		if env.ID != 0 {
			var resp gateRPCResp
			if env.Error != nil {
				resp.err = fmt.Errorf("cdp %d: %s", env.Error.Code, env.Error.Message)
			} else {
				resp.result = env.Result
			}
			gs.pendingMu.Lock()
			ch, ok := gs.pending[env.ID]
			if ok {
				delete(gs.pending, env.ID)
			}
			gs.pendingMu.Unlock()
			if ok {
				ch <- resp
			}
		}
	}
}

func isMediaGateRelease(params json.RawMessage, token string) bool {
	var event struct {
		Name    string `json:"name"`
		Payload string `json:"payload"`
	}
	return json.Unmarshal(params, &event) == nil && event.Name == MediaGateReleaseBindingName &&
		token != "" && event.Payload == token
}

func (gs *tabMediaGateSession) eventLoop() {
	for {
		select {
		case <-gs.done:
			return
		case ev := <-gs.events:
			switch ev.method {
			case "Runtime.bindingCalled":
				if isMediaGateRelease(ev.params, gs.token) {
					gs.handleTrustedRelease()
					return
				}

			case "Target.attachedToTarget":
				var payload struct {
					SessionID  string `json:"sessionId"`
					TargetInfo struct {
						Type string `json:"type"`
					} `json:"targetInfo"`
				}
				if json.Unmarshal(ev.params, &payload) == nil && payload.SessionID != "" && payload.TargetInfo.Type == "iframe" {
					go gs.armAttachedOOPiFAsync(payload.SessionID)
				}

			case "Target.detachedFromTarget":
				var payload struct {
					SessionID string `json:"sessionId"`
				}
				if json.Unmarshal(ev.params, &payload) == nil && payload.SessionID != "" {
					gs.scriptMu.Lock()
					delete(gs.oopifScriptIDs, payload.SessionID)
					delete(gs.armedOOPiFs, payload.SessionID)
					gs.scriptMu.Unlock()
				}

			case "Inspector.targetDestroyed":
				gs.closeSocket(errors.New("page target destroyed"))
				return
			}
		}
	}
}

func (gs *tabMediaGateSession) callAsyncRPC(ctx context.Context, sessionID, method string, params any, resultDst any) error {
	id := int(gs.nextID.Add(1))
	ch := make(chan gateRPCResp, 1)

	gs.pendingMu.Lock()
	if gs.closedErr != nil {
		err := gs.closedErr
		gs.pendingMu.Unlock()
		return err
	}
	gs.pending[id] = ch
	gs.pendingMu.Unlock()

	raw, err := json.Marshal(rpcRequest{
		ID:        id,
		Method:    method,
		Params:    params,
		SessionID: sessionID,
	})
	if err != nil {
		gs.pendingMu.Lock()
		delete(gs.pending, id)
		gs.pendingMu.Unlock()
		return err
	}
	if err := gs.ws.writeFrameContext(ctx, 0x1, raw); err != nil {
		gs.pendingMu.Lock()
		delete(gs.pending, id)
		gs.pendingMu.Unlock()
		if ctx.Err() == nil {
			gs.closeSocket(err)
		}
		return err
	}

	select {
	case resp := <-ch:
		if resp.err != nil {
			return fmt.Errorf("cdp %s error: %w", method, resp.err)
		}
		if resultDst != nil && len(resp.result) > 0 {
			if err := json.Unmarshal(resp.result, resultDst); err != nil {
				return fmt.Errorf("cdp %s decode: %w", method, err)
			}
		}
		return nil
	case <-gs.done:
		return errors.New("media gate session closed during rpc")
	case <-ctx.Done():
		gs.pendingMu.Lock()
		delete(gs.pending, id)
		gs.pendingMu.Unlock()
		return ctx.Err()
	}
}

func (gs *tabMediaGateSession) armAttachedOOPiFAsync(sessionID string) {
	if sessionID == "" {
		return
	}
	gs.scriptMu.Lock()
	if gs.armedOOPiFs == nil {
		gs.armedOOPiFs = make(map[string]bool)
	}
	if gs.armedOOPiFs[sessionID] || len(gs.armedOOPiFs) >= maxSubframesForMediaTraversal*2 {
		gs.scriptMu.Unlock()
		return
	}
	gs.armedOOPiFs[sessionID] = true
	gs.scriptMu.Unlock()

	opCtx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()

	_ = gs.callAsyncRPC(opCtx, sessionID, "Page.enable", nil, nil)
	_ = gs.callAsyncRPC(opCtx, sessionID, "Runtime.addBinding", map[string]any{
		"name": MediaGateReleaseBindingName,
	}, nil)
	var addRes struct {
		Identifier string `json:"identifier"`
	}
	if err := gs.callAsyncRPC(opCtx, sessionID, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": gs.gateJS,
	}, &addRes); err == nil && addRes.Identifier != "" {
		gs.scriptMu.Lock()
		if len(gs.oopifScriptIDs) < maxSubframesForMediaTraversal*2 {
			gs.oopifScriptIDs[sessionID] = addRes.Identifier
		}
		gs.scriptMu.Unlock()
	}
	_ = gs.callAsyncRPC(opCtx, sessionID, "Runtime.evaluate", map[string]any{
		"expression":    gs.gateJS,
		"returnByValue": true,
	}, nil)
}

func (gs *tabMediaGateSession) disarm(ctx context.Context) {
	gs.disarmOnce.Do(func() {
		dCtx, cancel := context.WithTimeout(ctx, defaultMediaGateDisarmTimeout)
		defer cancel()

		gs.scriptMu.Lock()
		mainID := gs.mainScriptID
		gs.mainScriptID = ""
		oopifs := make(map[string]string, len(gs.oopifScriptIDs))
		for sid, ident := range gs.oopifScriptIDs {
			oopifs[sid] = ident
		}
		gs.oopifScriptIDs = make(map[string]string)
		gs.scriptMu.Unlock()

		disarmJS := BuildTabMediaGateDisarmJS()
		if mainID != "" {
			_ = gs.callAsyncRPC(dCtx, "", "Page.removeScriptToEvaluateOnNewDocument", map[string]any{
				"identifier": mainID,
			}, nil)
		}
		_ = gs.callAsyncRPC(dCtx, "", "Runtime.evaluate", map[string]any{
			"expression":    disarmJS,
			"returnByValue": true,
		}, nil)

		for sid, ident := range oopifs {
			if ident != "" {
				_ = gs.callAsyncRPC(dCtx, sid, "Page.removeScriptToEvaluateOnNewDocument", map[string]any{
					"identifier": ident,
				}, nil)
			}
			_ = gs.callAsyncRPC(dCtx, sid, "Runtime.evaluate", map[string]any{
				"expression":    disarmJS,
				"returnByValue": true,
			}, nil)
		}

		gs.closeSocket(errors.New("media gate disarmed"))
	})
}

func (gs *tabMediaGateSession) handleTrustedRelease() {
	gs.releaseOnce.Do(func() {
		gs.disarm(context.Background())
		if gs.onReleased != nil {
			go gs.onReleased(gs.tabID)
		}
	})
}

func (c *Client) removeGateIfMatch(tabID string, gs *tabMediaGateSession) {
	c.gatesMu.Lock()
	if c.gates != nil && c.gates[tabID] == gs {
		delete(c.gates, tabID)
	}
	c.gatesMu.Unlock()
}

func (c *Client) closeAllMediaGates() {
	c.gatesMu.Lock()
	if len(c.gates) == 0 {
		c.gatesMu.Unlock()
		return
	}
	list := make([]*tabMediaGateSession, 0, len(c.gates))
	for id, gs := range c.gates {
		list = append(list, gs)
		delete(c.gates, id)
	}
	c.gatesMu.Unlock()

	for _, gs := range list {
		gs.closeSocket(errors.New("cdp client closing"))
	}
}

// ArmTabMediaGate registers the pre-interaction media gate via Page.addScriptToEvaluateOnNewDocument
// and immediately applies it to the current document across the main frame, in-process child frames,
// and cross-process OOPiFs. When the user performs the first trusted interaction inside the tab,
// the gate restores native playback, removes the new-document script, and invokes onReleased(tabID).
func (c *Client) ArmTabMediaGate(ctx context.Context, tabID string, onReleased func(tabID string)) error {
	if !isValidTabID(tabID) {
		return errors.New("invalid tab id")
	}

	// Cleanly supersede any prior gate session on the same tab (e.g. F5 refresh re-mount).
	_ = c.DisarmTabMediaGate(ctx, tabID)

	opCtx, cancel := context.WithTimeout(ctx, defaultMediaGateSetupTimeout)
	defer cancel()

	wsURL, err := c.pageWSURL(opCtx, tabID)
	if err != nil {
		return err
	}
	ws, err := c.dialCDPWS(opCtx, wsURL)
	if err != nil {
		return err
	}

	seq := c.gateSeq.Add(1)
	token := fmt.Sprintf("mg_%d", seq)
	gateJS := BuildTabMediaGateJS(token)

	rpcID := 0
	nextID := func() int {
		rpcID++
		return rpcID
	}

	var releasedDuringSetup bool
	defaultContextByFrame := make(map[string]int)
	var attachedOOPiFs []string

	observeSetupEvent := func(sessionID, method string, params json.RawMessage) {
		switch method {
		case "Runtime.bindingCalled":
			if isMediaGateRelease(params, token) {
				releasedDuringSetup = true
			}
		case "Runtime.executionContextCreated":
			if sessionID != "" {
				return
			}
			var ev struct {
				Context struct {
					ID      int `json:"id"`
					AuxData struct {
						IsDefault bool   `json:"isDefault"`
						FrameID   string `json:"frameId"`
					} `json:"auxData"`
				} `json:"context"`
			}
			if json.Unmarshal(params, &ev) == nil && ev.Context.ID > 0 && ev.Context.AuxData.IsDefault && ev.Context.AuxData.FrameID != "" {
				defaultContextByFrame[ev.Context.AuxData.FrameID] = ev.Context.ID
			}
		case "Target.attachedToTarget":
			var ev struct {
				SessionID  string `json:"sessionId"`
				TargetInfo struct {
					Type string `json:"type"`
				} `json:"targetInfo"`
			}
			if json.Unmarshal(params, &ev) == nil && ev.SessionID != "" && ev.TargetInfo.Type == "iframe" {
				if len(attachedOOPiFs) < maxSubframesForMediaTraversal {
					attachedOOPiFs = append(attachedOOPiFs, ev.SessionID)
				}
			}
		}
	}

	callSetupRPC := func(sessionID, method string, params any, dst any) error {
		id := nextID()
		raw, mErr := json.Marshal(rpcRequest{
			ID:        id,
			Method:    method,
			Params:    params,
			SessionID: sessionID,
		})
		if mErr != nil {
			return mErr
		}
		if wErr := ws.writeFrame(0x1, raw); wErr != nil {
			return wErr
		}
		for {
			msg, rErr := ws.readTextMessage()
			if rErr != nil {
				return rErr
			}
			var env rpcEnvelope
			if json.Unmarshal(msg, &env) != nil {
				continue
			}
			if env.ID == 0 && env.Method != "" {
				observeSetupEvent(env.SessionID, env.Method, env.Params)
				continue
			}
			if env.ID != id {
				continue
			}
			if env.Error != nil {
				return &cdpProtocolError{
					Method:  method,
					Code:    env.Error.Code,
					Message: env.Error.Message,
				}
			}
			if dst != nil && len(env.Result) > 0 {
				if uErr := json.Unmarshal(env.Result, dst); uErr != nil {
					return uErr
				}
			}
			return nil
		}
	}

	abortWS := func() {
		_ = ws.writeFrame(0x8, nil)
		_ = ws.Close()
	}

	_ = callSetupRPC("", "Page.enable", nil, nil)
	_ = callSetupRPC("", "Runtime.enable", nil, nil)
	_ = callSetupRPC("", "Runtime.addBinding", map[string]any{
		"name": MediaGateReleaseBindingName,
	}, nil)

	var addScriptRes struct {
		Identifier string `json:"identifier"`
	}
	if err := callSetupRPC("", "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": gateJS,
	}, &addScriptRes); err != nil {
		abortWS()
		return err
	}

	// Tolerate transient Runtime.evaluate CDP protocol errors on freshly spawned /blank renderers
	// once Page.addScriptToEvaluateOnNewDocument is registered; only abort if the underlying WS broke.
	var cdpProtoErr *cdpProtocolError
	if err := callSetupRPC("", "Runtime.evaluate", map[string]any{
		"expression":    gateJS,
		"returnByValue": true,
	}, nil); err != nil && !errors.As(err, &cdpProtoErr) {
		abortWS()
		return err
	}

	// Immediately clear read/write deadline on the persistent WS before starting watch loops
	// so slow subframe/OOPiF scans can NEVER trigger an i/o timeout that drops the session.
	_ = ws.setDeadline(time.Time{})

	gs := &tabMediaGateSession{
		client:         c,
		tabID:          tabID,
		token:          token,
		gateJS:         gateJS,
		ws:             ws,
		onReleased:     onReleased,
		pending:        make(map[int]chan gateRPCResp),
		mainScriptID:   addScriptRes.Identifier,
		oopifScriptIDs: make(map[string]string),
		armedOOPiFs:    make(map[string]bool),
		events:         make(chan gateEvent, 32),
		done:           make(chan struct{}),
	}

	c.gatesMu.Lock()
	if c.gates == nil {
		c.gates = make(map[string]*tabMediaGateSession)
	}
	prev := c.gates[tabID]
	c.gates[tabID] = gs
	c.gatesMu.Unlock()

	if prev != nil && prev != gs {
		prev.closeSocket(errors.New("superseded by new media gate session"))
	}

	gs.startLoops(int64(rpcID))
	if releasedDuringSetup {
		gs.handleTrustedRelease()
		return nil
	}

	// Best-effort subframe & OOPiF coverage via gs.callAsyncRPC(subCtx, ...) without touching ws.setDeadline.
	subCtx, subCancel := context.WithTimeout(opCtx, defaultMediaGateSubframeLimit)
	defer subCancel()

	var treeRes struct {
		FrameTree cdpFrameTreeNode `json:"frameTree"`
	}
	if ftErr := gs.callAsyncRPC(subCtx, "", "Page.getFrameTree", nil, &treeRes); ftErr == nil {
		var childFrameIDs []string
		collectChildFrameIDs(&treeRes.FrameTree, true, &childFrameIDs)
		for _, fid := range childFrameIDs {
			if subCtx.Err() != nil {
				break
			}
			if ctxID, hasMainCtx := defaultContextByFrame[fid]; hasMainCtx && ctxID > 0 {
				_ = gs.callAsyncRPC(subCtx, "", "Runtime.evaluate", map[string]any{
					"expression":    gateJS,
					"contextId":     ctxID,
					"returnByValue": true,
				}, nil)
				continue
			}
			var worldRes struct {
				ExecutionContextID int `json:"executionContextId"`
			}
			wErr := gs.callAsyncRPC(subCtx, "", "Page.createIsolatedWorld", map[string]any{
				"frameId":             fid,
				"worldName":           "ange_media_gate",
				"grantUniveralAccess": true,
			}, &worldRes)
			if wErr == nil && worldRes.ExecutionContextID > 0 {
				_ = gs.callAsyncRPC(subCtx, "", "Runtime.evaluate", map[string]any{
					"expression":    gateJS,
					"contextId":     worldRes.ExecutionContextID,
					"returnByValue": true,
				}, nil)
			}
		}
	}

	if subCtx.Err() == nil {
		_ = gs.callAsyncRPC(subCtx, "", "Target.setAutoAttach", map[string]any{
			"autoAttach":             true,
			"waitForDebuggerOnStart": false,
			"flatten":                true,
		}, nil)
		for _, sid := range attachedOOPiFs {
			if subCtx.Err() != nil {
				break
			}
			go gs.armAttachedOOPiFAsync(sid)
		}
	}

	return nil
}

// DisarmTabMediaGate revokes Page.addScriptToEvaluateOnNewDocument and releases any active
// in-page media gate hooks on tabID, closing its dedicated gate CDP session.
func (c *Client) DisarmTabMediaGate(ctx context.Context, tabID string) error {
	if !isValidTabID(tabID) {
		return errors.New("invalid tab id")
	}
	c.gatesMu.Lock()
	var gs *tabMediaGateSession
	if c.gates != nil {
		gs = c.gates[tabID]
		delete(c.gates, tabID)
	}
	c.gatesMu.Unlock()

	if gs != nil {
		gs.disarm(ctx)
	}
	return nil
}

// BuildTabMediaGateDisarmJS returns an idempotent script that releases the media gate
// in the current window and any accessible same-origin child/parent frames.
func BuildTabMediaGateDisarmJS() string {
	return `(function(){` +
		`try{` +
		`if(typeof window!=='undefined'&&window.__angeMediaGate&&typeof window.__angeMediaGate.release==='function'){` +
		`window.__angeMediaGate.release(false);` +
		`}` +
		`}catch(e){}` +
		`return true;` +
		`})();`
}

// BuildTabMediaGateJS builds the idempotent main-world media gate script injected via
// Page.addScriptToEvaluateOnNewDocument and Runtime.evaluate.
func BuildTabMediaGateJS(gateToken string) string {
	tok := strings.TrimSpace(gateToken)
	if tok == "" {
		tok = "1"
	}
	tokJSON, _ := json.Marshal(tok)

	return `(function(gateToken){` +
		`var g=typeof window!=='undefined'?window:globalThis;` +
		`if(!g)return false;` +
		`var st=g.__angeMediaGate;` +
		`if(!st){` +
		`var MediaCtor=typeof g.HTMLMediaElement==='function'?g.HTMLMediaElement:null;` +
		`var MediaProto=(MediaCtor&&MediaCtor.prototype)?MediaCtor.prototype:null;` +
		`var origPlayDesc=MediaProto?Object.getOwnPropertyDescriptor(MediaProto,'play'):null;` +
		`var origPlay=(MediaProto&&typeof MediaProto.play==='function')?MediaProto.play:null;` +
		`var origPause=(MediaProto&&typeof MediaProto.pause==='function')?MediaProto.pause:null;` +
		`var OrigAC=typeof g.AudioContext==='function'?g.AudioContext:null;` +
		`var OrigWebkitAC=typeof g.webkitAudioContext==='function'?g.webkitAudioContext:null;` +
		`var ACProtoOwner=(typeof g.BaseAudioContext==='function'&&g.BaseAudioContext.prototype)?g.BaseAudioContext.prototype:` +
		`((OrigAC&&OrigAC.prototype)?OrigAC.prototype:((OrigWebkitAC&&OrigWebkitAC.prototype)?OrigWebkitAC.prototype:null));` +
		`var origACResumeDesc=ACProtoOwner?Object.getOwnPropertyDescriptor(ACProtoOwner,'resume'):null;` +
		`var origACResume=(ACProtoOwner&&typeof ACProtoOwner.resume==='function')?ACProtoOwner.resume:null;` +
		`var origACSuspend=(ACProtoOwner&&typeof ACProtoOwner.suspend==='function')?ACProtoOwner.suspend:null;` +
		`var acFactoryNames=['createGain','createBufferSource','createOscillator','createMediaElementSource','createMediaStreamDestination','createAnalyser'];` +
		`var origACFactories={};` +
		`if(ACProtoOwner){` +
		`for(var fi=0;fi<acFactoryNames.length;fi++){` +
		`var fnName=acFactoryNames[fi];` +
		`var fDesc=Object.getOwnPropertyDescriptor(ACProtoOwner,fnName);` +
		`if(fDesc&&typeof fDesc.value==='function'){origACFactories[fnName]=fDesc;}` +
		`}` +
		`}` +
		`var gestureEvents=['pointerdown','mousedown','touchstart','keydown'];` +
		`var postReleaseWindowMs=1500;` +
		`var nowMs=function(){return (typeof Date==='function'&&typeof Date.now==='function')?Date.now():0;};` +
		`var makeNotAllowedError=function(){` +
		`var msg="play() failed because the user didn't interact with the document first.";` +
		`if(typeof g.DOMException==='function'){` +
		`try{return new g.DOMException(msg,'NotAllowedError');}catch(e){}` +
		`}` +
		`var err=new Error(msg);` +
		`err.name='NotAllowedError';` +
		`return err;` +
		`};` +
		`var makeAbortError=function(){` +
		`var msg="The play() request was interrupted by a call to pause().";` +
		`if(typeof g.DOMException==='function'){` +
		`try{return new g.DOMException(msg,'AbortError');}catch(e){}` +
		`}` +
		`var err=new Error(msg);` +
		`err.name='AbortError';` +
		`return err;` +
		`};` +
		`st={` +
		`token:gateToken,` +
		`released:false,` +
		`installed:false,` +
		`releaseUnmuteUntil:0,` +
		`postReleaseListening:false,` +
		`postReleaseTimer:null,` +
		`blockedEls:[],` +
		`contexts:[],` +
		`ownResumes:[],` +
		`observers:[],` +
		`observedRoots:typeof WeakSet==='function'?new WeakSet():null` +
		`};` +
		`var isMediaElement=function(el){` +
		`if(!el||typeof el!=='object')return false;` +
		`if(MediaCtor){try{if(el instanceof MediaCtor)return true;}catch(e){}}` +
		`var tag=el.tagName?String(el.tagName).toUpperCase():'';` +
		`return tag==='VIDEO'||tag==='AUDIO';` +
		`};` +
		`var isBackgroundSilenced=function(el){` +
		`if(!el)return false;` +
		`try{` +
		`if(el.__angeDetachSilenced===true||el.__angeMutedByTab===true||el.__angeMutedByGate===true)return true;` +
		`if(el.getAttribute&&el.getAttribute('data-ange-detach-silenced')==='1')return true;` +
		`if(el.hasAttribute&&el.hasAttribute('data-ange-muted'))return true;` +
		`}catch(e){}` +
		`return false;` +
		`};` +
		`var hasBlockedEl=function(el){` +
		`for(var i=0;i<st.blockedEls.length;i++){if(st.blockedEls[i]===el)return true;}` +
		`return false;` +
		`};` +
		`var snapshotInitialMediaState=function(el){` +
		`if(!el||!isMediaElement(el))return;` +
		`try{` +
		`if(typeof el.__angeGateInitIntrinsicMuted!=='boolean'){` +
		`el.__angeGateInitIntrinsicMuted=Boolean(el.defaultMuted||(el.hasAttribute&&el.hasAttribute('muted')));` +
		`}` +
		`if(typeof el.__angeGateOrigMuted!=='boolean'){` +
		`el.__angeGateOrigMuted=Boolean(el.muted||el.__angeGateInitIntrinsicMuted);` +
		`}` +
		`if(typeof el.volume==='number'&&el.volume>0&&!(el.__angeGateOrigVolume>0)){` +
		`el.__angeGateOrigVolume=el.volume;` +
		`}` +
		`}catch(e){}` +
		`};` +
		`var markGateBlockedMedia=function(el,fromPlayAttempt){` +
		`if(!el||!isMediaElement(el))return;` +
		`snapshotInitialMediaState(el);` +
		`try{` +
		`if(typeof el.volume==='number'&&el.volume>0&&!(el.__angeGateOrigVolume>0)){` +
		`el.__angeGateOrigVolume=el.volume;` +
		`}` +
		`el.__angeGateBlocked=true;` +
		`if(!hasBlockedEl(el)){st.blockedEls.push(el);}` +
		`if(!isBackgroundSilenced(el)&&!el.__angeGateInitIntrinsicMuted){` +
		`if(!el.__angeGateOrigMuted){` +
		`el.__angeGateShouldUnmute=true;` +
		`}else if(fromPlayAttempt){` +
		`var curIntrinsic=Boolean(el.defaultMuted||(el.hasAttribute&&el.hasAttribute('muted')));` +
		`var hasAudibleVol=(typeof el.volume!=='number')||(el.volume>0)||(el.__angeGateOrigVolume>0);` +
		`if(!curIntrinsic&&hasAudibleVol){` +
		`el.__angeGateShouldUnmute=true;` +
		`}` +
		`}` +
		`}` +
		`}catch(e){}` +
		`};` +
		`var dispatchVolumeChange=function(el){` +
		`if(!el||typeof el.dispatchEvent!=='function')return;` +
		`try{` +
		`var ev=null;` +
		`if(typeof g.Event==='function'){` +
		`try{ev=new g.Event('volumechange');}catch(e){}` +
		`}` +
		`if(!ev&&typeof Event==='function'){` +
		`try{ev=new Event('volumechange');}catch(e){}` +
		`}` +
		`if(!ev&&typeof document!=='undefined'&&document&&typeof document.createEvent==='function'){` +
		`try{ev=document.createEvent('Event');ev.initEvent('volumechange',false,false);}catch(e){}` +
		`}` +
		`if(!ev){ev={type:'volumechange',target:el,currentTarget:el};}` +
		`el.dispatchEvent(ev);` +
		`}catch(e){}` +
		`};` +
		`var restoreGateMutedMedia=function(el){` +
		`if(!el||!isMediaElement(el))return false;` +
		`if(isBackgroundSilenced(el))return false;` +
		`if(el.__angeGateBlocked!==true||el.__angeGateShouldUnmute!==true||el.__angeGateInitIntrinsicMuted===true)return false;` +
		`var changed=false;` +
		`try{` +
		`if(el.hasAttribute&&el.hasAttribute('muted')){` +
		`if(el.removeAttribute){el.removeAttribute('muted');changed=true;}` +
		`}` +
		`if(el.muted===true){` +
		`el.muted=false;` +
		`changed=true;` +
		`}` +
		`if(typeof el.volume==='number'&&el.volume===0){` +
		`var targetVol=(typeof el.__angeGateOrigVolume==='number'&&el.__angeGateOrigVolume>0&&el.__angeGateOrigVolume<=1)?el.__angeGateOrigVolume:1;` +
		`el.volume=targetVol;` +
		`changed=true;` +
		`}` +
		`if(changed){` +
		`dispatchVolumeChange(el);` +
		`}` +
		`}catch(e){}` +
		`return changed;` +
		`};` +
		`var detachPostReleasePlayHook=function(el){` +
		`if(!el||!el.__angePostReleasePlayFn)return;` +
		`try{` +
		`if(Object.prototype.hasOwnProperty.call(el,'play')&&el.play===el.__angePostReleasePlayFn){` +
		`delete el.play;` +
		`}` +
		`}catch(e){}` +
		`try{delete el.__angePostReleasePlayFn;}catch(e){el.__angePostReleasePlayFn=null;}` +
		`};` +
		`var clearGateBlockedMedia=function(el){` +
		`if(!el)return;` +
		`detachPostReleasePlayHook(el);` +
		`try{` +
		`el.__angeGateBlocked=false;` +
		`el.__angeGateShouldUnmute=false;` +
		`el.__angeGateUnmutePending=false;` +
		`el.__angeGateRejectCount=0;` +
		`}catch(e){}` +
		`};` +
		`var onPostReleaseMediaPlay=function(el){` +
		`if(!el||!isMediaElement(el))return;` +
		`detachPostReleasePlayHook(el);` +
		`if(el.__angeGateBlocked!==true)return;` +
		`var ts=nowMs();` +
		`var withinWindow=(st.releaseUnmuteUntil===0)||(ts<=st.releaseUnmuteUntil);` +
		`if(!withinWindow||el.__angeGateShouldUnmute!==true||el.__angeGateInitIntrinsicMuted===true){` +
		`clearGateBlockedMedia(el);` +
		`return;` +
		`}` +
		`if(isBackgroundSilenced(el))return;` +
		`restoreGateMutedMedia(el);` +
		`if(el.__angeGateUnmutePending===true)return;` +
		`try{el.__angeGateUnmutePending=true;}catch(e){}` +
		`var scheduleMicrotask=(typeof Promise==='function'&&typeof Promise.resolve==='function')?` +
		`function(fn){Promise.resolve().then(fn);}:` +
		`function(fn){fn();};` +
		`scheduleMicrotask(function(){` +
		`try{` +
		`var mTs=nowMs();` +
		`var stillWithin=(st.releaseUnmuteUntil===0)||(mTs<=st.releaseUnmuteUntil);` +
		`if(!isBackgroundSilenced(el)&&stillWithin){` +
		`restoreGateMutedMedia(el);` +
		`}` +
		`}catch(e){}` +
		`clearGateBlockedMedia(el);` +
		`});` +
		`};` +
		`var installPostReleasePlayHook=function(el){` +
		`if(!el||!origPlay||el.__angeGateBlocked!==true||el.__angeGateShouldUnmute!==true||el.__angeGateInitIntrinsicMuted===true)return;` +
		`try{` +
		`if(Object.prototype.hasOwnProperty.call(el,'play')&&!el.__angePostReleasePlayFn)return;` +
		`var oncePlay=function(){` +
		`onPostReleaseMediaPlay(this);` +
		`return origPlay.apply(this,arguments);` +
		`};` +
		`Object.defineProperty(el,'play',{value:oncePlay,writable:true,configurable:true,enumerable:false});` +
		`el.__angePostReleasePlayFn=oncePlay;` +
		`}catch(e){}` +
		`};` +
		`var onPostReleasePlayCapture=function(e){` +
		`if(!st.released)return;` +
		`var ts=nowMs();` +
		`if(st.releaseUnmuteUntil>0&&ts>st.releaseUnmuteUntil){` +
		`cleanupPostReleaseHooks();` +
		`return;` +
		`}` +
		`var t=e&&e.target;` +
		`if(t){onPostReleaseMediaPlay(t);}` +
		`};` +
		`var cleanupPostReleaseHooks=function(){` +
		`st.releaseUnmuteUntil=0;` +
		`if(st.postReleaseTimer!==null&&typeof g.clearTimeout==='function'){` +
		`try{g.clearTimeout(st.postReleaseTimer);}catch(e){}` +
		`}` +
		`st.postReleaseTimer=null;` +
		`if(st.postReleaseListening&&typeof document!=='undefined'&&document&&typeof document.removeEventListener==='function'){` +
		`try{document.removeEventListener('play',onPostReleasePlayCapture,true);}catch(e){}` +
		`try{document.removeEventListener('playing',onPostReleasePlayCapture,true);}catch(e){}` +
		`}` +
		`st.postReleaseListening=false;` +
		`for(var i=0;i<st.blockedEls.length;i++){` +
		`clearGateBlockedMedia(st.blockedEls[i]);` +
		`}` +
		`st.blockedEls.length=0;` +
		`};` +
		`var restoreRootMutedMedia=function(root){` +
		`if(!root)return;` +
		`var media=[];` +
		`try{media=root.querySelectorAll?root.querySelectorAll('audio,video'):[];}catch(e){}` +
		`for(var i=0;i<media.length;i++){` +
		`restoreGateMutedMedia(media[i]);` +
		`installPostReleasePlayHook(media[i]);` +
		`}` +
		`var all=[];` +
		`try{all=root.querySelectorAll?root.querySelectorAll('*'):[];}catch(e){}` +
		`for(var j=0;j<all.length;j++){` +
		`var node=all[j];` +
		`if(node&&node.shadowRoot){restoreRootMutedMedia(node.shadowRoot);}` +
		`var tag=node&&node.tagName?String(node.tagName).toUpperCase():'';` +
		`if(tag==='IFRAME'||tag==='FRAME'){` +
		`try{if(node.contentDocument)restoreRootMutedMedia(node.contentDocument);}catch(e){}` +
		`}` +
		`}` +
		`};` +
		`var hasTrackedContext=function(ctx){` +
		`for(var i=0;i<st.contexts.length;i++){if(st.contexts[i]===ctx)return true;}` +
		`return false;` +
		`};` +
		`var forceSuspendContext=function(ctx){` +
		`if(!ctx||st.released)return;` +
		`try{` +
		`if(ctx.state==='closed'||ctx.state==='suspended')return;` +
		`var sfn=origACSuspend||(typeof ctx.suspend==='function'?ctx.suspend:null);` +
		`if(typeof sfn==='function'){` +
		`var p=sfn.call(ctx);` +
		`if(p&&typeof p.catch==='function')p.catch(function(){});` +
		`}` +
		`}catch(e){}` +
		`};` +
		`var trackAndGateContext=function(ctx){` +
		`if(!ctx||typeof ctx!=='object')return;` +
		`if(!hasTrackedContext(ctx)){` +
		`st.contexts.push(ctx);` +
		`if(Object.prototype.hasOwnProperty.call(ctx,'resume')){` +
		`var ownDesc=Object.getOwnPropertyDescriptor(ctx,'resume');` +
		`if(ownDesc&&typeof ownDesc.value==='function'&&!ownDesc.value.__angeGatedOwnResume){` +
		`st.ownResumes.push({ctx:ctx,desc:ownDesc});` +
		`var origOwnFn=ownDesc.value;` +
		`var gatedOwn=function(){` +
		`if(st.released){return origOwnFn.apply(this,arguments);}` +
		`forceSuspendContext(this);` +
		`return Promise.resolve();` +
		`};` +
		`gatedOwn.__angeGatedOwnResume=true;` +
		`try{Object.defineProperty(ctx,'resume',{value:gatedOwn,writable:true,configurable:true});}catch(e){try{ctx.resume=gatedOwn;}catch(e2){}}` +
		`}` +
		`}` +
		`if(typeof ctx.addEventListener==='function'&&!ctx.__angeGateStateHooked){` +
		`try{Object.defineProperty(ctx,'__angeGateStateHooked',{value:true,configurable:true});}catch(e){try{ctx.__angeGateStateHooked=true;}catch(e2){}}` +
		`ctx.addEventListener('statechange',function(){` +
		`if(!st.released&&ctx.state==='running'){forceSuspendContext(ctx);}` +
		`});` +
		`}` +
		`}` +
		`if(!st.released){forceSuspendContext(ctx);}` +
		`};` +
		`var scanWindowAudioContexts=function(){` +
		`if(st.released||(!OrigAC&&!OrigWebkitAC))return;` +
		`var keys=[];` +
		`try{keys=Object.getOwnPropertyNames(g);}catch(e){return;}` +
		`for(var i=0;i<keys.length;i++){` +
		`var k=keys[i];` +
		`if(k==='webkitStorageInfo'||k==='frameElement'||k==='localStorage'||k==='sessionStorage'||k==='caches'||k==='indexedDB'||k==='cookieStore')continue;` +
		`try{` +
		`var d=Object.getOwnPropertyDescriptor(g,k);` +
		`if(!d||!('value' in d))continue;` +
		`var v=d.value;` +
		`if(!v||typeof v!=='object')continue;` +
		`if((OrigAC&&v instanceof OrigAC)||(OrigWebkitAC&&v instanceof OrigWebkitAC)){` +
		`trackAndGateContext(v);` +
		`}` +
		`}catch(e){}` +
		`}` +
		`};` +
		`var gatedPlay=function(){` +
		`if(st.released){` +
		`onPostReleaseMediaPlay(this);` +
		`return origPlay?origPlay.apply(this,arguments):Promise.resolve();` +
		`}` +
		`markGateBlockedMedia(this,true);` +
		`var rc=0;` +
		`var isMutedNow=false;` +
		`try{` +
		`rc=(this&&typeof this.__angeGateRejectCount==='number')?this.__angeGateRejectCount:0;` +
		`if(this){this.__angeGateRejectCount=rc+1;}` +
		`isMutedNow=Boolean(this&&this.muted);` +
		`}catch(e){}` +
		`if((rc>=1&&isMutedNow)||rc>=2){` +
		`return Promise.reject(makeAbortError());` +
		`}` +
		`return Promise.reject(makeNotAllowedError());` +
		`};` +
		`gatedPlay.__angeMediaGated=true;` +
		`var gatedACResume=function(){` +
		`if(st.released){` +
		`return origACResume?origACResume.apply(this,arguments):Promise.resolve();` +
		`}` +
		`trackAndGateContext(this);` +
		`return Promise.resolve();` +
		`};` +
		`gatedACResume.__angeMediaGated=true;` +
		`var makeWrappedAC=function(Orig){` +
		`var Wrapped=function(opts){` +
		`var ctx=arguments.length>0?new Orig(opts):new Orig();` +
		`trackAndGateContext(ctx);` +
		`return ctx;` +
		`};` +
		`Wrapped.prototype=Orig.prototype;` +
		`try{Object.setPrototypeOf(Wrapped,Orig);}catch(e){}` +
		`Wrapped.__angeMediaGated=true;` +
		`return Wrapped;` +
		`};` +
		`var WrappedAC=OrigAC?makeWrappedAC(OrigAC):null;` +
		`var WrappedWebkitAC=OrigWebkitAC?makeWrappedAC(OrigWebkitAC):null;` +
		`var gateMediaEl=function(el){` +
		`if(!el||st.released||!isMediaElement(el))return;` +
		`snapshotInitialMediaState(el);` +
		`try{` +
		`if(isBackgroundSilenced(el)){` +
		`el.__angeWasPlaying=false;` +
		`if(el.setAttribute){el.setAttribute('data-ange-was-playing','0');}` +
		`}` +
		`}catch(e){}` +
		`var hadAutoplay=false;` +
		`try{` +
		`if(el.autoplay||(el.hasAttribute&&el.hasAttribute('autoplay'))){` +
		`hadAutoplay=true;` +
		`try{el.autoplay=false;}catch(e){}` +
		`try{if(el.removeAttribute)el.removeAttribute('autoplay');}catch(e){}` +
		`}` +
		`}catch(e){}` +
		`try{` +
		`if(!el.paused){` +
		`markGateBlockedMedia(el,false);` +
		`if(origPause){origPause.call(el);}` +
		`else if(typeof el.pause==='function'){el.pause();}` +
		`}else if(hadAutoplay){` +
		`markGateBlockedMedia(el,false);` +
		`}` +
		`}catch(e){}` +
		`};` +
		`var observeRoot=function(root){` +
		`if(st.released||!root||typeof g.MutationObserver!=='function')return;` +
		`var target=(root.nodeType===9)?(root.documentElement||root):root;` +
		`if(!target)return;` +
		`if(st.observedRoots){` +
		`if(st.observedRoots.has(target))return;` +
		`st.observedRoots.add(target);` +
		`}` +
		`try{` +
		`var obs=new g.MutationObserver(function(muts){` +
		`if(st.released)return;` +
		`for(var i=0;i<muts.length;i++){` +
		`var m=muts[i];` +
		`if(m.type==='attributes'&&m.target){gateMediaEl(m.target);}` +
		`var added=m.addedNodes;` +
		`if(added){` +
		`for(var j=0;j<added.length;j++){` +
		`var n=added[j];` +
		`if(!n||typeof n!=='object')continue;` +
		`if(isMediaElement(n)){gateMediaEl(n);}` +
		`scanRoot(n);` +
		`}` +
		`}` +
		`}` +
		`});` +
		`obs.observe(target,{childList:true,subtree:true,attributes:true,attributeFilter:['autoplay','src']});` +
		`st.observers.push(obs);` +
		`}catch(e){}` +
		`};` +
		`var scanRoot=function(root){` +
		`if(!root||st.released)return;` +
		`var media=[];` +
		`try{media=root.querySelectorAll?root.querySelectorAll('audio,video'):[];}catch(e){}` +
		`for(var i=0;i<media.length;i++){gateMediaEl(media[i]);}` +
		`var all=[];` +
		`try{all=root.querySelectorAll?root.querySelectorAll('*'):[];}catch(e){}` +
		`for(var j=0;j<all.length;j++){` +
		`var node=all[j];` +
		`if(node&&node.shadowRoot){` +
		`observeRoot(node.shadowRoot);` +
		`scanRoot(node.shadowRoot);` +
		`}` +
		`var tag=node&&node.tagName?String(node.tagName).toUpperCase():'';` +
		`if(tag==='IFRAME'||tag==='FRAME'){` +
		`try{if(node.contentDocument)scanRoot(node.contentDocument);}catch(e){}` +
		`}` +
		`}` +
		`};` +
		`var scanAll=function(){` +
		`if(st.released)return;` +
		`if(typeof document!=='undefined'&&document){` +
		`observeRoot(document);` +
		`scanRoot(document);` +
		`}` +
		`scanWindowAudioContexts();` +
		`for(var i=0;i<st.contexts.length;i++){forceSuspendContext(st.contexts[i]);}` +
		`};` +
		`var onMediaPlayCapture=function(e){` +
		`if(st.released)return;` +
		`var t=e&&e.target;` +
		`if(t){` +
		`markGateBlockedMedia(t,false);` +
		`gateMediaEl(t);` +
		`}` +
		`};` +
		`var onDOMReady=function(){if(!st.released)scanAll();};` +
		`var onSameOriginMsg=function(e){` +
		`if(st.released||!e)return;` +
		`try{` +
		`var myOrigin=g.location&&g.location.origin;` +
		`if(!myOrigin||myOrigin==='null'||e.origin!==myOrigin)return;` +
		`var d=e.data;` +
		`if(d&&typeof d==='object'&&d.type==='__ange_media_gate_release__'){` +
		`st.release(false);` +
		`}` +
		`}catch(err){}` +
		`};` +
		`var onTrustedGesture=function(e){` +
		`if(st.released)return;` +
		`if(!e||e.isTrusted!==true)return;` +
		`st.release(true);` +
		`};` +
		`var propagateSameOriginRelease=function(){` +
		`var myOrigin='';` +
		`try{myOrigin=(g.location&&g.location.origin&&g.location.origin!=='null')?g.location.origin:'';}catch(e){}` +
		`var notifyWin=function(w){` +
		`if(!w||w===g)return;` +
		`try{` +
		`if(w.__angeMediaGate&&typeof w.__angeMediaGate.release==='function'){` +
		`w.__angeMediaGate.release(false);` +
		`return;` +
		`}` +
		`}catch(e){}` +
		`if(myOrigin){` +
		`try{if(typeof w.postMessage==='function')w.postMessage({type:'__ange_media_gate_release__'},myOrigin);}catch(e){}` +
		`}` +
		`};` +
		`try{` +
		`if(g.frames&&typeof g.frames.length==='number'){` +
		`for(var i=0;i<g.frames.length;i++){notifyWin(g.frames[i]);}` +
		`}` +
		`}catch(e){}` +
		`try{` +
		`if(typeof document!=='undefined'&&document&&typeof document.querySelectorAll==='function'){` +
		`var iframes=document.querySelectorAll('iframe,frame');` +
		`for(var j=0;j<iframes.length;j++){` +
		`try{if(iframes[j]&&iframes[j].contentWindow)notifyWin(iframes[j].contentWindow);}catch(e2){}` +
		`}` +
		`}` +
		`}catch(e){}` +
		`try{if(g.parent&&g.parent!==g)notifyWin(g.parent);}catch(e){}` +
		`try{if(g.top&&g.top!==g&&g.top!==g.parent)notifyWin(g.top);}catch(e){}` +
		`};` +
		`st.install=function(){` +
		`if(st.released)return;` +
		`if(!st.installed){` +
		`st.installed=true;` +
		`if(MediaProto&&origPlay){` +
		`try{Object.defineProperty(MediaProto,'play',{value:gatedPlay,writable:true,configurable:true,enumerable:origPlayDesc?Boolean(origPlayDesc.enumerable):true});}catch(e){try{MediaProto.play=gatedPlay;}catch(e2){}}` +
		`}` +
		`if(WrappedAC){try{g.AudioContext=WrappedAC;}catch(e){}}` +
		`if(WrappedWebkitAC){try{g.webkitAudioContext=WrappedWebkitAC;}catch(e){}}` +
		`if(ACProtoOwner&&origACResume){` +
		`try{Object.defineProperty(ACProtoOwner,'resume',{value:gatedACResume,writable:true,configurable:true,enumerable:origACResumeDesc?Boolean(origACResumeDesc.enumerable):true});}catch(e){try{ACProtoOwner.resume=gatedACResume;}catch(e2){}}` +
		`}` +
		`if(ACProtoOwner){` +
		`Object.keys(origACFactories).forEach(function(fnName){` +
		`var origDesc=origACFactories[fnName];` +
		`var origFn=origDesc.value;` +
		`var wrappedFactory=function(){trackAndGateContext(this);return origFn.apply(this,arguments);};` +
		`try{Object.defineProperty(ACProtoOwner,fnName,{value:wrappedFactory,writable:true,configurable:true,enumerable:Boolean(origDesc.enumerable)});}catch(e){}` +
		`});` +
		`}` +
		`if(typeof g.addEventListener==='function'){` +
		`for(var gi=0;gi<gestureEvents.length;gi++){` +
		`try{g.addEventListener(gestureEvents[gi],onTrustedGesture,{capture:true,passive:true});}catch(e){try{g.addEventListener(gestureEvents[gi],onTrustedGesture,true);}catch(e2){}}` +
		`}` +
		`try{g.addEventListener('message',onSameOriginMsg,false);}catch(e){}` +
		`try{g.addEventListener('DOMContentLoaded',onDOMReady,{once:true});}catch(e){}` +
		`}` +
		`if(typeof document!=='undefined'&&document&&typeof document.addEventListener==='function'){` +
		`try{document.addEventListener('play',onMediaPlayCapture,true);}catch(e){}` +
		`try{document.addEventListener('playing',onMediaPlayCapture,true);}catch(e){}` +
		`}` +
		`}` +
		`scanAll();` +
		`};` +
		`st.release=function(notifyGateway){` +
		`if(st.released)return;` +
		`st.released=true;` +
		`st.installed=false;` +
		`var ts=nowMs();` +
		`st.releaseUnmuteUntil=ts>0?(ts+postReleaseWindowMs):0;` +
		`if(MediaProto){` +
		`if(origPlayDesc){` +
		`try{Object.defineProperty(MediaProto,'play',origPlayDesc);}catch(e){try{MediaProto.play=origPlay;}catch(e2){}}` +
		`}else if(origPlay){` +
		`try{MediaProto.play=origPlay;}catch(e){}` +
		`}` +
		`}` +
		`if(OrigAC){try{g.AudioContext=OrigAC;}catch(e){}}` +
		`if(OrigWebkitAC){try{g.webkitAudioContext=OrigWebkitAC;}catch(e){}}` +
		`if(ACProtoOwner){` +
		`if(origACResumeDesc){` +
		`try{Object.defineProperty(ACProtoOwner,'resume',origACResumeDesc);}catch(e){try{ACProtoOwner.resume=origACResume;}catch(e2){}}` +
		`}else if(origACResume){` +
		`try{ACProtoOwner.resume=origACResume;}catch(e){}` +
		`}` +
		`Object.keys(origACFactories).forEach(function(fnName){` +
		`try{Object.defineProperty(ACProtoOwner,fnName,origACFactories[fnName]);}catch(e){}` +
		`});` +
		`}` +
		`for(var ri=0;ri<st.ownResumes.length;ri++){` +
		`var item=st.ownResumes[ri];` +
		`if(item&&item.ctx&&item.desc){` +
		`try{Object.defineProperty(item.ctx,'resume',item.desc);}catch(e){try{item.ctx.resume=item.desc.value;}catch(e2){}}` +
		`}` +
		`}` +
		`st.ownResumes.length=0;` +
		`if(typeof g.removeEventListener==='function'){` +
		`for(var gi=0;gi<gestureEvents.length;gi++){` +
		`try{g.removeEventListener(gestureEvents[gi],onTrustedGesture,{capture:true});}catch(e){}` +
		`try{g.removeEventListener(gestureEvents[gi],onTrustedGesture,true);}catch(e){}` +
		`}` +
		`try{g.removeEventListener('message',onSameOriginMsg,false);}catch(e){}` +
		`try{g.removeEventListener('DOMContentLoaded',onDOMReady);}catch(e){}` +
		`}` +
		`if(typeof document!=='undefined'&&document&&typeof document.removeEventListener==='function'){` +
		`try{document.removeEventListener('play',onMediaPlayCapture,true);}catch(e){}` +
		`try{document.removeEventListener('playing',onMediaPlayCapture,true);}catch(e){}` +
		`}` +
		`for(var oi=0;oi<st.observers.length;oi++){` +
		`try{st.observers[oi].disconnect();}catch(e){}` +
		`}` +
		`st.observers.length=0;` +
		`if(typeof WeakSet==='function'){st.observedRoots=new WeakSet();}` +
		`for(var bi=0;bi<st.blockedEls.length;bi++){` +
		`restoreGateMutedMedia(st.blockedEls[bi]);` +
		`installPostReleasePlayHook(st.blockedEls[bi]);` +
		`}` +
		`if(typeof document!=='undefined'&&document){` +
		`restoreRootMutedMedia(document);` +
		`if(st.blockedEls.length>0&&typeof document.addEventListener==='function'&&!st.postReleaseListening){` +
		`st.postReleaseListening=true;` +
		`try{document.addEventListener('play',onPostReleasePlayCapture,true);}catch(e){}` +
		`try{document.addEventListener('playing',onPostReleasePlayCapture,true);}catch(e){}` +
		`}` +
		`}` +
		`if(st.blockedEls.length>0&&typeof g.setTimeout==='function'){` +
		`try{` +
		`var prTimer=g.setTimeout(cleanupPostReleaseHooks,postReleaseWindowMs+50);` +
		`if(prTimer&&typeof prTimer.unref==='function'){try{prTimer.unref();}catch(e){}}` +
		`st.postReleaseTimer=prTimer;` +
		`}catch(e){}` +
		`}` +
		`propagateSameOriginRelease();` +
		`if(notifyGateway&&typeof g.` + MediaGateReleaseBindingName + `==='function'){` +
		`try{g.` + MediaGateReleaseBindingName + `(String(st.token||'1'));}catch(e){}` +
		`}` +
		`};` +
		`var resetRootRejectCounts=function(root){` +
		`if(!root)return;` +
		`var media=[];` +
		`try{media=root.querySelectorAll?root.querySelectorAll('audio,video'):[];}catch(e){}` +
		`for(var i=0;i<media.length;i++){try{media[i].__angeGateRejectCount=0;}catch(e){}}` +
		`var all=[];` +
		`try{all=root.querySelectorAll?root.querySelectorAll('*'):[];}catch(e){}` +
		`for(var j=0;j<all.length;j++){` +
		`var node=all[j];` +
		`if(node&&node.shadowRoot){resetRootRejectCounts(node.shadowRoot);}` +
		`var tag=node&&node.tagName?String(node.tagName).toUpperCase():'';` +
		`if(tag==='IFRAME'||tag==='FRAME'){try{if(node.contentDocument)resetRootRejectCounts(node.contentDocument);}catch(e){}}` +
		`}` +
		`};` +
		`st.rearm=function(nextToken){` +
		`if(nextToken===st.token){` +
		`if(!st.released){st.install();}` +
		`return;` +
		`}` +
		`cleanupPostReleaseHooks();` +
		`if(typeof document!=='undefined'&&document){resetRootRejectCounts(document);}` +
		`st.token=nextToken;` +
		`st.released=false;` +
		`st.install();` +
		`};` +
		`try{Object.defineProperty(g,'__angeMediaGate',{value:st,configurable:true});}catch(e){g.__angeMediaGate=st;}` +
		`st.install();` +
		`return true;` +
		`}` +
		`st.rearm(gateToken);` +
		`return true;` +
		`})(` + string(tokJSON) + `);`
}
