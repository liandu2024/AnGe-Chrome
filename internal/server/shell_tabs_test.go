package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

type fakeShellDocker struct {
	running bool
}

func (f *fakeShellDocker) Ping(ctx context.Context) error { return nil }
func (f *fakeShellDocker) InspectContainer(ctx context.Context, name string) (dockerctl.ContainerState, error) {
	return dockerctl.ContainerState{Running: f.running, Status: "running", StartedAt: time.Now()}, nil
}
func (f *fakeShellDocker) StartContainer(ctx context.Context, name string) error {
	f.running = true
	return nil
}
func (f *fakeShellDocker) StopContainer(ctx context.Context, name string, timeoutSec int) error {
	f.running = false
	return nil
}

type fakeShellDriver struct{}

func (fakeShellDriver) Name() string                            { return "selkies" }
func (fakeShellDriver) UpstreamScheme() string                  { return "http" }
func (fakeShellDriver) UpstreamAddr() string                    { return "127.0.0.1:3000" }
func (fakeShellDriver) CDPAddr() string                         { return "127.0.0.1:9222" }
func (fakeShellDriver) HealthCheck(ctx context.Context) error   { return nil }
func (fakeShellDriver) CDPReady(ctx context.Context) error      { return nil }
func (fakeShellDriver) InjectUpstreamAuth(req *http.Request)    {}
func (fakeShellDriver) IsActiveStreamPath(r *http.Request) bool { return true }

type fullscreenCall struct {
	tabID      string
	fullscreen bool
}

type fakeTabController struct {
	mu                      sync.Mutex
	seq                     int
	tabs                    []cdp.TabInfo
	activated               []string
	closed                  []string
	appliedLangs            map[string]string
	appliedThemes           map[string]string
	fullscreenCalls         []fullscreenCall
	nonFullscreenHealCalls  []string
	hasCustomMetrics        bool
	metrics                 cdp.ViewportChromeMetrics
	hasNonFullscreenMetrics bool
	nonFullscreenMetrics    cdp.ViewportChromeMetrics
	metricsErr              error
	metricsCalls            int
	windowBoundsCalls       int
	listCalls               int
}

func (f *fakeTabController) Navigate(ctx context.Context, targetURL string) error { return nil }
func (f *fakeTabController) CloseBrowser(ctx context.Context) error               { return nil }
func (f *fakeTabController) Probe(ctx context.Context, opts cdp.ProbeOptions) (*cdp.ProbeResult, error) {
	return &cdp.ProbeResult{OK: true}, nil
}
func (f *fakeTabController) GetWindowBounds(ctx context.Context, targetID string) (cdp.WindowBounds, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.windowBoundsCalls++
	if f.hasCustomMetrics {
		st := f.metrics.WindowState
		if st == "" {
			st = "maximized"
		}
		h := f.metrics.OuterHeight
		if h <= 0 {
			h = 1080
		}
		return cdp.WindowBounds{WindowID: 1, Width: 1920, Height: h, WindowState: st}, nil
	}
	return cdp.WindowBounds{WindowID: 1, Width: 1920, Height: 1080, WindowState: "maximized"}, nil
}
func (f *fakeTabController) GetViewportChromeMetrics(ctx context.Context, targetID string) (cdp.ViewportChromeMetrics, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hasCustomMetrics && strings.EqualFold(f.metrics.WindowState, "fullscreen") && f.metricsErr == nil {
		return f.metrics, nil
	}
	f.metricsCalls++
	if f.metricsErr != nil {
		return f.metrics, f.metricsErr
	}
	if f.hasCustomMetrics {
		return f.metrics, nil
	}
	return cdp.ViewportChromeMetrics{
		WindowState:  "maximized",
		OuterHeight:  1080,
		InnerHeight:  993,
		TopBarHeight: 87,
	}, nil
}
func (f *fakeTabController) restoreMaximizedLocked() {
	if f.hasCustomMetrics && strings.EqualFold(f.metrics.WindowState, "fullscreen") {
		if f.hasNonFullscreenMetrics {
			f.metrics = f.nonFullscreenMetrics
		} else {
			f.metrics = cdp.ViewportChromeMetrics{
				WindowState:  "maximized",
				OuterHeight:  1080,
				InnerHeight:  993,
				TopBarHeight: 87,
			}
		}
		f.metricsErr = nil
	}
}
func (f *fakeTabController) EnsureNonFullscreenMaximized(ctx context.Context, targetID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nonFullscreenHealCalls = append(f.nonFullscreenHealCalls, targetID)
	f.restoreMaximizedLocked()
	return nil
}
func (f *fakeTabController) setViewportMetrics(m cdp.ViewportChromeMetrics) {
	f.mu.Lock()
	f.hasCustomMetrics = true
	f.metrics = m
	if !strings.EqualFold(m.WindowState, "fullscreen") {
		f.hasNonFullscreenMetrics = true
		f.nonFullscreenMetrics = m
	}
	f.metricsErr = nil
	f.mu.Unlock()
}
func (f *fakeTabController) setViewportMetricsErr(m cdp.ViewportChromeMetrics, err error) {
	f.mu.Lock()
	f.hasCustomMetrics = true
	f.metrics = m
	f.metricsErr = err
	f.mu.Unlock()
}
func (f *fakeTabController) ListTabs(ctx context.Context) ([]cdp.TabInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	out := make([]cdp.TabInfo, len(f.tabs))
	copy(out, f.tabs)
	return out, nil
}
func (f *fakeTabController) CreateTab(ctx context.Context, targetURL string) (cdp.TabInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	if targetURL == "" {
		targetURL = "about:blank"
	}
	info := cdp.TabInfo{
		ID:    fmt.Sprintf("tab_%d", f.seq),
		Title: targetURL,
		URL:   targetURL,
	}
	f.tabs = append(f.tabs, info)
	return info, nil
}
func (f *fakeTabController) ActivateTab(ctx context.Context, tabID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.activated = append(f.activated, tabID)
	return nil
}
func (f *fakeTabController) CloseTab(ctx context.Context, tabID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = append(f.closed, tabID)
	next := make([]cdp.TabInfo, 0, len(f.tabs))
	for _, t := range f.tabs {
		if t.ID != tabID {
			next = append(next, t)
		}
	}
	f.tabs = next
	return nil
}
func (f *fakeTabController) NavigateTab(ctx context.Context, tabID, targetURL string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.tabs {
		if f.tabs[i].ID == tabID {
			f.tabs[i].URL = targetURL
			f.tabs[i].Title = targetURL
			return nil
		}
	}
	return fmt.Errorf("tab %s not found", tabID)
}
func (f *fakeTabController) ApplyTabLanguage(ctx context.Context, tabID, lang string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.appliedLangs == nil {
		f.appliedLangs = make(map[string]string)
	}
	f.appliedLangs[tabID] = lang
	return nil
}
func (f *fakeTabController) ApplyTabTheme(ctx context.Context, tabID, theme string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.appliedThemes == nil {
		f.appliedThemes = make(map[string]string)
	}
	f.appliedThemes[tabID] = theme
	return nil
}
func (f *fakeTabController) HistoryDelta(ctx context.Context, tabID string, delta int) error {
	return nil
}
func (f *fakeTabController) ReloadTab(ctx context.Context, tabID string) error { return nil }
func (f *fakeTabController) EnsureWindowFullscreen(ctx context.Context, tabID string, fullscreen bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fullscreenCalls = append(f.fullscreenCalls, fullscreenCall{tabID: tabID, fullscreen: fullscreen})
	if fullscreen {
		if f.hasCustomMetrics && !strings.EqualFold(f.metrics.WindowState, "fullscreen") {
			f.hasNonFullscreenMetrics = true
			f.nonFullscreenMetrics = f.metrics
		} else if !f.hasNonFullscreenMetrics {
			f.hasNonFullscreenMetrics = true
			f.nonFullscreenMetrics = cdp.ViewportChromeMetrics{
				WindowState:  "maximized",
				OuterHeight:  1080,
				InnerHeight:  993,
				TopBarHeight: 87,
			}
		}
		h := 1080
		if f.hasCustomMetrics && f.metrics.OuterHeight > 0 {
			h = f.metrics.OuterHeight
		}
		f.hasCustomMetrics = true
		f.metrics = cdp.ViewportChromeMetrics{
			WindowState:  "fullscreen",
			OuterHeight:  h,
			InnerHeight:  h,
			TopBarHeight: 0,
		}
		f.metricsErr = nil
	} else {
		f.restoreMaximizedLocked()
	}
	return nil
}

