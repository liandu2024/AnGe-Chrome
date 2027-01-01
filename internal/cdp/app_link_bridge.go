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
	// AppLinkOpenBindingName is the CDP Runtime.addBinding function invoked by the injected
	// pure-navigation target="_blank" interceptor in immersive app-window mode.
	AppLinkOpenBindingName = "__angeOpenAppTab"

	defaultAppLinkDisarmTimeout = 1500 * time.Millisecond
)

// AppLinkInterceptor is an optional capability on Inspector / TabController implementations
// that intercepts pure-navigation target="_blank" links (and middle-clicks / explicit noopener navigations)
// in immersive app-window mode so they open directly as 0px --app windows rather than 87px regular windows.
type AppLinkInterceptor interface {
	EnableAppLinkIntercept(ctx context.Context, onOpenURL func(sourceTabID, targetURL string)) error
	DisableAppLinkIntercept()
}

// AppLinkInterceptScript returns the self-contained page script injected via Page.addScriptToEvaluateOnNewDocument
// (and Runtime.evaluate for already-open tabs) while immersive app-window mode is active.
//
// Safety invariants:
//   - Listens in bubble phase on window for click/auxclick so site click analytics and dynamic href rewrites run first, and respects e.defaultPrevented.
//   - Tracks trusted user gestures in capture phase as a fallback when navigator.userActivation is unavailable.
//   - Never intercepts untrusted synthetic clicks, modifier shortcuts (Ctrl/Cmd/Shift/Alt), <a download>, rel="opener", or non-http(s) URLs.
//   - Intercepts trusted middle-click (auxclick button===1) on non-download http(s) links to prevent Chrome spawning an 87px window.
//   - Intercepts window.open(url, target, features) when url resolves to http(s), target is empty/_blank, and either:
//     (a) features explicitly requests "noopener" without popup sizing/chrome tokens (returning null per HTML spec), or
//     (b) features has no popup sizing/chrome/opener tokens, an active user gesture is present, and the URL is not an OAuth/SSO flow
//     (returning a lightweight non-falsy window stub so sites checking `if (!w)` never overwrite the parent tab).
func AppLinkInterceptScript() string {
	return `(function() {
  try {
    window.__angeAppLinkDisabled = false;
    if (window.__angeAppLinkInstalled) return;
    window.__angeAppLinkInstalled = true;

    var lastTrustedGestureAt = 0;
    function recordTrustedGesture(e) {
      if (e && e.isTrusted) {
        lastTrustedGestureAt = Date.now();
      }
    }
    var gestureEvents = ['pointerdown', 'click', 'keydown', 'submit'];
    for (var gi = 0; gi < gestureEvents.length; gi++) {
      window.addEventListener(gestureEvents[gi], recordTrustedGesture, true);
    }

    function hasActiveUserGesture() {
      var nav = (typeof navigator !== 'undefined' && navigator) ? navigator : (window.navigator || null);
      if (nav && nav.userActivation && typeof nav.userActivation.isActive === 'boolean') {
        return Boolean(nav.userActivation.isActive);
      }
      return lastTrustedGestureAt > 0 && (Date.now() - lastTrustedGestureAt) <= 1000;
    }

    function resolveHttpUrl(rawHref) {
      if (typeof rawHref !== 'string') return '';
      var trimmed = rawHref.trim();
      if (!trimmed) return '';
      try {
        var base = (typeof document !== 'undefined' && document && document.baseURI)
          ? document.baseURI
          : (window.location ? window.location.href : '');
        var u = base ? new URL(trimmed, base) : new URL(trimmed);
        if (u.protocol !== 'http:' && u.protocol !== 'https:') return '';
        return u.href;
      } catch (_e) {
        return '';
      }
    }

    function isLikelyAuthPopupUrl(resolvedHref) {
      try {
        var u = new URL(resolvedHref);
        var host = (u.hostname || '').toLowerCase();
        if (host === 'accounts.google.com' || host === 'open.weixin.qq.com' ||
            host === 'graph.qq.com' || host === 'api.weibo.com' ||
            host.indexOf('passport.') === 0 || host.indexOf('auth.') === 0 ||
            host.indexOf('sso.') === 0 || host.indexOf('oauth.') === 0) {
          return true;
        }
        var path = (u.pathname || '').toLowerCase();
        if (path.indexOf('/oauth') !== -1 || path.indexOf('/oauth2') !== -1 ||
            path.indexOf('/authorize') !== -1 || path.indexOf('/openid') !== -1 ||
            path.indexOf('/saml') !== -1 || path.indexOf('/sso') !== -1 ||
            path.indexOf('/login/oauth') !== -1 || path.indexOf('/connect/authorize') !== -1 ||
            path.indexOf('/auth/callback') !== -1) {
          return true;
        }
        if (u.searchParams && typeof u.searchParams.forEach === 'function') {
          var hitParam = false;
          u.searchParams.forEach(function(_val, key) {
            var lk = (key || '').toLowerCase();
            if (lk === 'redirect_uri' || lk === 'response_type' || lk === 'client_id' ||
                lk === 'oauth_token' || lk === 'code_challenge' || lk === 'samlrequest') {
              hitParam = true;
            }
          });
          if (hitParam) return true;
        }
        return false;
      } catch (_e) {
        return true;
      }
    }

    function emitOpen(resolvedHref) {
      if (window.__angeAppLinkDisabled) return false;
      var fn = window.__angeOpenAppTab;
      if (typeof fn !== 'function') return false;
      try {
        fn(JSON.stringify({ url: resolvedHref }));
        return true;
      } catch (_e) {
        return false;
      }
    }

    function findHyperlink(e) {
      var path = (e && typeof e.composedPath === 'function') ? e.composedPath() : null;
      if (path && path.length) {
        for (var i = 0; i < path.length; i++) {
          var node = path[i];
          if (!node || typeof node.tagName !== 'string') continue;
          var tag = node.tagName.toUpperCase();
          if ((tag === 'A' || tag === 'AREA') && typeof node.hasAttribute === 'function' && node.hasAttribute('href')) {
            return node;
          }
        }
        return null;
      }
      var cur = e ? e.target : null;
      while (cur && cur !== document && cur !== window) {
        if (typeof cur.tagName === 'string') {
          var t = cur.tagName.toUpperCase();
          if ((t === 'A' || t === 'AREA') && typeof cur.hasAttribute === 'function' && cur.hasAttribute('href')) {
            return cur;
          }
        }
        cur = cur.parentNode || cur.host || null;
      }
      return null;
    }

    function hasRelOpener(el) {
      var rawRel = (typeof el.getAttribute === 'function' ? el.getAttribute('rel') : '') || '';
      if (!rawRel) return false;
      var parts = rawRel.trim().toLowerCase().split(/\s+/);
      for (var i = 0; i < parts.length; i++) {
        if (parts[i] === 'opener') return true;
      }
      return false;
    }

    function isEffectiveBlankTarget(el) {
      var rawTarget = ((typeof el.getAttribute === 'function' ? el.getAttribute('target') : '') || '').trim();
      if (rawTarget) {
        return rawTarget.toLowerCase() === '_blank';
      }
      if (typeof document !== 'undefined' && document && typeof document.querySelector === 'function') {
        var baseEl = document.querySelector('base[target]');
        if (baseEl && typeof baseEl.getAttribute === 'function') {
          var bt = (baseEl.getAttribute('target') || '').trim();
          return bt.toLowerCase() === '_blank';
        }
      }
      return false;
    }

    window.addEventListener('click', function(e) {
      if (window.__angeAppLinkDisabled) return;
      if (!e || !e.isTrusted || e.defaultPrevented || e.button !== 0) return;
      if (e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
      var el = findHyperlink(e);
      if (!el) return;
      if (el.hasAttribute('download')) return;
      if (!isEffectiveBlankTarget(el)) return;
      if (hasRelOpener(el)) return;
      var rawHref = el.getAttribute('href');
      var resolved = resolveHttpUrl(rawHref);
      if (!resolved) return;
      if (emitOpen(resolved)) {
        e.preventDefault();
      }
    }, false);

    window.addEventListener('auxclick', function(e) {
      if (window.__angeAppLinkDisabled) return;
      if (!e || !e.isTrusted || e.defaultPrevented || e.button !== 1) return;
      if (e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
      var el = findHyperlink(e);
      if (!el) return;
      if (el.hasAttribute('download')) return;
      if (hasRelOpener(el)) return;
      var rawHref = el.getAttribute('href');
      var resolved = resolveHttpUrl(rawHref);
      if (!resolved) return;
      if (emitOpen(resolved)) {
        e.preventDefault();
      }
    }, false);

    var origOpen = window.open;
    if (typeof origOpen === 'function') {
      function classifyWindowFeatures(features) {
        if (features === undefined || features === null) {
          return { allow: true, explicitNoopener: false };
        }
        if (typeof features !== 'string') {
          return { allow: false, explicitNoopener: false };
        }
        var trimmed = features.trim().toLowerCase();
        if (!trimmed) {
          return { allow: true, explicitNoopener: false };
        }
        var tokens = trimmed.split(/[\s,]+/);
        var hasNoopener = false;
        for (var i = 0; i < tokens.length; i++) {
          var tok = tokens[i];
          if (!tok) continue;
          var eq = tok.indexOf('=');
          var k = eq >= 0 ? tok.slice(0, eq).trim() : tok;
          var v = eq >= 0 ? tok.slice(eq + 1).trim() : '';
          if (k === 'width' || k === 'height' || k === 'innerwidth' || k === 'innerheight' ||
              k === 'outerwidth' || k === 'outerheight' || k === 'left' || k === 'top' ||
              k === 'screenx' || k === 'screeny' || k === 'popup' || k === 'menubar' ||
              k === 'toolbar' || k === 'location' || k === 'status' || k === 'scrollbars' ||
              k === 'resizable' || k === 'directories' || k === 'opener') {
            return { allow: false, explicitNoopener: false };
          }
          if (k === 'noopener') {
            if (v === '0' || v === 'no' || v === 'false') {
              return { allow: false, explicitNoopener: false };
            }
            hasNoopener = true;
            continue;
          }
          if (k === 'noreferrer') {
            continue;
          }
          return { allow: false, explicitNoopener: false };
        }
        return { allow: true, explicitNoopener: hasNoopener };
      }

      function makeWindowStub() {
        return {
          closed: false,
          focus: function() {},
          blur: function() {},
          close: function() {},
          postMessage: function() {}
        };
      }

      var wrappedOpen = function(url, target, features) {
        if (!window.__angeAppLinkDisabled && typeof url === 'string' && url.trim() !== '') {
          var normTarget = (target === undefined || target === null) ? '' : String(target).trim().toLowerCase();
          if (normTarget === '' || normTarget === '_blank') {
            var feat = classifyWindowFeatures(features);
            if (feat.allow) {
              var resolved = resolveHttpUrl(url);
              if (resolved) {
                if (feat.explicitNoopener) {
                  if (emitOpen(resolved)) {
                    return null;
                  }
                } else if (hasActiveUserGesture() && !isLikelyAuthPopupUrl(resolved)) {
                  if (emitOpen(resolved)) {
                    return makeWindowStub();
                  }
                }
              }
            }
          }
        }
        return origOpen.apply(this, arguments);
      };
      try {
        window.open = wrappedOpen;
      } catch (_e) {}
    }
  } catch (_err) {}
})();`
}

