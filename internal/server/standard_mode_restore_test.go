package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
)

func testWebURL(host, p string) string {
	return (&url.URL{
		Scheme: "https",
		Host:   host,
		Path:   p,
	}).String()
}

func testLauncherBlankURL(nonce, theme string) string {
	return (&url.URL{
		Scheme:   "http",
		Host:     "127.0.0.1:9224",
		Path:     "/blank",
		RawQuery: fmt.Sprintf("n=%s&theme=%s", nonce, theme),
	}).String()
}

// standardRestoreFakeCDP models Chrome 159 window semantics across --app windows (TopBarHeight=0),
// browser-fullscreen regular windows (WindowState="fullscreen", TopBarHeight=0 -> maximized TopBarHeight=87),
// regular Chrome windows spawned via CreateTab (WindowState="maximized", TopBarHeight=87), and realistic
// SingleTabGuard target-creation enforcement.
type standardRestoreFakeCDP struct {
	mu               sync.Mutex
	allowPrivate     bool
	appLauncherOn    bool
	appLinkActive    bool
	singleTabActive  bool
	singleTabPrimID  string
	transitionDepth  int
	tempAllowed      map[string]time.Time
	seq              int
	appSeq           int
	tabs             []cdp.TabInfo
	perTabMetrics    map[string]cdp.ViewportChromeMetrics
	isAppWindow      map[string]bool
	createdRegular   []string
	closedTabs       []string
	activatedTabs    []string
	maximizedTabs    []string
	nonFSHealedTabs  []string
	metricsProbeHits int
}

func newStandardRestoreFakeCDP(allowPrivate bool) *standardRestoreFakeCDP {
	return &standardRestoreFakeCDP{
		allowPrivate:  allowPrivate,
		appLauncherOn: true,
		tempAllowed:   make(map[string]time.Time),
		perTabMetrics: make(map[string]cdp.ViewportChromeMetrics),
		isAppWindow:   make(map[string]bool),
	}
}

func (f *standardRestoreFakeCDP) seedAppWindow(id, rawURL string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tabs = append(f.tabs, cdp.TabInfo{ID: id, URL: rawURL, Title: rawURL})
	f.isAppWindow[id] = true
	f.perTabMetrics[id] = cdp.ViewportChromeMetrics{
		WindowState:  "maximized",
		OuterHeight:  1080,
		InnerHeight:  1080,
		TopBarHeight: 0,
	}
}

func (f *standardRestoreFakeCDP) seedFullscreenRegularWindow(id, rawURL string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tabs = append(f.tabs, cdp.TabInfo{ID: id, URL: rawURL, Title: rawURL})
	f.isAppWindow[id] = false
	f.perTabMetrics[id] = cdp.ViewportChromeMetrics{
		WindowState:  "fullscreen",
		OuterHeight:  1080,
		InnerHeight:  1080,
		TopBarHeight: 0,
	}
}

func (f *standardRestoreFakeCDP) resetWithAppWindows(businessURL string, blankCount int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tabs = nil
	f.perTabMetrics = make(map[string]cdp.ViewportChromeMetrics)
	f.isAppWindow = make(map[string]bool)
	f.createdRegular = nil
	f.closedTabs = nil
	f.metricsProbeHits = 0
	if businessURL != "" {
		f.appSeq++
		id := fmt.Sprintf("app_biz_%d", f.appSeq)
		f.tabs = append(f.tabs, cdp.TabInfo{ID: id, URL: businessURL, Title: businessURL})
		f.isAppWindow[id] = true
		f.perTabMetrics[id] = cdp.ViewportChromeMetrics{
			WindowState:  "maximized",
			OuterHeight:  1080,
			InnerHeight:  1080,
			TopBarHeight: 0,
		}
	}
	for i := 0; i < blankCount; i++ {
		f.appSeq++
		id := fmt.Sprintf("app_blank_%d", f.appSeq)
		u := testLauncherBlankURL(fmt.Sprintf("seed_%d", f.appSeq), "dark")
		f.tabs = append(f.tabs, cdp.TabInfo{ID: id, URL: u, Title: "blank"})
		f.isAppWindow[id] = true
		f.perTabMetrics[id] = cdp.ViewportChromeMetrics{
			WindowState:  "maximized",
			OuterHeight:  1080,
			InnerHeight:  1080,
			TopBarHeight: 0,
		}
	}
}

func (f *standardRestoreFakeCDP) SetAllowPrivate(allow bool) {
	f.mu.Lock()
	f.allowPrivate = allow
	f.mu.Unlock()
}

func (f *standardRestoreFakeCDP) HasAppLauncher() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.appLauncherOn
}

func (f *standardRestoreFakeCDP) SetAppLauncher(addr, token string) {
	f.mu.Lock()
	f.appLauncherOn = strings.TrimSpace(token) != ""
	f.mu.Unlock()
}

func (f *standardRestoreFakeCDP) CreateAppWindowTab(ctx context.Context, theme string) (cdp.TabInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appSeq++
	id := fmt.Sprintf("app_tab_%d", f.appSeq)
	u := testLauncherBlankURL(fmt.Sprintf("nonce_%d", f.appSeq), theme)
	info := cdp.TabInfo{ID: id, Title: "blank", URL: u}
	f.tabs = append(f.tabs, info)
	f.isAppWindow[id] = true
	f.perTabMetrics[id] = cdp.ViewportChromeMetrics{
		WindowState:  "maximized",
		OuterHeight:  1080,
		InnerHeight:  1080,
		TopBarHeight: 0,
	}
	return info, nil
}

func (f *standardRestoreFakeCDP) EnableAppLinkIntercept(ctx context.Context, onOpenURL func(sourceTabID, targetURL string)) error {
	f.mu.Lock()
	if !f.singleTabActive {
		f.appLinkActive = true
	}
	f.mu.Unlock()
	return nil
}

func (f *standardRestoreFakeCDP) DisableAppLinkIntercept() {
	f.mu.Lock()
	f.appLinkActive = false
	f.mu.Unlock()
}

func (f *standardRestoreFakeCDP) isAppLinkActive() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.appLinkActive
}

func (f *standardRestoreFakeCDP) BeginManagedSingleTabTransition(ttl time.Duration) func() {
	f.mu.Lock()
	f.transitionDepth++
	f.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			f.mu.Lock()
			if f.transitionDepth > 0 {
				f.transitionDepth--
			}
			f.mu.Unlock()
		})
	}
}

func (f *standardRestoreFakeCDP) AllowTemporarySingleTabTarget(targetID string, ttl time.Duration) {
	id := strings.TrimSpace(targetID)
	if id == "" {
		return
	}
	f.mu.Lock()
	f.tempAllowed[id] = time.Now().Add(ttl)
	f.mu.Unlock()
}

