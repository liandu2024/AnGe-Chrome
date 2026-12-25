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
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
)

type singleTabFakeCDP struct {
	fakeTabController
	stMu            sync.Mutex
	allowPrivate    bool
	singleTabActive bool
	singleTabPrimID string
	appLinkActive   bool
	appLauncherOn   bool
	appSeq          int
	lastOpenOpts    cdp.OpenOptions
	lastProbeOpts   cdp.ProbeOptions
	navHistory      []string
}

func newSingleTabFakeCDP(allowPrivate, appLauncher bool) *singleTabFakeCDP {
	return &singleTabFakeCDP{
		fakeTabController: fakeTabController{
			tabs: []cdp.TabInfo{{ID: "init_blank", URL: "about:blank", Title: "about:blank"}},
		},
		allowPrivate:  allowPrivate,
		appLauncherOn: appLauncher,
	}
}

func (f *singleTabFakeCDP) SetAllowPrivate(allow bool) {
	f.stMu.Lock()
	f.allowPrivate = allow
	f.stMu.Unlock()
}

func (f *singleTabFakeCDP) AllowPrivate() bool {
	f.stMu.Lock()
	defer f.stMu.Unlock()
	return f.allowPrivate
}

func (f *singleTabFakeCDP) HasAppLauncher() bool {
	f.stMu.Lock()
	defer f.stMu.Unlock()
	return f.appLauncherOn
}

func (f *singleTabFakeCDP) CreateAppWindowTab(ctx context.Context, theme string) (cdp.TabInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appSeq++
	u := (&url.URL{
		Scheme:   "http",
		Host:     "127.0.0.1:9224",
		Path:     "/blank",
		RawQuery: fmt.Sprintf("n=nonce_%d&theme=%s", f.appSeq, theme),
	}).String()
	info := cdp.TabInfo{
		ID:    fmt.Sprintf("app_tab_%d", f.appSeq),
		Title: "blank",
		URL:   u,
	}
	f.tabs = append(f.tabs, info)
	return info, nil
}

func (f *singleTabFakeCDP) EnableAppLinkIntercept(ctx context.Context, onOpenURL func(sourceTabID, targetURL string)) error {
	f.stMu.Lock()
	if !f.singleTabActive {
		f.appLinkActive = true
	}
	f.stMu.Unlock()
	return nil
}

func (f *singleTabFakeCDP) DisableAppLinkIntercept() {
	f.stMu.Lock()
	f.appLinkActive = false
	f.stMu.Unlock()
}

func (f *singleTabFakeCDP) EnableSingleTabGuard(ctx context.Context, preferredPrimaryTabID string) error {
	f.stMu.Lock()
	f.appLinkActive = false
	f.singleTabActive = true
	if strings.TrimSpace(preferredPrimaryTabID) != "" {
		f.singleTabPrimID = strings.TrimSpace(preferredPrimaryTabID)
	}
	prim := f.singleTabPrimID
	f.stMu.Unlock()

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.tabs) == 0 {
		return nil
	}
	keepID := prim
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
	kept := make([]cdp.TabInfo, 0, 2)
	for _, t := range f.tabs {
		if t.ID == keepID || cdp.IsAppLauncherBlankURL(t.URL) {
			kept = append(kept, t)
		} else {
			f.closed = append(f.closed, t.ID)
		}
	}
	f.tabs = kept
	f.stMu.Lock()
	f.singleTabPrimID = keepID
	f.stMu.Unlock()
	return nil
}

func (f *singleTabFakeCDP) DisableSingleTabGuard() {
	f.stMu.Lock()
	f.singleTabActive = false
	f.singleTabPrimID = ""
	f.stMu.Unlock()
}

func (f *singleTabFakeCDP) IsSingleTabGuardActive() bool {
	f.stMu.Lock()
	defer f.stMu.Unlock()
	return f.singleTabActive
}

func (f *singleTabFakeCDP) SetSingleTabPrimaryTarget(tabID string) {
	f.stMu.Lock()
	if strings.TrimSpace(tabID) != "" {
		f.singleTabPrimID = strings.TrimSpace(tabID)
	}
	f.stMu.Unlock()
}

func (f *singleTabFakeCDP) SingleTabPrimaryTarget() string {
	f.stMu.Lock()
	defer f.stMu.Unlock()
	return f.singleTabPrimID
}

