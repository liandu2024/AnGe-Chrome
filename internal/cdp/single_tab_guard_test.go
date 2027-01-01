package cdp

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ange-chrome/internal/testpipe"
)

func TestSingleTabInterceptScriptInNodeVM(t *testing.T) {
	nodeBin := resolveNodeBinaryForCDPTest(t)
	scriptJSON, err := json.Marshal(SingleTabInterceptScript())
	if err != nil {
		t.Fatalf("json.Marshal script: %v", err)
	}

	harness := `
const assert = require('assert');
const vm = require('vm');
const scriptSrc = ` + string(scriptJSON) + `;

const BASE_URI = ['https:', '', 'portal.test', 'dashboard', ''].join('/');
const DOC_URL = ['https:', '', 'portal.test', 'docs', 'guide'].join('/');
const OAUTH_URL = ['https:', '', 'accounts.google.com', 'o', 'oauth2', 'v2', 'auth?client_id=xyz&response_type=code'].join('/');
const PAY_URL = ['https:', '', 'pay.portal.test', 'checkout?order=99'].join('/');
const REPLACE_URL = ['https:', '', 'pay.portal.test', 'replaced'].join('/');
const DOWNLOAD_URL = ['https:', '', 'portal.test', 'files', 'report.pdf'].join('/');

function createEnv(opts = {}) {
  const listeners = {};
  const captureListeners = {};
  const assigned = [];
  const replaced = [];
  const nativeOpens = [];
  const bindingCalls = [];
  const inPageFrames = new Set(opts.inPageFrames || []);

  function HTMLFormElement() {}
  const submittedForms = [];
  HTMLFormElement.prototype.submit = function() {
    submittedForms.push({ target: this.getAttribute('target') || this.target || '', action: this.action || '', method: this.method || 'GET' });
  };
  HTMLFormElement.prototype.requestSubmit = function(submitter) {
    submittedForms.push({
      target: this.getAttribute('target') || this.target || '',
      formtarget: submitter && submitter.getAttribute ? (submitter.getAttribute('formtarget') || '') : '',
      action: this.action || '',
      method: this.method || 'GET',
    });
  };

  const document = {
    baseURI: opts.baseURI || BASE_URI,
    querySelector(sel) {
      if (sel === 'base[target]' && opts.baseTarget) {
        return { getAttribute: (k) => (k === 'target' ? opts.baseTarget : null) };
      }
      return null;
    },
    querySelectorAll(sel) {
      if (sel.indexOf('iframe') !== -1) {
        return Array.from(inPageFrames).map((name) => ({
          getAttribute: (k) => (k === 'name' ? name : null),
        }));
      }
      return [];
    },
  };

  const loc = {
    href: document.baseURI,
    assign(u) { assigned.push(u); loc.href = u; },
    replace(u) { replaced.push(u); loc.href = u; },
  };

  const windowObj = {
    location: loc,
    document,
    HTMLFormElement,
    __angeSingleTabNavigate(payload) {
      bindingCalls.push(JSON.parse(payload));
    },
    addEventListener(type, fn, capture) {
      const bucket = capture ? captureListeners : listeners;
      if (!bucket[type]) bucket[type] = [];
      bucket[type].push(fn);
    },
    open(u, target, features) {
      nativeOpens.push({ u, target, features });
      return { nativePopup: true };
    },
  };
  windowObj.top = windowObj;

  const ctx = { window: windowObj, document, HTMLFormElement, URL, JSON, Date };
  vm.runInNewContext(scriptSrc, ctx);

  function makeElement(tag, attrs = {}) {
    const map = Object.assign({}, attrs);
    const el = Object.create(tag.toUpperCase() === 'FORM' ? HTMLFormElement.prototype : Object.prototype);
    el.tagName = tag.toUpperCase();
    el.hasAttribute = (k) => Object.prototype.hasOwnProperty.call(map, k);
    el.getAttribute = (k) => (Object.prototype.hasOwnProperty.call(map, k) ? map[k] : null);
    el.setAttribute = (k, v) => { map[k] = String(v); el[k] = String(v); };
    for (const [k, v] of Object.entries(map)) {
      el[k] = v;
    }
    return el;
  }

  function dispatch(type, path, evOpts = {}) {
    let prevented = Boolean(evOpts.defaultPrevented);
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
      stopPropagation() {},
      stopImmediatePropagation() {},
    }, evOpts);
    Object.defineProperty(ev, 'defaultPrevented', { get: () => prevented });
    for (const fn of (captureListeners[type] || [])) fn(ev);
    for (const fn of (listeners[type] || [])) fn(ev);
    return prevented;
  }

  return { ctx, windowObj, assigned, replaced, nativeOpens, bindingCalls, submittedForms, makeElement, dispatch };
}

// 1. Strict Scheme A: ALL window.open calls (including OAuth/SSO & width/height/popup small popups) redirect in-place!
{
  const env = createEnv({ inPageFrames: ['inline_preview'] });
  const wOAuth = env.windowObj.open(OAUTH_URL, 'google_sso', 'width=500,height=620,popup=1');
  assert.strictEqual(env.nativeOpens.length, 0, 'OAuth popup must NOT invoke native window.open');
  assert.deepStrictEqual(env.assigned, [OAUTH_URL], 'OAuth popup must navigate current tab in-place');
  assert.ok(wOAuth && typeof wOAuth.focus === 'function' && typeof wOAuth.close === 'function', 'must return safe proxy stub');
  wOAuth.focus();
  wOAuth.blur();
  assert.strictEqual(wOAuth.closed, false);
  wOAuth.close();
  assert.strictEqual(wOAuth.closed, true);

  // window.open targeting an actual in-page <iframe name="inline_preview"> is preserved inside that iframe
  env.windowObj.open(DOC_URL, 'inline_preview');
  assert.strictEqual(env.nativeOpens.length, 1, 'in-page named iframe window.open must pass through to frame');
}

// 2. Async window.open('', '_blank') followed by w.location.href / w.location / .assign / .replace
{
  const env = createEnv();
  const w = env.windowObj.open('', '_blank');
  assert.ok(w !== null && typeof w === 'object', 'async window.open("", "_blank") must never return null');
  assert.strictEqual(env.nativeOpens.length, 0, 'async blank window.open must not open native tab');
  assert.strictEqual(env.assigned.length, 0, 'blank initial open must not navigate to about:blank');
  w.document.write('<p>Redirecting...</p>');
  w.location.href = PAY_URL;
  assert.deepStrictEqual(env.assigned, [PAY_URL], 'setting w.location.href must forward to window.location.assign');

  const w2 = env.windowObj.open('about:blank', 'checkout_popup', 'width=400,height=400');
  w2.location.replace(REPLACE_URL);
  assert.deepStrictEqual(env.replaced, [REPLACE_URL], 'w.location.replace must forward to window.location.replace');

  const w3 = env.windowObj.open('', '_blank');
  w3.location = DOC_URL;
  assert.strictEqual(env.assigned[env.assigned.length - 1], DOC_URL, 'assigning w.location directly must forward to window.location.assign');
}

// 3. <a target="_blank">, Shadow DOM composedPath, non-iframe named target, middle-click auxclick, Ctrl/Meta/Shift+Click, exclusions
{
  const env = createEnv({ inPageFrames: ['inner_frame'] });

  const span = env.makeElement('SPAN');
  const aBlank = env.makeElement('A', { href: '/docs/guide', target: '_blank', rel: 'opener' });
  assert.strictEqual(env.dispatch('click', [span, aBlank]), true);
  assert.strictEqual(env.assigned.pop(), DOC_URL);

  const aNamed = env.makeElement('A', { href: PAY_URL, target: 'external_tab' });
  assert.strictEqual(env.dispatch('click', [aNamed]), true);
  assert.strictEqual(env.assigned.pop(), PAY_URL);

  const aInFrame = env.makeElement('A', { href: DOC_URL, target: 'inner_frame' });
  assert.strictEqual(env.dispatch('click', [aInFrame]), false);
  assert.strictEqual(env.assigned.length, 0);

  const aNormal = env.makeElement('A', { href: DOC_URL });
  assert.strictEqual(env.dispatch('auxclick', [aNormal], { button: 1 }), true);
  assert.strictEqual(env.assigned.pop(), DOC_URL);

  for (const mod of [{ ctrlKey: true }, { metaKey: true }, { shiftKey: true }]) {
    assert.strictEqual(env.dispatch('click', [aNormal], mod), true);
    assert.strictEqual(env.assigned.pop(), DOC_URL);
  }

  const aDownload = env.makeElement('A', { href: DOWNLOAD_URL, target: '_blank', download: 'report.pdf' });
  assert.strictEqual(env.dispatch('click', [aDownload]), false);
  const aJs = env.makeElement('A', { href: 'javascript:void(0)', target: '_blank' });
  assert.strictEqual(env.dispatch('click', [aJs]), false);
  assert.strictEqual(env.dispatch('click', [aNormal], { altKey: true }), false);
  assert.strictEqual(env.assigned.length, 0);
}

// 4. <form target="_blank" method="POST"> & <button formtarget="_blank"> & programmatic form.submit()
{
  const env = createEnv();
  const form = env.makeElement('FORM', { action: PAY_URL, method: 'POST', target: '_blank' });
  const btn = env.makeElement('BUTTON', { type: 'submit', formtarget: 'popup_pay' });
  env.dispatch('click', [btn, form]);
  env.dispatch('submit', [form], { submitter: btn });
  assert.strictEqual(form.getAttribute('target'), '_self', 'form target must be rewritten to _self before POST submit');
  assert.strictEqual(btn.getAttribute('formtarget'), '_self', 'submitter formtarget must be rewritten to _self');

  const jsForm = env.makeElement('FORM', { action: PAY_URL, method: 'POST', target: '_blank' });
  jsForm.submit();
  assert.strictEqual(env.submittedForms.length, 1);
  assert.strictEqual(env.submittedForms[0].target, '_self', 'programmatic form.submit() must rewrite target=_self');
}

// 5. Hot disable & hot re-enable idempotency
{
  const env = createEnv();
  env.windowObj.__angeSingleTabDisabled = true;
  const aBlank = env.makeElement('A', { href: DOC_URL, target: '_blank' });
  assert.strictEqual(env.dispatch('click', [aBlank]), false, 'disabled script must not intercept');
  env.windowObj.open(DOC_URL, '_blank');
  assert.strictEqual(env.nativeOpens.length, 1, 'disabled script must pass window.open through');

  vm.runInNewContext(scriptSrc, env.ctx);
  assert.strictEqual(env.windowObj.__angeSingleTabDisabled, false, 're-evaluating script must re-enable');
  assert.strictEqual(env.dispatch('click', [aBlank]), true);
  assert.strictEqual(env.assigned.length, 1, 're-enabling must not register duplicate listeners');
}
`

	cmd := exec.Command(nodeBin, "-e", harness)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node SingleTabInterceptScript test failed: %v\n%s", err, string(out))
	}
}