type appLinkSession struct {
	sessionID string
	targetID  string
	armed     bool
	scriptID  string
}

type appLinkNotification struct {
	sourceTabID string
	targetURL   string
}

type appLinkConn struct {
	bridge *AppLinkBridge
	ws     *wsConn

	nextID    atomic.Int64
	pendingMu sync.Mutex
	pending   map[int]chan emulRPCResp
	closedErr error

	events *emulEventQueue

	armMu      sync.Mutex
	sessionsMu sync.Mutex
	bySession  map[string]*appLinkSession
	byTarget   map[string]string

	done      chan struct{}
	closeOnce sync.Once
}

func newAppLinkConn(bridge *AppLinkBridge, ws *wsConn) *appLinkConn {
	ac := &appLinkConn{
		bridge:    bridge,
		ws:        ws,
		pending:   make(map[int]chan emulRPCResp),
		events:    newEmulEventQueue(),
		bySession: make(map[string]*appLinkSession),
		byTarget:  make(map[string]string),
		done:      make(chan struct{}),
	}
	go ac.readLoop()
	go ac.eventLoop()
	return ac
}

func (ac *appLinkConn) isClosed() bool {
	select {
	case <-ac.done:
		return true
	default:
		return false
	}
}

func (ac *appLinkConn) closeWithError(cause error, notifyLost bool) {
	ac.closeOnce.Do(func() {
		if cause == nil {
			cause = errors.New("cdp app link bridge connection closed")
		}
		ac.events.close()
		_ = ac.ws.writeFrame(0x8, nil)
		_ = ac.ws.Close()

		ac.pendingMu.Lock()
		ac.closedErr = cause
		for id, ch := range ac.pending {
			ch <- emulRPCResp{err: cause}
			delete(ac.pending, id)
		}
		ac.pendingMu.Unlock()

		close(ac.done)
		if notifyLost && ac.bridge != nil {
			ac.bridge.onConnUnexpectedClose(ac)
		}
	})
}