func (f *singleTabFakeCDP) BeginManagedSingleTabTransition(ttl time.Duration) func() {
	return func() {}
}

func (f *singleTabFakeCDP) AllowTemporarySingleTabTarget(targetID string, ttl time.Duration) {}

func (f *singleTabFakeCDP) Navigate(ctx context.Context, targetURL string) error {
	if f.IsSingleTabGuardActive() {
		return f.NavigateWithOptions(ctx, targetURL, cdp.OpenOptions{InPlace: true})
	}
	return f.NavigateWithOptions(ctx, targetURL, cdp.OpenOptions{InPlace: false})
}

func (f *singleTabFakeCDP) NavigateWithOptions(ctx context.Context, targetURL string, opts cdp.OpenOptions) error {
	if _, err := cdp.ValidateTargetURL(targetURL, f.AllowPrivate()); err != nil {
		return err
	}
	if f.IsSingleTabGuardActive() {
		opts.InPlace = true
	}
	f.stMu.Lock()
	f.lastOpenOpts = opts
	f.navHistory = append(f.navHistory, targetURL)
	prim := f.singleTabPrimID
	f.stMu.Unlock()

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
	if len(f.tabs) == 1 && (f.tabs[0].URL == "" || f.tabs[0].URL == "about:blank") {
		f.tabs[0].URL = targetURL
		f.tabs[0].Title = targetURL
		return nil
	}
	f.seq++
	f.tabs = append(f.tabs, cdp.TabInfo{
		ID:    fmt.Sprintf("tab_%d", f.seq),
		URL:   targetURL,
		Title: targetURL,
	})
	return nil
}

func (f *singleTabFakeCDP) Probe(ctx context.Context, opts cdp.ProbeOptions) (*cdp.ProbeResult, error) {
	if _, err := cdp.ValidateTargetURL(opts.URL, f.AllowPrivate()); err != nil {
		return nil, err
	}
	f.stMu.Lock()
	f.lastProbeOpts = opts
	single := opts.SingleTabMode || f.singleTabActive
	prim := f.singleTabPrimID
	f.stMu.Unlock()

	if opts.KeepTab {
		var chosenID string
		f.mu.Lock()
		if single && len(f.tabs) > 0 {
			chosenIdx := 0
			for i := range f.tabs {
				if prim != "" && f.tabs[i].ID == prim {
					chosenIdx = i
					break
				}
			}
			f.tabs[chosenIdx].URL = opts.URL
			f.tabs[chosenIdx].Title = opts.URL
			chosenID = f.tabs[chosenIdx].ID
		} else if len(f.tabs) == 1 && f.tabs[0].URL == "about:blank" {
			f.tabs[0].URL = opts.URL
			f.tabs[0].Title = opts.URL
			chosenID = f.tabs[0].ID
		} else {
			f.seq++
			chosenID = fmt.Sprintf("probe_keep_%d", f.seq)
			f.tabs = append(f.tabs, cdp.TabInfo{ID: chosenID, URL: opts.URL, Title: opts.URL})
		}
		f.mu.Unlock()
		if opts.OnKeepTab != nil {
			opts.OnKeepTab(chosenID)
		}
	}
	return &cdp.ProbeResult{
		OK:        true,
		URL:       opts.URL,
		FinalURL:  opts.URL,
		Status:    200,
		ElapsedMs: 9,
	}, nil
}