func TestSingleTabGuardHotConvergeTargetTransferBlankRejectAndPrimaryPromotion(t *testing.T) {
	type mockPage struct {
		ID               string
		Type             string
		Title            string
		URL              string
		BrowserContextID string
	}

	var (
		mu              sync.Mutex
		pages           []mockPage
		calls           []recordedCDPCall
		browserWSConn   net.Conn
		wsWriteMu       sync.Mutex
		navigatedByTab  = make(map[string][]string)
		closedTargetIDs []string
	)

	var srv *testpipe.Server
	pageWSURL := func(id string) string {
		return makeCDPTestURL("ws", srv.HostPort, "/devtools/page/"+id)
	}

	pages = []mockPage{
		{ID: "tab_active", Type: "page", Title: "Active Tab", URL: makeCDPTestURL("https", "active.test", "/home")},
		{ID: "tab_old_1", Type: "page", Title: "Old 1", URL: makeCDPTestURL("https", "old1.test", "/")},
		{ID: "tab_old_2", Type: "page", Title: "Old 2", URL: makeCDPTestURL("https", "old2.test", "/")},
	}

	emitEvent := func(v any) {
		raw, _ := json.Marshal(v)
		mu.Lock()
		c := browserWSConn
		mu.Unlock()
		if c == nil {
			t.Fatal("browserWSConn is nil")
		}
		wsWriteMu.Lock()
		defer wsWriteMu.Unlock()
		if err := testWriteServerWSFrame(c, 0x1, raw); err != nil {
			t.Fatalf("testWriteServerWSFrame: %v", err)
		}
	}

	removeMockPageLocked := func(targetID string) {
		closedTargetIDs = append(closedTargetIDs, targetID)
		filtered := pages[:0]
		for _, p := range pages {
			if p.ID != targetID {
				filtered = append(filtered, p)
			}
		}
		pages = filtered
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Browser":              "Chrome/159.0.0.0",
			"webSocketDebuggerUrl": makeCDPTestURL("ws", srv.HostPort, "/devtools/browser/guard"),
		})
	})
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		out := make([]map[string]any, 0, len(pages))
		for _, p := range pages {
			out = append(out, map[string]any{
				"id":                   p.ID,
				"type":                 p.Type,
				"title":                p.Title,
				"url":                  p.URL,
				"webSocketDebuggerUrl": pageWSURL(p.ID),
			})
		}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/json/close/", func(w http.ResponseWriter, r *http.Request) {
		tid := strings.TrimPrefix(r.URL.Path, "/json/close/")
		mu.Lock()
		removeMockPageLocked(tid)
		mu.Unlock()
		_, _ = io.WriteString(w, "Target is closing")
	})
	mux.HandleFunc("/json/activate/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "Target activated")
	})
	mux.HandleFunc("/devtools/page/", func(w http.ResponseWriter, r *http.Request) {
		tid := strings.TrimPrefix(r.URL.Path, "/devtools/page/")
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
			if req.Method == "Page.navigate" {
				u, _ := req.Params["url"].(string)
				mu.Lock()
				navigatedByTab[tid] = append(navigatedByTab[tid], u)
				for i := range pages {
					if pages[i].ID == tid {
						pages[i].URL = u
					}
				}
				mu.Unlock()
			}
			resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{"frameId": "f_" + tid}})
			_ = testWriteServerWSFrame(conn, 0x1, resp)
		}
	})
	mux.HandleFunc("/devtools/browser/guard", func(w http.ResponseWriter, r *http.Request) {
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
		browserWSConn = conn
		mu.Unlock()

		reply := func(v any) {
			raw, _ := json.Marshal(v)
			wsWriteMu.Lock()
			_ = testWriteServerWSFrame(conn, 0x1, raw)
			wsWriteMu.Unlock()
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
			case "Target.getBrowserContexts":
				reply(map[string]any{"id": req.ID, "result": map[string]any{"browserContextIds": []string{}}})
			case "Target.getTargets":
				mu.Lock()
				infos := make([]map[string]any, 0, len(pages))
				for _, p := range pages {
					infos = append(infos, map[string]any{
						"targetId":         p.ID,
						"type":             p.Type,
						"title":            p.Title,
						"url":              p.URL,
						"browserContextId": p.BrowserContextID,
					})
				}
				mu.Unlock()
				reply(map[string]any{"id": req.ID, "result": map[string]any{"targetInfos": infos}})
			case "Target.attachToTarget":
				tid, _ := req.Params["targetId"].(string)
				reply(map[string]any{"id": req.ID, "result": map[string]any{"sessionId": "sess_" + tid}})
			case "Target.closeTarget":
				tid, _ := req.Params["targetId"].(string)
				mu.Lock()
				removeMockPageLocked(tid)
				mu.Unlock()
				reply(map[string]any{"id": req.ID, "result": map[string]any{"success": true}})
			case "Page.navigate":
				u, _ := req.Params["url"].(string)
				tid := strings.TrimPrefix(req.SessionID, "sess_")
				mu.Lock()
				navigatedByTab[tid] = append(navigatedByTab[tid], u)
				for i := range pages {
					if pages[i].ID == tid {
						pages[i].URL = u
					}
				}
				mu.Unlock()
				reply(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{"frameId": "f_" + tid}})
			case "Page.addScriptToEvaluateOnNewDocument":
				reply(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{"identifier": "st_" + req.SessionID}})
			default:
				resp := map[string]any{"id": req.ID, "result": map[string]any{}}
				if req.SessionID != "" {
					resp["sessionId"] = req.SessionID
				}
				reply(resp)
			}
		}
	})

	srv = testpipe.NewServer(mux)
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)
	defer cli.Close()
	cli.SingleTabGuard().SetObservationWindow(80 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Hot-enable with 3 existing tabs -> must keep tab_active and immediately close tab_old_1 & tab_old_2!
	if err := cli.EnableSingleTabGuard(ctx, "tab_active"); err != nil {
		t.Fatalf("EnableSingleTabGuard: %v", err)
	}
	if !cli.IsSingleTabGuardActive() || cli.SingleTabPrimaryTarget() != "tab_active" {
		t.Fatalf("expected active SingleTabGuard with primary=tab_active, got active=%v primary=%q", cli.IsSingleTabGuardActive(), cli.SingleTabPrimaryTarget())
	}

	waitSingleTabCond(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(pages) == 1 && pages[0].ID == "tab_active"
	}, "stock extra tabs must immediately converge to single active tab")

	// 2. Extension auto-onboarding welcome page -> closed immediately WITHOUT navigating tab_active
	extWelcomeURL := "chrome-extension://bgnkhhnnamicmpeenaelnjfhikgbkllg/pages/post-install.html"
	mu.Lock()
	pages = append(pages, mockPage{ID: "tab_ext_welcome", Type: "page", URL: extWelcomeURL})
	mu.Unlock()
	emitEvent(map[string]any{
		"method": "Target.targetCreated",
		"params": map[string]any{
			"targetInfo": map[string]any{"targetId": "tab_ext_welcome", "type": "page", "url": extWelcomeURL},
		},
	})
	waitSingleTabCond(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(pages) == 1 && pages[0].ID == "tab_active" && len(navigatedByTab["tab_active"]) == 0
	}, "extension welcome tab must be closed without navigating primary tab")

	// 3. New target with immediate valid URL -> transfer to tab_active & close new target
	ctxMenuURL := makeCDPTestURL("https", "target.test", "/article-42")
	mu.Lock()
	pages = append(pages, mockPage{ID: "tab_ctx_menu", Type: "page", URL: ctxMenuURL})
	mu.Unlock()
	emitEvent(map[string]any{
		"method": "Target.targetCreated",
		"params": map[string]any{
			"targetInfo": map[string]any{"targetId": "tab_ctx_menu", "type": "page", "url": ctxMenuURL},
		},
	})
	waitSingleTabCond(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		navs := navigatedByTab["tab_active"]
		return len(pages) == 1 && pages[0].ID == "tab_active" && len(navs) == 1 && navs[0] == ctxMenuURL
	}, "new target with valid URL must transfer navigation to primary tab and close new target")

	// 4. Blank new tab that resolves to a valid URL within observation window -> transfer to tab_active & close
	delayedURL := "chrome://settings/people"
	mu.Lock()
	pages = append(pages, mockPage{ID: "tab_delayed_url", Type: "page", URL: "about:blank"})
	mu.Unlock()
	emitEvent(map[string]any{
		"method": "Target.targetCreated",
		"params": map[string]any{
			"targetInfo": map[string]any{"targetId": "tab_delayed_url", "type": "page", "url": "about:blank"},
		},
	})
	time.Sleep(20 * time.Millisecond)
	emitEvent(map[string]any{
		"method": "Target.targetInfoChanged",
		"params": map[string]any{
			"targetInfo": map[string]any{"targetId": "tab_delayed_url", "type": "page", "url": delayedURL},
		},
	})
	waitSingleTabCond(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		navs := navigatedByTab["tab_active"]
		return len(pages) == 1 && pages[0].ID == "tab_active" && len(navs) == 2 && navs[1] == delayedURL
	}, "blank new target resolving to URL within observation window must transfer to primary tab")

	// 5. User clicks '+' / Ctrl+T -> blank chrome://newtab/ stays blank past observation window -> closed without navigating tab_active!
	mu.Lock()
	pages = append(pages, mockPage{ID: "tab_ctrl_t", Type: "page", URL: "chrome://newtab/"})
	mu.Unlock()
	emitEvent(map[string]any{
		"method": "Target.targetCreated",
		"params": map[string]any{
			"targetInfo": map[string]any{"targetId": "tab_ctrl_t", "type": "page", "url": "chrome://newtab/"},
		},
	})
	waitSingleTabCond(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(pages) == 1 && pages[0].ID == "tab_active" && len(navigatedByTab["tab_active"]) == 2
	}, "Ctrl+T blank newtab must be closed after observation window without altering primary tab URL")

	// 6. Unique primary tab actively closed -> newly spawned blank page becomes new primary and gets script armed!
	mu.Lock()
	pages = nil
	mu.Unlock()
	emitEvent(map[string]any{
		"method": "Target.targetDestroyed",
		"params": map[string]any{"targetId": "tab_active"},
	})
	mu.Lock()
	pages = []mockPage{{ID: "tab_reborn", Type: "page", URL: "about:blank"}}
	mu.Unlock()
	emitEvent(map[string]any{
		"method": "Target.targetCreated",
		"params": map[string]any{
			"targetInfo": map[string]any{"targetId": "tab_reborn", "type": "page", "url": "about:blank"},
		},
	})
	emitEvent(map[string]any{
		"method": "Target.attachedToTarget",
		"params": map[string]any{
			"sessionId":          "sess_tab_reborn",
			"waitingForDebugger": false,
			"targetInfo":         map[string]any{"targetId": "tab_reborn", "type": "page", "url": "about:blank"},
		},
	})
	waitSingleTabCond(t, 2*time.Second, func() bool {
		if cli.SingleTabPrimaryTarget() != "tab_reborn" {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		for _, c := range calls {
			if c.SessionID == "sess_tab_reborn" && c.Method == "Page.addScriptToEvaluateOnNewDocument" {
				return len(pages) == 1 && pages[0].ID == "tab_reborn"
			}
		}
		return false
	}, "reborn blank tab after primary tab closure must become new primary and receive script injection")
	time.Sleep(120 * time.Millisecond)
	mu.Lock()
	stillAlive := len(pages) == 1 && pages[0].ID == "tab_reborn"
	mu.Unlock()
	if !stillAlive {
		t.Fatal("reborn primary tab must NOT be closed after observation window")
	}

	// 7. DisableSingleTabGuard disarms script
	cli.DisableSingleTabGuard()
	if cli.IsSingleTabGuardActive() {
		t.Fatal("expected IsSingleTabGuardActive() == false after DisableSingleTabGuard")
	}
}