func (ac *appLinkConn) readLoop() {
	for {
		msg, err := ac.ws.readTextMessage()
		if err != nil {
			ac.closeWithError(err, true)
			return
		}
		var env rpcEnvelope
		if err := json.Unmarshal(msg, &env); err != nil {
			continue
		}
		if env.ID == 0 && env.Method != "" {
			ac.events.push(emulEvent{
				sessionID: env.SessionID,
				method:    env.Method,
				params:    env.Params,
			})
			continue
		}
		if env.ID != 0 {
			var resp emulRPCResp
			if env.Error != nil {
				resp.err = fmt.Errorf("cdp %d: %s", env.Error.Code, env.Error.Message)
			} else {
				resp.result = env.Result
			}
			ac.pendingMu.Lock()
			ch, ok := ac.pending[env.ID]
			if ok {
				delete(ac.pending, env.ID)
			}
			ac.pendingMu.Unlock()
			if ok {
				ch <- resp
			}
		}
	}
}

func (ac *appLinkConn) callRPC(ctx context.Context, sessionID, method string, params any, resultDst any) error {
	id := int(ac.nextID.Add(1))
	ch := make(chan emulRPCResp, 1)

	ac.pendingMu.Lock()
	if ac.closedErr != nil {
		err := ac.closedErr
		ac.pendingMu.Unlock()
		return err
	}
	ac.pending[id] = ch
	ac.pendingMu.Unlock()

	raw, err := json.Marshal(rpcRequest{
		ID:        id,
		Method:    method,
		Params:    params,
		SessionID: sessionID,
	})
	if err != nil {
		ac.pendingMu.Lock()
		delete(ac.pending, id)
		ac.pendingMu.Unlock()
		return err
	}

	if err := ac.ws.writeFrameContext(ctx, 0x1, raw); err != nil {
		ac.pendingMu.Lock()
		delete(ac.pending, id)
		ac.pendingMu.Unlock()
		if ctx.Err() == nil {
			ac.closeWithError(err, true)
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
	case <-ac.done:
		return errors.New("cdp app link bridge connection closed during rpc")
	case <-ctx.Done():
		ac.pendingMu.Lock()
		delete(ac.pending, id)
		ac.pendingMu.Unlock()
		return ctx.Err()
	}
}

func (ac *appLinkConn) registerPageSession(sessionID, targetID string) *appLinkSession {
	ac.sessionsMu.Lock()
	defer ac.sessionsMu.Unlock()
	if existing, ok := ac.bySession[sessionID]; ok {
		if targetID != "" && existing.targetID == "" {
			existing.targetID = targetID
			ac.byTarget[targetID] = sessionID
		}
		return existing
	}
	ps := &appLinkSession{
		sessionID: sessionID,
		targetID:  targetID,
	}
	ac.bySession[sessionID] = ps
	if targetID != "" {
		ac.byTarget[targetID] = sessionID
	}
	return ps
}

func (ac *appLinkConn) unregisterSession(sessionID, targetID string) {
	ac.sessionsMu.Lock()
	defer ac.sessionsMu.Unlock()
	if sessionID != "" {
		if ps, ok := ac.bySession[sessionID]; ok {
			if ps.targetID != "" {
				delete(ac.byTarget, ps.targetID)
			}
			delete(ac.bySession, sessionID)
		}
	}
	if targetID != "" {
		if sid, ok := ac.byTarget[targetID]; ok {
			delete(ac.bySession, sid)
			delete(ac.byTarget, targetID)
		}
	}
}

func (ac *appLinkConn) hasTargetSession(targetID string) bool {
	ac.sessionsMu.Lock()
	_, ok := ac.byTarget[targetID]
	ac.sessionsMu.Unlock()
	return ok
}

func (ac *appLinkConn) targetIDForSession(sessionID string) string {
	ac.sessionsMu.Lock()
	defer ac.sessionsMu.Unlock()
	if ps, ok := ac.bySession[sessionID]; ok && ps != nil {
		return ps.targetID
	}
	return ""
}

func (ac *appLinkConn) snapshotPageSessions() []*appLinkSession {
	ac.sessionsMu.Lock()
	defer ac.sessionsMu.Unlock()
	out := make([]*appLinkSession, 0, len(ac.bySession))
	for _, ps := range ac.bySession {
		out = append(out, ps)
	}
	return out
}

func (ac *appLinkConn) eventLoop() {
	for {
		ev, ok := ac.events.pop()
		if !ok {
			return
		}
		switch ev.method {
		case "Target.attachedToTarget":
			var payload struct {
				SessionID          string `json:"sessionId"`
				WaitingForDebugger bool   `json:"waitingForDebugger"`
				TargetInfo         struct {
					TargetID string `json:"targetId"`
					Type     string `json:"type"`
				} `json:"targetInfo"`
			}
			if err := json.Unmarshal(ev.params, &payload); err != nil || strings.TrimSpace(payload.SessionID) == "" {
				continue
			}
			opCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if payload.TargetInfo.Type != "page" {
				if payload.WaitingForDebugger {
					_ = ac.callRPC(opCtx, payload.SessionID, "Runtime.runIfWaitingForDebugger", nil, nil)
				}
				cancel()
				continue
			}
			ps := ac.registerPageSession(payload.SessionID, payload.TargetInfo.TargetID)
			if ac.bridge != nil && ac.bridge.isEnabled() {
				ac.armMu.Lock()
				_ = ac.armPageSessionLocked(opCtx, ps)
				ac.armMu.Unlock()
			}
			if payload.WaitingForDebugger {
				_ = ac.callRPC(opCtx, payload.SessionID, "Runtime.runIfWaitingForDebugger", nil, nil)
			}
			cancel()

		case "Target.detachedFromTarget":
			var payload struct {
				SessionID string `json:"sessionId"`
				TargetID  string `json:"targetId"`
			}
			if err := json.Unmarshal(ev.params, &payload); err == nil {
				ac.unregisterSession(payload.SessionID, payload.TargetID)
			}

		case "Runtime.bindingCalled":
			var payload struct {
				Name    string `json:"name"`
				Payload string `json:"payload"`
			}
			if err := json.Unmarshal(ev.params, &payload); err != nil || payload.Name != AppLinkOpenBindingName {
				continue
			}
			rawURL := extractAppLinkPayloadURL(payload.Payload)
			if rawURL == "" || ac.bridge == nil || !ac.bridge.isEnabled() {
				continue
			}
			sourceTabID := ac.targetIDForSession(ev.sessionID)
			ac.bridge.enqueueNotification(sourceTabID, rawURL)
		}
	}
}

func extractAppLinkPayloadURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var parsed struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
		return strings.TrimSpace(parsed.URL)
	}
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		return trimmed
	}
	return ""
}

