package cdp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/testpipe"
)

func findWorkingNodeBinary() string {
	if p, err := exec.LookPath("node"); err == nil && p != "" {
		return p
	}
	var candidates []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", "node"))
	}
	candidates = append(candidates, "/opt/homebrew/bin/node", "/usr/local/bin/node", "/usr/bin/node")
	for _, c := range candidates {
		fi, err := os.Stat(c)
		if err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return c
		}
	}
	return ""
}

func TestSetTabMediaMutedCoversMainFrameIsolatedSubframesAndOOPiFs(t *testing.T) {
	var mu sync.Mutex
	var evalExprs []string
	var isolatedFrames []string
	var oopifEvalSessions []string

	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]cdpTarget{
				{
					ID:                   "tab_video_1",
					Type:                 "page",
					Title:                "Video Player",
					URL:                  joinURL("https", "://", "video.example.com", "/watch"),
					WebSocketDebuggerURL: "ws://" + srv.HostPort + "/devtools/page/tab_video_1",
				},
			})
		case "/devtools/page/tab_video_1":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				for {
					raw, err := readMsg()
					if err != nil {
						return
					}
					var req struct {
						ID        int             `json:"id"`
						Method    string          `json:"method"`
						SessionID string          `json:"sessionId"`
						Params    json.RawMessage `json:"params"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return
					}
					switch req.Method {
					case "Runtime.evaluate":
						var p struct {
							Expression string `json:"expression"`
							ContextID  int    `json:"contextId"`
						}
						_ = json.Unmarshal(req.Params, &p)
						mu.Lock()
						evalExprs = append(evalExprs, p.Expression)
						if req.SessionID != "" {
							oopifEvalSessions = append(oopifEvalSessions, req.SessionID)
						}
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"sessionId":%q,"result":{"result":{"type":"boolean","value":true}}}`, req.ID, req.SessionID)))
					case "Page.getFrameTree":
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"frameTree":{"frame":{"id":"root_f"},"childFrames":[{"frame":{"id":"sub_f1"}}]}}}`, req.ID)))
					case "Page.createIsolatedWorld":
						var p struct {
							FrameID string `json:"frameId"`
						}
						_ = json.Unmarshal(req.Params, &p)
						mu.Lock()
						isolatedFrames = append(isolatedFrames, p.FrameID)
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"executionContextId":42}}`, req.ID)))
					case "Target.setAutoAttach":
						_ = writeMsg([]byte(`{"method":"Target.attachedToTarget","params":{"sessionId":"oopif_sess_1","targetInfo":{"type":"iframe","targetId":"iframe_1"}}}`))
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					default:
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					}
				}
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)
	defer cli.Close()

	// Verify *Client satisfies TabMediaController
	var ctrl TabMediaController = cli
	if err := ctrl.SetTabMediaMuted(context.Background(), "tab_video_1", true); err != nil {
		t.Fatalf("SetTabMediaMuted(true): %v", err)
	}
	if err := ctrl.SetTabMediaMuted(context.Background(), "tab_video_1", false); err != nil {
		t.Fatalf("SetTabMediaMuted(false): %v", err)
	}

	mu.Lock()
	gotEvals := append([]string(nil), evalExprs...)
	gotFrames := append([]string(nil), isolatedFrames...)
	gotOOPiFs := append([]string(nil), oopifEvalSessions...)
	mu.Unlock()

	// Each call evaluates on main frame + 1 isolated child frame + 1 OOPiF session = 3 evaluations per call (6 total)
	if len(gotEvals) != 6 {
		t.Fatalf("expected 6 Runtime.evaluate calls across main + child frame + OOPiF, got %d", len(gotEvals))
	}
	if !strings.HasSuffix(gotEvals[0], "(true);") {
		t.Fatalf("expected first call expression to pass wantMute=true, got tail %q", gotEvals[0][len(gotEvals[0])-16:])
	}
	if !strings.HasSuffix(gotEvals[3], "(false);") {
		t.Fatalf("expected restore call expression to pass wantMute=false, got tail %q", gotEvals[3][len(gotEvals[3])-16:])
	}
	if len(gotFrames) != 2 || gotFrames[0] != "sub_f1" {
		t.Fatalf("expected isolated world created for sub_f1, got %v", gotFrames)
	}
	if len(gotOOPiFs) != 2 || gotOOPiFs[0] != "oopif_sess_1" {
		t.Fatalf("expected OOPiF evaluation on oopif_sess_1, got %v", gotOOPiFs)
	}
}