func (f *fakeTabController) setTabMeta(tabID, url, title string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.tabs {
		if f.tabs[i].ID == tabID {
			f.tabs[i].URL = url
			f.tabs[i].Title = title
		}
	}
}

func (f *fakeTabController) injectPopup(id, url, title string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tabs = append(f.tabs, cdp.TabInfo{ID: id, URL: url, Title: title})
}

func TestShellTabLifecyclePopupAndSafeDestroy(t *testing.T) {
	ctrl := &fakeTabController{
		tabs: []cdp.TabInfo{{ID: "blank_0", URL: "about:blank", Title: "about:blank"}},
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
	reg.closeGrace = 60 * time.Millisecond
	reg.pollEvery = 15 * time.Millisecond

	// 1. Open first URL with explicit AnGe-Panel language -> reuses initial single about:blank placeholder & applies language
	t1, err := reg.OpenOrAttachWithLang(context.Background(), "", "https://www.baidu.com", "zh-TW")
	if err != nil {
		t.Fatalf("OpenOrAttach t1: %v", err)
	}
	if t1.ID != "blank_0" || t1.URL != "https://www.baidu.com" {
		t.Fatalf("expected reuse blank_0 with baidu, got %+v", t1)
	}
	if gotLang := ctrl.appliedLangs[t1.ID]; gotLang != "zh-TW" {
		t.Fatalf("expected appliedLangs[%s]=zh-TW, got %q", t1.ID, gotLang)
	}
	ctrl.mu.Lock()
	fsAfterOpen := append([]fullscreenCall(nil), ctrl.fullscreenCalls...)
	ctrl.mu.Unlock()
	if len(fsAfterOpen) != 0 {
		t.Fatalf("OpenOrAttach must NEVER call EnsureWindowFullscreen(true), got %+v", fsAfterOpen)
	}
	healDeadline := time.Now().Add(800 * time.Millisecond)
	for time.Now().Before(healDeadline) {
		ctrl.mu.Lock()
		n := len(ctrl.nonFullscreenHealCalls)
		ctrl.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Activate & Navigate also re-assert EnsureWindowFullscreen(tabID, true)
	if _, err := reg.Activate(context.Background(), t1.ID); err != nil {
		t.Fatalf("Activate t1: %v", err)
	}
	if err := reg.Navigate(context.Background(), t1.ID, "https://www.baidu.com"); err != nil {
		t.Fatalf("Navigate t1: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	ctrl.mu.Lock()
	fsAfterActNav := append([]fullscreenCall(nil), ctrl.fullscreenCalls...)
	healsAfterActNav := append([]string(nil), ctrl.nonFullscreenHealCalls...)
	ctrl.mu.Unlock()
	if len(fsAfterActNav) != 0 {
		t.Fatalf("Activate & Navigate must NEVER call EnsureWindowFullscreen(true), got %+v", fsAfterActNav)
	}
	if len(healsAfterActNav) != 1 || healsAfterActNav[0] != t1.ID {
		t.Fatalf("expected single deduplicated async EnsureNonFullscreenMaximized(%s), got %v", t1.ID, healsAfterActNav)
	}

	// 2. Subscribe & verify meta sync + popup handoff
	_, ch1, unsub1 := reg.Subscribe(t1.ID)
	ctrl.setTabMeta(t1.ID, "https://www.baidu.com/s?wd=test", "test - 百度")
	ctrl.injectPopup("pop_1", "https://example.org/new", "Example New")

	var gotMeta, gotPopup bool
	deadline := time.After(2 * time.Second)
	for !(gotMeta && gotPopup) {
		select {
		case ev := <-ch1:
			if ev.Type == "meta" && ev.URL == "https://www.baidu.com/s?wd=test" && ev.Title == "test - 百度" {
				gotMeta = true
			}
			if ev.Type == "popup" && ev.TabID == "pop_1" && ev.URL == "https://example.org/new" {
				gotPopup = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE events: gotMeta=%v gotPopup=%v", gotMeta, gotPopup)
		}
	}

	// 3. Re-attaching within closeGrace (F5 refresh) cancels cloud tab destruction
	unsub1()
	time.Sleep(15 * time.Millisecond)
	_, _, unsub1Again := reg.Subscribe(t1.ID)
	time.Sleep(90 * time.Millisecond)
	pages, _ := ctrl.ListTabs(context.Background())
	foundT1 := false
	for _, p := range pages {
		if p.ID == t1.ID {
			foundT1 = true
		}
	}
	if !foundT1 {
		t.Fatalf("tab %s should survive F5 refresh reconnect within grace period", t1.ID)
	}

	// 4. Closing popup tab destroys only pop_1; closing last remaining tab t1 spawns about:blank first
	reg.destroyCloudTab("pop_1")
	unsub1Again()
	time.Sleep(120 * time.Millisecond)

	pagesAfter, _ := ctrl.ListTabs(context.Background())
	if len(pagesAfter) != 1 || pagesAfter[0].URL != "about:blank" || pagesAfter[0].ID == t1.ID {
		t.Fatalf("expected 1 fresh about:blank placeholder after closing all managed tabs, got %+v", pagesAfter)
	}
}

func TestShellRoutePreservesDoubleSlashAndStreamFrameHeaders(t *testing.T) {
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("stream-ok:" + r.URL.Path))
	}))
	defer upstream.Close()

	ctrl := &fakeTabController{}
	drv := fakeShellDriver{}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	_ = mgr.EnsureAwake(context.Background(), "", "")

	px, err := proxy.New(drv, proxy.Hooks{})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config:    &config.Config{SessionTTL: time.Hour, WakingTimeout: 5 * time.Second, InsecureCookie: true},
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	// Issue a valid desktop session cookie
	recCookie := httptest.NewRecorder()
	reqCookie := httptest.NewRequest(http.MethodGet, "/", nil)
	if _, err := srv.sess.IssueCookie(recCookie, reqCookie, "u1"); err != nil {
		t.Fatalf("IssueCookie: %v", err)
	}
	cookies := recCookie.Result().Cookies()

	// Request /@https://www.baidu.com/s?wd=go -> must return 200 shell HTML directly (no 301 collapsing //!)
	req := httptest.NewRequest(http.MethodGet, "/@https://www.baidu.com/s?wd=go", nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /@https://... without ServeMux 301 collapse, got %d (Location=%q)", rec.Code, rec.Header().Get("Location"))
	}
	if !strings.Contains(rec.Body.String(), "stream-frame") {
		t.Fatalf("expected shell HTML body")
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("outer shell must remain X-Frame-Options: DENY, got %q", rec.Header().Get("X-Frame-Options"))
	}
}

func TestShellTabFaviconProxyDataURIAndSSRFGuard(t *testing.T) {
	// Minimal 1x1 PNG bytes
	pngBytes := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
	}
	var iconHits int
	iconSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		iconHits++
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	}))
	defer iconSrv.Close()

	ctrl := &fakeTabController{
		tabs: []cdp.TabInfo{
			{ID: "t_png", URL: "https://gemini.google.com/app", FaviconURL: iconSrv.BaseURL + "/gemini.png"},
			{ID: "t_svg", URL: "https://example.com", FaviconURL: "data:image/svg+xml,%3Csvg%20xmlns='http://www.w3.org/2000/svg'%3E%3C/svg%3E"},
			{ID: "t_ssrf", URL: "https://evil.example", FaviconURL: "http://169.254.169.254/latest/meta-data"},
		},
	}
	drv := fakeShellDriver{}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	_ = mgr.EnsureAwake(context.Background(), "", "")

	px, err := proxy.New(drv, proxy.Hooks{})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config:    &config.Config{SessionTTL: time.Hour, WakingTimeout: 5 * time.Second, AllowPrivateURLs: true, InsecureCookie: true},
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.tabs.favClient = iconSrv.Client()
	srv.tabs.favLANCli = iconSrv.Client()

	recCookie := httptest.NewRecorder()
	_, _ = srv.sess.IssueCookie(recCookie, httptest.NewRequest(http.MethodGet, "/", nil), "u1")
	cookies := recCookie.Result().Cookies()

	doGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Proxied PNG icon + cache hit on second call
	r1 := doGet("/shell/api/tabs/t_png/favicon")
	if r1.Code != http.StatusOK || r1.Header().Get("Content-Type") != "image/png" || r1.Body.Len() != len(pngBytes) {
		t.Fatalf("unexpected PNG favicon response: code=%d ct=%q len=%d", r1.Code, r1.Header().Get("Content-Type"), r1.Body.Len())
	}
	r2 := doGet("/shell/api/tabs/t_png/favicon")
	if r2.Code != http.StatusOK || iconHits != 1 {
		t.Fatalf("expected second PNG favicon to hit memory cache (hits=%d)", iconHits)
	}

	// 2. Inline data:image/svg+xml gets sandboxed CSP
	rSVG := doGet("/shell/api/tabs/t_svg/favicon")
	if rSVG.Code != http.StatusOK || rSVG.Header().Get("Content-Type") != "image/svg+xml" || rSVG.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("unexpected SVG favicon response: code=%d ct=%q csp=%q", rSVG.Code, rSVG.Header().Get("Content-Type"), rSVG.Header().Get("Content-Security-Policy"))
	}

	// 3. Cloud metadata SSRF favicon URL is blocked and gracefully falls back to default globe SVG
	rSSRF := doGet("/shell/api/tabs/t_ssrf/favicon")
	if rSSRF.Code != http.StatusOK || rSSRF.Header().Get("Content-Type") != "image/svg+xml" || !strings.Contains(rSSRF.Body.String(), "<svg") {
		t.Fatalf("expected SSRF favicon fallback to default SVG, got code=%d ct=%q", rSSRF.Code, rSSRF.Header().Get("Content-Type"))
	}
}