func (ac *appLinkConn) armPageSessionLocked(ctx context.Context, ps *appLinkSession) error {
	if ps == nil || strings.TrimSpace(ps.sessionID) == "" {
		return nil
	}
	sid := ps.sessionID
	script := AppLinkInterceptScript()

	_ = ac.callRPC(ctx, sid, "Page.enable", nil, nil)
	_ = ac.callRPC(ctx, sid, "Runtime.enable", nil, nil)
	if err := ac.callRPC(ctx, sid, "Runtime.addBinding", map[string]any{
		"name": AppLinkOpenBindingName,
	}, nil); err != nil && ac.isClosed() {
		return err
	}

	if !ps.armed || ps.scriptID == "" {
		var addRes struct {
			Identifier string `json:"identifier"`
		}
		if err := ac.callRPC(ctx, sid, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
			"source": script,
		}, &addRes); err != nil {
			if ac.isClosed() {
				return err
			}
		} else {
			ps.scriptID = strings.TrimSpace(addRes.Identifier)
			ps.armed = true
		}
	}

	// Inject into any already-loaded document immediately so open tabs gain interception without reloading.
	_ = ac.callRPC(ctx, sid, "Runtime.evaluate", map[string]any{
		"expression": script,
		"silent":     true,
	}, nil)
	return nil
}