func TestArmAndDisarmTabMediaGateCoversMainSubframesOOPiFsAndBindingRelease(t *testing.T) {
	type rpcLog struct {
		sessionID string
		method    string
		ident     string
		ctxID     int
	}

	var mu sync.Mutex
	var logs []rpcLog
	emitBindingCh := make(chan struct{}, 2)

	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]cdpTarget{
				{
					ID:                   "tab_gate_1",
					Type:                 "page",
					Title:                "Gated Video",
					URL:                  joinURL("https", "://", "video.example.com", "/embed"),
					WebSocketDebuggerURL: "ws://" + srv.HostPort + "/devtools/page/tab_gate_1",
				},
			})
		case "/devtools/page/tab_gate_1":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				var writeMu sync.Mutex
				safeWrite := func(b []byte) error {
					writeMu.Lock()
					defer writeMu.Unlock()
					return writeMsg(b)
				}
				done := make(chan struct{})
				defer close(done)
				go func() {
					select {
					case <-done:
						return
					case <-emitBindingCh:
						_ = safeWrite([]byte(`{"method":"Runtime.bindingCalled","params":{"name":"__angeMediaGateRelease","payload":"mg_1"}}`))
					}
				}()

				for {
					raw, err := readMsg()
					if err != nil {
						return
					}
					var req struct {
						ID        int             `json:"id"`
						Method    string          `json:"method"`
						SessionID string          `json:"sessionId"`
						Params    json.RawMessage `json:"params"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return
					}

					entry := rpcLog{sessionID: req.SessionID, method: req.Method}
					switch req.Method {
					case "Runtime.enable":
						// Advertise main-world execution context for same-process child frame sub_f1
						_ = safeWrite([]byte(`{"method":"Runtime.executionContextCreated","params":{"context":{"id":77,"auxData":{"isDefault":true,"frameId":"sub_f1"}}}}`))
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID)))
					case "Page.addScriptToEvaluateOnNewDocument":
						ident := "script_main_1"
						if req.SessionID != "" {
							ident = "script_" + req.SessionID
						}
						entry.ident = ident
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"sessionId":%q,"result":{"identifier":%q}}`, req.ID, req.SessionID, ident)))
					case "Page.removeScriptToEvaluateOnNewDocument":
						var p struct {
							Identifier string `json:"identifier"`
						}
						_ = json.Unmarshal(req.Params, &p)
						entry.ident = p.Identifier
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID)))
					case "Page.getFrameTree":
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"result":{"frameTree":{"frame":{"id":"root_f"},"childFrames":[{"frame":{"id":"sub_f1"}}]}}}`, req.ID)))
					case "Target.setAutoAttach":
						_ = safeWrite([]byte(`{"method":"Target.attachedToTarget","params":{"sessionId":"oopif_g1","targetInfo":{"type":"iframe","targetId":"if_1"}}}`))
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					case "Runtime.evaluate":
						var p struct {
							ContextID int `json:"contextId"`
						}
						_ = json.Unmarshal(req.Params, &p)
						entry.ctxID = p.ContextID
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"sessionId":%q,"result":{"result":{"type":"boolean","value":true}}}`, req.ID, req.SessionID)))
					default:
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"sessionId":%q,"result":{}}`, req.ID, req.SessionID)))
					}
					mu.Lock()
					logs = append(logs, entry)
					mu.Unlock()
				}
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)
	defer cli.Close()

	var gateCtrl TabMediaGateController = cli
	releasedCh := make(chan string, 1)
	if err := gateCtrl.ArmTabMediaGate(context.Background(), "tab_gate_1", func(tabID string) {
		releasedCh <- tabID
	}); err != nil {
		t.Fatalf("ArmTabMediaGate: %v", err)
	}

	// Verify setup covered main frame + same-process child frame (contextId=77) + async OOPiF (sessionId="oopif_g1").
	var (
		setupLogs                                                   []rpcLog
		addedMain, addedOOPiF, evalMain, evalChildMainWorld, evalOO bool
	)
	waitDeadline := time.Now().Add(500 * time.Millisecond)
	for {
		mu.Lock()
		setupLogs = append([]rpcLog(nil), logs...)
		mu.Unlock()
		addedMain, addedOOPiF, evalMain, evalChildMainWorld, evalOO = false, false, false, false, false
		for _, l := range setupLogs {
			if l.method == "Page.addScriptToEvaluateOnNewDocument" && l.sessionID == "" && l.ident == "script_main_1" {
				addedMain = true
			}
			if l.method == "Page.addScriptToEvaluateOnNewDocument" && l.sessionID == "oopif_g1" && l.ident == "script_oopif_g1" {
				addedOOPiF = true
			}
			if l.method == "Runtime.evaluate" && l.sessionID == "" && l.ctxID == 0 {
				evalMain = true
			}
			if l.method == "Runtime.evaluate" && l.sessionID == "" && l.ctxID == 77 {
				evalChildMainWorld = true
			}
			if l.method == "Runtime.evaluate" && l.sessionID == "oopif_g1" {
				evalOO = true
			}
		}
		if (addedMain && addedOOPiF && evalMain && evalChildMainWorld && evalOO) || !time.Now().Before(waitDeadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !addedMain || !addedOOPiF || !evalMain || !evalChildMainWorld || !evalOO {
		t.Fatalf("incomplete gate setup coverage: addedMain=%v addedOOPiF=%v evalMain=%v evalChildMainWorld=%v evalOOPiF=%v logs=%+v",
			addedMain, addedOOPiF, evalMain, evalChildMainWorld, evalOO, setupLogs)
	}

	// Simulate first trusted user click inside the cloud page -> triggers Runtime.bindingCalled -> removes scripts & fires callback!
	emitBindingCh <- struct{}{}
	select {
	case gotTab := <-releasedCh:
		if gotTab != "tab_gate_1" {
			t.Fatalf("expected released callback for tab_gate_1, got %q", gotTab)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for onReleased callback after Runtime.bindingCalled")
	}

	mu.Lock()
	afterReleaseLogs := append([]rpcLog(nil), logs...)
	mu.Unlock()

	var removedMain, removedOOPiF bool
	for _, l := range afterReleaseLogs {
		if l.method == "Page.removeScriptToEvaluateOnNewDocument" && l.sessionID == "" && l.ident == "script_main_1" {
			removedMain = true
		}
		if l.method == "Page.removeScriptToEvaluateOnNewDocument" && l.sessionID == "oopif_g1" && l.ident == "script_oopif_g1" {
			removedOOPiF = true
		}
	}
	if !removedMain || !removedOOPiF {
		t.Fatalf("expected Page.removeScriptToEvaluateOnNewDocument on both main and OOPiF upon release: removedMain=%v removedOOPiF=%v logs=%+v",
			removedMain, removedOOPiF, afterReleaseLogs)
	}

	// Also verify explicit DisarmTabMediaGate (e.g., when admin switches policy to "autoplay" before user clicks).
	mu.Lock()
	logs = nil
	mu.Unlock()

	if err := gateCtrl.ArmTabMediaGate(context.Background(), "tab_gate_1", nil); err != nil {
		t.Fatalf("re-ArmTabMediaGate: %v", err)
	}
	if err := gateCtrl.DisarmTabMediaGate(context.Background(), "tab_gate_1"); err != nil {
		t.Fatalf("DisarmTabMediaGate: %v", err)
	}

	mu.Lock()
	disarmLogs := append([]rpcLog(nil), logs...)
	mu.Unlock()
	var explicitRemovedMain bool
	for _, l := range disarmLogs {
		if l.method == "Page.removeScriptToEvaluateOnNewDocument" && l.sessionID == "" && l.ident == "script_main_1" {
			explicitRemovedMain = true
		}
	}
	if !explicitRemovedMain {
		t.Fatalf("expected explicit DisarmTabMediaGate to call Page.removeScriptToEvaluateOnNewDocument, logs=%+v", disarmLogs)
	}
}

func TestTabMediaGateJSBehaviorInNodeVM(t *testing.T) {
	nodePath := findWorkingNodeBinary()
	if nodePath == "" {
		t.Skip("node binary not found")
	}

	gateJS1, _ := json.Marshal(BuildTabMediaGateJS("mg_tok_1"))
	gateJS2, _ := json.Marshal(BuildTabMediaGateJS("mg_tok_2"))
	disarmJS, _ := json.Marshal(BuildTabMediaGateDisarmJS())

	harness := `
