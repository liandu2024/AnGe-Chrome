package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const (
	defaultMediaMuteTimeout       = 1200 * time.Millisecond
	defaultSubframeMuteBudget     = 140 * time.Millisecond
	maxSubframesForMediaTraversal = 16
)

// TabMediaController is an optional capability on Inspector / TabController implementations
// allowing 0ms immediate media mute/pause on tab detach and restoration on F5 reconnect.
type TabMediaController interface {
	SetTabMediaMuted(ctx context.Context, tabID string, muted bool) error
}

// SetTabMediaMuted immediately mutes and pauses (when muted == true) or restores previously detach-silenced
// media elements (when muted == false) inside tabID, including Shadow DOM, same-origin iframes, and
// best-effort cross-origin child frames / OOPiFs within a tight latency budget.
func (c *Client) SetTabMediaMuted(ctx context.Context, tabID string, muted bool) error {
	if !isValidTabID(tabID) {
		return errors.New("invalid tab id")
	}
	opCtx, cancel := context.WithTimeout(ctx, defaultMediaMuteTimeout)
	defer cancel()

	wsURL, err := c.pageWSURL(opCtx, tabID)
	if err != nil {
		return err
	}
	ws, err := c.dialCDPWS(opCtx, wsURL)
	if err != nil {
		return err
	}
	defer func() {
		_ = ws.writeFrame(0x8, nil)
		_ = ws.Close()
	}()

	expr := buildTabMediaMuteJS(muted)
	rpcID := 1
	if err := ws.callRPC(rpcID, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
	}); err != nil {
		return err
	}

	// Best-effort cross-origin subframe & OOPiF coverage within a strict <150ms budget.
	// Any error or timeout on subframes is silently ignored so the main flow stays ultra-fast.
	subDeadline := time.Now().Add(defaultSubframeMuteBudget)
	if dl, ok := opCtx.Deadline(); ok && dl.Before(subDeadline) {
		subDeadline = dl
	}
	if !time.Now().Before(subDeadline) {
		return nil
	}
	_ = ws.setDeadline(subDeadline)

	// 1. In-process cross-origin child frames via Page.getFrameTree + Page.createIsolatedWorld.
	var treeRes struct {
		FrameTree cdpFrameTreeNode `json:"frameTree"`
	}
	rpcID++
	if ftErr := ws.callRPCWithEvents(rpcID, "Page.getFrameTree", nil, &treeRes, nil); ftErr == nil {
		var childFrameIDs []string
		collectChildFrameIDs(&treeRes.FrameTree, true, &childFrameIDs)
		for _, fid := range childFrameIDs {
			if !time.Now().Before(subDeadline) {
				break
			}
			var worldRes struct {
				ExecutionContextID int `json:"executionContextId"`
			}
			rpcID++
			wErr := ws.callRPCWithEvents(rpcID, "Page.createIsolatedWorld", map[string]any{
				"frameId":             fid,
				"worldName":           "ange_media_ctl",
				"grantUniveralAccess": true,
			}, &worldRes, nil)
			if wErr != nil || worldRes.ExecutionContextID == 0 {
				continue
			}
			rpcID++
			_ = ws.callRPC(rpcID, "Runtime.evaluate", map[string]any{
				"expression":    expr,
				"contextId":     worldRes.ExecutionContextID,
				"returnByValue": true,
			})
		}
	}

	// 2. Out-of-process iframe (OOPiF) child targets attached to this page via flattened Target.setAutoAttach.
	if time.Now().Before(subDeadline) {
		var attachedSessions []string
		rpcID++
		aaErr := ws.callRPCWithEvents(rpcID, "Target.setAutoAttach", map[string]any{
			"autoAttach":             true,
			"waitForDebuggerOnStart": false,
			"flatten":                true,
		}, nil, func(method string, params json.RawMessage) {
			if method != "Target.attachedToTarget" {
				return
			}
			var ev struct {
				SessionID  string `json:"sessionId"`
				TargetInfo struct {
					Type string `json:"type"`
				} `json:"targetInfo"`
			}
			if json.Unmarshal(params, &ev) == nil && ev.SessionID != "" && ev.TargetInfo.Type == "iframe" {
				if len(attachedSessions) < maxSubframesForMediaTraversal {
					attachedSessions = append(attachedSessions, ev.SessionID)
				}
			}
		})
		if aaErr == nil {
			for _, sid := range attachedSessions {
				if !time.Now().Before(subDeadline) {
					break
				}
				rpcID++
				_ = callSessionRPC(ws, rpcID, sid, "Runtime.evaluate", map[string]any{
					"expression":    expr,
					"returnByValue": true,
				})
			}
		}
	}

	return nil
}

type cdpFrameTreeNode struct {
	Frame struct {
		ID string `json:"id"`
	} `json:"frame"`
	ChildFrames []cdpFrameTreeNode `json:"childFrames"`
}