func (ac *appLinkConn) armAllPages(ctx context.Context) error {
	ac.armMu.Lock()
	defer ac.armMu.Unlock()

	var firstErr error
	for _, ps := range ac.snapshotPageSessions() {
		if err := ac.armPageSessionLocked(ctx, ps); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (ac *appLinkConn) disarmAllPages(ctx context.Context) {
	ac.armMu.Lock()
	defer ac.armMu.Unlock()

	const disableExpr = `try{window.__angeAppLinkDisabled=true;}catch(_e){}`
	for _, ps := range ac.snapshotPageSessions() {
		if ps == nil || strings.TrimSpace(ps.sessionID) == "" {
			continue
		}
		if ps.scriptID != "" {
			_ = ac.callRPC(ctx, ps.sessionID, "Page.removeScriptToEvaluateOnNewDocument", map[string]any{
				"identifier": ps.scriptID,
			}, nil)
			ps.scriptID = ""
		}
		ps.armed = false
		_ = ac.callRPC(ctx, ps.sessionID, "Runtime.evaluate", map[string]any{
			"expression": disableExpr,
			"silent":     true,
		}, nil)
		_ = ac.callRPC(ctx, ps.sessionID, "Runtime.removeBinding", map[string]any{
			"name": AppLinkOpenBindingName,
		}, nil)
	}
}

// AppLinkBridge maintains a persistent Browser-level CDP WebSocket per workspace when immersive app-window
// mode is active, intercepting pure-navigation target="_blank" links and dispatching them to the gateway.
type AppLinkBridge struct {
	client             *Client
	reconnectBaseDelay time.Duration

	opMu sync.Mutex

	stateMu      sync.RWMutex
	enabled      bool
	suspended    bool
	closed       bool
	reconnecting bool
	onOpenURL    func(sourceTabID, targetURL string)
	activeConn   *appLinkConn
	stopCh       chan struct{}

	notifyCh chan appLinkNotification
}

// NewAppLinkBridge constructs an AppLinkBridge bound to client.
func NewAppLinkBridge(client *Client) *AppLinkBridge {
	b := &AppLinkBridge{
		client:             client,
		reconnectBaseDelay: defaultReconnectBaseDelay,
		stopCh:             make(chan struct{}),
		notifyCh:           make(chan appLinkNotification, 64),
	}
	go b.notifyLoop()
	return b
}

func (b *AppLinkBridge) notifyLoop() {
	for {
		select {
		case <-b.stopCh:
			return
		case item := <-b.notifyCh:
			b.stateMu.RLock()
			enabled := b.enabled && !b.suspended && !b.closed
			cb := b.onOpenURL
			b.stateMu.RUnlock()
			if enabled && cb != nil {
				cb(item.sourceTabID, item.targetURL)
			}
		}
	}
}

func (b *AppLinkBridge) enqueueNotification(sourceTabID, targetURL string) {
	select {
	case b.notifyCh <- appLinkNotification{sourceTabID: sourceTabID, targetURL: targetURL}:
	case <-b.stopCh:
	default:
	}
}

func (b *AppLinkBridge) isEnabled() bool {
	b.stateMu.RLock()
	ok := b.enabled && !b.suspended && !b.closed
	b.stateMu.RUnlock()
	return ok
}

// IsActive reports whether the bridge is currently enabled and backed by a live Browser-level CDP WebSocket.
func (b *AppLinkBridge) IsActive() bool {
	b.stateMu.RLock()
	defer b.stateMu.RUnlock()
	return b.enabled && !b.suspended && !b.closed && b.activeConn != nil && !b.activeConn.isClosed()
}

// SetReconnectBaseDelay overrides the initial backoff delay used after unexpected WebSocket disconnects (for tests).
func (b *AppLinkBridge) SetReconnectBaseDelay(d time.Duration) {
	b.stateMu.Lock()
	if d > 0 {
		b.reconnectBaseDelay = d
	}
	b.stateMu.Unlock()
}

// Enable ensures pure-navigation target="_blank" link interception is active across all current and future page targets.
func (b *AppLinkBridge) Enable(ctx context.Context, onOpenURL func(sourceTabID, targetURL string)) error {
	b.opMu.Lock()
	defer b.opMu.Unlock()

	b.stateMu.Lock()
	if b.closed {
		b.stateMu.Unlock()
		return errors.New("cdp app link bridge is closed")
	}
	if onOpenURL != nil {
		b.onOpenURL = onOpenURL
	}
	alreadyActive := b.enabled && !b.suspended && b.activeConn != nil && !b.activeConn.isClosed()
	b.enabled = true
	b.suspended = false
	b.stateMu.Unlock()

	if alreadyActive {
		return nil
	}

	if _, err := b.connectAndBootstrapLocked(ctx); err != nil {
		b.scheduleReconnectIfNeeded()
		return err
	}
	return nil
}

// Disable revokesPage.addScriptToEvaluateOnNewDocument, sets window.__angeAppLinkDisabled=true on attached pages,
// and closes the Browser-level CDP WebSocket.
func (b *AppLinkBridge) Disable() {
	b.opMu.Lock()
	defer b.opMu.Unlock()

	b.stateMu.Lock()
	b.enabled = false
	b.suspended = false
	conn := b.activeConn
	b.activeConn = nil
	b.stateMu.Unlock()

	if conn != nil && !conn.isClosed() {
		dCtx, cancel := context.WithTimeout(context.Background(), defaultAppLinkDisarmTimeout)
		conn.disarmAllPages(dCtx)
		cancel()
		conn.closeWithError(errors.New("app link intercept disabled"), false)
	}
}

// Suspend drops the active Browser-level CDP socket without sending disarm RPCs (used before container sleep/Browser.close).
func (b *AppLinkBridge) Suspend() {
	b.opMu.Lock()
	defer b.opMu.Unlock()

	b.stateMu.Lock()
	if b.closed {
		b.stateMu.Unlock()
		return
	}
	b.suspended = true
	conn := b.activeConn
	b.activeConn = nil
	b.stateMu.Unlock()

	if conn != nil {
		conn.closeWithError(errors.New("app link bridge suspended"), false)
	}
}

// Close permanently shuts down the bridge and releases any active CDP WebSocket.
func (b *AppLinkBridge) Close() {
	b.stateMu.Lock()
	if b.closed {
		b.stateMu.Unlock()
		return
	}
	b.closed = true
	b.enabled = false
	b.suspended = true
	conn := b.activeConn
	b.activeConn = nil
	close(b.stopCh)
	b.stateMu.Unlock()

	if conn != nil {
		conn.closeWithError(errors.New("app link bridge closed"), false)
	}
}

func (b *AppLinkBridge) connectAndBootstrapLocked(ctx context.Context) (*appLinkConn, error) {
	if b.client == nil {
		return nil, errors.New("cdp client is nil")
	}
	ver, err := b.client.BrowserVersion(ctx)
	if err != nil {
		return nil, err
	}
	if ver.WebSocketDebuggerURL == "" {
		return nil, errors.New("cdp /json/version missing webSocketDebuggerUrl")
	}

	ws, err := b.client.dialCDPWS(ctx, ver.WebSocketDebuggerURL)
	if err != nil {
		return nil, err
	}
	_ = ws.setDeadline(time.Time{})

	ac := newAppLinkConn(b, ws)

	b.stateMu.Lock()
	if b.closed || b.suspended || !b.enabled {
		b.stateMu.Unlock()
		ac.closeWithError(errors.New("app link bridge disabled or closed during dial"), false)
		return nil, errors.New("cdp app link bridge disabled or closed")
	}
	old := b.activeConn
	b.activeConn = ac
	b.stateMu.Unlock()

	if old != nil && old != ac {
		old.closeWithError(errors.New("superseded by new app link bridge connection"), false)
	}

	if err := ac.callRPC(ctx, "", "Target.setAutoAttach", map[string]any{
		"autoAttach":             true,
		"waitForDebuggerOnStart": false,
		"flatten":                true,
	}, nil); err != nil {
		ac.closeWithError(err, false)
		b.clearConnIfMatch(ac)
		return nil, err
	}

	var targetsRes struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfos"`
	}
	if err := ac.callRPC(ctx, "", "Target.getTargets", nil, &targetsRes); err == nil {
		for _, t := range targetsRes.TargetInfos {
			if t.Type != "page" || strings.TrimSpace(t.TargetID) == "" {
				continue
			}
			if ac.hasTargetSession(t.TargetID) {
				continue
			}
			var attachRes struct {
				SessionID string `json:"sessionId"`
			}
			if aErr := ac.callRPC(ctx, "", "Target.attachToTarget", map[string]any{
				"targetId": t.TargetID,
				"flatten":  true,
			}, &attachRes); aErr == nil && strings.TrimSpace(attachRes.SessionID) != "" {
				ac.registerPageSession(attachRes.SessionID, t.TargetID)
			}
		}
	}

	if err := ac.armAllPages(ctx); err != nil && ac.isClosed() {
		b.clearConnIfMatch(ac)
		return nil, err
	}
	return ac, nil
}

func (b *AppLinkBridge) clearConnIfMatch(ac *appLinkConn) {
	b.stateMu.Lock()
	if b.activeConn == ac {
		b.activeConn = nil
	}
	b.stateMu.Unlock()
}

func (b *AppLinkBridge) onConnUnexpectedClose(ac *appLinkConn) {
	b.stateMu.Lock()
	if b.activeConn == ac {
		b.activeConn = nil
	}
	shouldReconnect := b.enabled && !b.suspended && !b.closed
	b.stateMu.Unlock()

	if shouldReconnect {
		b.scheduleReconnectIfNeeded()
	}
}

func (b *AppLinkBridge) scheduleReconnectIfNeeded() {
	b.stateMu.Lock()
	if b.closed || b.suspended || !b.enabled || b.reconnecting {
		b.stateMu.Unlock()
		return
	}
	b.reconnecting = true
	baseDelay := b.reconnectBaseDelay
	if baseDelay <= 0 {
		baseDelay = defaultReconnectBaseDelay
	}
	stopCh := b.stopCh
	b.stateMu.Unlock()

	go func() {
		delay := baseDelay
		for {
			timer := time.NewTimer(delay)
			select {
			case <-stopCh:
				timer.Stop()
				b.stateMu.Lock()
				b.reconnecting = false
				b.stateMu.Unlock()
				return
			case <-timer.C:
			}

			b.stateMu.RLock()
			stillWanted := b.enabled && !b.suspended && !b.closed
			alreadyAlive := b.activeConn != nil && !b.activeConn.isClosed()
			b.stateMu.RUnlock()
			if !stillWanted || alreadyAlive {
				b.stateMu.Lock()
				b.reconnecting = false
				b.stateMu.Unlock()
				return
			}

			rCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			b.opMu.Lock()
			var err error
			if b.isEnabled() && !b.IsActive() {
				_, err = b.connectAndBootstrapLocked(rCtx)
			}
			b.opMu.Unlock()
			cancel()

			if err == nil {
				b.stateMu.Lock()
				b.reconnecting = false
				b.stateMu.Unlock()
				return
			}
			delay *= 2
			if delay > maxReconnectDelay {
				delay = maxReconnectDelay
			}
		}
	}()
}