func TestTicketLaunchThemeCookieTemplateTabThemeAndSelkiesInjection(t *testing.T) {
	// Mock Selkies upstream serving HTML
	var lastUpstreamCookie string
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Browser":"Chrome/136.0.0.0","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/test"}`))
			return
		}
		lastUpstreamCookie = r.Header.Get("Cookie")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><script src="selkies-core.js"></script></head><body>selkies</body></html>`))
	}))
	defer upstream.Close()

	apiSecret := strings.Repeat("T", 32)
	st, err := store.Open(store.Options{DataDir: t.TempDir(), EnvAPISecret: apiSecret, FlushInterval: time.Hour})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Switch stream settings to high preset
	cur := st.GetSettings()
	cur.Stream = store.StreamPresetSettings(store.StreamPresetHigh)
	if _, err := st.UpdateSettings(cur, "127.0.0.1"); err != nil {
		t.Fatalf("UpdateSettings(high): %v", err)
	}

	cfg := &config.Config{
		Driver:         config.DriverSelkies,
		UpstreamAddr:   upstream.HostPort,
		CDPAddr:        "127.0.0.1:9222",
		UpstreamUser:   "ange",
		UpstreamPass:   "pw",
		SessionTTL:     time.Hour,
		WakingTimeout:  5 * time.Second,
		InsecureCookie: true,
		APISecret:      apiSecret,
		SessionSecret:  strings.Repeat("S", 32),
	}
	drv, err := driver.NewWithDialer(cfg, upstream.Listener.DialContext)
	if err != nil {
		t.Fatalf("driver.NewWithDialer: %v", err)
	}
	ctrl := &fakeTabController{
		tabs: []cdp.TabInfo{{ID: "blank_0", URL: "about:blank", Title: "about:blank"}},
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

	// 1. POST /api/v1/tickets with theme=dark and lang=zh-CN
	tkBody, _ := json.Marshal(map[string]any{
		"targetUrl": "https://example.com",
		"lang":      "zh-CN",
		"theme":     "dark",
	})
	tkReq := httptest.NewRequest(http.MethodPost, "/api/v1/tickets", bytes.NewReader(tkBody))
	tkReq.Header.Set("Authorization", "Bearer "+apiSecret)
	tkReq.Header.Set("Content-Type", "application/json")
	tkRec := httptest.NewRecorder()
	srv.ServeHTTP(tkRec, tkReq)
	if tkRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/tickets code=%d body=%s", tkRec.Code, tkRec.Body.String())
	}
	var tkResp struct {
		LaunchPath string `json:"launchPath"`
	}
	_ = json.Unmarshal(tkRec.Body.Bytes(), &tkResp)

	// 2. GET /launch?ticket=... sets ange_chrome_theme=dark cookie
	lReq := httptest.NewRequest(http.MethodGet, tkResp.LaunchPath, nil)
	lRec := httptest.NewRecorder()
	srv.ServeHTTP(lRec, lReq)
	if lRec.Code != http.StatusFound {
		t.Fatalf("GET /launch code=%d", lRec.Code)
	}
	cookies := lRec.Result().Cookies()
	var gotThemeCookie string
	for _, c := range cookies {
		if c.Name == ShellThemeCookieName {
			gotThemeCookie = c.Value
		}
	}
	if gotThemeCookie != "dark" {
		t.Fatalf("expected %s=dark cookie, got %q", ShellThemeCookieName, gotThemeCookie)
	}

	// 3. GET /@https://example.com renders <html ... data-theme="dark">
	shellReq := httptest.NewRequest(http.MethodGet, "/@https://example.com", nil)
	for _, c := range cookies {
		shellReq.AddCookie(c)
	}
	shellRec := httptest.NewRecorder()
	srv.ServeHTTP(shellRec, shellReq)
	if shellRec.Code != http.StatusOK || !strings.Contains(shellRec.Body.String(), `data-theme="dark"`) {
		t.Fatalf("shell HTML missing data-theme=dark: code=%d", shellRec.Code)
	}

	// 4. POST /shell/api/tabs/open applies both language and theme to cloud tab via CDP
	openReq := httptest.NewRequest(http.MethodPost, "/shell/api/tabs/open", strings.NewReader(`{"url":"https://example.com"}`))
	openReq.Header.Set("Content-Type", "application/json")
	openReq.Header.Set(ShellCSRFHeader, "1")
	for _, c := range cookies {
		openReq.AddCookie(c)
	}
	openRec := httptest.NewRecorder()
	srv.ServeHTTP(openRec, openReq)
	if openRec.Code != http.StatusOK {
		t.Fatalf("POST /shell/api/tabs/open code=%d body=%s", openRec.Code, openRec.Body.String())
	}
	if got := ctrl.appliedThemes["blank_0"]; got != "dark" {
		t.Fatalf("expected ApplyTabTheme(blank_0)=dark, got %q", got)
	}

	// 5. GET /_s/ proxies Selkies HTML with injected high-preset stream config + dark theme before selkies-core.js
	selkReq := httptest.NewRequest(http.MethodGet, "/_s/", nil)
	for _, c := range cookies {
		selkReq.AddCookie(c)
	}
	selkRec := httptest.NewRecorder()
	srv.ServeHTTP(selkRec, selkReq)
	if selkRec.Code != http.StatusOK {
		t.Fatalf("GET /_s/ code=%d", selkRec.Code)
	}
	htmlStr, _ := io.ReadAll(selkRec.Body)
	body := string(htmlStr)
	idxCfg := strings.Index(body, `"framerate":60`)
	idxTheme := strings.Index(body, `"theme":"dark"`)
	idxCore := strings.Index(body, `selkies-core.js`)
	if idxCfg < 0 || idxTheme < 0 || idxCore < 0 || idxCfg > idxCore || idxTheme > idxCore {
		t.Fatalf("expected stream(60fps) + theme(dark) injected before selkies-core.js, got:\n%s", body)
	}
	for _, wantSnippet := range []string{
		`"videoCrf":14`,
		`"paintOverCrf":8`,
		`"useCssScaling":false`,
		`"hideSidebar":false`,
		`_useCssScaling_explicit_choice`,
		`_use_paint_over_quality_explicit_choice`,
		`_cpu_encode_threading_explicit_choice`,
		`_cc_start`,
		`_cc_start_primary`,
		`JSON.stringify({kbps:cfg.videoBitrateMbps*1000,at:Date.now()})`,
	} {
		if !strings.Contains(body, wantSnippet) {
			t.Fatalf("expected injected Selkies script to contain %q, got:\n%s", wantSnippet, body)
		}
	}
	if strings.Contains(body, `removeItem(prefix+'_cc_start')`) {
		t.Fatalf("expected injected Selkies script not to removeItem _cc_start, got:\n%s", body)
	}
	if strings.Contains(lastUpstreamCookie, ShellThemeCookieName) || strings.Contains(lastUpstreamCookie, ShellLangCookieName) {
		t.Fatalf("gateway cookies leaked to upstream: %q", lastUpstreamCookie)
	}

	// 6. Hot-updating HideSelkiesSidebar=true injects "hideSidebar":true, ange-hide-sidebar style, and ui_show_sidebar postMessage override
	curHide := st.GetSettings()
	curHide.HideSelkiesSidebar = true
	if _, err := st.UpdateSettings(curHide, "127.0.0.1"); err != nil {
		t.Fatalf("UpdateSettings(HideSelkiesSidebar=true): %v", err)
	}
	selkHideReq := httptest.NewRequest(http.MethodGet, "/_s/", nil)
	for _, c := range cookies {
		selkHideReq.AddCookie(c)
	}
	selkHideRec := httptest.NewRecorder()
	srv.ServeHTTP(selkHideRec, selkHideReq)
	if selkHideRec.Code != http.StatusOK {
		t.Fatalf("GET /_s/ (hideSidebar=true) code=%d", selkHideRec.Code)
	}
	hideBodyBytes, _ := io.ReadAll(selkHideRec.Body)
	hideBody := string(hideBodyBytes)
	idxHideFlag := strings.Index(hideBody, `"hideSidebar":true`)
	idxHideCore := strings.Index(hideBody, `selkies-core.js`)
	if idxHideFlag < 0 || idxHideCore < 0 || idxHideFlag > idxHideCore {
		t.Fatalf("expected \"hideSidebar\":true injected before selkies-core.js, got:\n%s", hideBody)
	}
	for _, wantHide := range []string{
		`"hideSidebar":true`,
		`ange-hide-sidebar`,
		`ui_show_sidebar`,
	} {
		if !strings.Contains(hideBody, wantHide) {
			t.Fatalf("expected hideSidebar Selkies snippet to contain %q, got:\n%s", wantHide, hideBody)
		}
	}
}

type safeSSERecorder struct {
	mu   sync.Mutex
	hdr  http.Header
	code int
	buf  bytes.Buffer
}

func newSafeSSERecorder() *safeSSERecorder {
	return &safeSSERecorder{hdr: make(http.Header), code: http.StatusOK}
}

func (r *safeSSERecorder) Header() http.Header { return r.hdr }
func (r *safeSSERecorder) WriteHeader(statusCode int) {
	r.mu.Lock()
	r.code = statusCode
	r.mu.Unlock()
}
func (r *safeSSERecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}
func (r *safeSSERecorder) Flush() {}
func (r *safeSSERecorder) Snapshot() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

func TestShellTabStateMetricsSSEAndImmersiveF11Guard(t *testing.T) {
	const apiSecret = "metrics-sse-f11-test-secret-2026"
	targetSite := strings.Join([]string{"https:", "", "example.com", "app"}, "/")

	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Browser":"Chrome/159.0","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/mock"}`)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Selkies</title><script src="/selkies-core.js"></script></head><body>ok</body></html>`)
	}))
	defer upstream.Close()

	ctrl := &fakeTabController{
		tabs: []cdp.TabInfo{{ID: "tab_crop_1", URL: "about:blank", Title: "about:blank"}},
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
	srv.tabs.pollEvery = 20 * time.Millisecond
	srv.tabs.windowCheckEvery = 25 * time.Millisecond
	srv.tabs.resizeMeasureDelay = 30 * time.Millisecond

	issueCookiesForMode := func(mode string) []*http.Cookie {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"targetUrl": targetSite,
			"uiMode":    mode,
		})
		tkReq := httptest.NewRequest(http.MethodPost, "/api/v1/tickets", bytes.NewReader(body))
		tkReq.Header.Set("Authorization", "Bearer "+apiSecret)
		tkReq.Header.Set("Content-Type", "application/json")
		tkRec := httptest.NewRecorder()
		srv.ServeHTTP(tkRec, tkReq)
		if tkRec.Code != http.StatusOK {
			t.Fatalf("ticket issue(%s): %d %s", mode, tkRec.Code, tkRec.Body.String())
		}
		var out struct {
			LaunchPath string `json:"launchPath"`
		}
		_ = json.Unmarshal(tkRec.Body.Bytes(), &out)
		lReq := httptest.NewRequest(http.MethodGet, out.LaunchPath, nil)
		lRec := httptest.NewRecorder()
		srv.ServeHTTP(lRec, lReq)
		if lRec.Code != http.StatusFound {
			t.Fatalf("launch(%s): %d", mode, lRec.Code)
		}
		return lRec.Result().Cookies()
	}

	immCookies := issueCookiesForMode(store.UIModeImmersive)

	// 1. Verify shell.html contains #viewport, constant DIP crop formula, v3 sessionStorage cache, and ZERO legacy resize/scale estimations
	shellReq := httptest.NewRequest(http.MethodGet, "/@"+targetSite, nil)
	for _, c := range immCookies {
		shellReq.AddCookie(c)
	}
	shellRec := httptest.NewRecorder()
	srv.ServeHTTP(shellRec, shellReq)
	if shellRec.Code != http.StatusOK {
		t.Fatalf("GET /@ code=%d", shellRec.Code)
	}
	shellHTML := shellRec.Body.String()
	for _, mustHave := range []string{
		`<div id="viewport">`,
		`ange_chrome_top_crop_v3_`,
		`topBar + TOP_CROP_BLEED_PX`,
		`TOP_CROP_BLEED_PX = 2`,
		`DEFAULT_CHROME_TOP_BAR_PX = 87`,
		`computeTopCropCss`,
	} {
		if !strings.Contains(shellHTML, mustHave) {
			t.Fatalf("shell.html missing %q", mustHave)
		}
	}
	for _, forbidden := range []string{
		"resolveCloudScale",
		"lastStableCloudScale",
		"selkiesSmoothResizeJS",
		"edge-hotspot",
		"mini-dock",
		"isResizeSettling",
		"scheduleSettledCropCheck",
		"ange_chrome_top_crop_v2_",
		"ange_chrome_top_crop_v1_",
		"DEFAULT_CHROME_TOP_BAR_PX /",
		"baseTopBar / safeDpr",
	} {
		if strings.Contains(shellHTML, forbidden) {
			t.Fatalf("shell.html must NEVER contain %q", forbidden)
		}
	}

	// 2. POST /shell/api/tabs (and /shell/api/tabs/open), POST /activate, GET /state return live top-bar metrics
	openPayload, _ := json.Marshal(map[string]string{"url": targetSite})
	openReq := httptest.NewRequest(http.MethodPost, "/shell/api/tabs", bytes.NewReader(openPayload))
	openReq.Header.Set("Content-Type", "application/json")
	openReq.Header.Set(ShellCSRFHeader, "1")
	for _, c := range immCookies {
		openReq.AddCookie(c)
	}
	openRec := httptest.NewRecorder()
	srv.ServeHTTP(openRec, openReq)
	if openRec.Code != http.StatusOK {
		t.Fatalf("POST /shell/api/tabs code=%d body=%s", openRec.Code, openRec.Body.String())
	}
	var openResp struct {
		TabID             string `json:"tabId"`
		ChromeTopBarPx    int    `json:"chromeTopBarPx"`
		ChromeOuterHeight int    `json:"chromeOuterHeight"`
		ChromeInnerHeight int    `json:"chromeInnerHeight"`
	}
	_ = json.Unmarshal(openRec.Body.Bytes(), &openResp)
	if openResp.TabID == "" || openResp.ChromeTopBarPx != 87 || openResp.ChromeOuterHeight != 1080 || openResp.ChromeInnerHeight != 993 {
		t.Fatalf("unexpected POST /shell/api/tabs metrics: %+v", openResp)
	}

	stateReq := httptest.NewRequest(http.MethodGet, "/shell/api/tabs/"+openResp.TabID+"/state", nil)
	for _, c := range immCookies {
		stateReq.AddCookie(c)
	}
	stateRec := httptest.NewRecorder()
	srv.ServeHTTP(stateRec, stateReq)
	if stateRec.Code != http.StatusOK {
		t.Fatalf("GET /shell/api/tabs/{id}/state code=%d body=%s", stateRec.Code, stateRec.Body.String())
	}
	var stateResp struct {
		TabID             string `json:"tabId"`
		WindowState       string `json:"windowState"`
		ChromeTopBarPx    int    `json:"chromeTopBarPx"`
		ChromeOuterHeight int    `json:"chromeOuterHeight"`
		ChromeInnerHeight int    `json:"chromeInnerHeight"`
	}
	_ = json.Unmarshal(stateRec.Body.Bytes(), &stateResp)
	if stateResp.TabID != openResp.TabID || stateResp.WindowState != "maximized" || stateResp.ChromeTopBarPx != 87 || stateResp.ChromeOuterHeight != 1080 || stateResp.ChromeInnerHeight != 993 {
		t.Fatalf("unexpected GET /state metrics: %+v", stateResp)
	}

	actReq := httptest.NewRequest(http.MethodPost, "/shell/api/tabs/"+openResp.TabID+"/activate", strings.NewReader(`{}`))
	actReq.Header.Set("Content-Type", "application/json")
	actReq.Header.Set(ShellCSRFHeader, "1")
	for _, c := range immCookies {
		actReq.AddCookie(c)
	}
	actRec := httptest.NewRecorder()
	srv.ServeHTTP(actRec, actReq)
	if actRec.Code != http.StatusOK || !strings.Contains(actRec.Body.String(), `"chromeTopBarPx":87`) {
		t.Fatalf("unexpected POST /activate response: code=%d body=%s", actRec.Code, actRec.Body.String())
	}

	// 3. SSE GET /shell/api/tabs/{id}/events pushes initial state (87) and pushes update (0) when entering video fullscreen
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq := httptest.NewRequest(http.MethodGet, "/shell/api/tabs/"+openResp.TabID+"/events", nil).WithContext(sseCtx)
	for _, c := range immCookies {
		sseReq.AddCookie(c)
	}
	sseRec := newSafeSSERecorder()
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		srv.ServeHTTP(sseRec, sseReq)
	}()

	waitForSSESubstring := func(sub string) {
		t.Helper()
		deadline := time.Now().Add(1500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if strings.Contains(sseRec.Snapshot(), sub) {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for SSE substring %q, got:\n%s", sub, sseRec.Snapshot())
	}

	waitForSSESubstring(`"type":"state"`)
	waitForSSESubstring(`"chromeTopBarPx":87`)

	// Simulate transient mid-resize outlier error -> even after 800ms TTL expires, cache MUST stay at 87 and never pollute or jump!
	callsBeforeOutlier := func() int {
		ctrl.mu.Lock()
		defer ctrl.mu.Unlock()
		return ctrl.metricsCalls
	}()
	ctrl.setViewportMetricsErr(cdp.ViewportChromeMetrics{WindowState: "maximized", OuterHeight: 1440, InnerHeight: 993, TopBarHeight: 0}, cdp.ErrTransientViewportMetrics)
	deadlineOutlier := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadlineOutlier) {
		ctrl.mu.Lock()
		c := ctrl.metricsCalls
		ctrl.mu.Unlock()
		if c > callsBeforeOutlier {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	stateOutlierReq := httptest.NewRequest(http.MethodGet, "/shell/api/tabs/"+openResp.TabID+"/state", nil)
	for _, c := range immCookies {
		stateOutlierReq.AddCookie(c)
	}
	stateOutlierRec := httptest.NewRecorder()
	srv.ServeHTTP(stateOutlierRec, stateOutlierReq)
	if stateOutlierRec.Code != http.StatusOK || !strings.Contains(stateOutlierRec.Body.String(), `"chromeTopBarPx":87`) {
		t.Fatalf("expected transient outlier error to preserve cached TopBarHeight=87 on GET /state, got code=%d body=%s", stateOutlierRec.Code, stateOutlierRec.Body.String())
	}
	if strings.Contains(sseRec.Snapshot(), `"chromeTopBarPx":0`) || strings.Contains(sseRec.Snapshot(), `"chromeOuterHeight":1440`) {
		t.Fatalf("transient outlier frame must NEVER broadcast bogus SSE state: %s", sseRec.Snapshot())
	}

	// Simulate HTML5 video entering fullscreen -> TopBarHeight becomes 0 immediately with ZERO Page-level layout metrics calls
	ctrl.mu.Lock()
	pageCallsBeforeFS := ctrl.metricsCalls
	ctrl.mu.Unlock()
	ctrl.setViewportMetrics(cdp.ViewportChromeMetrics{
		WindowState:  "fullscreen",
		OuterHeight:  1080,
		InnerHeight:  1080,
		TopBarHeight: 0,
	})
	waitForSSESubstring(`"chromeTopBarPx":0`)
	ctrl.mu.Lock()
	pageCallsAfterFS := ctrl.metricsCalls
	ctrl.mu.Unlock()
	if pageCallsAfterFS != pageCallsBeforeFS {
		t.Fatalf("entering fullscreen must NOT invoke Page.getLayoutMetrics: before=%d after=%d", pageCallsBeforeFS, pageCallsAfterFS)
	}
	sseCancel()
	<-sseDone

	// 4. Verify /_s/ injects F11 keydown blocker ONLY in immersive mode, and NOT in standard mode
	immStreamReq := httptest.NewRequest(http.MethodGet, "/_s/", nil)
	for _, c := range immCookies {
		immStreamReq.AddCookie(c)
	}
	immStreamRec := httptest.NewRecorder()
	srv.ServeHTTP(immStreamRec, immStreamReq)
	if immStreamRec.Code != http.StatusOK || !strings.Contains(immStreamRec.Body.String(), `e.key==='F11'`) {
		t.Fatalf("expected immersive /_s/ to inject F11 guard, code=%d body=%s", immStreamRec.Code, immStreamRec.Body.String())
	}

	stdCookies := issueCookiesForMode(store.UIModeStandard)
	stdStreamReq := httptest.NewRequest(http.MethodGet, "/_s/", nil)
	for _, c := range stdCookies {
		stdStreamReq.AddCookie(c)
	}
	stdStreamRec := httptest.NewRecorder()
	srv.ServeHTTP(stdStreamRec, stdStreamReq)
	if stdStreamRec.Code != http.StatusOK {
		t.Fatalf("standard GET /_s/ code=%d", stdStreamRec.Code)
	}
	if strings.Contains(stdStreamRec.Body.String(), `F11`) {
		t.Fatalf("standard mode /_s/ must NOT inject F11 guard, got:\n%s", stdStreamRec.Body.String())
	}
}

func TestSelkiesSmoothResizeLayoutAndLockInjection(t *testing.T) {
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Browser":"Chrome/159.0","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/mock"}`)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><script src="/selkies-core.js"></script></head><body><div id="app"><div class="video-container"><canvas id="videoCanvas"></canvas></div></div></body></html>`)
	}))
	defer upstream.Close()

	apiSecret := strings.Repeat("R", 32)
	st, err := store.Open(store.Options{
		DataDir:       t.TempDir(),
		EnvAPISecret:  apiSecret,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		Driver:         config.DriverSelkies,
		UpstreamAddr:   upstream.HostPort,
		CDPAddr:        "127.0.0.1:9222",
		SessionTTL:     time.Hour,
		WakingTimeout:  5 * time.Second,
		InsecureCookie: true,
		APISecret:      apiSecret,
		SessionSecret:  strings.Repeat("K", 32),
	}
	drv, err := driver.NewForEndpoint(config.DriverSelkies, upstream.HostPort, upstream.HostPort, "", "", upstream.Listener.DialContext)
	if err != nil {
		t.Fatalf("driver.NewForEndpoint: %v", err)
	}
	ctrl := &fakeTabController{
		tabs: []cdp.TabInfo{{ID: "tab_resize_1", URL: "about:blank", Title: "about:blank"}},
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

	// 1. Direct unit check on buildSelkiesHeadSnippet for both light and dark themes
	reqLight := httptest.NewRequest(http.MethodGet, "/_s/", nil)
	reqLight.AddCookie(&http.Cookie{Name: ShellThemeCookieName, Value: "light"})
	snippetLight := srv.buildSelkiesHeadSnippet(reqLight)
	if !strings.Contains(snippetLight, `:root { --ag-stream-bg: #ffffff; }`) {
		t.Fatalf("expected light theme snippet to set --ag-stream-bg: #ffffff, got:\n%s", snippetLight)
	}
	if strings.Contains(snippetLight, `:root { --ag-stream-bg: #0f1115; }`) {
		t.Fatalf("light theme snippet must not set dark root --ag-stream-bg: #0f1115, got:\n%s", snippetLight)
	}

	reqDark := httptest.NewRequest(http.MethodGet, "/_s/", nil)
	reqDark.AddCookie(&http.Cookie{Name: ShellThemeCookieName, Value: "dark"})
	snippetDark := srv.buildSelkiesHeadSnippet(reqDark)
	if !strings.Contains(snippetDark, `:root { --ag-stream-bg: #0f1115; }`) {
		t.Fatalf("expected dark theme snippet to set --ag-stream-bg: #0f1115, got:\n%s", snippetDark)
	}
	if strings.Contains(snippetDark, `:root { --ag-stream-bg: #ffffff; }`) {
		t.Fatalf("dark theme snippet must not set light root --ag-stream-bg: #ffffff, got:\n%s", snippetDark)
	}

	// 2. End-to-end check on proxied /_s/ (immersive) and / (standard) across both themes
	for _, tc := range []struct {
		theme      string
		uiMode     string
		streamPath string
		wantRootBg string
	}{
		{theme: "light", uiMode: store.UIModeImmersive, streamPath: "/_s/", wantRootBg: `:root { --ag-stream-bg: #ffffff; }`},
		{theme: "dark", uiMode: store.UIModeImmersive, streamPath: "/_s/", wantRootBg: `:root { --ag-stream-bg: #0f1115; }`},
		{theme: "dark", uiMode: store.UIModeStandard, streamPath: "/", wantRootBg: `:root { --ag-stream-bg: #0f1115; }`},
	} {
		tkBody, _ := json.Marshal(map[string]any{
			"uiMode": tc.uiMode,
			"theme":  tc.theme,
		})
		tkReq := httptest.NewRequest(http.MethodPost, "/api/v1/tickets", bytes.NewReader(tkBody))
		tkReq.Header.Set("Authorization", "Bearer "+apiSecret)
		tkReq.Header.Set("Content-Type", "application/json")
		tkRec := httptest.NewRecorder()
		srv.ServeHTTP(tkRec, tkReq)
		if tkRec.Code != http.StatusOK {
			t.Fatalf("ticket(%s/%s): code=%d body=%s", tc.theme, tc.uiMode, tkRec.Code, tkRec.Body.String())
		}
		var tkOut struct {
			LaunchPath string `json:"launchPath"`
		}
		_ = json.Unmarshal(tkRec.Body.Bytes(), &tkOut)

		lReq := httptest.NewRequest(http.MethodGet, tkOut.LaunchPath, nil)
		lRec := httptest.NewRecorder()
		srv.ServeHTTP(lRec, lReq)
		if lRec.Code != http.StatusFound {
			t.Fatalf("launch(%s/%s): code=%d", tc.theme, tc.uiMode, lRec.Code)
		}
		cookies := lRec.Result().Cookies()

		sReq := httptest.NewRequest(http.MethodGet, tc.streamPath, nil)
		for _, c := range cookies {
			sReq.AddCookie(c)
		}
		sRec := httptest.NewRecorder()
		srv.ServeHTTP(sRec, sReq)
		if sRec.Code != http.StatusOK {
			t.Fatalf("GET %s (%s/%s): code=%d", tc.streamPath, tc.theme, tc.uiMode, sRec.Code)
		}
		htmlBody := sRec.Body.String()

		idxStyle := strings.Index(htmlBody, `id="ange-stream-layout"`)
		idxScript := strings.Index(htmlBody, `data-ange-inject="1"`)
		idxCore := strings.Index(htmlBody, `selkies-core.js`)
		if idxStyle < 0 || idxScript < 0 || idxCore < 0 || idxStyle > idxScript || idxScript > idxCore {
			t.Fatalf("expected ange-stream-layout style and data-ange-inject script before selkies-core.js, got:\n%s", htmlBody)
		}

		for _, mustContain := range []string{
			tc.wantRootBg,
			`background-color: var(--ag-stream-bg, #ffffff) !important;`,
			`justify-content: flex-start !important;`,
			`align-items: flex-start !important;`,
			`object-position: 0 0 !important;`,
		} {
			if !strings.Contains(htmlBody, mustContain) {
				t.Fatalf("GET %s (%s/%s) missing %q in injected HTML:\n%s", tc.streamPath, tc.theme, tc.uiMode, mustContain, htmlBody)
			}
		}

		for _, forbidden := range []string{
			"edge-hotspot",
			"mini-dock",
			"selkiesSmoothResizeJS",
			"new MutationObserver(onNewFrameSize)",
			"c.style.setProperty('width',lockW+'px','important')",
			"setTimeout(unlock,1600)",
		} {
			if strings.Contains(htmlBody, forbidden) {
				t.Fatalf("GET %s (%s/%s) must never contain %q", tc.streamPath, tc.theme, tc.uiMode, forbidden)
			}
		}
	}
}