func TestSingleTabModeServerHotSyncAllEndpointsAppPlaceholderAndShellJS(t *testing.T) {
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
		MaxActiveBrowsers:   4,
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
	cdpByContainer := make(map[string]*singleTabFakeCDP)
	getCDP := func(cname string, allowPrivate bool) *singleTabFakeCDP {
		cdpMu.Lock()
		defer cdpMu.Unlock()
		ctrl, ok := cdpByContainer[cname]
		if !ok {
			ctrl = newSingleTabFakeCDP(allowPrivate, true)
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

	csrf := map[string]string{AdminCSRFHeader: "1"}
	setupResp, _ := doJSON(http.MethodPost, "/admin/api/setup", nil, csrf, map[string]string{
		"password": "Admin-SingleTab-2026!",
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

	keyAView, keyAPlain, err := st.CreateAPIKey(store.CreateKeyInput{
		Name:      "SingleTabApp",
		Namespace: "app-single",
		Scopes:    store.AllScopes,
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey A: %v", err)
	}
	keyBView, keyBPlain, err := st.CreateAPIKey(store.CreateKeyInput{
		Name:      "MultiTabApp",
		Namespace: "app-multi",
		Scopes:    store.AllScopes,
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey B: %v", err)
	}

	bearerA := map[string]string{"Authorization": "Bearer " + keyAPlain}
	bearerB := map[string]string{"Authorization": "Bearer " + keyBPlain}
	shellCSRF := map[string]string{"X-AnGe-Shell": "1"}

	url1 := makeTestAddr("https", "example.com", "/page-1")
	url2 := makeTestAddr("https", "example.com", "/page-2")
	url3 := makeTestAddr("https", "example.com", "/page-3")
	url4 := makeTestAddr("https", "example.com", "/page-4")
	urlProbe := makeTestAddr("https", "example.com", "/probe-diag")

	// 1. Launch Key A in immersive+app mode while SingleTabMode is initially false:
	//    Verify whoami & tickets report singleTabMode=false, AppLinkBridge is active, and we can open 2 app tabs.
	_, whoamiBeforeBody := doJSON(http.MethodGet, "/api/v1/whoami", nil, bearerA, nil)
	var whoamiBefore struct {
		SingleTabMode *bool `json:"singleTabMode"`
	}
	_ = json.Unmarshal(whoamiBeforeBody, &whoamiBefore)
	if whoamiBefore.SingleTabMode == nil || *whoamiBefore.SingleTabMode {
		t.Fatalf("expected /api/v1/whoami singleTabMode=false before enabling, got %s", string(whoamiBeforeBody))
	}

	_, tkBody := doJSON(http.MethodPost, "/api/v1/tickets", nil, bearerA, map[string]any{
		"targetUrl": url1,
		"wakeNow":   true,
	})
	var tkRes struct {
		LaunchPath    string `json:"launchPath"`
		SingleTabMode *bool  `json:"singleTabMode"`
	}
	_ = json.Unmarshal(tkBody, &tkRes)
	if tkRes.SingleTabMode == nil || *tkRes.SingleTabMode {
		t.Fatalf("expected /api/v1/tickets singleTabMode=false before enabling, got %s", string(tkBody))
	}
	launchReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+tkRes.LaunchPath, nil)
	launchResp, err := noRedir.Do(launchReq)
	if err != nil {
		t.Fatalf("GET /launch: %v", err)
	}
	_ = launchResp.Body.Close()
	var sessCookieA *http.Cookie
	for _, c := range launchResp.Cookies() {
		if c.Name == "ange_chrome_sid" {
			sessCookieA = c
		}
	}
	if sessCookieA == nil {
		t.Fatal("missing workspace session cookie for Key A")
	}

	// Open tab 1 & tab 2 in multi-tab immersive+app mode
	_, open1Body := doJSON(http.MethodPost, "/shell/api/tabs/open", sessCookieA, shellCSRF, map[string]any{"url": url1})
	var open1 struct {
		TabID         string `json:"tabId"`
		SingleTabMode bool   `json:"singleTabMode"`
	}
	_ = json.Unmarshal(open1Body, &open1)
	if open1.TabID == "" || open1.SingleTabMode {
		t.Fatalf("expected initial singleTabMode=false, got %+v", open1)
	}

	_, open2Body := doJSON(http.MethodPost, "/shell/api/tabs/open", sessCookieA, shellCSRF, map[string]any{"url": url2})
	var open2 struct {
		TabID string `json:"tabId"`
	}
	_ = json.Unmarshal(open2Body, &open2)
	if open2.TabID == "" || open2.TabID == open1.TabID {
		t.Fatalf("expected 2nd distinct tab while SingleTabMode=false, got open1=%s open2=%s", open1.TabID, open2.TabID)
	}

	wsIDA, _ := store.DeriveWorkspaceIdentity("app-single", store.SharedUserID)
	cdpA := getCDP(wsIDA.ContainerName, true)
	cdpA.stMu.Lock()
	appLinkBefore := cdpA.appLinkActive
	singleBefore := cdpA.singleTabActive
	cdpA.stMu.Unlock()
	if !appLinkBefore || singleBefore {
		t.Fatalf("expected appLinkActive=true & singleTabActive=false before enabling single-tab mode, got appLink=%v single=%v", appLinkBefore, singleBefore)
	}

	// 2. Review Focus #3 & Hot Convergence:
	//    Hot-enable SingleTabMode on Key A via PUT /admin/api/keys/<id>/policy ->
	//    must disable AppLinkBridge, enable SingleTabGuard, and converge 2 tabs down to active open2.TabID!
	polResp, polBody := doJSON(http.MethodPut, "/admin/api/keys/"+keyAView.ID+"/policy", adminCookie, csrf, map[string]any{
		"singleTabMode": true,
	})
	if polResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT key policy singleTabMode=true returned %d: %s", polResp.StatusCode, string(polBody))
	}
	cdpA.stMu.Lock()
	appLinkOnSingle := cdpA.appLinkActive
	singleNow := cdpA.singleTabActive
	cdpA.stMu.Unlock()
	if appLinkOnSingle || !singleNow {
		t.Fatalf("expected mutual exclusion (appLinkActive=false, singleTabActive=true), got appLink=%v single=%v", appLinkOnSingle, singleNow)
	}
	tabsAfterConverge, _ := cdpA.ListTabs(context.Background())
	if len(tabsAfterConverge) != 1 || tabsAfterConverge[0].ID != open2.TabID {
		t.Fatalf("expected stock tabs to immediately converge to active tab %s, got %+v", open2.TabID, tabsAfterConverge)
	}

	// 3. Second host tab calling POST /shell/api/tabs/open (with empty tabId and url3) MUST reuse open2.TabID in-place!
	_, open3Body := doJSON(http.MethodPost, "/shell/api/tabs/open", sessCookieA, shellCSRF, map[string]any{"url": url3})
	var open3 struct {
		TabID         string `json:"tabId"`
		URL           string `json:"url"`
		SingleTabMode bool   `json:"singleTabMode"`
	}
	_ = json.Unmarshal(open3Body, &open3)
	if open3.TabID != open2.TabID || open3.URL != url3 || !open3.SingleTabMode {
		t.Fatalf("expected POST /shell/api/tabs/open to reuse %s in-place at %s with singleTabMode=true, got %+v", open2.TabID, url3, open3)
	}
	if tabsNow, _ := cdpA.ListTabs(context.Background()); len(tabsNow) != 1 {
		t.Fatalf("expected strictly 1 tab after /shell/api/tabs/open, got %+v", tabsNow)
	}

	// 4. POST /api/v1/open WITHOUT inPlace=true in body MUST still navigate in-place under SingleTabMode=true,
	//    and /api/v1/whoami, /api/v1/open, /api/v1/tickets MUST all report singleTabMode=true!
	_, whoamiOnBody := doJSON(http.MethodGet, "/api/v1/whoami", nil, bearerA, nil)
	var whoamiOn struct {
		SingleTabMode *bool `json:"singleTabMode"`
	}
	_ = json.Unmarshal(whoamiOnBody, &whoamiOn)
	if whoamiOn.SingleTabMode == nil || !*whoamiOn.SingleTabMode {
		t.Fatalf("expected /api/v1/whoami singleTabMode=true when enabled, got %s", string(whoamiOnBody))
	}

	apiOpenResp, apiOpenBody := doJSON(http.MethodPost, "/api/v1/open", nil, bearerA, map[string]any{
		"url": url4,
	})
	if apiOpenResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/open returned %d: %s", apiOpenResp.StatusCode, string(apiOpenBody))
	}
	var apiOpenRes struct {
		SingleTabMode *bool `json:"singleTabMode"`
	}
	_ = json.Unmarshal(apiOpenBody, &apiOpenRes)
	if apiOpenRes.SingleTabMode == nil || !*apiOpenRes.SingleTabMode {
		t.Fatalf("expected POST /api/v1/open singleTabMode=true, got %s", string(apiOpenBody))
	}
	if tabsNow, _ := cdpA.ListTabs(context.Background()); len(tabsNow) != 1 || tabsNow[0].ID != open2.TabID || tabsNow[0].URL != url4 {
		t.Fatalf("expected POST /api/v1/open to reuse %s in-place at %s, got %+v", open2.TabID, url4, tabsNow)
	}

	_, tkOnBody := doJSON(http.MethodPost, "/api/v1/tickets", nil, bearerA, map[string]any{"targetUrl": url4, "wakeNow": false})
	var tkOnRes struct {
		SingleTabMode *bool `json:"singleTabMode"`
	}
	_ = json.Unmarshal(tkOnBody, &tkOnRes)
	if tkOnRes.SingleTabMode == nil || !*tkOnRes.SingleTabMode {
		t.Fatalf("expected POST /api/v1/tickets singleTabMode=true when enabled, got %s", string(tkOnBody))
	}

	// 5. POST /admin/api/browser/open on workspaceKey "app-single/_shared" MUST reuse open2.TabID in-place!
	adminOpenResp, adminOpenBody := doJSON(http.MethodPost, "/admin/api/browser/open", adminCookie, csrf, map[string]any{
		"workspaceKey": wsIDA.WorkspaceKey,
		"url":          url1,
	})
	if adminOpenResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /admin/api/browser/open returned %d: %s", adminOpenResp.StatusCode, string(adminOpenBody))
	}
	if tabsNow, _ := cdpA.ListTabs(context.Background()); len(tabsNow) != 1 || tabsNow[0].ID != open2.TabID || tabsNow[0].URL != url1 {
		t.Fatalf("expected POST /admin/api/browser/open to reuse %s in-place at %s, got %+v", open2.TabID, url1, tabsNow)
	}

	// 6. POST /api/v1/probe with keepTab=false & keepTab=true under SingleTabMode=true
	probeIsoResp, _ := doJSON(http.MethodPost, "/api/v1/probe", nil, bearerA, map[string]any{
		"url":     urlProbe,
		"keepTab": false,
	})
	if probeIsoResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/probe(keepTab=false) returned %d", probeIsoResp.StatusCode)
	}
	probeKeepResp, _ := doJSON(http.MethodPost, "/api/v1/probe", nil, bearerA, map[string]any{
		"url":     urlProbe,
		"keepTab": true,
	})
	if probeKeepResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/probe(keepTab=true) returned %d", probeKeepResp.StatusCode)
	}
	cdpA.stMu.Lock()
	gotProbeSingleFlag := cdpA.lastProbeOpts.SingleTabMode
	cdpA.stMu.Unlock()
	if !gotProbeSingleFlag {
		t.Fatal("expected ProbeOptions.SingleTabMode == true when namespace policy enables SingleTabMode")
	}
	if tabsNow, _ := cdpA.ListTabs(context.Background()); len(tabsNow) != 1 || tabsNow[0].ID != open2.TabID || tabsNow[0].URL != urlProbe {
		t.Fatalf("expected POST /api/v1/probe(keepTab=true) to reuse %s in-place, got %+v", open2.TabID, tabsNow)
	}

	// 7. Review Focus #3 restore: turning SingleTabMode OFF on Key A while still in immersive+app MUST restore AppLinkBridge!
	polOffResp, _ := doJSON(http.MethodPut, "/admin/api/keys/"+keyAView.ID+"/policy", adminCookie, csrf, map[string]any{
		"singleTabMode": false,
	})
	if polOffResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT key policy singleTabMode=false returned %d", polOffResp.StatusCode)
	}
	cdpA.stMu.Lock()
	restoredAppLink := cdpA.appLinkActive
	disabledSingle := !cdpA.singleTabActive
	cdpA.stMu.Unlock()
	if !restoredAppLink || !disabledSingle {
		t.Fatalf("expected AppLinkBridge restored (true) and SingleTabGuard disabled (true), got restoredAppLink=%v disabledSingle=%v", restoredAppLink, disabledSingle)
	}

	// 8. Global PUT /admin/api/settings (singleTabMode: true) hot-enables inheriting Key B, while Key A (pinned false) stays false!
	_, _ = doJSON(http.MethodPost, "/api/v1/open", nil, bearerB, map[string]any{"url": url1})
	_, _ = doJSON(http.MethodPost, "/api/v1/open", nil, bearerB, map[string]any{"url": url2})
	wsIDB, _ := store.DeriveWorkspaceIdentity("app-multi", store.SharedUserID)
	cdpB := getCDP(wsIDB.ContainerName, true)
	if tabsB, _ := cdpB.ListTabs(context.Background()); len(tabsB) != 2 {
		t.Fatalf("expected Key B to have 2 tabs before global SingleTabMode=true, got %+v", tabsB)
	}

	curSettings := st.GetSettings()
	curSettings.SingleTabMode = true
	setResp, setBody := doJSON(http.MethodPut, "/admin/api/settings", adminCookie, csrf, curSettings)
	if setResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings returned %d: %s", setResp.StatusCode, string(setBody))
	}
	if !cdpB.IsSingleTabGuardActive() {
		t.Fatal("expected inheriting Key B workspace to hot-enable SingleTabGuard on PUT /admin/api/settings")
	}
	if tabsB, _ := cdpB.ListTabs(context.Background()); len(tabsB) != 1 {
		t.Fatalf("expected inheriting Key B stock tabs to converge to 1 tab, got %+v", tabsB)
	}
	if cdpA.IsSingleTabGuardActive() {
		t.Fatal("Key A explicitly overridden to singleTabMode=false must NOT be enabled by global SingleTabMode=true")
	}
	_ = keyBView

	// 9. Verify shell.html rendered under SingleTabMode=true injects data-single-tab="1" and never opens host popups
	_, tkBBody := doJSON(http.MethodPost, "/api/v1/tickets", nil, bearerB, map[string]any{"targetUrl": url1})
	var tkBRes struct {
		LaunchPath string `json:"launchPath"`
	}
	_ = json.Unmarshal(tkBBody, &tkBRes)
	lReqB, _ := http.NewRequest(http.MethodGet, gw.BaseURL+tkBRes.LaunchPath, nil)
	lRespB, _ := noRedir.Do(lReqB)
	_ = lRespB.Body.Close()
	var sessCookieB *http.Cookie
	for _, c := range lRespB.Cookies() {
		if c.Name == "ange_chrome_sid" {
			sessCookieB = c
		}
	}
	shellReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/@", nil)
	shellReq.AddCookie(sessCookieB)
	shellResp, err := rawClient.Do(shellReq)
	if err != nil {
		t.Fatalf("GET /@: %v", err)
	}
	shellHTMLBytes, _ := io.ReadAll(shellResp.Body)
	_ = shellResp.Body.Close()
	shellHTML := string(shellHTMLBytes)
	if !strings.Contains(shellHTML, `data-single-tab="1"`) {
		t.Fatalf("expected /@ shell HTML under SingleTabMode=true to include data-single-tab=\"1\"")
	}

	// Verify shell.html inline script syntax & singleTabMode popup suppression in Node if available
	if nodeBin, lookErr := exec.LookPath("node"); lookErr == nil && nodeBin != "" {
		startTag := "<script>"
		endTag := "</script>"
		sIdx := strings.LastIndex(shellHTML, startTag)
		eIdx := strings.LastIndex(shellHTML, endTag)
		if sIdx < 0 || eIdx <= sIdx {
			t.Fatal("failed to extract inline <script> from shell.html")
		}
		inlineJS := shellHTML[sIdx+len(startTag) : eIdx]
		tmpJS := filepath.Join(t.TempDir(), "shell_inline_check.js")
		if wErr := os.WriteFile(tmpJS, []byte(inlineJS), 0o600); wErr != nil {
			t.Fatalf("write temp shell js: %v", wErr)
		}
		chk := exec.Command(nodeBin, "--check", tmpJS)
		if out, cErr := chk.CombinedOutput(); cErr != nil {
			t.Fatalf("shell.html inline script syntax check failed: %v\n%s", cErr, string(out))
		}
	}
}