func (f *standardRestoreFakeCDP) EnableSingleTabGuard(ctx context.Context, preferredPrimaryTabID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appLinkActive = false
	f.singleTabActive = true
	if strings.TrimSpace(preferredPrimaryTabID) != "" {
		f.singleTabPrimID = strings.TrimSpace(preferredPrimaryTabID)
	}
	if len(f.tabs) == 0 {
		return nil
	}
	keepID := f.singleTabPrimID
	found := false
	for _, t := range f.tabs {
		if t.ID == keepID {
			found = true
			break
		}
	}
	if !found {
		keepID = f.tabs[0].ID
		for _, t := range f.tabs {
			if !cdp.IsAppLauncherBlankURL(t.URL) && t.URL != "about:blank" {
				keepID = t.ID
				break
			}
		}
	}
	now := time.Now()
	kept := make([]cdp.TabInfo, 0, len(f.tabs))
	for _, t := range f.tabs {
		exp, allowed := f.tempAllowed[t.ID]
		if t.ID == keepID || cdp.IsAppLauncherBlankURL(t.URL) || (allowed && now.Before(exp)) {
			kept = append(kept, t)
		} else {
			f.closedTabs = append(f.closedTabs, t.ID)
			delete(f.perTabMetrics, t.ID)
			delete(f.isAppWindow, t.ID)
		}
	}
	f.tabs = kept
	f.singleTabPrimID = keepID
	return nil
}

func (f *standardRestoreFakeCDP) DisableSingleTabGuard() {
	f.mu.Lock()
	f.singleTabActive = false
	f.singleTabPrimID = ""
	f.mu.Unlock()
}

func (f *standardRestoreFakeCDP) IsSingleTabGuardActive() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.singleTabActive
}

func (f *standardRestoreFakeCDP) SetSingleTabPrimaryTarget(tabID string) {
	f.mu.Lock()
	if strings.TrimSpace(tabID) != "" {
		f.singleTabPrimID = strings.TrimSpace(tabID)
	}
	f.mu.Unlock()
}

func (f *standardRestoreFakeCDP) SingleTabPrimaryTarget() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.singleTabPrimID
}

func (f *standardRestoreFakeCDP) ListTabs(ctx context.Context) ([]cdp.TabInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]cdp.TabInfo, len(f.tabs))
	copy(out, f.tabs)
	return out, nil
}

func (f *standardRestoreFakeCDP) CreateTab(ctx context.Context, targetURL string) (cdp.TabInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.TrimSpace(targetURL) == "" {
		targetURL = "about:blank"
	}
	f.seq++
	id := fmt.Sprintf("std_tab_%d", f.seq)

	// Simulate real SingleTabGuard: if active without BeginManagedSingleTabTransition, unauthorized new tabs get killed!
	if f.singleTabActive && f.transitionDepth == 0 && len(f.tabs) > 0 {
		f.closedTabs = append(f.closedTabs, id)
		return cdp.TabInfo{ID: id, URL: targetURL, Title: targetURL}, nil
	}

	info := cdp.TabInfo{ID: id, URL: targetURL, Title: targetURL}
	f.tabs = append(f.tabs, info)
	f.isAppWindow[id] = false
	f.perTabMetrics[id] = cdp.ViewportChromeMetrics{
		WindowState:  "maximized",
		OuterHeight:  1080,
		InnerHeight:  993,
		TopBarHeight: 87,
	}
	f.createdRegular = append(f.createdRegular, id)
	return info, nil
}