func TestSingleTabGuardExemptsIncognitoProbeInternalTargetsAndReloadHeal(t *testing.T) {
	var (
		mu                  sync.Mutex
		guardWSConn         net.Conn
		wsWriteMu           sync.Mutex
		guardClosedTargets  []string
		createdBrowserCtxN  atomic.Int32
		createdMainTargetsN atomic.Int32
		reloadFailPrimary   atomic.Bool
		pages               []cdpTarget
	)

	var srv *testpipe.Server
	pageWS := func(id string) string {
		return makeCDPTestURL("ws", srv.HostPort, "/devtools/page/"+id)
	}

	primaryInitURL := makeCDPTestURL("https", "main.test", "/app")
	probeTargetURL := makeCDPTestURL("https", "probe.test", "/health")
	keepTabProbeURL := makeCDPTestURL("https", "probe.test", "/keep")
	loopbackAppBlank := (&url.URL{
		Scheme:   "http",
		Host:     "127.0.0.1:9224",
		Path:     "/blank",
		RawQuery: "n=abcd1234&theme=dark",
	}).String()

	pages = []cdpTarget{
		{ID: "tab_main", Type: "page", Title: "Main App", URL: primaryInitURL},
	}

	emitGuardEvent := func(v any) {
		raw, _ := json.Marshal(v)
		mu.Lock()
		c := guardWSConn
		mu.Unlock()
		if c == nil {
			return
		}
		wsWriteMu.Lock()
		_ = testWriteServerWSFrame(c, 0x1, raw)
		wsWriteMu.Unlock()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Browser":              "Chrome/159.0.0.0",
			"webSocketDebuggerUrl": makeCDPTestURL("ws", srv.HostPort, "/devtools/browser/main"),
		})
	})
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		out := make([]cdpTarget, len(pages))
		copy(out, pages)
		for i := range out {
			out[i].WebSocketDebuggerURL = pageWS(out[i].ID)
		}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/json/close/", func(w http.ResponseWriter, r *http.Request) {
		tid := strings.TrimPrefix(r.URL.Path, "/json/close/")
		mu.Lock()
		filtered := pages[:0]
		for _, p := range pages {
			if p.ID != tid {
				filtered = append(filtered, p)
			}
		}
		pages = filtered
		mu.Unlock()
		emitGuardEvent(map[string]any{
			"method": "Target.targetDestroyed",
			"params": map[string]any{"targetId": tid},
		})
		_, _ = io.WriteString(w, "Target is closing")
	})
	mux.HandleFunc("/json/new", func(w http.ResponseWriter, r *http.Request) {
		n := createdMainTargetsN.Add(1)
		tid := "tab_healed_" + string(rune('0'+n))
		mu.Lock()
		pages = append(pages, cdpTarget{ID: tid, Type: "page", URL: "about:blank"})
		mu.Unlock()
		emitGuardEvent(map[string]any{
			"method": "Target.targetCreated",
			"params": map[string]any{
				"targetInfo": map[string]any{
					"targetId":         tid,
					"type":             "page",
					"url":              "about:blank",
					"browserContextId": "default_ctx",
				},
			},
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":                   tid,
			"type":                 "page",
			"url":                  "about:blank",
			"webSocketDebuggerUrl": pageWS(tid),
		})
	})
	mux.HandleFunc("/devtools/page/", func(w http.ResponseWriter, r *http.Request) {
		tid := strings.TrimPrefix(r.URL.Path, "/devtools/page/")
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
			if req.Method == "Page.reload" && tid == "tab_main" && reloadFailPrimary.Load() {
				errResp, _ := json.Marshal(map[string]any{
					"id": req.ID,
					"error": map[string]any{
						"code":    -32000,
						"message": "Not attached to an active page",
					},
				})
				_ = testWriteServerWSFrame(conn, 0x1, errResp)
				continue
			}
			switch req.Method {
			case "Page.navigate":
				u, _ := req.Params["url"].(string)
				mu.Lock()
				for i := range pages {
					if pages[i].ID == tid {
						pages[i].URL = u
					}
				}
				mu.Unlock()
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{"frameId": "frame_" + tid}})
				_ = testWriteServerWSFrame(conn, 0x1, resp)
				netEv, _ := json.Marshal(map[string]any{
					"method": "Network.responseReceived",
					"params": map[string]any{
						"requestId": "req_1",
						"frameId":   "frame_" + tid,
						"type":      "Document",
						"response": map[string]any{
							"url":             u,
							"status":          200,
							"statusText":      "OK",
							"mimeType":        "text/html",
							"remoteIPAddress": "93.184.216.34",
						},
					},
				})
				_ = testWriteServerWSFrame(conn, 0x1, netEv)
				loadEv, _ := json.Marshal(map[string]any{"method": "Page.loadEventFired", "params": map[string]any{}})
				_ = testWriteServerWSFrame(conn, 0x1, loadEv)
			case "Runtime.evaluate":
				mu.Lock()
				curURL := primaryInitURL
				for _, p := range pages {
					if p.ID == tid {
						curURL = p.URL
					}
				}
				mu.Unlock()
				if strings.HasPrefix(tid, "probe_ephemeral_") {
					curURL = probeTargetURL
				}
				resp, _ := json.Marshal(map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"result": map[string]any{
							"value": map[string]any{
								"finalUrl":    curURL,
								"title":       "OK Title",
								"textSnippet": "Diagnostic body",
							},
						},
					},
				})
				_ = testWriteServerWSFrame(conn, 0x1, resp)
			default:
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
				_ = testWriteServerWSFrame(conn, 0x1, resp)
			}
		}
	})
	mux.HandleFunc("/devtools/browser/main", func(w http.ResponseWriter, r *http.Request) {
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

		isGuardConn := false
		reply := func(v any) {
			raw, _ := json.Marshal(v)
			if isGuardConn {
				wsWriteMu.Lock()
				_ = testWriteServerWSFrame(conn, 0x1, raw)
				wsWriteMu.Unlock()
			} else {
				_ = testWriteServerWSFrame(conn, 0x1, raw)
			}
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
			switch req.Method {
			case "Target.setAutoAttach":
				isGuardConn = true
				mu.Lock()
				guardWSConn = conn
				mu.Unlock()
				reply(map[string]any{"id": req.ID, "result": map[string]any{}})
			case "Target.getBrowserContexts":
				reply(map[string]any{"id": req.ID, "result": map[string]any{"browserContextIds": []string{}}})
			case "Target.getTargets":
				mu.Lock()
				infos := make([]map[string]any, 0, len(pages))
				for _, p := range pages {
					infos = append(infos, map[string]any{
						"targetId":         p.ID,
						"type":             p.Type,
						"title":            p.Title,
						"url":              p.URL,
						"browserContextId": "default_ctx",
					})
				}
				mu.Unlock()
				reply(map[string]any{"id": req.ID, "result": map[string]any{"targetInfos": infos}})
			case "Target.attachToTarget":
				tid, _ := req.Params["targetId"].(string)
				reply(map[string]any{"id": req.ID, "result": map[string]any{"sessionId": "sess_" + tid}})
			case "Target.createBrowserContext":
				n := createdBrowserCtxN.Add(1)
				ctxID := "incognito_probe_ctx_" + string(rune('0'+n))
				reply(map[string]any{"id": req.ID, "result": map[string]any{"browserContextId": ctxID}})
			case "Target.createTarget":
				bctx, _ := req.Params["browserContextId"].(string)
				if bctx != "" {
					tid := "probe_ephemeral_1"
					reply(map[string]any{"id": req.ID, "result": map[string]any{"targetId": tid}})
					emitGuardEvent(map[string]any{
						"method": "Target.targetCreated",
						"params": map[string]any{
							"targetInfo": map[string]any{
								"targetId":         tid,
								"type":             "page",
								"url":              probeTargetURL,
								"browserContextId": bctx,
							},
						},
					})
				} else {
					n := createdMainTargetsN.Add(1)
					tid := "tab_healed_" + string(rune('0'+n))
					mu.Lock()
					pages = append(pages, cdpTarget{ID: tid, Type: "page", URL: "about:blank"})
					mu.Unlock()
					reply(map[string]any{"id": req.ID, "result": map[string]any{"targetId": tid}})
					emitGuardEvent(map[string]any{
						"method": "Target.targetCreated",
						"params": map[string]any{
							"targetInfo": map[string]any{
								"targetId":         tid,
								"type":             "page",
								"url":              "about:blank",
								"browserContextId": "default_ctx",
							},
						},
					})
				}
			case "Target.closeTarget":
				tid, _ := req.Params["targetId"].(string)
				if isGuardConn {
					mu.Lock()
					guardClosedTargets = append(guardClosedTargets, tid)
					mu.Unlock()
				}
				reply(map[string]any{"id": req.ID, "result": map[string]any{"success": true}})
			case "Page.addScriptToEvaluateOnNewDocument":
				reply(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{"identifier": "st_id"}})
			default:
				resp := map[string]any{"id": req.ID, "result": map[string]any{}}
				if req.SessionID != "" {
					resp["sessionId"] = req.SessionID
				}
				reply(resp)
			}
		}
	})

	srv = testpipe.NewServer(mux)
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)
	defer cli.Close()
	cli.SingleTabGuard().SetObservationWindow(60 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := cli.EnableSingleTabGuard(ctx, "tab_main"); err != nil {
		t.Fatalf("EnableSingleTabGuard: %v", err)
	}

	// 1. Review Focus #1: Isolated incognito probe (KeepTab: false) MUST NEVER be killed or transferred to tab_main!
	probeRes, err := cli.Probe(ctx, ProbeOptions{
		URL:     probeTargetURL,
		WaitMs:  10,
		KeepTab: false,
	})
	if err != nil || !probeRes.OK || probeRes.FinalURL != probeTargetURL {
		t.Fatalf("isolated Probe failed under SingleTabGuard: res=%+v err=%v", probeRes, err)
	}
	time.Sleep(80 * time.Millisecond)
	mu.Lock()
	for _, closedID := range guardClosedTargets {
		if closedID == "probe_ephemeral_1" {
			mu.Unlock()
			t.Fatal("SingleTabGuard MUST NOT close isolated BrowserContext probe target!")
		}
	}
	mainUnchanged := len(pages) == 1 && pages[0].ID == "tab_main" && pages[0].URL == primaryInitURL
	mu.Unlock()
	if !mainUnchanged {
		t.Fatalf("isolated Probe must leave primary tab untouched at %s", primaryInitURL)
	}

	// 2. Review Focus #2b: Internal & 0px --app /blank targets must be ignored (neither closed nor transferred)
	for i, internalURL := range []string{
		"devtools://devtools/bundled/inspector.html",
		"chrome-untrusted://terminal/",
		"chrome-error://chromewebdata/",
		loopbackAppBlank,
	} {
		tid := "internal_target_" + string(rune('a'+i))
		emitGuardEvent(map[string]any{
			"method": "Target.targetCreated",
			"params": map[string]any{
				"targetInfo": map[string]any{
					"targetId":         tid,
					"type":             "page",
					"url":              internalURL,
					"browserContextId": "default_ctx",
				},
			},
		})
	}
	time.Sleep(90 * time.Millisecond)
	mu.Lock()
	if len(guardClosedTargets) != 0 {
		closedCopy := append([]string(nil), guardClosedTargets...)
		mu.Unlock()
		t.Fatalf("SingleTabGuard must ignore internal & 0px /blank targets, but closed: %v", closedCopy)
	}
	mu.Unlock()

	// 3. Probe with KeepTab=true + SingleTabMode=true reuses existing non-blank primary tab in-place (ZERO Target.createTarget!)
	var keptTabID string
	keepRes, err := cli.Probe(ctx, ProbeOptions{
		URL:           keepTabProbeURL,
		WaitMs:        10,
		KeepTab:       true,
		SingleTabMode: true,
		OnKeepTab:     func(id string) { keptTabID = id },
	})
	if err != nil || !keepRes.OK || keptTabID != "tab_main" || createdMainTargetsN.Load() != 0 {
		t.Fatalf("Probe(KeepTab=true, SingleTabMode=true) should reuse tab_main with 0 createTarget, got kept=%q created=%d res=%+v err=%v",
			keptTabID, createdMainTargetsN.Load(), keepRes, err)
	}

	// 4. Review Focus #2: ReloadWorkspace detached-page self-heal exemption!
	reloadFailPrimary.Store(true)
	if err := cli.ReloadWorkspace(ctx, ReloadOptions{Action: "reload"}); err != nil {
		t.Fatalf("ReloadWorkspace self-heal under SingleTabGuard failed: %v", err)
	}
	time.Sleep(90 * time.Millisecond)
	mu.Lock()
	finalPages := append([]cdpTarget(nil), pages...)
	closedByGuard := append([]string(nil), guardClosedTargets...)
	mu.Unlock()
	if len(finalPages) != 1 || finalPages[0].ID != "tab_healed_1" || finalPages[0].URL != keepTabProbeURL {
		t.Fatalf("expected healed single tab tab_healed_1 at %s, got pages=%+v guardClosed=%v", keepTabProbeURL, finalPages, closedByGuard)
	}
	if cli.SingleTabPrimaryTarget() != "tab_healed_1" {
		t.Fatalf("expected SingleTabPrimaryTarget() updated to tab_healed_1, got %q", cli.SingleTabPrimaryTarget())
	}
}

func waitSingleTabCond(t *testing.T, timeout time.Duration, fn func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !fn() {
		t.Fatal(msg)
	}
}

func TestSingleTabGuardRelearnsContextAfterSleep(t *testing.T) {
	srv := newFakeEmulCDPServer(t)
	cli := srv.newClient()
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	for _, id := range []string{"first", "after-wake"} {
		srv.mu.Lock()
		srv.targets = []map[string]string{{"targetId": id, "type": "page", "url": "https://app.example/", "browserContextId": "ctx-" + id}}
		srv.mu.Unlock()
		if err := cli.EnableSingleTabGuard(ctx, ""); err != nil {
			t.Fatal(err)
		}
		if got := cli.SingleTabPrimaryTarget(); got != id {
			t.Fatalf("primary after bootstrap is %q, want %q", got, id)
		}
		cli.SingleTabGuard().Suspend()
	}
}
