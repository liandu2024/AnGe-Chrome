package cdp

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ange-chrome/internal/testpipe"
)

func makeCDPTestURL(scheme, host, path string) string {
	return (&url.URL{Scheme: scheme, Host: host, Path: path}).String()
}

func resolveNodeBinaryForCDPTest(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("node"); err == nil && p != "" {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cand := filepath.Join(home, ".local", "bin", "node")
		if fi, sErr := os.Stat(cand); sErr == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return cand
		}
	}
	t.Skip("node not found on PATH")
	return ""
}

func TestAppLinkInterceptScriptInNodeVM(t *testing.T) {
	nodeBin := resolveNodeBinaryForCDPTest(t)
	scriptJSON, err := json.Marshal(AppLinkInterceptScript())
	if err != nil {
		t.Fatalf("json.Marshal script: %v", err)
	}

	harness := `
const assert = require('assert');
const vm = require('vm');
const scriptSrc = ` + string(scriptJSON) + `;
const BASE_VID = ['https:', '', 'videohost.test', ''].join('/');
const BASE_NEWS = ['https:', '', 'newshost.test', 'list', ''].join('/');
const AUTH_LOGIN = ['https:', '', 'authhost.test', 'login'].join('/');
const SEARCH_U = ['https:', '', 'search.videohost.test', 'all?keyword=test'].join('/');
const GOOGLE_OAUTH_U = ['https:', '', 'accounts.google.com', 'o', 'oauth2', 'v2', 'auth'].join('/') + '?client_id=abc&redirect_uri=' + encodeURIComponent(['https:', '', 'app.test', 'cb'].join('/'));
const GENERIC_OAUTH_U = ['https:', '', 'example.test', 'oauth', 'authorize?response_type=code'].join('/');
const PASSPORT_U = ['https:', '', 'passport.videohost.test', 'login'].join('/');
const WECHAT_OAUTH_U = ['https:', '', 'open.weixin.qq.com', 'connect', 'qrconnect'].join('/');
const AD_BG_U = ['https:', '', 'ad.example.test', 'pop'].join('/');

function createEnv(baseURI, baseTarget) {
  const listeners = { click: [], auxclick: [] };
  const captureListeners = {};
  const emitted = [];
  const nativeOpens = [];
  const navigatorObj = {};

  const document = {
    baseURI: baseURI || BASE_VID,
    querySelector(sel) {
      if (sel === 'base[target]' && baseTarget) {
        return { getAttribute: (k) => (k === 'target' ? baseTarget : null) };
      }
      return null;
    },
  };

  const windowObj = {
    location: { href: document.baseURI },
    document,
    navigator: navigatorObj,
    __angeOpenAppTab(payload) {
      emitted.push(JSON.parse(payload));
    },
    addEventListener(type, fn, capture) {
      if (capture) {
        if (!captureListeners[type]) captureListeners[type] = [];
        captureListeners[type].push(fn);
        return;
      }
      if (!listeners[type]) listeners[type] = [];
      listeners[type].push(fn);
    },
    open(u, target, features) {
      nativeOpens.push({ u, target, features });
      return { mockWindow: true };
    },
  };

  const ctx = { window: windowObj, document, navigator: navigatorObj, URL, JSON, Date };
  vm.runInNewContext(scriptSrc, ctx);

  function setUserActivation(isActive) {
    if (isActive === null || isActive === undefined) {
      delete navigatorObj.userActivation;
    } else {
      navigatorObj.userActivation = { isActive: Boolean(isActive) };
    }
  }

  function makeAnchor(attrs) {
    const map = Object.assign({}, attrs);
    return {
      tagName: 'A',
      hasAttribute: (k) => Object.prototype.hasOwnProperty.call(map, k),
      getAttribute: (k) => (Object.prototype.hasOwnProperty.call(map, k) ? map[k] : null),
      setAttribute: (k, v) => { map[k] = String(v); },
    };
  }

  function dispatch(type, path, opts) {
    let prevented = Boolean(opts && opts.defaultPrevented);
    const ev = Object.assign({
      isTrusted: true,
      button: type === 'auxclick' ? 1 : 0,
      ctrlKey: false,
      metaKey: false,
      shiftKey: false,
      altKey: false,
      target: path[0] || null,
      composedPath: () => path,
      preventDefault() { prevented = true; },
    }, opts || {});
    Object.defineProperty(ev, 'defaultPrevented', {
      get: () => prevented,
    });
    for (const fn of (captureListeners[type] || [])) {
      fn(ev);
    }
    if (opts && typeof opts.siteBubbleHook === 'function') {
      opts.siteBubbleHook(ev);
    }
    for (const fn of (listeners[type] || [])) {
      fn(ev);
    }
    return { prevented };
  }

  return { ctx, windowObj, listeners, captureListeners, emitted, nativeOpens, setUserActivation, makeAnchor, dispatch };
}

// 1. Trusted left-click on <a href="/video/BV1xx" target="_blank"> inside nested child / Shadow DOM composedPath
const env1 = createEnv(BASE_VID, '');
assert.strictEqual(env1.listeners.click.length, 1, 'link click listener must be registered in bubble phase');
assert.strictEqual(env1.listeners.auxclick.length, 1, 'auxclick listener must be registered in bubble phase');
const imgChild = { tagName: 'IMG' };
const cardAnchor = env1.makeAnchor({ href: '/video/BV1xx?spm=123', target: '_blank' });
let res = env1.dispatch('click', [imgChild, cardAnchor]);
assert.strictEqual(res.prevented, true, 'pure target=_blank link click must preventDefault');
assert.strictEqual(env1.emitted.length, 1);
assert.strictEqual(env1.emitted[0].url, BASE_VID + 'video/BV1xx?spm=123');

// 2. Site click handler dynamically rewrites href in bubble phase before window listener runs
const dynAnchor = env1.makeAnchor({ href: '/track?id=1', target: '_BLANK' });
res = env1.dispatch('click', [dynAnchor], {
  siteBubbleHook() { dynAnchor.setAttribute('href', BASE_VID + 'video/BV2yy'); },
});
assert.strictEqual(res.prevented, true);
assert.strictEqual(env1.emitted[1].url, BASE_VID + 'video/BV2yy');

// 3. Site click handler calls e.preventDefault() -> link click listener must NOT double-emit
res = env1.dispatch('click', [cardAnchor], {
  siteBubbleHook(e) { e.preventDefault(); },
});
assert.strictEqual(env1.emitted.length, 2, 'defaultPrevented click must not emit from anchor listener');

// 4. Safety exclusions: untrusted click, Ctrl/Cmd/Shift/Alt shortcuts, download, rel="opener", target="_self", non-http schemes
env1.dispatch('click', [cardAnchor], { isTrusted: false });
env1.dispatch('click', [cardAnchor], { ctrlKey: true });
env1.dispatch('click', [cardAnchor], { metaKey: true });
env1.dispatch('click', [cardAnchor], { shiftKey: true });
env1.dispatch('click', [cardAnchor], { altKey: true });
env1.dispatch('click', [env1.makeAnchor({ href: '/archive.zip', target: '_blank', download: '' })]);
env1.dispatch('click', [env1.makeAnchor({ href: '/oauth/callback', target: '_blank', rel: 'noopener Opener' })]);
env1.dispatch('click', [env1.makeAnchor({ href: '/same-tab', target: '_self' })]);
env1.dispatch('click', [env1.makeAnchor({ href: 'javascript:void(0)', target: '_blank' })]);
env1.dispatch('click', [env1.makeAnchor({ href: 'mailto:hi@test.local', target: '_blank' })]);
assert.strictEqual(env1.emitted.length, 2, 'safety-excluded clicks must never be intercepted');

// 5. <base target="_blank"> applies when anchor has no target, but NOT when anchor specifies target="_self"
const envBase = createEnv(BASE_NEWS, '_blank');
res = envBase.dispatch('click', [envBase.makeAnchor({ href: 'item-42.html' })]);
assert.strictEqual(res.prevented, true);
assert.strictEqual(envBase.emitted.length, 1);
assert.strictEqual(envBase.emitted[0].url, BASE_NEWS + 'item-42.html');
res = envBase.dispatch('click', [envBase.makeAnchor({ href: 'self.html', target: '_self' })]);
assert.strictEqual(res.prevented, false);
assert.strictEqual(envBase.emitted.length, 1);

// 6. Trusted middle-click (auxclick button===1) intercepts non-download http(s) links, ignores download
res = env1.dispatch('auxclick', [env1.makeAnchor({ href: '/read/cv999' })], { button: 1 });
assert.strictEqual(res.prevented, true);
assert.strictEqual(env1.emitted.length, 3);
assert.strictEqual(env1.emitted[2].url, BASE_VID + 'read/cv999');
res = env1.dispatch('auxclick', [env1.makeAnchor({ href: '/file.bin', download: 'file.bin' })], { button: 1 });
assert.strictEqual(res.prevented, false);
assert.strictEqual(env1.emitted.length, 3);

// 7a. Explicit noopener window.open returns null per HTML spec
const wNoop = env1.windowObj.open('/bangumi/play/ep1', '_blank', 'noopener,noreferrer');
assert.strictEqual(wNoop, null, 'intercepted noopener window.open must return null per HTML spec');
assert.strictEqual(env1.emitted.length, 4);
assert.strictEqual(env1.emitted[3].url, BASE_VID + 'bangumi/play/ep1');
assert.strictEqual(env1.nativeOpens.length, 0);

// 7b. Plain window.open without explicit noopener (Toutiao card e.preventDefault() + window.open(url, "", "") & Bilibili search)
// First test capture-phase gesture fallback (when navigator.userActivation is undefined):
env1.setUserActivation(null);
let wToutiao = null;
env1.dispatch('click', [{ tagName: 'DIV' }], {
  siteBubbleHook(e) {
    e.preventDefault();
    wToutiao = env1.windowObj.open('/video/123/?log_from=abc');
  },
});
assert.ok(wToutiao && wToutiao.closed === false && typeof wToutiao.focus === 'function' && typeof wToutiao.postMessage === 'function',
  'intercepted plain window.open must return non-falsy window stub');
assert.strictEqual(env1.emitted.length, 5);
assert.strictEqual(env1.emitted[4].url, BASE_VID + 'video/123/?log_from=abc');

// Next test navigator.userActivation.isActive === true for Bilibili search & _blank calls:
env1.setUserActivation(true);
const wBiliSearch = env1.windowObj.open(SEARCH_U, '', '');
assert.ok(wBiliSearch && wBiliSearch.closed === false && typeof wBiliSearch.close === 'function');
assert.strictEqual(env1.emitted.length, 6);
assert.strictEqual(env1.emitted[5].url, SEARCH_U);

const wPlainBlank = env1.windowObj.open(BASE_VID + 'article/42', '_blank');
assert.ok(wPlainBlank && wPlainBlank.closed === false && typeof wPlainBlank.blur === 'function');
assert.strictEqual(env1.emitted.length, 7);
assert.strictEqual(env1.emitted[6].url, BASE_VID + 'article/42');
assert.strictEqual(env1.nativeOpens.length, 0);

// 7c. Mandatory pass-throughs to native window.open (MUST NOT intercept):
// - Empty URL & about:blank
assert.deepStrictEqual(env1.windowObj.open('', '_blank'), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open('about:blank'), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open('', '_blank', 'noopener'), { mockWindow: true });
// - Named window target & _self / _top / _parent
assert.deepStrictEqual(env1.windowObj.open(BASE_VID + 'x', 'named_win'), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open(BASE_VID + 'x', '_self'), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open(BASE_VID + 'x', '_top'), { mockWindow: true });
// - Popup sizing / window chrome / opener features
assert.deepStrictEqual(env1.windowObj.open(AUTH_LOGIN, '_blank', 'width=600,height=700'), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open(AUTH_LOGIN, '_blank', 'noopener,width=520,height=640'), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open(AUTH_LOGIN, '_blank', 'noopener,popup=yes'), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open(BASE_VID + 'x', '_blank', 'popup'), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open(BASE_VID + 'x', '_blank', 'opener'), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open(BASE_VID + 'x', '_blank', 'noopener=0'), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open(BASE_VID + 'x', '_blank', 'left=80,top=60,menubar=no'), { mockWindow: true });
// - OAuth / SSO / Login popup URLs (even with userActivation.isActive === true and no features!)
assert.deepStrictEqual(env1.windowObj.open(GOOGLE_OAUTH_U, '_blank'), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open(GENERIC_OAUTH_U, '_blank'), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open(PASSPORT_U, '_blank'), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open(WECHAT_OAUTH_U, '_blank'), { mockWindow: true });
// - Background timer without user activation (non-noopener)
env1.setUserActivation(false);
assert.deepStrictEqual(env1.windowObj.open(AD_BG_U), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open(AD_BG_U, '_blank'), { mockWindow: true });

assert.strictEqual(env1.nativeOpens.length, 19, 'all excluded window.open calls must delegate to native window.open');
assert.strictEqual(env1.emitted.length, 7);

// 8. Hot disable (__angeAppLinkDisabled = true) immediately stops interception; re-running script re-enables without duplicate listeners
env1.setUserActivation(true);
env1.windowObj.__angeAppLinkDisabled = true;
res = env1.dispatch('click', [cardAnchor]);
assert.strictEqual(res.prevented, false);
assert.deepStrictEqual(env1.windowObj.open('/bangumi/play/ep2', '_blank', 'noopener'), { mockWindow: true });
assert.deepStrictEqual(env1.windowObj.open('/bangumi/play/ep3'), { mockWindow: true });
assert.strictEqual(env1.emitted.length, 7);

const clickCountBefore = env1.listeners.click.length;
const captureClickCountBefore = (env1.captureListeners.click || []).length;
vm.runInNewContext(scriptSrc, env1.ctx);
assert.strictEqual(env1.listeners.click.length, clickCountBefore, 're-evaluating script must not add duplicate bubble listeners');
assert.strictEqual((env1.captureListeners.click || []).length, captureClickCountBefore, 're-evaluating script must not add duplicate capture listeners');
res = env1.dispatch('click', [cardAnchor]);
assert.strictEqual(res.prevented, true);
assert.strictEqual(env1.emitted.length, 8);
`
	cmd := exec.Command(nodeBin, "-e", harness)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("Node VM test of AppLinkInterceptScript failed: %v\n%s", runErr, string(out))
	}
}