func (f *standardRestoreFakeCDP) NavigateTab(ctx context.Context, tabID, targetURL string) error {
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

func (f *standardRestoreFakeCDP) ActivateTab(ctx context.Context, tabID string) error {
	f.mu.Lock()
	f.activatedTabs = append(f.activatedTabs, tabID)
	f.mu.Unlock()
	return nil
}

func (f *standardRestoreFakeCDP) CloseTab(ctx context.Context, tabID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closedTabs = append(f.closedTabs, tabID)
	next := f.tabs[:0]
	for _, t := range f.tabs {
		if t.ID != tabID {
			next = append(next, t)
		}
	}
	f.tabs = next
	delete(f.perTabMetrics, tabID)
	delete(f.isAppWindow, tabID)
	return nil
}

func (f *standardRestoreFakeCDP) ApplyTabAppearance(ctx context.Context, tabID, lang, theme string) error {
	return nil
}

func (f *standardRestoreFakeCDP) ApplyTabLanguage(ctx context.Context, tabID, lang string) error {
	return nil
}

func (f *standardRestoreFakeCDP) ApplyTabTheme(ctx context.Context, tabID, theme string) error {
	return nil
}

func (f *standardRestoreFakeCDP) HistoryDelta(ctx context.Context, tabID string, delta int) error {
	return nil
}

func (f *standardRestoreFakeCDP) ReloadTab(ctx context.Context, tabID string) error {
	return nil
}

func (f *standardRestoreFakeCDP) EnsureWindowFullscreen(ctx context.Context, targetID string, fullscreen bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.perTabMetrics[targetID]
	if !ok {
		m = cdp.ViewportChromeMetrics{OuterHeight: 1080, InnerHeight: 993, TopBarHeight: 87}
	}
	if fullscreen {
		m.WindowState = "fullscreen"
		m.InnerHeight = m.OuterHeight
		m.TopBarHeight = 0
	} else if f.isAppWindow[targetID] {
		m.WindowState = "maximized"
		m.InnerHeight = m.OuterHeight
		m.TopBarHeight = 0
	} else {
		m.WindowState = "maximized"
		m.InnerHeight = 993
		m.TopBarHeight = 87
	}
	f.perTabMetrics[targetID] = m
	return nil
}

func (f *standardRestoreFakeCDP) EnsureNonFullscreenMaximized(ctx context.Context, targetID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nonFSHealedTabs = append(f.nonFSHealedTabs, targetID)
	if m, ok := f.perTabMetrics[targetID]; ok {
		m.WindowState = "maximized"
		if f.isAppWindow[targetID] {
			m.InnerHeight = m.OuterHeight
			m.TopBarHeight = 0
		} else {
			m.OuterHeight = 1080
			m.InnerHeight = 993
			m.TopBarHeight = 87
		}
		f.perTabMetrics[targetID] = m
	}
	return nil
}

func (f *standardRestoreFakeCDP) EnsureWindowMaximized(ctx context.Context, targetID string) error {
	f.mu.Lock()
	f.maximizedTabs = append(f.maximizedTabs, targetID)
	f.mu.Unlock()
	return f.EnsureNonFullscreenMaximized(ctx, targetID)
}

func (f *standardRestoreFakeCDP) GetWindowBounds(ctx context.Context, targetID string) (cdp.WindowBounds, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.perTabMetrics[targetID]; ok {
		return cdp.WindowBounds{WindowID: 1, Width: 1920, Height: m.OuterHeight, WindowState: m.WindowState}, nil
	}
	return cdp.WindowBounds{WindowID: 1, Width: 1920, Height: 1080, WindowState: "maximized"}, nil
}

func (f *standardRestoreFakeCDP) GetViewportChromeMetrics(ctx context.Context, targetID string) (cdp.ViewportChromeMetrics, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.metricsProbeHits++
	if m, ok := f.perTabMetrics[targetID]; ok {
		return m, nil
	}
	return cdp.ViewportChromeMetrics{
		WindowState:  "maximized",
		OuterHeight:  1080,
		InnerHeight:  993,
		TopBarHeight: 87,
	}, nil
}

func (f *standardRestoreFakeCDP) Navigate(ctx context.Context, targetURL string) error {
	return f.NavigateWithOptions(ctx, targetURL, cdp.OpenOptions{InPlace: f.IsSingleTabGuardActive()})
}

func (f *standardRestoreFakeCDP) NavigateWithOptions(ctx context.Context, targetURL string, opts cdp.OpenOptions) error {
	f.mu.Lock()
	allowPriv := f.allowPrivate
	if f.singleTabActive {
		opts.InPlace = true
	}
	prim := f.singleTabPrimID
	f.mu.Unlock()

	if _, err := cdp.ValidateTargetURL(targetURL, allowPriv); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if opts.InPlace && len(f.tabs) > 0 {
		idx := 0
		if prim != "" {
			for i := range f.tabs {
				if f.tabs[i].ID == prim {
					idx = i
					break
				}
			}
		}
		f.tabs[idx].URL = targetURL
		f.tabs[idx].Title = targetURL
		return nil
	}
	// Mirrors cdp.Client.Navigate reusing a single blank tab (which would have been an --app window if not pre-healed!).
	if len(f.tabs) == 1 && (f.tabs[0].URL == "" || f.tabs[0].URL == "about:blank" || cdp.IsAppLauncherBlankURL(f.tabs[0].URL)) {
		f.tabs[0].URL = targetURL
		f.tabs[0].Title = targetURL
		return nil
	}
	f.seq++
	id := fmt.Sprintf("std_tab_%d", f.seq)
	f.tabs = append(f.tabs, cdp.TabInfo{ID: id, URL: targetURL, Title: targetURL})
	f.isAppWindow[id] = false
	f.perTabMetrics[id] = cdp.ViewportChromeMetrics{
		WindowState:  "maximized",
		OuterHeight:  1080,
		InnerHeight:  993,
		TopBarHeight: 87,
	}
	return nil
}

func (f *standardRestoreFakeCDP) CloseBrowser(ctx context.Context) error { return nil }

func (f *standardRestoreFakeCDP) Probe(ctx context.Context, opts cdp.ProbeOptions) (*cdp.ProbeResult, error) {
	return &cdp.ProbeResult{OK: true, URL: opts.URL, FinalURL: opts.URL, Status: 200}, nil
}

func (f *standardRestoreFakeCDP) assertOnlyStandardWindows(t *testing.T) []cdp.TabInfo {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.tabs) == 0 {
		t.Fatal("expected at least 1 live regular Chrome tab, got 0")
	}
	for _, tab := range f.tabs {
		if f.isAppWindow[tab.ID] {
			t.Fatalf("leftover --app window still open: id=%s url=%s", tab.ID, tab.URL)
		}
		if cdp.IsAppLauncherBlankURL(tab.URL) {
			t.Fatalf("leftover app-launcher blank placeholder still open: id=%s url=%s", tab.ID, tab.URL)
		}
		m, ok := f.perTabMetrics[tab.ID]
		if !ok || m.TopBarHeight <= 0 || strings.EqualFold(m.WindowState, "fullscreen") {
			t.Fatalf("tab %s (%s) does not have restored Chrome top bar: metrics=%+v", tab.ID, tab.URL, m)
		}
	}
	out := make([]cdp.TabInfo, len(f.tabs))
	copy(out, f.tabs)
	return out
}

