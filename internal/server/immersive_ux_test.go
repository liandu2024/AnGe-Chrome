package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxy"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
)

type mediaCallRecord struct {
	tabID string
	muted bool
}

type fakeMediaTabController struct {
	fakeTabController

	mediaMu    sync.Mutex
	mediaCalls []mediaCallRecord
}

func (f *fakeMediaTabController) SetTabMediaMuted(ctx context.Context, tabID string, muted bool) error {
	f.mediaMu.Lock()
	f.mediaCalls = append(f.mediaCalls, mediaCallRecord{tabID: tabID, muted: muted})
	f.mediaMu.Unlock()
	return nil
}

func (f *fakeMediaTabController) snapshotMediaCalls() []mediaCallRecord {
	f.mediaMu.Lock()
	defer f.mediaMu.Unlock()
	out := make([]mediaCallRecord, len(f.mediaCalls))
	copy(out, f.mediaCalls)
	return out
}

type noopPoolDocker struct{}

func (noopPoolDocker) Ping(ctx context.Context) error { return nil }
func (noopPoolDocker) InspectContainer(ctx context.Context, name string) (dockerctl.ContainerState, error) {
	return dockerctl.ContainerState{}, dockerctl.ErrContainerNotFound
}
func (noopPoolDocker) StartContainer(ctx context.Context, name string) error             { return nil }
func (noopPoolDocker) StopContainer(ctx context.Context, name string, timeout int) error { return nil }
func (noopPoolDocker) ListManagedContainers(ctx context.Context) ([]dockerctl.ManagedContainer, error) {
	return nil, nil
}
func (noopPoolDocker) CreateContainer(ctx context.Context, spec dockerctl.CreateContainerSpec) (string, error) {
	return "cid", nil
}
func (noopPoolDocker) RemoveContainer(ctx context.Context, name string, force bool) error { return nil }

func TestDefaultTabCloseGraceAndImmediateMediaMuteRestore(t *testing.T) {
	if defaultTabCloseGrace != 1500*time.Millisecond {
		t.Fatalf("expected defaultTabCloseGrace == 1500ms, got %v", defaultTabCloseGrace)
	}
	if defaultTabPollInterval != 250*time.Millisecond {
		t.Fatalf("expected defaultTabPollInterval == 250ms, got %v", defaultTabPollInterval)
	}

	ctrl := &fakeMediaTabController{
		fakeTabController: fakeTabController{
			tabs: []cdp.TabInfo{{ID: "tab_v1", URL: "about:blank", Title: "about:blank"}},
		},
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, fakeShellDriver{}, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	reg := newTabRegistry(ctrl, mgr)
	reg.immersiveMethod = func() string { return store.ImmersiveMethodCrop }
	// Use a long closeGrace (600ms) so we can prove SetTabMediaMuted(true) happens at 0ms rather than waiting for closeGrace!
	reg.closeGrace = 600 * time.Millisecond

	targetURL := makeTestAddr("https", "video.example.com", "/watch")
	info, err := reg.OpenOrAttach(context.Background(), "", targetURL)
	if err != nil {
		t.Fatalf("OpenOrAttach: %v", err)
	}

	// 1. Detach triggers SetTabMediaMuted(true) immediately (< 80ms, long before 600ms closeGrace expires).
	reg.Detach(info.ID)
	waitMediaCall := func(wantCount int) []mediaCallRecord {
		t.Helper()
		deadline := time.Now().Add(120 * time.Millisecond)
		for time.Now().Before(deadline) {
			calls := ctrl.snapshotMediaCalls()
			if len(calls) >= wantCount {
				return calls
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d media calls, got %+v", wantCount, ctrl.snapshotMediaCalls())
		return nil
	}
	callsAfterDetach := waitMediaCall(1)
	if callsAfterDetach[0].tabID != info.ID || !callsAfterDetach[0].muted {
		t.Fatalf("expected 0ms SetTabMediaMuted(%s, true), got %+v", info.ID, callsAfterDetach)
	}

	// 2. Reconnect via OpenOrAttach within closeGrace cancels close timer and calls SetTabMediaMuted(false).
	if _, err := reg.OpenOrAttach(context.Background(), info.ID, targetURL); err != nil {
		t.Fatalf("OpenOrAttach(reconnect): %v", err)
	}
	callsAfterReconnect := waitMediaCall(2)
	if callsAfterReconnect[1].tabID != info.ID || callsAfterReconnect[1].muted {
		t.Fatalf("expected SetTabMediaMuted(%s, false) on reconnect, got %+v", info.ID, callsAfterReconnect)
	}

	// 3. Detach again -> Activate within closeGrace also restores SetTabMediaMuted(false).
	reg.Detach(info.ID)
	_ = waitMediaCall(3)
	if _, err := reg.Activate(context.Background(), info.ID); err != nil {
		t.Fatalf("Activate(reconnect): %v", err)
	}
	callsAfterActivate := waitMediaCall(4)
	if callsAfterActivate[3].tabID != info.ID || callsAfterActivate[3].muted {
		t.Fatalf("expected SetTabMediaMuted(%s, false) on Activate, got %+v", info.ID, callsAfterActivate)
	}
}

func TestSeamlessPopupAdoptionParentProtectionSwitchBackAndGroupDetach(t *testing.T) {
	const apiSecret = "seamless-popup-adoption-secret-2026"
	parentURL := makeTestAddr("https", "portal.example.com", "/home")
	popup1URL := makeTestAddr("https", "portal.example.com", "/detail-1")
	popup2URL := makeTestAddr("https", "portal.example.com", "/detail-2")

	mockDebuggerAddr := makeTestAddr("ws", "127.0.0.1:9222", "/devtools/browser/mock")
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Browser":"Chrome/159.0","webSocketDebuggerUrl":"`+mockDebuggerAddr+`"}`)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><script src="/selkies-core.js"></script></head><body>ok</body></html>`)
	}))
	defer upstream.Close()

	ctrl := &fakeMediaTabController{
		fakeTabController: fakeTabController{
			tabs: []cdp.TabInfo{{ID: "tab_parent", URL: "about:blank", Title: "about:blank"}},
		},
	}

	cfg := &config.Config{
		Listen:           "127.0.0.1:0",
		DataDir:          t.TempDir(),
		Driver:           config.DriverSelkies,
		UpstreamAddr:     upstream.HostPort,
		TargetContainer:  "ange-chrome-browser",
		APISecret:        apiSecret,
		InsecureCookie:   true,
		SessionTTL:       time.Hour,
		IdleTimeout:      15 * time.Minute,
		DisconnectGrace:  60 * time.Second,
		WakingTimeout:    5 * time.Second,
		KeepAliveMaxMin:  360,
		AllowPrivateURLs: true,
		DefaultUIMode:    config.UIModeImmersive,
	}
	st, err := store.Open(store.Options{
		DataDir:       cfg.DataDir,
		EnvAPISecret:  apiSecret,
		FlushInterval: time.Hour,
		DefaultSettings: store.RuntimeSettings{
			IdleTimeoutMin:     15,
			DisconnectGraceSec: 60,
			KeepAliveMaxMin:    360,
			AllowPrivateURLs:   true,
			DefaultUIMode:      store.UIModeImmersive,
			ImmersiveMethod:    store.ImmersiveMethodCrop,
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	drv, err := driver.NewForEndpoint(config.DriverSelkies, upstream.HostPort, upstream.HostPort, "", "", upstream.Listener.DialContext)
	if err != nil {
		t.Fatalf("driver.NewForEndpoint: %v", err)
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	px, err := proxy.New(drv, proxy.Hooks{Dial: upstream.Listener.DialContext})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config:    cfg,
		Store:     st,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.tabs.closeGrace = 70 * time.Millisecond
	srv.tabs.pollEvery = 15 * time.Millisecond

	recCookie := httptest.NewRecorder()
	_, _ = srv.sess.IssueCookie(recCookie, httptest.NewRequest(http.MethodGet, "/", nil), "u1")
	cookies := recCookie.Result().Cookies()

	// Verify shell.html completely eliminated popup-banner and contains seamless adopt/switch-back logic.
	shellReq := httptest.NewRequest(http.MethodGet, "/@"+parentURL, nil)
	for _, c := range cookies {
		shellReq.AddCookie(c)
	}
	shellRec := httptest.NewRecorder()
	srv.ServeHTTP(shellRec, shellReq)
	if shellRec.Code != http.StatusOK {
		t.Fatalf("GET /@ code=%d", shellRec.Code)
	}
	shellHTML := shellRec.Body.String()
	for _, forbidden := range []string{"popup-banner", "popup-open-btn", "popup-dismiss-btn", "showPopupFallback", "pendingPopup", "edge-hotspot", "mini-dock"} {
		if strings.Contains(shellHTML, forbidden) {
			t.Fatalf("shell.html must NOT contain %q", forbidden)
		}
	}
	for _, required := range []string{"openPopupHostTab", "frame.contentWindow.open(", "window.open(", "buildPopupShellUrl", "handledPopupIds", "yieldStreamForPopupTab", "splitLocationHashHandoff", "/adopt-popup", "/switch-back", "parentTabStack", "ange_chrome_shell_parent_stack_v1", "saveParentTabStack", "restoreParentTabStack", "history.pushState", "popstate", "ange-audio-control", "relatedTabIds"} {
		if !strings.Contains(shellHTML, required) {
			t.Fatalf("shell.html missing %q", required)
		}
	}

	doShellPost := func(path string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(ShellCSRFHeader, "1")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Open parent tab and subscribe SSE.
	openRec := doShellPost("/shell/api/tabs/open", map[string]string{"url": parentURL})
	if openRec.Code != http.StatusOK {
		t.Fatalf("open parent: %d %s", openRec.Code, openRec.Body.String())
	}
	_, chParent, unsubParent := srv.tabs.Subscribe("tab_parent")

	// 2. Cloud Chrome opens popup_1 -> SSE emits popup event and schedules 25s claim timer.
	ctrl.injectPopup("popup_1", popup1URL, "Detail 1")
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-chParent:
			if ev.Type == "popup" && ev.TabID == "popup_1" {
				goto gotPopup1
			}
		case <-deadline:
			t.Fatal("timed out waiting for popup_1 SSE event")
		}
	}
gotPopup1:

	// 3. Adopt popup_1 via POST /shell/api/tabs/tab_parent/adopt-popup -> cancels 25s timer, links parent->child.
	adoptRec := doShellPost("/shell/api/tabs/tab_parent/adopt-popup", map[string]string{"popupTabId": "popup_1"})
	if adoptRec.Code != http.StatusOK {
		t.Fatalf("adopt-popup: %d %s", adoptRec.Code, adoptRec.Body.String())
	}
	srv.tabs.mu.Lock()
	popMT := srv.tabs.tabs["popup_1"]
	hasPopupTimer := popMT != nil && popMT.closeTimer != nil
	popParent := ""
	if popMT != nil {
		popParent = popMT.parentID
	}
	srv.tabs.mu.Unlock()
	if hasPopupTimer {
		t.Fatal("AdoptPopup must cancel popup_1's 25s auto-close timer")
	}
	if popParent != "tab_parent" {
		t.Fatalf("expected popup_1.parentID == tab_parent, got %q", popParent)
	}

	// 4. Client switches SSE subscription from tab_parent to popup_1 -> tab_parent MUST stay alive (not closed),
	// while AdoptPopup MUST 0ms mute tab_parent so old parent video cannot overlap with popup_1!
	_, _, unsubPopup1 := srv.tabs.Subscribe("popup_1")
	unsubParent()
	time.Sleep(140 * time.Millisecond) // > 2x closeGrace (70ms)

	pages, _ := ctrl.ListTabs(context.Background())
	hasTab := func(list []cdp.TabInfo, id string) bool {
		for _, p := range list {
			if p.ID == id {
				return true
			}
		}
		return false
	}
	if !hasTab(pages, "tab_parent") || !hasTab(pages, "popup_1") {
		t.Fatalf("tab_parent and popup_1 must both stay alive while popup_1 is subscribed, got %+v", pages)
	}
	foundParentMuteOnAdopt := false
	for _, mc := range ctrl.snapshotMediaCalls() {
		if mc.tabID == "tab_parent" && mc.muted {
			foundParentMuteOnAdopt = true
		}
	}
	if !foundParentMuteOnAdopt {
		t.Fatalf("AdoptPopup must 0ms mute hostTabID tab_parent to prevent dual audio, got %+v", ctrl.snapshotMediaCalls())
	}

	// 5. Browser Back -> POST /shell/api/tabs/tab_parent/switch-back {"closeTabId":"popup_1"}:
	// immediately mutes and closes popup_1, activates and unmutes tab_parent.
	_, _, unsubParent2 := srv.tabs.Subscribe("tab_parent")
	unsubPopup1()
	backRec := doShellPost("/shell/api/tabs/tab_parent/switch-back", map[string]string{"closeTabId": "popup_1"})
	if backRec.Code != http.StatusOK {
		t.Fatalf("switch-back: %d %s", backRec.Code, backRec.Body.String())
	}
	pagesAfterBack, _ := ctrl.ListTabs(context.Background())
	if !hasTab(pagesAfterBack, "tab_parent") || hasTab(pagesAfterBack, "popup_1") {
		t.Fatalf("expected popup_1 closed and tab_parent alive after switch-back, got %+v", pagesAfterBack)
	}
	var foundChildMute, foundParentUnmute bool
	unmuteDeadline := time.Now().Add(120 * time.Millisecond)
	for time.Now().Before(unmuteDeadline) {
		for _, mc := range ctrl.snapshotMediaCalls() {
			if mc.tabID == "popup_1" && mc.muted {
				foundChildMute = true
			}
			if mc.tabID == "tab_parent" && !mc.muted {
				foundParentUnmute = true
			}
		}
		if foundChildMute && foundParentUnmute {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !foundChildMute || !foundParentUnmute {
		t.Fatalf("expected 0ms SetTabMediaMuted(popup_1, true) and SetTabMediaMuted(tab_parent, false) during switch-back, got %+v", ctrl.snapshotMediaCalls())
	}

	// 6. Adopt popup_2, then close host browser tab (POST /shell/api/tabs/popup_2/detach with text/plain sendBeacon JSON):
	// BOTH popup_2 and tab_parent must be muted at 0ms and destroyed after closeGrace!
	ctrl.injectPopup("popup_2", popup2URL, "Detail 2")
	adopt2Rec := doShellPost("/shell/api/tabs/tab_parent/adopt-popup", map[string]string{"popupTabId": "popup_2"})
	if adopt2Rec.Code != http.StatusOK {
		t.Fatalf("adopt popup_2: %d %s", adopt2Rec.Code, adopt2Rec.Body.String())
	}
	_, _, unsubPopup2 := srv.tabs.Subscribe("popup_2")
	unsubParent2()

	beaconReq := httptest.NewRequest(http.MethodPost, "/shell/api/tabs/popup_2/detach", strings.NewReader(`{"relatedTabIds":["tab_parent"]}`))
	beaconReq.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	for _, c := range cookies {
		beaconReq.AddCookie(c)
	}
	beaconRec := httptest.NewRecorder()
	srv.ServeHTTP(beaconRec, beaconReq)
	if beaconRec.Code != http.StatusOK {
		t.Fatalf("detach beacon: %d %s", beaconRec.Code, beaconRec.Body.String())
	}

	// Verify 0ms mute on BOTH tab_parent and popup_2 before closeGrace expires!
	muteDeadline := time.Now().Add(60 * time.Millisecond)
	var mutedParent, mutedPopup2 bool
	for time.Now().Before(muteDeadline) {
		for _, mc := range ctrl.snapshotMediaCalls() {
			if mc.tabID == "tab_parent" && mc.muted {
				mutedParent = true
			}
			if mc.tabID == "popup_2" && mc.muted {
				mutedPopup2 = true
			}
		}
		if mutedParent && mutedPopup2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !mutedParent || !mutedPopup2 {
		t.Fatalf("expected 0ms mute on both tab_parent and popup_2 on detach, got %+v", ctrl.snapshotMediaCalls())
	}

	unsubPopup2()
	destroyDeadline := time.Now().Add(600 * time.Millisecond)
	for time.Now().Before(destroyDeadline) {
		curPages, _ := ctrl.ListTabs(context.Background())
		if !hasTab(curPages, "tab_parent") && !hasTab(curPages, "popup_2") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	finalPages, _ := ctrl.ListTabs(context.Background())
	if hasTab(finalPages, "tab_parent") || hasTab(finalPages, "popup_2") {
		t.Fatalf("expected both tab_parent and popup_2 destroyed after group detach, got %+v", finalPages)
	}
}

func TestPoolAudioOnStartAndSelkiesAudioAndCursorHeadInjection(t *testing.T) {
	// 1. Verify PoolManager container spec sets SELKIES_AUDIO_ON_START=true by default.
	st, err := store.Open(store.Options{
		DataDir:       t.TempDir(),
		EnvAPISecret:  strings.Repeat("P", 32),
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		DataDir:             t.TempDir(),
		Driver:              config.DriverSelkies,
		PoolEnabled:         true,
		PoolNetwork:         "ange-chrome-net",
		MaxActiveBrowsers:   2,
		BrowserTemplate:     config.DefaultBrowserTemplateConfig(),
		StopTimeout:         5 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          time.Hour,
		KeepAliveMaxMin:     60,
		ProbeMaxConcurrency: 2,
	}
	pool, err := lifecycle.NewPoolManager(lifecycle.PoolOptions{
		Config: cfg,
		Docker: noopPoolDocker{},
		Store:  st,
	})
	if err != nil {
		t.Fatalf("NewPoolManager: %v", err)
	}
	defer pool.Close()

	wsID, err := store.DeriveWorkspaceIdentity("panel", "alice")
	if err != nil {
		t.Fatalf("DeriveWorkspaceIdentity: %v", err)
	}
	spec := pool.BuildContainerSpec(wsID, store.UIModeImmersive)
	foundAudioOnStart := false
	foundAudioFrameMs := false
	foundAutoplayFlag := false
	for _, kv := range spec.Env {
		if kv == "SELKIES_AUDIO_ON_START=true" {
			foundAudioOnStart = true
		}
		if kv == "SELKIES_AUDIO_FRAME_DURATION_MS=10" {
			foundAudioFrameMs = true
		}
		if strings.HasPrefix(kv, "CHROME_CLI=") && strings.Contains(kv, "--autoplay-policy=no-user-gesture-required") {
			foundAutoplayFlag = true
		}
	}
	if !foundAudioOnStart || !foundAudioFrameMs || !foundAutoplayFlag {
		t.Fatalf("expected SELKIES_AUDIO_ON_START=true, SELKIES_AUDIO_FRAME_DURATION_MS=10, and --autoplay-policy=no-user-gesture-required in container env, got %v", spec.Env)
	}

	// 2. Verify buildSelkiesHeadSnippet injects AudioContext low-latency wrapper (without unlock pill) and CSSStyleDeclaration cursor mapper.
	srv, err := New(Dependencies{
		Config: cfg,
		Pool:   pool,
		Store:  st,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/_s/", nil)
	snippet := srv.buildSelkiesHeadSnippet(req)
	for _, want := range []string{
		`wrapAC('AudioContext')`,
		`wrapAC('webkitAudioContext')`,
		`latencyHint:'interactive'`,
		`ange-audio-control`,
		`agAudioMutedByShell`,
		`CSSStyleDeclaration.prototype.setProperty`,
		`/shell/api/cursor-map`,
		`0xcbf29ce484222325`,
		`0x100000001b3`,
	} {
		if !strings.Contains(snippet, want) {
			t.Fatalf("buildSelkiesHeadSnippet missing %q", want)
		}
	}
	for _, notWant := range []string{
		`ange-audio-unlock-pill`,
		`点击开启声音`,
	} {
		if strings.Contains(snippet, notWant) {
			t.Fatalf("buildSelkiesHeadSnippet must NOT contain %q", notWant)
		}
	}

	// 3. Execute the injected JS in Node VM (when node is available) to verify runtime AudioContext unlock/suspend/resume & 0ms cached cursor replacement.
	if nodePath, lookErr := exec.LookPath("node"); lookErr == nil {
		audioJS := buildAudioUnlockAndControlJS()
		cursorJS := buildNativeCursorMapperJS()
		harness := `
const assert = require('assert');
let listeners = {};
let createdOpts = [];
let resumeCalls = 0;
let suspendCalls = 0;
class FakeAC {
  constructor(opts) {
    createdOpts.push(opts);
    this.state = 'suspended';
  }
  resume() { resumeCalls++; this.state = 'running'; return Promise.resolve(); }
  suspend() { suspendCalls++; this.state = 'suspended'; return Promise.resolve(); }
  addEventListener() {}
}
const styleStore = {};
function CSSStyleDeclaration() {}
CSSStyleDeclaration.prototype.setProperty = function(p, v, prio) {
  styleStore[p] = { v, prio };
};
CSSStyleDeclaration.prototype.getPropertyValue = function(p) {
  return styleStore[p] ? styleStore[p].v : '';
};
let resolveFetch;
global.CSSStyleDeclaration = CSSStyleDeclaration;
global.document = { visibilityState: 'visible', createElement: () => ({ getContext: () => null }) };
global.window = {
  location: { origin: 'https://chrome.local' },
  AudioContext: FakeAC,
  addEventListener: (ev, fn) => { (listeners[ev] = listeners[ev] || []).push(fn); },
  fetch: () => new Promise((r) => { resolveFetch = r; }),
};
` + audioJS + "\n" + cursorJS + `
// Selkies constructs AudioContext({sampleRate: 48000}) without latencyHint -> wrapper injects latencyHint:'interactive' and auto-resumes!
const ctx = new window.AudioContext({ sampleRate: 48000 });
assert.strictEqual(createdOpts[0].sampleRate, 48000);
assert.strictEqual(createdOpts[0].latencyHint, 'interactive');
assert.strictEqual(ctx.state, 'running');
assert.strictEqual(resumeCalls, 1);

// Same-origin suspend message sets agAudioMutedByShell=true and suspends running AudioContext
listeners.message.forEach((fn) => fn({ origin: 'https://chrome.local', data: { type: 'ange-audio-control', action: 'suspend' } }));
assert.strictEqual(ctx.state, 'suspended');
assert.strictEqual(suspendCalls, 1);

// User gesture while muted by shell must NOT unmute backgrounded frame
listeners.pointerdown.forEach((fn) => fn());
assert.strictEqual(ctx.state, 'suspended');

// Same-origin resume/unlock message restores running state
listeners.message.forEach((fn) => fn({ origin: 'https://chrome.local', data: { type: 'ange-audio-control', action: 'unlock' } }));
assert.strictEqual(ctx.state, 'running');
`
		cmd := exec.Command(nodePath, "-e", harness)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("Node runtime verification of injected AudioContext/Cursor JS failed: %v\n%s", runErr, string(out))
		}
	}
}

func buildSyntheticXcursorFile(frames []struct {
	size   uint32
	width  uint32
	height uint32
	bgra   []byte
}) []byte {
	ntoc := uint32(len(frames))
	hdrSize := uint32(16)
	tocBytes := ntoc * 12
	offset := hdrSize + tocBytes

	var buf bytes.Buffer
	buf.WriteString("Xcur")
	_ = binary.Write(&buf, binary.LittleEndian, hdrSize)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0x00010000))
	_ = binary.Write(&buf, binary.LittleEndian, ntoc)

	positions := make([]uint32, len(frames))
	for i, f := range frames {
		positions[i] = offset
		offset += 36 + uint32(len(f.bgra))
		_ = binary.Write(&buf, binary.LittleEndian, uint32(0xfffd0002))
		_ = binary.Write(&buf, binary.LittleEndian, f.size)
		_ = binary.Write(&buf, binary.LittleEndian, positions[i])
	}
	for _, f := range frames {
		_ = binary.Write(&buf, binary.LittleEndian, uint32(36))
		_ = binary.Write(&buf, binary.LittleEndian, uint32(0xfffd0002))
		_ = binary.Write(&buf, binary.LittleEndian, f.size)
		_ = binary.Write(&buf, binary.LittleEndian, uint32(1))
		_ = binary.Write(&buf, binary.LittleEndian, f.width)
		_ = binary.Write(&buf, binary.LittleEndian, f.height)
		_ = binary.Write(&buf, binary.LittleEndian, uint32(0)) // xhot
		_ = binary.Write(&buf, binary.LittleEndian, uint32(0)) // yhot
		_ = binary.Write(&buf, binary.LittleEndian, uint32(50))
		buf.Write(f.bgra)
	}
	return buf.Bytes()
}

func computeGoReferenceCursorSigs(w, h int, rgba []byte) (fullSig, trimSig string) {
	const (
		fnvOffset uint64 = 0xcbf29ce484222325
		fnvPrime  uint64 = 0x100000001b3
	)
	hFull := fnvOffset
	codes := make([]byte, w*h)
	minX, minY := w, h
	maxX, maxY := -1, -1
	off := 0
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, a := rgba[off], rgba[off+1], rgba[off+3]
			var c byte
			if a >= 128 {
				if int(r) > int(g)+30 {
					c = 2
				} else {
					c = 1
				}
				if x < minX {
					minX = x
				}
				if x > maxX {
					maxX = x
				}
				if y < minY {
					minY = y
				}
				if y > maxY {
					maxY = y
				}
			}
			codes[y*w+x] = c
			hFull = (hFull ^ uint64(c)) * fnvPrime
			off += 4
		}
	}
	fullSig = fmt.Sprintf("%dx%d:%016x", w, h, hFull)
	if maxX >= minX && maxY >= minY {
		tw := maxX - minX + 1
		th := maxY - minY + 1
		hTrim := fnvOffset
		for ty := minY; ty <= maxY; ty++ {
			for tx := 0; tx < tw; tx++ {
				hTrim = (hTrim ^ uint64(codes[ty*w+minX+tx])) * fnvPrime
			}
		}
		trimSig = fmt.Sprintf("t:%dx%d:%016x", tw, th, hTrim)
	}
	return fullSig, trimSig
}

func rgbaToBGRA(rgba []byte) []byte {
	out := make([]byte, len(rgba))
	for i := 0; i+3 < len(rgba); i += 4 {
		out[i] = rgba[i+2]   // B
		out[i+1] = rgba[i+1] // G
		out[i+2] = rgba[i]   // R
		out[i+3] = rgba[i+3] // A
	}
	return out
}

func TestCursorMapEndpointCacheFallbackAndPythonJSPixelSignatureParity(t *testing.T) {
	baseDir := t.TempDir()
	apiSecret := strings.Repeat("C", 32)
	st, err := store.Open(store.Options{
		DataDir:       filepath.Join(baseDir, "gateway"),
		EnvAPISecret:  apiSecret,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		DataDir:             filepath.Join(baseDir, "gateway"),
		HostDataDir:         baseDir,
		Driver:              config.DriverSelkies,
		PoolEnabled:         true,
		PoolNetwork:         "ange-chrome-net",
		MaxActiveBrowsers:   2,
		BrowserTemplate:     config.DefaultBrowserTemplateConfig(),
		InsecureCookie:      true,
		StopTimeout:         5 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          time.Hour,
		KeepAliveMaxMin:     60,
		ProbeMaxConcurrency: 2,
	}
	pool, err := lifecycle.NewPoolManager(lifecycle.PoolOptions{
		Config: cfg,
		Docker: noopPoolDocker{},
		Store:  st,
	})
	if err != nil {
		t.Fatalf("NewPoolManager: %v", err)
	}
	defer pool.Close()

	srv, err := New(Dependencies{
		Config: cfg,
		Pool:   pool,
		Store:  st,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	// 1. Unauthenticated GET /shell/api/cursor-map -> 401
	unauthRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/shell/api/cursor-map", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without session cookie, got %d", unauthRec.Code)
	}

	// Issue workspace cookie for panel/alice
	aliceID, err := store.DeriveWorkspaceIdentity("panel", "alice")
	if err != nil {
		t.Fatalf("DeriveWorkspaceIdentity(alice): %v", err)
	}
	bobID, err := store.DeriveWorkspaceIdentity("panel", "bob")
	if err != nil {
		t.Fatalf("DeriveWorkspaceIdentity(bob): %v", err)
	}

	issueViaLaunch := func(userID string) []*http.Cookie {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"userId": userID, "wakeNow": false})
		tkReq := httptest.NewRequest(http.MethodPost, "/api/v1/tickets", bytes.NewReader(raw))
		tkReq.Header.Set("Authorization", "Bearer "+apiSecret)
		tkReq.Header.Set("Content-Type", "application/json")
		tkRec := httptest.NewRecorder()
		srv.ServeHTTP(tkRec, tkReq)
		if tkRec.Code != http.StatusOK {
			t.Fatalf("tickets(%s): %d %s", userID, tkRec.Code, tkRec.Body.String())
		}
		var out struct {
			LaunchPath string `json:"launchPath"`
		}
		_ = json.Unmarshal(tkRec.Body.Bytes(), &out)
		lRec := httptest.NewRecorder()
		srv.ServeHTTP(lRec, httptest.NewRequest(http.MethodGet, out.LaunchPath, nil))
		return lRec.Result().Cookies()
	}

	aliceCookies := issueViaLaunch("alice")
	bobCookies := issueViaLaunch("bob")

	doGetCursorMap := func(cookies []*http.Cookie, ifNoneMatch string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/shell/api/cursor-map", nil)
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 2. Before any container generates .ange-cursor-map.json -> fallback {"v":1,"map":{}} with headers
	emptyRec := doGetCursorMap(aliceCookies, "")
	if emptyRec.Code != http.StatusOK || strings.TrimSpace(emptyRec.Body.String()) != `{"v":1,"map":{}}` {
		t.Fatalf("expected empty cursor-map fallback, got code=%d body=%s", emptyRec.Code, emptyRec.Body.String())
	}
	if cc := emptyRec.Header().Get("Cache-Control"); cc != "private, max-age=300" {
		t.Fatalf("expected Cache-Control: private, max-age=300, got %q", cc)
	}
	if emptyRec.Header().Get("ETag") == "" {
		t.Fatal("expected ETag header on cursor-map response")
	}

	// 3. Extract the production Python Xcursor generator from deploy/init/20-chrome-keepalive.sh and run it
	// against synthetic Xcursor theme files, then cross-verify bit-for-bit parity with Go & Node JS FNV-1a!
	scriptBytes, err := os.ReadFile(filepath.Join("..", "..", "deploy", "init", "20-chrome-keepalive.sh"))
	if err != nil {
		t.Fatalf("ReadFile 20-chrome-keepalive.sh: %v", err)
	}
	scriptText := string(scriptBytes)
	const beginMarker = "# BEGIN_ANGE_XCURSOR_GEN_PY\n"
	const endMarker = "# END_ANGE_XCURSOR_GEN_PY"
	bIdx := strings.Index(scriptText, beginMarker)
	eIdx := strings.Index(scriptText, endMarker)
	if bIdx < 0 || eIdx <= bIdx {
		t.Fatal("failed to locate Python Xcursor generator markers in 20-chrome-keepalive.sh")
	}
	pyCode := scriptText[bIdx+len(beginMarker) : eIdx]

	pyPath := findWorkingPython3()
	if pyPath == "" {
		t.Skip("working python3 not found on PATH")
	}

	themeCursorsDir := filepath.Join(baseDir, "mock-icons", "Adwaita", "cursors")
	if err := os.MkdirAll(themeCursorsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll cursors: %v", err)
	}

	// Build 4x4 test RGBA bitmaps with transparent margins:
	// (a) default arrow (white/black silhouette at (1,1) and (2,2))
	defaultRGBA := make([]byte, 4*4*4)
	setPx := func(buf []byte, x, y int, r, g, b, a byte) {
		i := (y*4 + x) * 4
		buf[i], buf[i+1], buf[i+2], buf[i+3] = r, g, b, a
	}
	setPx(defaultRGBA, 1, 1, 255, 255, 255, 255)
	setPx(defaultRGBA, 1, 2, 20, 20, 20, 240)

	// (b) pointer hand (opaque at (2,1), (2,2), (1,2))
	pointerRGBA := make([]byte, 4*4*4)
	setPx(pointerRGBA, 2, 1, 255, 255, 255, 255)
	setPx(pointerRGBA, 2, 2, 255, 255, 255, 255)
	setPx(pointerRGBA, 1, 2, 10, 10, 10, 255)

	// (c) copy vs no-drop: identical geometric silhouette (1,1)+(2,1), differing ONLY in green/neutral vs red (r > g + 30)!
	copyRGBA := make([]byte, 4*4*4)
	setPx(copyRGBA, 1, 1, 30, 190, 60, 255)
	setPx(copyRGBA, 2, 1, 250, 250, 250, 255)

	noDropRGBA := make([]byte, 4*4*4)
	setPx(noDropRGBA, 1, 1, 220, 30, 30, 255) // r (220) > g (30) + 30 -> code 2!
	setPx(noDropRGBA, 2, 1, 250, 250, 250, 255)

	// (d) wait animated 2-frame cursor
	waitFrame1 := make([]byte, 4*4*4)
	setPx(waitFrame1, 0, 0, 200, 200, 200, 255)
	waitFrame2 := make([]byte, 4*4*4)
	setPx(waitFrame2, 3, 3, 200, 200, 200, 255)

	writeSingleXcur := func(name string, rgba []byte) {
		raw := buildSyntheticXcursorFile([]struct {
			size   uint32
			width  uint32
			height uint32
			bgra   []byte
		}{{size: 24, width: 4, height: 4, bgra: rgbaToBGRA(rgba)}})
		if wErr := os.WriteFile(filepath.Join(themeCursorsDir, name), raw, 0o644); wErr != nil {
			t.Fatalf("WriteFile(%s): %v", name, wErr)
		}
	}
	writeSingleXcur("default", defaultRGBA)
	writeSingleXcur("hand2", pointerRGBA)
	writeSingleXcur("copy", copyRGBA)
	writeSingleXcur("no-drop", noDropRGBA)
	// Adwaita symlink quirk: move -> default! Must resolve to "default", NOT "move"!
	if err := os.Symlink("default", filepath.Join(themeCursorsDir, "move")); err != nil {
		t.Fatalf("Symlink move->default: %v", err)
	}
	waitXcur := buildSyntheticXcursorFile([]struct {
		size   uint32
		width  uint32
		height uint32
		bgra   []byte
	}{
		{size: 24, width: 4, height: 4, bgra: rgbaToBGRA(waitFrame1)},
		{size: 24, width: 4, height: 4, bgra: rgbaToBGRA(waitFrame2)},
	})
	if err := os.WriteFile(filepath.Join(themeCursorsDir, "wait"), waitXcur, 0o644); err != nil {
		t.Fatalf("WriteFile(wait): %v", err)
	}

	aliceOutPath := filepath.Join(baseDir, "users", aliceID.Slug, "config", ".ange-cursor-map.json")
	runPyGen := func() {
		t.Helper()
		cmd := exec.Command(pyPath, "-c", pyCode)
		cmd.Env = append(os.Environ(),
			"ANGE_CURSOR_OUT="+aliceOutPath,
			"ANGE_CURSOR_DIRS="+themeCursorsDir,
		)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("python3 cursor generator failed: %v\n%s", runErr, string(out))
		}
	}
	runPyGen()

	// Second run with unchanged directory mtime must hit 0ms cache without rewriting the file.
	st1, err := os.Stat(aliceOutPath)
	if err != nil {
		t.Fatalf("Stat generated cursor map: %v", err)
	}
	time.Sleep(15 * time.Millisecond)
	runPyGen()
	st2, err := os.Stat(aliceOutPath)
	if err != nil || !st1.ModTime().Equal(st2.ModTime()) {
		t.Fatalf("expected idempotent 0ms skip on unchanged theme mtime: t1=%v t2=%v", st1.ModTime(), st2.ModTime())
	}

	// 4. GET /shell/api/cursor-map for Alice reads her workspace file; Bob falls back to Alice's sibling file!
	aliceRec := doGetCursorMap(aliceCookies, "")
	if aliceRec.Code != http.StatusOK {
		t.Fatalf("Alice GET /shell/api/cursor-map: %d %s", aliceRec.Code, aliceRec.Body.String())
	}
	etag1 := aliceRec.Header().Get("ETag")
	if etag1 == "" || etag1 == emptyCursorMapETag {
		t.Fatalf("expected content hash ETag, got %q", etag1)
	}

	// If-None-Match returns 304 Not Modified
	notModRec := doGetCursorMap(aliceCookies, etag1)
	if notModRec.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified for matching ETag, got %d", notModRec.Code)
	}

	// Bob (no config/.ange-cursor-map.json yet) seamlessly gets sibling fallback!
	_ = bobID
	bobRec := doGetCursorMap(bobCookies, "")
	if bobRec.Code != http.StatusOK || bobRec.Body.String() != aliceRec.Body.String() {
		t.Fatalf("expected Bob to fall back to sibling .ange-cursor-map.json, code=%d", bobRec.Code)
	}

	var parsed struct {
		V     int               `json:"v"`
		Theme string            `json:"theme"`
		Map   map[string]string `json:"map"`
	}
	if err := json.Unmarshal(aliceRec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("Unmarshal cursor-map: %v", err)
	}
	if parsed.V != 1 || parsed.Theme != "Adwaita" {
		t.Fatalf("unexpected header metadata: v=%d theme=%q", parsed.V, parsed.Theme)
	}

	// Verify exact bit-for-bit signature parity across Python (BGRA), Go (RGBA), and Frontend JS (Canvas RGBA)!
	cases := []struct {
		name    string
		rgba    []byte
		wantCSS string
	}{
		{name: "default (wins over move symlink)", rgba: defaultRGBA, wantCSS: "default"},
		{name: "pointer (from hand2 alias)", rgba: pointerRGBA, wantCSS: "pointer"},
		{name: "copy (neutral/green)", rgba: copyRGBA, wantCSS: "copy"},
		{name: "no-drop (red r > g + 30)", rgba: noDropRGBA, wantCSS: "no-drop"},
		{name: "wait frame 1", rgba: waitFrame1, wantCSS: "wait"},
		{name: "wait frame 2", rgba: waitFrame2, wantCSS: "wait"},
	}

	for _, tc := range cases {
		fullSig, trimSig := computeGoReferenceCursorSigs(4, 4, tc.rgba)
		if got := parsed.Map[fullSig]; got != tc.wantCSS {
			t.Fatalf("%s: map[%s] = %q, want %q (full map=%v)", tc.name, fullSig, got, tc.wantCSS, parsed.Map)
		}
		if trimSig == "" || parsed.Map[trimSig] != tc.wantCSS {
			t.Fatalf("%s: map[%s] = %q, want %q", tc.name, trimSig, parsed.Map[trimSig], tc.wantCSS)
		}
	}

	// Cross-check with Node executing the exact JS FNV-1a algorithm from buildNativeCursorMapperJS!
	if nodePath, lookErr := exec.LookPath("node"); lookErr == nil {
		type jsCheckItem struct {
			RGBA     []int  `json:"rgba"`
			WantFull string `json:"wantFull"`
			WantTrim string `json:"wantTrim"`
		}
		items := make([]jsCheckItem, 0, len(cases))
		for _, tc := range cases {
			fSig, tSig := computeGoReferenceCursorSigs(4, 4, tc.rgba)
			arr := make([]int, len(tc.rgba))
			for i, b := range tc.rgba {
				arr[i] = int(b)
			}
			items = append(items, jsCheckItem{RGBA: arr, WantFull: fSig, WantTrim: tSig})
		}
		itemsJSON, _ := json.Marshal(items)
		jsParityScript := `
const assert = require('assert');
const FNV_OFFSET = BigInt('0xcbf29ce484222325');
const FNV_PRIME = BigInt('0x100000001b3');
const MASK64 = BigInt('0xffffffffffffffff');
function computeCursorSigs(w, h, data) {
  let hFull = FNV_OFFSET;
  const codes = new Uint8Array(w * h);
  let minX = w, minY = h, maxX = -1, maxY = -1;
  let off = 0;
  for (let y = 0; y < h; y++) {
    const rowBase = y * w;
    for (let x = 0; x < w; x++) {
      const a = data[off + 3];
      let c = 0;
      if (a >= 128) {
        const r = data[off];
        const g = data[off + 1];
        c = (r > g + 30) ? 2 : 1;
        if (x < minX) minX = x;
        if (x > maxX) maxX = x;
        if (y < minY) minY = y;
        if (y > maxY) maxY = y;
      }
      codes[rowBase + x] = c;
      hFull = ((hFull ^ BigInt(c)) * FNV_PRIME) & MASK64;
      off += 4;
    }
  }
  const fullSig = w + 'x' + h + ':' + hFull.toString(16).padStart(16, '0');
  let trimSig = '';
  if (maxX >= minX && maxY >= minY) {
    const tw = maxX - minX + 1;
    const th = maxY - minY + 1;
    let hTrim = FNV_OFFSET;
    for (let ty = minY; ty <= maxY; ty++) {
      const rStart = ty * w + minX;
      for (let tx = 0; tx < tw; tx++) {
        hTrim = ((hTrim ^ BigInt(codes[rStart + tx])) * FNV_PRIME) & MASK64;
      }
    }
    trimSig = 't:' + tw + 'x' + th + ':' + hTrim.toString(16).padStart(16, '0');
  }
  return { full: fullSig, trim: trimSig };
}
const items = ` + string(itemsJSON) + `;
for (const it of items) {
  const got = computeCursorSigs(4, 4, Uint8ClampedArray.from(it.rgba));
  assert.strictEqual(got.full, it.wantFull);
  assert.strictEqual(got.trim, it.wantTrim);
}
`
		cmd := exec.Command(nodePath, "-e", jsParityScript)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("JS <-> Python cursor signature parity failed: %v\n%s", runErr, string(out))
		}
	}

	// 5. Updating file on disk with newer mtime invalidates memory cache automatically.
	updatedJSON := []byte(`{"v":1,"theme":"Adwaita","mtime":999,"map":{"1x1:0000000000000001":"grab"}}`)
	if err := os.WriteFile(aliceOutPath, updatedJSON, 0o644); err != nil {
		t.Fatalf("WriteFile updated cursor map: %v", err)
	}
	future := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(aliceOutPath, future, future)

	refreshedRec := doGetCursorMap(aliceCookies, etag1)
	if refreshedRec.Code != http.StatusOK || !strings.Contains(refreshedRec.Body.String(), `"grab"`) {
		t.Fatalf("expected updated mtime to refresh memory cache, got code=%d body=%s", refreshedRec.Code, refreshedRec.Body.String())
	}
}

func findWorkingPython3() string {
	var candidates []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir != "" {
			candidates = append(candidates, filepath.Join(dir, "python3"))
		}
	}
	candidates = append(candidates, "/usr/bin/python3", "/opt/homebrew/bin/python3", "/usr/local/bin/python3")
	seen := make(map[string]struct{}, len(candidates))
	for _, c := range candidates {
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		fi, err := os.Stat(c)
		if err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
			continue
		}
		if err := exec.Command(c, "-c", "import sys").Run(); err == nil {
			return c
		}
	}
	return ""
}

func TestPulseAudioLowLatencyAnchorDaemonEventSubscribeFlockAndSigterm(t *testing.T) {
	scriptBytes, err := os.ReadFile(filepath.Join("..", "..", "deploy", "init", "20-chrome-keepalive.sh"))
	if err != nil {
		t.Fatalf("ReadFile 20-chrome-keepalive.sh: %v", err)
	}
	scriptText := string(scriptBytes)
	if strings.Contains(scriptText, "--process-time-msec") {
		t.Fatal("20-chrome-keepalive.sh must NOT contain --process-time-msec (prevents 500 usec high-CPU wakeup loop)")
	}
	for _, hook := range []string{
		`upsert_pulse_daemon_conf "/config/.config/pulse/daemon.conf"`,
		`default-sample-rate = 48000`,
		`alternate-sample-rate = 48000`,
		`AUDIO_ANCHOR_SCRIPT="/tmp/ange-audio-anchor.py"`,
		`nohup /usr/bin/python3 "${AUDIO_ANCHOR_SCRIPT}" >/dev/null 2>&1 </dev/null &`,
		`su -s /bin/sh abc -c 'nohup /usr/bin/python3 /tmp/ange-audio-anchor.py >/dev/null 2>&1 </dev/null &'`,
	} {
		if !strings.Contains(scriptText, hook) {
			t.Fatalf("20-chrome-keepalive.sh missing required audio/pulse hook: %s", hook)
		}
	}

	// Verify upsert_pulse_daemon_conf runs BEFORE audio anchor launch and merges existing custom lines non-destructively.
	if pulseCallIdx, anchorIdx := strings.Index(scriptText, `upsert_pulse_daemon_conf "/config/.config/pulse/daemon.conf"`), strings.Index(scriptText, `AUDIO_ANCHOR_SCRIPT=`); pulseCallIdx < 0 || anchorIdx <= pulseCallIdx {
		t.Fatalf("expected upsert_pulse_daemon_conf (%d) before AUDIO_ANCHOR_SCRIPT (%d)", pulseCallIdx, anchorIdx)
	}
	if bashPath, bErr := exec.LookPath("bash"); bErr == nil {
		const pBegin = "# BEGIN_ANGE_PULSE_DAEMON_CONF_SH\n"
		const pEnd = "# END_ANGE_PULSE_DAEMON_CONF_SH"
		pb := strings.Index(scriptText, pBegin)
		pe := strings.Index(scriptText, pEnd)
		if pb < 0 || pe <= pb {
			t.Fatal("failed to locate pulse daemon.conf helper markers in 20-chrome-keepalive.sh")
		}
		pulseSh := scriptText[pb+len(pBegin) : pe]
		pulseDir := filepath.Join(t.TempDir(), "pulse")
		confA := filepath.Join(pulseDir, "daemon.conf")
		runUpsert := func(target string) {
			t.Helper()
			cmd := exec.Command(bashPath, "-c", "set -eu\n"+pulseSh+"\nupsert_pulse_daemon_conf \"$1\"", "bash", target)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("upsert_pulse_daemon_conf(%s) failed: %v\n%s", target, err, string(out))
			}
		}
		// (a) Missing directory & file -> creates directory and writes both 48000 keys.
		runUpsert(confA)
		gotA, err := os.ReadFile(confA)
		if err != nil {
			t.Fatalf("ReadFile confA: %v", err)
		}
		wantFresh := "default-sample-rate = 48000\nalternate-sample-rate = 48000\n"
		if string(gotA) != wantFresh {
			t.Fatalf("fresh daemon.conf = %q, want %q", string(gotA), wantFresh)
		}
		// (b) Existing file with user custom lines, comments, old 44100 rate, and no trailing newline -> updates/appends non-destructively & idempotently.
		confB := filepath.Join(t.TempDir(), "custom", "pulse", "daemon.conf")
		if err := os.MkdirAll(filepath.Dir(confB), 0o755); err != nil {
			t.Fatalf("MkdirAll confB: %v", err)
		}
		seedB := "; default-sample-rate = 44100\nflat-volumes = no\ndefault-sample-rate = 44100\nresample-method = speex-float-1"
		if err := os.WriteFile(confB, []byte(seedB), 0o644); err != nil {
			t.Fatalf("WriteFile seedB: %v", err)
		}
		runUpsert(confB)
		gotB1, err := os.ReadFile(confB)
		if err != nil {
			t.Fatalf("ReadFile confB #1: %v", err)
		}
		wantCustom := "; default-sample-rate = 44100\nflat-volumes = no\ndefault-sample-rate = 48000\nresample-method = speex-float-1\nalternate-sample-rate = 48000\n"
		if string(gotB1) != wantCustom {
			t.Fatalf("merged daemon.conf =\n%s\nwant:\n%s", string(gotB1), wantCustom)
		}
		runUpsert(confB)
		gotB2, err := os.ReadFile(confB)
		if err != nil || string(gotB2) != wantCustom {
			t.Fatalf("second upsert_pulse_daemon_conf not idempotent: %q", string(gotB2))
		}
	}

	const beginMarker = "# BEGIN_ANGE_AUDIO_ANCHOR_PY\n"
	const endMarker = "# END_ANGE_AUDIO_ANCHOR_PY"
	bIdx := strings.Index(scriptText, beginMarker)
	eIdx := strings.Index(scriptText, endMarker)
	if bIdx < 0 || eIdx <= bIdx {
		t.Fatal("failed to locate Python audio anchor markers in 20-chrome-keepalive.sh")
	}
	pyCode := scriptText[bIdx+len(beginMarker) : eIdx]

	pyPath := findWorkingPython3()
	if pyPath == "" {
		t.Skip("working python3 not found on PATH")
	}

	tmpDir := t.TempDir()
	anchorPyPath := filepath.Join(tmpDir, "ange-audio-anchor.py")
	if err := os.WriteFile(anchorPyPath, []byte(pyCode), 0o755); err != nil {
		t.Fatalf("WriteFile anchor.py: %v", err)
	}

	// 1. Python syntax verification via py_compile.
	if out, err := exec.Command(pyPath, "-m", "py_compile", anchorPyPath).CombinedOutput(); err != nil {
		t.Fatalf("python3 -m py_compile failed: %v\n%s", err, string(out))
	}

	// Graceful 0-exit check when pactl/pacat binary does not exist.
	missingCmd := exec.Command(pyPath, anchorPyPath)
	missingCmd.Env = append(os.Environ(),
		"ANGE_AUDIO_ANCHOR_LOCK_FILE="+filepath.Join(tmpDir, "missing.lock"),
		"ANGE_AUDIO_ANCHOR_PACTL="+filepath.Join(tmpDir, "no-such-pactl"),
	)
	if out, err := missingCmd.CombinedOutput(); err != nil {
		t.Fatalf("expected exit 0 when pactl missing, got err=%v out=%s", err, string(out))
	}

	// 2. Prepare fake pactl, fake pacat, XDG_RUNTIME_DIR/pulse/native, and initial sink table without "output".
	runtimeDir := filepath.Join(tmpDir, "xdg")
	if err := os.MkdirAll(filepath.Join(runtimeDir, "pulse"), 0o700); err != nil {
		t.Fatalf("MkdirAll pulse dir: %v", err)
	}
	pulseSock := filepath.Join(runtimeDir, "pulse", "native")
	if err := os.WriteFile(pulseSock, []byte("sock"), 0o600); err != nil {
		t.Fatalf("WriteFile pulse/native: %v", err)
	}
	zeroFile := filepath.Join(tmpDir, "zero.raw")
	if err := os.WriteFile(zeroFile, make([]byte, 64), 0o644); err != nil {
		t.Fatalf("WriteFile zero.raw: %v", err)
	}
	sinksFile := filepath.Join(tmpDir, "sinks.txt")
	if err := os.WriteFile(sinksFile, []byte("0\tauto_null\tmodule-null-sink.c\ts16le 2ch 48000Hz\tSUSPENDED\n"), 0o644); err != nil {
		t.Fatalf("WriteFile initial sinks.txt: %v", err)
	}

	subStartedFile := filepath.Join(tmpDir, "subscribe.started")
	subTriggerFile := filepath.Join(tmpDir, "subscribe.trigger")
	subStoppedFile := filepath.Join(tmpDir, "subscribe.stopped")
	pacatLogFile := filepath.Join(tmpDir, "pacat.jsonl")
	pacatExitedFile := filepath.Join(tmpDir, "pacat.exited")
	lockFile := filepath.Join(tmpDir, "anchor.lock")

	fakePactl := filepath.Join(tmpDir, "fake-pactl")
	fakePactlCode := `#!/usr/bin/env python3
import os, signal, sys, time
signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
signal.signal(signal.SIGINT, lambda *_: sys.exit(0))
args = sys.argv[1:]
if args == ["list", "sinks", "short"]:
    p = os.environ["FAKE_SINKS_FILE"]
    if os.path.exists(p):
        with open(p, "r", encoding="utf-8") as f:
            sys.stdout.write(f.read())
    sys.exit(0)
if args == ["subscribe"]:
    def on_sub_stop(*_):
        with open(os.environ["FAKE_SUB_STOPPED"], "w", encoding="utf-8") as f:
            f.write(str(os.getpid()))
        sys.exit(0)
    signal.signal(signal.SIGTERM, on_sub_stop)
    with open(os.environ["FAKE_SUB_STARTED"], "w", encoding="utf-8") as f:
        f.write(str(os.getpid()))
    trig = os.environ["FAKE_SUB_TRIGGER"]
    while not os.path.exists(trig):
        time.sleep(0.01)
    sys.stdout.write("Event 'change' on client #0\nEvent 'new' on sink #1\n")
    sys.stdout.flush()
    while True:
        time.sleep(1.0)
sys.exit(1)
`
	if err := os.WriteFile(fakePactl, []byte(fakePactlCode), 0o755); err != nil {
		t.Fatalf("WriteFile fake-pactl: %v", err)
	}

	fakePacat := filepath.Join(tmpDir, "fake-pacat")
	fakePacatCode := `#!/usr/bin/env python3
import json, os, signal, sys, time
def on_term(*_):
    with open(os.environ["FAKE_PACAT_EXITED"], "w", encoding="utf-8") as f:
        f.write(str(os.getpid()))
    sys.exit(0)
signal.signal(signal.SIGTERM, on_term)
signal.signal(signal.SIGINT, on_term)
rec = {
    "pid": os.getpid(),
    "args": sys.argv[1:],
    "xdg": os.environ.get("XDG_RUNTIME_DIR", ""),
}
with open(os.environ["FAKE_PACAT_LOG"], "a", encoding="utf-8") as f:
    f.write(json.dumps(rec) + "\n")
while True:
    time.sleep(1.0)
`
	if err := os.WriteFile(fakePacat, []byte(fakePacatCode), 0o755); err != nil {
		t.Fatalf("WriteFile fake-pacat: %v", err)
	}

	daemonEnv := append(os.Environ(),
		"PATH="+filepath.Dir(pyPath)+string(os.PathListSeparator)+os.Getenv("PATH"),
		"ANGE_AUDIO_ANCHOR_LOCK_FILE="+lockFile,
		"ANGE_AUDIO_ANCHOR_RUNTIME_DIR="+runtimeDir,
		"ANGE_AUDIO_ANCHOR_SINK=output",
		"ANGE_AUDIO_ANCHOR_PACTL="+fakePactl,
		"ANGE_AUDIO_ANCHOR_PACAT="+fakePacat,
		"ANGE_AUDIO_ANCHOR_ZERO_FILE="+zeroFile,
		"FAKE_SINKS_FILE="+sinksFile,
		"FAKE_SUB_STARTED="+subStartedFile,
		"FAKE_SUB_TRIGGER="+subTriggerFile,
		"FAKE_SUB_STOPPED="+subStoppedFile,
		"FAKE_PACAT_LOG="+pacatLogFile,
		"FAKE_PACAT_EXITED="+pacatExitedFile,
	)

	cmd1 := exec.Command(pyPath, anchorPyPath)
	cmd1.Env = daemonEnv
	stderrFile, err := os.Create(filepath.Join(tmpDir, "daemon.stderr"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stderrFile.Close() })
	daemonStderr := func() string {
		b, _ := os.ReadFile(stderrFile.Name())
		return string(b)
	}
	cmd1.Stderr = stderrFile
	if err := cmd1.Start(); err != nil {
		t.Fatalf("Start daemon #1: %v", err)
	}
	cmd1Done := make(chan error, 1)
	go func() {
		cmd1Done <- cmd1.Wait()
		close(cmd1Done)
	}()
	t.Cleanup(func() {
		// Let the daemon reap its child even if a test assertion failed.
		_ = cmd1.Process.Signal(syscall.SIGTERM)
		select {
		case <-cmd1Done:
		case <-time.After(3 * time.Second):
			_ = cmd1.Process.Kill()
			<-cmd1Done
		}
	})

	waitFile := func(p string, timeout time.Duration) []byte {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if b, rErr := os.ReadFile(p); rErr == nil && len(b) > 0 {
				return b
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s (daemon stderr=%s)", p, daemonStderr())
		return nil
	}

	// Verify initial state without "output" sink enters `pactl subscribe` without launching pacat.
	// A cold test run starts the daemon and two Python pactl fixtures before subscription.
	subPID := waitFile(subStartedFile, 15*time.Second)
	if _, statErr := os.Stat(pacatLogFile); statErr == nil {
		t.Fatal("pacat must NOT start before output sink exists")
	}

	// Simulate Selkies creating the "output" sink and PulseAudio emitting a sink event.
	sinksWithOutput := "0\tauto_null\tmodule-null-sink.c\ts16le 2ch 48000Hz\tSUSPENDED\n1\toutput\tmodule-null-sink.c\ts16le 2ch 48000Hz\tIDLE\n"
	if err := os.WriteFile(sinksFile, []byte(sinksWithOutput), 0o644); err != nil {
		t.Fatalf("WriteFile sinksWithOutput: %v", err)
	}
	if err := os.WriteFile(subTriggerFile, []byte("1"), 0o644); err != nil {
		t.Fatalf("WriteFile subTriggerFile: %v", err)
	}

	// Check event handling before the three-second polling fallback. The two
	// subsequent Python fixture launches are independent of event latency.
	if stopped := waitFile(subStoppedFile, 2*time.Second); !bytes.Equal(stopped, subPID) {
		t.Fatalf("wrong subscription stopped: got %q, want %q", stopped, subPID)
	}
	logBytes := waitFile(pacatLogFile, 15*time.Second)
	lines := strings.Split(strings.TrimSpace(string(logBytes)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 pacat invocation, got %d: %s", len(lines), string(logBytes))
	}
	var inv struct {
		PID  int      `json:"pid"`
		Args []string `json:"args"`
		XDG  string   `json:"xdg"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &inv); err != nil {
		t.Fatalf("Unmarshal pacat invocation: %v", err)
	}
	if inv.XDG != runtimeDir {
		t.Fatalf("expected child XDG_RUNTIME_DIR=%q, got %q", runtimeDir, inv.XDG)
	}
	joinedArgs := " " + strings.Join(inv.Args, " ") + " "
	if strings.Contains(joinedArgs, "--process-time-msec") {
		t.Fatalf("pacat args must NOT include --process-time-msec, got %v", inv.Args)
	}
	for _, wantArg := range []string{
		"--playback",
		"--device=output",
		"--raw",
		"--format=s16le",
		"--rate=48000",
		"--channels=2",
		"--latency-msec=20",
		"--client-name=ange-audio-anchor",
		zeroFile,
	} {
		if !strings.Contains(joinedArgs, " "+wantArg+" ") {
			t.Fatalf("pacat args missing %q, got %v", wantArg, inv.Args)
		}
	}

	// 3. Second concurrent instance must immediately exit 0 due to flock and NOT start a second pacat.
	// Time lock acquisition after the interpreter and its imports are ready.
	// Bound the whole process separately in case the lock blocks forever.
	const duplicateCheck = `
import runpy, sys, time
main = runpy.run_path(sys.argv[1])["main"]
start = time.monotonic()
code = main()
if time.monotonic() - start >= 2:
    sys.exit("duplicate daemon blocked on flock")
sys.exit(code)
`
	dupCtx, cancelDup := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelDup()
	cmd2 := exec.CommandContext(dupCtx, pyPath, "-c", duplicateCheck, anchorPyPath)
	cmd2.Env = daemonEnv
	if out, err := cmd2.CombinedOutput(); err != nil {
		t.Fatalf("expected duplicate daemon #2 to exit 0 via flock, got %v: %s", err, out)
	}
	afterDupBytes, err := os.ReadFile(pacatLogFile)
	if err != nil {
		t.Fatalf("ReadFile pacatLogFile after dup: %v", err)
	}
	if gotCount := len(strings.Split(strings.TrimSpace(string(afterDupBytes)), "\n")); gotCount != 1 {
		t.Fatalf("expected strictly 1 pacat process after duplicate launch, got %d", gotCount)
	}

	// 4. Sending SIGTERM to daemon #1 must cleanly and rapidly terminate both daemon #1 and child pacat.
	if err := cmd1.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("Signal SIGTERM daemon #1: %v", err)
	}
	select {
	case err1 := <-cmd1Done:
		if err1 != nil {
			t.Fatalf("expected daemon #1 to exit 0 on SIGTERM, got %v (stderr=%s)", err1, daemonStderr())
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("daemon #1 did not exit cleanly within 2s after SIGTERM (stderr=%s)", daemonStderr())
	}

	exitedPIDBytes := waitFile(pacatExitedFile, 1*time.Second)
	if strings.TrimSpace(string(exitedPIDBytes)) != fmt.Sprintf("%d", inv.PID) {
		t.Fatalf("expected child pacat pid %d to record SIGTERM exit, got %q", inv.PID, string(exitedPIDBytes))
	}
	procGoneDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(procGoneDeadline) {
		if kErr := syscall.Kill(inv.PID, 0); kErr != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if kErr := syscall.Kill(inv.PID, 0); kErr == nil {
		_ = syscall.Kill(inv.PID, syscall.SIGKILL)
		t.Fatalf("child pacat pid %d still alive after daemon SIGTERM", inv.PID)
	}
}

func TestImmersiveSingleTabAudioBackgroundSilenceAndForegroundRestore(t *testing.T) {
	ctrl := &fakeMediaTabController{
		fakeTabController: fakeTabController{
			tabs: []cdp.TabInfo{{ID: "blank_0", URL: "about:blank", Title: "about:blank"}},
		},
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, fakeShellDriver{}, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	reg := newTabRegistry(ctrl, mgr)
	reg.immersiveMethod = func() string { return store.ImmersiveMethodFullscreen }
	reg.closeGrace = time.Second

	urlA := makeTestAddr("https", "mediahost", "/a")
	urlB := makeTestAddr("https", "mediahost", "/b")

	tabA, err := reg.OpenOrAttach(context.Background(), "", urlA)
	if err != nil {
		t.Fatalf("OpenOrAttach(tabA): %v", err)
	}
	tabB, err := reg.OpenOrAttach(context.Background(), "", urlB)
	if err != nil {
		t.Fatalf("OpenOrAttach(tabB): %v", err)
	}

	waitCall := func(pred func([]mediaCallRecord) bool, desc string) {
		t.Helper()
		deadline := time.Now().Add(200 * time.Millisecond)
		for time.Now().Before(deadline) {
			if pred(ctrl.snapshotMediaCalls()) {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s; calls=%+v", desc, ctrl.snapshotMediaCalls())
	}

	// 1. Opening tabB in immersive mode automatically silences background tabA at 0ms.
	waitCall(func(calls []mediaCallRecord) bool {
		for _, c := range calls {
			if c.tabID == tabA.ID && c.muted {
				return true
			}
		}
		return false
	}, "tabA muted when tabB opens")

	// 2. Activating tabA silences background tabB and unmutes foreground tabA.
	ctrl.mediaMu.Lock()
	ctrl.mediaCalls = nil
	ctrl.mediaMu.Unlock()
	if _, err := reg.Activate(context.Background(), tabA.ID); err != nil {
		t.Fatalf("Activate(tabA): %v", err)
	}
	waitCall(func(calls []mediaCallRecord) bool {
		var mutedB, unmutedA bool
		for _, c := range calls {
			if c.tabID == tabB.ID && c.muted {
				mutedB = true
			}
			if c.tabID == tabA.ID && !c.muted {
				unmutedA = true
			}
		}
		return mutedB && unmutedA
	}, "tabB muted and tabA unmuted on Activate(tabA)")

	// 3. Re-attaching tabB via OpenOrAttach silences tabA and restores tabB.
	ctrl.mediaMu.Lock()
	ctrl.mediaCalls = nil
	ctrl.mediaMu.Unlock()
	if _, err := reg.OpenOrAttach(context.Background(), tabB.ID, ""); err != nil {
		t.Fatalf("OpenOrAttach(tabB): %v", err)
	}
	waitCall(func(calls []mediaCallRecord) bool {
		var mutedA, unmutedB bool
		for _, c := range calls {
			if c.tabID == tabA.ID && c.muted {
				mutedA = true
			}
			if c.tabID == tabB.ID && !c.muted {
				unmutedB = true
			}
		}
		return mutedA && unmutedB
	}, "tabA muted and tabB unmuted on OpenOrAttach(tabB)")
}

func TestParentChildGroupDestroyNoDeadlockWhenParentTimerFiresFirst(t *testing.T) {
	ctrl := &fakeMediaTabController{
		fakeTabController: fakeTabController{
			tabs: []cdp.TabInfo{{ID: "p_init", URL: "about:blank", Title: "about:blank"}},
		},
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, fakeShellDriver{}, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	reg := newTabRegistry(ctrl, mgr)
	reg.immersiveMethod = func() string { return store.ImmersiveMethodFullscreen }
	reg.closeGrace = 60 * time.Millisecond

	// Case A: Group detach where parent timer explicitly fires BEFORE child timer.
	parentA, err := reg.OpenOrAttach(context.Background(), "", makeTestAddr("https", "mediahost", "/list"))
	if err != nil {
		t.Fatalf("OpenOrAttach parentA: %v", err)
	}
	ctrl.injectPopup("child_a", makeTestAddr("https", "mediahost", "/watch-a"), "Watch A")
	if _, err := reg.AdoptPopup(context.Background(), parentA.ID, "child_a"); err != nil {
		t.Fatalf("AdoptPopup child_a: %v", err)
	}
	reg.Detach("child_a", parentA.ID)

	// Force parent timer to fire immediately at 5ms while child timer fires later at 45ms.
	reg.mu.Lock()
	if pmt := reg.tabs[parentA.ID]; pmt != nil {
		if pmt.closeTimer != nil {
			pmt.closeTimer.Stop()
		}
		pmt.closeTimer = time.AfterFunc(5*time.Millisecond, func() {
			reg.destroyCloudTab(parentA.ID)
		})
	}
	if cmt := reg.tabs["child_a"]; cmt != nil {
		if cmt.closeTimer != nil {
			cmt.closeTimer.Stop()
		}
		cmt.closeTimer = time.AfterFunc(45*time.Millisecond, func() {
			reg.destroyCloudTab("child_a")
		})
	}
	reg.mu.Unlock()

	waitAllManagedDestroyed := func() {
		t.Helper()
		deadline := time.Now().Add(600 * time.Millisecond)
		for time.Now().Before(deadline) {
			reg.mu.Lock()
			left := len(reg.tabs)
			reg.mu.Unlock()
			pages, _ := ctrl.ListTabs(context.Background())
			nonBlank := 0
			for _, p := range pages {
				if !isBlankLikeURL(p.URL) {
					nonBlank++
				}
			}
			if left == 0 && nonBlank == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		pages, _ := ctrl.ListTabs(context.Background())
		reg.mu.Lock()
		defer reg.mu.Unlock()
		t.Fatalf("zombie tabs survived parent-first timer ordering: reg.tabs=%d chromePages=%+v", len(reg.tabs), pages)
	}
	waitAllManagedDestroyed()

	// Case B: Parent close timer fired while child was still actively held (clearing parent.closeTimer=nil),
	// then child detaches without relatedTabIds -> child destruction MUST cascade to destroy orphan parent!
	parentB, err := reg.OpenOrAttach(context.Background(), "", makeTestAddr("https", "mediahost", "/list-b"))
	if err != nil {
		t.Fatalf("OpenOrAttach parentB: %v", err)
	}
	ctrl.injectPopup("child_b", makeTestAddr("https", "mediahost", "/watch-b"), "Watch B")
	if _, err := reg.AdoptPopup(context.Background(), parentB.ID, "child_b"); err != nil {
		t.Fatalf("AdoptPopup child_b: %v", err)
	}
	_, _, unsubChildB := reg.Subscribe("child_b")
	// Parent timer fires while child_b has an active subscriber -> parent stays alive with closeTimer=nil.
	reg.destroyCloudTab(parentB.ID)
	reg.mu.Lock()
	pmtB := reg.tabs[parentB.ID]
	reg.mu.Unlock()
	if pmtB == nil || pmtB.closeTimer != nil {
		t.Fatalf("expected parentB alive with nil closeTimer while child_b is subscribed, got %+v", pmtB)
	}
	// Now child_b unsubscribes and its close timer fires -> must cascade cleanup to orphan parentB!
	unsubChildB()
	waitAllManagedDestroyed()
}

func TestImmersiveOrphanTabSweepOnColdEntryAndZeroHostTabsAndRegisterTabGuard(t *testing.T) {
	zombie1URL := makeTestAddr("https", "mediahost", "/video/BV1zombie1")
	zombie2URL := makeTestAddr("https", "mediahost", "/video/BV1zombie2")
	zombie3URL := makeTestAddr("https", "mediahost", "/video/BV1zombie3")
	hostURL := makeTestAddr("https", "mediahost", "/")

	ctrl := &fakeMediaTabController{
		fakeTabController: fakeTabController{
			tabs: []cdp.TabInfo{
				{ID: "zombie_1", URL: zombie1URL, Title: "Zombie Video 1"},
				{ID: "zombie_2", URL: zombie2URL, Title: "Zombie Video 2"},
				{ID: "blank_0", URL: "about:blank", Title: "about:blank"},
			},
		},
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, fakeShellDriver{}, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	reg := newTabRegistry(ctrl, mgr)
	reg.immersiveMethod = func() string { return store.ImmersiveMethodFullscreen }
	reg.closeGrace = 40 * time.Millisecond

	// 1. Cold entry (wasEmpty == true): registerTab MUST NOT add non-blank zombie_1/zombie_2 into knownUnassigned,
	// and sweepOrphanTabsAsync MUST 0ms mute and close both zombie_1 and zombie_2 while keeping hostTab alive!
	hostTab, err := reg.OpenOrAttach(context.Background(), "", hostURL)
	if err != nil {
		t.Fatalf("OpenOrAttach(hostURL): %v", err)
	}

	reg.mu.Lock()
	_, leaked1 := reg.knownUnassigned["zombie_1"]
	_, leaked2 := reg.knownUnassigned["zombie_2"]
	reg.mu.Unlock()
	if leaked1 || leaked2 {
		t.Fatalf("registerTab must NEVER mark non-blank pages as knownUnassigned: zombie_1=%v zombie_2=%v", leaked1, leaked2)
	}

	waitTabGone := func(ids ...string) {
		t.Helper()
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			pages, _ := ctrl.ListTabs(context.Background())
			stillThere := false
			for _, p := range pages {
				for _, wantGone := range ids {
					if p.ID == wantGone {
						stillThere = true
					}
				}
			}
			if !stillThere {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		pages, _ := ctrl.ListTabs(context.Background())
		t.Fatalf("expected orphan tabs %v swept, remaining pages=%+v", ids, pages)
	}
	waitTabGone("zombie_1", "zombie_2")

	// Verify zombie_1 and zombie_2 were muted before closing, and hostTab is still alive.
	var mutedZ1, mutedZ2, hostAlive bool
	for _, mc := range ctrl.snapshotMediaCalls() {
		if mc.tabID == "zombie_1" && mc.muted {
			mutedZ1 = true
		}
		if mc.tabID == "zombie_2" && mc.muted {
			mutedZ2 = true
		}
	}
	pagesAfterColdSweep, _ := ctrl.ListTabs(context.Background())
	for _, p := range pagesAfterColdSweep {
		if p.ID == hostTab.ID {
			hostAlive = true
		}
	}
	if !mutedZ1 || !mutedZ2 || !hostAlive {
		t.Fatalf("cold-entry sweep failed: mutedZ1=%v mutedZ2=%v hostAlive=%v pages=%+v calls=%+v", mutedZ1, mutedZ2, hostAlive, pagesAfterColdSweep, ctrl.snapshotMediaCalls())
	}

	// 2. Inject an untracked non-blank page zombie_3, then close the last host tab (len(reg.tabs) -> 0):
	// destroyCloudTab MUST sweep zombie_3 and keep 1 about:blank placeholder tab!
	ctrl.injectPopup("zombie_3", zombie3URL, "Zombie Video 3")
	reg.Detach(hostTab.ID)
	waitTabGone(hostTab.ID, "zombie_3")

	finalPages, _ := ctrl.ListTabs(context.Background())
	if len(finalPages) == 0 {
		t.Fatal("expected 1 about:blank placeholder tab kept alive so Chrome does not exit")
	}
	for _, p := range finalPages {
		if !isBlankLikeURL(p.URL) {
			t.Fatalf("expected zero non-blank tabs after 0-host sweep, found %+v", finalPages)
		}
	}
	mutedZ3 := false
	for _, mc := range ctrl.snapshotMediaCalls() {
		if mc.tabID == "zombie_3" && mc.muted {
			mutedZ3 = true
		}
	}
	if !mutedZ3 {
		t.Fatalf("expected SetTabMediaMuted(zombie_3, true) during 0-host sweep, calls=%+v", ctrl.snapshotMediaCalls())
	}
}

func TestShellHTMLInPlacePopupAdoptionAndSessionStorageParentStackInNode(t *testing.T) {
	nodePath, lookErr := exec.LookPath("node")
	if lookErr != nil {
		t.Skip("node not found on PATH")
	}
	shellBytes, err := os.ReadFile(filepath.Join("..", "web", "templates", "shell.html"))
	if err != nil {
		t.Fatalf("ReadFile shell.html: %v", err)
	}
	shellText := string(shellBytes)
	sStart := strings.Index(shellText, "<script>")
	sEnd := strings.LastIndex(shellText, "</script>")
	if sStart < 0 || sEnd <= sStart {
		t.Fatal("failed to extract inline <script> from shell.html")
	}
	inlineJS := shellText[sStart+len("<script>") : sEnd]
	jsJSON, _ := json.Marshal(inlineJS)

	harness := `
const assert = require('assert');
const vm = require('vm');
const inlineJS = ` + string(jsJSON) + `;
const HOME_U = ['https:', '', 'mediahost', ''].join('/');
const VID1_U = ['https:', '', 'mediahost', 'watch-1'].join('/');
const VID2_U = ['https:', '', 'mediahost', 'watch-2'].join('/');
const FRAG_BASE_U = ['https:', '', 'mediahost', 'docs'].join('/');
const FRAG_FULL_U = FRAG_BASE_U + '?lang=zh#section-2';
const ORIGIN_U = ['https:', '', 'chromehost'].join('/');

function makeStorage(seedMap) {
  const map = new Map(seedMap ? seedMap.entries() : []);
  return {
    _map: map,
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, String(v)),
    removeItem: (k) => map.delete(k),
  };
}

let allowFrameOpen = true;
let allowWindowOpen = false;
let frameOpenCalls = [];
let windowOpenCalls = [];
let apiCalls = [];
let beacons = [];

function splitUrlParts(fullUrlOrPath) {
  let pathname = fullUrlOrPath.startsWith(ORIGIN_U)
    ? fullUrlOrPath.slice(ORIGIN_U.length)
    : fullUrlOrPath;
  let search = '';
  let hash = '';
  const hIdx = pathname.indexOf('#');
  if (hIdx >= 0) {
    hash = pathname.slice(hIdx);
    pathname = pathname.slice(0, hIdx);
  }
  const qIdx = pathname.indexOf('?');
  if (qIdx >= 0) {
    search = pathname.slice(qIdx);
    pathname = pathname.slice(0, qIdx);
  }
  return { pathname, search, hash };
}

function bootInstance(fullPath, sessionStore) {
  const winListeners = {};
  const docListeners = {};
  const frameMessages = [];
  const elements = {};
  let latestES = null;
  const makeEl = (id) => ({
    id,
    value: '',
    textContent: '',
    src: id === 'stream-frame' ? 'about:blank' : '',
    style: { top: '0', height: '100%' },
    classList: {
      _s: new Set(),
      add(c) { this._s.add(c); },
      remove(c) { this._s.delete(c); },
      toggle(c, b) { if (b) this._s.add(c); else this._s.delete(c); },
      contains(c) { return this._s.has(c); },
    },
    getAttribute: (a) => (a === 'href' ? '/brand/icon' : ''),
    addEventListener: () => {},
    focus: () => {},
    contentWindow: {
      postMessage: (msg, origin) => { frameMessages.push({ msg, origin }); },
      open: (url, target) => {
        const frameSrcAtCall = elements['stream-frame'] ? elements['stream-frame'].src : '';
        let focused = false;
        const handle = allowFrameOpen
          ? { closed: false, focus: () => { focused = true; }, get focused() { return focused; } }
          : null;
        frameOpenCalls.push({ url, target, frameSrcAtCall, handle });
        return handle;
      },
    },
    parentNode: { replaceChild: () => {} },
  });
  ['dynamic-favicon','stream-frame','boot-overlay','boot-label','launcher-overlay','launcher-form','launcher-input','toast-bar','toast-text'].forEach((id) => {
    elements[id] = makeEl(id);
  });

  const parts = splitUrlParts(fullPath);
  const loc = { origin: ORIGIN_U, pathname: parts.pathname, search: parts.search, hash: parts.hash };
  const hist = {
    state: null,
    stack: [],
    replaceState(st, _t, u) {
      this.state = st;
      if (u) {
        const p = splitUrlParts(u);
        loc.pathname = p.pathname; loc.search = p.search; loc.hash = p.hash;
      }
    },
    pushState(st, _t, u) {
      this.stack.push({ state: this.state, url: loc.pathname + loc.search + loc.hash });
      this.state = st;
      if (u) {
        const p = splitUrlParts(u);
        loc.pathname = p.pathname; loc.search = p.search; loc.hash = p.hash;
      }
    },
  };

  class FakeEventSource {
    constructor(url) { this.url = url; this.h = {}; latestES = this; }
    addEventListener(ev, fn) { (this.h[ev] = this.h[ev] || []).push(fn); }
    emit(ev, obj) { (this.h[ev] || []).forEach((fn) => fn({ data: obj !== undefined ? JSON.stringify(obj) : '' })); }
    close() {}
  }

  const docObj = {
    title: 'AnGe-Chrome',
    visibilityState: 'visible',
    head: { appendChild: () => {} },
    documentElement: makeEl('html'),
    getElementById: (id) => elements[id] || makeEl(id),
    createElement: (tag) => makeEl(tag),
    querySelectorAll: () => [],
    addEventListener: (ev, fn) => { (docListeners[ev] = docListeners[ev] || []).push(fn); },
  };

  const ctx = {
    console,
    setTimeout,
    clearTimeout,
    URL,
    Blob: class FakeBlob { constructor(p) { this.raw = p.join(''); } },
    EventSource: FakeEventSource,
    sessionStorage: sessionStore,
    history: hist,
    navigator: {
      userAgent: 'Mozilla/5.0 Macintosh',
      platform: 'MacIntel',
      maxTouchPoints: 0,
      language: 'zh-CN',
      sendBeacon: (url, blob) => { beacons.push({ url, body: JSON.parse(blob.raw) }); return true; },
    },
    document: docObj,
    fetch: async (path, opts) => {
      const body = JSON.parse((opts && opts.body) || '{}');
      apiCalls.push({ path, body });
      if (path === '/shell/api/device') return { status: 200, ok: true, json: async () => ({ ok: true }) };
      if (path === '/shell/api/tabs/open') {
        const id = body.tabId || 'tab_parent';
        return { status: 200, ok: true, json: async () => ({ ok: true, tabId: id, url: body.url || HOME_U, title: 'Portal', chromeTopBarPx: 0, chromeOuterHeight: 1080, chromeInnerHeight: 1080 }) };
      }
      if (path.endsWith('/adopt-popup')) {
        return { status: 200, ok: true, json: async () => ({ ok: true, tabId: body.popupTabId, url: VID1_U, title: 'Video 1', chromeTopBarPx: 0, chromeOuterHeight: 1080, chromeInnerHeight: 1080 }) };
      }
      if (path.endsWith('/switch-back')) {
        return { status: 200, ok: true, json: async () => ({ ok: true, tabId: 'tab_parent', url: HOME_U, title: 'Portal', chromeTopBarPx: 0, chromeOuterHeight: 1080, chromeInnerHeight: 1080 }) };
      }
      if (path.endsWith('/activate')) {
        return { status: 200, ok: true, json: async () => ({ ok: true, tabId: 'tab_parent', url: HOME_U, title: 'Portal', chromeTopBarPx: 0, chromeOuterHeight: 1080, chromeInnerHeight: 1080 }) };
      }
      return { status: 200, ok: true, json: async () => ({ ok: true }) };
    },
  };
  ctx.window = {
    location: loc,
    innerHeight: 1080,
    devicePixelRatio: 2,
    open: (url, target) => {
      const frameSrcAtCall = elements['stream-frame'] ? elements['stream-frame'].src : '';
      let focused = false;
      const handle = allowWindowOpen
        ? { closed: false, focus: () => { focused = true; }, get focused() { return focused; } }
        : null;
      windowOpenCalls.push({ url, target, frameSrcAtCall, handle });
      return handle;
    },
    close: () => {},
    addEventListener: (ev, fn) => { (winListeners[ev] = winListeners[ev] || []).push(fn); },
  };
  vm.runInNewContext(inlineJS, ctx);
  return { winListeners, docListeners, docObj, elements, frameMessages, getES: () => latestES, loc };
}

(async () => {
  // === CASE 1: frame.contentWindow.open permitted while outer window.open returns null ===
  allowFrameOpen = true;
  allowWindowOpen = false;
  frameOpenCalls = [];
  windowOpenCalls = [];
  const openerStore = makeStorage();
  // Seed stale parent stack in opener sessionStorage to verify cloned child window does NOT inherit it on #__t= handoff!
  openerStore.setItem('ange_chrome_shell_parent_stack_v1', JSON.stringify([{ tabId: 'stale_root', url: HOME_U }]));
  const host1 = bootInstance('/@' + HOME_U, openerStore);
  await new Promise((r) => setTimeout(r, 30));
  assert.strictEqual(host1.elements['stream-frame'].src, '/_s/');

  // 1a. Normal URL popup -> prioritizes frame.contentWindow.open(origin + '/@<url>#__t=popup_open_1', '_blank') BEFORE unmounting frame, then yields stream & audio, NO /adopt-popup!
  apiCalls = [];
  host1.getES().emit('popup', { tabId: 'popup_open_1', url: VID1_U, title: 'Video 1' });
  // Duplicate SSE popup for same tabId must be deduplicated by handledPopupIds!
  host1.getES().emit('popup', { tabId: 'popup_open_1', url: VID1_U, title: 'Video 1' });
  await new Promise((r) => setTimeout(r, 25));

  assert.strictEqual(frameOpenCalls.length, 1, 'handledPopupIds must deduplicate repeated popup events and prefer frame.contentWindow.open');
  assert.strictEqual(windowOpenCalls.length, 0, 'outer window.open must NOT be called when frame.contentWindow.open succeeds');
  assert.strictEqual(frameOpenCalls[0].url, ORIGIN_U + '/@' + VID1_U + '#__t=popup_open_1');
  assert.strictEqual(frameOpenCalls[0].target, '_blank');
  assert.strictEqual(frameOpenCalls[0].frameSrcAtCall, '/_s/', 'frame.src must STILL be /_s/ at the moment frame.contentWindow.open executes');
  assert.strictEqual(frameOpenCalls[0].handle.focused, true);
  assert.strictEqual(host1.elements['stream-frame'].src, 'about:blank', 'opener must yield #stream-frame AFTER obtaining popup window');
  assert.ok(host1.frameMessages.some((m) => m.msg && m.msg.type === 'ange-audio-control' && m.msg.action === 'suspend'), 'opener must suspend local stream audio');
  assert.ok(!apiCalls.some((c) => c.path.endsWith('/adopt-popup')), 'must NOT call /adopt-popup when frame.contentWindow.open succeeds');

  // Boot newly opened popup tab (simulating browser cloning opener sessionStorage): must claim popup_open_1 and NOT inherit parentTabStack!
  const child1Store = makeStorage(openerStore._map);
  child1Store.setItem('ange_chrome_shell_parent_stack_v1', JSON.stringify([{ tabId: 'tab_parent', url: HOME_U }]));
  apiCalls = [];
  beacons = [];
  const child1 = bootInstance(frameOpenCalls[0].url, child1Store);
  await new Promise((r) => setTimeout(r, 30));
  assert.ok(apiCalls.some((c) => c.path === '/shell/api/tabs/open' && c.body.tabId === 'popup_open_1' && c.body.url === VID1_U));
  assert.strictEqual(child1Store.getItem('ange_chrome_shell_parent_stack_v1'), null, 'URL handoff new tab must clear cloned parentTabStack');
  (child1.winListeners.pagehide || []).forEach((fn) => fn());
  assert.strictEqual(beacons.length, 1);
  assert.deepStrictEqual(beacons[0].body.relatedTabIds, [], 'closing independent popup tab must not detach opener tab');

  // Returning to host1 (visibilitychange -> visible) seamlessly reactivates and remounts /_s/!
  apiCalls = [];
  host1.docObj.visibilityState = 'visible';
  (host1.docListeners.visibilitychange || []).forEach((fn) => fn());
  await new Promise((r) => setTimeout(r, 30));
  assert.ok(apiCalls.some((c) => c.path === '/shell/api/tabs/tab_parent/activate'));
  assert.strictEqual(host1.elements['stream-frame'].src, '/_s/');

  // 1b. Popup URL already carrying #fragment -> buildPopupShellUrl appends &__t=popup_frag_2, and child parses full #section-2 lossless!
  frameOpenCalls = [];
  windowOpenCalls = [];
  host1.getES().emit('popup', { tabId: 'popup_frag_2', url: FRAG_FULL_U, title: 'Docs Section 2' });
  await new Promise((r) => setTimeout(r, 25));
  assert.strictEqual(frameOpenCalls.length, 1);
  assert.strictEqual(frameOpenCalls[0].url, ORIGIN_U + '/@' + FRAG_FULL_U + '&__t=popup_frag_2');
  assert.strictEqual(frameOpenCalls[0].frameSrcAtCall, '/_s/');

  apiCalls = [];
  const childFragStore = makeStorage();
  bootInstance(frameOpenCalls[0].url, childFragStore);
  await new Promise((r) => setTimeout(r, 30));
  assert.ok(
    apiCalls.some((c) => c.path === '/shell/api/tabs/open' && c.body.tabId === 'popup_frag_2' && c.body.url === FRAG_FULL_U),
    'expected lossless fragment preservation without &__t=, got ' + JSON.stringify(apiCalls)
  );

  // === CASE 2: frame.contentWindow.open returns null while outer window.open succeeds ===
  host1.docObj.visibilityState = 'visible';
  (host1.docListeners.visibilitychange || []).forEach((fn) => fn());
  await new Promise((r) => setTimeout(r, 30));
  assert.strictEqual(host1.elements['stream-frame'].src, '/_s/');

  allowFrameOpen = false;
  allowWindowOpen = true;
  frameOpenCalls = [];
  windowOpenCalls = [];
  apiCalls = [];
  host1.frameMessages.length = 0;
  host1.getES().emit('popup', { tabId: 'popup_outer_fallback', url: VID2_U, title: 'Video 2' });
  await new Promise((r) => setTimeout(r, 25));
  assert.strictEqual(frameOpenCalls.length, 1, 'must try frame.contentWindow.open first');
  assert.strictEqual(frameOpenCalls[0].frameSrcAtCall, '/_s/');
  assert.strictEqual(windowOpenCalls.length, 1, 'must automatically fall back to outer window.open');
  assert.strictEqual(windowOpenCalls[0].url, ORIGIN_U + '/@' + VID2_U + '#__t=popup_outer_fallback');
  assert.strictEqual(windowOpenCalls[0].target, '_blank');
  assert.strictEqual(windowOpenCalls[0].frameSrcAtCall, '/_s/');
  assert.strictEqual(windowOpenCalls[0].handle.focused, true);
  assert.strictEqual(host1.elements['stream-frame'].src, 'about:blank', 'opener must yield stream after outer window.open succeeds');
  assert.ok(host1.frameMessages.some((m) => m.msg && m.msg.type === 'ange-audio-control' && m.msg.action === 'suspend'));
  assert.ok(!apiCalls.some((c) => c.path.endsWith('/adopt-popup')));

  // === CASE 3: both frame.contentWindow.open and outer window.open return null -> silent in-place adoption ===
  allowFrameOpen = false;
  allowWindowOpen = false;
  frameOpenCalls = [];
  windowOpenCalls = [];
  apiCalls = [];
  beacons = [];
  const blockedStore = makeStorage();
  const inst1 = bootInstance('/@' + HOME_U, blockedStore);
  await new Promise((r) => setTimeout(r, 30));
  assert.strictEqual(inst1.elements['stream-frame'].src, '/_s/');

  inst1.getES().emit('popup', { tabId: 'popup_1', url: VID1_U, title: 'Video 1' });
  await new Promise((r) => setTimeout(r, 30));
  assert.strictEqual(frameOpenCalls.length, 1, 'tried frame.contentWindow.open first');
  assert.strictEqual(windowOpenCalls.length, 1, 'tried outer window.open second before silent fallback');
  assert.strictEqual(inst1.elements['stream-frame'].src, '/_s/', '#stream-frame stays mounted on in-place fallback');
  assert.strictEqual(inst1.elements['toast-bar'].classList.contains('visible'), false, 'zero toast/banner interruption on fallback');
  assert.ok(apiCalls.some((c) => c.path === '/shell/api/tabs/tab_parent/adopt-popup' && c.body.popupTabId === 'popup_1'));

  const persistedStack = JSON.parse(blockedStore.getItem('ange_chrome_shell_parent_stack_v1') || '[]');
  assert.strictEqual(persistedStack.length, 1);
  assert.strictEqual(persistedStack[0].tabId, 'tab_parent');
  assert.strictEqual(blockedStore.getItem('ange_chrome_shell_tab_id_v1'), 'popup_1');

  // Simulate F5 reload on adopted popup tab (no #__t= in URL): sessionStorage parentTabStack restores!
  apiCalls = [];
  const inst2 = bootInstance('/@' + VID1_U, blockedStore);
  await new Promise((r) => setTimeout(r, 30));
  assert.ok(apiCalls.some((c) => c.path === '/shell/api/tabs/open' && c.body.tabId === 'popup_1'));

  // Pressing Back after F5 reload pops restored parentTabStack and calls switch-back!
  (inst2.winListeners.popstate || []).forEach((fn) => fn({ state: { angeTabId: 'tab_parent' } }));
  await new Promise((r) => setTimeout(r, 30));
  assert.ok(apiCalls.some((c) => c.path === '/shell/api/tabs/tab_parent/switch-back' && c.body.closeTabId === 'popup_1'));
  assert.strictEqual(blockedStore.getItem('ange_chrome_shell_parent_stack_v1'), null);

  // Hidden background tab receiving SSE popup MUST ignore it completely (no open, no adopt-popup, no handledPopupIds mark)!
  frameOpenCalls = [];
  windowOpenCalls = [];
  apiCalls = [];
  inst2.docObj.visibilityState = 'hidden';
  inst2.getES().emit('popup', { tabId: 'popup_2', url: VID2_U, title: 'Video 2' });
  await new Promise((r) => setTimeout(r, 30));
  assert.strictEqual(frameOpenCalls.length, 0, 'hidden tab must NOT call frame.contentWindow.open');
  assert.strictEqual(windowOpenCalls.length, 0, 'hidden tab must NOT call window.open');
  assert.strictEqual(apiCalls.filter((c) => c.path.endsWith('/adopt-popup')).length, 0, 'hidden tab must NOT adopt-popup');

  // Once visible again, the same popup_2 ID was NOT marked handled, so foreground popup handling works normally!
  inst2.docObj.visibilityState = 'visible';
  // Adopt popup_2 in-place then close tab -> notifyDetach sendBeacon carries relatedTabIds: ['tab_parent']
  inst2.getES().emit('popup', { tabId: 'popup_2', url: VID2_U, title: 'Video 2' });
  await new Promise((r) => setTimeout(r, 30));
  (inst2.winListeners.pagehide || []).forEach((fn) => fn());
  assert.strictEqual(beacons.length, 1);
  assert.strictEqual(beacons[0].url, '/shell/api/tabs/popup_2/detach');
  assert.deepStrictEqual(beacons[0].body.relatedTabIds, ['tab_parent']);
})().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command(nodePath, "-e", harness)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("Node runtime test of shell.html popup open + yield + silent fallback failed: %v\n%s", runErr, string(out))
	}
}

func TestAudioSilentAutoResumeWithoutUnlockPillAndNoEventBlocking(t *testing.T) {
	audioJS := buildAudioUnlockAndControlJS()
	for _, forbidden := range []string{
		"ange-audio-unlock-pill",
		"点击开启声音",
		"agUnlockPill",
		"agPillPressActive",
		"agSwallowUpUntil",
		"isUnlockPillTarget",
		"swallowEvent",
		"preventDefault",
		"stopPropagation",
		"stopImmediatePropagation",
	} {
		if strings.Contains(audioJS, forbidden) {
			t.Fatalf("buildAudioUnlockAndControlJS must NOT contain %q", forbidden)
		}
	}

	nodePath, lookErr := exec.LookPath("node")
	if lookErr != nil {
		t.Skip("node not found on PATH")
	}
	harness := `
const assert = require('assert');
const ORIGIN_U = ['https:', '', 'chromehost'].join('/');

let userGestureUnlocked = false;
let winListeners = {};
let winListenerOpts = {};
let docListeners = {};
let canvasEvents = [];
let createdElements = [];

function dispatchWin(type) {
  let defaultPrevented = false;
  let stopped = false;
  let immediateStopped = false;
  const ev = {
    type,
    get defaultPrevented() { return defaultPrevented; },
    get stopped() { return stopped; },
    preventDefault() { defaultPrevented = true; },
    stopPropagation() { stopped = true; },
    stopImmediatePropagation() { stopped = true; immediateStopped = true; },
  };
  for (const fn of (winListeners[type] || [])) {
    fn(ev);
    if (immediateStopped) return ev;
  }
  if (!stopped) {
    canvasEvents.push(type);
  }
  return ev;
}

class LockedFakeAC {
  constructor(opts) {
    this.opts = opts;
    this.state = 'suspended';
    this._sc = [];
  }
  addEventListener(ev, fn) {
    if (ev === 'statechange') this._sc.push(fn);
  }
  _emitState() {
    this._sc.forEach((fn) => fn());
  }
  resume() {
    if (!userGestureUnlocked) {
      this.state = 'suspended';
      return Promise.reject(new Error('NotAllowedError'));
    }
    this.state = 'running';
    this._emitState();
    return Promise.resolve();
  }
  suspend() {
    this.state = 'suspended';
    this._emitState();
    return Promise.resolve();
  }
}

global.document = {
  visibilityState: 'visible',
  createElement: (tag) => { createdElements.push(tag); return {}; },
  addEventListener: (ev, fn) => {
    (docListeners[ev] = docListeners[ev] || []).push(fn);
  },
};
global.window = {
  location: { origin: ORIGIN_U },
  AudioContext: LockedFakeAC,
  addEventListener: (ev, fn, opts) => {
    (winListeners[ev] = winListeners[ev] || []).push(fn);
    (winListenerOpts[ev] = winListenerOpts[ev] || []).push(opts);
  },
};
` + audioJS + `

(async () => {
  // 1. Verify all gesture listeners are registered passive + capture and zero DOM pill is ever created.
  for (const g of ['pointerdown', 'mousedown', 'touchstart', 'keydown', 'click']) {
    const optsList = winListenerOpts[g] || [];
    assert.ok(optsList.length >= 1, 'expected listener for ' + g);
    assert.strictEqual(Boolean(optsList[0] && optsList[0].capture), true, g + ' must use capture:true');
    assert.strictEqual(Boolean(optsList[0] && optsList[0].passive), true, g + ' must use passive:true');
  }

  const ctx = new window.AudioContext({ sampleRate: 48000 });
  assert.strictEqual(ctx.opts.latencyHint, 'interactive');
  assert.strictEqual(ctx.state, 'suspended');
  await ctx.resume().catch(() => {});
  assert.deepStrictEqual(createdElements, [], 'must NEVER create any unlock pill DOM element');

  // 2. Passive user interaction unlocks AudioContext AND propagates undisturbed to cloud canvas.
  userGestureUnlocked = true;
  const evDown = dispatchWin('pointerdown');
  assert.strictEqual(evDown.defaultPrevented, false, 'must NOT preventDefault');
  assert.strictEqual(evDown.stopped, false, 'must NOT stopPropagation');
  assert.strictEqual(ctx.state, 'running');
  assert.deepStrictEqual(canvasEvents, ['pointerdown']);

  // 3. focus / pageshow / visibilitychange->visible also silently resume when allowed.
  await ctx.suspend();
  assert.strictEqual(ctx.state, 'suspended');
  dispatchWin('focus');
  assert.strictEqual(ctx.state, 'running', 'focus should attempt silent resume');

  await ctx.suspend();
  dispatchWin('pageshow');
  assert.strictEqual(ctx.state, 'running', 'pageshow should attempt silent resume');

  await ctx.suspend();
  global.document.visibilityState = 'visible';
  (docListeners.visibilitychange || []).forEach((fn) => fn());
  assert.strictEqual(ctx.state, 'running', 'visibilitychange->visible should attempt silent resume');

  // 4. Shell suspend locks audio: user gestures, focus, pageshow, visibilitychange, and ctx.resume() MUST NOT unmute!
  (winListeners.message || []).forEach((fn) => fn({ origin: ORIGIN_U, data: { type: 'ange-audio-control', action: 'suspend' } }));
  assert.strictEqual(ctx.state, 'suspended');
  dispatchWin('pointerdown');
  dispatchWin('click');
  dispatchWin('keydown');
  dispatchWin('focus');
  dispatchWin('pageshow');
  (docListeners.visibilitychange || []).forEach((fn) => fn());
  await ctx.resume();
  assert.strictEqual(ctx.state, 'suspended', 'must stay suspended while muted by shell');

  // 5. Shell resume/unlock restores running state.
  (winListeners.message || []).forEach((fn) => fn({ origin: ORIGIN_U, data: { type: 'ange-audio-control', action: 'resume' } }));
  assert.strictEqual(ctx.state, 'running');
})().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command(nodePath, "-e", harness)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("Node runtime test of silent AudioContext auto-resume failed: %v\n%s", runErr, string(out))
	}
}

type zeroGuardMediaTabController struct {
	fakeMediaTabController

	listDelay   time.Duration
	guardMu     sync.Mutex
	minTabs     int
	sawZeroTabs bool
}

func (z *zeroGuardMediaTabController) recordCount(n int) {
	z.guardMu.Lock()
	if z.minTabs == 0 || n < z.minTabs {
		z.minTabs = n
	}
	if n == 0 {
		z.sawZeroTabs = true
	}
	z.guardMu.Unlock()
}

func (z *zeroGuardMediaTabController) ListTabs(ctx context.Context) ([]cdp.TabInfo, error) {
	out, err := z.fakeMediaTabController.ListTabs(ctx)
	z.recordCount(len(out))
	if z.listDelay > 0 {
		time.Sleep(z.listDelay)
	}
	return out, err
}

func (z *zeroGuardMediaTabController) CreateTab(ctx context.Context, targetURL string) (cdp.TabInfo, error) {
	info, err := z.fakeMediaTabController.CreateTab(ctx, targetURL)
	z.fakeTabController.mu.Lock()
	n := len(z.fakeTabController.tabs)
	z.fakeTabController.mu.Unlock()
	z.recordCount(n)
	return info, err
}

func (z *zeroGuardMediaTabController) CloseTab(ctx context.Context, tabID string) error {
	err := z.fakeMediaTabController.CloseTab(ctx, tabID)
	z.fakeTabController.mu.Lock()
	n := len(z.fakeTabController.tabs)
	z.fakeTabController.mu.Unlock()
	z.recordCount(n)
	return err
}

func TestConcurrentGroupDestroyNeverDropsChromeToZeroTabs(t *testing.T) {
	urlParent := makeTestAddr("https", "mediahost", "/channel")
	urlChild := makeTestAddr("https", "mediahost", "/watch-live")

	ctrl := &zeroGuardMediaTabController{
		fakeMediaTabController: fakeMediaTabController{
			fakeTabController: fakeTabController{
				tabs: []cdp.TabInfo{{ID: "tab_a", URL: "about:blank", Title: "about:blank"}},
			},
		},
		listDelay: 18 * time.Millisecond,
		minTabs:   1,
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, fakeShellDriver{}, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	reg := newTabRegistry(ctrl, mgr)
	reg.immersiveMethod = func() string { return store.ImmersiveMethodFullscreen }
	reg.closeGrace = 25 * time.Millisecond

	// 1. Open parent tab_a (reusing the single initial blank tab) and adopt popup tab_c so Chrome holds ONLY [tab_a, tab_c] (no about:blank).
	tabA, err := reg.OpenOrAttach(context.Background(), "", urlParent)
	if err != nil {
		t.Fatalf("OpenOrAttach tab_a: %v", err)
	}
	if tabA.ID != "tab_a" {
		t.Fatalf("expected tab_a reused, got %q", tabA.ID)
	}
	ctrl.injectPopup("tab_c", urlChild, "Watch Live")
	if _, err := reg.AdoptPopup(context.Background(), "tab_a", "tab_c"); err != nil {
		t.Fatalf("AdoptPopup tab_c: %v", err)
	}

	ctrl.fakeTabController.mu.Lock()
	initCount := len(ctrl.fakeTabController.tabs)
	ctrl.fakeTabController.mu.Unlock()
	if initCount != 2 {
		t.Fatalf("expected strictly 2 tabs [tab_a, tab_c] before group detach, got %d", initCount)
	}

	// 2. Trigger concurrent Detach("tab_c", "tab_a") -> both timers expire simultaneously and hit ListTabs with 18ms overlap window.
	reg.Detach("tab_c", "tab_a")

	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		reg.mu.Lock()
		managedLeft := len(reg.tabs)
		reg.mu.Unlock()

		ctrl.fakeTabController.mu.Lock()
		snap := append([]cdp.TabInfo(nil), ctrl.fakeTabController.tabs...)
		ctrl.fakeTabController.mu.Unlock()

		hasAorC := false
		for _, p := range snap {
			if p.ID == "tab_a" || p.ID == "tab_c" {
				hasAorC = true
			}
		}
		if managedLeft == 0 && !hasAorC && len(snap) == 1 && isBlankLikeURL(snap[0].URL) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Let any trailing async sweep settle and verify Chrome NEVER dropped to 0 tabs at any instant.
	time.Sleep(60 * time.Millisecond)

	ctrl.guardMu.Lock()
	sawZero := ctrl.sawZeroTabs
	minObserved := ctrl.minTabs
	ctrl.guardMu.Unlock()
	if sawZero || minObserved < 1 {
		t.Fatalf("Chrome tab count dropped to 0 during concurrent group destroy! sawZero=%v minTabs=%d", sawZero, minObserved)
	}

	ctrl.fakeTabController.mu.Lock()
	finalPages := append([]cdp.TabInfo(nil), ctrl.fakeTabController.tabs...)
	ctrl.fakeTabController.mu.Unlock()
	if len(finalPages) != 1 || !isBlankLikeURL(finalPages[0].URL) {
		t.Fatalf("expected strictly 1 about:blank placeholder tab remaining, got %+v", finalPages)
	}
	for _, p := range finalPages {
		if p.ID == "tab_a" || p.ID == "tab_c" {
			t.Fatalf("expected tab_a and tab_c closed, got %+v", finalPages)
		}
	}

	// 3. Also verify SwitchBackFromPopup never drops Chrome to 0 tabs even if parent tab already vanished in Chrome
	// leaving closeChildID as the sole remaining tab in Chrome!
	p2, err := reg.OpenOrAttach(context.Background(), "", urlParent)
	if err != nil {
		t.Fatalf("OpenOrAttach p2: %v", err)
	}
	ctrl.injectPopup("child_last", urlChild, "Child Last")
	if _, err := reg.AdoptPopup(context.Background(), p2.ID, "child_last"); err != nil {
		t.Fatalf("AdoptPopup child_last: %v", err)
	}
	// Simulate p2 crashing/closing externally inside Chrome so ONLY child_last remains in Chrome.
	ctrl.fakeTabController.mu.Lock()
	ctrl.fakeTabController.tabs = []cdp.TabInfo{{ID: "child_last", URL: urlChild, Title: "Child Last"}}
	ctrl.fakeTabController.mu.Unlock()

	_, _ = reg.SwitchBackFromPopup(context.Background(), p2.ID, "child_last")

	ctrl.guardMu.Lock()
	sawZeroAfterBack := ctrl.sawZeroTabs
	minAfterBack := ctrl.minTabs
	ctrl.guardMu.Unlock()
	if sawZeroAfterBack || minAfterBack < 1 {
		t.Fatalf("SwitchBackFromPopup dropped Chrome to 0 tabs! sawZero=%v minTabs=%d", sawZeroAfterBack, minAfterBack)
	}
	ctrl.fakeTabController.mu.Lock()
	afterBackPages := append([]cdp.TabInfo(nil), ctrl.fakeTabController.tabs...)
	ctrl.fakeTabController.mu.Unlock()
	if len(afterBackPages) != 1 || !isBlankLikeURL(afterBackPages[0].URL) {
		t.Fatalf("expected 1 about:blank placeholder after SwitchBackFromPopup closed sole remaining tab, got %+v", afterBackPages)
	}
}

type pollOnMutateTabController struct {
	fakeMediaTabController

	hookMu      sync.Mutex
	onMutate    func()
	failNextNav bool
}

func (p *pollOnMutateTabController) fireHook() {
	p.hookMu.Lock()
	fn := p.onMutate
	p.hookMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (p *pollOnMutateTabController) CreateTab(ctx context.Context, targetURL string) (cdp.TabInfo, error) {
	info, err := p.fakeMediaTabController.CreateTab(ctx, targetURL)
	if err == nil {
		p.fireHook()
	}
	return info, err
}

func (p *pollOnMutateTabController) NavigateTab(ctx context.Context, tabID, targetURL string) error {
	p.hookMu.Lock()
	shouldFail := p.failNextNav
	if shouldFail {
		p.failNextNav = false
	}
	p.hookMu.Unlock()
	if shouldFail {
		return fmt.Errorf("simulated navigate failure for %s", tabID)
	}
	err := p.fakeMediaTabController.NavigateTab(ctx, tabID, targetURL)
	if err == nil {
		p.fireHook()
	}
	return err
}

func TestOpenNewSiteDoesNotEmitFalsePopupToExistingActiveTab(t *testing.T) {
	siteA := makeTestAddr("https", "site-a.example", "/dashboard")
	siteB := makeTestAddr("https", "site-b.example", "/with-lang")
	siteC := makeTestAddr("https", "site-c.example", "/no-lang")
	siteD := makeTestAddr("https", "site-d.example", "/prewarm")
	siteDRedirected := makeTestAddr("https", "site-d.example", "/prewarm/login")
	siteFail := makeTestAddr("https", "site-fail.example", "/boom")
	realPopupURL := makeTestAddr("https", "site-c.example", "/target-blank")

	ctrl := &pollOnMutateTabController{
		fakeMediaTabController: fakeMediaTabController{
			fakeTabController: fakeTabController{
				tabs: []cdp.TabInfo{{ID: "tab_a", URL: "about:blank", Title: "about:blank"}},
			},
		},
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, fakeShellDriver{}, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	reg := newTabRegistry(ctrl, mgr)
	reg.immersiveMethod = func() string { return store.ImmersiveMethodFullscreen }
	reg.pollEvery = time.Hour // disable background ticker so we trigger deterministic worst-case polls synchronously

	// Trigger reconcilePages synchronously inside CreateTab and NavigateTab BEFORE finalizeOpened -> registerTab runs!
	ctrl.hookMu.Lock()
	ctrl.onMutate = func() {
		pages, _ := ctrl.fakeMediaTabController.ListTabs(context.Background())
		reg.reconcilePages(pages)
	}
	ctrl.hookMu.Unlock()

	assertNoPopupOn := func(ch <-chan tabSSEEvent, contextDesc string) {
		t.Helper()
		for {
			select {
			case ev := <-ch:
				if ev.Type == "popup" {
					t.Fatalf("%s: active tab received spurious popup event %+v", contextDesc, ev)
				}
			default:
				return
			}
		}
	}

	// 1. Open first tab A (reusing blank placeholder) and attach active SSE subscriber (simulating open browser tab A).
	tabA, err := reg.OpenOrAttachWithLang(context.Background(), "", siteA, "zh-CN")
	if err != nil {
		t.Fatalf("OpenOrAttach tabA: %v", err)
	}
	_, chA, unsubA := reg.Subscribe(tabA.ID)
	defer unsubA()

	// 2. Reproduce .21 bug: ange-panel opens siteB WITH lang="zh-CN" while tab A is active & subscribed.
	tabB, err := reg.OpenOrAttachWithLang(context.Background(), "", siteB, "zh-CN")
	if err != nil {
		t.Fatalf("OpenOrAttachWithLang tabB: %v", err)
	}
	if tabB.ID == tabA.ID {
		t.Fatalf("expected new tab for siteB, got same ID %q", tabB.ID)
	}
	assertNoPopupOn(chA, "open new site WITH lang")

	// 3. Open siteC WITHOUT lang/theme while tab A & tab B are subscribed (Step 3 unified about:blank -> pendingOpen -> NavigateTab).
	_, chB, unsubB := reg.Subscribe(tabB.ID)
	defer unsubB()
	tabC, err := reg.OpenOrAttach(context.Background(), "", siteC)
	if err != nil {
		t.Fatalf("OpenOrAttach tabC (no lang): %v", err)
	}
	assertNoPopupOn(chA, "open new site WITHOUT lang (chA)")
	assertNoPopupOn(chB, "open new site WITHOUT lang (chB)")

	// 4. Pre-warmed wakeTarget tab (MarkPendingWakeURL -> tab created at siteD -> reconcilePages runs -> 302 redirect -> claimed by shell).
	reg.MarkPendingWakeURL(siteD, 15*time.Second)
	ctrl.injectPopup("tab_prewarm", siteD, "about:blank")
	pagesPrewarm, _ := ctrl.fakeMediaTabController.ListTabs(context.Background())
	reg.reconcilePages(pagesPrewarm)
	assertNoPopupOn(chA, "pre-warmed wakeTarget initial sighting")
	assertNoPopupOn(chB, "pre-warmed wakeTarget initial sighting (chB)")

	// Simulate HTTP 302 redirect on pre-warmed tab before /@ shell calls OpenOrAttach(siteD)
	ctrl.setTabMeta("tab_prewarm", siteDRedirected, "Prewarm Login")
	pagesRedirected, _ := ctrl.fakeMediaTabController.ListTabs(context.Background())
	reg.reconcilePages(pagesRedirected)
	assertNoPopupOn(chA, "pre-warmed wakeTarget after 302 redirect")

	claimedD, err := reg.OpenOrAttachWithLang(context.Background(), "", siteD, "zh-CN")
	if err != nil {
		t.Fatalf("claim pre-warmed siteD: %v", err)
	}
	if claimedD.ID != "tab_prewarm" {
		t.Fatalf("expected pre-warmed tab_prewarm to be claimed, got %q", claimedD.ID)
	}
	assertNoPopupOn(chA, "claiming pre-warmed wakeTarget")

	// 5. Navigation failure path cleans up pendingOpen without leaking any entry.
	ctrl.hookMu.Lock()
	ctrl.failNextNav = true
	ctrl.hookMu.Unlock()
	if _, navErr := reg.OpenOrAttachWithLang(context.Background(), "", siteFail, "zh-CN"); navErr == nil {
		t.Fatal("expected simulated NavigateTab error")
	}
	assertNoPopupOn(chA, "failed OpenOrAttachWithLang")
	reg.mu.Lock()
	pendingCount := len(reg.pendingOpen)
	pendingWakeCount := len(reg.pendingWakeURLs)
	reg.mu.Unlock()
	if pendingCount != 0 || pendingWakeCount != 0 {
		t.Fatalf("expected 0 leaked pendingOpen/pendingWakeURLs entries, got pendingOpen=%d pendingWakeURLs=%d", pendingCount, pendingWakeCount)
	}

	// 6. Re-attach with wantTabID + new URL navigation (Step 1) also marks pendingOpen and emits zero false popup.
	siteCNext := makeTestAddr("https", "site-c.example", "/no-lang-v2")
	if _, err := reg.OpenOrAttachWithLang(context.Background(), tabC.ID, siteCNext, "zh-CN"); err != nil {
		t.Fatalf("OpenOrAttachWithLang(re-attach navigate tabC): %v", err)
	}
	assertNoPopupOn(chA, "Step 1 wantTabID navigate (chA)")
	assertNoPopupOn(chB, "Step 1 wantTabID navigate (chB)")

	// 7. Positive control: a genuine page-initiated window.open (target=_blank) on active foreground tab C MUST still push a popup SSE event!
	_, chC, unsubC := reg.Subscribe(tabC.ID)
	defer unsubC()
	if _, err := reg.Activate(context.Background(), tabC.ID); err != nil {
		t.Fatalf("Activate(tabC): %v", err)
	}
	ctrl.injectPopup("real_popup_1", realPopupURL, "Target Blank")
	pagesWithRealPopup, _ := ctrl.fakeMediaTabController.ListTabs(context.Background())
	reg.reconcilePages(pagesWithRealPopup)

	assertNoPopupOn(chA, "background chA during real popup on active tabC")
	assertNoPopupOn(chB, "background chB during real popup on active tabC")

	gotRealPopup := false
	for {
		select {
		case ev := <-chC:
			if ev.Type == "popup" && ev.TabID == "real_popup_1" && ev.URL == realPopupURL {
				gotRealPopup = true
			}
		default:
			goto checkedRealPopup
		}
	}
checkedRealPopup:
	if !gotRealPopup {
		t.Fatal("expected genuine page-initiated window.open tab real_popup_1 to emit SSE popup event to active tab")
	}
}

type fakeGateOp struct {
	op    string // "arm" | "disarm"
	tabID string
}

type fakeMediaGateTabController struct {
	fakeMediaTabController

	gateMu    sync.Mutex
	gateOps   []fakeGateOp
	armed     map[string]func(string)
	evalCount map[string]int
}

func (f *fakeMediaGateTabController) ArmTabMediaGate(ctx context.Context, tabID string, onReleased func(tabID string)) error {
	f.gateMu.Lock()
	if f.armed == nil {
		f.armed = make(map[string]func(string))
	}
	if f.evalCount == nil {
		f.evalCount = make(map[string]int)
	}
	f.armed[tabID] = onReleased
	f.evalCount[tabID]++
	f.gateOps = append(f.gateOps, fakeGateOp{op: "arm", tabID: tabID})
	f.gateMu.Unlock()
	return nil
}

func (f *fakeMediaGateTabController) DisarmTabMediaGate(ctx context.Context, tabID string) error {
	f.gateMu.Lock()
	delete(f.armed, tabID)
	f.gateOps = append(f.gateOps, fakeGateOp{op: "disarm", tabID: tabID})
	f.gateMu.Unlock()
	return nil
}

func (f *fakeMediaGateTabController) simulateTrustedUserInteraction(tabID string) bool {
	f.gateMu.Lock()
	cb, ok := f.armed[tabID]
	f.gateMu.Unlock()
	if !ok {
		return false
	}
	if cb != nil {
		cb(tabID)
	}
	return true
}

func (f *fakeMediaGateTabController) isGateArmed(tabID string) bool {
	f.gateMu.Lock()
	_, ok := f.armed[tabID]
	f.gateMu.Unlock()
	return ok
}

func (f *fakeMediaGateTabController) snapshotGateOps() []fakeGateOp {
	f.gateMu.Lock()
	defer f.gateMu.Unlock()
	out := make([]fakeGateOp, len(f.gateOps))
	copy(out, f.gateOps)
	return out
}

func (f *fakeMediaGateTabController) clearGateOps() {
	f.gateMu.Lock()
	f.gateOps = nil
	f.gateMu.Unlock()
}

func TestNewTabMediaGateMountHandoffF5InPageNavReleaseAndPerKeyPolicySwitch(t *testing.T) {
	video1URL := makeTestAddr("https", "video.example.com", "/watch-1")
	video2URL := makeTestAddr("https", "video.example.com", "/watch-2")
	popupVideoURL := makeTestAddr("https", "video.example.com", "/popup-ep2")
	autoplayURL := makeTestAddr("https", "video.example.com", "/autoplay-live")

	// Part A: Full tabRegistry + fake CDP TabMediaGateController lifecycle verification
	ctrl := &fakeMediaGateTabController{
		fakeMediaTabController: fakeMediaTabController{
			fakeTabController: fakeTabController{
				tabs: []cdp.TabInfo{{ID: "tab_m1", URL: "about:blank", Title: "about:blank"}},
			},
		},
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, fakeShellDriver{}, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	currentPolicy := store.NewTabMediaPolicyPause
	reg := newTabRegistry(ctrl, mgr)
	reg.immersiveMethod = func() string { return store.ImmersiveMethodFullscreen }
	reg.newTabMediaPolicy = func() string { return currentPolicy }

	// 1. Default "pause" policy: new tab shell mount registers new-document script & evaluates gate on current doc.
	tab1, err := reg.OpenOrAttachWithLang(context.Background(), "", video1URL, "zh-CN")
	if err != nil {
		t.Fatalf("OpenOrAttachWithLang(tab1): %v", err)
	}
	if !ctrl.isGateArmed(tab1.ID) {
		t.Fatalf("expected media gate armed on initial shell mount for %s", tab1.ID)
	}
	if ops := ctrl.snapshotGateOps(); len(ops) != 1 || ops[0].op != "arm" || ops[0].tabID != tab1.ID {
		t.Fatalf("unexpected gate ops after initial mount: %+v", ops)
	}

	// 2. First trusted user gesture inside cloud page releases gate -> gateway removes injected script (DisarmTabMediaGate).
	ctrl.clearGateOps()
	if !ctrl.simulateTrustedUserInteraction(tab1.ID) {
		t.Fatal("expected tab1 gate to be armed before simulated interaction")
	}
	if ctrl.isGateArmed(tab1.ID) {
		t.Fatal("expected tab1 gate to be disarmed immediately upon user interaction release")
	}
	if ops := ctrl.snapshotGateOps(); len(ops) != 1 || ops[0].op != "disarm" || ops[0].tabID != tab1.ID {
		t.Fatalf("expected DisarmTabMediaGate on release, got %+v", ops)
	}

	// 3. In-page navigation within the SAME already-released host tab MUST NOT re-arm the media gate!
	ctrl.clearGateOps()
	if err := reg.NavigateWithOptions(context.Background(), tab1.ID, video2URL, "zh-CN", ""); err != nil {
		t.Fatalf("NavigateWithOptions(in-page): %v", err)
	}
	if ctrl.isGateArmed(tab1.ID) || len(ctrl.snapshotGateOps()) != 0 {
		t.Fatalf("in-page navigation on an already-released tab must NOT re-arm media gate, ops=%+v", ctrl.snapshotGateOps())
	}

	// 4. F5 refresh reconnect (Detach + OpenOrAttachWithOptions with wantTabID=tab1.ID) MUST re-arm the media gate!
	reg.Detach(tab1.ID)
	ctrl.clearGateOps()
	if _, err := reg.OpenOrAttachWithLang(context.Background(), tab1.ID, video2URL, "zh-CN"); err != nil {
		t.Fatalf("OpenOrAttachWithLang(F5 reconnect): %v", err)
	}
	if !ctrl.isGateArmed(tab1.ID) {
		t.Fatal("expected F5 reload reconnect to re-arm media gate")
	}

	// 5. Popup #__t= handoff claim (cloud popup created -> new host browser tab claims wantTabID="popup_m2"):
	//    MUST arm media gate on popup_m2 AND keep 0ms background mute on tab1 intact!
	ctrl.injectPopup("popup_m2", popupVideoURL, "Episode 2")
	ctrl.clearGateOps()
	claimedPopup, err := reg.OpenOrAttachWithLang(context.Background(), "popup_m2", popupVideoURL, "zh-CN")
	if err != nil {
		t.Fatalf("OpenOrAttachWithLang(popup handoff): %v", err)
	}
	if claimedPopup.ID != "popup_m2" || !ctrl.isGateArmed("popup_m2") {
		t.Fatalf("expected popup #__t= handoff to arm media gate on popup_m2, ops=%+v", ctrl.snapshotGateOps())
	}
	// Verify background tab1 was muted at 0ms as usual (background mute unaffected by media gate).
	deadline := time.Now().Add(150 * time.Millisecond)
	mutedBg := false
	for time.Now().Before(deadline) {
		for _, mc := range ctrl.snapshotMediaCalls() {
			if mc.tabID == tab1.ID && mc.muted {
				mutedBg = true
				break
			}
		}
		if mutedBg {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !mutedBg {
		t.Fatalf("expected background mute on %s to remain unaffected, mediaCalls=%+v", tab1.ID, ctrl.snapshotMediaCalls())
	}

	// 6. Switching namespace policy to "autoplay" revokes injected scripts on active tabs immediately,
	//    and subsequent new tab mounts under "autoplay" do NOT register the media gate!
	ctrl.clearGateOps()
	currentPolicy = store.NewTabMediaPolicyAutoplay
	reg.SyncMediaGatePolicy(context.Background())
	if ctrl.isGateArmed(tab1.ID) || ctrl.isGateArmed("popup_m2") {
		t.Fatal("expected SyncMediaGatePolicy(autoplay) to disarm all active tab gates")
	}

	ctrl.clearGateOps()
	tabAuto, err := reg.OpenOrAttachWithLang(context.Background(), "", autoplayURL, "zh-CN")
	if err != nil {
		t.Fatalf("OpenOrAttachWithLang(autoplay): %v", err)
	}
	if ctrl.isGateArmed(tabAuto.ID) || len(ctrl.snapshotGateOps()) != 0 {
		t.Fatalf("autoplay policy must NOT register media gate, got ops=%+v", ctrl.snapshotGateOps())
	}

	// Part B: Verify per-API-Key HTTP policy & /api/v1/whoami exposure (ange-panel defaults to "pause", open-box overrides to "autoplay")
	baseDir := t.TempDir()
	envSecret := strings.Repeat("M", 32)
	st, err := store.Open(store.Options{
		DataDir:       baseDir,
		EnvAPISecret:  envSecret,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	panelKeyView, panelToken, err := st.CreateAPIKey(store.CreateKeyInput{
		Name:      "AnGe-Panel Key",
		Namespace: "ange-panel",
		Scopes:    store.AllScopes,
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey(ange-panel): %v", err)
	}
	openBoxKeyView, openBoxToken, err := st.CreateAPIKey(store.CreateKeyInput{
		Name:      "Open-Box Key",
		Namespace: "open-box",
		Scopes:    store.AllScopes,
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey(open-box): %v", err)
	}

	autoVal := store.NewTabMediaPolicyAutoplay
	if _, _, err := st.UpdateAppPolicy(openBoxKeyView.EffectiveNamespace, store.AppPolicy{
		NewTabMediaPolicy: &autoVal,
	}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAppPolicy(open-box): %v", err)
	}

	cfg := &config.Config{
		DataDir:             baseDir,
		Driver:              config.DriverSelkies,
		PoolEnabled:         true,
		PoolNetwork:         "ange-chrome-net",
		MaxActiveBrowsers:   2,
		BrowserTemplate:     config.DefaultBrowserTemplateConfig(),
		InsecureCookie:      true,
		StopTimeout:         5 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          time.Hour,
		KeepAliveMaxMin:     60,
		ProbeMaxConcurrency: 2,
	}
	pool, err := lifecycle.NewPoolManager(lifecycle.PoolOptions{
		Config: cfg,
		Docker: noopPoolDocker{},
		Store:  st,
	})
	if err != nil {
		t.Fatalf("NewPoolManager: %v", err)
	}
	defer pool.Close()

	srv, err := New(Dependencies{
		Config: cfg,
		Pool:   pool,
		Store:  st,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	checkWhoamiPolicy := func(token, wantPolicy string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/whoami code=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			NewTabMediaPolicy string `json:"newTabMediaPolicy"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode whoami: %v", err)
		}
		if out.NewTabMediaPolicy != wantPolicy {
			t.Fatalf("whoami newTabMediaPolicy = %q, want %q (full=%s)", out.NewTabMediaPolicy, wantPolicy, rec.Body.String())
		}
	}

	// ange-panel gets default "pause" with zero config changes; open-box gets its overridden "autoplay"!
	checkWhoamiPolicy(panelToken, store.NewTabMediaPolicyPause)
	checkWhoamiPolicy(openBoxToken, store.NewTabMediaPolicyAutoplay)
	_ = panelKeyView
}

type fakeAppWindowTabController struct {
	fakeMediaGateTabController

	appMu                    sync.Mutex
	launcherReady            bool
	failLaunch               bool
	appSeq                   int
	appTabs                  map[string]bool
	maximizedCalls           []string
	appLaunchThemes          []string
	linkInterceptEnabled     bool
	linkInterceptEnableCalls int
	linkInterceptDisableCnt  int
	onAppLinkOpen            func(sourceTabID, targetURL string)
	transientMetricsLeft     map[string]int
	asyncCloseHold           map[string]bool
}

func (f *fakeAppWindowTabController) CloseTab(ctx context.Context, tabID string) error {
	f.appMu.Lock()
	hold := f.asyncCloseHold != nil && f.asyncCloseHold[tabID]
	f.appMu.Unlock()
	if hold {
		f.fakeTabController.mu.Lock()
		f.fakeTabController.closed = append(f.fakeTabController.closed, tabID)
		f.fakeTabController.mu.Unlock()
		return nil
	}
	return f.fakeTabController.CloseTab(ctx, tabID)
}

func (f *fakeAppWindowTabController) finishAsyncClose(tabID string) {
	f.appMu.Lock()
	if f.asyncCloseHold != nil {
		delete(f.asyncCloseHold, tabID)
	}
	f.appMu.Unlock()
	f.fakeTabController.mu.Lock()
	next := make([]cdp.TabInfo, 0, len(f.fakeTabController.tabs))
	for _, t := range f.fakeTabController.tabs {
		if t.ID != tabID {
			next = append(next, t)
		}
	}
	f.fakeTabController.tabs = next
	f.fakeTabController.mu.Unlock()
}

func (f *fakeAppWindowTabController) HasAppLauncher() bool {
	f.appMu.Lock()
	defer f.appMu.Unlock()
	return f.launcherReady
}

func (f *fakeAppWindowTabController) EnableAppLinkIntercept(ctx context.Context, onOpenURL func(sourceTabID, targetURL string)) error {
	f.appMu.Lock()
	f.linkInterceptEnabled = true
	f.linkInterceptEnableCalls++
	f.onAppLinkOpen = onOpenURL
	f.appMu.Unlock()
	return nil
}

func (f *fakeAppWindowTabController) DisableAppLinkIntercept() {
	f.appMu.Lock()
	f.linkInterceptEnabled = false
	f.linkInterceptDisableCnt++
	f.appMu.Unlock()
}

func (f *fakeAppWindowTabController) emitAppLink(sourceTabID, targetURL string) {
	f.appMu.Lock()
	enabled := f.linkInterceptEnabled
	cb := f.onAppLinkOpen
	f.appMu.Unlock()
	if enabled && cb != nil {
		cb(sourceTabID, targetURL)
	}
}

func (f *fakeAppWindowTabController) CreateAppWindowTab(ctx context.Context, theme string) (cdp.TabInfo, error) {
	f.appMu.Lock()
	if !f.launcherReady || f.failLaunch {
		f.appMu.Unlock()
		return cdp.TabInfo{}, fmt.Errorf("simulated app window launcher failure")
	}
	f.appSeq++
	id := fmt.Sprintf("app_tab_%d", f.appSeq)
	if f.appTabs == nil {
		f.appTabs = make(map[string]bool)
	}
	f.appTabs[id] = true
	f.appLaunchThemes = append(f.appLaunchThemes, theme)
	f.appMu.Unlock()

	blankU := (&url.URL{
		Scheme:   "http",
		Host:     "127.0.0.1:9224",
		Path:     "/blank",
		RawQuery: fmt.Sprintf("n=nonce_%d&theme=%s", f.appSeq, theme),
	}).String()

	f.fakeTabController.mu.Lock()
	info := cdp.TabInfo{ID: id, URL: blankU, Title: ""}
	f.fakeTabController.tabs = append(f.fakeTabController.tabs, info)
	f.fakeTabController.mu.Unlock()
	return info, nil
}

func (f *fakeAppWindowTabController) EnsureWindowMaximized(ctx context.Context, targetID string) error {
	f.appMu.Lock()
	f.maximizedCalls = append(f.maximizedCalls, targetID)
	f.appMu.Unlock()
	return nil
}

func (f *fakeAppWindowTabController) GetWindowBounds(ctx context.Context, targetID string) (cdp.WindowBounds, error) {
	f.appMu.Lock()
	isApp := f.appTabs[targetID]
	f.appMu.Unlock()
	if isApp {
		return cdp.WindowBounds{WindowID: 10, Width: 1920, Height: 1080, WindowState: "maximized"}, nil
	}
	return cdp.WindowBounds{WindowID: 1, Width: 1920, Height: 1080, WindowState: "maximized"}, nil
}

func (f *fakeAppWindowTabController) GetViewportChromeMetrics(ctx context.Context, targetID string) (cdp.ViewportChromeMetrics, error) {
	f.appMu.Lock()
	isApp := f.appTabs[targetID]
	if f.transientMetricsLeft != nil && f.transientMetricsLeft[targetID] > 0 {
		f.transientMetricsLeft[targetID]--
		f.appMu.Unlock()
		f.fakeTabController.mu.Lock()
		f.fakeTabController.metricsCalls++
		f.fakeTabController.mu.Unlock()
		return cdp.ViewportChromeMetrics{}, cdp.ErrTransientViewportMetrics
	}
	f.appMu.Unlock()
	f.fakeTabController.mu.Lock()
	f.fakeTabController.metricsCalls++
	f.fakeTabController.mu.Unlock()
	if isApp {
		return cdp.ViewportChromeMetrics{
			WindowState:  "maximized",
			OuterHeight:  1080,
			InnerHeight:  1080,
			TopBarHeight: 0,
		}, nil
	}
	return cdp.ViewportChromeMetrics{
		WindowState:  "maximized",
		OuterHeight:  1080,
		InnerHeight:  993,
		TopBarHeight: 87,
	}, nil
}

func TestAppWindowModeTabCreationPerTabMetricsIsolationPopupAndFallback(t *testing.T) {
	const apiSecret = "app-window-mode-test-secret-2026"
	site1 := makeTestAddr("https", "example.com", "/video-1")
	site2 := makeTestAddr("https", "example.com", "/video-2")
	popupURL := makeTestAddr("https", "example.com", "/authorize")
	fallbackURL := makeTestAddr("https", "example.com", "/fallback")
	loopbackBlank := (&url.URL{Scheme: "http", Host: "127.0.0.1:9224", Path: "/blank", RawQuery: "n=bootstrap_12345678&theme=dark"}).String()
	loopbackBlankV6 := (&url.URL{Scheme: "http", Host: "[::1]:9224", Path: "/blank", RawQuery: "n=bootstrap_12345678"}).String()
	nonLoopbackBlank := (&url.URL{Scheme: "http", Host: "10.0.0.5:9224", Path: "/blank"}).String()

	// 1. Verify isBlankLikeURL & cdp.IsAppLauncherBlankURL recognize only loopback /blank
	if !isBlankLikeURL(loopbackBlank) || !isBlankLikeURL(loopbackBlankV6) {
		t.Fatalf("expected loopback /blank URLs to be recognized as blank-like")
	}
	if isBlankLikeURL(nonLoopbackBlank) {
		t.Fatalf("non-loopback /blank URL must NOT be treated as blank-like")
	}

	mockDebuggerAddr := makeTestAddr("ws", "127.0.0.1:9222", "/devtools/browser/mock")
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Browser":"Chrome/159.0","webSocketDebuggerUrl":"`+mockDebuggerAddr+`"}`)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><script src="/selkies-core.js"></script></head><body>ok</body></html>`)
	}))
	defer upstream.Close()

	ctrl := &fakeAppWindowTabController{
		fakeMediaGateTabController: fakeMediaGateTabController{
			fakeMediaTabController: fakeMediaTabController{
				fakeTabController: fakeTabController{
					tabs: []cdp.TabInfo{{ID: "blank_regular_0", URL: "about:blank", Title: "about:blank"}},
				},
			},
		},
		launcherReady: true,
	}

	cfg := &config.Config{
		Listen:           "127.0.0.1:0",
		DataDir:          t.TempDir(),
		Driver:           config.DriverSelkies,
		UpstreamAddr:     upstream.HostPort,
		TargetContainer:  "ange-chrome-browser",
		APISecret:        apiSecret,
		InsecureCookie:   true,
		SessionTTL:       time.Hour,
		IdleTimeout:      15 * time.Minute,
		DisconnectGrace:  60 * time.Second,
		WakingTimeout:    5 * time.Second,
		KeepAliveMaxMin:  360,
		AllowPrivateURLs: true,
		DefaultUIMode:    config.UIModeImmersive,
	}
	st, err := store.Open(store.Options{
		DataDir:       cfg.DataDir,
		EnvAPISecret:  apiSecret,
		FlushInterval: time.Hour,
		DefaultSettings: store.RuntimeSettings{
			IdleTimeoutMin:     15,
			DisconnectGraceSec: 60,
			KeepAliveMaxMin:    360,
			AllowPrivateURLs:   true,
			DefaultUIMode:      store.UIModeImmersive,
			ImmersiveMethod:    store.ImmersiveMethodApp,
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	drv, err := driver.NewForEndpoint(config.DriverSelkies, upstream.HostPort, upstream.HostPort, "", "", upstream.Listener.DialContext)
	if err != nil {
		t.Fatalf("driver.NewForEndpoint: %v", err)
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}
	px, err := proxy.New(drv, proxy.Hooks{Dial: upstream.Listener.DialContext})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config:    cfg,
		Store:     st,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.tabs.closeGrace = 40 * time.Millisecond
	srv.tabs.pollEvery = 20 * time.Millisecond

	// Issue immersive ticket with dark theme
	tkRaw, _ := json.Marshal(map[string]any{"targetUrl": site1, "uiMode": "immersive", "theme": "dark"})
	tkReq := httptest.NewRequest(http.MethodPost, "/api/v1/tickets", bytes.NewReader(tkRaw))
	tkReq.Header.Set("Authorization", "Bearer "+apiSecret)
	tkReq.Header.Set("Content-Type", "application/json")
	tkRec := httptest.NewRecorder()
	srv.ServeHTTP(tkRec, tkReq)
	if tkRec.Code != http.StatusOK {
		t.Fatalf("ticket code=%d body=%s", tkRec.Code, tkRec.Body.String())
	}
	var tkOut struct {
		LaunchPath string `json:"launchPath"`
	}
	_ = json.Unmarshal(tkRec.Body.Bytes(), &tkOut)
	lRec := httptest.NewRecorder()
	srv.ServeHTTP(lRec, httptest.NewRequest(http.MethodGet, tkOut.LaunchPath, nil))
	cookies := lRec.Result().Cookies()

	// 2. Verify GET /@ injects data-immersive-method="app" and GET /_s/ injects F11 guard WITHOUT top-8px guard
	shellReq := httptest.NewRequest(http.MethodGet, "/@"+site1, nil)
	for _, c := range cookies {
		shellReq.AddCookie(c)
	}
	shellRec := httptest.NewRecorder()
	srv.ServeHTTP(shellRec, shellReq)
	if shellRec.Code != http.StatusOK || !strings.Contains(shellRec.Body.String(), `data-immersive-method="app"`) {
		t.Fatalf("expected shell HTML to inject data-immersive-method=\"app\", code=%d", shellRec.Code)
	}
	streamReq := httptest.NewRequest(http.MethodGet, "/_s/", nil)
	for _, c := range cookies {
		streamReq.AddCookie(c)
	}
	streamRec := httptest.NewRecorder()
	srv.ServeHTTP(streamRec, streamReq)
	streamHTML := streamRec.Body.String()
	if !strings.Contains(streamHTML, `e.key==='F11'`) || strings.Contains(streamHTML, "agBlockTopEdge") {
		t.Fatalf("expected immersive+app /_s/ to include F11 guard and NOT agBlockTopEdge, got:\n%s", streamHTML)
	}

	doShellPost := func(path string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(ShellCSRFHeader, "1")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 3. Open first tab in app mode -> skips blank_regular_0, calls CreateAppWindowTab, SYNCHRONOUSLY sweeps blank_regular_0
	// BEFORE /shell/api/tabs/open returns (zero sleep!), skips SetTabMediaMuted on blank_regular_0, and returns chromeTopBarPx=0.
	open1Rec := doShellPost("/shell/api/tabs/open", map[string]string{"url": site1})
	if open1Rec.Code != http.StatusOK {
		t.Fatalf("open1 code=%d body=%s", open1Rec.Code, open1Rec.Body.String())
	}
	var open1 struct {
		TabID             string `json:"tabId"`
		ChromeTopBarPx    int    `json:"chromeTopBarPx"`
		ChromeOuterHeight int    `json:"chromeOuterHeight"`
		ChromeInnerHeight int    `json:"chromeInnerHeight"`
	}
	_ = json.Unmarshal(open1Rec.Body.Bytes(), &open1)
	if open1.TabID != "app_tab_1" || open1.ChromeTopBarPx != 0 || open1.ChromeOuterHeight != 1080 || open1.ChromeInnerHeight != 1080 {
		t.Fatalf("expected CreateAppWindowTab app_tab_1 with 0px top bar (1080/1080), got %+v", open1)
	}
	if pages, _ := ctrl.ListTabs(context.Background()); len(pages) != 1 || pages[0].ID != "app_tab_1" {
		t.Fatalf("expected regular about:blank placeholder SYNCHRONOUSLY swept BEFORE /open returned, pages=%+v", pages)
	}
	for _, mCall := range ctrl.snapshotMediaCalls() {
		if mCall.tabID == "blank_regular_0" {
			t.Fatalf("sweepOrphanTabs must skip SetTabMediaMuted on blank placeholder blank_regular_0, got %+v", mCall)
		}
	}

	sessClaims, claimErr := srv.sess.VerifyRequest(shellReq)
	if claimErr != nil {
		t.Fatalf("VerifyRequest: %v", claimErr)
	}
	wsRT, rtErr := srv.runtimeForSession(sessClaims)
	if rtErr != nil || wsRT == nil || wsRT.tabs == nil {
		t.Fatalf("runtimeForSession: %v", rtErr)
	}
	wsReg := wsRT.tabs

	// 4. Subscribe SSE on app_tab_1 and verify an in-flight loopback /blank bootstrap page NEVER triggers a false popup!
	_, _, chApp1, unsubApp1 := wsReg.SubscribeWithMetrics(open1.TabID, cdp.ViewportChromeMetrics{WindowState: "maximized", OuterHeight: 1080, InnerHeight: 1080, TopBarHeight: 0}, true)
	defer unsubApp1()
	ctrl.injectPopup("inflight_app_boot", loopbackBlank, "")
	pagesBoot, _ := ctrl.ListTabs(context.Background())
	wsReg.reconcilePages(pagesBoot)
	select {
	case ev := <-chApp1:
		if ev.Type == "popup" {
			t.Fatalf("in-flight /blank app window bootstrap page must NEVER emit false popup event: %+v", ev)
		}
	default:
	}
	_ = ctrl.CloseTab(context.Background(), "inflight_app_boot")

	// 5. Per-tab chromeTopBarPx isolation: OAuth/regular popup lands in regular 87px window while app_tab_1 stays 0px!
	ctrl.injectPopup("popup_regular_87", popupURL, "OAuth Login")
	pagesPopup, _ := ctrl.ListTabs(context.Background())
	wsReg.reconcilePages(pagesPopup)

	// Claim popup_regular_87 in a second host tab
	claimPopupRec := doShellPost("/shell/api/tabs/open", map[string]string{"tabId": "popup_regular_87", "url": popupURL})
	if claimPopupRec.Code != http.StatusOK {
		t.Fatalf("claim popup_regular_87: code=%d body=%s", claimPopupRec.Code, claimPopupRec.Body.String())
	}
	var claimPopup struct {
		TabID             string `json:"tabId"`
		ChromeTopBarPx    int    `json:"chromeTopBarPx"`
		ChromeOuterHeight int    `json:"chromeOuterHeight"`
		ChromeInnerHeight int    `json:"chromeInnerHeight"`
	}
	_ = json.Unmarshal(claimPopupRec.Body.Bytes(), &claimPopup)
	if claimPopup.TabID != "popup_regular_87" || claimPopup.ChromeTopBarPx != 87 || claimPopup.ChromeOuterHeight != 1080 || claimPopup.ChromeInnerHeight != 993 {
		t.Fatalf("expected regular popup tab to report chromeTopBarPx=87 (1080/993), got %+v", claimPopup)
	}

	// Verify app_tab_1 SSE subscriber did NOT receive any chromeTopBarPx=87 state broadcast!
	for {
		select {
		case ev := <-chApp1:
			if ev.Type == "state" && ev.ChromeTopBarPx != nil && *ev.ChromeTopBarPx != 0 {
				t.Fatalf("87px popup window metrics leaked to 0px app_tab_1 SSE subscriber: %+v", ev)
			}
		default:
			goto checkedApp1SSE
		}
	}
checkedApp1SSE:

	// Verify GET /state on both tabs simultaneously returns 0 for app_tab_1 and 87 for popup_regular_87!
	checkTabStateTopBar := func(id string, wantTopBar int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/shell/api/tabs/"+id+"/state", nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /state(%s) code=%d body=%s", id, rec.Code, rec.Body.String())
		}
		var stOut struct {
			ChromeTopBarPx int `json:"chromeTopBarPx"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &stOut)
		if stOut.ChromeTopBarPx != wantTopBar {
			t.Fatalf("GET /state(%s) chromeTopBarPx=%d, want %d", id, stOut.ChromeTopBarPx, wantTopBar)
		}
	}
	checkTabStateTopBar("app_tab_1", 0)
	checkTabStateTopBar("popup_regular_87", 87)

	// Activating app_tab_1 also returns 0px
	actApp1Rec := doShellPost("/shell/api/tabs/app_tab_1/activate", map[string]any{})
	if actApp1Rec.Code != http.StatusOK || !strings.Contains(actApp1Rec.Body.String(), `"chromeTopBarPx":0`) {
		t.Fatalf("expected activate app_tab_1 to return chromeTopBarPx=0, got %d %s", actApp1Rec.Code, actApp1Rec.Body.String())
	}

	// 6. Close all tabs -> spawns 0px --app /blank placeholder (app_tab_2, ZERO CreateTab("about:blank")) ->
	// next open in app mode atomically reuses app_tab_2 in place with zero new --app process!
	unsubApp1()
	wsReg.Detach("popup_regular_87")
	wsReg.Detach("app_tab_1")
	allClosedDeadline := time.Now().Add(600 * time.Millisecond)
	for time.Now().Before(allClosedDeadline) {
		pagesNow, _ := ctrl.ListTabs(context.Background())
		wsReg.mu.Lock()
		nManaged := len(wsReg.tabs)
		wsReg.mu.Unlock()
		if nManaged == 0 && len(pagesNow) == 1 && pagesNow[0].ID == "app_tab_2" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctrl.fakeTabController.mu.Lock()
	regularCreatedBeforeOpen2 := ctrl.fakeTabController.seq
	ctrl.fakeTabController.mu.Unlock()
	if regularCreatedBeforeOpen2 != 0 {
		t.Fatalf("closing final tab in app mode must NEVER call CreateTab(about:blank), got seq=%d", regularCreatedBeforeOpen2)
	}
	if pagesIdle, _ := ctrl.ListTabs(context.Background()); len(pagesIdle) != 1 || pagesIdle[0].ID != "app_tab_2" || !cdp.IsAppLauncherBlankURL(pagesIdle[0].URL) {
		t.Fatalf("expected single 0px --app /blank placeholder app_tab_2 after closing all tabs, got %+v", pagesIdle)
	}
	open2Rec := doShellPost("/shell/api/tabs/open", map[string]string{"url": site2})
	if open2Rec.Code != http.StatusOK {
		t.Fatalf("open2 code=%d body=%s", open2Rec.Code, open2Rec.Body.String())
	}
	var open2 struct {
		TabID          string `json:"tabId"`
		URL            string `json:"url"`
		ChromeTopBarPx int    `json:"chromeTopBarPx"`
	}
	_ = json.Unmarshal(open2Rec.Body.Bytes(), &open2)
	ctrl.appMu.Lock()
	appSeqAfterOpen2 := ctrl.appSeq
	ctrl.appMu.Unlock()
	if open2.TabID != "app_tab_2" || open2.URL != site2 || open2.ChromeTopBarPx != 0 || appSeqAfterOpen2 != 2 {
		t.Fatalf("expected open2 to atomically reuse 0px placeholder app_tab_2 (appSeq=2), got open2=%+v appSeq=%d", open2, appSeqAfterOpen2)
	}

	// 7. Launcher failure fallback: when CreateAppWindowTab fails, seamlessly degrades to CreateTab("about:blank") with 87px crop!
	ctrl.appMu.Lock()
	ctrl.failLaunch = true
	ctrl.appMu.Unlock()
	fbRec := doShellPost("/shell/api/tabs/open", map[string]string{"url": fallbackURL})
	if fbRec.Code != http.StatusOK {
		t.Fatalf("fallback open failed: code=%d body=%s", fbRec.Code, fbRec.Body.String())
	}
	var fbOut struct {
		TabID          string `json:"tabId"`
		URL            string `json:"url"`
		ChromeTopBarPx int    `json:"chromeTopBarPx"`
	}
	_ = json.Unmarshal(fbRec.Body.Bytes(), &fbOut)
	if strings.HasPrefix(fbOut.TabID, "app_tab_") || fbOut.URL != fallbackURL || fbOut.ChromeTopBarPx != 87 {
		t.Fatalf("expected fallback regular tab with 87px crop metrics, got %+v", fbOut)
	}
}

func TestShellHTMLAppModeFirstPaintZeroCropAndSessionStorageIsolationInNode(t *testing.T) {
	nodePath, lookErr := exec.LookPath("node")
	if lookErr != nil {
		t.Skip("node not found on PATH")
	}
	shellBytes, err := os.ReadFile(filepath.Join("..", "web", "templates", "shell.html"))
	if err != nil {
		t.Fatalf("ReadFile shell.html: %v", err)
	}
	shellText := string(shellBytes)
	sStart := strings.Index(shellText, "<script>")
	sEnd := strings.LastIndex(shellText, "</script>")
	if sStart < 0 || sEnd <= sStart {
		t.Fatal("failed to extract inline <script> from shell.html")
	}
	inlineJS := shellText[sStart+len("<script>") : sEnd]
	jsJSON, _ := json.Marshal(inlineJS)

	harness := `
const assert = require('assert');
const vm = require('vm');
const inlineJS = ` + string(jsJSON) + `;
const ORIGIN_U = ['https:', '', 'mediahost'].join('/');
const SITE_U = ['https:', '', 'mediahost', 'video'].join('/');
const POPUP_U = ['https:', '', 'mediahost', 'login'].join('/');
const BLANK_BOOT_U = ['http:', '', '127.0.0.1:9224', 'blank?n=abcd1234&theme=dark'].join('/');

function makeStorage(seed) {
  const map = new Map(Object.entries(seed || {}));
  return {
    _map: map,
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, String(v)),
    removeItem: (k) => map.delete(k),
  };
}

function runShell(methodAttr, path, store, openResponseFn) {
  const elements = {};
  let latestES = null;
  let resolveOpen;
  const openGate = new Promise((r) => { resolveOpen = r; });
  const makeEl = (id) => ({
    id,
    value: '',
    textContent: '',
    src: id === 'stream-frame' ? 'about:blank' : '',
    style: { top: '', height: '' },
    classList: {
      _s: new Set(),
      add(c) { this._s.add(c); },
      remove(c) { this._s.delete(c); },
      toggle(c, b) { if (b) this._s.add(c); else this._s.delete(c); },
      contains(c) { return this._s.has(c); },
    },
    getAttribute: (a) => {
      if (a === 'href') return '/brand/icon';
      if (a === 'data-immersive-method') return methodAttr || '';
      return '';
    },
    addEventListener: () => {},
    focus: () => {},
    contentWindow: { postMessage: () => {}, open: () => null },
    parentNode: { replaceChild: () => {} },
  });
  ['dynamic-favicon','stream-frame','boot-overlay','boot-label','launcher-overlay','launcher-form','launcher-input','toast-bar','toast-text'].forEach((id) => {
    elements[id] = makeEl(id);
  });
  function applyLoc(rawRel, target) {
    const parsed = new URL(rawRel, ORIGIN_U);
    target.pathname = parsed.pathname;
    target.search = parsed.search;
    target.hash = parsed.hash;
  }
  const loc = { origin: ORIGIN_U, pathname: '', search: '', hash: '' };
  applyLoc(path, loc);
  const replaceHistory = [];
  const hist = {
    state: null,
    replaceState(st, _t, u) { this.state = st; if (u) { replaceHistory.push(u); applyLoc(u, loc); } },
    pushState(st, _t, u) { this.state = st; if (u) applyLoc(u, loc); },
  };
  class FakeES {
    constructor(u) { this.url = u; this.h = {}; latestES = this; }
    addEventListener(ev, fn) { (this.h[ev] = this.h[ev] || []).push(fn); }
    emit(ev, obj) { (this.h[ev] || []).forEach((fn) => fn({ data: JSON.stringify(obj) })); }
    close() {}
  }
  const ctx = {
    console, setTimeout, clearTimeout, URL,
    Blob: class { constructor(p) { this.raw = p.join(''); } },
    EventSource: FakeES,
    sessionStorage: store,
    history: hist,
    navigator: { userAgent: 'Mozilla/5.0 Macintosh', platform: 'MacIntel', maxTouchPoints: 0, language: 'zh-CN', sendBeacon: () => true },
    document: {
      title: 'AnGe-Chrome',
      visibilityState: 'visible',
      head: { appendChild: () => {} },
      documentElement: makeEl('html'),
      getElementById: (id) => elements[id] || makeEl(id),
      createElement: (t) => makeEl(t),
      querySelectorAll: () => [],
      addEventListener: () => {},
    },
    fetch: async (p, opts) => {
      fetchCalls.push({ path: p, body: (opts && opts.body) ? JSON.parse(opts.body) : null });
      if (p === '/shell/api/device') return { status: 200, ok: true, json: async () => ({ ok: true }) };
      if (p === '/shell/api/tabs/open') {
        await openGate;
        const resp = openResponseFn(JSON.parse((opts && opts.body) || '{}'));
        return { status: 200, ok: true, json: async () => resp };
      }
      return { status: 200, ok: true, json: async () => ({ ok: true }) };
    },
  };
  const fetchCalls = [];
  const openedPopups = [];
  let allowHostPopup = false;
  ctx.window = {
    location: loc, innerHeight: 1080, devicePixelRatio: 2,
    open: (u, tgt) => {
      openedPopups.push({ url: u, target: tgt });
      if (!allowHostPopup) return null;
      return { closed: false, focused: false, focus() { this.focused = true; } };
    },
    close: () => {}, addEventListener: () => {},
  };
  vm.runInNewContext(inlineJS, ctx);
  return { elements, loc, replaceHistory, resolveOpen, getES: () => latestES, fetchCalls, openedPopups, setAllowHostPopup: (v) => { allowHostPopup = v; } };
}

(async () => {
  // 1. In app mode, first paint BEFORE /open resolves MUST be top: '0', height: '100%' even if sessionStorage has stale 95!
  const appStore = makeStorage({ ange_chrome_top_crop_v3_: '95' });
  const app1 = runShell('app', '/@' + SITE_U, appStore, () => ({
    ok: true, tabId: 'app_1', url: SITE_U, title: 'Video', chromeTopBarPx: 0, chromeOuterHeight: 1080, chromeInnerHeight: 1080,
  }));
  assert.strictEqual(app1.elements['stream-frame'].style.top, '0', 'app mode first paint must be 0px crop');
  assert.strictEqual(app1.elements['stream-frame'].style.height, '100%');
  app1.resolveOpen();
  await new Promise((r) => setTimeout(r, 25));
  assert.strictEqual(app1.elements['stream-frame'].style.top, '0');

  // 2. Popup tab in app mode receives 87px -> crops dynamically (-89px) WITHOUT overwriting sessionStorage!
  const popupStore = makeStorage();
  const pop1 = runShell('app', '/@' + POPUP_U, popupStore, () => ({
    ok: true, tabId: 'pop_87', url: POPUP_U, title: 'Login', chromeTopBarPx: 87, chromeOuterHeight: 1080, chromeInnerHeight: 993,
  }));
  assert.strictEqual(pop1.elements['stream-frame'].style.top, '0');
  pop1.resolveOpen();
  await new Promise((r) => setTimeout(r, 25));
  assert.strictEqual(pop1.elements['stream-frame'].style.top, '-89px', '87px popup in app mode must dynamically crop -89px');
  assert.strictEqual(popupStore.getItem('ange_chrome_top_crop_v3_'), null, 'app mode popup must NOT pollute sessionStorage TOP_CROP_STORAGE_KEY');

  // SSE state transition back to 0px (with outerH=1080) immediately restores top: '0'
  pop1.getES().emit('state', { type: 'state', tabId: 'pop_87', chromeTopBarPx: 0, chromeOuterHeight: 1080, chromeInnerHeight: 1080 });
  assert.strictEqual(pop1.elements['stream-frame'].style.top, '0');

  // 3. Blank /@ in app mode receiving loopback /blank URL recognizes it as blank and shows launcher-overlay at /@
  const blankApp = runShell('app', '/@', makeStorage(), () => ({
    ok: true, tabId: 'app_blank', url: BLANK_BOOT_U, title: '', chromeTopBarPx: 0, chromeOuterHeight: 1080, chromeInnerHeight: 1080,
  }));
  blankApp.resolveOpen();
  await new Promise((r) => setTimeout(r, 25));
  assert.strictEqual(blankApp.elements['launcher-overlay'].classList.contains('visible'), true, 'loopback /blank must show launcher-overlay');
  assert.strictEqual(blankApp.loc.pathname, '/@', 'loopback /blank must keep address bar at /@');

  // 4. Crop mode still pre-applies 87+2=89px on first paint and persists measured topBar into sessionStorage
  const cropStore = makeStorage();
  const crop1 = runShell('crop', '/@' + SITE_U, cropStore, () => ({
    ok: true, tabId: 'crop_1', url: SITE_U, title: 'Video', chromeTopBarPx: 91, chromeOuterHeight: 1080, chromeInnerHeight: 989,
  }));
  assert.strictEqual(crop1.elements['stream-frame'].style.top, '-89px', 'crop mode first paint defaults to -89px');
  crop1.resolveOpen();
  await new Promise((r) => setTimeout(r, 25));
  assert.strictEqual(crop1.elements['stream-frame'].style.top, '-93px');
  assert.strictEqual(cropStore.getItem('ange_chrome_top_crop_v3_'), '91');

  // 5. openMode === 'fresh' SSE popup opens '/@<url>#__t=__new__' (or '&__t=__new__' when URL already has '#fragment'),
  // yields stream, deduplicates within 400ms, and falls back to in-place navigateCurrent when host browser blocks window.open!
  const FRESH_U1 = ['https:', '', 'mediahost', 'video', 'bv1'].join('/');
  const FRESH_HASH_U = ['https:', '', 'message.mediahost', ''].join('/') + '?spm_id_from=333.788.0.0#/whisper';
  const FRESH_U2 = ['https:', '', 'mediahost', 'video', 'bv2'].join('/');
  app1.setAllowHostPopup(true);
  app1.getES().emit('popup', { type: 'popup', tabId: '', url: FRESH_U1, openMode: 'fresh' });
  app1.getES().emit('popup', { type: 'popup', tabId: '', url: FRESH_U1, openMode: 'fresh' }); // duplicate within 400ms
  assert.strictEqual(app1.openedPopups.length, 1, 'duplicate fresh popup within 400ms must be deduplicated');
  assert.strictEqual(app1.openedPopups[0].url, ORIGIN_U + '/@' + FRESH_U1 + '#__t=__new__', 'plain fresh popup URL must carry #__t=__new__ sentinel');
  assert.strictEqual(app1.elements['stream-frame'].src, 'about:blank', 'parent tab must yield stream when fresh popup tab opens');

  app1.getES().emit('popup', { type: 'popup', tabId: '', url: FRESH_HASH_U, openMode: 'fresh' });
  assert.strictEqual(app1.openedPopups.length, 2, 'distinct fresh popup URL with #fragment must open');
  assert.strictEqual(app1.openedPopups[1].url, ORIGIN_U + '/@' + FRESH_HASH_U + '&__t=__new__', 'fragment fresh popup URL must append &__t=__new__ sentinel');

  // 6. Child tab boot() with cloned parent sessionStorage ('parent_app_1') + &__t=__new__ MUST clear cloned ID,
  // request tabId === '' with preserved #/whisper, strip &__t=__new__ via replaceState, and save new child tabId!
  const clonedChildStore = makeStorage({
    ange_chrome_shell_tab_id_v1: 'parent_app_1',
    ange_chrome_shell_parent_stack_v1: JSON.stringify([{ tabId: 'ancestor_0' }]),
  });
  const childHashApp = runShell('app', '/@' + FRESH_HASH_U + '&__t=__new__', clonedChildStore, (reqBody) => ({
    ok: true, tabId: 'child_app_2', url: reqBody.url, title: 'Whisper', chromeTopBarPx: 0, chromeOuterHeight: 1080, chromeInnerHeight: 1080,
  }));
  assert.strictEqual(clonedChildStore.getItem('ange_chrome_shell_tab_id_v1'), null, 'consumeHandoffTabId must immediately purge cloned parent tabId before /open resolves');
  assert.strictEqual(clonedChildStore.getItem('ange_chrome_shell_parent_stack_v1'), null, 'consumeHandoffTabId must immediately purge cloned parent stack');
  childHashApp.resolveOpen();
  await new Promise((r) => setTimeout(r, 25));
  const childOpenCall = childHashApp.fetchCalls.find((c) => c.path === '/shell/api/tabs/open');
  assert.ok(childOpenCall && childOpenCall.body, 'expected child /shell/api/tabs/open call');
  assert.strictEqual(childOpenCall.body.tabId, '', 'child boot with __new__ sentinel must send tabId === "" (never cloned parent_app_1)');
  assert.strictEqual(childOpenCall.body.url, FRESH_HASH_U, 'child boot must preserve #/whisper fragment without &__t=__new__');
  assert.ok(childHashApp.replaceHistory.length >= 1, 'child boot must call history.replaceState');
  assert.strictEqual(childHashApp.replaceHistory[0], '/@' + FRESH_HASH_U, 'boot replaceState must strip &__t=__new__ and preserve #/whisper');
  assert.strictEqual(childHashApp.loc.pathname + childHashApp.loc.search + childHashApp.loc.hash, '/@' + FRESH_HASH_U);
  assert.strictEqual(childHashApp.loc.hash, '#/whisper');
  assert.strictEqual(clonedChildStore.getItem('ange_chrome_shell_tab_id_v1'), 'child_app_2', 'child sessionStorage must bind to newly created child tabId');

  // Also verify plain #__t=__new__ child tab boot strips #__t=__new__ completely while purging cloned sessionStorage
  const clonedPlainStore = makeStorage({ ange_chrome_shell_tab_id_v1: 'parent_app_1' });
  const childPlainApp = runShell('app', '/@' + FRESH_U1 + '#__t=__new__', clonedPlainStore, (reqBody) => ({
    ok: true, tabId: 'child_app_3', url: reqBody.url, title: 'BV1', chromeTopBarPx: 0, chromeOuterHeight: 1080, chromeInnerHeight: 1080,
  }));
  childPlainApp.resolveOpen();
  await new Promise((r) => setTimeout(r, 25));
  const plainOpenCall = childPlainApp.fetchCalls.find((c) => c.path === '/shell/api/tabs/open');
  assert.strictEqual(plainOpenCall.body.tabId, '');
  assert.strictEqual(plainOpenCall.body.url, FRESH_U1);
  assert.strictEqual(childPlainApp.replaceHistory[0], '/@' + FRESH_U1);
  assert.strictEqual(childPlainApp.loc.hash, '');
  assert.strictEqual(clonedPlainStore.getItem('ange_chrome_shell_tab_id_v1'), 'child_app_3');

  // Blocked popup fallback -> calls /shell/api/tabs/app_1/navigate and updates address bar to /@<FRESH_U2>
  app1.setAllowHostPopup(false);
  app1.getES().emit('popup', { type: 'popup', tabId: '', url: FRESH_U2, openMode: 'fresh' });
  await new Promise((r) => setTimeout(r, 25));
  const navCall = app1.fetchCalls.find((c) => c.path === '/shell/api/tabs/app_1/navigate');
  assert.ok(navCall && navCall.body && navCall.body.url === FRESH_U2, 'blocked fresh popup must fall back to navigateCurrent');
  assert.strictEqual(app1.loc.pathname, '/@' + FRESH_U2);
})().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command(nodePath, "-e", harness)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("Node test of shell.html app-mode first-paint & sessionStorage isolation failed: %v\n%s", runErr, string(out))
	}
}

func TestContainerAppLauncherPythonDaemonAuthLoopbackBlankAndLaunchApp(t *testing.T) {
	const secretToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	// Part A: Verify Go cdp.Client.CreateAppWindowTab over in-memory testpipe (sandbox-safe, zero TCP bind).
	var activatedMu sync.Mutex
	var activatedIDs []string

	cdpPipe := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/json/activate/") {
			activatedMu.Lock()
			activatedIDs = append(activatedIDs, strings.TrimPrefix(r.URL.Path, "/json/activate/"))
			activatedMu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "Target activated")
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer cdpPipe.Close()

	launcherPipe := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/launch-app" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get(cdp.AppLauncherTokenHeader) != secretToken {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":"forbidden"}`)
			return
		}
		var reqBody struct {
			Nonce string `json:"nonce"`
			Theme string `json:"theme"`
		}
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil || len(reqBody.Nonce) != 32 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		blankU := (&url.URL{
			Scheme:   "http",
			Host:     "127.0.0.1:9224",
			Path:     "/blank",
			RawQuery: "n=" + reqBody.Nonce + "&theme=" + reqBody.Theme,
		}).String()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"tabId": "target_app_pipe_1",
			"url":   blankU,
			"title": "about:blank",
		})
	}))
	defer launcherPipe.Close()

	dialFn := func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case "ange-chrome-u-app:9223":
			return cdpPipe.Listener.DialContext(ctx, network, addr)
		case "ange-chrome-u-app:9224":
			return launcherPipe.Listener.DialContext(ctx, network, addr)
		default:
			return nil, fmt.Errorf("unexpected dial address %s", addr)
		}
	}

	cdpCli := cdp.NewClientWithDialer("ange-chrome-u-app:9223", true, dialFn)
	if cdpCli.HasAppLauncher() {
		t.Fatal("expected HasAppLauncher() == false before SetAppLauncher")
	}
	if _, err := cdpCli.CreateAppWindowTab(context.Background(), "light"); err == nil {
		t.Fatal("expected CreateAppWindowTab error before SetAppLauncher")
	}

	// Wrong token -> HTTP 403 error
	cdpCli.SetAppLauncher("ange-chrome-u-app:9224", "wrong-token")
	if _, err := cdpCli.CreateAppWindowTab(context.Background(), "light"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected HTTP 403 error with wrong token, got %v", err)
	}

	// Valid token -> creates app window tab and activates it via CDP
	cdpCli.SetAppLauncher("ange-chrome-u-app:9224", secretToken)
	createdTab, err := cdpCli.CreateAppWindowTab(context.Background(), "light")
	if err != nil {
		t.Fatalf("cdp.Client.CreateAppWindowTab failed: %v", err)
	}
	if createdTab.ID != "target_app_pipe_1" || !cdp.IsAppLauncherBlankURL(createdTab.URL) || !strings.Contains(createdTab.URL, "theme=light") {
		t.Fatalf("unexpected CreateAppWindowTab result: %+v", createdTab)
	}
	activatedMu.Lock()
	gotActivated := append([]string(nil), activatedIDs...)
	activatedMu.Unlock()
	if len(gotActivated) != 1 || gotActivated[0] != "target_app_pipe_1" {
		t.Fatalf("expected ActivateTab(target_app_pipe_1), got %v", gotActivated)
	}

	// Part B: Extract and execute production ange-app-launcher.py via AF_UNIX socket.socketpair() (zero TCP bind).
	scriptBytes, err := os.ReadFile(filepath.Join("..", "..", "deploy", "init", "20-chrome-keepalive.sh"))
	if err != nil {
		t.Fatalf("ReadFile 20-chrome-keepalive.sh: %v", err)
	}
	scriptText := string(scriptBytes)
	const beginMarker = "# BEGIN_ANGE_APP_LAUNCHER_PY\n"
	const endMarker = "# END_ANGE_APP_LAUNCHER_PY"
	bIdx := strings.Index(scriptText, beginMarker)
	eIdx := strings.Index(scriptText, endMarker)
	if bIdx < 0 || eIdx <= bIdx {
		t.Fatal("failed to locate app launcher Python markers in 20-chrome-keepalive.sh")
	}
	pyCode := scriptText[bIdx+len(beginMarker) : eIdx]

	pyPath := findWorkingPython3()
	if pyPath == "" {
		t.Skip("working python3 not found on PATH")
	}

	tmpDir := t.TempDir()
	launcherPyPath := filepath.Join(tmpDir, "ange-app-launcher.py")
	if err := os.WriteFile(launcherPyPath, []byte(pyCode), 0o755); err != nil {
		t.Fatalf("WriteFile ange-app-launcher.py: %v", err)
	}
	if out, cErr := exec.Command(pyPath, "-m", "py_compile", launcherPyPath).CombinedOutput(); cErr != nil {
		t.Fatalf("python3 -m py_compile ange-app-launcher.py failed: %v\n%s", cErr, string(out))
	}

	targetsFile := filepath.Join(tmpDir, "targets.jsonl")
	chromeInvocationsFile := filepath.Join(tmpDir, "chrome-invocations.jsonl")
	fakeChrome := filepath.Join(tmpDir, "fake-chrome")
	fakeChromeCode := `#!/usr/bin/env python3
import json, os, sys
args = sys.argv[1:]
app_url = ""
for a in args:
    if a.startswith("--app="):
        app_url = a[len("--app="):]
rec = {
    "args": args,
    "wayland": os.environ.get("WAYLAND_DISPLAY", ""),
    "xdg": os.environ.get("XDG_RUNTIME_DIR", ""),
    "home": os.environ.get("HOME", ""),
    "leaked_token": "APP_LAUNCHER_TOKEN" in os.environ,
}
with open(os.environ["FAKE_CHROME_LOG"], "a", encoding="utf-8") as f:
    f.write(json.dumps(rec) + "\n")
if app_url:
    t = {"id": "target_app_" + str(os.getpid()), "type": "page", "url": app_url, "title": "about:blank"}
    with open(os.environ["FAKE_TARGETS_FILE"], "a", encoding="utf-8") as f:
        f.write(json.dumps(t) + "\n")
sys.exit(0)
`
	if err := os.WriteFile(fakeChrome, []byte(fakeChromeCode), 0o755); err != nil {
		t.Fatalf("WriteFile fake-chrome: %v", err)
	}

	cfgFile := filepath.Join(tmpDir, ".ange-app-launcher.json")
	cfgRaw, _ := json.Marshal(map[string]any{"port": 9224, "token": secretToken})
	if err := os.WriteFile(cfgFile, cfgRaw, 0o600); err != nil {
		t.Fatalf("WriteFile launcher config: %v", err)
	}
	lockFile := filepath.Join(tmpDir, "launcher.lock")

	driverPy := `
import importlib.util
import io
import json
import os
import socket
import subprocess
import sys
import threading
import types

launcher_path = os.environ["TEST_LAUNCHER_PY"]
secret_token = os.environ["TEST_SECRET_TOKEN"]
targets_file = os.environ["FAKE_TARGETS_FILE"]
chrome_log = os.environ["FAKE_CHROME_LOG"]
lock_file = os.environ["ANGE_APP_LAUNCHER_LOCK_FILE"]

spec = importlib.util.spec_from_file_location("ange_app_launcher", launcher_path)
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)

# 1. Verify load_launcher_config() reads 0600 ANGE_APP_LAUNCHER_CONFIG file when env token is absent.
os.environ.pop("APP_LAUNCHER_PORT", None)
os.environ.pop("APP_LAUNCHER_TOKEN", None)
port, tok = mod.load_launcher_config()
assert port == 9224, f"unexpected port {port}"
assert tok == secret_token, f"unexpected token {tok}"

# 2. Verify build_chrome_desktop_env strips APP_LAUNCHER_TOKEN and sets Wayland desktop defaults.
os.environ["APP_LAUNCHER_TOKEN"] = secret_token
clean_env = mod.build_chrome_desktop_env({})
assert "APP_LAUNCHER_TOKEN" not in clean_env, "APP_LAUNCHER_TOKEN must be stripped from Chrome child env"
assert clean_env.get("WAYLAND_DISPLAY") != "", "expected WAYLAND_DISPLAY in child env"
assert clean_env.get("XDG_RUNTIME_DIR") != "", "expected XDG_RUNTIME_DIR in child env"

# 3. Verify fcntl.flock single-instance lock causes duplicate daemon launch to exit 0 immediately.
assert mod.acquire_single_instance_lock(lock_file) is True, "expected primary lock acquisition"
dup = subprocess.run([sys.executable, launcher_path], env=os.environ.copy(), timeout=3.0, capture_output=True)
assert dup.returncode == 0, f"duplicate instance must exit 0 on flock, got {dup.returncode}: {dup.stderr}"

# 4. Mock urllib.request.urlopen inside launcher module to read FAKE_TARGETS_FILE written by fake-chrome.
class FakeResp:
    def __init__(self, payload_bytes: bytes):
        self._b = payload_bytes
    def read(self, *_args):
        return self._b
    def __enter__(self):
        return self
    def __exit__(self, *exc):
        return False

cdp_online = True

def fake_urlopen(req, timeout=1.0):
    if not cdp_online:
        raise mod.urllib.error.URLError("connection refused")
    items = []
    if os.path.exists(targets_file):
        with open(targets_file, "r", encoding="utf-8") as f:
            for line in f:
                s = line.strip()
                if s:
                    items.append(json.loads(s))
    return FakeResp(json.dumps(items).encode("utf-8"))

mod.urllib.request.urlopen = fake_urlopen
handler_cls = mod.make_handler(9224, secret_token)
dummy_server = types.SimpleNamespace(server_name="localhost", server_port=9224)

def send_http(method: str, path: str, client_ip: str = "127.0.0.1", headers: dict | None = None, body: str = ""):
    s_client, s_server = socket.socketpair()
    body_bytes = body.encode("utf-8")
    hdr_lines = [f"{method} {path} HTTP/1.1", "Host: 127.0.0.1:9224", "Connection: close"]
    if body_bytes:
        hdr_lines.append(f"Content-Length: {len(body_bytes)}")
    for k, v in (headers or {}).items():
        hdr_lines.append(f"{k}: {v}")
    raw_req = ("\r\n".join(hdr_lines) + "\r\n\r\n").encode("utf-8") + body_bytes

    def run_server():
        try:
            handler_cls(s_server, (client_ip, 51234), dummy_server)
        finally:
            try:
                s_server.close()
            except OSError:
                pass

    t = threading.Thread(target=run_server)
    t.start()
    s_client.sendall(raw_req)
    try:
        s_client.shutdown(socket.SHUT_WR)
    except OSError:
        pass
    chunks = []
    while True:
        data = s_client.recv(65536)
        if not data:
            break
        chunks.append(data)
    s_client.close()
    t.join(timeout=5.0)
    raw_resp = b"".join(chunks).decode("utf-8", "replace")
    head, _, resp_body = raw_resp.partition("\r\n\r\n")
    status_code = int(head.splitlines()[0].split()[1])
    return status_code, resp_body

# 4a. Non-loopback GET /blank MUST return 403 Forbidden; loopback 127.0.0.1 and ::1 return 200 themed HTML.
code, _ = send_http("GET", "/blank?n=test1234&theme=light", client_ip="10.0.0.8")
assert code == 403, f"expected 403 for non-loopback /blank, got {code}"

code, body_light = send_http("GET", "/blank?n=test1234&theme=light", client_ip="127.0.0.1")
assert code == 200 and "#ffffff" in body_light, f"expected 200 light /blank, got {code} {body_light}"

code, body_dark = send_http("GET", "/blank?n=test1234&theme=dark", client_ip="::1")
assert code == 200 and "#0f1115" in body_dark, f"expected 200 dark /blank on ::1, got {code} {body_dark}"

# 4b. Unauthenticated or wrong-token /health & /launch-app MUST return 403 Forbidden.
for hdrs in ({}, {"X-AnGe-Launcher-Token": "wrong-token"}):
    c_h, _ = send_http("GET", "/health", headers=hdrs)
    assert c_h == 403, f"expected 403 on /health with {hdrs}, got {c_h}"
    c_l, _ = send_http("POST", "/launch-app", headers=hdrs, body='{"nonce":"validnonce1234"}')
    assert c_l == 403, f"expected 403 on /launch-app with {hdrs}, got {c_l}"

#Authenticated /health returns 200 {"ok":true}.
c_ok, b_ok = send_http("GET", "/health", headers={"X-AnGe-Launcher-Token": secret_token})
assert c_ok == 200 and json.loads(b_ok).get("ok") is True, f"unexpected /health: {c_ok} {b_ok}"

# 4c. Command injection / invalid nonce MUST return 400 Bad Request without spawning Chrome.
c_bad, _ = send_http(
    "POST",
    "/launch-app",
    headers={"X-AnGe-Launcher-Token": secret_token, "Content-Type": "application/json"},
    body='{"nonce":"bad;whoami"}',
)
assert c_bad == 400, f"expected 400 on invalid nonce, got {c_bad}"
assert not os.path.exists(chrome_log), "fake-chrome must NOT be spawned on invalid nonce"

# 4c-2. When main Chrome CDP (/json/list) is unreachable, POST /launch-app MUST return HTTP 503 chrome_not_running without spawning fake-chrome!
cdp_online = False
c_down, b_down = send_http(
    "POST",
    "/launch-app",
    headers={"X-AnGe-Launcher-Token": secret_token, "Content-Type": "application/json"},
    body='{"nonce":"validnonce503check","theme":"dark"}',
)
cdp_online = True
assert c_down == 503, f"expected 503 when CDP is unreachable, got {c_down}: {b_down}"
assert json.loads(b_down).get("error") == "chrome_not_running", f"unexpected 503 payload: {b_down}"
assert not os.path.exists(chrome_log), "fake-chrome must NEVER be spawned when main Chrome CDP is unreachable"

# 4d. Valid POST /launch-app spawns fake-chrome with --ozone-platform=wayland & --app=..., strips token, and polls CDP target.
c_app, b_app = send_http(
    "POST",
    "/launch-app",
    headers={"X-AnGe-Launcher-Token": secret_token, "Content-Type": "application/json"},
    body='{"nonce":"validnonce123456","theme":"dark"}',
)
assert c_app == 200, f"expected 200 from /launch-app, got {c_app}: {b_app}"
parsed = json.loads(b_app)
assert parsed["tabId"].startswith("target_app_"), f"unexpected tabId: {parsed}"
assert "/blank?n=validnonce123456&theme=dark" in parsed["url"], f"unexpected url: {parsed}"

with open(chrome_log, "r", encoding="utf-8") as f:
    inv = json.loads(f.readline())
assert inv["leaked_token"] is False, "APP_LAUNCHER_TOKEN leaked into spawned Chrome environment"
joined_args = " ".join(inv["args"])
for flag in ("--no-sandbox", "--user-data-dir=/config/chrome-profile", "--ozone-platform=wayland", "--start-maximized", "--app="):
    assert flag in joined_args, f"missing {flag} in Chrome args: {inv['args']}"
`

	driverCmd := exec.Command(pyPath, "-c", driverPy)
	driverCmd.Env = append(os.Environ(),
		"TEST_LAUNCHER_PY="+launcherPyPath,
		"TEST_SECRET_TOKEN="+secretToken,
		"ANGE_APP_LAUNCHER_CONFIG="+cfgFile,
		"ANGE_APP_LAUNCHER_LOCK_FILE="+lockFile,
		"ANGE_APP_LAUNCHER_CHROME_BIN="+fakeChrome,
		"FAKE_CHROME_LOG="+chromeInvocationsFile,
		"FAKE_TARGETS_FILE="+targetsFile,
	)
	if out, runErr := driverCmd.CombinedOutput(); runErr != nil {
		t.Fatalf("ange-app-launcher.py socketpair verification failed: %v\n%s", runErr, string(out))
	}
}

func TestAllInjectedAndInlineJSSnippetsPassNodeSyntaxCheck(t *testing.T) {
	var nodeBin string
	if p, err := exec.LookPath("node"); err == nil && p != "" {
		nodeBin = p
	} else if home, err := os.UserHomeDir(); err == nil && home != "" {
		c := filepath.Join(home, ".local", "bin", "node")
		if fi, sErr := os.Stat(c); sErr == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			nodeBin = c
		}
	}
	if nodeBin == "" {
		t.Skip("node not found on PATH")
	}

	st, err := store.Open(store.Options{
		DataDir:       t.TempDir(),
		EnvAPISecret:  strings.Repeat("J", 32),
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		DataDir:             t.TempDir(),
		Driver:              config.DriverSelkies,
		PoolEnabled:         true,
		PoolNetwork:         "ange-chrome-net",
		MaxActiveBrowsers:   2,
		BrowserTemplate:     config.DefaultBrowserTemplateConfig(),
		StopTimeout:         5 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          time.Hour,
		KeepAliveMaxMin:     60,
		ProbeMaxConcurrency: 2,
	}
	pool, err := lifecycle.NewPoolManager(lifecycle.PoolOptions{
		Config: cfg,
		Docker: noopPoolDocker{},
		Store:  st,
	})
	if err != nil {
		t.Fatalf("NewPoolManager: %v", err)
	}
	defer pool.Close()

	srv, err := New(Dependencies{
		Config: cfg,
		Pool:   pool,
		Store:  st,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	immReq := httptest.NewRequest(http.MethodGet, "/_s/", nil)
	immReq = immReq.WithContext(proxy.WithImmersiveStream(immReq.Context(), true))
	headSnippet := srv.buildSelkiesHeadSnippet(immReq)
	const sOpen = `<script data-ange-inject="1">`
	const sClose = `</script>`
	hStart := strings.Index(headSnippet, sOpen)
	hEnd := strings.LastIndex(headSnippet, sClose)
	if hStart < 0 || hEnd <= hStart {
		t.Fatalf("missing injected <script> in Selkies head snippet")
	}
	headJS := headSnippet[hStart+len(sOpen) : hEnd]

	shellRaw, err := os.ReadFile(filepath.Join("..", "web", "templates", "shell.html"))
	if err != nil {
		t.Fatalf("ReadFile shell.html: %v", err)
	}
	shellStr := string(shellRaw)
	shStart := strings.Index(shellStr, "<script>")
	shEnd := strings.LastIndex(shellStr, "</script>")
	if shStart < 0 || shEnd <= shStart {
		t.Fatal("missing inline <script> in shell.html")
	}
	shellJS := shellStr[shStart+len("<script>") : shEnd]

	snippets := []struct {
		name string
		code string
	}{
		{"shell.html inline script", shellJS},
		{"cdp.AppLinkInterceptScript", cdp.AppLinkInterceptScript()},
		{"cdp.BuildTabMediaGateJS", cdp.BuildTabMediaGateJS("gate_tok_syntax_check")},
		{"cdp.BuildTabMediaGateDisarmJS", cdp.BuildTabMediaGateDisarmJS()},
		{"buildAudioUnlockAndControlJS", buildAudioUnlockAndControlJS()},
		{"buildNativeCursorMapperJS", buildNativeCursorMapperJS()},
		{"buildSelkiesFrameSyncJS", buildSelkiesFrameSyncJS()},
		{"buildDeviceReporterAndTouchGuardJS", buildDeviceReporterAndTouchGuardJS()},
		{"buildImmersiveStreamGuardsJS(fullscreen)", srv.buildImmersiveStreamGuardsJS(immReq, store.ImmersiveMethodFullscreen)},
		{"buildImmersiveStreamGuardsJS(app)", srv.buildImmersiveStreamGuardsJS(immReq, store.ImmersiveMethodApp)},
		{"buildSelkiesHeadSnippet full script", headJS},
	}

	tmpDir := t.TempDir()
	for i, item := range snippets {
		p := filepath.Join(tmpDir, fmt.Sprintf("snippet_%d.js", i))
		if wErr := os.WriteFile(p, []byte(item.code), 0o600); wErr != nil {
			t.Fatalf("WriteFile(%s): %v", item.name, wErr)
		}
		if out, cErr := exec.Command(nodeBin, "--check", p).CombinedOutput(); cErr != nil {
			t.Fatalf("node --check failed for %s: %v\n%s", item.name, cErr, string(out))
		}
	}
}

func TestDeployInitScriptsExecutablePermissions(t *testing.T) {
	initDir := filepath.Join("..", "..", "deploy", "init")
	scripts, err := filepath.Glob(filepath.Join(initDir, "*.sh"))
	if err != nil {
		t.Fatalf("Glob deploy/init/*.sh: %v", err)
	}
	if len(scripts) < 2 {
		t.Fatalf("expected at least 2 scripts in deploy/init, got %v", scripts)
	}
	required := map[string]bool{
		"10-clean-chrome-locks.sh": false,
		"20-chrome-keepalive.sh":   false,
	}
	for _, sp := range scripts {
		fi, statErr := os.Stat(sp)
		if statErr != nil {
			t.Fatalf("Stat(%s): %v", sp, statErr)
		}
		perm := fi.Mode().Perm()
		if perm&0o111 != 0o111 {
			t.Fatalf("deploy init script %s lacks executable permission bits (s6 custom-init will skip it!): mode=%04o", sp, perm)
		}
		base := filepath.Base(sp)
		if _, ok := required[base]; ok {
			required[base] = true
		}
	}
	for name, seen := range required {
		if !seen {
			t.Fatalf("missing required deploy/init script %s", name)
		}
	}
}

func TestAppWindowLinkInterceptSSRFModeHotSwitchAndTransientMetricsSettleRetry(t *testing.T) {
	const apiSecret = "app-link-ssrf-and-settle-retry-secret-2026"
	homeURL := makeTestAddr("https", "example.com", "/home")
	videoURL := makeTestAddr("https", "example.com", "/video/BV1test")
	privateURL := makeTestAddr("http", "192.168.1.25", "/internal")
	fallbackURL := makeTestAddr("https", "example.com", "/fallback-settle")

	mockDebuggerAddr := makeTestAddr("ws", "127.0.0.1:9222", "/devtools/browser/mock")
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Browser":"Chrome/159.0","webSocketDebuggerUrl":"`+mockDebuggerAddr+`"}`)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head></head><body>ok</body></html>`)
	}))
	defer upstream.Close()

	ctrl := &fakeAppWindowTabController{
		fakeMediaGateTabController: fakeMediaGateTabController{
			fakeMediaTabController: fakeMediaTabController{
				fakeTabController: fakeTabController{
					tabs: []cdp.TabInfo{
						{ID: "legacy_blank_a", URL: "about:blank", Title: "about:blank"},
						{ID: "legacy_newtab_b", URL: "chrome://newtab/", Title: "New Tab"},
					},
				},
			},
		},
		launcherReady:        true,
		transientMetricsLeft: make(map[string]int),
	}

	cfg := &config.Config{
		Listen:           "127.0.0.1:0",
		DataDir:          t.TempDir(),
		Driver:           config.DriverSelkies,
		UpstreamAddr:     upstream.HostPort,
		TargetContainer:  "ange-chrome-browser",
		APISecret:        apiSecret,
		InsecureCookie:   true,
		SessionTTL:       time.Hour,
		IdleTimeout:      15 * time.Minute,
		DisconnectGrace:  60 * time.Second,
		WakingTimeout:    5 * time.Second,
		KeepAliveMaxMin:  360,
		AllowPrivateURLs: false,
		DefaultUIMode:    config.UIModeImmersive,
	}
	st, err := store.Open(store.Options{
		DataDir:       cfg.DataDir,
		EnvAPISecret:  apiSecret,
		FlushInterval: time.Hour,
		DefaultSettings: store.RuntimeSettings{
			IdleTimeoutMin:     15,
			DisconnectGraceSec: 60,
			KeepAliveMaxMin:    360,
			AllowPrivateURLs:   false,
			DefaultUIMode:      store.UIModeImmersive,
			ImmersiveMethod:    store.ImmersiveMethodApp,
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	drv, err := driver.NewForEndpoint(config.DriverSelkies, upstream.HostPort, upstream.HostPort, "", "", upstream.Listener.DialContext)
	if err != nil {
		t.Fatalf("driver.NewForEndpoint: %v", err)
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}
	px, err := proxy.New(drv, proxy.Hooks{Dial: upstream.Listener.DialContext})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config:    cfg,
		Store:     st,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	tkRaw, _ := json.Marshal(map[string]any{"targetUrl": homeURL, "uiMode": "immersive", "theme": "light"})
	tkReq := httptest.NewRequest(http.MethodPost, "/api/v1/tickets", bytes.NewReader(tkRaw))
	tkReq.Header.Set("Authorization", "Bearer "+apiSecret)
	tkReq.Header.Set("Content-Type", "application/json")
	tkRec := httptest.NewRecorder()
	srv.ServeHTTP(tkRec, tkReq)
	var tkOut struct {
		LaunchPath string `json:"launchPath"`
	}
	_ = json.Unmarshal(tkRec.Body.Bytes(), &tkOut)
	lRec := httptest.NewRecorder()
	srv.ServeHTTP(lRec, httptest.NewRequest(http.MethodGet, tkOut.LaunchPath, nil))
	cookies := lRec.Result().Cookies()

	doShellPost := func(path string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(ShellCSRFHeader, "1")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Both legacy regular placeholders (about:blank + chrome://newtab/) are synchronously swept BEFORE /open returns,
	// and AppLinkInterceptor is automatically enabled.
	openRec := doShellPost("/shell/api/tabs/open", map[string]string{"url": homeURL, "theme": "light"})
	if openRec.Code != http.StatusOK {
		t.Fatalf("open code=%d body=%s", openRec.Code, openRec.Body.String())
	}
	if pages, _ := ctrl.ListTabs(context.Background()); len(pages) != 1 || pages[0].ID != "app_tab_1" {
		t.Fatalf("expected both legacy regular placeholders synchronously closed before /open return, got %+v", pages)
	}
	ctrl.appMu.Lock()
	interceptOn := ctrl.linkInterceptEnabled
	ctrl.appMu.Unlock()
	if !interceptOn {
		t.Fatal("expected AppLinkInterceptor enabled in immersive+app mode")
	}

	probeReq := httptest.NewRequest(http.MethodGet, "/@", nil)
	for _, c := range cookies {
		probeReq.AddCookie(c)
	}
	sessClaims, claimErr := srv.sess.VerifyRequest(probeReq)
	if claimErr != nil {
		t.Fatalf("VerifyRequest: %v", claimErr)
	}
	wsRT, rtErr := srv.runtimeForSession(sessClaims)
	if rtErr != nil || wsRT == nil || wsRT.tabs == nil {
		t.Fatalf("runtimeForSession: %v", rtErr)
	}
	wsReg := wsRT.tabs
	_, chSSE, unsubSSE := wsReg.Subscribe("app_tab_1")
	defer unsubSSE()

	// 2. SSRF / scheme defense: javascript: and private LAN URL (AllowPrivateURLs=false) MUST be dropped!
	ctrl.emitAppLink("app_tab_1", "javascript:alert(1)")
	ctrl.emitAppLink("app_tab_1", privateURL)
	for {
		select {
		case ev := <-chSSE:
			if ev.Type == "popup" {
				t.Fatalf("SSRF/scheme-blocked URL must never broadcast popup event, got %+v", ev)
			}
		default:
			goto checkedSSRF
		}
	}
checkedSSRF:

	// 3. Pure-navigation target=_blank link emits {type:"popup", tabId:"", url:videoURL, openMode:"fresh"} and deduplicates within 250ms!
	ctrl.emitAppLink("app_tab_1", videoURL)
	ctrl.emitAppLink("app_tab_1", videoURL) // duplicate within 250ms
	waitPopupDeadline := time.After(time.Second)
	gotFreshPopup := false
	for !gotFreshPopup {
		select {
		case ev := <-chSSE:
			if ev.Type != "popup" {
				continue
			}
			if ev.TabID != "" || ev.URL != videoURL || ev.OpenMode != "fresh" {
				t.Fatalf("unexpected fresh app link popup event: %+v", ev)
			}
			gotFreshPopup = true
		case <-waitPopupDeadline:
			t.Fatal("timed out waiting for openMode=fresh SSE popup")
		}
	}
	for {
		select {
		case dupEv := <-chSSE:
			if dupEv.Type == "popup" {
				t.Fatalf("duplicate app link within 250ms must be suppressed, got %+v", dupEv)
			}
		default:
			goto checkedDedup
		}
	}
checkedDedup:

	// 4. Mode hot-switch app -> crop immediately disables AppLinkInterceptor; crop -> app re-enables it.
	curSettings := st.GetSettings()
	curSettings.ImmersiveMethod = store.ImmersiveMethodCrop
	_, _ = st.UpdateSettings(curSettings, "admin")
	srv.hotSwitchImmersiveWorkspaces(context.Background(), wsRT.id.Namespace)
	ctrl.appMu.Lock()
	disabledAfterCrop := !ctrl.linkInterceptEnabled && ctrl.linkInterceptDisableCnt > 0
	ctrl.appMu.Unlock()
	if !disabledAfterCrop {
		t.Fatal("expected hot-switching immersiveMethod app -> crop to disable AppLinkInterceptor")
	}

	curSettings.ImmersiveMethod = store.ImmersiveMethodApp
	_, _ = st.UpdateSettings(curSettings, "admin")
	srv.hotSwitchImmersiveWorkspaces(context.Background(), wsRT.id.Namespace)
	ctrl.appMu.Lock()
	reenabledAfterApp := ctrl.linkInterceptEnabled
	ctrl.appMu.Unlock()
	if !reenabledAfterApp {
		t.Fatal("expected hot-switching immersiveMethod crop -> app to re-enable AppLinkInterceptor")
	}

	// 5. ensureAppWindowMetrics transient settle retry: fallback regular tab hitting ErrTransientViewportMetrics twice
	// during normal -> maximized transition retries and returns chromeTopBarPx=87 (never 0!) on first /open response.
	ctrl.appMu.Lock()
	ctrl.failLaunch = true
	ctrl.transientMetricsLeft["tab_1"] = 2
	ctrl.appMu.Unlock()

	fbRec := doShellPost("/shell/api/tabs/open", map[string]string{"url": fallbackURL})
	if fbRec.Code != http.StatusOK {
		t.Fatalf("fallback settle open failed: code=%d body=%s", fbRec.Code, fbRec.Body.String())
	}
	var fbOut struct {
		TabID             string `json:"tabId"`
		ChromeTopBarPx    int    `json:"chromeTopBarPx"`
		ChromeOuterHeight int    `json:"chromeOuterHeight"`
		ChromeInnerHeight int    `json:"chromeInnerHeight"`
	}
	_ = json.Unmarshal(fbRec.Body.Bytes(), &fbOut)
	if fbOut.TabID != "tab_1" || fbOut.ChromeTopBarPx != 87 || fbOut.ChromeOuterHeight != 1080 || fbOut.ChromeInnerHeight != 993 {
		t.Fatalf("expected ensureAppWindowMetrics retry after ErrTransientViewportMetrics to return chromeTopBarPx=87, got %+v", fbOut)
	}
}

func TestConcurrentAsyncCloseTabNeverDropsChromeToZeroTabsInAppMode(t *testing.T) {
	const apiSecret = "async-close-tab-race-test-secret-2026"
	siteA := makeTestAddr("https", "example.com", "/tab-a")
	siteB := makeTestAddr("https", "example.com", "/tab-b")
	orphanSite := makeTestAddr("https", "example.com", "/orphan-c")

	mockDebuggerAddr := makeTestAddr("ws", "127.0.0.1:9222", "/devtools/browser/mock")
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Browser":"Chrome/159.0","webSocketDebuggerUrl":"`+mockDebuggerAddr+`"}`)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head></head><body>ok</body></html>`)
	}))
	defer upstream.Close()

	ctrl := &fakeAppWindowTabController{
		fakeMediaGateTabController: fakeMediaGateTabController{
			fakeMediaTabController: fakeMediaTabController{
				fakeTabController: fakeTabController{
					tabs: []cdp.TabInfo{{ID: "boot_blank", URL: "about:blank", Title: "about:blank"}},
				},
			},
		},
		launcherReady:  true,
		asyncCloseHold: make(map[string]bool),
	}

	cfg := &config.Config{
		Listen:           "127.0.0.1:0",
		DataDir:          t.TempDir(),
		Driver:           config.DriverSelkies,
		UpstreamAddr:     upstream.HostPort,
		TargetContainer:  "ange-chrome-browser",
		APISecret:        apiSecret,
		InsecureCookie:   true,
		SessionTTL:       time.Hour,
		IdleTimeout:      15 * time.Minute,
		DisconnectGrace:  60 * time.Second,
		WakingTimeout:    5 * time.Second,
		KeepAliveMaxMin:  360,
		AllowPrivateURLs: true,
		DefaultUIMode:    config.UIModeImmersive,
	}
	st, err := store.Open(store.Options{
		DataDir:       cfg.DataDir,
		EnvAPISecret:  apiSecret,
		FlushInterval: time.Hour,
		DefaultSettings: store.RuntimeSettings{
			IdleTimeoutMin:     15,
			DisconnectGraceSec: 60,
			KeepAliveMaxMin:    360,
			AllowPrivateURLs:   true,
			DefaultUIMode:      store.UIModeImmersive,
			ImmersiveMethod:    store.ImmersiveMethodApp,
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	drv, err := driver.NewForEndpoint(config.DriverSelkies, upstream.HostPort, upstream.HostPort, "", "", upstream.Listener.DialContext)
	if err != nil {
		t.Fatalf("driver.NewForEndpoint: %v", err)
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}
	px, err := proxy.New(drv, proxy.Hooks{Dial: upstream.Listener.DialContext})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config:    cfg,
		Store:     st,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.tabs.closeGrace = 25 * time.Millisecond

	tkRaw, _ := json.Marshal(map[string]any{"targetUrl": siteA, "uiMode": "immersive", "theme": "dark"})
	tkReq := httptest.NewRequest(http.MethodPost, "/api/v1/tickets", bytes.NewReader(tkRaw))
	tkReq.Header.Set("Authorization", "Bearer "+apiSecret)
	tkReq.Header.Set("Content-Type", "application/json")
	tkRec := httptest.NewRecorder()
	srv.ServeHTTP(tkRec, tkReq)
	var tkOut struct {
		LaunchPath string `json:"launchPath"`
	}
	_ = json.Unmarshal(tkRec.Body.Bytes(), &tkOut)
	lRec := httptest.NewRecorder()
	srv.ServeHTTP(lRec, httptest.NewRequest(http.MethodGet, tkOut.LaunchPath, nil))
	cookies := lRec.Result().Cookies()

	doShellPost := func(path string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(ShellCSRFHeader, "1")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Open two 0px --app tabs (app_tab_1 and app_tab_2).
	r1 := doShellPost("/shell/api/tabs/open", map[string]string{"url": siteA})
	r2 := doShellPost("/shell/api/tabs/open", map[string]string{"url": siteB})
	if r1.Code != http.StatusOK || r2.Code != http.StatusOK {
		t.Fatalf("open tabs failed: r1=%d r2=%d", r1.Code, r2.Code)
	}

	probeReq := httptest.NewRequest(http.MethodGet, "/@", nil)
	for _, c := range cookies {
		probeReq.AddCookie(c)
	}
	claims, _ := srv.sess.VerifyRequest(probeReq)
	wsRT, _ := srv.runtimeForSession(claims)
	wsReg := wsRT.tabs

	// Simulate Chrome 159 asynchronous /json/close/{id}: CloseTab returns 200 "Target is closing" immediately
	// while both app_tab_2 and app_tab_1 briefly remain visible in /json/list!
	ctrl.appMu.Lock()
	ctrl.asyncCloseHold["app_tab_2"] = true
	ctrl.asyncCloseHold["app_tab_1"] = true
	ctrl.appMu.Unlock()

	// Concurrently detach both tabs at the same millisecond.
	wsReg.Detach("app_tab_2")
	wsReg.Detach("app_tab_1")

	deadline := time.Now().Add(600 * time.Millisecond)
	for time.Now().Before(deadline) {
		wsReg.mu.Lock()
		nManaged := len(wsReg.tabs)
		wsReg.mu.Unlock()
		ctrl.appMu.Lock()
		seqNow := ctrl.appSeq
		ctrl.appMu.Unlock()
		if nManaged == 0 && seqNow >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Now Chrome finishes tearing down both asynchronously closed targets.
	ctrl.finishAsyncClose("app_tab_2")
	ctrl.finishAsyncClose("app_tab_1")

	remaining, _ := ctrl.ListTabs(context.Background())
	if len(remaining) != 1 || remaining[0].ID != "app_tab_3" || !cdp.IsAppLauncherBlankURL(remaining[0].URL) {
		t.Fatalf("expected 0px --app /blank placeholder app_tab_3 to keep Chrome alive despite async /json/close lag, remaining=%+v", remaining)
	}

	// Also verify sweepOrphanTabs counts surviving tabs excluding recentlyClosed async-closing pages:
	// Suppose app_tab_3 is marked closing asynchronously while an orphan page is swept.
	ctrl.appMu.Lock()
	ctrl.asyncCloseHold["app_tab_3"] = true
	ctrl.appMu.Unlock()
	wsReg.closeTabEnsuringPlaceholder(context.Background(), "app_tab_3") // creates app_tab_4, marks app_tab_3 in recentlyClosed
	ctrl.finishAsyncClose("app_tab_4")                                   // simulate only async-closing app_tab_3 + orphan_c in ListTabs
	ctrl.injectPopup("orphan_c", orphanSite, "Orphan")
	wsReg.sweepOrphanTabs(context.Background(), nil)
	ctrl.finishAsyncClose("app_tab_3")

	afterSweep, _ := ctrl.ListTabs(context.Background())
	if len(afterSweep) != 1 || !cdp.IsAppLauncherBlankURL(afterSweep[0].URL) {
		t.Fatalf("expected sweepOrphanTabs to spawn --app /blank placeholder when only peer in ListTabs was recentlyClosed, got %+v", afterSweep)
	}
}

func TestShellHTMLBorderlessVerticalBootOverlayDynamicLogoReducedMotionAndErrorState(t *testing.T) {
	shellBytes, err := os.ReadFile(filepath.Join("..", "web", "templates", "shell.html"))
	if err != nil {
		t.Fatalf("ReadFile shell.html: %v", err)
	}
	html := string(shellBytes)

	// 1. Dynamic /brand/logo.svg reference, zero hardcoded inline <svg>, zero legacy .boot-pill / .boot-dot / "页签..."
	if strings.Contains(strings.ToLower(html), "<svg") {
		t.Fatal("shell.html must reference /brand/logo.svg dynamically and NEVER hardcode inline <svg>")
	}
	for _, forbidden := range []string{"boot-pill", `class="boot-dot"`, ".boot-dot {", ".boot-dot{", "正在连接云浏览器页签"} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("shell.html still contains legacy boot capsule/copy %q", forbidden)
		}
	}
	for _, required := range []string{
		`id="boot-overlay"`,
		`class="boot-stage"`,
		`class="boot-logo"`,
		`src="/brand/logo.svg"`,
		`class="boot-text"`,
		`<div class="boot-brand">AnGe-Chrome</div>`,
		`<span id="boot-label">正在连接云浏览器</span>`,
		`class="boot-dots"`,
		`flex-direction: column`,
		`prefers-reduced-motion: reduce`,
		`#boot-overlay.is-error .boot-status`,
		`#boot-overlay.is-error .boot-dots`,
	} {
		if !strings.Contains(html, required) {
			t.Fatalf("shell.html missing required borderless boot-overlay snippet %q", required)
		}
	}

	// Verify 3-line vertical DOM order inside #boot-overlay: Logo (/brand/logo.svg) -> .boot-brand (AnGe-Chrome) -> #boot-label (正在连接云浏览器)
	bootIdx := strings.Index(html, `id="boot-overlay"`)
	launcherIdx := strings.Index(html, `id="launcher-overlay"`)
	if bootIdx < 0 || launcherIdx <= bootIdx {
		t.Fatal("failed to isolate #boot-overlay markup block in shell.html")
	}
	bootMarkup := html[bootIdx:launcherIdx]
	logoPos := strings.Index(bootMarkup, `src="/brand/logo.svg"`)
	brandPos := strings.Index(bootMarkup, `<div class="boot-brand">AnGe-Chrome</div>`)
	labelPos := strings.Index(bootMarkup, `<span id="boot-label">正在连接云浏览器</span>`)
	if logoPos < 0 || brandPos <= logoPos || labelPos <= brandPos {
		t.Fatalf("expected 3-line order Logo -> AnGe-Chrome -> 正在连接云浏览器 inside #boot-overlay, positions=(%d, %d, %d)", logoPos, brandPos, labelPos)
	}

	// 2. Verify boot() failure in Node VM adds .is-error onto #boot-overlay and updates #boot-label to error copy
	nodePath, lookErr := exec.LookPath("node")
	if lookErr != nil {
		t.Skip("node not found on PATH")
	}
	sStart := strings.Index(html, "<script>")
	sEnd := strings.LastIndex(html, "</script>")
	if sStart < 0 || sEnd <= sStart {
		t.Fatal("failed to extract inline <script> from shell.html")
	}
	jsJSON, _ := json.Marshal(html[sStart+len("<script>") : sEnd])

	harness := `
const assert = require('assert');
const vm = require('vm');
const inlineJS = ` + string(jsJSON) + `;
const ORIGIN_U = ['https:', '', 'mediahost'].join('/');
const SITE_U = ['https:', '', 'mediahost', 'news'].join('/');

const elements = {};
const makeEl = (id) => ({
  id,
  value: '',
  textContent: '',
  src: id === 'stream-frame' ? 'about:blank' : '',
  style: { top: '', height: '' },
  classList: {
    _s: new Set(),
    add(c) { this._s.add(c); },
    remove(c) { this._s.delete(c); },
    toggle(c, b) { if (b) this._s.add(c); else this._s.delete(c); },
    contains(c) { return this._s.has(c); },
  },
  getAttribute: (a) => (a === 'href' ? '/brand/logo.svg' : ''),
  addEventListener: () => {},
  focus: () => {},
  contentWindow: { postMessage: () => {}, open: () => null },
  parentNode: { replaceChild: () => {} },
});
['dynamic-favicon','stream-frame','boot-overlay','boot-label','launcher-overlay','launcher-form','launcher-input','toast-bar','toast-text'].forEach((id) => {
  elements[id] = makeEl(id);
});

const loc = { origin: ORIGIN_U, pathname: '/@' + SITE_U, search: '', hash: '' };
const ctx = {
  console, setTimeout, clearTimeout, URL,
  Blob: class { constructor(p) { this.raw = p.join(''); } },
  EventSource: class { addEventListener() {} close() {} },
  sessionStorage: { getItem: () => null, setItem: () => {}, removeItem: () => {} },
  history: { state: null, replaceState() {}, pushState() {} },
  navigator: { userAgent: 'Mozilla/5.0 Macintosh', platform: 'MacIntel', maxTouchPoints: 0, language: 'zh-CN', sendBeacon: () => true },
  document: {
    title: 'AnGe-Chrome',
    visibilityState: 'visible',
    head: { appendChild: () => {} },
    documentElement: makeEl('html'),
    getElementById: (id) => elements[id] || makeEl(id),
    createElement: (t) => makeEl(t),
    querySelectorAll: () => [],
    addEventListener: () => {},
  },
  fetch: async (p) => {
    if (p === '/shell/api/tabs/open') {
      return { status: 502, ok: false, json: async () => ({ error: 'wake_failed', message: 'upstream timeout' }) };
    }
    return { status: 200, ok: true, json: async () => ({ ok: true }) };
  },
};
ctx.window = { location: loc, innerHeight: 1080, devicePixelRatio: 2, open: () => null, close: () => {}, addEventListener: () => {} };
vm.runInNewContext(inlineJS, ctx);

(async () => {
  await new Promise((r) => setTimeout(r, 30));
  assert.strictEqual(elements['boot-overlay'].classList.contains('is-error'), true, 'boot() failure must add is-error class to #boot-overlay');
  assert.strictEqual(elements['boot-overlay'].classList.contains('hidden'), false, '#boot-overlay must remain visible on error');
  assert.ok(elements['boot-label'].textContent.indexOf('upstream timeout') !== -1, 'bootLabel must surface error message');
})().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command(nodePath, "-e", harness)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("Node VM boot-overlay error-state verification failed: %v\n%s", runErr, string(out))
	}
}

func TestAppWindowModeRefusesToHijackActiveParentTabOnClonedSessionStorage(t *testing.T) {
	const apiSecret = "anti-hijack-cloned-session-test-secret-2026"
	parentSite := makeTestAddr("https", "www.bilibili.example", "/")
	childSite := makeTestAddr("https", "message.bilibili.example", "/")
	inTabNavSite := makeTestAddr("https", "search.bilibili.example", "/")

	mockDebuggerAddr := makeTestAddr("ws", "127.0.0.1:9222", "/devtools/browser/mock")
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Browser":"Chrome/159.0","webSocketDebuggerUrl":"`+mockDebuggerAddr+`"}`)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head></head><body>ok</body></html>`)
	}))
	defer upstream.Close()

	ctrl := &fakeAppWindowTabController{
		fakeMediaGateTabController: fakeMediaGateTabController{
			fakeMediaTabController: fakeMediaTabController{
				fakeTabController: fakeTabController{
					tabs: []cdp.TabInfo{{ID: "boot_blank", URL: "about:blank", Title: "about:blank"}},
				},
			},
		},
		launcherReady:  true,
		asyncCloseHold: make(map[string]bool),
	}

	cfg := &config.Config{
		Listen:           "127.0.0.1:0",
		DataDir:          t.TempDir(),
		Driver:           config.DriverSelkies,
		UpstreamAddr:     upstream.HostPort,
		TargetContainer:  "ange-chrome-browser",
		APISecret:        apiSecret,
		InsecureCookie:   true,
		SessionTTL:       time.Hour,
		IdleTimeout:      15 * time.Minute,
		DisconnectGrace:  60 * time.Second,
		WakingTimeout:    5 * time.Second,
		KeepAliveMaxMin:  360,
		AllowPrivateURLs: true,
		DefaultUIMode:    config.UIModeImmersive,
	}
	st, err := store.Open(store.Options{
		DataDir:       cfg.DataDir,
		EnvAPISecret:  apiSecret,
		FlushInterval: time.Hour,
		DefaultSettings: store.RuntimeSettings{
			IdleTimeoutMin:     15,
			DisconnectGraceSec: 60,
			KeepAliveMaxMin:    360,
			AllowPrivateURLs:   true,
			DefaultUIMode:      store.UIModeImmersive,
			ImmersiveMethod:    store.ImmersiveMethodApp,
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	drv, err := driver.NewForEndpoint(config.DriverSelkies, upstream.HostPort, upstream.HostPort, "", "", upstream.Listener.DialContext)
	if err != nil {
		t.Fatalf("driver.NewForEndpoint: %v", err)
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}
	px, err := proxy.New(drv, proxy.Hooks{Dial: upstream.Listener.DialContext})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config:    cfg,
		Store:     st,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	tkRaw, _ := json.Marshal(map[string]any{"targetUrl": parentSite, "uiMode": "immersive", "theme": "dark"})
	tkReq := httptest.NewRequest(http.MethodPost, "/api/v1/tickets", bytes.NewReader(tkRaw))
	tkReq.Header.Set("Authorization", "Bearer "+apiSecret)
	tkReq.Header.Set("Content-Type", "application/json")
	tkRec := httptest.NewRecorder()
	srv.ServeHTTP(tkRec, tkReq)
	var tkOut struct {
		LaunchPath string `json:"launchPath"`
	}
	_ = json.Unmarshal(tkRec.Body.Bytes(), &tkOut)
	lRec := httptest.NewRecorder()
	srv.ServeHTTP(lRec, httptest.NewRequest(http.MethodGet, tkOut.LaunchPath, nil))
	cookies := lRec.Result().Cookies()

	doShellPost := func(path string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(ShellCSRFHeader, "1")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	type openTabResp struct {
		OK             bool   `json:"ok"`
		TabID          string `json:"tabId"`
		URL            string `json:"url"`
		ChromeTopBarPx *int   `json:"chromeTopBarPx"`
	}

	// 1. Open parent_app_1 (app_tab_1) at parentSite and attach an active SSE subscriber.
	r1 := doShellPost("/shell/api/tabs/open", map[string]string{"url": parentSite})
	if r1.Code != http.StatusOK {
		t.Fatalf("parent /shell/api/tabs/open status=%d body=%s", r1.Code, r1.Body.String())
	}
	var openParent openTabResp
	if err := json.Unmarshal(r1.Body.Bytes(), &openParent); err != nil {
		t.Fatalf("decode parent open: %v", err)
	}
	if openParent.TabID != "app_tab_1" || openParent.URL != parentSite {
		t.Fatalf("unexpected parent tab open response: %+v", openParent)
	}

	probeReq := httptest.NewRequest(http.MethodGet, "/@", nil)
	for _, c := range cookies {
		probeReq.AddCookie(c)
	}
	claims, _ := srv.sess.VerifyRequest(probeReq)
	wsRT, _ := srv.runtimeForSession(claims)
	wsReg := wsRT.tabs

	_, _, unsubParent := wsReg.Subscribe(openParent.TabID)
	defer unsubParent()

	// 2. Simulate cloned sessionStorage (e.g., Duplicate Tab or missing sentinel) sending parent's tabId with a different URL
	// while parent has active SSE subscription and !detachPending:
	// Server MUST refuse to hijack/navigate app_tab_1 and instead spawn independent 0px app_tab_2!
	r2 := doShellPost("/shell/api/tabs/open", map[string]string{
		"tabId": openParent.TabID,
		"url":   childSite,
	})
	if r2.Code != http.StatusOK {
		t.Fatalf("child /shell/api/tabs/open status=%d body=%s", r2.Code, r2.Body.String())
	}
	var openChild openTabResp
	if err := json.Unmarshal(r2.Body.Bytes(), &openChild); err != nil {
		t.Fatalf("decode child open: %v", err)
	}
	if openChild.TabID == openParent.TabID || openChild.TabID != "app_tab_2" {
		t.Fatalf("expected new independent 0px app_tab_2 instead of hijacking %s, got %+v", openParent.TabID, openChild)
	}
	if openChild.URL != childSite {
		t.Fatalf("expected child tab URL %q, got %q", childSite, openChild.URL)
	}
	if openChild.ChromeTopBarPx == nil || *openChild.ChromeTopBarPx != 0 {
		t.Fatalf("expected child 0px --app metrics, got %+v", openChild.ChromeTopBarPx)
	}

	// Verify parent cloud tab URL remained untouched at parentSite!
	liveTabs, _ := ctrl.ListTabs(context.Background())
	foundParent := false
	foundChild := false
	for _, lt := range liveTabs {
		if lt.ID == openParent.TabID {
			foundParent = true
			if lt.URL != parentSite {
				t.Fatalf("parent cloud tab %s was hijacked! expected URL %q, got %q", lt.ID, parentSite, lt.URL)
			}
		}
		if lt.ID == openChild.TabID {
			foundChild = true
			if lt.URL != childSite {
				t.Fatalf("child cloud tab %s expected URL %q, got %q", lt.ID, childSite, lt.URL)
			}
		}
	}
	if !foundParent || !foundChild {
		t.Fatalf("expected both parent (%s) and child (%s) tabs alive, got %+v", openParent.TabID, openChild.TabID, liveTabs)
	}

	// 3. Verify legitimate same-URL re-attach and detached in-tab address bar navigation remain unaffected.
	rSame := doShellPost("/shell/api/tabs/open", map[string]string{
		"tabId": openParent.TabID,
		"url":   parentSite,
	})
	var openSame openTabResp
	_ = json.Unmarshal(rSame.Body.Bytes(), &openSame)
	if openSame.TabID != openParent.TabID {
		t.Fatalf("same-URL re-attach must keep parent tab %s, got %s", openParent.TabID, openSame.TabID)
	}

	unsubParent()
	wsReg.Detach(openParent.TabID)
	rDetachedNav := doShellPost("/shell/api/tabs/open", map[string]string{
		"tabId": openParent.TabID,
		"url":   inTabNavSite,
	})
	var openDetachedNav openTabResp
	_ = json.Unmarshal(rDetachedNav.Body.Bytes(), &openDetachedNav)
	if openDetachedNav.TabID != openParent.TabID || openDetachedNav.URL != inTabNavSite {
		t.Fatalf("same-tab navigation after pagehide/Detach must reuse %s -> %q, got %+v", openParent.TabID, inTabNavSite, openDetachedNav)
	}
}

func TestAppToCropHotSwitchPlaceholderReplacementAndMixedWindowMetricsIsolation(t *testing.T) {
	const apiSecret = "app-to-crop-hotswitch-metrics-isolation-secret-2026"
	siteApp1 := makeTestAddr("https", "www.bilibili.example", "/app-initial")
	siteCrop1 := makeTestAddr("https", "www.bilibili.example", "/crop-after-placeholder-replace")
	siteAppLive := makeTestAddr("https", "www.bilibili.example", "/app-mixed-live")
	siteCrop2 := makeTestAddr("https", "search.bilibili.example", "/crop-mixed-second")
	siteCrop3 := makeTestAddr("https", "www.toutiao.example", "/crop-unswept-guard")

	mockDebuggerAddr := makeTestAddr("ws", "127.0.0.1:9222", "/devtools/browser/mock")
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Browser":"Chrome/159.0","webSocketDebuggerUrl":"`+mockDebuggerAddr+`"}`)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head></head><body>ok</body></html>`)
	}))
	defer upstream.Close()

	ctrl := &fakeAppWindowTabController{
		fakeMediaGateTabController: fakeMediaGateTabController{
			fakeMediaTabController: fakeMediaTabController{
				fakeTabController: fakeTabController{
					tabs: []cdp.TabInfo{{ID: "boot_blank", URL: "about:blank", Title: "about:blank"}},
				},
			},
		},
		launcherReady:  true,
		asyncCloseHold: make(map[string]bool),
	}

	cfg := &config.Config{
		Listen:           "127.0.0.1:0",
		DataDir:          t.TempDir(),
		Driver:           config.DriverSelkies,
		UpstreamAddr:     upstream.HostPort,
		TargetContainer:  "ange-chrome-browser",
		APISecret:        apiSecret,
		InsecureCookie:   true,
		SessionTTL:       time.Hour,
		IdleTimeout:      15 * time.Minute,
		DisconnectGrace:  60 * time.Second,
		WakingTimeout:    5 * time.Second,
		KeepAliveMaxMin:  360,
		AllowPrivateURLs: true,
		DefaultUIMode:    config.UIModeImmersive,
	}
	st, err := store.Open(store.Options{
		DataDir:       cfg.DataDir,
		EnvAPISecret:  apiSecret,
		FlushInterval: time.Hour,
		DefaultSettings: store.RuntimeSettings{
			IdleTimeoutMin:     15,
			DisconnectGraceSec: 60,
			KeepAliveMaxMin:    360,
			AllowPrivateURLs:   true,
			DefaultUIMode:      store.UIModeImmersive,
			ImmersiveMethod:    store.ImmersiveMethodApp,
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	drv, err := driver.NewForEndpoint(config.DriverSelkies, upstream.HostPort, upstream.HostPort, "", "", upstream.Listener.DialContext)
	if err != nil {
		t.Fatalf("driver.NewForEndpoint: %v", err)
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}
	px, err := proxy.New(drv, proxy.Hooks{Dial: upstream.Listener.DialContext})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config:    cfg,
		Store:     st,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	tkRaw, _ := json.Marshal(map[string]any{"targetUrl": siteApp1, "uiMode": "immersive", "theme": "dark"})
	tkReq := httptest.NewRequest(http.MethodPost, "/api/v1/tickets", bytes.NewReader(tkRaw))
	tkReq.Header.Set("Authorization", "Bearer "+apiSecret)
	tkReq.Header.Set("Content-Type", "application/json")
	tkRec := httptest.NewRecorder()
	srv.ServeHTTP(tkRec, tkReq)
	var tkOut struct {
		LaunchPath string `json:"launchPath"`
	}
	_ = json.Unmarshal(tkRec.Body.Bytes(), &tkOut)
	lRec := httptest.NewRecorder()
	srv.ServeHTTP(lRec, httptest.NewRequest(http.MethodGet, tkOut.LaunchPath, nil))
	cookies := lRec.Result().Cookies()

	doShellPost := func(path string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(ShellCSRFHeader, "1")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	type openTabResp struct {
		OK             bool   `json:"ok"`
		TabID          string `json:"tabId"`
		URL            string `json:"url"`
		ChromeTopBarPx *int   `json:"chromeTopBarPx"`
	}

	probeReq := httptest.NewRequest(http.MethodGet, "/@", nil)
	for _, c := range cookies {
		probeReq.AddCookie(c)
	}
	claims, _ := srv.sess.VerifyRequest(probeReq)
	wsRT, _ := srv.runtimeForSession(claims)
	wsReg := wsRT.tabs
	wsReg.closeGrace = 20 * time.Millisecond

	waitForZeroManagedTabs := func(closedID string) {
		t.Helper()
		deadline := time.Now().Add(800 * time.Millisecond)
		for time.Now().Before(deadline) {
			wsReg.mu.Lock()
			n := len(wsReg.tabs)
			wsReg.mu.Unlock()
			if n == 0 {
				wsReg.sweepMu.Lock()
				wsReg.sweepMu.Unlock()
				pages, _ := ctrl.ListTabs(context.Background())
				stillThere := false
				for _, p := range pages {
					if closedID != "" && p.ID == closedID {
						stillThere = true
						break
					}
				}
				if !stillThere && len(pages) == 1 {
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for managed tabs to reach 0 (closedID=%s)", closedID)
	}

	// Step 1: Open a tab in app mode and close it, leaving a 0px --app /blank placeholder.
	rec1 := doShellPost("/shell/api/tabs/open", map[string]string{"url": siteApp1})
	if rec1.Code != http.StatusOK {
		t.Fatalf("open app1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var open1 openTabResp
	_ = json.Unmarshal(rec1.Body.Bytes(), &open1)
	if open1.ChromeTopBarPx == nil || *open1.ChromeTopBarPx != 0 {
		t.Fatalf("expected app mode chromeTopBarPx=0, got %+v", open1.ChromeTopBarPx)
	}
	wsReg.Detach(open1.TabID)
	waitForZeroManagedTabs(open1.TabID)

	pagesBeforeSwitch, _ := ctrl.ListTabs(context.Background())
	if len(pagesBeforeSwitch) != 1 || !cdp.IsAppLauncherBlankURL(pagesBeforeSwitch[0].URL) {
		t.Fatalf("expected single 0px --app /blank placeholder after closing last app tab, got %+v", pagesBeforeSwitch)
	}

	// Step 2: Hot-switch app -> crop with 0 managed tabs -> MUST replace --app /blank with regular about:blank and cache TopBarHeight == 87 (never 0!).
	curSettings := st.GetSettings()
	curSettings.ImmersiveMethod = store.ImmersiveMethodCrop
	_, _ = st.UpdateSettings(curSettings, "admin")
	if err := wsReg.ApplyImmersiveMethod(context.Background(), store.ImmersiveMethodCrop); err != nil {
		t.Fatalf("ApplyImmersiveMethod(crop): %v", err)
	}

	pagesAfterCropSwitch, _ := ctrl.ListTabs(context.Background())
	if len(pagesAfterCropSwitch) != 1 || cdp.IsAppLauncherBlankURL(pagesAfterCropSwitch[0].URL) || pagesAfterCropSwitch[0].URL != "about:blank" {
		t.Fatalf("expected --app /blank to be replaced by regular about:blank on app->crop switch, got %+v", pagesAfterCropSwitch)
	}
	wsReg.mu.Lock()
	appSetCount := len(wsReg.appWindowTabIDs)
	cachedCropTop := wsReg.cachedMetrics.TopBarHeight
	hasCachedCrop := wsReg.hasCachedMetrics
	wsReg.mu.Unlock()
	if appSetCount != 0 {
		t.Fatalf("expected appWindowTabIDs to be empty after replacing --app /blank, got %d", appSetCount)
	}
	if !hasCachedCrop || cachedCropTop != 87 {
		t.Fatalf("expected cachedMetrics.TopBarHeight == 87 after app->crop switch, got has=%v topBar=%d", hasCachedCrop, cachedCropTop)
	}

	// Verify subsequent open in crop mode reuses the regular about:blank tab and returns chromeTopBarPx == 87.
	recCrop1 := doShellPost("/shell/api/tabs/open", map[string]string{"url": siteCrop1})
	var openCrop1 openTabResp
	_ = json.Unmarshal(recCrop1.Body.Bytes(), &openCrop1)
	if openCrop1.ChromeTopBarPx == nil || *openCrop1.ChromeTopBarPx != 87 {
		t.Fatalf("expected crop open chromeTopBarPx == 87, got %+v", openCrop1)
	}
	ctrl.appMu.Lock()
	wasAppTab := ctrl.appTabs[openCrop1.TabID]
	ctrl.appMu.Unlock()
	if wasAppTab {
		t.Fatalf("crop mode open must NOT reuse an --app window tab (%s)", openCrop1.TabID)
	}
	wsReg.Detach(openCrop1.TabID)
	waitForZeroManagedTabs(openCrop1.TabID)

	// Step 3: Hot-switch crop -> app (with 0 managed tabs) -> MUST automatically replace regular about:blank with 0px --app /blank.
	curSettings = st.GetSettings()
	curSettings.ImmersiveMethod = store.ImmersiveMethodApp
	_, _ = st.UpdateSettings(curSettings, "admin")
	if err := wsReg.ApplyImmersiveMethod(context.Background(), store.ImmersiveMethodApp); err != nil {
		t.Fatalf("ApplyImmersiveMethod(app): %v", err)
	}
	pagesAfterAppSwitch, _ := ctrl.ListTabs(context.Background())
	if len(pagesAfterAppSwitch) != 1 || !cdp.IsAppLauncherBlankURL(pagesAfterAppSwitch[0].URL) {
		t.Fatalf("expected regular about:blank to be replaced by 0px --app /blank on crop->app switch, got %+v", pagesAfterAppSwitch)
	}

	// Step 4: Mixed-window scenario — keep an active online --app tab (0px), hot-switch to crop, then open a second regular tab (87px).
	recAppLive := doShellPost("/shell/api/tabs/open", map[string]string{"url": siteAppLive})
	var openAppLive openTabResp
	_ = json.Unmarshal(recAppLive.Body.Bytes(), &openAppLive)
	if openAppLive.ChromeTopBarPx == nil || *openAppLive.ChromeTopBarPx != 0 {
		t.Fatalf("expected live --app tab chromeTopBarPx == 0, got %+v", openAppLive)
	}
	_, _, unsubAppLive := wsReg.Subscribe(openAppLive.TabID)

	curSettings = st.GetSettings()
	curSettings.ImmersiveMethod = store.ImmersiveMethodCrop
	_, _ = st.UpdateSettings(curSettings, "admin")
	if err := wsReg.ApplyImmersiveMethod(context.Background(), store.ImmersiveMethodCrop); err != nil {
		t.Fatalf("ApplyImmersiveMethod(crop mixed): %v", err)
	}
	if !wsReg.isPerTabMetricsMode() {
		t.Fatalf("expected isPerTabMetricsMode() == true while active --app tab %s remains open in crop mode", openAppLive.TabID)
	}

	recCrop2 := doShellPost("/shell/api/tabs/open", map[string]string{"url": siteCrop2})
	var openCrop2 openTabResp
	_ = json.Unmarshal(recCrop2.Body.Bytes(), &openCrop2)
	if openCrop2.TabID == openAppLive.TabID {
		t.Fatalf("expected second open in crop mode to create a new tab, got %s", openCrop2.TabID)
	}
	if openCrop2.ChromeTopBarPx == nil || *openCrop2.ChromeTopBarPx != 87 {
		t.Fatalf("expected new regular crop tab chromeTopBarPx == 87 (unpolluted by 0px --app peer), got %+v", openCrop2)
	}

	// First --app tab MUST keep TopBarHeight == 0 while second regular tab MUST have TopBarHeight == 87!
	mFirst, okFirst := wsReg.MeasureViewportMetrics(context.Background(), openAppLive.TabID, false)
	mSecond, okSecond := wsReg.MeasureViewportMetrics(context.Background(), openCrop2.TabID, false)
	if !okFirst || mFirst.TopBarHeight != 0 {
		t.Fatalf("expected surviving --app tab %s to keep TopBarHeight == 0, got ok=%v m=%+v", openAppLive.TabID, okFirst, mFirst)
	}
	if !okSecond || mSecond.TopBarHeight != 87 {
		t.Fatalf("expected regular crop tab %s to keep TopBarHeight == 87, got ok=%v m=%+v", openCrop2.TabID, okSecond, mSecond)
	}

	// Closing the last surviving --app tab MUST clear appWindowTabIDs and exit mixed per-tab mode.
	unsubAppLive()
	wsReg.Detach(openAppLive.TabID)
	deadline := time.Now().Add(800 * time.Millisecond)
	for time.Now().Before(deadline) {
		wsReg.mu.Lock()
		nApp := len(wsReg.appWindowTabIDs)
		wsReg.mu.Unlock()
		if nApp == 0 {
			wsReg.sweepMu.Lock()
			wsReg.sweepMu.Unlock()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	wsReg.mu.Lock()
	remainingAppIDs := len(wsReg.appWindowTabIDs)
	wsReg.mu.Unlock()
	if remainingAppIDs != 0 || wsReg.isPerTabMetricsMode() {
		t.Fatalf("expected appWindowTabIDs==0 and isPerTabMetricsMode()==false after closing last --app tab, got n=%d", remainingAppIDs)
	}

	wsReg.Detach(openCrop2.TabID)
	waitForZeroManagedTabs(openCrop2.TabID)

	// Step 5: Defense-in-depth — even if an unswept --app /blank tab exists when OpenOrAttach runs in crop mode,
	// OpenOrAttach MUST refuse to reuse it, create a regular 87px tab, and synchronously sweep the foreign --app /blank!
	staleAppBlank, _ := ctrl.CreateAppWindowTab(context.Background(), "dark")
	for _, p := range func() []cdp.TabInfo { ps, _ := ctrl.ListTabs(context.Background()); return ps }() {
		if p.ID != staleAppBlank.ID {
			_ = ctrl.CloseTab(context.Background(), p.ID)
		}
	}
	recCrop3 := doShellPost("/shell/api/tabs/open", map[string]string{"url": siteCrop3})
	var openCrop3 openTabResp
	_ = json.Unmarshal(recCrop3.Body.Bytes(), &openCrop3)
	if openCrop3.TabID == staleAppBlank.ID {
		t.Fatalf("OpenOrAttach in crop mode must NEVER reuse --app /blank placeholder %s", staleAppBlank.ID)
	}
	if openCrop3.ChromeTopBarPx == nil || *openCrop3.ChromeTopBarPx != 87 {
		t.Fatalf("expected crop open3 chromeTopBarPx == 87, got %+v", openCrop3)
	}
	finalPages, _ := ctrl.ListTabs(context.Background())
	for _, fp := range finalPages {
		if fp.ID == staleAppBlank.ID || cdp.IsAppLauncherBlankURL(fp.URL) {
			t.Fatalf("expected foreign --app /blank %s to be synchronously swept on crop open, remaining=%+v", staleAppBlank.ID, finalPages)
		}
	}
}

func TestExtensionAutoOnboardingPagesSilentlyClosedWithoutPopupSSE(t *testing.T) {
	hostSite := makeTestAddr("https", "www.bilibili.example", "/watch")
	extPostInstall := "chrome-extension://" + store.AdGuardExtensionID + "/pages/post-install.html"
	adguardWelcome := makeTestAddr("https", "adguard.com", "/en/welcome.html")
	extUserOptions := "chrome-extension://" + store.AdGuardExtensionID + "/pages/options.html"

	if !isExtensionAutoOnboardingURL(extPostInstall) {
		t.Fatalf("expected %q to be detected as extension auto-onboarding URL", extPostInstall)
	}
	if !isExtensionAutoOnboardingURL(adguardWelcome) {
		t.Fatalf("expected %q to be detected as AdGuard auto-onboarding URL", adguardWelcome)
	}
	if isExtensionAutoOnboardingURL(extUserOptions) {
		t.Fatalf("user-opened extension options page %q must NOT be misclassified as auto-onboarding", extUserOptions)
	}
	if isExtensionAutoOnboardingURL("chrome://extensions") {
		t.Fatal("chrome://extensions must NOT be misclassified as auto-onboarding")
	}

	ctrl := &fakeMediaGateTabController{
		fakeMediaTabController: fakeMediaTabController{
			fakeTabController: fakeTabController{
				tabs: []cdp.TabInfo{{ID: "tab_host", URL: "about:blank", Title: "about:blank"}},
			},
		},
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, fakeShellDriver{}, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	reg := newTabRegistry(ctrl, mgr)
	reg.pollEvery = time.Hour // deterministic manual reconcilePages calls

	hostTab, err := reg.OpenOrAttach(context.Background(), "", hostSite)
	if err != nil {
		t.Fatalf("OpenOrAttach: %v", err)
	}
	_, sseCh, unsub := reg.Subscribe(hostTab.ID)
	defer unsub()

	// Inject two unsolicited auto-onboarding tabs (AdGuard post-install.html & adguard.com/en/welcome.html)
	ctrl.injectPopup("ext_onboard_1", extPostInstall, "Thank you for installing AdGuard")
	ctrl.injectPopup("ext_onboard_2", adguardWelcome, "Welcome to AdGuard")

	snapshot, _ := ctrl.ListTabs(context.Background())
	reg.reconcilePages(snapshot)

	// Wait for async closeTabEnsuringPlaceholder goroutines to close both onboarding tabs.
	deadline := time.Now().Add(800 * time.Millisecond)
	for time.Now().Before(deadline) {
		cur, _ := ctrl.ListTabs(context.Background())
		if len(cur) == 1 && cur[0].ID == hostTab.ID {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	afterClose, _ := ctrl.ListTabs(context.Background())
	if len(afterClose) != 1 || afterClose[0].ID != hostTab.ID {
		t.Fatalf("expected both auto-onboarding tabs to be silently closed leaving only %s, got %+v", hostTab.ID, afterClose)
	}

	// Ensure ZERO popup SSE events were sent to the host tab!
	select {
	case ev := <-sseCh:
		if ev.Type == "popup" {
			t.Fatalf("auto-onboarding extension page must NEVER trigger popup SSE event, got %+v", ev)
		}
	default:
	}

	// Now inject user-opened options.html -> must NOT be auto-closed by the onboarding filter!
	ctrl.injectPopup("ext_options_1", extUserOptions, "AdGuard Options")
	snapshot2, _ := ctrl.ListTabs(context.Background())
	reg.reconcilePages(snapshot2)
	time.Sleep(30 * time.Millisecond)
	afterOptions, _ := ctrl.ListTabs(context.Background())
	foundOptions := false
	for _, p := range afterOptions {
		if p.ID == "ext_options_1" {
			foundOptions = true
		}
	}
	if !foundOptions {
		t.Fatalf("user-opened options.html tab must NOT be auto-closed, remaining=%+v", afterOptions)
	}
}

func TestAdminSettingsAndKeysDefaultAppImmersiveMethodFirstAndCommonExtensionsUI(t *testing.T) {
	settingsBytes, err := os.ReadFile(filepath.Join("..", "web", "admin", "views", "settings.js"))
	if err != nil {
		t.Fatalf("read settings.js: %v", err)
	}
	keysBytes, err := os.ReadFile(filepath.Join("..", "web", "admin", "views", "keys.js"))
	if err != nil {
		t.Fatalf("read keys.js: %v", err)
	}
	settingsSrc := string(settingsBytes)
	keysSrc := string(keysBytes)

	// 1. In both settings.js and keys.js, data-method="app" MUST appear FIRST (before crop, fullscreen, kiosk).
	assertMethodCardOrder := func(name, src, groupID string) {
		t.Helper()
		gIdx := strings.Index(src, groupID)
		if gIdx < 0 {
			t.Fatalf("%s missing %s", name, groupID)
		}
		sub := src[gIdx:]
		iApp := strings.Index(sub, `data-method="app"`)
		iCrop := strings.Index(sub, `data-method="crop"`)
		iFS := strings.Index(sub, `data-method="fullscreen"`)
		iKiosk := strings.Index(sub, `data-method="kiosk"`)
		if iApp < 0 || iCrop < 0 || iFS < 0 || iKiosk < 0 {
			t.Fatalf("%s missing one of the 4 data-method cards (app=%d crop=%d fs=%d kiosk=%d)", name, iApp, iCrop, iFS, iKiosk)
		}
		if !(iApp < iCrop && iCrop < iFS && iFS < iKiosk) {
			t.Fatalf("%s immersive method card order must be app -> crop -> fullscreen -> kiosk, got offsets app=%d crop=%d fs=%d kiosk=%d",
				name, iApp, iCrop, iFS, iKiosk)
		}
	}
	assertMethodCardOrder("settings.js", settingsSrc, `id="st-immersive-method-group"`)
	assertMethodCardOrder("keys.js", keysSrc, `id="kp-immersive-method-group"`)

	// 2. Verify settings.js (+ i18n.js) contains "通用插件" sub-tab, Chrome Web Store link, chrome://extensions shortcut, and AdGuard ID.
	i18nBytes, err := os.ReadFile(filepath.Join("..", "web", "admin", "i18n.js"))
	if err != nil {
		t.Fatalf("read i18n.js: %v", err)
	}
	settingsAndI18n := settingsSrc + "\n" + string(i18nBytes)
	cwsRoot := "https://" + strings.Join([]string{"chromewebstore", "google", "com"}, ".") + "/"
	for _, token := range []string{
		`data-stab="extensions"`,
		cwsRoot,
		"chrome://extensions",
		store.AdGuardExtensionID,
	} {
		if !strings.Contains(settingsSrc, token) {
			t.Fatalf("settings.js missing required structural token %q", token)
		}
	}
	for _, copyToken := range []string{
		"通用插件",
		"应用窗口（推荐）",
		"Chrome 应用商店",
	} {
		if !strings.Contains(settingsAndI18n, copyToken) {
			t.Fatalf("settings.js (+ i18n.js) missing required copy token %q", copyToken)
		}
	}
}

type fakeExtensionLauncherTabController struct {
	fakeAppWindowTabController

	extMu         sync.Mutex
	resolveCalls  int
	resolveFn     func(call int, extID string) (string, bool, error)
	iconFn        func(extID string) (string, []byte, error)
	snapshotCalls [][]string
	snapshotCh    chan []string
}

func (f *fakeExtensionLauncherTabController) ResolveExtensionOptionsURL(ctx context.Context, extID string) (string, bool, error) {
	f.extMu.Lock()
	f.resolveCalls++
	call := f.resolveCalls
	fn := f.resolveFn
	f.extMu.Unlock()
	if fn != nil {
		return fn(call, extID)
	}
	return "chrome://extensions/?id=" + extID, false, nil
}

func (f *fakeExtensionLauncherTabController) FetchExtensionIcon(ctx context.Context, extID string) (string, []byte, error) {
	f.extMu.Lock()
	fn := f.iconFn
	f.extMu.Unlock()
	if fn != nil {
		return fn(extID)
	}
	return "", nil, fmt.Errorf("icon not mocked")
}

func (f *fakeExtensionLauncherTabController) SnapshotExtensionTemplates(ctx context.Context, extIDs []string) error {
	cp := append([]string(nil), extIDs...)
	f.extMu.Lock()
	f.snapshotCalls = append(f.snapshotCalls, cp)
	ch := f.snapshotCh
	f.extMu.Unlock()
	if ch != nil {
		select {
		case ch <- cp:
		default:
		}
	}
	return nil
}

func TestExtensionOptionsDirectOpenAndStandaloneTemplateSnapshotOnClose(t *testing.T) {
	adguardID := store.AdGuardExtensionID
	nativeOptionsURL := "chrome-extension://" + adguardID + "/pages/options.html"

	newExtTestReg := func(namespace string) (*tabRegistry, *fakeExtensionLauncherTabController) {
		ctrl := &fakeExtensionLauncherTabController{
			fakeAppWindowTabController: fakeAppWindowTabController{
				fakeMediaGateTabController: fakeMediaGateTabController{
					fakeMediaTabController: fakeMediaTabController{
						fakeTabController: fakeTabController{
							tabs: []cdp.TabInfo{{ID: "blank_0", URL: "about:blank", Title: "about:blank"}},
						},
					},
				},
				launcherReady: true,
			},
			snapshotCh: make(chan []string, 8),
		}
		reg := newTabRegistry(ctrl, nil)
		reg.namespace = namespace
		reg.ensureAwake = func(ctx context.Context) error { return nil }
		reg.immersiveEnabled = func() bool { return true }
		reg.immersiveMethod = func() string { return store.ImmersiveMethodApp }
		reg.closeGrace = 15 * time.Millisecond
		reg.extOptionsPollDelay = 5 * time.Millisecond
		return reg, ctrl
	}

	// 1. OpenOrAttach polls ResolveExtensionOptionsURL (simulating extension finishing install on poll #2)
	// and keeps navigation on chrome://extensions/?options=<id> (NEVER rewriting to top-level chrome-extension://...,
	// which Chrome 159 detaches and closes on CDP Page.navigate).
	wantOptionsShellURL := "chrome://extensions/?options=" + adguardID
	regStandalone, ctrlStandalone := newExtTestReg(store.StandaloneNamespace)
	ctrlStandalone.resolveFn = func(call int, extID string) (string, bool, error) {
		if call < 2 {
			return "chrome://extensions/?id=" + extID, false, nil
		}
		return nativeOptionsURL, true, nil
	}

	opened, err := regStandalone.OpenOrAttach(context.Background(), "", "chrome://extensions/?options="+strings.ToUpper(adguardID))
	if err != nil {
		t.Fatalf("OpenOrAttach(options=%s): %v", adguardID, err)
	}
	if opened.URL != wantOptionsShellURL {
		t.Fatalf("expected OpenOrAttach to keep %q (never top-level chrome-extension://), got %q", wantOptionsShellURL, opened.URL)
	}
	ctrlStandalone.extMu.Lock()
	gotResolveCalls := ctrlStandalone.resolveCalls
	ctrlStandalone.extMu.Unlock()
	if gotResolveCalls != 2 {
		t.Fatalf("expected 2 ResolveExtensionOptionsURL polls, got %d", gotResolveCalls)
	}

	// 2. Closing chrome://extensions/?options=<adguardID> in standalone triggers SnapshotExtensionTemplates.
	regStandalone.Detach(opened.ID)
	select {
	case snapIDs := <-ctrlStandalone.snapshotCh:
		if len(snapIDs) != 1 || snapIDs[0] != adguardID {
			t.Fatalf("unexpected snapshot IDs on standalone ?options= close: %v", snapIDs)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for SnapshotExtensionTemplates on standalone ?options= tab close")
	}

	// 2b. Installed extension WITHOUT options_page/options_ui (returning chrome://extensions/?id=<id>)
	// navigates immediately to chrome://extensions/?id=<id> (1 poll), and closing ?id=<id> ALSO snapshots.
	noOptionsID := strings.Repeat("b", 32)
	ctrlStandalone.extMu.Lock()
	beforeNoOptCalls := ctrlStandalone.resolveCalls
	ctrlStandalone.extMu.Unlock()
	ctrlStandalone.resolveFn = func(call int, extID string) (string, bool, error) {
		return "chrome://extensions/?id=" + extID, true, nil
	}
	noOptTab, err := regStandalone.OpenOrAttach(context.Background(), "", "chrome://extensions/?options="+noOptionsID)
	if err != nil {
		t.Fatalf("OpenOrAttach(noOptions): %v", err)
	}
	if noOptTab.URL != "chrome://extensions/?id="+noOptionsID {
		t.Fatalf("expected installed no-options extension to navigate to ?id=, got %q", noOptTab.URL)
	}
	ctrlStandalone.extMu.Lock()
	noOptDelta := ctrlStandalone.resolveCalls - beforeNoOptCalls
	ctrlStandalone.extMu.Unlock()
	if noOptDelta != 1 {
		t.Fatalf("expected immediate 1 poll when installed with ?id= fallback, got %d", noOptDelta)
	}
	// Drain any delayed destroyCloudTab duplicate snapshot from step 2 before detaching noOptTab.
drainLoop:
	for {
		select {
		case <-ctrlStandalone.snapshotCh:
		default:
			break drainLoop
		}
	}
	regStandalone.Detach(noOptTab.ID)
	select {
	case snapIDs := <-ctrlStandalone.snapshotCh:
		if len(snapIDs) != 1 || snapIDs[0] != noOptionsID {
			t.Fatalf("unexpected snapshot IDs on standalone ?id= close: %v", snapIDs)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for SnapshotExtensionTemplates on standalone ?id= tab close")
	}

	// 3. Uninstalled extension gracefully falls back to chrome://extensions/?id=<id> after polling.
	uninstalledID := strings.Repeat("c", 32)
	ctrlStandalone.resolveFn = func(call int, extID string) (string, bool, error) {
		return "chrome://extensions/?id=" + extID, false, nil
	}
	fallbackTab, err := regStandalone.OpenOrAttach(context.Background(), "", "chrome://extensions/?options="+uninstalledID)
	if err != nil {
		t.Fatalf("OpenOrAttach(uninstalled): %v", err)
	}
	wantFallbackURL := "chrome://extensions/?id=" + uninstalledID
	if fallbackTab.URL != wantFallbackURL {
		t.Fatalf("expected fallback URL %q, got %q", wantFallbackURL, fallbackTab.URL)
	}

	// 4. Non-standalone user workspace closing chrome://extensions/?options=<id> tab MUST NOT trigger SnapshotExtensionTemplates.
	regUser, ctrlUser := newExtTestReg("open-box")
	ctrlUser.resolveFn = func(call int, extID string) (string, bool, error) {
		return nativeOptionsURL, true, nil
	}
	userTab, err := regUser.OpenOrAttach(context.Background(), "", "chrome://extensions/?options="+adguardID)
	if err != nil {
		t.Fatalf("user OpenOrAttach: %v", err)
	}
	if userTab.URL != wantOptionsShellURL {
		t.Fatalf("expected user OpenOrAttach to keep %q, got %q", wantOptionsShellURL, userTab.URL)
	}
	regUser.Detach(userTab.ID)
	time.Sleep(60 * time.Millisecond)
	ctrlUser.extMu.Lock()
	userSnaps := len(ctrlUser.snapshotCalls)
	ctrlUser.extMu.Unlock()
	if userSnaps != 0 {
		t.Fatalf("non-standalone workspace must NOT call SnapshotExtensionTemplates, got %d calls", userSnaps)
	}

	// 5. extractExtensionIDForTemplateSnapshot recognizes ?options=, ?id=, and chrome-extension://
	for _, sample := range []string{
		"chrome://extensions/?options=" + adguardID,
		"chrome://extensions/?id=" + adguardID,
		nativeOptionsURL,
	} {
		if gotID, ok := extractExtensionIDForTemplateSnapshot(sample); !ok || gotID != adguardID {
			t.Fatalf("extractExtensionIDForTemplateSnapshot(%q) = (%q, %v), want (%q, true)", sample, gotID, ok, adguardID)
		}
	}

	// 6. extractShellTargetURL restores single-slash /@chrome-extension:/<id>/pages/options.html
	req := httptest.NewRequest(http.MethodGet, "/@chrome-extension:/"+adguardID+"/pages/options.html?tab=filters", nil)
	if gotTarget := extractShellTargetURL(req); gotTarget != nativeOptionsURL+"?tab=filters" {
		t.Fatalf("extractShellTargetURL(/@@chrome-extension:/) = %q, want %q", gotTarget, nativeOptionsURL+"?tab=filters")
	}
}

func TestSettingsUIExtensionGearButtonShellRestoreAndAdminLaunchEndpoint(t *testing.T) {
	settingsBytes, err := os.ReadFile(filepath.Join("..", "web", "admin", "views", "settings.js"))
	if err != nil {
		t.Fatalf("read settings.js: %v", err)
	}
	shellBytes, err := os.ReadFile(filepath.Join("..", "web", "templates", "shell.html"))
	if err != nil {
		t.Fatalf("read shell.html: %v", err)
	}
	cssBytes, err := os.ReadFile(filepath.Join("..", "web", "admin", "admin.css"))
	if err != nil {
		t.Fatalf("read admin.css: %v", err)
	}
	i18nBytes, err := os.ReadFile(filepath.Join("..", "web", "admin", "i18n.js"))
	if err != nil {
		t.Fatalf("read i18n.js: %v", err)
	}
	settingsSrc := string(settingsBytes)
	settingsAndI18n := settingsSrc + "\n" + string(i18nBytes)
	shellSrc := string(shellBytes)
	cssSrc := string(cssBytes)

	for _, token := range []string{
		"ext-settings-btn",
		"icons.settings",
		"chrome://extensions/?options=",
		"standalone/admin",
		"actions.append(sw, cfgBtn, delBtn)",
	} {
		if !strings.Contains(settingsSrc, token) {
			t.Fatalf("settings.js missing required extension settings button token %q", token)
		}
	}
	for _, copyToken := range []string{
		"打开插件设置（配置后自动作为新工作区默认模板）",
		"请先启用并保存设置后再打开插件设置",
		"通过 Chrome 托管策略热下发；点设置图标配置后自动作为新工作区默认模板。",
	} {
		if !strings.Contains(settingsAndI18n, copyToken) {
			t.Fatalf("settings.js (+ i18n.js) missing required extension settings copy %q", copyToken)
		}
	}
	if !strings.Contains(cssSrc, ".icon-btn.ext-settings-btn") {
		t.Fatal("admin.css missing .icon-btn.ext-settings-btn styling")
	}
	for _, token := range []string{
		"rest.startsWith('chrome-extension:/')",
		"'chrome-extension://' + rest.slice('chrome-extension:/'.length)",
		"chrome-extension:\\/\\/",
	} {
		if !strings.Contains(shellSrc, token) {
			t.Fatalf("shell.html missing chrome-extension:// support token %q", token)
		}
	}

	// Verify POST /admin/api/browser/launch accepts targetUrl: "chrome://extensions/?options=<adguardID>"
	const adminPass = "admin-launch-ext-options-2026"
	mockDebuggerAddr := makeTestAddr("ws", "127.0.0.1:9222", "/devtools/browser/mock")
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Browser":"Chrome/159.0","webSocketDebuggerUrl":"`+mockDebuggerAddr+`"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	ctrl := &fakeAppWindowTabController{
		fakeMediaGateTabController: fakeMediaGateTabController{
			fakeMediaTabController: fakeMediaTabController{
				fakeTabController: fakeTabController{
					tabs: []cdp.TabInfo{{ID: "tab_0", URL: "about:blank"}},
				},
			},
		},
		launcherReady: true,
	}
	cfg := &config.Config{
		Listen:           "127.0.0.1:0",
		DataDir:          t.TempDir(),
		Driver:           config.DriverSelkies,
		UpstreamAddr:     upstream.HostPort,
		TargetContainer:  "chrome-ext-launch-test",
		APISecret:        "api-secret-ext-launch-2026",
		InsecureCookie:   true,
		SessionTTL:       time.Hour,
		IdleTimeout:      15 * time.Minute,
		DisconnectGrace:  60 * time.Second,
		StopTimeout:      5 * time.Second,
		WakingTimeout:    5 * time.Second,
		KeepAliveMaxMin:  360,
		AllowPrivateURLs: true,
		DefaultUIMode:    config.UIModeImmersive,
		ChromePolicyDir:  t.TempDir(),
		BrowserTemplate:  config.DefaultBrowserTemplateConfig(),
	}
	st, err := store.Open(store.Options{
		DataDir:       cfg.DataDir,
		EnvAPISecret:  cfg.APISecret,
		FlushInterval: time.Hour,
		DefaultSettings: store.RuntimeSettings{
			IdleTimeoutMin:    15,
			KeepAliveMaxMin:   360,
			MaxActiveBrowsers: 2,
			DefaultUIMode:     store.UIModeImmersive,
			ImmersiveMethod:   store.ImmersiveMethodApp,
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	drv, err := driver.NewForEndpoint(config.DriverSelkies, upstream.HostPort, upstream.HostPort, "", "", upstream.Listener.DialContext)
	if err != nil {
		t.Fatalf("driver.NewForEndpoint: %v", err)
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, ctrl, lifecycle.Options{
		TargetContainer: cfg.TargetContainer,
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("mgr.EnsureAwake: %v", err)
	}

	px, err := proxy.New(drv, proxy.Hooks{Dial: upstream.Listener.DialContext})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config:    cfg,
		Store:     st,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	setupBody := `{"password":"` + adminPass + `-Strong!"}`
	setupReq := httptest.NewRequest(http.MethodPost, "/admin/api/setup", strings.NewReader(setupBody))
	setupReq.Header.Set("Content-Type", "application/json")
	setupReq.Header.Set(AdminCSRFHeader, "1")
	setupRec := httptest.NewRecorder()
	srv.ServeHTTP(setupRec, setupReq)
	if setupRec.Code != http.StatusOK {
		t.Fatalf("admin setup status=%d body=%s", setupRec.Code, setupRec.Body.String())
	}
	cookies := setupRec.Result().Cookies()

	launchPayload := fmt.Sprintf(`{"workspaceKey":"standalone/admin","targetUrl":"chrome://extensions/?options=%s"}`, strings.ToUpper(store.AdGuardExtensionID))
	launchReq := httptest.NewRequest(http.MethodPost, "/admin/api/browser/launch", strings.NewReader(launchPayload))
	launchReq.Header.Set("Content-Type", "application/json")
	launchReq.Header.Set(AdminCSRFHeader, "1")
	for _, ck := range cookies {
		launchReq.AddCookie(ck)
	}
	launchRec := httptest.NewRecorder()
	srv.ServeHTTP(launchRec, launchReq)
	if launchRec.Code != http.StatusOK {
		t.Fatalf("admin browser launch with ?options= failed: status=%d body=%s", launchRec.Code, launchRec.Body.String())
	}
	var launchResp struct {
		LaunchURL string `json:"launchUrl"`
	}
	if err := json.Unmarshal(launchRec.Body.Bytes(), &launchResp); err != nil || !strings.HasPrefix(launchResp.LaunchURL, "/launch?ticket=") {
		t.Fatalf("unexpected launch response: err=%v body=%s", err, launchRec.Body.String())
	}
}

func TestKeepaliveScriptExtensionOptionsSnapshotAndTargetSeedingOffline(t *testing.T) {
	scriptPath := filepath.Join("..", "..", "deploy", "init", "20-chrome-keepalive.sh")
	fi, err := os.Stat(scriptPath)
	if err != nil {
		t.Fatalf("stat %s: %v", scriptPath, err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Fatalf("%s mode = %04o, want 0755", scriptPath, fi.Mode().Perm())
	}
	if out, err := exec.Command("sh", "-n", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("sh -n %s failed: %v\n%s", scriptPath, err, string(out))
	}

	pyBin := "/usr/bin/python3"
	if _, err := os.Stat(pyBin); err != nil {
		found, lErr := exec.LookPath("python3")
		if lErr != nil {
			t.Skip("python3 not installed on test host")
		}
		pyBin = found
	}

	tmpDir := t.TempDir()
	harnessPath := filepath.Join(tmpDir, "test_ext_templates.py")
	absScript, err := filepath.Abs(scriptPath)
	if err != nil {
		t.Fatalf("Abs(%s): %v", scriptPath, err)
	}

	pyHarness := `import json
import os
import subprocess
import sys
import threading

script_path = sys.argv[1]
work_dir = sys.argv[2]

with open(script_path, "r", encoding="utf-8") as f:
    src = f.read()

def extract_block(begin_marker, end_marker):
    s = src.index(begin_marker) + len(begin_marker)
    e = src.index(end_marker, s)
    return src[s:e].strip() + "\n"

seed_code = extract_block("# BEGIN_ANGE_EXT_SEED_PY", "# END_ANGE_EXT_SEED_PY")
launcher_code = extract_block("# BEGIN_ANGE_APP_LAUNCHER_PY", "# END_ANGE_APP_LAUNCHER_PY")

# Cut off main() execution at bottom of launcher_code so we can unit-test pure functions directly
main_idx = launcher_code.rfind("\nif __name__ ==")
assert main_idx > 0, "expected if __name__ == '__main__' guard in launcher_code"
ns = {}
exec(compile(launcher_code[:main_idx], "ange-app-launcher.py", "exec"), ns)

resolve_extension_options = ns["resolve_extension_options"]
snapshot_extension_templates = ns["snapshot_extension_templates"]

adguard_id = "bgnkhhnnamicmpeenaelnjfhikgbkllg"
ublock_id = "cjpalhdlnbpafiamejdnhcphjbkeiagm"
unlisted_id = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

admin_user_data = os.path.join(work_dir, "admin_profile")
admin_default = os.path.join(admin_user_data, "Default")
templates_dir = os.path.join(work_dir, "extension-templates")
os.makedirs(admin_default, exist_ok=True)
os.makedirs(templates_dir, exist_ok=True)

# 1. Test manifest.json version sorting & options priority:
#    options_page > options_ui.page > action.default_popup > fallback, rejecting ".."
ext_v1 = os.path.join(admin_default, "Extensions", adguard_id, "1.2.0_0")
ext_v2 = os.path.join(admin_default, "Extensions", adguard_id, "1.10.0_0")
os.makedirs(ext_v1, exist_ok=True)
os.makedirs(ext_v2, exist_ok=True)
with open(os.path.join(ext_v1, "manifest.json"), "w", encoding="utf-8") as f:
    json.dump({"options_page": "old.html"}, f)
with open(os.path.join(ext_v2, "manifest.json"), "w", encoding="utf-8") as f:
    json.dump({"options_ui": {"page": "/pages/options.html"}}, f)

res = resolve_extension_options(admin_user_data, adguard_id)
assert res == {
    "ok": True,
    "installed": True,
    "url": f"chrome-extension://{adguard_id}/pages/options.html",
    "kind": "options_ui",
}, f"unexpected resolve_extension_options result: {res}"

# Popup fallback + ".." traversal rejection
popup_id = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
popup_dir = os.path.join(admin_default, "Extensions", popup_id, "2.0.0")
os.makedirs(popup_dir, exist_ok=True)
with open(os.path.join(popup_dir, "manifest.json"), "w", encoding="utf-8") as f:
    json.dump({
        "options_page": "../escape.html",
        "action": {"default_popup": "popup/index.html"},
    }, f)
res_popup = resolve_extension_options(admin_user_data, popup_id)
assert res_popup["installed"] is True and res_popup["kind"] == "popup" and res_popup["url"] == f"chrome-extension://{popup_id}/popup/index.html", res_popup

# Uninstalled fallback
missing_id = "cccccccccccccccccccccccccccccccc"
res_missing = resolve_extension_options(admin_user_data, missing_id)
assert res_missing == {
    "ok": True,
    "installed": False,
    "url": f"chrome://extensions/?id={missing_id}",
    "kind": "fallback",
}, res_missing

# 2. Test snapshot_extension_templates in source role:
#    - Copies only enabled ExtensionInstallForcelist storage dirs
#    - Skips LOCK files
#    - Never touches Cookies / Login Data / History / unlisted extensions
#    - Atomic second update succeeds cleanly
admin_policy = os.path.join(work_dir, "admin_policy.json")
with open(admin_policy, "w", encoding="utf-8") as f:
    json.dump({
        "ExtensionInstallForcelist": [
            f"{adguard_id};https://clients2.google.com/service/update2/crx",
            ublock_id,
        ]
    }, f)

# Create sensitive browser files & unlisted extension settings that MUST NEVER enter templates_dir
for sensitive in ("Cookies", "Login Data", "History"):
    with open(os.path.join(admin_default, sensitive), "w", encoding="utf-8") as f:
        f.write("SECRET_" + sensitive)

for eid, payload in ((adguard_id, "adguard-v1"), (ublock_id, "ublock-v1"), (unlisted_id, "unlisted-secret")):
    les = os.path.join(admin_default, "Local Extension Settings", eid)
    ses = os.path.join(admin_default, "Sync Extension Settings", eid)
    idb = os.path.join(admin_default, "IndexedDB", f"chrome-extension_{eid}_0.indexeddb.leveldb")
    os.makedirs(les, exist_ok=True)
    os.makedirs(ses, exist_ok=True)
    os.makedirs(idb, exist_ok=True)
    with open(os.path.join(les, "000003.log"), "w", encoding="utf-8") as f:
        f.write(payload)
    with open(os.path.join(les, "LOCK"), "w", encoding="utf-8") as f:
        f.write("held-lock")
    with open(os.path.join(ses, "CURRENT"), "w", encoding="utf-8") as f:
        f.write("MANIFEST-000001")
    with open(os.path.join(idb, "DATA"), "w", encoding="utf-8") as f:
        f.write("idb-" + payload)
    with open(os.path.join(idb, "LOCK"), "w", encoding="utf-8") as f:
        f.write("idb-lock")

snap_lock = threading.Lock()

# Target role must skip writing
skip_res = snapshot_extension_templates(
    admin_user_data,
    templates_dir,
    admin_policy,
    "target",
    None,
    snap_lock,
)
assert skip_res.get("skipped") is True, skip_res

snap1 = snapshot_extension_templates(
    admin_user_data,
    templates_dir,
    admin_policy,
    "source",
    [adguard_id, ublock_id, unlisted_id],
    snap_lock,
)
assert snap1["ok"] is True and set(snap1["snapshotted"]) == {adguard_id, ublock_id}, snap1
assert not os.path.exists(os.path.join(templates_dir, unlisted_id)), "unlisted extension must never be snapshotted"
assert not os.path.exists(os.path.join(templates_dir, adguard_id, "Local Extension Settings", adguard_id, "LOCK")), "LOCK file must be skipped"
assert not os.path.exists(os.path.join(templates_dir, adguard_id, "IndexedDB", f"chrome-extension_{adguard_id}_0.indexeddb.leveldb", "LOCK")), "IDB LOCK must be skipped"
assert os.path.isfile(os.path.join(templates_dir, adguard_id, "meta.json"))
for root_d, _, files in os.walk(templates_dir):
    for fn in files:
        assert fn not in ("Cookies", "Login Data", "History", "LOCK"), f"forbidden file in template: {fn}"

# Update adguard config to v2 and re-snapshot atomically
with open(os.path.join(admin_default, "Local Extension Settings", adguard_id, "000003.log"), "w", encoding="utf-8") as f:
    f.write("adguard-v2")
snap2 = snapshot_extension_templates(
    admin_user_data,
    templates_dir,
    admin_policy,
    "source",
    [adguard_id],
    snap_lock,
)
assert snap2["ok"] is True and snap2["snapshotted"] == [adguard_id], snap2
with open(os.path.join(templates_dir, adguard_id, "Local Extension Settings", adguard_id, "000003.log"), "r", encoding="utf-8") as f:
    assert f.read() == "adguard-v2"

# 3. Test target workspace seeding script:
#    - Namespace policy enables ONLY adguard_id (ublock_id disabled for this API key)
#    - Seeds adguard_id and writes .ange-ext-seeded-<adguard_id>, does NOT seed ublock_id
#    - Never overwrites user-customized settings on subsequent runs (even if marker removed)
seed_script_file = os.path.join(work_dir, "seed_runner.py")
with open(seed_script_file, "w", encoding="utf-8") as f:
    f.write(seed_code)

user_default = os.path.join(work_dir, "user_profile", "Default")
user_policy = os.path.join(work_dir, "user_policy.json")
with open(user_policy, "w", encoding="utf-8") as f:
    json.dump({"ExtensionInstallForcelist": [adguard_id]}, f)

env = dict(os.environ)
env["ANGE_EXT_POLICY_FILE"] = user_policy
env["ANGE_EXT_TEMPLATES_DIR"] = templates_dir
env["ANGE_EXT_PROFILE_DEFAULT"] = user_default
env["ANGE_EXT_SEED_UID"] = "-1"
env["ANGE_EXT_SEED_GID"] = "-1"

subprocess.run([sys.executable, seed_script_file], check=True, env=env)

seeded_log = os.path.join(user_default, "Local Extension Settings", adguard_id, "000003.log")
seeded_marker = os.path.join(user_default, f".ange-ext-seeded-{adguard_id}")
assert os.path.isfile(seeded_log), "expected adguard Local Extension Settings seeded"
assert os.path.isfile(seeded_marker), "expected .ange-ext-seeded marker file"
assert not os.path.exists(os.path.join(user_default, "Local Extension Settings", ublock_id)), "disabled per-key extension must NOT be seeded"
with open(seeded_log, "r", encoding="utf-8") as f:
    assert f.read() == "adguard-v2"

# Simulate user customizing adguard settings, remove marker, and re-run seed: MUST NOT overwrite
with open(seeded_log, "w", encoding="utf-8") as f:
    f.write("user-custom-rules")
os.remove(seeded_marker)
subprocess.run([sys.executable, seed_script_file], check=True, env=env)
with open(seeded_log, "r", encoding="utf-8") as f:
    assert f.read() == "user-custom-rules", "existing user extension config must never be overwritten"

print("EXT_TEMPLATES_PY_TEST_OK")
`
	if err := os.WriteFile(harnessPath, []byte(pyHarness), 0o600); err != nil {
		t.Fatalf("write pyHarness: %v", err)
	}
	cmd := exec.Command(pyBin, harnessPath, absScript, tmpDir)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "EXT_TEMPLATES_PY_TEST_OK") {
		t.Fatalf("offline python extension template unit test failed: err=%v\nout=%s", err, string(out))
	}
}

type fakeFocusOrderTabController struct {
	fakeAppWindowTabController

	focMu sync.Mutex
	ops   []string
}

func (f *fakeFocusOrderTabController) RaiseTabWindow(ctx context.Context, tabID string) error {
	f.focMu.Lock()
	f.ops = append(f.ops, "raise_window:"+tabID)
	f.focMu.Unlock()
	return nil
}

func (f *fakeFocusOrderTabController) EnsureWindowMaximized(ctx context.Context, targetID string) error {
	f.focMu.Lock()
	f.ops = append(f.ops, "ensure_maximized:"+targetID)
	f.focMu.Unlock()
	return f.fakeAppWindowTabController.EnsureWindowMaximized(ctx, targetID)
}

func (f *fakeFocusOrderTabController) ActivateTab(ctx context.Context, tabID string) error {
	f.focMu.Lock()
	f.ops = append(f.ops, "activate:"+tabID)
	f.focMu.Unlock()
	return f.fakeAppWindowTabController.ActivateTab(ctx, tabID)
}

func (f *fakeFocusOrderTabController) WaitTabPainted(ctx context.Context, tabID string) error {
	f.focMu.Lock()
	f.ops = append(f.ops, "wait_painted:"+tabID)
	f.focMu.Unlock()
	return nil
}

func TestTabCloseSwitchBackAntiFlashMinimizeRestoreAndFrameSync(t *testing.T) {
	siteA := makeTestAddr("https", "example.com", "/home-a")
	siteB := makeTestAddr("https", "example.com", "/child-b")
	siteC := makeTestAddr("https", "example.com", "/peer-c")

	ctrl := &fakeFocusOrderTabController{
		fakeAppWindowTabController: fakeAppWindowTabController{
			fakeMediaGateTabController: fakeMediaGateTabController{
				fakeMediaTabController: fakeMediaTabController{
					fakeTabController: fakeTabController{
						tabs: []cdp.TabInfo{{ID: "blank_0", URL: "about:blank"}},
					},
				},
			},
			launcherReady: true,
		},
	}
	reg := newTabRegistry(ctrl, nil)
	reg.ensureAwake = func(ctx context.Context) error { return nil }
	reg.immersiveEnabled = func() bool { return true }
	reg.immersiveMethod = func() string { return store.ImmersiveMethodApp }
	reg.closeGrace = 1500 * time.Millisecond // keep 1.5s F5 refresh grace intact
	reg.switchPaintSettle = 15 * time.Millisecond

	// 1. Open parent tab A, active peer tab C, and popup/new --app window tab B -> RaiseTabWindow(tabB) fires on Open(B), zero minimization!
	tabA, err := reg.OpenOrAttach(context.Background(), "", siteA)
	if err != nil {
		t.Fatalf("OpenOrAttach(tabA): %v", err)
	}
	tabC, err := reg.OpenOrAttach(context.Background(), "", siteC)
	if err != nil {
		t.Fatalf("OpenOrAttach(tabC): %v", err)
	}
	_, _, unsubC := reg.Subscribe(tabC.ID)
	defer unsubC()

	ctrl.focMu.Lock()
	ctrl.ops = nil
	ctrl.focMu.Unlock()

	tabB, err := reg.OpenOrAttach(context.Background(), "", siteB)
	if err != nil {
		t.Fatalf("OpenOrAttach(tabB): %v", err)
	}
	ctrl.focMu.Lock()
	opsOpenB := append([]string(nil), ctrl.ops...)
	ctrl.ops = nil
	ctrl.focMu.Unlock()
	foundRaiseOnOpen := false
	for _, op := range opsOpenB {
		if strings.HasPrefix(op, "minimize_others:") {
			t.Fatalf("Open(tabB) must NEVER minimize live windows, got ops=%v", opsOpenB)
		}
		if op == "raise_window:"+tabB.ID {
			foundRaiseOnOpen = true
		}
	}
	if !foundRaiseOnOpen {
		t.Fatalf("expected Open(tabB) in app mode to RaiseTabWindow(%s), ops=%v", tabB.ID, opsOpenB)
	}

	// 2. Detach(tabB) preserves 1.5s F5 grace (tabB still alive), then Activate(tabA):
	//    - immediately closes detachPending tabB synchronously (eliminating 1.5s ghost window);
	//    - NEVER closes non-detachPending active peer tabC;
	//    - executes RaiseTabWindow(tabA) -> EnsureWindowMaximized(tabA) -> ActivateTab(tabA) -> WaitTabPainted(tabA) + switchPaintSettle.
	reg.Detach(tabB.ID)
	pagesDuringGrace, _ := ctrl.ListTabs(context.Background())
	hasBDuringGrace := false
	for _, p := range pagesDuringGrace {
		if p.ID == tabB.ID {
			hasBDuringGrace = true
		}
	}
	if !hasBDuringGrace {
		t.Fatal("Detach(tabB) must preserve 1.5s F5 refresh grace before closing tabB")
	}

	// Inject transient internal focus tag on tabA to verify StripInternalFocusTitleTag across Activate / reconcilePages / TabState / Subscribe
	ctrl.mu.Lock()
	for i := range ctrl.tabs {
		if ctrl.tabs[i].ID == tabA.ID {
			ctrl.tabs[i].Title = "__ag_focus_cafebabe__今日头条"
		}
	}
	ctrl.mu.Unlock()

	actStart := time.Now()
	actInfoA, err := reg.Activate(context.Background(), tabA.ID)
	if err != nil {
		t.Fatalf("Activate(tabA): %v", err)
	}
	if elapsed := time.Since(actStart); elapsed < 12*time.Millisecond {
		t.Fatalf("expected Activate(tabA) cross-tab switch to honor switchPaintSettle, elapsed=%v", elapsed)
	}
	if actInfoA.Title != "今日头条" {
		t.Fatalf("Activate(tabA) leaked internal focus tag in title: %q", actInfoA.Title)
	}

	pagesAfterActivateA, _ := ctrl.ListTabs(context.Background())
	hasBAfterActivateA := false
	hasCAfterActivateA := false
	for _, p := range pagesAfterActivateA {
		if p.ID == tabB.ID {
			hasBAfterActivateA = true
		}
		if p.ID == tabC.ID {
			hasCAfterActivateA = true
		}
	}
	if hasBAfterActivateA {
		t.Fatalf("Activate(tabA) must immediately close detachPending tabB (%s), remaining=%+v", tabB.ID, pagesAfterActivateA)
	}
	if !hasCAfterActivateA {
		t.Fatalf("Activate(tabA) must NEVER close active non-detachPending tabC (%s), remaining=%+v", tabC.ID, pagesAfterActivateA)
	}

	reg.reconcilePages([]cdp.TabInfo{
		{ID: tabA.ID, URL: siteA, Title: "__ag_focus_0123abcd__今日头条"},
		{ID: tabC.ID, URL: siteC, Title: "Peer C"},
	})
	stInfoA, _, err := reg.TabState(context.Background(), tabA.ID)
	if err != nil || stInfoA.Title != "今日头条" {
		t.Fatalf("TabState leaked internal focus tag: info=%+v err=%v", stInfoA, err)
	}
	subInitA, _, unsubA := reg.Subscribe(tabA.ID)
	unsubA()
	if subInitA.Title != "今日头条" {
		t.Fatalf("Subscribe initial meta leaked internal focus tag: %+v", subInitA)
	}

	ctrl.focMu.Lock()
	opsActA := append([]string(nil), ctrl.ops...)
	ctrl.focMu.Unlock()
	for _, op := range opsActA {
		if strings.HasPrefix(op, "minimize_others:") {
			t.Fatalf("Activate(tabA) must NEVER minimize live windows, got %v", opsActA)
		}
	}

	idxOf := func(list []string, target string) int {
		for i, s := range list {
			if s == target {
				return i
			}
		}
		return -1
	}
	// When tabA already has valid cached app metrics (TopBarHeight==0 && OuterHeight>0),
	// Activate(tabA) synchronously runs raise_window -> activate -> wait_painted while maximizing asynchronously!
	iRaise := idxOf(opsActA, "raise_window:"+tabA.ID)
	iAct := idxOf(opsActA, "activate:"+tabA.ID)
	iPaint := idxOf(opsActA, "wait_painted:"+tabA.ID)
	if iRaise < 0 || iAct < 0 || iPaint < 0 || !(iRaise < iAct && iAct < iPaint) {
		t.Fatalf("cached app Activate(tabA) order must be raise_window -> activate -> wait_painted, got %v", opsActA)
	}
	// And when metrics cache is invalidated, Activate runs synchronous raise_window -> ensure_maximized -> activate!
	deadlineAsyncMax := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadlineAsyncMax) {
		ctrl.focMu.Lock()
		hasMax := idxOf(ctrl.ops, "ensure_maximized:"+tabA.ID) >= 0
		ctrl.focMu.Unlock()
		if hasMax {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	reg.invalidateTabMetricsCache(tabA.ID)
	ctrl.focMu.Lock()
	ctrl.ops = nil
	ctrl.focMu.Unlock()
	if _, err := reg.Activate(context.Background(), tabA.ID); err != nil {
		t.Fatalf("Activate(tabA uncached): %v", err)
	}
	ctrl.focMu.Lock()
	opsUncached := append([]string(nil), ctrl.ops...)
	ctrl.focMu.Unlock()
	if !(idxOf(opsUncached, "raise_window:"+tabA.ID) >= 0 &&
		idxOf(opsUncached, "raise_window:"+tabA.ID) < idxOf(opsUncached, "ensure_maximized:"+tabA.ID) &&
		idxOf(opsUncached, "ensure_maximized:"+tabA.ID) < idxOf(opsUncached, "activate:"+tabA.ID)) {
		t.Fatalf("uncached Activate(tabA) must run raise_window -> ensure_maximized -> activate, got %v", opsUncached)
	}

	// 3. Verify shell.html #switch-poster + removal of 160ms revealLoadTimer + KILL reconnect + real first-frame boot probe
	shellBytes, err := os.ReadFile(filepath.Join("..", "web", "templates", "shell.html"))
	if err != nil {
		t.Fatalf("read shell.html: %v", err)
	}
	shellStr := string(shellBytes)
	for _, token := range []string{
		"#stream-frame.is-switching",
		"#switch-poster",
		"captureStreamPoster",
		"transition: opacity 100ms ease",
		"activateSeq",
		"revealStreamTimer",
		"ange-frame-sync",
		"ange-frame-ready",
		"ange-stream-killed",
		"streamKilled",
	} {
		if !strings.Contains(shellStr, token) {
			t.Fatalf("shell.html missing anti-flash / poster / KILL-reconnect token %q", token)
		}
	}
	if strings.Contains(shellStr, "revealLoadTimer") {
		t.Fatal("shell.html must NOT contain premature 160ms revealLoadTimer")
	}
	frameSyncJS := buildSelkiesFrameSyncJS()
	if !strings.Contains(frameSyncJS, "1800") {
		t.Fatalf("buildSelkiesFrameSyncJS must use 1800ms bootGuard fallback, got: %s", frameSyncJS)
	}

	var nodeBin string
	if p, lErr := exec.LookPath("node"); lErr == nil && p != "" {
		nodeBin = p
	} else if home, hErr := os.UserHomeDir(); hErr == nil && home != "" {
		c := filepath.Join(home, ".local", "bin", "node")
		if fi, sErr := os.Stat(c); sErr == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			nodeBin = c
		}
	}
	if nodeBin != "" {
		shStart := strings.Index(shellStr, "<script>")
		shEnd := strings.LastIndex(shellStr, "</script>")
		if shStart < 0 || shEnd <= shStart {
			t.Fatal("missing inline <script> in shell.html")
		}
		shellJS := shellStr[shStart+len("<script>") : shEnd]
		shellJS = strings.ReplaceAll(shellJS, "{{.ImmersiveMethod}}", store.ImmersiveMethodApp)

		shellJSFile := filepath.Join(t.TempDir(), "shell_inline.js")
		if wErr := os.WriteFile(shellJSFile, []byte(shellJS), 0o600); wErr != nil {
			t.Fatalf("write shell_inline.js: %v", wErr)
		}

		harness := fmt.Sprintf(`
const assert = require('assert');
const fs = require('fs');
const vm = require('vm');
const ORIGIN = ['https:', '', 'shell.local'].join('/');

// Part A: buildSelkiesFrameSyncJS ignores unready videoWidth===0 & hidden canvas, fires immediately when real frame ready, and detects KILL
let parentMsgs = [];
let winListeners = {};
let vfcQueue = [];
let vidListeners = {};
class FakeRawWS {
  constructor(u) { this.url = u; this._ls = {}; }
  addEventListener(t, fn) { (this._ls[t] = this._ls[t] || []).push(fn); }
  _emit(t, ev) { (this._ls[t] || []).forEach((fn) => fn(ev)); }
}
FakeRawWS.OPEN = 1;
const hiddenCanvas = {
  id: 'videoCanvas',
  width: 1920,
  height: 1080,
  style: { display: 'none' },
  getBoundingClientRect: () => ({ width: 0, height: 0 }),
};
const fakeVideo = {
  id: 'videoStream',
  readyState: 4,
  paused: false,
  videoWidth: 0,
  videoHeight: 0,
  style: { display: 'block', visibility: 'visible', opacity: '1' },
  getBoundingClientRect: () => ({ width: 1920, height: 1080 }),
  requestVideoFrameCallback(cb) { vfcQueue.push(cb); },
  addEventListener(ev, fn) { (vidListeners[ev] = vidListeners[ev] || []).push(fn); },
};
const bodyNode = { textContent: '' };
const window = {
  location: { origin: ORIGIN },
  parent: { postMessage(msg, origin) { parentMsgs.push({ msg, origin }); } },
  WebSocket: FakeRawWS,
  getComputedStyle(el) { return (el && el.style) || { display: 'block', visibility: 'visible', opacity: '1' }; },
  addEventListener(ev, fn) { (winListeners[ev] = winListeners[ev] || []).push(fn); },
  requestAnimationFrame(fn) { setTimeout(fn, 1); },
};
const document = {
  readyState: 'complete',
  body: bodyNode,
  documentElement: bodyNode,
  querySelectorAll(sel) {
    if (sel === 'video') return [fakeVideo];
    if (sel === 'canvas') return [hiddenCanvas];
    return [];
  },
  addEventListener() {},
};
(%s)();
// While videoWidth === 0 and #videoCanvas is display:none, boot probe MUST NOT prematurely emit ange-frame-ready!
assert.strictEqual(vfcQueue.length, 0, 'videoWidth===0 must not arm rVFC yet');
assert.strictEqual(parentMsgs.length, 0, 'must not emit premature ange-frame-ready while videoWidth===0');

// Now video decodes real dimensions (1920x1080) and emits resize/playing -> immediately arms rVFC and posts ange-frame-ready!
fakeVideo.videoWidth = 1920;
fakeVideo.videoHeight = 1080;
(vidListeners.resize || []).forEach((fn) => fn());
assert.strictEqual(vfcQueue.length, 1, 'ready videoStream must arm rVFC');
vfcQueue.shift()();
assert.strictEqual(parentMsgs.length, 1);
assert.deepStrictEqual(parentMsgs[0].msg, { type: 'ange-frame-ready', seq: 0 });

parentMsgs = [];
(winListeners.message || []).forEach((fn) => fn({ origin: ORIGIN, data: { type: 'ange-frame-sync', seq: 7 } }));
assert.strictEqual(vfcQueue.length, 1);
vfcQueue.shift()();
assert.strictEqual(parentMsgs.length, 0, 'must wait for 2nd decoded video frame');
assert.strictEqual(vfcQueue.length, 1);
vfcQueue.shift()();
assert.strictEqual(parentMsgs.length, 1);
assert.deepStrictEqual(parentMsgs[0].msg, { type: 'ange-frame-ready', seq: 7 });

// Simulate Selkies WebSocket receiving KILL -> must proactively notify parent with ange-stream-killed
parentMsgs = [];
const selkiesWS = new window.WebSocket('wss://shell.local/_s/ws');
selkiesWS._emit('message', { data: 'KILL' });
assert.strictEqual(parentMsgs.length, 1, 'WebSocket KILL must immediately post ange-stream-killed');
assert.deepStrictEqual(parentMsgs[0].msg, { type: 'ange-stream-killed' });

parentMsgs = [];
(winListeners.message || []).forEach((fn) => fn({ origin: ORIGIN, data: { type: 'ange-frame-sync', seq: 11 } }));
assert.strictEqual(parentMsgs.length, 1);
assert.deepStrictEqual(parentMsgs[0].msg, { type: 'ange-stream-killed', seq: 11 });

// Part B: shell.html #switch-poster snapshot capture (ignoring hidden #videoCanvas, capturing visible #videoStream),
// zero 160ms blind load reveal, seamless reveal ordering, fast KILL remount, and dual-window focus recovery
(async () => {
  const shCode = fs.readFileSync(%q, 'utf8');
  const shWinListeners = {};
  const shDocListeners = {};
  const frameListeners = {};
  const frameSentMsgs = [];
  const srcHistory = [];
  const fetchCalls = [];
  const posterDraws = [];
  const classEvents = [];
  let activeES = null;
  const elements = {};

  const innerHiddenCanvas = {
    id: 'videoCanvas',
    isConnected: true,
    width: 1920,
    height: 1080,
    style: { display: 'none', visibility: 'visible', opacity: '1' },
    getBoundingClientRect: () => ({ width: 0, height: 0 }),
  };
  const innerVisibleVideo = {
    id: 'videoStream',
    isConnected: true,
    readyState: 4,
    videoWidth: 1920,
    videoHeight: 1080,
    style: { display: 'block', visibility: 'visible', opacity: '1' },
    getBoundingClientRect: () => ({ width: 1280, height: 720 }),
  };

  const make2DCtx = (ownerId) => ({
    clearRect() {},
    drawImage(src, x, y, w, h) {
      if (ownerId === 'switch-poster') {
        posterDraws.push({ srcId: src && src.id, w, h });
      }
    },
    getImageData() {
      const arr = new Uint8ClampedArray(8 * 8 * 4);
      arr[0] = 42; arr[1] = 128; arr[2] = 220; arr[3] = 255; // non-black pixel
      return { data: arr };
    },
  });

  const makeEl = (id) => {
    let _src = id === 'stream-frame' ? 'about:blank' : '';
    const el = {
      id,
      value: '',
      textContent: '',
      width: 0,
      height: 0,
      clientWidth: 1280,
      clientHeight: 720,
      style: { top: '0', height: '100%%' },
      classList: {
        _s: new Set(),
        add(c) { this._s.add(c); classEvents.push('+' + id + '.' + c); },
        remove(c) { this._s.delete(c); classEvents.push('-' + id + '.' + c); },
        toggle(c, b) { if (b) this._s.add(c); else this._s.delete(c); },
        contains(c) { return this._s.has(c); },
      },
      getAttribute: (a) => (a === 'href' ? '/brand/icon' : ''),
      addEventListener(ev, fn) {
        if (id === 'stream-frame') (frameListeners[ev] = frameListeners[ev] || []).push(fn);
      },
      getContext() { return make2DCtx(id); },
      getBoundingClientRect: () => ({ width: 1280, height: 720 }),
      focus() {},
      contentDocument: {
        querySelectorAll(sel) {
          if (sel === 'video') return [innerVisibleVideo];
          if (sel === 'canvas') return [innerHiddenCanvas];
          return [];
        },
      },
      contentWindow: {
        getComputedStyle(target) { return (target && target.style) || { display: 'block', visibility: 'visible', opacity: '1' }; },
        postMessage(msg, origin) { frameSentMsgs.push({ msg, origin }); },
        open() { return { closed: false, focus() {} }; },
      },
      parentNode: { replaceChild() {} },
    };
    Object.defineProperty(el, 'src', {
      get() { return _src; },
      set(v) {
        _src = v;
        if (id === 'stream-frame') srcHistory.push(v);
      },
    });
    return el;
  };
  ['dynamic-favicon','stream-frame','switch-poster','boot-overlay','boot-label','launcher-overlay','launcher-form','launcher-input','toast-bar','toast-text'].forEach((id) => {
    elements[id] = makeEl(id);
  });
  const docObj = {
    title: 'AnGe-Chrome',
    visibilityState: 'visible',
    head: { appendChild() {} },
    documentElement: makeEl('html'),
    getElementById: (id) => elements[id] || makeEl(id),
    createElement: (t) => makeEl(t === 'canvas' ? 'probe-canvas' : t),
    querySelectorAll: () => [],
    addEventListener: (ev, fn) => { (shDocListeners[ev] = shDocListeners[ev] || []).push(fn); },
  };
  const storeMap = new Map();
  const ctx = {
    console,
    setTimeout,
    clearTimeout,
    URL,
    Blob: class FakeBlob { constructor(p) { this.raw = p.join(''); } },
    EventSource: class FakeES {
      constructor() { this._ls = {}; activeES = this; }
      addEventListener(t, fn) { (this._ls[t] = this._ls[t] || []).push(fn); }
      emit(t, d) { (this._ls[t] || []).forEach((fn) => fn({ data: JSON.stringify(d) })); }
      close() {}
    },
    sessionStorage: {
      getItem: (k) => (storeMap.has(k) ? storeMap.get(k) : null),
      setItem: (k, v) => storeMap.set(k, String(v)),
      removeItem: (k) => storeMap.delete(k),
    },
    history: { state: null, replaceState() {}, pushState() {} },
    navigator: { userAgent: 'Mozilla/5.0 Macintosh', platform: 'MacIntel', maxTouchPoints: 0, language: 'zh-CN', sendBeacon: () => true },
    document: docObj,
    fetch: async (p) => {
      fetchCalls.push(p);
      return { status: 200, ok: true, json: async () => ({ ok: true, tabId: 'tab_a', url: ORIGIN + '/a', title: 'A', chromeTopBarPx: 0, chromeOuterHeight: 1080, chromeInnerHeight: 1080 }) };
    },
  };
  ctx.window = {
    location: { origin: ORIGIN, pathname: '/@' + ORIGIN + '/a', search: '', hash: '' },
    innerWidth: 1280,
    innerHeight: 720,
    devicePixelRatio: 2,
    open: () => ({ closed: false, focus() {} }),
    addEventListener: (ev, fn) => { (shWinListeners[ev] = shWinListeners[ev] || []).push(fn); },
  };
  vm.runInNewContext(shCode, ctx);
  await new Promise((r) => setTimeout(r, 25));
  const streamEl = elements['stream-frame'];
  const posterEl = elements['switch-poster'];
  const bootEl = elements['boot-overlay'];
  assert.strictEqual(streamEl.src, '/_s/');

  // Initial non-blank boot MUST keep .is-switching and #boot-overlay visible even past 200ms after load until real ange-frame-ready!
  assert.strictEqual(streamEl.classList.contains('is-switching'), true, 'boot must wait for real first frame');
  assert.strictEqual(bootEl.classList.contains('hidden'), false, '#boot-overlay must stay visible until real first frame');
  (frameListeners.load || []).forEach((fn) => fn());
  await new Promise((r) => setTimeout(r, 190));
  assert.strictEqual(streamEl.classList.contains('is-switching'), true, 'frame load + 190ms must NOT prematurely unmask black canvas');

  // Real first frame arrives -> unmasks #stream-frame and hides #boot-overlay!
  (shWinListeners.message || []).forEach((fn) => fn({
    origin: ORIGIN,
    source: streamEl.contentWindow,
    data: { type: 'ange-frame-ready', seq: 0 },
  }));
  assert.strictEqual(streamEl.classList.contains('is-switching'), false);
  assert.strictEqual(bootEl.classList.contains('hidden'), true);

  // 1) Backgrounding captures visible #videoStream (ignoring display:none #videoCanvas!) onto #switch-poster BEFORE masking
  posterDraws.length = 0;
  docObj.visibilityState = 'hidden';
  (shDocListeners.visibilitychange || []).forEach((fn) => fn());
  assert.strictEqual(posterDraws.length, 1, 'visibilitychange:hidden must snapshot live stream onto #switch-poster');
  assert.strictEqual(posterDraws[0].srcId, 'videoStream', 'must pick visible #videoStream and never hidden #videoCanvas');
  assert.strictEqual(posterEl.classList.contains('visible'), true, '#switch-poster must stay visible across backgrounding');
  assert.strictEqual(streamEl.classList.contains('is-switching'), true, 'hidden must mask #stream-frame underneath poster');

  // 2) Quick foreground (< 1.2s) where stream replies ange-stream-killed -> clean-remounts while #switch-poster stays visible!
  frameSentMsgs.length = 0;
  srcHistory.length = 0;
  docObj.visibilityState = 'visible';
  (shDocListeners.visibilitychange || []).forEach((fn) => fn());
  await new Promise((r) => setTimeout(r, 25));
  assert.strictEqual(posterEl.classList.contains('visible'), true, '#switch-poster must keep covering stream while reconnecting');
  const syncMsg = frameSentMsgs.find((m) => m.msg && m.msg.type === 'ange-frame-sync');
  assert.ok(syncMsg && typeof syncMsg.msg.seq === 'number');

  (shWinListeners.message || []).forEach((fn) => fn({
    origin: ORIGIN,
    source: streamEl.contentWindow,
    data: { type: 'ange-stream-killed', seq: syncMsg.msg.seq },
  }));
  assert.deepStrictEqual(srcHistory, ['about:blank', '/_s/']);
  assert.strictEqual(posterEl.classList.contains('visible'), true, '#switch-poster stays visible across KILL remount');

  classEvents.length = 0;
  (shWinListeners.message || []).forEach((fn) => fn({
    origin: ORIGIN,
    source: streamEl.contentWindow,
    data: { type: 'ange-frame-ready', seq: 0 },
  }));
  assert.strictEqual(streamEl.classList.contains('is-switching'), false);
  assert.strictEqual(posterEl.classList.contains('visible'), false, 'ange-frame-ready must fade out #switch-poster');
  const idxUnmask = classEvents.indexOf('-stream-frame.is-switching');
  const idxUnposter = classEvents.indexOf('-switch-poster.visible');
  assert.ok(idxUnmask >= 0 && idxUnposter > idxUnmask, 'must unmask #stream-frame BEFORE fading out #switch-poster: ' + classEvents.join(','));

  // 3) yieldStreamForPopupTab() also snapshots visible #videoStream onto #switch-poster BEFORE setting frame.src = 'about:blank'
  posterDraws.length = 0;
  activeES.emit('popup', { type: 'popup', tabId: '', url: ORIGIN + '/child', openMode: 'fresh' });
  assert.strictEqual(posterDraws.length, 1, 'yieldStreamForPopupTab must capture #switch-poster before blanking iframe');
  assert.strictEqual(posterDraws[0].srcId, 'videoStream');
  assert.strictEqual(posterEl.classList.contains('visible'), true);
  assert.strictEqual(streamEl.src, 'about:blank');

  // Re-mount foreground and test side-by-side dual-window focus recovery (no ping-pong)
  docObj.visibilityState = 'hidden';
  (shDocListeners.visibilitychange || []).forEach((fn) => fn());
  docObj.visibilityState = 'visible';
  (shDocListeners.visibilitychange || []).forEach((fn) => fn());
  await new Promise((r) => setTimeout(r, 25));
  (shWinListeners.message || []).forEach((fn) => fn({
    origin: ORIGIN,
    source: streamEl.contentWindow,
    data: { type: 'ange-frame-ready', seq: 0 },
  }));

  srcHistory.length = 0;
  fetchCalls.length = 0;
  (shWinListeners.message || []).forEach((fn) => fn({
    origin: ORIGIN,
    source: streamEl.contentWindow,
    data: { type: 'ange-stream-killed' },
  }));
  assert.deepStrictEqual(srcHistory, [], 'unfocused side-by-side window must not auto-remount on passive KILL');

  (shWinListeners.focus || []).forEach((fn) => fn());
  assert.strictEqual(streamEl.classList.contains('is-switching'), true);
  await new Promise((r) => setTimeout(r, 25));
  assert.ok(fetchCalls.includes('/shell/api/tabs/tab_a/activate'));
  assert.deepStrictEqual(srcHistory, ['about:blank', '/_s/']);

  (shWinListeners.message || []).forEach((fn) => fn({
    origin: ORIGIN,
    source: streamEl.contentWindow,
    data: { type: 'ange-frame-ready', seq: 0 },
  }));
  assert.strictEqual(streamEl.classList.contains('is-switching'), false);

  console.log('FRAME_SYNC_JS_OK');
})().catch((err) => { console.error(err); process.exit(1); });
`, "function(){"+frameSyncJS+"}", shellJSFile)
		out, runErr := exec.Command(nodeBin, "-e", harness).CombinedOutput()
		if runErr != nil || !strings.Contains(string(out), "FRAME_SYNC_JS_OK") {
			t.Fatalf("buildSelkiesFrameSyncJS & shell.html poster/KILL Node test failed: err=%v\nout=%s", runErr, string(out))
		}
	}
}

type flakyFirstArmMediaGateController struct {
	fakeAppWindowTabController

	flakyMu  sync.Mutex
	failNext bool
	attempts map[string]int
}

func (f *flakyFirstArmMediaGateController) ArmTabMediaGate(ctx context.Context, tabID string, onReleased func(tabID string)) error {
	f.flakyMu.Lock()
	if f.attempts == nil {
		f.attempts = make(map[string]int)
	}
	f.attempts[tabID]++
	shouldFail := f.failNext
	if shouldFail {
		f.failNext = false
	}
	f.flakyMu.Unlock()
	if shouldFail {
		return errors.New("renderer not ready yet")
	}
	return f.fakeAppWindowTabController.ArmTabMediaGate(ctx, tabID, onReleased)
}

func TestAllNewTabsEnforceMediaGatePolicyStrictlyWithRetry(t *testing.T) {
	coldURL := makeTestAddr("https", "video.local", "/cold-watch")
	freshPopupURL := makeTestAddr("https", "video.local", "/inpage-fresh")
	nativePopupURL := makeTestAddr("https", "video.local", "/inpage-popup")
	adoptPopupURL := makeTestAddr("https", "video.local", "/inpage-adopt")
	launchWarmURL := makeTestAddr("https", "video.local", "/launch-warm")

	ctrl := &flakyFirstArmMediaGateController{
		fakeAppWindowTabController: fakeAppWindowTabController{
			fakeMediaGateTabController: fakeMediaGateTabController{
				fakeMediaTabController: fakeMediaTabController{
					fakeTabController: fakeTabController{
						tabs: []cdp.TabInfo{
							{ID: "blank_0", URL: "about:blank"},
							{ID: "warm_launch_1", URL: launchWarmURL, Title: "Launch Prewarmed"},
						},
					},
				},
			},
			launcherReady: true,
		},
	}
	currentPolicy := store.NewTabMediaPolicyPause
	reg := newTabRegistry(ctrl, nil)
	reg.ensureAwake = func(ctx context.Context) error { return nil }
	reg.immersiveEnabled = func() bool { return true }
	reg.immersiveMethod = func() string { return store.ImmersiveMethodApp }
	reg.newTabMediaPolicy = func() string { return currentPolicy }

	isArmed := func(id string) bool {
		ctrl.gateMu.Lock()
		defer ctrl.gateMu.Unlock()
		return ctrl.armed[id] != nil
	}

	// === Phase A: newTabMediaPolicy == "pause" -> EVERY open/claim/adopt/refresh path strictly arms media gate ===

	// 1. External cold open with transient 1st ArmTabMediaGate error -> retries after 80ms and arms gate!
	ctrl.flakyMu.Lock()
	ctrl.failNext = true
	ctrl.flakyMu.Unlock()

	coldTab, err := reg.OpenOrAttachWithFullOptions(context.Background(), "", coldURL, "zh-CN", "dark", false)
	if err != nil {
		t.Fatalf("OpenOrAttachWithFullOptions(cold): %v", err)
	}
	if !isArmed(coldTab.ID) {
		t.Fatalf("external cold open (%s) MUST arm media gate after retry under pause policy", coldTab.ID)
	}
	ctrl.flakyMu.Lock()
	gotAttempts := ctrl.attempts[coldTab.ID]
	ctrl.flakyMu.Unlock()
	if gotAttempts != 2 {
		t.Fatalf("expected 2 ArmTabMediaGate attempts after 1st transient error, got %d", gotAttempts)
	}
	_, _, unsubCold := reg.Subscribe(coldTab.ID)
	defer unsubCold()

	// 2. External /launch handoff (wantTabID="warm_launch_1") -> MUST arm gate!
	launchTab, err := reg.OpenOrAttachWithFullOptions(context.Background(), "warm_launch_1", launchWarmURL, "zh-CN", "dark", false)
	if err != nil {
		t.Fatalf("OpenOrAttachWithFullOptions(/launch): %v", err)
	}
	if !isArmed(launchTab.ID) {
		t.Fatalf("/launch external cold open (%s) MUST arm media gate under pause policy", launchTab.ID)
	}

	// 3. In-page clicked fresh popup (#__t=__new__, even if legacy client sends fromPopup=true) -> MUST strictly arm gate!
	freshTab, err := reg.OpenOrAttachWithFullOptions(context.Background(), "", freshPopupURL, "zh-CN", "dark", true)
	if err != nil {
		t.Fatalf("OpenOrAttachWithFullOptions(freshPopup): %v", err)
	}
	if !isArmed(freshTab.ID) {
		t.Fatalf("in-page clicked fresh popup (%s) MUST strictly arm media gate under pause policy", freshTab.ID)
	}

	// 4. In-page native popup discovered by reconcilePages (#__t=<popupId>) + AdoptPopup + F5 reload -> ALL strictly arm gate!
	ctrl.mu.Lock()
	ctrl.tabs = append(ctrl.tabs,
		cdp.TabInfo{ID: "popup_inpage_9", URL: nativePopupURL, Title: "InPage Popup"},
		cdp.TabInfo{ID: "popup_adopt_10", URL: adoptPopupURL, Title: "Adopt Popup"},
	)
	snapPages := append([]cdp.TabInfo(nil), ctrl.tabs...)
	ctrl.mu.Unlock()
	reg.reconcilePages(snapPages)

	claimedPopup, err := reg.OpenOrAttachWithFullOptions(context.Background(), "popup_inpage_9", nativePopupURL, "zh-CN", "dark", true)
	if err != nil {
		t.Fatalf("OpenOrAttachWithFullOptions(claim in-page popup): %v", err)
	}
	if !isArmed(claimedPopup.ID) {
		t.Fatalf("claiming in-page popup (%s) MUST strictly arm media gate under pause policy", claimedPopup.ID)
	}

	adoptedPopup, err := reg.AdoptPopup(context.Background(), coldTab.ID, "popup_adopt_10")
	if err != nil {
		t.Fatalf("AdoptPopup(popup_adopt_10): %v", err)
	}
	if !isArmed(adoptedPopup.ID) {
		t.Fatalf("AdoptPopup (%s) MUST strictly arm media gate under pause policy", adoptedPopup.ID)
	}

	refreshedPopup, err := reg.OpenOrAttachWithFullOptions(context.Background(), "popup_inpage_9", nativePopupURL, "zh-CN", "dark", false)
	if err != nil {
		t.Fatalf("OpenOrAttachWithFullOptions(F5 refresh): %v", err)
	}
	if !isArmed(refreshedPopup.ID) {
		t.Fatalf("F5 refresh on (%s) MUST enforce pause media gate", refreshedPopup.ID)
	}

	// === Phase B: newTabMediaPolicy == "autoplay" -> ALL paths disarm / never arm media gate ===
	currentPolicy = store.NewTabMediaPolicyAutoplay

	autoCold, err := reg.OpenOrAttachWithFullOptions(context.Background(), "", makeTestAddr("https", "video.local", "/auto-1"), "zh-CN", "dark", false)
	if err != nil {
		t.Fatalf("OpenOrAttachWithFullOptions(autoplay cold): %v", err)
	}
	if isArmed(autoCold.ID) {
		t.Fatalf("autoplay policy must NOT arm media gate on new tab (%s)", autoCold.ID)
	}
	// Reloading previously armed popup_inpage_9 under autoplay policy must disarm its gate!
	if _, err := reg.OpenOrAttachWithFullOptions(context.Background(), "popup_inpage_9", nativePopupURL, "zh-CN", "dark", false); err != nil {
		t.Fatalf("OpenOrAttachWithFullOptions(autoplay reload): %v", err)
	}
	if isArmed("popup_inpage_9") {
		t.Fatal("autoplay policy reload must disarm previously armed media gate on popup_inpage_9")
	}

	// 5. Verify shell.html boot() never passes fromPopup bypass flag for #__t=__new__ or #__t=<popupId>
	nodeBin := findNodeBinaryForTest()
	if nodeBin != "" {
		shellBytes, err := os.ReadFile(filepath.Join("..", "web", "templates", "shell.html"))
		if err != nil {
			t.Fatalf("read shell.html: %v", err)
		}
		shStr := string(shellBytes)
		if strings.Contains(shStr, "fromPopup") || strings.Contains(shStr, "bootFromPopup") {
			t.Fatal("shell.html must not contain bootFromPopup / fromPopup media-gate bypass")
		}
		shStart := strings.Index(shStr, "<script>")
		shEnd := strings.LastIndex(shStr, "</script>")
		shellJS := strings.ReplaceAll(shStr[shStart+len("<script>"):shEnd], "{{.ImmersiveMethod}}", store.ImmersiveMethodApp)
		shellJSFile := filepath.Join(t.TempDir(), "shell_strict_policy.js")
		if err := os.WriteFile(shellJSFile, []byte(shellJS), 0o600); err != nil {
			t.Fatalf("write shell_strict_policy.js: %v", err)
		}

		jsHarness := fmt.Sprintf(`
const assert = require('assert');
const fs = require('fs');
const vm = require('vm');
const shCode = fs.readFileSync(%q, 'utf8');
const ORIGIN = ['https:', '', 'shell.local'].join('/');
const VID = ['https:', '', 'video.local', 'v1'].join('/');

async function bootScenario(hash, openerObj) {
  let openBody = null;
  const makeEl = (id) => ({
    id, src: 'about:blank', value: '', textContent: '',
    style: { top: '0', height: '100%%' },
    classList: { _s: new Set(), add(c){this._s.add(c);}, remove(c){this._s.delete(c);}, toggle(){}, contains(c){return this._s.has(c);} },
    getAttribute: () => '/brand/icon',
    addEventListener() {},
    focus() {},
    contentWindow: { postMessage() {}, open: () => null },
    parentNode: { replaceChild() {} },
  });
  const els = {};
  ['dynamic-favicon','stream-frame','switch-poster','boot-overlay','boot-label','launcher-overlay','launcher-form','launcher-input','toast-bar','toast-text'].forEach((id) => { els[id] = makeEl(id); });
  const storeMap = new Map();
  const ctx = {
    console, setTimeout, clearTimeout, URL,
    Blob: class { constructor() {} },
    EventSource: class { addEventListener() {} close() {} },
    sessionStorage: { getItem: (k) => storeMap.get(k) || null, setItem: (k, v) => storeMap.set(k, String(v)), removeItem: (k) => storeMap.delete(k) },
    history: { state: null, replaceState() {}, pushState() {} },
    navigator: { userAgent: 'Mozilla/5.0 Macintosh', platform: 'MacIntel', maxTouchPoints: 0, language: 'zh-CN', sendBeacon: () => true },
    document: {
      title: 'AnGe', visibilityState: 'visible', head: { appendChild() {} }, documentElement: makeEl('html'),
      getElementById: (id) => els[id] || makeEl(id), createElement: (t) => makeEl(t), querySelectorAll: () => [], addEventListener() {},
    },
    fetch: async (p, opts) => {
      if (p === '/shell/api/tabs/open') openBody = JSON.parse(opts.body);
      return { status: 200, ok: true, json: async () => ({ ok: true, tabId: 'tab_1', url: VID, title: 'V', chromeTopBarPx: 0, chromeOuterHeight: 1080, chromeInnerHeight: 1080 }) };
    },
  };
  ctx.window = {
    location: { origin: ORIGIN, pathname: '/@' + VID, search: '', hash },
    opener: openerObj,
    innerHeight: 1080, devicePixelRatio: 2, open: () => null, addEventListener() {},
  };
  vm.runInNewContext(shCode, ctx);
  await new Promise((r) => setTimeout(r, 25));
  return { openBody };
}

(async () => {
  for (const [hash, opener] of [['#__t=__new__', { closed: false }], ['#__t=popup_9', { closed: false }], ['#__t=warm_1', null], ['', null]]) {
    const res = await bootScenario(hash, opener);
    assert.strictEqual(res.openBody.fromPopup, undefined, 'boot() must never send fromPopup bypass for hash=' + hash);
  }
  console.log('STRICT_POLICY_BOOT_OK');
})().catch((e) => { console.error(e); process.exit(1); });
`, shellJSFile)
		out, runErr := exec.Command(nodeBin, "-e", jsHarness).CombinedOutput()
		if runErr != nil || !strings.Contains(string(out), "STRICT_POLICY_BOOT_OK") {
			t.Fatalf("Node VM strict policy boot verification failed: %v\n%s", runErr, string(out))
		}
	}
}

func TestWaylandForeignToplevelRaiseWindowEndpointOverUnixSocket(t *testing.T) {
	const secretToken = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"

	scriptBytes, err := os.ReadFile(filepath.Join("..", "..", "deploy", "init", "20-chrome-keepalive.sh"))
	if err != nil {
		t.Fatalf("ReadFile 20-chrome-keepalive.sh: %v", err)
	}
	scriptText := string(scriptBytes)
	const beginMarker = "# BEGIN_ANGE_APP_LAUNCHER_PY\n"
	const endMarker = "# END_ANGE_APP_LAUNCHER_PY"
	bIdx := strings.Index(scriptText, beginMarker)
	eIdx := strings.Index(scriptText, endMarker)
	if bIdx < 0 || eIdx <= bIdx {
		t.Fatal("failed to locate app launcher Python markers in 20-chrome-keepalive.sh")
	}
	pyCode := scriptText[bIdx+len(beginMarker) : eIdx]

	pyPath := findWorkingPython3()
	if pyPath == "" {
		t.Skip("working python3 not found on PATH")
	}

	tmpDir := t.TempDir()
	launcherPyPath := filepath.Join(tmpDir, "ange-app-launcher.py")
	if err := os.WriteFile(launcherPyPath, []byte(pyCode), 0o755); err != nil {
		t.Fatalf("WriteFile ange-app-launcher.py: %v", err)
	}

	driverPy := `
import importlib.util
import json
import os
import socket
import struct
import threading
import time
import types

launcher_path = os.environ["TEST_LAUNCHER_PY"]
secret_token = os.environ["TEST_SECRET_TOKEN"]
xdg_dir = os.environ["TEST_XDG_DIR"]

spec = importlib.util.spec_from_file_location("ange_app_launcher", launcher_path)
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)
handler_cls = mod.make_handler(9224, secret_token)
dummy_server = types.SimpleNamespace(server_name="localhost", server_port=9224)

class MockWaylandCompositor:
    def __init__(self, expected_sock_path: str):
        self.expected_sock_path = expected_sock_path
        self.received_actions = []
        self.delayed_token = ""
        self._threads = []

    def connect_client(self, sock_path: str, timeout_sec: float) -> socket.socket:
        assert sock_path == self.expected_sock_path, f"unexpected Wayland socket path {sock_path} != {self.expected_sock_path}"
        c_sock, s_sock = socket.socketpair(socket.AF_UNIX, socket.SOCK_STREAM)
        c_sock.settimeout(max(0.015, timeout_sec))
        t = threading.Thread(target=self._handle_client, args=(s_sock,), daemon=True)
        t.start()
        self._threads.append(t)
        return c_sock

    def close(self):
        for t in self._threads:
            t.join(timeout=1.0)

    def _handle_client(self, conn: socket.socket):
        conn.settimeout(1.0)
        buf = bytearray()
        reg_id = 0
        mgr_id = 0
        seat_id = 0
        handles = {}
        try:
            while True:
                chunk = conn.recv(4096)
                if not chunk:
                    break
                buf.extend(chunk)
                frames = mod.wl_parse_frames(buf)
                for obj_id, opcode, payload in frames:
                    if obj_id == 1 and opcode == 1:
                        # wl_display.get_registry(new_id)
                        reg_id = struct.unpack("<I", payload[:4])[0]
                        conn.sendall(
                            mod.wl_pack_msg(reg_id, 0, mod.wl_pack_uint32(10) + mod.wl_pack_string("wl_seat") + mod.wl_pack_uint32(5))
                            + mod.wl_pack_msg(reg_id, 0, mod.wl_pack_uint32(20) + mod.wl_pack_string("zwlr_foreign_toplevel_manager_v1") + mod.wl_pack_uint32(3))
                        )
                    elif obj_id == 1 and opcode == 0:
                        # wl_display.sync(callback_id)
                        cb_id = struct.unpack("<I", payload[:4])[0]
                        conn.sendall(mod.wl_pack_msg(cb_id, 0, mod.wl_pack_uint32(1)))
                    elif reg_id and obj_id == reg_id and opcode == 0:
                        # wl_registry.bind(name, interface_str, version, new_id)
                        iface, next_off = mod.wl_unpack_string(payload, 4)
                        ver, new_id = struct.unpack_from("<II", payload, next_off)
                        if iface == "wl_seat":
                            seat_id = new_id
                        elif iface == "zwlr_foreign_toplevel_manager_v1":
                            mgr_id = new_id
                            assert ver == 3, f"expected manager version 3, got {ver}"
                            entries = [
                                (0xFF000001, "今日头条", "google-chrome", [0, 1]),
                                (0xFF000002, "__ag_focus_cafebabe__今日头条", "google-chrome", [0, 1]),
                                (0xFF000003, "扩展程序", "", [0]),
                                (0xFF000004, "扩展程序", "google-chrome", [0]),
                            ]
                            out = bytearray()
                            for hid, title, app_id, states in entries:
                                handles[hid] = {"title": title, "app_id": app_id}
                                out.extend(mod.wl_pack_msg(mgr_id, 0, mod.wl_pack_uint32(hid)))
                                out.extend(mod.wl_pack_msg(hid, 0, mod.wl_pack_string(title)))
                                out.extend(mod.wl_pack_msg(hid, 1, mod.wl_pack_string(app_id)))
                                st_bytes = b"".join(struct.pack("<I", s) for s in states)
                                out.extend(mod.wl_pack_msg(hid, 4, mod.wl_pack_uint32(len(st_bytes)) + st_bytes))
                                out.extend(mod.wl_pack_msg(hid, 5, b""))
                            conn.sendall(bytes(out))
                            if self.delayed_token:
                                tok = self.delayed_token
                                def send_delayed():
                                    time.sleep(0.03)
                                    try:
                                        conn.sendall(
                                            mod.wl_pack_msg(0xFF000001, 0, mod.wl_pack_string(tok + "今日头条"))
                                            + mod.wl_pack_msg(0xFF000001, 5, b"")
                                        )
                                    except OSError:
                                        pass
                                threading.Thread(target=send_delayed, daemon=True).start()
                    elif obj_id in handles:
                        if opcode == 3:
                            self.received_actions.append((obj_id, "unset_minimized", 0))
                        elif opcode == 0:
                            self.received_actions.append((obj_id, "set_maximized", 0))
                        elif opcode == 4:
                            arg_seat = struct.unpack("<I", payload[:4])[0]
                            self.received_actions.append((obj_id, "activate", arg_seat, arg_seat == seat_id))
        except socket.timeout:
            pass
        finally:
            try:
                conn.close()
            except OSError:
                pass

def send_http_over_unix_pair(raw_req: bytes) -> tuple[int, bytes]:
    c_sock, s_sock = socket.socketpair(socket.AF_UNIX, socket.SOCK_STREAM)
    def run_server():
        try:
            handler_cls(s_sock, ("127.0.0.1", 55100), dummy_server)
        finally:
            try:
                s_sock.close()
            except OSError:
                pass
    t_srv = threading.Thread(target=run_server, daemon=True)
    t_srv.start()
    try:
        c_sock.sendall(raw_req)
        try:
            c_sock.shutdown(socket.SHUT_WR)
        except OSError:
            pass
        resp = b""
        while True:
            chunk = c_sock.recv(4096)
            if not chunk:
                break
            resp += chunk
    finally:
        c_sock.close()
        t_srv.join(timeout=5.0)
    head, body = resp.split(b"\r\n\r\n", 1)
    status = int(head.splitlines()[0].split()[1])
    return status, body

sock_path = os.path.join(xdg_dir, "wayland-0")
os.environ["XDG_RUNTIME_DIR"] = xdg_dir
os.environ["WAYLAND_DISPLAY"] = "wayland-0"

# 1) Wrong token -> 403 Forbidden
bad_req = (
    b"POST /raise-window HTTP/1.1\r\n"
    b"Host: 127.0.0.1:9224\r\n"
    b"X-AnGe-Launcher-Token: wrong\r\n"
    b"Content-Length: 2\r\n\r\n{}"
)
st, _ = send_http_over_unix_pair(bad_req)
assert st == 403, f"expected 403 on bad token, got {st}"

# 2) Missing Wayland socket -> graceful 200 {"ok": true, "raised": false}
body_missing = json.dumps({"matchToken": "__ag_focus_cafebabe__", "title": "今日头条", "timeoutMs": 60}).encode()
req_missing = (
    f"POST /raise-window HTTP/1.1\r\nHost: 127.0.0.1:9224\r\nX-AnGe-Launcher-Token: {secret_token}\r\n"
    f"Content-Length: {len(body_missing)}\r\n\r\n"
).encode() + body_missing
st, raw_b = send_http_over_unix_pair(req_missing)
assert st == 200, f"expected 200 when socket missing, got {st}"
j_missing = json.loads(raw_b.decode())
assert j_missing.get("ok") is True and j_missing.get("raised") is False, f"unexpected response {j_missing}"

with open(sock_path, "wb") as sf:
    sf.write(b"")

comp = MockWaylandCompositor(sock_path)
mod.connect_wayland_socket = comp.connect_client
try:
    # 3) Exact matchToken disambiguates two identical '今日头条' windows and emits unset_minimized -> set_maximized -> activate(seat)
    b1 = json.dumps({"matchToken": "__ag_focus_cafebabe__", "title": "今日头条", "timeoutMs": 180}).encode()
    r1 = (
        f"POST /raise-window HTTP/1.1\r\nHost: 127.0.0.1:9224\r\nX-AnGe-Launcher-Token: {secret_token}\r\n"
        f"Content-Length: {len(b1)}\r\n\r\n"
    ).encode() + b1
    st, raw_b1 = send_http_over_unix_pair(r1)
    assert st == 200, f"expected 200 on matchToken raise, got {st}"
    j1 = json.loads(raw_b1.decode())
    assert j1.get("ok") is True and j1.get("raised") is True, f"expected raised=True, got {j1}"
    assert j1.get("matchedTitle") == "__ag_focus_cafebabe__今日头条", f"unexpected matchedTitle {j1}"
    assert len(comp.received_actions) == 3, f"expected 3 toplevel actions, got {comp.received_actions}"
    assert comp.received_actions[0] == (0xFF000002, "unset_minimized", 0)
    assert comp.received_actions[1] == (0xFF000002, "set_maximized", 0)
    assert comp.received_actions[2][0] == 0xFF000002 and comp.received_actions[2][1] == "activate" and comp.received_actions[2][3] is True

    # 4) Delayed Wayland title event within timeoutMs succeeds event-driven
    comp.received_actions.clear()
    comp.delayed_token = "__ag_focus_feedface__"
    b2 = json.dumps({"matchToken": "__ag_focus_feedface__", "title": "今日头条", "timeoutMs": 250}).encode()
    r2 = (
        f"POST /raise-window HTTP/1.1\r\nHost: 127.0.0.1:9224\r\nX-AnGe-Launcher-Token: {secret_token}\r\n"
        f"Content-Length: {len(b2)}\r\n\r\n"
    ).encode() + b2
    st, raw_b2 = send_http_over_unix_pair(r2)
    comp.delayed_token = ""
    j2 = json.loads(raw_b2.decode())
    assert st == 200 and j2.get("raised") is True, f"expected delayed title match raised=True, got {st} {j2}"
    assert comp.received_actions[0] == (0xFF000001, "unset_minimized", 0)

    # 5) chrome:// title-only match prefers Chrome window with non-empty app_id (0xFF000004 over 0xFF000003)
    comp.received_actions.clear()
    b3 = json.dumps({"title": "扩展程序", "timeoutMs": 120}).encode()
    r3 = (
        f"POST /raise-window HTTP/1.1\r\nHost: 127.0.0.1:9224\r\nX-AnGe-Launcher-Token: {secret_token}\r\n"
        f"Content-Length: {len(b3)}\r\n\r\n"
    ).encode() + b3
    st, raw_b3 = send_http_over_unix_pair(r3)
    j3 = json.loads(raw_b3.decode())
    assert st == 200 and j3.get("raised") is True, f"expected chrome:// title match, got {st} {j3}"
    assert comp.received_actions[0][0] == 0xFF000004, f"expected Chrome app_id handle 0xFF000004, got {comp.received_actions}"

    # 6) Unmatched token returns graceful 200 {"ok": true, "raised": false}
    comp.received_actions.clear()
    b4 = json.dumps({"matchToken": "__ag_focus_99999999__", "title": "不存在", "timeoutMs": 30}).encode()
    r4 = (
        f"POST /raise-window HTTP/1.1\r\nHost: 127.0.0.1:9224\r\nX-AnGe-Launcher-Token: {secret_token}\r\n"
        f"Content-Length: {len(b4)}\r\n\r\n"
    ).encode() + b4
    st, raw_b4 = send_http_over_unix_pair(r4)
    j4 = json.loads(raw_b4.decode())
    assert st == 200 and j4.get("ok") is True and j4.get("raised") is False, f"expected unmatched raised=False, got {st} {j4}"
finally:
    comp.close()

print("WAYLAND_RAISE_ENDPOINT_OK")
`
	cmd := exec.Command(pyPath, "-c", driverPy)
	cmd.Env = append(os.Environ(),
		"TEST_LAUNCHER_PY="+launcherPyPath,
		"TEST_SECRET_TOKEN="+secretToken,
		"TEST_XDG_DIR="+tmpDir,
	)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "WAYLAND_RAISE_ENDPOINT_OK") {
		t.Fatalf("Wayland /raise-window Python Unix-socket test failed: %v\nOutput:\n%s", err, string(out))
	}
}

func TestKeepaliveScriptExtensionIconExtractionAndAdminLogoUI(t *testing.T) {
	// 1. Verify settings.js, keys.js, and admin.css render real extension logo with onerror fallback
	settingsBytes, err := os.ReadFile(filepath.Join("..", "web", "admin", "views", "settings.js"))
	if err != nil {
		t.Fatalf("read settings.js: %v", err)
	}
	keysBytes, err := os.ReadFile(filepath.Join("..", "web", "admin", "views", "keys.js"))
	if err != nil {
		t.Fatalf("read keys.js: %v", err)
	}
	cssBytes, err := os.ReadFile(filepath.Join("..", "web", "admin", "admin.css"))
	if err != nil {
		t.Fatalf("read admin.css: %v", err)
	}
	for _, tok := range []string{"/admin/api/extensions/${item.id}/icon", "ext-logo-img", "has-real-logo", "logoImg.onerror"} {
		if !strings.Contains(string(settingsBytes), tok) {
			t.Fatalf("settings.js missing real extension logo token %q", tok)
		}
	}
	for _, tok := range []string{"/admin/api/extensions/${item.id}/icon", "kp-ext-logo-img", "has-real-logo", "miniImg.onerror"} {
		if !strings.Contains(string(keysBytes), tok) {
			t.Fatalf("keys.js missing 18px extension logo token %q", tok)
		}
	}
	for _, tok := range []string{".ext-logo-img", ".kp-ext-logo-img", "object-fit: contain"} {
		if !strings.Contains(string(cssBytes), tok) {
			t.Fatalf("admin.css missing extension logo style %q", tok)
		}
	}

	// 2. Offline Python unit test for resolve_extension_icon & GET /extension-icon in 20-chrome-keepalive.sh
	scriptPath := filepath.Join("..", "..", "deploy", "init", "20-chrome-keepalive.sh")
	pyBin := "/usr/bin/python3"
	if _, sErr := os.Stat(pyBin); sErr != nil {
		found, lErr := exec.LookPath("python3")
		if lErr != nil {
			t.Skip("python3 not installed")
		}
		pyBin = found
	}
	tmpDir := t.TempDir()
	absScript, _ := filepath.Abs(scriptPath)
	harnessPath := filepath.Join(tmpDir, "test_ext_icon.py")
	pyCode := `import json
import os
import sys

script_path = sys.argv[1]
work_dir = sys.argv[2]

with open(script_path, "r", encoding="utf-8") as f:
    src = f.read()
s = src.index("# BEGIN_ANGE_APP_LAUNCHER_PY") + len("# BEGIN_ANGE_APP_LAUNCHER_PY")
e = src.index("# END_ANGE_APP_LAUNCHER_PY", s)
launcher_code = src[s:e].strip()
main_idx = launcher_code.rfind("\nif __name__ ==")
ns = {}
exec(compile(launcher_code[:main_idx], "ange-app-launcher.py", "exec"), ns)
resolve_extension_icon = ns["resolve_extension_icon"]

adguard_id = "bgnkhhnnamicmpeenaelnjfhikgbkllg"
png_16 = b"\x89PNG\r\n\x1a\nSMALL16"
png_128 = b"\x89PNG\r\n\x1a\nLARGE128"

# 1. Picks highest version dir (1.10.0_0 > 1.2.0_0) and largest icon size (128 > 16)
v_old = os.path.join(work_dir, "Default", "Extensions", adguard_id, "1.2.0_0")
v_new = os.path.join(work_dir, "Default", "Extensions", adguard_id, "1.10.0_0", "icons")
os.makedirs(v_old, exist_ok=True)
os.makedirs(v_new, exist_ok=True)
with open(os.path.join(v_old, "manifest.json"), "w", encoding="utf-8") as f:
    json.dump({"icons": {"128": "old.png"}}, f)
with open(os.path.join(v_old, "old.png"), "wb") as f:
    f.write(png_16)

new_root = os.path.dirname(v_new)
with open(os.path.join(new_root, "manifest.json"), "w", encoding="utf-8") as f:
    json.dump({"icons": {"16": "icons/16.png", "128": "icons/128.png"}}, f)
with open(os.path.join(v_new, "16.png"), "wb") as f:
    f.write(png_16)
with open(os.path.join(v_new, "128.png"), "wb") as f:
    f.write(png_128)

st, ctype, raw = resolve_extension_icon(work_dir, adguard_id)
assert st == 200 and ctype == "image/png" and raw == png_128, (st, ctype, raw)

# 2. Symlink escape & .. traversal MUST be rejected, falling back to safe action.default_icon
outside_secret = os.path.join(work_dir, "outside.png")
with open(outside_secret, "wb") as f:
    f.write(b"\x89PNG\r\n\x1a\nSECRET")

sym_id = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
sym_dir = os.path.join(work_dir, "Default", "Extensions", sym_id, "1.0.0")
os.makedirs(sym_dir, exist_ok=True)
os.symlink(outside_secret, os.path.join(sym_dir, "escape_link.png"))
safe_svg = b'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><rect width="16" height="16"/></svg>'
with open(os.path.join(sym_dir, "safe.svg"), "wb") as f:
    f.write(safe_svg)
with open(os.path.join(sym_dir, "manifest.json"), "w", encoding="utf-8") as f:
    json.dump({
        "icons": {"128": "../outside.png", "64": "escape_link.png"},
        "action": {"default_icon": "safe.svg"},
    }, f)

st2, ctype2, raw2 = resolve_extension_icon(work_dir, sym_id)
assert st2 == 200 and ctype2 == "image/svg+xml" and raw2 == safe_svg, (st2, ctype2, raw2)

# 3. Malicious SVG containing <script> MUST be rejected with 404
xss_id = "cccccccccccccccccccccccccccccccc"
xss_dir = os.path.join(work_dir, "Default", "Extensions", xss_id, "1.0.0")
os.makedirs(xss_dir, exist_ok=True)
with open(os.path.join(xss_dir, "bad.svg"), "wb") as f:
    f.write(b'<svg><script>alert(1)</script></svg>')
with open(os.path.join(xss_dir, "manifest.json"), "w", encoding="utf-8") as f:
    json.dump({"icons": {"128": "bad.svg"}}, f)
st3, _, _ = resolve_extension_icon(work_dir, xss_id)
assert st3 == 404, st3

print("EXT_ICON_PY_TEST_OK")
`
	if err := os.WriteFile(harnessPath, []byte(pyCode), 0o600); err != nil {
		t.Fatalf("write pyCode: %v", err)
	}
	out, err := exec.Command(pyBin, harnessPath, absScript, tmpDir).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "EXT_ICON_PY_TEST_OK") {
		t.Fatalf("offline python extension icon test failed: err=%v\nout=%s", err, string(out))
	}
}

func TestSweepOrphanTabsResolvesImmersiveMethodUnderSweepLockOnHotSwitch(t *testing.T) {
	ctrl := &fakeAppWindowTabController{
		fakeMediaGateTabController: fakeMediaGateTabController{
			fakeMediaTabController: fakeMediaTabController{
				fakeTabController: fakeTabController{
					tabs: []cdp.TabInfo{{ID: "boot_blank", URL: "about:blank", Title: "about:blank"}},
				},
			},
		},
		launcherReady: true,
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, fakeShellDriver{}, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	var methodMu sync.Mutex
	curMethod := store.ImmersiveMethodApp
	setMethod := func(m string) {
		methodMu.Lock()
		curMethod = m
		methodMu.Unlock()
	}
	getMethod := func() string {
		methodMu.Lock()
		defer methodMu.Unlock()
		return curMethod
	}

	var preLockGateMu sync.Mutex
	var preLockEntered chan struct{}
	reg := newTabRegistry(ctrl, mgr)
	reg.immersiveEnabled = func() bool {
		preLockGateMu.Lock()
		ch := preLockEntered
		if ch != nil {
			preLockEntered = nil
			close(ch)
		}
		preLockGateMu.Unlock()
		return true
	}
	reg.immersiveMethod = getMethod

	// Replace initial about:blank with 0px --app /blank placeholder (simulating app mode after last tab closed).
	if err := reg.ApplyImmersiveMethod(context.Background(), store.ImmersiveMethodApp); err != nil {
		t.Fatalf("ApplyImmersiveMethod(app init): %v", err)
	}
	if pages, _ := ctrl.ListTabs(context.Background()); len(pages) != 1 || !cdp.IsAppLauncherBlankURL(pages[0].URL) {
		t.Fatalf("expected initial 0px --app /blank placeholder, got %+v", pages)
	}

	// Direction 1 (app -> crop): start sweepOrphanTabs while method == "app", block it on reg.sweepMu,
	// switch method -> "crop" and set placeholder to about:blank, then release reg.sweepMu.
	// The unblocked sweep MUST resolve effectiveImmersiveMethod() == "crop" under sweepMu and keep about:blank!
	reg.sweepMu.Lock()
	entered1 := make(chan struct{})
	preLockGateMu.Lock()
	preLockEntered = entered1
	preLockGateMu.Unlock()

	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		_ = reg.sweepOrphanTabs(context.Background(), nil)
	}()
	<-entered1

	setMethod(store.ImmersiveMethodCrop)
	appPages, _ := ctrl.ListTabs(context.Background())
	_, _ = reg.ensurePlaceholderTabForMethodLocked(context.Background(), "", store.ImmersiveMethodCrop)
	for _, p := range appPages {
		_ = reg.closeTabEnsuringPlaceholderForMethodLocked(context.Background(), p.ID, store.ImmersiveMethodCrop)
	}
	reg.sweepMu.Unlock()
	<-done1

	afterCropPages, _ := ctrl.ListTabs(context.Background())
	if len(afterCropPages) != 1 || cdp.IsAppLauncherBlankURL(afterCropPages[0].URL) || afterCropPages[0].URL != "about:blank" {
		t.Fatalf("blocked sweepOrphanTabs reverted about:blank back to --app /blank after app->crop hot-switch: %+v", afterCropPages)
	}

	// Direction 2 (crop -> app): start sweepOrphanTabs while method == "crop", block it on reg.sweepMu,
	// switch method -> "app" and set placeholder to --app /blank, then release reg.sweepMu.
	// The unblocked sweep MUST resolve effectiveImmersiveMethod() == "app" under sweepMu and keep --app /blank!
	reg.sweepMu.Lock()
	entered2 := make(chan struct{})
	preLockGateMu.Lock()
	preLockEntered = entered2
	preLockGateMu.Unlock()

	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		_ = reg.sweepOrphanTabs(context.Background(), nil)
	}()
	<-entered2

	setMethod(store.ImmersiveMethodApp)
	cropPages, _ := ctrl.ListTabs(context.Background())
	_, _ = reg.ensurePlaceholderTabForMethodLocked(context.Background(), "", store.ImmersiveMethodApp)
	for _, p := range cropPages {
		_ = reg.closeTabEnsuringPlaceholderForMethodLocked(context.Background(), p.ID, store.ImmersiveMethodApp)
	}
	reg.sweepMu.Unlock()
	<-done2

	afterAppPages, _ := ctrl.ListTabs(context.Background())
	if len(afterAppPages) != 1 || !cdp.IsAppLauncherBlankURL(afterAppPages[0].URL) {
		t.Fatalf("blocked sweepOrphanTabs reverted --app /blank back to about:blank after crop->app hot-switch: %+v", afterAppPages)
	}
}