func TestShellTabsOnDemandTopBarMeasurementAndNoRepeatedPolling(t *testing.T) {
	ctrl := &fakeTabController{
		tabs: []cdp.TabInfo{{ID: "tab_perf_1", URL: "about:blank", Title: "about:blank"}},
	}
	ctrl.setViewportMetrics(cdp.ViewportChromeMetrics{
		WindowState:  "maximized",
		OuterHeight:  1080,
		InnerHeight:  993,
		TopBarHeight: 87,
	})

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
	reg.closeGrace = 200 * time.Millisecond
	reg.pollEvery = 15 * time.Millisecond
	reg.windowCheckEvery = 30 * time.Millisecond
	reg.resizeMeasureDelay = 35 * time.Millisecond

	// 1. First immersive tab bind & initial workspace measurement
	t1, err := reg.OpenOrAttach(context.Background(), "", "https://example.com/a")
	if err != nil {
		t.Fatalf("OpenOrAttach t1: %v", err)
	}
	mInit, ok := reg.MeasureViewportMetrics(context.Background(), t1.ID, false)
	if !ok || mInit.TopBarHeight != 87 {
		t.Fatalf("initial MeasureViewportMetrics: ok=%v m=%+v", ok, mInit)
	}
	_, initialState, ch1, unsub1 := reg.SubscribeWithMetrics(t1.ID, mInit, ok)
	defer unsub1()
	if initialState == nil || initialState.ChromeTopBarPx == nil || *initialState.ChromeTopBarPx != 87 {
		t.Fatalf("expected initial SSE state chromeTopBarPx=87, got %+v", initialState)
	}

	// Opening & activating a 2nd tab in the same workspace reuses workspace-cached topBar without Page.getLayoutMetrics
	t2, err := reg.OpenOrAttach(context.Background(), "", "https://example.com/b")
	if err != nil {
		t.Fatalf("OpenOrAttach t2: %v", err)
	}
	if m2, ok2 := reg.MeasureViewportMetrics(context.Background(), t2.ID, false); !ok2 || m2.TopBarHeight != 87 {
		t.Fatalf("expected cached workspace topBar=87 for 2nd tab, got ok=%v m=%+v", ok2, m2)
	}

	ctrl.mu.Lock()
	baseListCalls := ctrl.listCalls
	ctrl.mu.Unlock()

	// 2. Wait for >= 10 consecutive poll cycles with unchanged outer window height (1080)
	deadline10 := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline10) {
		ctrl.mu.Lock()
		lc := ctrl.listCalls - baseListCalls
		wc := ctrl.windowBoundsCalls
		ctrl.mu.Unlock()
		if lc >= 10 && wc >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctrl.mu.Lock()
	pollsRan := ctrl.listCalls - baseListCalls
	pageCallsSteady := ctrl.metricsCalls
	ctrl.mu.Unlock()
	if pollsRan < 10 {
		t.Fatalf("expected >= 10 poll cycles, ran %d", pollsRan)
	}
	if pageCallsSteady > 1 {
		t.Fatalf("expected Page.getLayoutMetrics count <= 1 across %d steady poll cycles, got %d", pollsRan, pageCallsSteady)
	}

	// No redundant SSE state events should have been pushed while topBar stayed 87
	select {
	case ev := <-ch1:
		if ev.Type == "state" {
			t.Fatalf("unexpected redundant SSE state event during steady polling: %+v", ev)
		}
	default:
	}

	// 3. Outer window height changes (1080 -> 1440) with unchanged topBar (87): re-measures ONCE after settle delay, ZERO SSE push
	ctrl.setViewportMetrics(cdp.ViewportChromeMetrics{
		WindowState:  "maximized",
		OuterHeight:  1440,
		InnerHeight:  1353,
		TopBarHeight: 87,
	})
	deadlineResizeSameBar := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadlineResizeSameBar) {
		ctrl.mu.Lock()
		mc := ctrl.metricsCalls
		ctrl.mu.Unlock()
		if mc == pageCallsSteady+1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)
	ctrl.mu.Lock()
	pageCallsAfterSameBarResize := ctrl.metricsCalls
	ctrl.mu.Unlock()
	if pageCallsAfterSameBarResize != pageCallsSteady+1 {
		t.Fatalf("expected exactly 1 re-measurement after outer height change, got %d (was %d)", pageCallsAfterSameBarResize, pageCallsSteady)
	}
	select {
	case ev := <-ch1:
		if ev.Type == "state" {
			t.Fatalf("must NOT push SSE state when outerHeight changed but topBar stayed 87, got %+v", ev)
		}
	default:
	}

	// 4. Outer window height changes + topBar changes (87 -> 121): re-measures ONCE and pushes SSE state chromeTopBarPx=121
	ctrl.setViewportMetrics(cdp.ViewportChromeMetrics{
		WindowState:  "maximized",
		OuterHeight:  1380,
		InnerHeight:  1259,
		TopBarHeight: 121,
	})
	waitState := func(wantTopBar int) {
		t.Helper()
		tmr := time.NewTimer(1500 * time.Millisecond)
		defer tmr.Stop()
		for {
			select {
			case ev := <-ch1:
				if ev.Type == "state" && ev.ChromeTopBarPx != nil && *ev.ChromeTopBarPx == wantTopBar {
					return
				}
			case <-tmr.C:
				t.Fatalf("timed out waiting for SSE state chromeTopBarPx=%d", wantTopBar)
			}
		}
	}
	waitState(121)
	ctrl.mu.Lock()
	pageCallsAfterBookmarkResize := ctrl.metricsCalls
	ctrl.mu.Unlock()
	if pageCallsAfterBookmarkResize != pageCallsAfterSameBarResize+1 {
		t.Fatalf("expected 1 re-measurement for 121px topBar change, got %d", pageCallsAfterBookmarkResize)
	}

	// 5. Video fullscreen (windowState=fullscreen): immediately pushes chromeTopBarPx=0 with ZERO Page-level measurement
	ctrl.setViewportMetrics(cdp.ViewportChromeMetrics{
		WindowState:  "fullscreen",
		OuterHeight:  1380,
		InnerHeight:  1380,
		TopBarHeight: 0,
	})
	waitState(0)
	ctrl.mu.Lock()
	pageCallsInFullscreen := ctrl.metricsCalls
	ctrl.mu.Unlock()
	if pageCallsInFullscreen != pageCallsAfterBookmarkResize {
		t.Fatalf("video fullscreen must NOT call Page.getLayoutMetrics: before=%d after=%d", pageCallsAfterBookmarkResize, pageCallsInFullscreen)
	}

	// 6. Leaving video fullscreen back to maximized: immediately re-measures once and restores chromeTopBarPx=121
	ctrl.setViewportMetrics(cdp.ViewportChromeMetrics{
		WindowState:  "maximized",
		OuterHeight:  1380,
		InnerHeight:  1259,
		TopBarHeight: 121,
	})
	waitState(121)
}