func TestImmersiveToStandardHotSwitchAndColdStartSelfHeal(t *testing.T) {
	hostDataRoot := t.TempDir()
	gwDataDir := filepath.Join(hostDataRoot, "gateway")
	policyDir := filepath.Join(hostDataRoot, "chrome-policy")
	if err := os.MkdirAll(gwDataDir, 0o700); err != nil {
		t.Fatalf("MkdirAll gwDataDir: %v", err)
	}
	if err := os.MkdirAll(policyDir, 0o755); err != nil {
		t.Fatalf("MkdirAll policyDir: %v", err)
	}

	var upMu sync.Mutex
	upstreams := make(map[string]*testpipe.Server)
	t.Cleanup(func() {
		upMu.Lock()
		defer upMu.Unlock()
		for _, s := range upstreams {
			s.Close()
		}
	})
	dialContainerUpstream := func(ctx context.Context, network, addr string) (net.Conn, error) {
		upMu.Lock()
		srv, ok := upstreams[addr]
		if !ok {
			srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = io.WriteString(w, "<!doctype html><html><head><title>Selkies</title></head><body>stream</body></html>")
			}))
			upstreams[addr] = srv
		}
		upMu.Unlock()
		return srv.Listener.DialContext(ctx, network, addr)
	}

	cfg := &config.Config{
		Listen:              "127.0.0.1:0",
		DataDir:             gwDataDir,
		ChromePolicyDir:     policyDir,
		HostPolicyDir:       policyDir,
		HostDataDir:         hostDataRoot,
		GatewayContainer:    "ange-chrome-gateway",
		PoolEnabled:         true,
		PoolNetwork:         "ange-chrome-net",
		CDPProxyPort:        9223,
		MaxActiveBrowsers:   8,
		DefaultUIMode:       store.UIModeImmersive,
		Driver:              config.DriverSelkies,
		SessionTTL:          time.Hour,
		WakingTimeout:       5 * time.Second,
		StopTimeout:         20 * time.Second,
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     2 * time.Minute,
		KeepAliveMaxMin:     240,
		AllowPrivateURLs:    true,
		ProbeMaxConcurrency: 4,
		TrustProxy:          true,
		InsecureCookie:      true,
		BrowserTemplate:     config.DefaultBrowserTemplateConfig(),
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	memDocker := newMemPoolDocker(hostDataRoot)

	var cdpMu sync.Mutex
	cdpByContainer := make(map[string]*standardRestoreFakeCDP)
	getCDP := func(cname string, allowPrivate bool) *standardRestoreFakeCDP {
		cdpMu.Lock()
		defer cdpMu.Unlock()
		ctrl, ok := cdpByContainer[cname]
		if !ok {
			ctrl = newStandardRestoreFakeCDP(allowPrivate)
			cdpByContainer[cname] = ctrl
		}
		return ctrl
	}

	pool, err := lifecycle.NewPoolManager(lifecycle.PoolOptions{
		Config:        cfg,
		Docker:        memDocker,
		Store:         st,
		ProbeInterval: 5 * time.Millisecond,
		IdleCheckTick: time.Hour,
		Dial:          dialContainerUpstream,
		NewDriver: func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
			return &poolTestDriver{
				docker:        memDocker,
				containerName: containerName,
				upstreamAddr:  upstreamAddr,
				cdpAddr:       cdpAddr,
			}, nil
		},
		NewCDP: func(containerName, cdpAddr string, allowPrivate bool) cdp.Inspector {
			return getCDP(containerName, allowPrivate)
		},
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

	gw := testpipe.NewServer(srv)
	defer gw.Close()
	rawClient := gw.Client()
	noRedir := &http.Client{
		Transport: gw.Transport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	doJSON := func(method, path string, cookie *http.Cookie, headers map[string]string, payload any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if payload != nil {
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("marshal payload: %v", err)
			}
			rdr = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, gw.BaseURL+path, rdr)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := rawClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, b
	}

	mintLaunchSessionCookie := func(bearer, userID string) *http.Cookie {
		t.Helper()
		resp, body := doJSON(http.MethodPost, "/api/v1/tickets", nil, map[string]string{
			"Authorization": "Bearer " + bearer,
		}, map[string]any{
			"userId":  userID,
			"wakeNow": false,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/v1/tickets status=%d body=%s", resp.StatusCode, string(body))
		}
		var out struct {
			LaunchPath string `json:"launchPath"`
		}
		if err := json.Unmarshal(body, &out); err != nil || out.LaunchPath == "" {
			t.Fatalf("parse tickets response: %v body=%s", err, string(body))
		}
		entryReq, err := http.NewRequest(http.MethodGet, gw.BaseURL+out.LaunchPath, nil)
		if err != nil {
			t.Fatalf("NewRequest launchPath: %v", err)
		}
		entryResp, err := noRedir.Do(entryReq)
		if err != nil {
			t.Fatalf("GET launchPath: %v", err)
		}
		_, _ = io.ReadAll(entryResp.Body)
		_ = entryResp.Body.Close()
		for _, c := range entryResp.Cookies() {
			if c.Name == auth.CookieName {
				return c
			}
		}
		t.Fatalf("/launch did not issue %s cookie", auth.CookieName)
		return nil
	}

	csrf := map[string]string{AdminCSRFHeader: "1"}
	setupResp, _ := doJSON(http.MethodPost, "/admin/api/setup", nil, csrf, map[string]string{
		"password": "Admin-StdRestore-2026!",
	})
	var adminCookie *http.Cookie
	for _, c := range setupResp.Cookies() {
		if c.Name == "ange_chrome_admin_sid" {
			adminCookie = c
		}
	}
	if adminCookie == nil {
		t.Fatal("missing admin session cookie")
	}

	// =========================================================================
	// Scenario 1: immersive + app -> PUT /admin/api/keys/{id}/policy -> standard
	// =========================================================================
	t.Run("Scenario1_ImmersiveApp_To_Standard_HotSwitch", func(t *testing.T) {
		keyView, keyPlain, err := st.CreateAPIKey(store.CreateKeyInput{
			Name:      "AppToStd",
			Namespace: "ns-app-std",
			Scopes:    store.AllScopes,
		}, "127.0.0.1")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		wsID, _ := store.DeriveWorkspaceIdentity("ns-app-std", "u1")
		ctrl := getCDP(wsID.ContainerName, true)
		bizURL := testWebURL("example.com", "/topic/1")

		rt, err := srv.ensureWorkspaceAwake(context.Background(), wsID, store.UIModeImmersive, "", "")
		if err != nil {
			t.Fatalf("ensureWorkspaceAwake: %v", err)
		}
		_ = rt.tabs.ApplyImmersiveMethod(context.Background(), store.ImmersiveMethodApp)
		ctrl.resetWithAppWindows(bizURL, 2)
		rt.tabs.mu.Lock()
		if rt.tabs.appWindowTabIDs == nil {
			rt.tabs.appWindowTabIDs = make(map[string]struct{})
		}
		for _, tab := range ctrl.tabs {
			rt.tabs.appWindowTabIDs[tab.ID] = struct{}{}
		}
		rt.tabs.mu.Unlock()
		if !ctrl.isAppLinkActive() {
			t.Fatal("expected AppLinkIntercept enabled in immersive+app mode")
		}
		browserCookie := mintLaunchSessionCookie(keyPlain, "u1")

		memDocker.mu.Lock()
		createsBefore := memDocker.createCount
		memDocker.mu.Unlock()

		resp, body := doJSON(http.MethodPut, "/admin/api/keys/"+keyView.ID+"/policy", adminCookie, csrf, map[string]any{
			"defaultUiMode": "standard",
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT policy status=%d body=%s", resp.StatusCode, string(body))
		}
		var polOut map[string]any
		_ = json.Unmarshal(body, &polOut)
		if polOut["defaultUiModeChanged"] != true {
			t.Fatalf("expected defaultUiModeChanged=true, got %v", polOut["defaultUiModeChanged"])
		}

		memDocker.mu.Lock()
		createsAfter := memDocker.createCount
		memDocker.mu.Unlock()
		if createsAfter != createsBefore {
			t.Fatalf("immersive+app -> standard must NOT recreate container: before=%d after=%d", createsBefore, createsAfter)
		}
		if ctrl.isAppLinkActive() {
			t.Fatal("expected AppLinkIntercept disabled after switching to standard")
		}
		live := ctrl.assertOnlyStandardWindows(t)
		if len(live) != 1 || live[0].URL != bizURL {
			t.Fatalf("expected migrated business URL in regular window, got %+v", live)
		}

		// Reloading GET / with the pre-existing session cookie must recognize standard mode and hit 0 extra metrics RPCs.
		ctrl.mu.Lock()
		probesBeforeProxy := ctrl.metricsProbeHits
		ctrl.mu.Unlock()

		proxyReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/", nil)
		proxyReq.AddCookie(browserCookie)
		proxyResp, err := rawClient.Do(proxyReq)
		if err != nil {
			t.Fatalf("GET /: %v", err)
		}
		_, _ = io.ReadAll(proxyResp.Body)
		_ = proxyResp.Body.Close()
		if proxyResp.StatusCode != http.StatusOK {
			t.Fatalf("GET / status=%d", proxyResp.StatusCode)
		}

		ctrl.mu.Lock()
		probesAfterProxy := ctrl.metricsProbeHits
		ctrl.mu.Unlock()
		if probesAfterProxy != probesBeforeProxy {
			t.Fatalf("expected steady-state GET / to hit cached TopBarHeight>0 metrics (0 RPCs), got %d -> %d", probesBeforeProxy, probesAfterProxy)
		}
		if inst, ok := pool.Get(wsID.WorkspaceKey); !ok || inst.UIMode() != store.UIModeStandard {
			t.Fatalf("expected workspace targetUIMode to stay standard after GET / with legacy cookie, got %v", inst)
		}
	})

	// =========================================================================
	// Scenario 2: singleTabMode:true + immersive+app -> standard + POST /api/v1/open
	// =========================================================================
	t.Run("Scenario2_SingleTabMode_ImmersiveApp_To_Standard_And_Open", func(t *testing.T) {
		keyView, keyPlain, err := st.CreateAPIKey(store.CreateKeyInput{
			Name:      "SingleTabStd",
			Namespace: "ns-single-std",
			Scopes:    store.AllScopes,
		}, "127.0.0.1")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		tr := true
		imm := store.UIModeImmersive
		if _, _, err := st.UpdateAppPolicy("ns-single-std", store.AppPolicy{
			DefaultUIMode: &imm,
			SingleTabMode: &tr,
		}, "test", "127.0.0.1"); err != nil {
			t.Fatalf("UpdateAppPolicy: %v", err)
		}

		wsID, _ := store.DeriveWorkspaceIdentity("ns-single-std", "u1")
		ctrl := getCDP(wsID.ContainerName, true)
		oldURL := testWebURL("example.com", "/old-path")
		newURL := testWebURL("example.org", "/dashboard")
		ctrl.resetWithAppWindows(oldURL, 1)

		if _, err := srv.ensureWorkspaceAwake(context.Background(), wsID, "", "", ""); err != nil {
			t.Fatalf("ensureWorkspaceAwake: %v", err)
		}
		if !ctrl.IsSingleTabGuardActive() {
			t.Fatal("expected SingleTabGuard active")
		}

		// Hot-switch defaultUiMode -> standard while keeping singleTabMode=true.
		resp, body := doJSON(http.MethodPut, "/admin/api/keys/"+keyView.ID+"/policy", adminCookie, csrf, map[string]any{
			"defaultUiMode": "standard",
			"singleTabMode": true,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT policy status=%d body=%s", resp.StatusCode, string(body))
		}

		liveAfterSwitch := ctrl.assertOnlyStandardWindows(t)
		if len(liveAfterSwitch) != 1 || liveAfterSwitch[0].URL != oldURL {
			t.Fatalf("expected single regular window preserving URL, got %+v", liveAfterSwitch)
		}
		if ctrl.SingleTabPrimaryTarget() != liveAfterSwitch[0].ID {
			t.Fatalf("expected SingleTabPrimaryTarget=%s, got %s", liveAfterSwitch[0].ID, ctrl.SingleTabPrimaryTarget())
		}

		// Now call POST /api/v1/open -> must navigate in-place inside the restored regular window!
		openResp, openBody := doJSON(http.MethodPost, "/api/v1/open", nil, map[string]string{
			"Authorization": "Bearer " + keyPlain,
		}, map[string]any{
			"userId": "u1",
			"url":    newURL,
		})
		if openResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/v1/open status=%d body=%s", openResp.StatusCode, string(openBody))
		}
		liveAfterOpen := ctrl.assertOnlyStandardWindows(t)
		if len(liveAfterOpen) != 1 || liveAfterOpen[0].URL != newURL {
			t.Fatalf("expected single regular window navigated to new URL, got %+v", liveAfterOpen)
		}
		if liveAfterOpen[0].ID != liveAfterSwitch[0].ID {
			t.Fatalf("expected in-place navigation in restored regular tab %s, got %s", liveAfterSwitch[0].ID, liveAfterOpen[0].ID)
		}
	})

	// =========================================================================
	// Scenario 3: immersive + fullscreen -> standard exits fullscreen in place
	// =========================================================================
	t.Run("Scenario3_ImmersiveFullscreen_To_Standard", func(t *testing.T) {
		keyView, _, err := st.CreateAPIKey(store.CreateKeyInput{
			Name:      "FullscreenStd",
			Namespace: "ns-fs-std",
			Scopes:    store.AllScopes,
		}, "127.0.0.1")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		imm := store.UIModeImmersive
		fsMethod := store.ImmersiveMethodFullscreen
		if _, _, err := st.UpdateAppPolicy("ns-fs-std", store.AppPolicy{
			DefaultUIMode:   &imm,
			ImmersiveMethod: &fsMethod,
		}, "test", "127.0.0.1"); err != nil {
			t.Fatalf("UpdateAppPolicy: %v", err)
		}

		wsID, _ := store.DeriveWorkspaceIdentity("ns-fs-std", "u1")
		ctrl := getCDP(wsID.ContainerName, true)
		fsURL := testWebURL("example.net", "/feed")
		ctrl.seedFullscreenRegularWindow("fs_tab_1", fsURL)

		if _, err := srv.ensureWorkspaceAwake(context.Background(), wsID, "", "", ""); err != nil {
			t.Fatalf("ensureWorkspaceAwake: %v", err)
		}

		resp, body := doJSON(http.MethodPut, "/admin/api/keys/"+keyView.ID+"/policy", adminCookie, csrf, map[string]any{
			"defaultUiMode":   "standard",
			"immersiveMethod": "fullscreen",
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT policy status=%d body=%s", resp.StatusCode, string(body))
		}

		live := ctrl.assertOnlyStandardWindows(t)
		if len(live) != 1 || live[0].ID != "fs_tab_1" || live[0].URL != fsURL {
			t.Fatalf("expected existing fullscreen tab fs_tab_1 restored to maximized regular window, got %+v", live)
		}
	})

	// =========================================================================
	// Scenario 4: immersive + kiosk -> standard recreates container without --kiosk
	// =========================================================================
	t.Run("Scenario4_ImmersiveKiosk_To_Standard_RecreatesContainer", func(t *testing.T) {
		keyView, _, err := st.CreateAPIKey(store.CreateKeyInput{
			Name:      "KioskStd",
			Namespace: "ns-kiosk-std",
			Scopes:    store.AllScopes,
		}, "127.0.0.1")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		imm := store.UIModeImmersive
		kioskMethod := store.ImmersiveMethodKiosk
		if _, _, err := st.UpdateAppPolicy("ns-kiosk-std", store.AppPolicy{
			DefaultUIMode:   &imm,
			ImmersiveMethod: &kioskMethod,
		}, "test", "127.0.0.1"); err != nil {
			t.Fatalf("UpdateAppPolicy: %v", err)
		}

		wsID, _ := store.DeriveWorkspaceIdentity("ns-kiosk-std", "u1")
		if _, err := srv.ensureWorkspaceAwake(context.Background(), wsID, "", "", ""); err != nil {
			t.Fatalf("ensureWorkspaceAwake: %v", err)
		}

		stBefore, err := memDocker.InspectContainer(context.Background(), wsID.ContainerName)
		if err != nil || stBefore.Labels[dockerctl.LabelKioskMode] != "true" {
			t.Fatalf("expected kiosk_mode=true before switch, got %+v err=%v", stBefore.Labels, err)
		}
		memDocker.mu.Lock()
		createsBefore := memDocker.createCount
		memDocker.mu.Unlock()

		resp, body := doJSON(http.MethodPut, "/admin/api/keys/"+keyView.ID+"/policy", adminCookie, csrf, map[string]any{
			"defaultUiMode":   "standard",
			"immersiveMethod": "kiosk",
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT policy status=%d body=%s", resp.StatusCode, string(body))
		}

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			stAfter, iErr := memDocker.InspectContainer(context.Background(), wsID.ContainerName)
			if iErr == nil && stAfter.Running && stAfter.Labels[dockerctl.LabelKioskMode] == "false" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}

		stAfter, err := memDocker.InspectContainer(context.Background(), wsID.ContainerName)
		if err != nil {
			t.Fatalf("InspectContainer after kiosk->standard: %v", err)
		}
		if stAfter.Labels[dockerctl.LabelKioskMode] != "false" {
			t.Fatalf("expected recreated container kiosk_mode=false, got %q", stAfter.Labels[dockerctl.LabelKioskMode])
		}
		hasKioskFalseEnv := false
		for _, kv := range stAfter.Env {
			if kv == "BROWSER_KIOSK=false" {
				hasKioskFalseEnv = true
				break
			}
		}
		if !hasKioskFalseEnv {
			t.Fatalf("expected BROWSER_KIOSK=false in recreated container env, got %v", stAfter.Env)
		}
		memDocker.mu.Lock()
		createsAfter := memDocker.createCount
		memDocker.mu.Unlock()
		if createsAfter <= createsBefore {
			t.Fatalf("expected container recreate count to increment: before=%d after=%d", createsBefore, createsAfter)
		}
	})

	// =========================================================================
	// Scenario 5: Cold start / gateway restart self-healing (empty appWindowTabIDs, TopBarHeight==0)
	// =========================================================================
	t.Run("Scenario5_ColdStart_EmptyAppWindowTabIDs_SelfHeal_OnProxyAndOpen", func(t *testing.T) {
		_, keyPlain, err := st.CreateAPIKey(store.CreateKeyInput{
			Name:      "ColdStartStd",
			Namespace: "ns-cold-std",
			Scopes:    store.AllScopes,
		}, "127.0.0.1")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		stdMode := store.UIModeStandard
		if _, _, err := st.UpdateAppPolicy("ns-cold-std", store.AppPolicy{
			DefaultUIMode: &stdMode,
		}, "test", "127.0.0.1"); err != nil {
			t.Fatalf("UpdateAppPolicy: %v", err)
		}

		// Subcase 5a: GET / heals leftover --app window even when appWindowTabIDs is completely empty!
		wsA, _ := store.DeriveWorkspaceIdentity("ns-cold-std", "cold-proxy")
		ctrlA := getCDP(wsA.ContainerName, true)
		if _, err := srv.ensureWorkspaceAwake(context.Background(), wsA, store.UIModeStandard, "", ""); err != nil {
			t.Fatalf("wake wsA: %v", err)
		}
		coldPageURL := testWebURL("example.com", "/cold-page")
		ctrlA.mu.Lock()
		ctrlA.tabs = nil
		ctrlA.perTabMetrics = make(map[string]cdp.ViewportChromeMetrics)
		ctrlA.isAppWindow = make(map[string]bool)
		ctrlA.mu.Unlock()
		ctrlA.seedAppWindow("orphan_cold_app_1", coldPageURL)
		if rtA, rErr := srv.resolveWorkspaceRuntime(wsA, store.UIModeStandard); rErr == nil && rtA.tabs != nil {
			rtA.tabs.mu.Lock()
			clear(rtA.tabs.appWindowTabIDs)
			clear(rtA.tabs.tabMetrics)
			rtA.tabs.hasCachedMetrics = false
			rtA.tabs.mu.Unlock()
		}

		cookieA := mintLaunchSessionCookie(keyPlain, "cold-proxy")
		reqA, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/", nil)
		reqA.AddCookie(cookieA)
		respA, err := rawClient.Do(reqA)
		if err != nil {
			t.Fatalf("GET /: %v", err)
		}
		_, _ = io.ReadAll(respA.Body)
		_ = respA.Body.Close()
		liveA := ctrlA.assertOnlyStandardWindows(t)
		if len(liveA) != 1 || liveA[0].URL != coldPageURL {
			t.Fatalf("expected GET / cold-start self-heal to migrate URL into regular window, got %+v", liveA)
		}

		// Subcase 5b: POST /api/v1/open pre-heals blank TopBarHeight==0 --app window so Navigate never reuses it!
		wsB, _ := store.DeriveWorkspaceIdentity("ns-cold-std", "cold-open")
		ctrlB := getCDP(wsB.ContainerName, true)
		if _, err := srv.ensureWorkspaceAwake(context.Background(), wsB, store.UIModeStandard, "", ""); err != nil {
			t.Fatalf("wake wsB: %v", err)
		}
		ctrlB.mu.Lock()
		ctrlB.tabs = nil
		ctrlB.perTabMetrics = make(map[string]cdp.ViewportChromeMetrics)
		ctrlB.isAppWindow = make(map[string]bool)
		ctrlB.mu.Unlock()
		ctrlB.seedAppWindow("orphan_cold_blank_app", "about:blank")
		if rtB, rErr := srv.resolveWorkspaceRuntime(wsB, store.UIModeStandard); rErr == nil && rtB.tabs != nil {
			rtB.tabs.mu.Lock()
			clear(rtB.tabs.appWindowTabIDs)
			clear(rtB.tabs.tabMetrics)
			rtB.tabs.hasCachedMetrics = false
			rtB.tabs.mu.Unlock()
		}

		recoveredURL := testWebURL("example.org", "/recovered")
		openResp, openBody := doJSON(http.MethodPost, "/api/v1/open", nil, map[string]string{
			"Authorization": "Bearer " + keyPlain,
		}, map[string]any{
			"userId": "cold-open",
			"url":    recoveredURL,
		})
		if openResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/v1/open status=%d body=%s", openResp.StatusCode, string(openBody))
		}
		liveB := ctrlB.assertOnlyStandardWindows(t)
		if len(liveB) != 1 || liveB[0].URL != recoveredURL {
			t.Fatalf("expected POST /api/v1/open to open URL in regular Chrome window, got %+v", liveB)
		}
	})

	// =========================================================================
	// Scenario 6: Global PUT /admin/api/settings defaultUiMode immersive -> standard
	// =========================================================================
	t.Run("Scenario6_GlobalSettings_DefaultUIMode_InheritingVsOverridden", func(t *testing.T) {
		_, _, err := st.CreateAPIKey(store.CreateKeyInput{
			Name:      "GlobalInheritKey",
			Namespace: "ns-global-inherit",
			Scopes:    store.AllScopes,
		}, "127.0.0.1")
		if err != nil {
			t.Fatalf("CreateAPIKey inherit: %v", err)
		}
		_, _, err = st.CreateAPIKey(store.CreateKeyInput{
			Name:      "LockedImmersiveKey",
			Namespace: "ns-locked-imm",
			Scopes:    store.AllScopes,
		}, "127.0.0.1")
		if err != nil {
			t.Fatalf("CreateAPIKey locked: %v", err)
		}
		imm := store.UIModeImmersive
		if _, _, err := st.UpdateAppPolicy("ns-locked-imm", store.AppPolicy{
			DefaultUIMode: &imm,
		}, "test", "127.0.0.1"); err != nil {
			t.Fatalf("UpdateAppPolicy locked: %v", err)
		}

		inheriting := st.NamespacesInheritingDefaultUIMode()
		hasStandalone, hasInherit, hasLocked := false, false, false
		for _, ns := range inheriting {
			switch ns {
			case store.StandaloneNamespace:
				hasStandalone = true
			case "ns-global-inherit":
				hasInherit = true
			case "ns-locked-imm":
				hasLocked = true
			}
		}
		if !hasStandalone || !hasInherit || hasLocked {
			t.Fatalf("NamespacesInheritingDefaultUIMode mismatch: list=%v", inheriting)
		}

		// Running inheriting workspace:
		wsInheritRun, _ := store.DeriveWorkspaceIdentity("ns-global-inherit", "running-u")
		ctrlInherit := getCDP(wsInheritRun.ContainerName, true)
		inheritURL := testWebURL("example.com", "/inherit-app")
		rtInherit, err := srv.ensureWorkspaceAwake(context.Background(), wsInheritRun, "", "", "")
		if err != nil {
			t.Fatalf("wake wsInheritRun: %v", err)
		}
		_ = rtInherit.tabs.ApplyImmersiveMethod(context.Background(), store.ImmersiveMethodApp)
		ctrlInherit.resetWithAppWindows(inheritURL, 1)

		// Sleeping persisted inheriting workspace (must update persisted UIMode without waking!):
		wsInheritSleep, _ := store.DeriveWorkspaceIdentity("ns-global-inherit", "sleeping-u")
		if _, err := st.EnsureWorkspace(wsInheritSleep, store.UIModeImmersive); err != nil {
			t.Fatalf("EnsureWorkspace sleeping: %v", err)
		}
		instSleep, err := pool.GetOrCreate(wsInheritSleep, store.UIModeImmersive)
		if err != nil {
			t.Fatalf("GetOrCreate sleeping: %v", err)
		}

		// Running explicitly-overridden immersive workspace (must NOT be touched!):
		wsLocked, _ := store.DeriveWorkspaceIdentity("ns-locked-imm", "locked-u")
		ctrlLocked := getCDP(wsLocked.ContainerName, true)
		lockedURL := testWebURL("example.org", "/locked-immersive")
		rtLocked, err := srv.ensureWorkspaceAwake(context.Background(), wsLocked, "", "", "")
		if err != nil {
			t.Fatalf("wake wsLocked: %v", err)
		}
		_ = rtLocked.tabs.ApplyImmersiveMethod(context.Background(), store.ImmersiveMethodApp)
		ctrlLocked.resetWithAppWindows(lockedURL, 1)

		// Switch global DefaultUIMode from "immersive" -> "standard".
		curSettings := st.GetSettings()
		curSettings.DefaultUIMode = store.UIModeStandard
		resp, body := doJSON(http.MethodPut, "/admin/api/settings", adminCookie, csrf, curSettings)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT /admin/api/settings status=%d body=%s", resp.StatusCode, string(body))
		}
		var setOut map[string]any
		_ = json.Unmarshal(body, &setOut)
		if setOut["defaultUiModeChanged"] != true {
			t.Fatalf("expected defaultUiModeChanged=true, got %v", setOut["defaultUiModeChanged"])
		}

		// Inheriting running workspace restored to regular Chrome window:
		liveInherit := ctrlInherit.assertOnlyStandardWindows(t)
		if len(liveInherit) != 1 || liveInherit[0].URL != inheritURL {
			t.Fatalf("expected inheriting workspace migrated to regular Chrome window, got %+v", liveInherit)
		}

		// Inheriting sleeping workspace updated in-place without waking container:
		if instSleep.Manager.State() != lifecycle.StateSleeping {
			t.Fatalf("expected sleeping workspace to stay SLEEPING, got %s", instSleep.Manager.State())
		}
		if instSleep.UIMode() != store.UIModeStandard {
			t.Fatalf("expected sleeping workspace targetUIMode=standard, got %s", instSleep.UIMode())
		}
		if recSleep, ok := st.GetWorkspace(wsInheritSleep.WorkspaceKey); !ok || recSleep.UIMode != store.UIModeStandard {
			t.Fatalf("expected sleeping WorkspaceRecord.UIMode=standard, got %+v", recSleep)
		}

		// Explicitly-overridden immersive workspace must remain untouched in immersive+app mode!
		if !ctrlLocked.isAppLinkActive() {
			t.Fatal("expected overridden immersive namespace to keep AppLinkIntercept enabled")
		}
		ctrlLocked.mu.Lock()
		lockedCreated := len(ctrlLocked.createdRegular)
		lockedTabCount := len(ctrlLocked.tabs)
		ctrlLocked.mu.Unlock()
		if lockedCreated != 0 || lockedTabCount != 2 {
			t.Fatalf("expected overridden immersive workspace untouched (0 regular created, 2 app tabs kept), got created=%d tabs=%d", lockedCreated, lockedTabCount)
		}
	})

	// =========================================================================
	// Scenario 7: Cold restart stale inst.UIMode()=="immersive" + AllowClientUIModeOverride:true
	// + namespace DefaultUIMode=="standard" -> same-origin embed GET / (without X-AnGe-Embed-Ui-Mode)
	// MUST honor live claims.UIMode ("standard"), sync inst.UIMode(), and trigger RestoreStandardWindows!
	// =========================================================================
	t.Run("Scenario7_ColdRestart_StaleImmersiveInst_EmbedPreservesLiveStandardUIMode", func(t *testing.T) {
		keyView, keyPlain, err := st.CreateAPIKey(store.CreateKeyInput{
			Name:      "EmbedColdStd",
			Namespace: "ns-embed-cold-std",
			Scopes:    store.AllScopes,
		}, "127.0.0.1")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}

		wsID, _ := store.DeriveWorkspaceIdentity("ns-embed-cold-std", "openbox-u1")
		ctrl := getCDP(wsID.ContainerName, true)
		staleAppURL := testWebURL("example.com", "/openbox-troubleshoot")

		// 1. Initially wake workspace in immersive mode (simulating pre-upgrade running container with 0px --app window).
		if _, err := srv.ensureWorkspaceAwake(context.Background(), wsID, store.UIModeImmersive, "", ""); err != nil {
			t.Fatalf("ensureWorkspaceAwake immersive: %v", err)
		}
		ctrl.mu.Lock()
		ctrl.tabs = nil
		ctrl.perTabMetrics = make(map[string]cdp.ViewportChromeMetrics)
		ctrl.isAppWindow = make(map[string]bool)
		ctrl.createdRegular = nil
		ctrl.closedTabs = nil
		ctrl.mu.Unlock()
		ctrl.seedAppWindow("stale_cold_embed_app_1", staleAppURL)

		// 2. Simulate gateway cold restart after admin policy already has AllowClientUIModeOverride=true & DefaultUIMode="standard",
		// while PoolManager.Reconcile initialized inst.targetUIMode="immersive" from legacy container labels / old WorkspaceRecord,
		// and in-memory tabRegistry lost appWindowTabIDs / cached metrics.
		allowOverride := true
		stdMode := store.UIModeStandard
		if _, _, err := st.UpdateAppPolicy("ns-embed-cold-std", store.AppPolicy{
			DefaultUIMode:             &stdMode,
			AllowClientUIModeOverride: &allowOverride,
		}, "test", "127.0.0.1"); err != nil {
			t.Fatalf("UpdateAppPolicy: %v", err)
		}
		if _, err := st.EnsureWorkspace(wsID, store.UIModeImmersive); err != nil {
			t.Fatalf("seed stale EnsureWorkspace immersive: %v", err)
		}
		inst, err := pool.GetOrCreate(wsID, store.UIModeImmersive)
		if err != nil {
			t.Fatalf("seed stale inst immersive: %v", err)
		}
		if inst.UIMode() != store.UIModeImmersive {
			t.Fatalf("precondition failed: expected stale inst.UIMode()=immersive, got %q", inst.UIMode())
		}
		if rtStale, rErr := srv.resolveWorkspaceRuntime(wsID, store.UIModeImmersive); rErr == nil && rtStale.tabs != nil {
			rtStale.tabs.mu.Lock()
			clear(rtStale.tabs.appWindowTabIDs)
			clear(rtStale.tabs.tabMetrics)
			rtStale.tabs.hasCachedMetrics = false
			rtStale.tabs.mu.Unlock()
		}

		// 3. Issue same-origin embed GET / with X-AnGe-Embed-* HMAC headers and NO X-AnGe-Embed-Ui-Mode header.
		nowTs := fmt.Sprintf("%d", time.Now().Unix())
		embedReq, err := http.NewRequest(http.MethodGet, gw.BaseURL+"/", nil)
		if err != nil {
			t.Fatalf("NewRequest embed GET /: %v", err)
		}
		embedReq.Header.Set("Accept", "text/html")
		embedReq.Header.Set("X-AnGe-Embed-Prefix", "/_chrome")
		embedReq.Header.Set("X-AnGe-Embed-Key-Id", keyView.ID)
		embedReq.Header.Set("X-AnGe-Embed-Ts", nowTs)
		embedReq.Header.Set("X-AnGe-Embed-User", "openbox-u1")
		embedReq.Header.Set("X-AnGe-Embed-Sig", signEmbedHeadersForTest(keyPlain, "/_chrome", nowTs, "openbox-u1"))

		embedResp, err := rawClient.Do(embedReq)
		if err != nil {
			t.Fatalf("embed GET /: %v", err)
		}
		_, _ = io.ReadAll(embedResp.Body)
		_ = embedResp.Body.Close()
		if embedResp.StatusCode != http.StatusOK {
			t.Fatalf("expected embed GET / 200 OK, got %d", embedResp.StatusCode)
		}

		// 4. Verify runtimeForSession preserved live "standard", synced inst.UIMode() & store record,
		// and handleProxy triggered RestoreStandardWindows to close the 0px --app window and restore Chrome top bar!
		embedClaims := &auth.SessionClaims{
			SID:          "embed:" + keyView.ID + ":" + wsID.WorkspaceKey,
			OperatorID:   wsID.UserID,
			WorkspaceKey: wsID.WorkspaceKey,
			Namespace:    wsID.Namespace,
			UserID:       wsID.UserID,
			UIMode:       store.UIModeStandard,
		}
		rtResolved, err := srv.runtimeForSession(embedClaims)
		if err != nil {
			t.Fatalf("runtimeForSession(embedClaims): %v", err)
		}
		if rtResolved.uiMode != store.UIModeStandard {
			t.Fatalf("expected runtimeForSession to preserve live embed uiMode=standard, got %q", rtResolved.uiMode)
		}
		if instAfter, ok := pool.Get(wsID.WorkspaceKey); !ok || instAfter.UIMode() != store.UIModeStandard {
			t.Fatalf("expected inst.UIMode() synced to standard, got %v", instAfter)
		}
		if recAfter, ok := st.GetWorkspace(wsID.WorkspaceKey); !ok || recAfter.UIMode != store.UIModeStandard {
			t.Fatalf("expected WorkspaceRecord.UIMode synced to standard, got %+v", recAfter)
		}
		liveTabs := ctrl.assertOnlyStandardWindows(t)
		if len(liveTabs) != 1 || liveTabs[0].URL != staleAppURL {
			t.Fatalf("expected leftover --app window closed and URL migrated to regular Chrome window, got %+v", liveTabs)
		}
	})
}