const assert = require('assert');
const vm = require('vm');

const GATE_JS_1 = ` + string(gateJS1) + `;
const GATE_JS_2 = ` + string(gateJS2) + `;
const DISARM_JS = ` + string(disarmJS) + `;
const PAGE_ORIGIN = ['https:', '', 'video.example.com'].join('/');

function createMockWindowEnv() {
  const winCapture = {};
  const winBubble = {};
  const docCapture = {};
  const observerCallbacks = [];
  const bindingCalls = [];

  class FakeDOMException extends Error {
    constructor(message, name) {
      super(message);
      this.name = name || 'Error';
    }
  }

  let nativePlayCalls = 0;
  let nativePauseCalls = 0;
  class FakeHTMLMediaElement {
    constructor(tag, opts = {}) {
      this.tagName = tag;
      this.paused = opts.playing ? false : true;
      this.muted = Boolean(opts.muted);
      this.currentTime = opts.currentTime || 0;
      this.autoplay = Boolean(opts.autoplay);
      this._attrs = new Map();
      if (opts.autoplay) this._attrs.set('autoplay', '');
      if (opts.detachSilenced) {
        this.__angeDetachSilenced = true;
        this.__angeWasPlaying = true;
        this._attrs.set('data-ange-detach-silenced', '1');
        this._attrs.set('data-ange-was-playing', '1');
      }
    }
    hasAttribute(k) { return this._attrs.has(k); }
    getAttribute(k) { return this._attrs.has(k) ? this._attrs.get(k) : null; }
    setAttribute(k, v) { this._attrs.set(k, String(v)); }
    removeAttribute(k) { this._attrs.delete(k); }
    play() {
      nativePlayCalls++;
      this.paused = false;
      return Promise.resolve('native-playing');
    }
    pause() {
      nativePauseCalls++;
      this.paused = true;
    }
  }
  const origNativePlayRef = FakeHTMLMediaElement.prototype.play;

  class FakeBaseAudioContext {
    constructor() {
      this.state = 'running';
      this._sc = [];
      this.suspendCount = 0;
      this.resumeCount = 0;
    }
    addEventListener(ev, fn) {
      if (ev === 'statechange') this._sc.push(fn);
    }
    suspend() {
      this.suspendCount++;
      this.state = 'suspended';
      return Promise.resolve();
    }
    resume() {
      this.resumeCount++;
      this.state = 'running';
      this._sc.forEach((fn) => fn());
      return Promise.resolve('ac-running');
    }
    createGain() {
      return { gain: { value: 1 } };
    }
  }
  class FakeAudioContext extends FakeBaseAudioContext {}
  const origNativeACRef = FakeAudioContext;

  class FakeMutationObserver {
    constructor(cb) {
      this.cb = cb;
      this.disconnected = false;
      observerCallbacks.push(this);
    }
    observe() {}
    disconnect() { this.disconnected = true; }
  }

  const mediaNodes = [];
  const childIframes = [];

  const docObj = {
    nodeType: 9,
    documentElement: { nodeType: 1 },
    querySelectorAll(sel) {
      if (sel === 'audio,video') return mediaNodes.slice();
      if (sel === 'iframe,frame') return childIframes.slice();
      if (sel === '*') return [...mediaNodes, ...childIframes];
      return [];
    },
    addEventListener(type, fn, useCapture) {
      if (useCapture) (docCapture[type] = docCapture[type] || []).push(fn);
    },
    removeEventListener(type, fn, useCapture) {
      if (useCapture && docCapture[type]) {
        docCapture[type] = docCapture[type].filter((f) => f !== fn);
      }
    },
  };

  const framesArr = [];
  const winObj = {
    location: { origin: PAGE_ORIGIN },
    DOMException: FakeDOMException,
    HTMLMediaElement: FakeHTMLMediaElement,
    BaseAudioContext: FakeBaseAudioContext,
    AudioContext: FakeAudioContext,
    MutationObserver: FakeMutationObserver,
    WeakSet,
    Promise,
    Error,
    Object,
    String,
    Boolean,
    document: docObj,
    frames: framesArr,
    __angeMediaGateRelease: (tok) => bindingCalls.push(tok),
    addEventListener(type, fn, opts) {
      const cap = typeof opts === 'boolean' ? opts : Boolean(opts && opts.capture);
      const map = cap ? winCapture : winBubble;
      (map[type] = map[type] || []).push(fn);
    },
    removeEventListener(type, fn, opts) {
      const cap = typeof opts === 'boolean' ? opts : Boolean(opts && opts.capture);
      const map = cap ? winCapture : winBubble;
      if (map[type]) map[type] = map[type].filter((f) => f !== fn);
    },
    postMessage(data, targetOrigin) {
      (winBubble['message'] || []).forEach((fn) => fn({ origin: targetOrigin, data }));
    },
  };
  winObj.window = winObj;
  winObj.globalThis = winObj;
  winObj.top = winObj;
  winObj.parent = winObj;

  function dispatchGesture(type, isTrusted, siteClickHandler) {
    let prevented = false;
    let stopped = false;
    const ev = {
      type,
      isTrusted,
      get defaultPrevented() { return prevented; },
      get propagationStopped() { return stopped; },
      preventDefault() { prevented = true; },
      stopPropagation() { stopped = true; },
      stopImmediatePropagation() { stopped = true; },
    };
    for (const fn of (winCapture[type] || []).slice()) {
      fn(ev);
      if (stopped) return ev;
    }
    if (siteClickHandler) {
      siteClickHandler(ev);
    }
    for (const fn of (winBubble[type] || []).slice()) {
      fn(ev);
      if (stopped) return ev;
    }
    return ev;
  }

  return {
    winObj,
    docObj,
    docCapture,
    observerCallbacks,
    bindingCalls,
    mediaNodes,
    childIframes,
    framesArr,
    FakeHTMLMediaElement,
    FakeAudioContext,
    origNativePlayRef,
    origNativeACRef,
    getCounts: () => ({ nativePlayCalls, nativePauseCalls }),
    dispatchGesture,
  };
}