func collectChildFrameIDs(node *cdpFrameTreeNode, isRoot bool, dst *[]string) {
	if node == nil || len(*dst) >= maxSubframesForMediaTraversal {
		return
	}
	if !isRoot && node.Frame.ID != "" {
		*dst = append(*dst, node.Frame.ID)
	}
	for i := range node.ChildFrames {
		if len(*dst) >= maxSubframesForMediaTraversal {
			return
		}
		collectChildFrameIDs(&node.ChildFrames[i], false, dst)
	}
}

func callSessionRPC(w *wsConn, id int, sessionID, method string, params any) error {
	raw, err := json.Marshal(rpcRequest{
		ID:        id,
		Method:    method,
		Params:    params,
		SessionID: sessionID,
	})
	if err != nil {
		return err
	}
	if err := w.writeFrame(0x1, raw); err != nil {
		return err
	}
	for {
		msg, err := w.readTextMessage()
		if err != nil {
			return err
		}
		var env rpcEnvelope
		if err := json.Unmarshal(msg, &env); err != nil {
			continue
		}
		if env.ID != id {
			continue
		}
		if env.Error != nil {
			return fmt.Errorf("cdp %s error (%d): %s", method, env.Error.Code, env.Error.Message)
		}
		return nil
	}
}

func buildTabMediaMuteJS(muted bool) string {
	wantMute := "false"
	if muted {
		wantMute = "true"
	}
	// Stores detach-silence markers on both DOM dataset attributes and JS expandos so restoration works
	// across both the main world and newly created isolated worlds in cross-origin iframes.
	return `(function(wantMute){` +
		`var seenDocs=typeof Set==='function'?new Set():[];` +
		`var hasDoc=function(d){if(seenDocs.has)return seenDocs.has(d);for(var i=0;i<seenDocs.length;i++){if(seenDocs[i]===d)return true;}return false;};` +
		`var addDoc=function(d){if(seenDocs.add)seenDocs.add(d);else seenDocs.push(d);};` +
		`var handleEl=function(el){` +
		`if(!el)return;` +
		`try{` +
		`var silenced=(el.__angeDetachSilenced===true)||(el.getAttribute&&el.getAttribute('data-ange-detach-silenced')==='1');` +
		`if(wantMute){` +
		`if(!silenced){` +
		`var origM=Boolean(el.muted);` +
		`var wasP=Boolean(!el.paused&&!el.ended);` +
		`el.__angeOrigMuted=origM;` +
		`el.__angeWasPlaying=wasP;` +
		`el.__angeDetachSilenced=true;` +
		`if(el.setAttribute){` +
		`el.setAttribute('data-ange-orig-muted',origM?'1':'0');` +
		`el.setAttribute('data-ange-was-playing',wasP?'1':'0');` +
		`el.setAttribute('data-ange-detach-silenced','1');` +
		`}` +
		`}` +
		`el.muted=true;` +
		`try{el.pause();}catch(e){}` +
		`}else if(silenced){` +
		`var restoreM=(typeof el.__angeOrigMuted==='boolean')?el.__angeOrigMuted:(el.getAttribute&&el.getAttribute('data-ange-orig-muted')==='1');` +
		`var restoreP=(typeof el.__angeWasPlaying==='boolean')?el.__angeWasPlaying:(el.getAttribute&&el.getAttribute('data-ange-was-playing')==='1');` +
		`delete el.__angeDetachSilenced;delete el.__angeOrigMuted;delete el.__angeWasPlaying;` +
		`if(el.removeAttribute){` +
		`el.removeAttribute('data-ange-detach-silenced');` +
		`el.removeAttribute('data-ange-orig-muted');` +
		`el.removeAttribute('data-ange-was-playing');` +
		`}` +
		`el.muted=Boolean(restoreM);` +
		`if(restoreP){try{var pr=el.play();if(pr&&typeof pr.catch==='function')pr.catch(function(){});}catch(e){}}` +
		`}` +
		`}catch(e){}` +
		`};` +
		`var walkRoot=function(root){` +
		`if(!root||hasDoc(root))return;` +
		`addDoc(root);` +
		`var media=[];` +
		`try{media=root.querySelectorAll?root.querySelectorAll('audio,video'):[];}catch(e){}` +
		`for(var i=0;i<media.length;i++){handleEl(media[i]);}` +
		`var all=[];` +
		`try{all=root.querySelectorAll?root.querySelectorAll('*'):[];}catch(e){}` +
		`for(var j=0;j<all.length;j++){` +
		`var node=all[j];` +
		`if(node&&node.shadowRoot){walkRoot(node.shadowRoot);}` +
		`var tag=node&&node.tagName?String(node.tagName).toUpperCase():'';` +
		`if(tag==='IFRAME'||tag==='FRAME'){` +
		`try{if(node.contentDocument)walkRoot(node.contentDocument);}catch(e){}` +
		`}` +
		`}` +
		`};` +
		`if(typeof document!=='undefined'&&document){walkRoot(document);}` +
		`return true;` +
		`})(` + wantMute + `);`
}