func TestAppLinkBridgeCDPLifecycleAndBindingOverTestPipe(t *testing.T) {
	var (
		mu       sync.Mutex
		calls    []recordedCDPCall
		wsConn   net.Conn
		wsWriteM sync.Mutex
	)
	wsDebuggerAddr := makeCDPTestURL("ws", "127.0.0.1:9222", "/devtools/browser/fake-applink")
	targetExistingURL := makeCDPTestURL("https", "example.com", "/video/1")
	targetNewURL := makeCDPTestURL("https", "example.com", "/video/2")

	sendServerEvent := func(v any) {
		raw, _ := json.Marshal(v)
		mu.Lock()
		c := wsConn
		mu.Unlock()
		if c == nil {
			t.Fatal("active mock CDP WebSocket connection is nil")
		}
		wsWriteM.Lock()
		defer wsWriteM.Unlock()
		if err := testWriteServerWSFrame(c, 0x1, raw); err != nil {
			t.Fatalf("testWriteServerWSFrame: %v", err)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Browser":              "Chrome/159.0.0.0",
			"webSocketDebuggerUrl": wsDebuggerAddr,
		})
	})
	mux.HandleFunc("/devtools/browser/fake-applink", func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		accept := computeWSAccept(r.Header.Get("Sec-WebSocket-Key"))
		_, _ = io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n")
		_ = rw.Flush()

		mu.Lock()
		wsConn = conn
		mu.Unlock()

		reply := func(v any) {
			raw, _ := json.Marshal(v)
			wsWriteM.Lock()
			_ = testWriteServerWSFrame(conn, 0x1, raw)
			wsWriteM.Unlock()
		}

		for {
			op, payload, rErr := testReadClientWSFrame(rw.Reader)
			if rErr != nil || op == 0x8 {
				_ = conn.Close()
				return
			}
			if op != 0x1 {
				continue
			}
			var req struct {
				ID        int            `json:"id"`
				SessionID string         `json:"sessionId"`
				Method    string         `json:"method"`
				Params    map[string]any `json:"params"`
			}
			if json.Unmarshal(payload, &req) != nil {
				continue
			}
			mu.Lock()
			calls = append(calls, recordedCDPCall{
				SessionID: req.SessionID,
				Method:    req.Method,
				Params:    req.Params,
			})
			mu.Unlock()

			switch req.Method {
			case "Target.getTargets":
				reply(map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"targetInfos": []map[string]string{
							{"targetId": "app_tab_existing", "type": "page"},
							{"targetId": "sw_worker_1", "type": "service_worker"},
						},
					},
				})
			case "Target.attachToTarget":
				tid, _ := req.Params["targetId"].(string)
				sid := "sess_" + tid
				reply(map[string]any{
					"id":     req.ID,
					"result": map[string]any{"sessionId": sid},
				})
			case "Page.addScriptToEvaluateOnNewDocument":
				reply(map[string]any{
					"id":        req.ID,
					"sessionId": req.SessionID,
					"result":    map[string]any{"identifier": "script_" + req.SessionID},
				})
			default:
				resp := map[string]any{"id": req.ID, "result": map[string]any{}}
				if req.SessionID != "" {
					resp["sessionId"] = req.SessionID
				}
				reply(resp)
			}
		}
	})

	srv := testpipe.NewServer(mux)
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)
	defer cli.Close()

	type linkEvent struct {
		tabID string
		url   string
	}
	gotCh := make(chan linkEvent, 8)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := cli.EnableAppLinkIntercept(ctx, func(sourceTabID, targetURL string) {
		gotCh <- linkEvent{tabID: sourceTabID, url: targetURL}
	}); err != nil {
		t.Fatalf("EnableAppLinkIntercept: %v", err)
	}
	if !cli.AppLinks().IsActive() {
		t.Fatal("expected AppLinks().IsActive() == true after EnableAppLinkIntercept")
	}

	rawExistingPayload, _ := json.Marshal(map[string]string{"url": targetExistingURL})
	sendServerEvent(map[string]any{
		"sessionId": "sess_app_tab_existing",
		"method":    "Runtime.bindingCalled",
		"params": map[string]any{
			"name":    AppLinkOpenBindingName,
			"payload": string(rawExistingPayload),
		},
	})

	select {
	case ev := <-gotCh:
		if ev.tabID != "app_tab_existing" || ev.url != targetExistingURL {
			t.Fatalf("unexpected binding callback event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for binding callback on existing page")
	}

	// Simulate auto-attach of a newly spawned --app window tab and emit bindingCalled from it
	sendServerEvent(map[string]any{
		"method": "Target.attachedToTarget",
		"params": map[string]any{
			"sessionId":          "sess_app_tab_new",
			"waitingForDebugger": false,
			"targetInfo": map[string]any{
				"targetId": "app_tab_new",
				"type":     "page",
			},
		},
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		armedNew := false
		for _, c := range calls {
			if c.SessionID == "sess_app_tab_new" && c.Method == "Page.addScriptToEvaluateOnNewDocument" {
				armedNew = true
				break
			}
		}
		mu.Unlock()
		if armedNew {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	rawNewPayload, _ := json.Marshal(map[string]string{"url": targetNewURL})
	sendServerEvent(map[string]any{
		"sessionId": "sess_app_tab_new",
		"method":    "Runtime.bindingCalled",
		"params": map[string]any{
			"name":    AppLinkOpenBindingName,
			"payload": string(rawNewPayload),
		},
	})
	select {
	case ev := <-gotCh:
		if ev.tabID != "app_tab_new" || ev.url != targetNewURL {
			t.Fatalf("unexpected binding callback on newly attached page: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for binding callback on newly attached page")
	}

	// DisableAppLinkIntercept must remove scripts, set __angeAppLinkDisabled=true, and deactivate bridge
	cli.DisableAppLinkIntercept()
	if cli.AppLinks().IsActive() {
		t.Fatal("expected AppLinks().IsActive() == false after DisableAppLinkIntercept")
	}

	mu.Lock()
	var removedScripts int
	var disabledEvals int
	for _, c := range calls {
		if c.Method == "Page.removeScriptToEvaluateOnNewDocument" {
			removedScripts++
		}
		if c.Method == "Runtime.evaluate" {
			if expr, _ := c.Params["expression"].(string); strings.Contains(expr, "__angeAppLinkDisabled=true") {
				disabledEvals++
			}
		}
	}
	mu.Unlock()
	if removedScripts < 2 || disabledEvals < 2 {
		t.Fatalf("expected script removal & disable eval on both attached sessions, got removed=%d disabled=%d", removedScripts, disabledEvals)
	}
}

func TestEnsureWindowMaximizedAndCreateAppWindowTabColdStartBoundsRetry(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"
	var boundsAttempts atomic.Int32
	var setMaximizedCalls atomic.Int32
	wsBoundsAddr := makeCDPTestURL("ws", "127.0.0.1:9222", "/devtools/browser/fake-bounds")

	cdpMux := http.NewServeMux()
	cdpMux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Browser":              "Chrome/159.0.0.0",
			"webSocketDebuggerUrl": wsBoundsAddr,
		})
	})
	cdpMux.HandleFunc("/json/activate/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Target activated"))
	})
	cdpMux.HandleFunc("/devtools/browser/fake-bounds", func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		accept := computeWSAccept(r.Header.Get("Sec-WebSocket-Key"))
		_, _ = io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n")
		_ = rw.Flush()

		for {
			op, payload, rErr := testReadClientWSFrame(rw.Reader)
			if rErr != nil || op == 0x8 {
				_ = conn.Close()
				return
			}
			if op != 0x1 {
				continue
			}
			var req struct {
				ID     int            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(payload, &req) != nil {
				continue
			}
			switch req.Method {
			case "Browser.getWindowForTarget":
				n := boundsAttempts.Add(1)
				if n <= 2 {
					raw, _ := json.Marshal(map[string]any{
						"id":    req.ID,
						"error": map[string]any{"code": -32000, "message": "No window for target"},
					})
					_ = testWriteServerWSFrame(conn, 0x1, raw)
					continue
				}
				raw, _ := json.Marshal(map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"windowId": 42,
						"bounds":   map[string]any{"width": 1280, "height": 800, "windowState": "normal"},
					},
				})
				_ = testWriteServerWSFrame(conn, 0x1, raw)
			case "Browser.setWindowBounds":
				setMaximizedCalls.Add(1)
				raw, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
				_ = testWriteServerWSFrame(conn, 0x1, raw)
			default:
				raw, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
				_ = testWriteServerWSFrame(conn, 0x1, raw)
			}
		}
	})

	cdpPipe := testpipe.NewServer(cdpMux)
	defer cdpPipe.Close()

	launcherPipe := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Nonce string `json:"nonce"`
			Theme string `json:"theme"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		blankU := (&url.URL{
			Scheme:   "http",
			Host:     "127.0.0.1:9224",
			Path:     "/blank",
			RawQuery: "n=" + body.Nonce + "&theme=" + body.Theme,
		}).String()
		_ = json.NewEncoder(w).Encode(map[string]string{
			"tabId": "fresh_app_target_1",
			"url":   blankU,
			"title": "about:blank",
		})
	}))
	defer launcherPipe.Close()

	cli := NewClientWithDialer("ange-u:9223", true, func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "ange-u:9224" {
			return launcherPipe.Listener.DialContext(ctx, network, addr)
		}
		return cdpPipe.Listener.DialContext(ctx, network, addr)
	})
	defer cli.Close()
	cli.SetAppLauncher("ange-u:9224", token)

	tab, err := cli.CreateAppWindowTab(context.Background(), "dark")
	if err != nil {
		t.Fatalf("CreateAppWindowTab: %v", err)
	}
	if tab.ID != "fresh_app_target_1" {
		t.Fatalf("unexpected tab: %+v", tab)
	}
	if boundsAttempts.Load() < 3 || setMaximizedCalls.Load() < 1 {
		t.Fatalf("expected CreateAppWindowTab to retry GetWindowBounds 3 times and maximize normal window, attempts=%d setMax=%d",
			boundsAttempts.Load(), setMaximizedCalls.Load())
	}

	// Reset counters and verify EnsureWindowMaximized directly performs the 3x40ms cold-start retry as well
	boundsAttempts.Store(0)
	setMaximizedCalls.Store(0)
	if err := cli.EnsureWindowMaximized(context.Background(), "fresh_app_target_2"); err != nil {
		t.Fatalf("EnsureWindowMaximized after 2 transient failures: %v", err)
	}
	if boundsAttempts.Load() != 3 || setMaximizedCalls.Load() != 1 {
		t.Fatalf("expected EnsureWindowMaximized 3 bounds attempts & 1 setWindowBounds call, got attempts=%d setMax=%d",
			boundsAttempts.Load(), setMaximizedCalls.Load())
	}
}