(async () => {
  const mainEnv = createMockWindowEnv();
  const childSameOriginEnv = createMockWindowEnv();
  childSameOriginEnv.winObj.parent = mainEnv.winObj;
  childSameOriginEnv.winObj.top = mainEnv.winObj;
  mainEnv.framesArr.push(childSameOriginEnv.winObj);
  mainEnv.childIframes.push({ tagName: 'IFRAME', contentWindow: childSameOriginEnv.winObj, contentDocument: childSameOriginEnv.docObj });

  // Seed:
  // 1. An already-playing audible video with autoplay
  // 2. An already-playing muted video (product rule: pause BOTH audible and muted!)
  // 3. An F5 detach-silenced video carrying data-ange-was-playing="1"
  // 4. A pre-existing running AudioContext exposed on window.playerAC
  const audibleVid = new mainEnv.FakeHTMLMediaElement('VIDEO', { playing: true, muted: false, currentTime: 4.5, autoplay: true });
  const mutedVid = new mainEnv.FakeHTMLMediaElement('VIDEO', { playing: true, muted: true, currentTime: 1.2, autoplay: true });
  const f5SilencedVid = new mainEnv.FakeHTMLMediaElement('VIDEO', { playing: false, muted: true, detachSilenced: true });
  mainEnv.mediaNodes.push(audibleVid, mutedVid, f5SilencedVid);

  const preExistingAC = new mainEnv.FakeAudioContext();
  assert.strictEqual(preExistingAC.state, 'running');
  mainEnv.winObj.playerAC = preExistingAC;

  const childVid = new childSameOriginEnv.FakeHTMLMediaElement('VIDEO', { playing: true, muted: false });
  childSameOriginEnv.mediaNodes.push(childVid);

  // Inject gate into main frame AND same-origin child frame; also inject a duplicate time to test idempotency!
  vm.runInNewContext(GATE_JS_1, mainEnv.winObj);
  vm.runInNewContext(GATE_JS_1, mainEnv.winObj); // duplicate same-token injection
  vm.runInNewContext(GATE_JS_1, childSameOriginEnv.winObj);

  // A. Immediately upon injection: both audible and muted playing videos are paused; autoplay stripped; F5 was-playing cleared!
  assert.strictEqual(audibleVid.paused, true, 'audible playing video must be paused immediately');
  assert.strictEqual(audibleVid.autoplay, false, 'autoplay property must be cleared');
  assert.strictEqual(audibleVid.hasAttribute('autoplay'), false, 'autoplay attribute must be removed');
  assert.strictEqual(mutedVid.paused, true, 'muted playing video must ALSO be paused immediately');
  assert.strictEqual(f5SilencedVid.getAttribute('data-ange-was-playing'), '0', 'F5 detach-silenced video must clear was-playing so SetTabMediaMuted(false) will not auto-resume');
  assert.strictEqual(childVid.paused, true, 'child frame video must be paused');

  // B. Pre-existing and newly constructed AudioContexts stay suspended before interaction, even if site calls resume()!
  assert.strictEqual(preExistingAC.state, 'suspended', 'pre-existing AudioContext must be suspended');
  await preExistingAC.resume();
  assert.strictEqual(preExistingAC.state, 'suspended', 'pre-existing AudioContext.resume() before gesture must keep it suspended');

  const newAC = new mainEnv.winObj.AudioContext();
  assert.strictEqual(newAC.state, 'suspended', 'newly constructed AudioContext must start suspended');
  await newAC.resume();
  assert.strictEqual(newAC.state, 'suspended', 'new AudioContext.resume() before gesture must keep it suspended');

  // C. Calling video.play() before user gesture rejects with NotAllowedError without mutating element state!
  const prevTime = audibleVid.currentTime;
  const prevMuted = audibleVid.muted;
  let rejectedErr = null;
  try {
    await audibleVid.play();
  } catch (err) {
    rejectedErr = err;
  }
  assert.ok(rejectedErr, 'play() before user interaction must reject');
  assert.strictEqual(rejectedErr.name, 'NotAllowedError', 'rejection must be NotAllowedError');
  assert.strictEqual(audibleVid.paused, true, 'paused state must remain true');
  assert.strictEqual(audibleVid.currentTime, prevTime, 'currentTime must not mutate');
  assert.strictEqual(audibleVid.muted, prevMuted, 'muted state must not mutate');
  assert.strictEqual(mainEnv.getCounts().nativePlayCalls, 0, 'native play() must not execute while gated');

  // D. Dynamically inserted <video autoplay> via MutationObserver + capture play fallback is immediately paused!
  const dynVid = new mainEnv.FakeHTMLMediaElement('VIDEO', { playing: true, autoplay: true });
  mainEnv.observerCallbacks.forEach((obs) => {
    if (!obs.disconnected) obs.cb([{ type: 'childList', addedNodes: [dynVid] }]);
  });
  assert.strictEqual(dynVid.paused, true, 'dynamically inserted autoplay video must be paused by MutationObserver');
  assert.strictEqual(dynVid.hasAttribute('autoplay'), false);

  // Also test capture-phase 'play' event fallback if browser native C++ tried to start playback
  dynVid.paused = false;
  (mainEnv.docCapture['play'] || []).forEach((fn) => fn({ target: dynVid }));
  assert.strictEqual(dynVid.paused, true, 'capture-phase play listener must pause unauthorized playback');

  // E. Synthetic / untrusted script events (isTrusted: false) MUST NOT release the gate!
  const untrustedEv = mainEnv.dispatchGesture('pointerdown', false);
  assert.strictEqual(untrustedEv.defaultPrevented, false);
  let stillBlockedErr = null;
  try {
    await audibleVid.play();
  } catch (err) {
    stillBlockedErr = err;
  }
  assert.ok(stillBlockedErr && stillBlockedErr.name === 'NotAllowedError', 'untrusted pointerdown must NOT release gate');
  assert.strictEqual(mainEnv.bindingCalls.length, 0, 'gateway binding must not fire on untrusted event');

  // F. First real user gesture (isTrusted: true pointerdown) on the website's play button:
  //    1. Capture listener releases gate synchronously BEFORE website's click/pointerdown handler runs.
  //    2. Event is NOT preventDefault'ed and NOT stopPropagation'ed.
  //    3. Gate does NOT auto-play mutedVid/dynVid on behalf of the website.
  //    4. Website's own handler calling audibleVid.play() and newAC.resume() succeeds via native methods!
  //    5. Exact original prototype play & AudioContext constructor are restored (proving duplicate injection did not stack).
  //    6. Same-origin child iframe is simultaneously released!
  let sitePlayResult = null;
  const trustedEv = mainEnv.dispatchGesture('pointerdown', true, () => {
    // Runs synchronously inside the same user gesture after capture phase!
    // Verify gate did NOT auto-play videos by itself before site handler calls play():
    assert.strictEqual(audibleVid.paused, true, 'gate must NOT auto-play video on behalf of website');
    assert.strictEqual(mutedVid.paused, true, 'gate must NOT auto-play other videos');
    sitePlayResult = audibleVid.play();
  });

  assert.strictEqual(trustedEv.defaultPrevented, false, 'must NOT call preventDefault on user gesture');
  assert.strictEqual(trustedEv.propagationStopped, false, 'must NOT call stopPropagation on user gesture');
  assert.strictEqual(await sitePlayResult, 'native-playing', 'website handler play() in the same click must succeed');
  assert.strictEqual(audibleVid.paused, false, 'clicked video is now playing');
  assert.strictEqual(mutedVid.paused, true, 'unclicked video remains paused');
  assert.strictEqual(mainEnv.FakeHTMLMediaElement.prototype.play, mainEnv.origNativePlayRef, 'idempotency: exact native play method restored');
  assert.strictEqual(mainEnv.winObj.AudioContext, mainEnv.origNativeACRef, 'idempotency: exact native AudioContext restored');

  await newAC.resume();
  assert.strictEqual(newAC.state, 'running', 'AudioContext.resume() works normally after release');
  assert.strictEqual(await childVid.play(), 'native-playing', 'same-origin child frame must also be released when top frame releases');
  assert.deepStrictEqual(mainEnv.bindingCalls, ['mg_tok_1'], 'gateway release binding must fire exactly once');

  // G. Re-arming with a new mount token (e.g. F5 refresh or explicit re-mount) and revoking via BuildTabMediaGateDisarmJS()
  vm.runInNewContext(GATE_JS_2, mainEnv.winObj);
  assert.strictEqual(audibleVid.paused, true, 'new token re-arms gate and pauses playing video');
  vm.runInNewContext(DISARM_JS, mainEnv.winObj);
  assert.strictEqual(await audibleVid.play(), 'native-playing', 'explicit disarm JS restores native play() immediately');
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodePath, "-e", harness)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Node VM media gate JS verification failed: %v\n%s", err, string(out))
	}
}