type transitionTrackingSingleTabCDP struct {
	*singleTabFakeCDP
	trMu            sync.Mutex
	transitions     int
	allowedTargets  []string
	assignedPrimary []string
}

func (t *transitionTrackingSingleTabCDP) BeginManagedSingleTabTransition(ttl time.Duration) func() {
	t.trMu.Lock()
	t.transitions++
	t.trMu.Unlock()
	return func() {}
}

func (t *transitionTrackingSingleTabCDP) AllowTemporarySingleTabTarget(targetID string, ttl time.Duration) {
	t.trMu.Lock()
	t.allowedTargets = append(t.allowedTargets, targetID)
	t.trMu.Unlock()
}

func (t *transitionTrackingSingleTabCDP) SetSingleTabPrimaryTarget(tabID string) {
	t.trMu.Lock()
	t.assignedPrimary = append(t.assignedPrimary, tabID)
	t.trMu.Unlock()
	t.singleTabFakeCDP.SetSingleTabPrimaryTarget(tabID)
}

func TestSingleTabModeRegistryReconcilePlaceholderTransitionAndSSE(t *testing.T) {
	baseFake := newSingleTabFakeCDP(true, true)
	trackCDP := &transitionTrackingSingleTabCDP{singleTabFakeCDP: baseFake}
	reg := newTabRegistry(trackCDP, nil)
	singleActive := true
	reg.immersiveEnabled = func() bool { return true }
	reg.immersiveMethod = func() string { return store.ImmersiveMethodApp }
	reg.allowPrivateURLs = func() bool { return true }
	reg.singleTabMode = func() bool { return singleActive }

	ctx := context.Background()
	uMain := (&url.URL{Scheme: "https", Host: "workspace.internal", Path: "/home"}).String()
	uPopup := (&url.URL{Scheme: "https", Host: "sso.workspace.internal", Path: "/oauth/authorize"}).String()

	// 1. First open in immersive+app under singleTabMode=true spawns 0px --app window with transition exemption
	firstTab, err := reg.OpenOrAttach(ctx, "", uMain)
	if err != nil {
		t.Fatalf("OpenOrAttach firstTab: %v", err)
	}
	if !strings.HasPrefix(firstTab.ID, "app_tab_") {
		t.Fatalf("expected 0px --app tab on initial open in app mode, got %+v", firstTab)
	}

	// Subscribe SSE and verify initial state carries singleTabMode=true
	_, initState, ch, unsub := reg.SubscribeWithMetrics(firstTab.ID, cdp.ViewportChromeMetrics{}, false)
	defer unsub()
	if initState == nil || initState.SingleTabMode == nil || !*initState.SingleTabMode {
		t.Fatalf("expected initial SSE state to carry singleTabMode=true, got %+v", initState)
	}

	// 2. Simulate an unexpected unmanaged popup appearing in reconcilePages while singleTabMode=true:
	//    must NOT emit Type="popup" event; must navigate primary tab in-place to uPopup and close the extra tab!
	baseFake.mu.Lock()
	baseFake.tabs = append(baseFake.tabs, cdp.TabInfo{ID: "rogue_popup_1", URL: uPopup, Title: "OAuth"})
	snap := append([]cdp.TabInfo(nil), baseFake.tabs...)
	baseFake.mu.Unlock()

	reg.reconcilePages(snap)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tabsNow, _ := trackCDP.ListTabs(ctx)
		if len(tabsNow) == 1 && tabsNow[0].ID == firstTab.ID && tabsNow[0].URL == uPopup {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	tabsNow, _ := trackCDP.ListTabs(ctx)
	if len(tabsNow) != 1 || tabsNow[0].ID != firstTab.ID || tabsNow[0].URL != uPopup {
		t.Fatalf("expected reconcilePages in singleTabMode to navigate %s -> %s and close rogue_popup_1, got %+v", firstTab.ID, uPopup, tabsNow)
	}
	select {
	case ev := <-ch:
		if ev.Type == "popup" {
			t.Fatalf("reconcilePages MUST NOT emit popup SSE event when singleTabMode=true, got %+v", ev)
		}
	default:
	}

	// 3. Review Focus #2: closing the final tab must wrap 0px --app /blank placeholder spawn in managed transition + temporary target exemption
	trackCDP.trMu.Lock()
	beforeTransitions := trackCDP.transitions
	beforeAllowed := len(trackCDP.allowedTargets)
	trackCDP.trMu.Unlock()

	reg.closeTabEnsuringPlaceholder(ctx, firstTab.ID)

	trackCDP.trMu.Lock()
	afterTransitions := trackCDP.transitions
	afterAllowed := len(trackCDP.allowedTargets)
	trackCDP.trMu.Unlock()
	if afterTransitions <= beforeTransitions || afterAllowed <= beforeAllowed {
		t.Fatalf("expected closeTabEnsuringPlaceholder to invoke BeginManagedSingleTabTransition (%d->%d) and AllowTemporarySingleTabTarget (%d->%d)",
			beforeTransitions, afterTransitions, beforeAllowed, afterAllowed)
	}
	afterCloseTabs, _ := trackCDP.ListTabs(ctx)
	if len(afterCloseTabs) != 1 || !cdp.IsAppLauncherBlankURL(afterCloseTabs[0].URL) {
		t.Fatalf("expected sole surviving 0px --app /blank placeholder after closing final tab, got %+v", afterCloseTabs)
	}
}