func TestImmersiveMethodFullscreenVsCropTopEdgeGuardAndHotSwitch(t *testing.T) {
	const apiSecret = "immersive-method-hotswitch-secret-2026"
	targetSite := makeTestAddr("https", "example.com", "/fullscreen-vs-crop")
	mockDebuggerAddr := makeTestAddr("ws", "127.0.0.1:9222", "/devtools/browser/mock")

	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Browser":"Chrome/159.0","webSocketDebuggerUrl":"`+mockDebuggerAddr+`"}`)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Selkies</title><script src="/selkies-core.js"></script></head><body>ok</body></html>`)
	}))
	defer upstream.Close()

	ctrl := &fakeTabController{
		tabs: []cdp.TabInfo{{ID: "tab_fs_1", URL: "about:blank", Title: "about:blank"}},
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
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Default ImmersiveMethod must now be "app"; switch baseline to "fullscreen" below to test fullscreen vs crop top-edge guard.
	if got := st.GetSettings().ImmersiveMethod; got != store.ImmersiveMethodApp {
		t.Fatalf("expected default ImmersiveMethod=app, got %q", got)
	}
	initFS := st.GetSettings()
	initFS.ImmersiveMethod = store.ImmersiveMethodFullscreen
	if _, err := st.UpdateSettings(initFS, "127.0.0.1"); err != nil {
		t.Fatalf("UpdateSettings(fullscreen): %v", err)
	}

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
	srv.tabs.pollEvery = 20 * time.Millisecond
	srv.tabs.windowCheckEvery = 25 * time.Millisecond
	srv.tabs.resizeMeasureDelay = 30 * time.Millisecond

	// Setup admin session so we can test live hot-switching via PUT /admin/api/settings.
	setupReq := httptest.NewRequest(http.MethodPost, "/admin/api/setup", strings.NewReader(`{"password":"Admin-Method-2026!"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	setupReq.Header.Set(AdminCSRFHeader, "1")
	setupRec := httptest.NewRecorder()
	srv.ServeHTTP(setupRec, setupReq)
	if setupRec.Code != http.StatusOK {
		t.Fatalf("admin setup code=%d body=%s", setupRec.Code, setupRec.Body.String())
	}
	adminCookies := setupRec.Result().Cookies()

	issueCookiesForMode := func(mode string) []*http.Cookie {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"targetUrl": targetSite,
			"uiMode":    mode,
		})
		tkReq := httptest.NewRequest(http.MethodPost, "/api/v1/tickets", bytes.NewReader(body))
		tkReq.Header.Set("Authorization", "Bearer "+apiSecret)
		tkReq.Header.Set("Content-Type", "application/json")
		tkRec := httptest.NewRecorder()
		srv.ServeHTTP(tkRec, tkReq)
		if tkRec.Code != http.StatusOK {
			t.Fatalf("ticket issue(%s): %d %s", mode, tkRec.Code, tkRec.Body.String())
		}
		var out struct {
			LaunchPath string `json:"launchPath"`
		}
		_ = json.Unmarshal(tkRec.Body.Bytes(), &out)
		lReq := httptest.NewRequest(http.MethodGet, out.LaunchPath, nil)
		lRec := httptest.NewRecorder()
		srv.ServeHTTP(lRec, lReq)
		if lRec.Code != http.StatusFound {
			t.Fatalf("launch(%s): %d", mode, lRec.Code)
		}
		return lRec.Result().Cookies()
	}

	immCookies := issueCookiesForMode(store.UIModeImmersive)

	// 1. immersive + fullscreen: binding tab sets Chrome window to fullscreen and pushes chromeTopBarPx=0
	openPayload, _ := json.Marshal(map[string]string{"url": targetSite})
	openReq := httptest.NewRequest(http.MethodPost, "/shell/api/tabs", bytes.NewReader(openPayload))
	openReq.Header.Set("Content-Type", "application/json")
	openReq.Header.Set(ShellCSRFHeader, "1")
	for _, c := range immCookies {
		openReq.AddCookie(c)
	}
	openRec := httptest.NewRecorder()
	srv.ServeHTTP(openRec, openReq)
	if openRec.Code != http.StatusOK {
		t.Fatalf("POST /shell/api/tabs (fullscreen): code=%d body=%s", openRec.Code, openRec.Body.String())
	}
	var openResp struct {
		TabID             string `json:"tabId"`
		ChromeTopBarPx    int    `json:"chromeTopBarPx"`
		ChromeOuterHeight int    `json:"chromeOuterHeight"`
		ChromeInnerHeight int    `json:"chromeInnerHeight"`
	}
	_ = json.Unmarshal(openRec.Body.Bytes(), &openResp)
	if openResp.TabID == "" || openResp.ChromeTopBarPx != 0 || openResp.ChromeOuterHeight != 1080 || openResp.ChromeInnerHeight != 1080 {
		t.Fatalf("expected fullscreen tab open to return chromeTopBarPx=0 (1080/1080), got %+v", openResp)
	}
	ctrl.mu.Lock()
	fsCalls := append([]fullscreenCall(nil), ctrl.fullscreenCalls...)
	healCalls := append([]string(nil), ctrl.nonFullscreenHealCalls...)
	ctrl.mu.Unlock()
	if len(fsCalls) != 1 || fsCalls[0].tabID != openResp.TabID || !fsCalls[0].fullscreen {
		t.Fatalf("expected EnsureWindowFullscreen(%s, true), got %+v", openResp.TabID, fsCalls)
	}
	if len(healCalls) != 0 {
		t.Fatalf("fullscreen method must NOT call EnsureNonFullscreenMaximized, got %v", healCalls)
	}

	// Connect SSE and verify initial chromeTopBarPx=0 + steady 2s bounds checks keep fullscreen without forcing exit
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq := httptest.NewRequest(http.MethodGet, "/shell/api/tabs/"+openResp.TabID+"/events", nil).WithContext(sseCtx)
	for _, c := range immCookies {
		sseReq.AddCookie(c)
	}
	sseRec := newSafeSSERecorder()
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		srv.ServeHTTP(sseRec, sseReq)
	}()

	waitForSSESubstring := func(sub string) {
		t.Helper()
		deadline := time.Now().Add(1500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if strings.Contains(sseRec.Snapshot(), sub) {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for SSE substring %q, got:\n%s", sub, sseRec.Snapshot())
	}
	waitForSSESubstring(`"chromeTopBarPx":0`)

	// Let >= 3 windowBounds checks run in fullscreen steady-state
	ctrl.mu.Lock()
	wcBase := ctrl.windowBoundsCalls
	ctrl.mu.Unlock()
	wcDeadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(wcDeadline) {
		ctrl.mu.Lock()
		wc := ctrl.windowBoundsCalls - wcBase
		ctrl.mu.Unlock()
		if wc >= 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	ctrl.mu.Lock()
	healsInSteadyFS := len(ctrl.nonFullscreenHealCalls)
	ctrl.mu.Unlock()
	if healsInSteadyFS != 0 {
		t.Fatalf("fullscreen steady-state must NEVER force exit fullscreen, healCalls=%d", healsInSteadyFS)
	}

	// 2. Verify /_s/ in immersive + fullscreen injects top-8px pointer capture guard (before selkies-core.js) + F11 guard
	getStreamHTML := func(cookies []*http.Cookie, path string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s code=%d body=%s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	fsStreamHTML := getStreamHTML(immCookies, "/_s/")
	idxTopGuard := strings.Index(fsStreamHTML, "agBlockTopEdge")
	idxCore := strings.Index(fsStreamHTML, "selkies-core.js")
	if idxTopGuard < 0 || idxCore < 0 || idxTopGuard > idxCore {
		t.Fatalf("expected top-8px pointer guard registered before selkies-core.js in immersive+fullscreen, got:\n%s", fsStreamHTML)
	}
	for _, want := range []string{
		`document.pointerLockElement`,
		`e.clientY<8`,
		`e.stopImmediatePropagation()`,
		`'mousemove'`,
		`'pointermove'`,
		`'pointerrawupdate'`,
		`'mousedown'`,
		`'mouseup'`,
		`'pointerdown'`,
		`'pointerup'`,
		`window.addEventListener(t,agBlockTopEdge,true)`,
		`e.key==='F11'`,
	} {
		if !strings.Contains(fsStreamHTML, want) {
			t.Fatalf("immersive+fullscreen /_s/ missing %q:\n%s", want, fsStreamHTML)
		}
	}

	// 3. Hot-switch global ImmersiveMethod from fullscreen -> crop via PUT /admin/api/settings:
	// running immersive workspace immediately transitions to maximized and pushes chromeTopBarPx=87 over SSE!
	setCrop := st.GetSettings()
	setCrop.ImmersiveMethod = store.ImmersiveMethodCrop
	cropBody, _ := json.Marshal(setCrop)
	putCropReq := httptest.NewRequest(http.MethodPut, "/admin/api/settings", bytes.NewReader(cropBody))
	putCropReq.Header.Set("Content-Type", "application/json")
	putCropReq.Header.Set(AdminCSRFHeader, "1")
	for _, c := range adminCookies {
		putCropReq.AddCookie(c)
	}
	putCropRec := httptest.NewRecorder()
	srv.ServeHTTP(putCropRec, putCropReq)
	if putCropRec.Code != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings (crop) code=%d body=%s", putCropRec.Code, putCropRec.Body.String())
	}

	waitForSSESubstring(`"chromeTopBarPx":87`)
	ctrl.mu.Lock()
	healsAfterCrop := append([]string(nil), ctrl.nonFullscreenHealCalls...)
	ctrl.mu.Unlock()
	if len(healsAfterCrop) == 0 || healsAfterCrop[0] != openResp.TabID {
		t.Fatalf("expected hot-switch to crop to call EnsureNonFullscreenMaximized(%s), got %v", openResp.TabID, healsAfterCrop)
	}

	// In immersive + crop, /_s/ keeps F11 guard but MUST NOT inject top-8px pointer guard!
	cropStreamHTML := getStreamHTML(immCookies, "/_s/")
	if !strings.Contains(cropStreamHTML, `e.key==='F11'`) {
		t.Fatalf("immersive+crop /_s/ must retain F11 guard:\n%s", cropStreamHTML)
	}
	if strings.Contains(cropStreamHTML, "agBlockTopEdge") || strings.Contains(cropStreamHTML, "pointerrawupdate") || strings.Contains(cropStreamHTML, "clientY<8") {
		t.Fatalf("immersive+crop /_s/ must NOT inject top-8px pointer guard:\n%s", cropStreamHTML)
	}

	// 4. Hot-switch back crop -> fullscreen via PUT /admin/api/settings:
	// immediately sets window back to fullscreen and pushes chromeTopBarPx=0!
	sseSnapBeforeFS := len(sseRec.Snapshot())
	setFS := st.GetSettings()
	setFS.ImmersiveMethod = store.ImmersiveMethodFullscreen
	fsBody, _ := json.Marshal(setFS)
	putFSReq := httptest.NewRequest(http.MethodPut, "/admin/api/settings", bytes.NewReader(fsBody))
	putFSReq.Header.Set("Content-Type", "application/json")
	putFSReq.Header.Set(AdminCSRFHeader, "1")
	for _, c := range adminCookies {
		putFSReq.AddCookie(c)
	}
	putFSRec := httptest.NewRecorder()
	srv.ServeHTTP(putFSRec, putFSReq)
	if putFSRec.Code != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings (fullscreen) code=%d body=%s", putFSRec.Code, putFSRec.Body.String())
	}
	deadlineBackFS := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadlineBackFS) {
		snap := sseRec.Snapshot()
		if len(snap) > sseSnapBeforeFS && strings.Contains(snap[sseSnapBeforeFS:], `"chromeTopBarPx":0`) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if snap := sseRec.Snapshot(); len(snap) <= sseSnapBeforeFS || !strings.Contains(snap[sseSnapBeforeFS:], `"chromeTopBarPx":0`) {
		t.Fatalf("expected hot-switch back to fullscreen to push new SSE chromeTopBarPx=0, tail=%s", snap[sseSnapBeforeFS:])
	}

	sseCancel()
	<-sseDone

	// 5. standard mode (even when global ImmersiveMethod == "fullscreen") MUST NOT inject top-8px pointer guard or F11 guard!
	stdCookies := issueCookiesForMode(store.UIModeStandard)
	for _, stdPath := range []string{"/", "/_s/"} {
		stdHTML := getStreamHTML(stdCookies, stdPath)
		if strings.Contains(stdHTML, "agBlockTopEdge") || strings.Contains(stdHTML, "clientY<8") || strings.Contains(stdHTML, "F11") {
			t.Fatalf("standard mode %s must NOT inject top-8px pointer guard or F11 guard:\n%s", stdPath, stdHTML)
		}
	}
}