func TestTabMediaGateAutoUnmuteXgplayerAndEdgeCasesInNodeVM(t *testing.T) {
	nodePath := findWorkingNodeBinary()
	if nodePath == "" {
		t.Skip("node binary not found")
	}

	gateJS, _ := json.Marshal(BuildTabMediaGateJS("mg_xg_1"))
	gateJS2, _ := json.Marshal(BuildTabMediaGateJS("mg_xg_2"))
	disarmJS, _ := json.Marshal(BuildTabMediaGateDisarmJS())
	bgMuteTrueJS, _ := json.Marshal(buildTabMediaMuteJS(true))

	harness := `
const assert = require('assert');
const vm = require('vm');

const GATE_JS = ` + string(gateJS) + `;
const GATE_JS_2 = ` + string(gateJS2) + `;
const DISARM_JS = ` + string(disarmJS) + `;
const BG_MUTE_TRUE_JS = ` + string(bgMuteTrueJS) + `;
const PAGE_ORIGIN = ['https:', '', 'video.example.com'].join('/');

function createEnv() {
  const winCapture = {};
  const winBubble = {};
  const docCapture = {};
  const mediaNodes = [];

  class FakeEvent {
    constructor(type) {
      this.type = String(type);
    }
  }

  class FakeDOMException extends Error {
    constructor(message, name) {
      super(message);
      this.name = name || 'Error';
    }
  }

  class FakeHTMLMediaElement {
    constructor(tag, opts = {}) {
      this.tagName = tag || 'VIDEO';
      this.paused = opts.playing ? false : true;
      this.defaultMuted = Boolean(opts.defaultMuted);
      this.muted = opts.muted !== undefined ? Boolean(opts.muted) : this.defaultMuted;
      this.volume = typeof opts.volume === 'number' ? opts.volume : 1;
      this.autoplay = Boolean(opts.autoplay);
      this._attrs = new Map();
      if (opts.hasMutedAttr || opts.defaultMuted) {
        this._attrs.set('muted', '');
      }
      if (opts.autoplay) {
        this._attrs.set('autoplay', '');
      }
      this._listeners = {};
      this.volumeChangeCount = 0;
    }
    hasAttribute(k) { return this._attrs.has(k); }
    getAttribute(k) { return this._attrs.has(k) ? this._attrs.get(k) : null; }
    setAttribute(k, v) { this._attrs.set(k, String(v)); }
    removeAttribute(k) { this._attrs.delete(k); }
    addEventListener(type, fn) {
      (this._listeners[type] = this._listeners[type] || []).push(fn);
    }
    dispatchEvent(ev) {
      if (ev && ev.type === 'volumechange') {
        this.volumeChangeCount++;
      }
      const fns = (ev && this._listeners[ev.type]) || [];
      fns.slice().forEach((fn) => fn(ev));
      return true;
    }
    play() {
      this.paused = false;
      (docCapture['play'] || []).slice().forEach((fn) => fn({ type: 'play', target: this }));
      return Promise.resolve('native-playing');
    }
    pause() {
      this.paused = true;
    }
  }

  const docObj = {
    nodeType: 9,
    documentElement: { nodeType: 1 },
    querySelectorAll(sel) {
      if (sel === 'audio,video') return mediaNodes.slice();
      if (sel === '*') return mediaNodes.slice();
      return [];
    },
    addEventListener(type, fn, useCapture) {
      if (useCapture) (docCapture[type] = docCapture[type] || []).push(fn);
    },
    removeEventListener(type, fn, useCapture) {
      if (useCapture && docCapture[type]) {
        docCapture[type] = docCapture[type].filter((f) => f !== fn);
      }
    },
  };

  const winObj = {
    location: { origin: PAGE_ORIGIN },
    Event: FakeEvent,
    DOMException: FakeDOMException,
    HTMLMediaElement: FakeHTMLMediaElement,
    WeakSet,
    Set,
    Promise,
    Error,
    Object,
    String,
    Boolean,
    Date,
    document: docObj,
    frames: [],
    addEventListener(type, fn, opts) {
      const cap = typeof opts === 'boolean' ? opts : Boolean(opts && opts.capture);
      const map = cap ? winCapture : winBubble;
      (map[type] = map[type] || []).push(fn);
    },
    removeEventListener(type, fn, opts) {
      const cap = typeof opts === 'boolean' ? opts : Boolean(opts && opts.capture);
      const map = cap ? winCapture : winBubble;
      if (map[type]) map[type] = map[type].filter((f) => f !== fn);
    },
    setTimeout,
    clearTimeout,
  };
  winObj.window = winObj;
  winObj.globalThis = winObj;
  winObj.top = winObj;
  winObj.parent = winObj;

  function firePointerDownTrusted() {
    const ev = { type: 'pointerdown', isTrusted: true };
    (winCapture['pointerdown'] || []).slice().forEach((fn) => fn(ev));
  }

  return { winObj, mediaNodes, FakeHTMLMediaElement, firePointerDownTrusted };
}

(async () => {
  // =========================================================================
  // Scenario 1 & 2: Toutiao xgplayer downgrade mute -> pointerdown -> gateway
  // disarm -> click handler even re-muting before/after play() -> auto-unmute
  // with volume=0.5 + volumechange; then subsequent user manual mute stays!
  // =========================================================================
  {
    const env = createEnv();
    vm.runInNewContext(GATE_JS, env.winObj);

    const xgVid = new env.FakeHTMLMediaElement('VIDEO', {
      defaultMuted: false,
      hasMutedAttr: false,
      muted: false,
      volume: 0.5,
    });
    // Variant video: player sets muted=true & volume=0 right before first play() on non-defaultMuted element
    const preMutedVid = new env.FakeHTMLMediaElement('VIDEO', {
      defaultMuted: false,
      hasMutedAttr: false,
      muted: true,
      volume: 0.6,
    });
    env.mediaNodes.push(xgVid, preMutedVid);

    // 1a. xgplayer tries audible autoplay -> rejected with NotAllowedError -> catch sets muted=true & volume=0 -> retries muted autoplay -> rejected again
    let firstErr = null;
    let retryErr = null;
    await xgVid.play().catch(async (err) => {
      firstErr = err;
      xgVid.muted = true;
      xgVid.volume = 0; // test volume=0 downgrade restoration back to 0.5 as well
      try {
        await xgVid.play();
      } catch (e2) {
        retryErr = e2;
      }
    });
    assert.ok(firstErr && firstErr.name === 'NotAllowedError');
    assert.ok(retryErr && retryErr.name === 'AbortError', 'muted retry after NotAllowedError must receive AbortError to break xgplayer loop');
    assert.strictEqual(xgVid.paused, true);
    assert.strictEqual(xgVid.muted, true, 'downgrade left video.muted=true while gated');

    // Variant pre-muted play attempt while gated
    await preMutedVid.play().catch(() => {});
    preMutedVid.volume = 0;

    // 1b. User presses mouse down (trusted pointerdown) -> Timing A unmutes immediately!
    env.firePointerDownTrusted();
    assert.strictEqual(xgVid.muted, false, 'Timing A must unmute xgVid immediately on trusted pointerdown');
    assert.strictEqual(xgVid.volume, 0.5, 'Timing A must restore original 0.5 volume');
    assert.ok(xgVid.volumeChangeCount >= 1, 'Timing A must dispatch volumechange');
    assert.strictEqual(preMutedVid.muted, false, 'Variant non-defaultMuted video must also unmute');
    assert.strictEqual(preMutedVid.volume, 0.6, 'Variant video volume restored to 0.6');

    // Simulate gateway asynchronously evaluating BuildTabMediaGateDisarmJS() between pointerdown and click
    vm.runInNewContext(DISARM_JS, env.winObj);

    // 1c. Harsh click callback: player overwrites v.muted=true BEFORE v.play() AND even synchronously right after v.play()!
    const countBeforeClick = xgVid.volumeChangeCount;
    const playPromise = (() => {
      xgVid.muted = true;
      xgVid.setAttribute('muted', '');
      const p = xgVid.play();
      xgVid.muted = true; // synchronous post-play write inside click handler
      return p;
    })();
    await playPromise;

    assert.strictEqual(xgVid.paused, false, 'xgVid must be playing after click');
    assert.strictEqual(xgVid.muted, false, 'Timing B + microtask must restore xgVid.muted=false despite click re-muting');
    assert.strictEqual(xgVid.hasAttribute('muted'), false, 'muted attribute must be removed');
    assert.strictEqual(xgVid.volume, 0.5, 'xgVid.volume must remain 0.5');
    assert.ok(xgVid.volumeChangeCount > countBeforeClick, 'Timing B must dispatch volumechange to sync player UI');

    // Scenario 2: After playback starts, user manually clicks mute (sets v.muted=true) and calls play() again
    xgVid.muted = true;
    await xgVid.play();
    assert.strictEqual(xgVid.muted, true, 'manual user mute after first playback MUST NOT be overridden');
  }

  // =========================================================================
  // Scenario 3: Native <video muted> (defaultMuted=true / hasAttribute('muted'))
  // must NEVER be auto-unmuted after gate release!
  // =========================================================================
  {
    const env = createEnv();
    const bgDecorVid = new env.FakeHTMLMediaElement('VIDEO', {
      defaultMuted: true,
      hasMutedAttr: true,
      muted: true,
      volume: 0.8,
      autoplay: true,
      playing: true,
    });
    const attrOnlyMutedVid = new env.FakeHTMLMediaElement('VIDEO', {
      defaultMuted: false,
      hasMutedAttr: true,
      muted: true,
      volume: 0.8,
    });
    env.mediaNodes.push(bgDecorVid, attrOnlyMutedVid);
    vm.runInNewContext(GATE_JS, env.winObj);

    assert.strictEqual(bgDecorVid.paused, true);
    await bgDecorVid.play().catch(() => {});
    await attrOnlyMutedVid.play().catch(() => {});

    env.firePointerDownTrusted();
    await bgDecorVid.play();
    await attrOnlyMutedVid.play();

    assert.strictEqual(bgDecorVid.muted, true, 'defaultMuted decorative video must stay muted');
    assert.strictEqual(attrOnlyMutedVid.muted, true, 'video with HTML muted attribute must stay muted');
    assert.strictEqual(bgDecorVid.volumeChangeCount, 0, 'no volumechange on decorative muted video');
  }

  // =========================================================================
  // Scenario 4: Element silenced by background SetTabMediaMuted(true)
  // (__angeDetachSilenced / data-ange-detach-silenced="1" / data-ange-muted)
  // must NEVER be unmuted by the media gate!
  // =========================================================================
  {
    const env = createEnv();
    vm.runInNewContext(GATE_JS, env.winObj);

    const tabSilencedVid = new env.FakeHTMLMediaElement('VIDEO', {
      defaultMuted: false,
      hasMutedAttr: false,
      muted: false,
      volume: 0.7,
    });
    const attrMutedLockVid = new env.FakeHTMLMediaElement('VIDEO', {
      defaultMuted: false,
      hasMutedAttr: false,
      muted: false,
      volume: 0.7,
    });
    env.mediaNodes.push(tabSilencedVid, attrMutedLockVid);

    // Both videos were initially audible and blocked by gate, then downgraded to muted=true
    await tabSilencedVid.play().catch(() => { tabSilencedVid.muted = true; });
    await attrMutedLockVid.play().catch(() => { attrMutedLockVid.muted = true; });

    // Background tab controller runs real buildTabMediaMuteJS(true) on the tab!
    vm.runInNewContext(BG_MUTE_TRUE_JS, env.winObj);
    attrMutedLockVid.setAttribute('data-ange-muted', '1');

    // Now gate is released (e.g. policy disarm or release) while tab is background-silenced
    env.firePointerDownTrusted();
    await tabSilencedVid.play();
    await attrMutedLockVid.play();

    assert.strictEqual(tabSilencedVid.muted, true, 'SetTabMediaMuted(true) detach-silenced video MUST stay muted');
    assert.strictEqual(attrMutedLockVid.muted, true, 'data-ange-muted locked video MUST stay muted');
  }

  // =========================================================================
  // Scenario 5: Toutiao xgplayer AUTOPLAY_PREVENTED -> setTimeout(0) muted
  // retry loop simulation + 120ms mouseup/click + 300ms single-click debounce:
  // Must break loop on muted retry via AbortError, keep video.paused===true
  // across pointerdown -> click -> 300ms debounce, and play audibly without re-pausing!
  // =========================================================================
  {
    const env = createEnv();
    vm.runInNewContext(GATE_JS, env.winObj);

    const ttVid = new env.FakeHTMLMediaElement('VIDEO', {
      defaultMuted: false,
      hasMutedAttr: false,
      muted: false,
      volume: 0.75,
    });
    env.mediaNodes.push(ttVid);

    let autoplayPreventedEvents = 0;
    let playCallTotal = 0;
    const observedErrors = [];

    function playerAttemptPlay() {
      playCallTotal++;
      return ttVid.play().catch((err) => {
        observedErrors.push(err ? err.name : 'unknown');
        // xgplayer dispatches AUTOPLAY_PREVENTED ONLY on NotAllowedError (never on AbortError)
        if (err && err.name === 'NotAllowedError') {
          autoplayPreventedEvents++;
          // Toutiao @793829 listener: player.muted = true; setTimeout(() => player.play(), 0);
          ttVid.muted = true;
          setTimeout(() => {
            playerAttemptPlay();
          }, 0);
        }
      });
    }

    // Trigger initial autoplay attempt when page opens
    await playerAttemptPlay();
    // Wait multiple macrotask turns to confirm the setTimeout(0) loop terminated cleanly
    await new Promise((r) => setTimeout(r, 40));

    assert.strictEqual(autoplayPreventedEvents, 1, 'AUTOPLAY_PREVENTED must fire only once');
    assert.strictEqual(playCallTotal, 2, 'must stop at 2 play() calls (1 initial + 1 muted retry) instead of infinite 9ms loop');
    assert.deepStrictEqual(observedErrors, ['NotAllowedError', 'AbortError']);
    assert.strictEqual(ttVid.paused, true, 'video must remain paused before user click');

    // T = 0ms: User presses pointerdown on <video>
    env.firePointerDownTrusted();
    assert.strictEqual(ttVid.paused, true, 'pointerdown releases gate without starting playback early');
    assert.strictEqual(ttVid.muted, false, 'Timing A restores unmuted state on pointerdown');

    // T = 120ms: mouseup + click lands on <video> -> no stale 9ms timer stole play()!
    await new Promise((r) => setTimeout(r, 120));
    assert.strictEqual(ttVid.paused, true, 'video.paused must remain true at T=120ms click');

    // T = 420ms: xgplayer 300ms single-click debounce fires and checks if (paused) play() else pause()
    await new Promise((r) => setTimeout(r, 300));
    assert.strictEqual(ttVid.paused, true, 'video.paused must still be true when 300ms debounce callback runs');
    if (ttVid.paused) {
      await ttVid.play();
    } else {
      ttVid.pause();
    }
    assert.strictEqual(ttVid.paused, false, 'single-click debounce must start playback and NEVER re-pause');
    assert.strictEqual(ttVid.muted, false, 'playback must remain audible');
    assert.strictEqual(ttVid.volume, 0.75);
  }

  // =========================================================================
  // Scenario 6: 3 consecutive non-muted retries (NotAllowedError, NotAllowedError,
  // AbortError) & rearm(newToken) resets __angeGateRejectCount back to 0!
  // =========================================================================
  {
    const env = createEnv();
    const loopVid = new env.FakeHTMLMediaElement('VIDEO', {
      defaultMuted: false,
      hasMutedAttr: false,
      muted: false,
      volume: 0.8,
    });
    env.mediaNodes.push(loopVid);
    vm.runInNewContext(GATE_JS, env.winObj);

    const names = [];
    for (let i = 0; i < 4; i++) {
      try {
        await loopVid.play();
        names.push('resolved');
      } catch (err) {
        names.push(err.name);
      }
    }
    assert.deepStrictEqual(
      names,
      ['NotAllowedError', 'NotAllowedError', 'AbortError', 'AbortError'],
      'non-muted retries: 1st & 2nd NotAllowedError, 3rd+ AbortError'
    );

    // Rearm with a new mount token -> reject counter resets to 0, so 1st play() is NotAllowedError again!
    vm.runInNewContext(GATE_JS_2, env.winObj);
    let afterRearmErr = null;
    try {
      await loopVid.play();
    } catch (err) {
      afterRearmErr = err;
    }
    assert.ok(afterRearmErr && afterRearmErr.name === 'NotAllowedError', 'rearm(newToken) must reset reject count so first play() returns NotAllowedError');
  }
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodePath, "-e", harness)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Node VM xgplayer auto-unmute verification failed: %v\n%s", err, string(out))
	}
}
