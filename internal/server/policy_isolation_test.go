package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
)

type policyAwareFakeCDP struct {
	fakeTabController
	allowMu      sync.Mutex
	allowPrivate bool
	lastProbeOpt cdp.ProbeOptions
}

func newPolicyAwareFakeCDP(allowPrivate bool) *policyAwareFakeCDP {
	return &policyAwareFakeCDP{
		fakeTabController: fakeTabController{
			tabs: []cdp.TabInfo{{ID: "blank_0", URL: "about:blank", Title: "about:blank"}},
		},
		allowPrivate: allowPrivate,
	}
}

func (p *policyAwareFakeCDP) SetAllowPrivate(allow bool) {
	p.allowMu.Lock()
	p.allowPrivate = allow
	p.allowMu.Unlock()
}

func (p *policyAwareFakeCDP) AllowPrivate() bool {
	p.allowMu.Lock()
	defer p.allowMu.Unlock()
	return p.allowPrivate
}

func (p *policyAwareFakeCDP) Navigate(ctx context.Context, targetURL string) error {
	if _, err := cdp.ValidateTargetURL(targetURL, p.AllowPrivate()); err != nil {
		return err
	}
	return nil
}

func (p *policyAwareFakeCDP) Probe(ctx context.Context, opts cdp.ProbeOptions) (*cdp.ProbeResult, error) {
	if _, err := cdp.ValidateTargetURL(opts.URL, p.AllowPrivate()); err != nil {
		return nil, err
	}
	p.allowMu.Lock()
	p.lastProbeOpt = opts
	p.allowMu.Unlock()
	return &cdp.ProbeResult{
		OK:        true,
		Status:    200,
		FinalURL:  opts.URL,
		ElapsedMs: 12,
	}, nil
}

func boolPtr(v bool) *bool          { return &v }
func intPtr(v int) *int             { return &v }
func strPtr(v string) *string       { return &v }
func slicePtr(v []string) *[]string { return &v }

func makeTestAddr(scheme, host, path string) string {
	return scheme + ":" + "//" + host + path
}

func TestPerAPIKeyNamespaceRuntimePoliciesIsolationAndHotReload(t *testing.T) {
	hostDataRoot := t.TempDir()
	gwDataDir := filepath.Join(hostDataRoot, "gateway")
	policyDir := filepath.Join(hostDataRoot, "chrome-policy")
	if err := os.MkdirAll(gwDataDir, 0o700); err != nil {
		t.Fatalf("MkdirAll gwDataDir: %v", err)
	}
	if err := os.MkdirAll(policyDir, 0o755); err != nil {
		t.Fatalf("MkdirAll policyDir: %v", err)
	}

	// Upstream returns real text/html so proxy.Handler injects HTMLHeadSnippet (<head> Selkies script).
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
			targetAddr := addr
			srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = fmt.Fprintf(w, "<!doctype html><html><head><title>Selkies</title></head><body><div id=\"root\">sidebar</div>CONTAINER=%s PATH=%s</body></html>", targetAddr, r.URL.Path)
			}))
			upstreams[addr] = srv
		}
		upMu.Unlock()
		return srv.Listener.DialContext(ctx, network, srv.HostPort)
	}

	cfg := &config.Config{
		Listen:              ":0",
		DataDir:             gwDataDir,
		HostDataDir:         hostDataRoot,
		ChromePolicyDir:     policyDir,
		HostPolicyDir:       policyDir,
		GatewayContainer:    "ange-chrome-gateway",
		Driver:              config.DriverSelkies,
		PoolEnabled:         true,
		PoolNetwork:         "ange-chrome-net",
		MaxActiveBrowsers:   6,
		DefaultUIMode:       config.UIModeStandard,
		CDPProxyPort:        9223,
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     120 * time.Second,
		StopTimeout:         20 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          12 * time.Hour,
		KeepAliveMaxMin:     240,
		AllowPrivateURLs:    false,
		AllowedProbeProxies: []string{"127.0.0.1:1080"},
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
	// Pin global baseline HideSelkiesSidebar=false alongside DefaultUIMode=standard so Key A's false->true->reset override check tests full transitions.
	initBase := st.GetSettings()
	initBase.HideSelkiesSidebar = false
	if _, err := st.UpdateSettings(initBase, "127.0.0.1"); err != nil {
		t.Fatalf("UpdateSettings(initBase): %v", err)
	}

	memDocker := newMemPoolDocker(hostDataRoot)

	var cdpMu sync.Mutex
	cdpByContainer := make(map[string]*policyAwareFakeCDP)
	getCDP := func(cname string, allowPrivate bool) *policyAwareFakeCDP {
		cdpMu.Lock()
		defer cdpMu.Unlock()
		ctrl, ok := cdpByContainer[cname]
		if !ok {
			ctrl = newPolicyAwareFakeCDP(allowPrivate)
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
	publicTarget := makeTestAddr("https", "example.com", "/app")
	lanTarget := makeTestAddr("http", "192.168.10.25:8080", "/dashboard")
	lanProbeTarget := makeTestAddr("http", "10.0.0.42:9000", "/health")
	metadataTarget := makeTestAddr("http", "169.254.169.254", "/latest/meta-data/")
	proxyGlobal := makeTestAddr("http", "127.0.0.1:1080", "")
	proxyCustomB := makeTestAddr("http", "127.0.0.1:7890", "")

	// 1. Initialize Admin Password
	setupResp, _ := doJSON(http.MethodPost, "/admin/api/setup", nil, csrf, map[string]string{
		"password": "Policy-Isolation-Admin-2026!",
	})
	if setupResp.StatusCode != http.StatusOK {
		t.Fatalf("setup failed: %d", setupResp.StatusCode)
	}
	var adminCookie *http.Cookie
	for _, c := range setupResp.Cookies() {
		if c.Name == auth.AdminCookieName {
			adminCookie = c
		}
	}
	if adminCookie == nil {
		t.Fatal("missing admin cookie")
	}

	// Startup must already write standalone/ange-chrome.json with mode 0644
	standalonePolicyFile := filepath.Join(policyDir, store.PolicyDirName(store.StandaloneNamespace), ChromeManagedPolicyFilename)
	if fi, err := os.Stat(standalonePolicyFile); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("expected standalone policy file with 0644, err=%v mode=%v", err, fi)
	}

	// 2. Create Key A ("ange-panel"), Key B ("open-box"), and Key C (empty namespace -> "key_<id>")
	createKey := func(name, ns string) (store.APIKeyView, string) {
		t.Helper()
		resp, body := doJSON(http.MethodPost, "/admin/api/keys", adminCookie, csrf, map[string]any{
			"name":      name,
			"namespace": ns,
			"scopes":    store.AllScopes,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create key %s failed: %d %s", name, resp.StatusCode, body)
		}
		var out struct {
			Item store.APIKeyView `json:"item"`
			Key  string           `json:"key"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("unmarshal key %s: %v", name, err)
		}
		return out.Item, out.Key
	}

	keyAView, keyAToken := createKey("AnGe-Panel Key", "ange-panel")
	keyBView, keyBToken := createKey("Open-Box Key", "open-box")
	keyCView, _ := createKey("Inherit Key", "")

	// Verify auth & CSRF enforcement on /admin/api/keys/{id}/policy
	unauthResp, _ := doJSON(http.MethodGet, "/admin/api/keys/"+keyAView.ID+"/policy", nil, map[string]string{
		"Authorization": "Bearer " + keyAToken,
	}, nil)
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("Bearer API key must be rejected on /admin/api/keys/{id}/policy, got %d", unauthResp.StatusCode)
	}
	noCSRFResp, _ := doJSON(http.MethodPut, "/admin/api/keys/"+keyAView.ID+"/policy", adminCookie, nil, map[string]any{})
	if noCSRFResp.StatusCode != http.StatusForbidden {
		t.Fatalf("PUT without X-AnGe-Admin CSRF header must return 403, got %d", noCSRFResp.StatusCode)
	}

	// Verify initial GET /admin/api/keys/{id}/policy inherits global baseline
	getInitResp, getInitBytes := doJSON(http.MethodGet, "/admin/api/keys/"+keyAView.ID+"/policy", adminCookie, nil, nil)
	if getInitResp.StatusCode != http.StatusOK {
		t.Fatalf("GET keyA policy failed: %d %s", getInitResp.StatusCode, getInitBytes)
	}
	var getInitPayload struct {
		KeyID           string                   `json:"keyId"`
		Namespace       string                   `json:"namespace"`
		IsKeyScoped     bool                     `json:"isKeyScoped"`
		HasCustomPolicy bool                     `json:"hasCustomPolicy"`
		Effective       store.EffectiveAppPolicy `json:"effective"`
		GlobalDefault   store.EffectiveAppPolicy `json:"globalDefault"`
	}
	if err := json.Unmarshal(getInitBytes, &getInitPayload); err != nil {
		t.Fatalf("unmarshal init policy: %v", err)
	}
	if getInitPayload.Namespace != "ange-panel" || getInitPayload.IsKeyScoped || getInitPayload.HasCustomPolicy {
		t.Fatalf("unexpected initial Key A policy view: %+v", getInitPayload)
	}

	// 3. Configure diverging 6 policies on Key A vs Key B:
	polA := store.AppPolicy{
		ChromeSync: &store.ChromeSyncSettings{
			Configured:  true,
			AllowSignin: false,
			SyncEnabled: false,
		},
		DefaultUIMode:             strPtr(store.UIModeImmersive),
		AllowClientUIModeOverride: boolPtr(false),
		HideSelkiesSidebar:        boolPtr(true),
		AllowPrivateURLs:          boolPtr(false),
		AllowedProbeProxies:       slicePtr([]string{}),
		IdleTimeoutMin:            intPtr(5),
		KeepAliveMaxMin:           intPtr(30),
	}
	putAResp, putABytes := doJSON(http.MethodPut, "/admin/api/keys/"+keyAView.ID+"/policy", adminCookie, csrf, polA)
	if putAResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT Key A policy failed: %d %s", putAResp.StatusCode, putABytes)
	}
	var putAOut struct {
		OK              bool                     `json:"ok"`
		HasCustomPolicy bool                     `json:"hasCustomPolicy"`
		PolicySummary   []string                 `json:"policySummary"`
		Effective       store.EffectiveAppPolicy `json:"effective"`
		SidebarChanged  bool                     `json:"sidebarChanged"`
	}
	_ = json.Unmarshal(putABytes, &putAOut)
	if !putAOut.OK || !putAOut.HasCustomPolicy || !putAOut.SidebarChanged || len(putAOut.PolicySummary) < 6 {
		t.Fatalf("unexpected PUT Key A result: %+v", putAOut)
	}

	polB := store.AppPolicy{
		ChromeSync: &store.ChromeSyncSettings{
			Configured:      true,
			AllowSignin:     true,
			SyncEnabled:     true,
			SyncExtensions:  false,
			SyncBookmarks:   true,
			SyncPasswords:   true,
			SyncHistory:     true,
			SyncTabs:        true,
			SyncAutofill:    true,
			SyncPreferences: true,
		},
		DefaultUIMode:             strPtr(store.UIModeStandard),
		AllowClientUIModeOverride: boolPtr(true),
		HideSelkiesSidebar:        boolPtr(false),
		AllowPrivateURLs:          boolPtr(true),
		AllowedProbeProxies:       slicePtr([]string{"127.0.0.1:7890"}),
		IdleTimeoutMin:            intPtr(30),
		KeepAliveMaxMin:           intPtr(120),
	}
	putBResp, putBBytes := doJSON(http.MethodPut, "/admin/api/keys/"+keyBView.ID+"/policy", adminCookie, csrf, polB)
	if putBResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT Key B policy failed: %d %s", putBResp.StatusCode, putBBytes)
	}

	// Verify GET /admin/api/keys exposes hasCustomPolicy & policySummary for A and B, while C still inherits global
	listKeysResp, listKeysBytes := doJSON(http.MethodGet, "/admin/api/keys", adminCookie, nil, nil)
	if listKeysResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/api/keys failed: %d", listKeysResp.StatusCode)
	}
	var listKeysOut struct {
		Keys []store.APIKeyView `json:"keys"`
	}
	_ = json.Unmarshal(listKeysBytes, &listKeysOut)
	byID := make(map[string]store.APIKeyView, len(listKeysOut.Keys))
	for _, k := range listKeysOut.Keys {
		byID[k.ID] = k
	}
	if !byID[keyAView.ID].HasCustomPolicy || !byID[keyBView.ID].HasCustomPolicy || byID[keyCView.ID].HasCustomPolicy {
		t.Fatalf("unexpected HasCustomPolicy flags: A=%v B=%v C=%v",
			byID[keyAView.ID].HasCustomPolicy, byID[keyBView.ID].HasCustomPolicy, byID[keyCView.ID].HasCustomPolicy)
	}

	// 4. Verify Chrome Managed Policy JSON files for Key A, Key B, Key C, and standalone
	readManagedJSON := func(ns string) map[string]any {
		t.Helper()
		fp := filepath.Join(policyDir, store.PolicyDirName(ns), ChromeManagedPolicyFilename)
		fi, err := os.Stat(fp)
		if err != nil {
			t.Fatalf("stat policy file for %s (%s): %v", ns, fp, err)
		}
		if fi.Mode().Perm() != 0o644 {
			t.Fatalf("expected policy file %s mode 0644, got %o", fp, fi.Mode().Perm())
		}
		raw, err := os.ReadFile(fp)
		if err != nil {
			t.Fatalf("read policy file %s: %v", fp, err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal policy file %s: %v", fp, err)
		}
		return m
	}

	jsonA := readManagedJSON("ange-panel")
	if jsonA["BrowserSignin"] != float64(0) || jsonA["SyncDisabled"] != true {
		t.Fatalf("Key A ange-chrome.json expected BrowserSignin=0 & SyncDisabled=true, got %+v", jsonA)
	}
	jsonB := readManagedJSON("open-box")
	if jsonB["BrowserSignin"] != float64(1) || jsonB["SyncDisabled"] != false {
		t.Fatalf("Key B ange-chrome.json expected BrowserSignin=1 & SyncDisabled=false, got %+v", jsonB)
	}
	disabledTypesB, _ := jsonB["SyncTypesListDisabled"].([]any)
	if len(disabledTypesB) != 2 || disabledTypesB[0] != "extensions" || disabledTypesB[1] != "apps" {
		t.Fatalf("Key B SyncTypesListDisabled expected [extensions apps], got %+v", jsonB["SyncTypesListDisabled"])
	}

	// Modify global ChromeSync (enable signin, disable sync) via PUT /admin/api/settings:
	// standalone and inheriting Key C must update, while Key A and Key B's custom ange-chrome.json MUST NOT be overwritten!
	globalSet := st.GetSettings()
	globalSet.ChromeSync = store.ChromeSyncSettings{
		Configured:  true,
		AllowSignin: true,
		SyncEnabled: false,
	}
	putGlobalResp, putGlobalBytes := doJSON(http.MethodPut, "/admin/api/settings", adminCookie, csrf, globalSet)
	if putGlobalResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings failed: %d %s", putGlobalResp.StatusCode, putGlobalBytes)
	}
	jsonStandalone := readManagedJSON(store.StandaloneNamespace)
	jsonC := readManagedJSON(keyCView.EffectiveNamespace)
	if jsonStandalone["BrowserSignin"] != float64(1) || jsonStandalone["SyncDisabled"] != true {
		t.Fatalf("standalone ange-chrome.json did not refresh from global settings: %+v", jsonStandalone)
	}
	if jsonC["BrowserSignin"] != float64(1) || jsonC["SyncDisabled"] != true {
		t.Fatalf("inheriting Key C ange-chrome.json did not refresh from global settings: %+v", jsonC)
	}
	jsonAAfterGlobal := readManagedJSON("ange-panel")
	jsonBAfterGlobal := readManagedJSON("open-box")
	if jsonAAfterGlobal["BrowserSignin"] != float64(0) || jsonBAfterGlobal["SyncDisabled"] != false {
		t.Fatalf("global ChromeSync update overwrote custom namespace policy files! A=%+v B=%+v", jsonAAfterGlobal, jsonBAfterGlobal)
	}

	// 5. Verify Ticket Issuance: UIMode locking, Private URL isolation, Metadata hard-block, and KeepAliveMaxMin isolation
	authA := map[string]string{"Authorization": "Bearer " + keyAToken}
	authB := map[string]string{"Authorization": "Bearer " + keyBToken}

	privAResp, _ := doJSON(http.MethodPost, "/api/v1/tickets", nil, authA, map[string]any{
		"userId":    "u1",
		"targetUrl": lanTarget,
	})
	if privAResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("Key A (AllowPrivateURLs=false) must reject private LAN URL, got %d", privAResp.StatusCode)
	}
	metaBResp, _ := doJSON(http.MethodPost, "/api/v1/tickets", nil, authB, map[string]any{
		"userId":    "u1",
		"targetUrl": metadataTarget,
	})
	if metaBResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("cloud metadata 169.254.0.0/16 must ALWAYS be hard-blocked even when AllowPrivateURLs=true, got %d", metaBResp.StatusCode)
	}

	kaOverAResp, _ := doJSON(http.MethodPost, "/api/v1/tickets", nil, authA, map[string]any{
		"userId":       "u1",
		"targetUrl":    publicTarget,
		"keepAliveMin": 45,
	})
	if kaOverAResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("Key A keepAliveMin=45 must exceed KeepAliveMaxMin=30, got %d", kaOverAResp.StatusCode)
	}

	// Key A explicitly passes uiMode="standard", but AllowClientUIModeOverride=false locks it to "immersive"!
	tkAResp, tkABytes := doJSON(http.MethodPost, "/api/v1/tickets", nil, authA, map[string]any{
		"userId":       "u1",
		"uiMode":       "standard",
		"targetUrl":    publicTarget,
		"keepAliveMin": 20,
	})
	if tkAResp.StatusCode != http.StatusOK {
		t.Fatalf("Key A ticket failed: %d %s", tkAResp.StatusCode, tkABytes)
	}
	var tkA struct {
		LaunchPath string `json:"launchPath"`
		UIMode     string `json:"uiMode"`
	}
	_ = json.Unmarshal(tkABytes, &tkA)
	if tkA.UIMode != store.UIModeImmersive {
		t.Fatalf("Key A AllowClientUIModeOverride=false must lock uiMode to immersive, got %q", tkA.UIMode)
	}

	// Key B omits uiMode -> defaults to Key B's DefaultUIMode ("standard"), allows private LAN URL & keepAliveMin=90
	tkBResp, tkBBytes := doJSON(http.MethodPost, "/api/v1/tickets", nil, authB, map[string]any{
		"userId":       "u1",
		"targetUrl":    lanTarget,
		"keepAliveMin": 90,
	})
	if tkBResp.StatusCode != http.StatusOK {
		t.Fatalf("Key B private LAN ticket failed: %d %s", tkBResp.StatusCode, tkBBytes)
	}
	var tkB struct {
		LaunchPath string `json:"launchPath"`
		UIMode     string `json:"uiMode"`
	}
	_ = json.Unmarshal(tkBBytes, &tkB)
	if tkB.UIMode != store.UIModeStandard {
		t.Fatalf("Key B default uiMode expected standard, got %q", tkB.UIMode)
	}

	redeemTicket := func(launchPath string) (*http.Cookie, string) {
		t.Helper()
		resp, err := noRedir.Get(gw.BaseURL + launchPath)
		if err != nil {
			t.Fatalf("redeem %s: %v", launchPath, err)
		}
		_ = resp.Body.Close()
		var ck *http.Cookie
		for _, c := range resp.Cookies() {
			if c.Name == auth.CookieName {
				ck = c
			}
		}
		if ck == nil {
			t.Fatalf("missing session cookie on %s", launchPath)
		}
		return ck, resp.Header.Get("Location")
	}

	cookieA, locA := redeemTicket(tkA.LaunchPath)
	cookieB, locB := redeemTicket(tkB.LaunchPath)
	if !strings.Contains(locA, "%2F%40") && !strings.HasPrefix(locA, "/@") {
		t.Fatalf("expected locked immersive Key A launch redirect to target /@, got %q", locA)
	}
	if strings.HasPrefix(locB, "/@") || strings.Contains(locB, "%2F%40") {
		t.Fatalf("expected standard Key B launch redirect NOT to use /@, got %q", locB)
	}

	wsA, _ := store.DeriveWorkspaceIdentity("ange-panel", "u1")
	wsB, _ := store.DeriveWorkspaceIdentity("open-box", "u1")
	instA, _ := pool.Get(wsA.WorkspaceKey)
	instB, _ := pool.Get(wsB.WorkspaceKey)
	if err := instA.Manager.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake A: %v", err)
	}
	if err := instB.Manager.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake B: %v", err)
	}

	// Verify independent IdleTimeoutSec on /api/v1/status (Key A = 300s / 5m, Key B = 1800s / 30m)
	stAResp, stABytes := doJSON(http.MethodGet, "/api/v1/status?userId=u1", nil, authA, nil)
	stBResp, stBBytes := doJSON(http.MethodGet, "/api/v1/status?userId=u1", nil, authB, nil)
	if stAResp.StatusCode != http.StatusOK || !strings.Contains(string(stABytes), `"idleTimeoutSec":300`) {
		t.Fatalf("expected Key A idleTimeoutSec=300, got %s", stABytes)
	}
	if stBResp.StatusCode != http.StatusOK || !strings.Contains(string(stBBytes), `"idleTimeoutSec":1800`) {
		t.Fatalf("expected Key B idleTimeoutSec=1800, got %s", stBBytes)
	}

	// Verify POST /api/v1/keepalive enforces per-Key KeepAliveMaxMin
	kaAPIAResp, _ := doJSON(http.MethodPost, "/api/v1/keepalive", nil, authA, map[string]any{
		"userId":  "u1",
		"minutes": 35,
	})
	if kaAPIAResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("Key A /api/v1/keepalive minutes=35 must be rejected (max 30), got %d", kaAPIAResp.StatusCode)
	}
	kaAPIBResp, _ := doJSON(http.MethodPost, "/api/v1/keepalive", nil, authB, map[string]any{
		"userId":  "u1",
		"minutes": 100,
	})
	if kaAPIBResp.StatusCode != http.StatusOK {
		t.Fatalf("Key B /api/v1/keepalive minutes=100 must succeed (max 120), got %d", kaAPIBResp.StatusCode)
	}

	// 6. Verify Proxy HTML <head> Injection per-session Namespace (HideSelkiesSidebar)
	htmlAResp, htmlABytes := doJSON(http.MethodGet, "/_s/", cookieA, nil, nil)
	if htmlAResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /_s/ cookieA status=%d", htmlAResp.StatusCode)
	}
	htmlAStr := string(htmlABytes)
	if !strings.Contains(htmlAStr, `"hideSidebar":true`) ||
		!strings.Contains(htmlAStr, `"namespace":"ange-panel"`) ||
		!strings.Contains(htmlAStr, `ange-hide-sidebar`) {
		t.Fatalf("expected Session A HTML to inject hideSidebar=true for namespace ange-panel, got: %s", htmlAStr)
	}

	htmlBResp, htmlBBytes := doJSON(http.MethodGet, "/", cookieB, nil, nil)
	if htmlBResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / cookieB status=%d", htmlBResp.StatusCode)
	}
	htmlBStr := string(htmlBBytes)
	if !strings.Contains(htmlBStr, `"hideSidebar":false`) ||
		!strings.Contains(htmlBStr, `"namespace":"open-box"`) {
		t.Fatalf("expected Session B HTML to inject hideSidebar=false for namespace open-box, got: %s", htmlBStr)
	}

	// Verify /shell/api/tabs/open enforces per-namespace AllowPrivateURLs
	shellHeaders := map[string]string{ShellCSRFHeader: "1"}
	shellPrivA, _ := doJSON(http.MethodPost, "/shell/api/tabs/open", cookieA, shellHeaders, map[string]string{
		"url": lanTarget,
	})
	if shellPrivA.StatusCode != http.StatusBadRequest {
		t.Fatalf("Session A /shell/api/tabs/open must block private LAN URL, got %d", shellPrivA.StatusCode)
	}
	shellPrivB, _ := doJSON(http.MethodPost, "/shell/api/tabs/open", cookieB, shellHeaders, map[string]string{
		"url": lanTarget,
	})
	if shellPrivB.StatusCode != http.StatusOK {
		t.Fatalf("Session B /shell/api/tabs/open must allow private LAN URL, got %d", shellPrivB.StatusCode)
	}

	// 7. Verify POST /api/v1/probe enforces per-Key AllowPrivateURLs while allowing valid dynamic proxyServer without allowlist
	probeProxyAResp, probeProxyABytes := doJSON(http.MethodPost, "/api/v1/probe", nil, authA, map[string]any{
		"userId":      "u1",
		"url":         publicTarget,
		"proxyServer": proxyGlobal,
	})
	if probeProxyAResp.StatusCode != http.StatusOK {
		t.Fatalf("Key A probe with dynamic proxy must succeed without allowlist, got %d: %s", probeProxyAResp.StatusCode, probeProxyABytes)
	}

	probeOKBResp, probeOKBBytes := doJSON(http.MethodPost, "/api/v1/probe", nil, authB, map[string]any{
		"userId":      "u1",
		"url":         lanProbeTarget,
		"proxyServer": proxyCustomB,
	})
	if probeOKBResp.StatusCode != http.StatusOK {
		t.Fatalf("Key B probe with dynamic proxy & LAN URL failed: %d %s", probeOKBResp.StatusCode, probeOKBBytes)
	}
	probeGlobalBResp, probeGlobalBBytes := doJSON(http.MethodPost, "/api/v1/probe", nil, authB, map[string]any{
		"userId":      "u1",
		"url":         publicTarget,
		"proxyServer": proxyGlobal,
	})
	if probeGlobalBResp.StatusCode != http.StatusOK {
		t.Fatalf("Key B probe with any valid proxy must succeed without allowlist, got %d: %s", probeGlobalBResp.StatusCode, probeGlobalBBytes)
	}
	probeMetaBResp, _ := doJSON(http.MethodPost, "/api/v1/probe", nil, authB, map[string]any{
		"userId": "u1",
		"url":    metadataTarget,
	})
	if probeMetaBResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("Key B probe to 169.254.169.254 must return 400, got %d", probeMetaBResp.StatusCode)
	}

	// Admin /admin/api/probe allows any valid dynamic proxy without allowlist restriction
	adminProbeOK, _ := doJSON(http.MethodPost, "/admin/api/probe", adminCookie, csrf, map[string]any{
		"url":         publicTarget,
		"proxyServer": proxyGlobal,
	})
	if adminProbeOK.StatusCode != http.StatusOK {
		t.Fatalf("admin probe with proxy 127.0.0.1:1080 failed: %d", adminProbeOK.StatusCode)
	}
	adminProbeOther, _ := doJSON(http.MethodPost, "/admin/api/probe", adminCookie, csrf, map[string]any{
		"url":         publicTarget,
		"proxyServer": proxyCustomB,
	})
	if adminProbeOther.StatusCode != http.StatusOK {
		t.Fatalf("admin probe with other valid proxy must succeed without allowlist, got %d", adminProbeOther.StatusCode)
	}

	// 8. Live Hot-Update without Container Restart & Full Reset ({}) to Global Inheritance
	polA.IdleTimeoutMin = intPtr(0)
	hotAResp, _ := doJSON(http.MethodPut, "/admin/api/keys/"+keyAView.ID+"/policy", adminCookie, csrf, polA)
	if hotAResp.StatusCode != http.StatusOK {
		t.Fatalf("hot PUT Key A failed: %d", hotAResp.StatusCode)
	}
	_, stAHotBytes := doJSON(http.MethodGet, "/api/v1/status?userId=u1", nil, authA, nil)
	if !strings.Contains(string(stAHotBytes), `"idleTimeoutSec":0`) {
		t.Fatalf("expected live hot-updated Key A idleTimeoutSec=0, got %s", stAHotBytes)
	}
	_, stBUntouchedBytes := doJSON(http.MethodGet, "/api/v1/status?userId=u1", nil, authB, nil)
	if !strings.Contains(string(stBUntouchedBytes), `"idleTimeoutSec":1800`) {
		t.Fatalf("Key A policy update must not affect Key B idleTimeoutSec=1800, got %s", stBUntouchedBytes)
	}

	// Reset Key A policy with empty `{}` -> restores 100% inheritance from global settings!
	resetAResp, resetABytes := doJSON(http.MethodPut, "/admin/api/keys/"+keyAView.ID+"/policy", adminCookie, csrf, map[string]any{})
	if resetAResp.StatusCode != http.StatusOK {
		t.Fatalf("reset Key A policy failed: %d %s", resetAResp.StatusCode, resetABytes)
	}
	var resetAOut struct {
		HasCustomPolicy bool                     `json:"hasCustomPolicy"`
		PolicySummary   []string                 `json:"policySummary"`
		Effective       store.EffectiveAppPolicy `json:"effective"`
		SidebarChanged  bool                     `json:"sidebarChanged"`
	}
	_ = json.Unmarshal(resetABytes, &resetAOut)
	if resetAOut.HasCustomPolicy || len(resetAOut.PolicySummary) != 0 || !resetAOut.SidebarChanged {
		t.Fatalf("expected empty {} to clear Key A overrides & flag sidebarChanged=true, got %+v", resetAOut)
	}
	jsonAReset := readManagedJSON("ange-panel")
	if jsonAReset["BrowserSignin"] != float64(1) || jsonAReset["SyncDisabled"] != true {
		t.Fatalf("expected reset Key A ange-chrome.json to match global ChromeSync, got %+v", jsonAReset)
	}
	_, stAResetBytes := doJSON(http.MethodGet, "/api/v1/status?userId=u1", nil, authA, nil)
	if !strings.Contains(string(stAResetBytes), `"idleTimeoutSec":900`) {
		t.Fatalf("expected reset Key A idleTimeoutSec=900 (global 15m), got %s", stAResetBytes)
	}
}

func TestPerNamespaceImmersiveMethodOverrideAndLiveHotSwitchIsolation(t *testing.T) {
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
				_, _ = io.WriteString(w, `<!doctype html><html><head><title>Selkies</title><script src="/selkies-core.js"></script></head><body>ok</body></html>`)
			}))
			upstreams[addr] = srv
		}
		upMu.Unlock()
		return srv.Listener.DialContext(ctx, network, srv.HostPort)
	}

	cfg := &config.Config{
		Listen:            ":0",
		DataDir:           gwDataDir,
		HostDataDir:       hostDataRoot,
		ChromePolicyDir:   policyDir,
		HostPolicyDir:     policyDir,
		GatewayContainer:  "ange-chrome-gateway",
		Driver:            config.DriverSelkies,
		PoolEnabled:       true,
		PoolNetwork:       "ange-chrome-net",
		MaxActiveBrowsers: 6,
		DefaultUIMode:     config.UIModeImmersive,
		CDPProxyPort:      9223,
		IdleTimeout:       15 * time.Minute,
		DisconnectGrace:   120 * time.Second,
		StopTimeout:       20 * time.Second,
		WakingTimeout:     5 * time.Second,
		SessionTTL:        12 * time.Hour,
		KeepAliveMaxMin:   240,
		AllowPrivateURLs:  true,
		TrustProxy:        true,
		InsecureCookie:    true,
		BrowserTemplate:   config.DefaultBrowserTemplateConfig(),
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	memDocker := newMemPoolDocker(hostDataRoot)

	var cdpMu sync.Mutex
	cdpByContainer := make(map[string]*policyAwareFakeCDP)
	getCDP := func(cname string, allowPrivate bool) *policyAwareFakeCDP {
		cdpMu.Lock()
		defer cdpMu.Unlock()
		ctrl, ok := cdpByContainer[cname]
		if !ok {
			ctrl = newPolicyAwareFakeCDP(allowPrivate)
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
		"password": "Immersive-Method-Pool-2026!",
	})
	if setupResp.StatusCode != http.StatusOK {
		t.Fatalf("setup failed: %d", setupResp.StatusCode)
	}
	var adminCookie *http.Cookie
	for _, c := range setupResp.Cookies() {
		if c.Name == auth.AdminCookieName {
			adminCookie = c
		}
	}

	createKey := func(name, ns string) (store.APIKeyView, string) {
		t.Helper()
		resp, body := doJSON(http.MethodPost, "/admin/api/keys", adminCookie, csrf, map[string]any{
			"name":      name,
			"namespace": ns,
			"scopes":    store.AllScopes,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create key %s failed: %d %s", name, resp.StatusCode, body)
		}
		var out struct {
			Item store.APIKeyView `json:"item"`
			Key  string           `json:"key"`
		}
		_ = json.Unmarshal(body, &out)
		return out.Item, out.Key
	}

	_, keyInhToken := createKey("Inheriting Immersive App", "app-inh")
	keyCropView, keyCropToken := createKey("Crop Override App", "app-crop")
	_, keyStdToken := createKey("Standard App", "app-std")

	// Verify fresh store defaults to "app", then pin global baseline to "fullscreen" for fullscreen-vs-crop isolation assertions below.
	if got := st.GetSettings().ImmersiveMethod; got != store.ImmersiveMethodApp {
		t.Fatalf("expected fresh global ImmersiveMethod=app, got %q", got)
	}
	baseFS := st.GetSettings()
	baseFS.ImmersiveMethod = store.ImmersiveMethodFullscreen
	if _, err := st.UpdateSettings(baseFS, "127.0.0.1"); err != nil {
		t.Fatalf("UpdateSettings(fullscreen): %v", err)
	}

	// Set custom override immersiveMethod="crop" on app-crop
	putCropResp, putCropBytes := doJSON(http.MethodPut, "/admin/api/keys/"+keyCropView.ID+"/policy", adminCookie, csrf, store.AppPolicy{
		ImmersiveMethod: strPtr(store.ImmersiveMethodCrop),
	})
	if putCropResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT app-crop policy failed: %d %s", putCropResp.StatusCode, putCropBytes)
	}
	var putCropOut struct {
		PolicySummary          []string                 `json:"policySummary"`
		Override               store.AppPolicy          `json:"override"`
		Effective              store.EffectiveAppPolicy `json:"effective"`
		GlobalDefault          store.EffectiveAppPolicy `json:"globalDefault"`
		ImmersiveMethodChanged bool                     `json:"immersiveMethodChanged"`
	}
	_ = json.Unmarshal(putCropBytes, &putCropOut)
	if !putCropOut.ImmersiveMethodChanged ||
		putCropOut.Effective.ImmersiveMethod != store.ImmersiveMethodCrop ||
		putCropOut.GlobalDefault.ImmersiveMethod != store.ImmersiveMethodFullscreen ||
		len(putCropOut.PolicySummary) != 1 || putCropOut.PolicySummary[0] != "隐栏:裁切" {
		t.Fatalf("unexpected PUT app-crop policy output: %+v", putCropOut)
	}

	launchAndWake := func(token, ns, uiMode string) (*http.Cookie, store.WorkspaceIdentity, *policyAwareFakeCDP) {
		t.Helper()
		tkResp, tkBytes := doJSON(http.MethodPost, "/api/v1/tickets", nil, map[string]string{
			"Authorization": "Bearer " + token,
		}, map[string]any{
			"userId":    "u1",
			"uiMode":    uiMode,
			"targetUrl": makeTestAddr("https", "example.com", "/"+ns),
		})
		if tkResp.StatusCode != http.StatusOK {
			t.Fatalf("ticket %s failed: %d %s", ns, tkResp.StatusCode, tkBytes)
		}
		var tkOut struct {
			LaunchPath string `json:"launchPath"`
		}
		_ = json.Unmarshal(tkBytes, &tkOut)
		lResp, err := noRedir.Get(gw.BaseURL + tkOut.LaunchPath)
		if err != nil {
			t.Fatalf("launch %s: %v", ns, err)
		}
		_ = lResp.Body.Close()
		var ck *http.Cookie
		for _, c := range lResp.Cookies() {
			if c.Name == auth.CookieName {
				ck = c
			}
		}
		wsID, _ := store.DeriveWorkspaceIdentity(ns, "u1")
		inst, _ := pool.Get(wsID.WorkspaceKey)
		if err := inst.Manager.EnsureAwake(context.Background(), "", ""); err != nil {
			t.Fatalf("EnsureAwake %s: %v", ns, err)
		}
		return ck, wsID, getCDP(wsID.ContainerName, true)
	}

	cookieInh, wsInh, cdpInh := launchAndWake(keyInhToken, "app-inh", store.UIModeImmersive)
	cookieCrop, wsCrop, cdpCrop := launchAndWake(keyCropToken, "app-crop", store.UIModeImmersive)
	cookieStd, wsStd, cdpStd := launchAndWake(keyStdToken, "app-std", store.UIModeStandard)

	shellHeaders := map[string]string{ShellCSRFHeader: "1"}

	// Bind tabs for immersive workspaces app-inh (fullscreen) and app-crop (crop)
	openInhResp, openInhBytes := doJSON(http.MethodPost, "/shell/api/tabs/open", cookieInh, shellHeaders, map[string]string{
		"url": makeTestAddr("https", "example.com", "/app-inh"),
	})
	if openInhResp.StatusCode != http.StatusOK || !strings.Contains(string(openInhBytes), `"chromeTopBarPx":0`) {
		t.Fatalf("expected app-inh (fullscreen) chromeTopBarPx=0, code=%d body=%s", openInhResp.StatusCode, openInhBytes)
	}
	openCropResp, openCropBytes := doJSON(http.MethodPost, "/shell/api/tabs/open", cookieCrop, shellHeaders, map[string]string{
		"url": makeTestAddr("https", "example.com", "/app-crop"),
	})
	if openCropResp.StatusCode != http.StatusOK || !strings.Contains(string(openCropBytes), `"chromeTopBarPx":87`) {
		t.Fatalf("expected app-crop (crop) chromeTopBarPx=87, code=%d body=%s", openCropResp.StatusCode, openCropBytes)
	}

	// Wait briefly for app-crop's async EnsureNonFullscreenMaximized heal
	deadlineHeal := time.Now().Add(800 * time.Millisecond)
	for time.Now().Before(deadlineHeal) {
		cdpCrop.mu.Lock()
		n := len(cdpCrop.nonFullscreenHealCalls)
		cdpCrop.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	cdpInh.mu.Lock()
	inhFS := len(cdpInh.fullscreenCalls)
	inhHeal := len(cdpInh.nonFullscreenHealCalls)
	cdpInh.mu.Unlock()
	if inhFS != 1 || inhHeal != 0 {
		t.Fatalf("app-inh expected 1 EnsureWindowFullscreen(true) and 0 heal, got fs=%d heal=%d", inhFS, inhHeal)
	}

	cdpCrop.mu.Lock()
	cropFS := len(cdpCrop.fullscreenCalls)
	cropHeal := len(cdpCrop.nonFullscreenHealCalls)
	cdpCrop.mu.Unlock()
	if cropFS != 0 || cropHeal != 1 {
		t.Fatalf("app-crop expected 0 EnsureWindowFullscreen and 1 EnsureNonFullscreenMaximized, got fs=%d heal=%d", cropFS, cropHeal)
	}

	// Check /_s/ top-8px pointer guard isolation across app-inh (injected), app-crop (not injected), app-std (not injected)
	_, htmlInh := doJSON(http.MethodGet, "/_s/", cookieInh, nil, nil)
	_, htmlCrop := doJSON(http.MethodGet, "/_s/", cookieCrop, nil, nil)
	_, htmlStd := doJSON(http.MethodGet, "/", cookieStd, nil, nil)
	if !strings.Contains(string(htmlInh), "agBlockTopEdge") {
		t.Fatalf("expected app-inh (immersive+fullscreen) /_s/ to inject top-8px guard")
	}
	if strings.Contains(string(htmlCrop), "agBlockTopEdge") {
		t.Fatalf("app-crop (immersive+crop) /_s/ must NOT inject top-8px guard")
	}
	if strings.Contains(string(htmlStd), "agBlockTopEdge") || strings.Contains(string(htmlStd), "F11") {
		t.Fatalf("app-std (standard) / must NOT inject top-8px or F11 guard")
	}

	// Snapshot container creation count before hot-switching to ensure ZERO container recreations!
	createsBefore := memDocker.createCalls()

	// Step A: Update global settings ImmersiveMethod: fullscreen -> crop
	// Only app-inh (inheriting immersive) must hot-switch to maximized; app-crop (custom) and app-std (standard) untouched!
	gSet := st.GetSettings()
	gSet.ImmersiveMethod = store.ImmersiveMethodCrop
	putGlobalResp, putGlobalBytes := doJSON(http.MethodPut, "/admin/api/settings", adminCookie, csrf, gSet)
	if putGlobalResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings (crop) failed: %d %s", putGlobalResp.StatusCode, putGlobalBytes)
	}

	cdpInh.mu.Lock()
	inhHealAfterGlobal := len(cdpInh.nonFullscreenHealCalls)
	cdpInh.mu.Unlock()
	if inhHealAfterGlobal != 1 {
		t.Fatalf("expected app-inh to hot-switch to maximized via EnsureNonFullscreenMaximized, healCalls=%d", inhHealAfterGlobal)
	}
	_, stInhBytes := doJSON(http.MethodGet, "/shell/api/tabs/blank_0/state", cookieInh, nil, nil)
	if !strings.Contains(string(stInhBytes), `"chromeTopBarPx":87`) || !strings.Contains(string(stInhBytes), `"windowState":"maximized"`) {
		t.Fatalf("expected app-inh state after global hot-switch to report maximized & chromeTopBarPx=87, got %s", stInhBytes)
	}

	cdpStd.mu.Lock()
	stdFS := len(cdpStd.fullscreenCalls)
	stdHeal := len(cdpStd.nonFullscreenHealCalls)
	cdpStd.mu.Unlock()
	if stdFS != 0 || stdHeal != 0 {
		t.Fatalf("standard workspace %s must NEVER be touched by immersiveMethod hot-switch: fs=%d heal=%d", wsStd.WorkspaceKey, stdFS, stdHeal)
	}

	// Step B: Update app-crop Key policy from crop -> fullscreen
	// Only app-crop hot-switches to fullscreen (chromeTopBarPx=0); app-inh (still crop) and app-std (standard) untouched!
	putCropToFSResp, putCropToFSBytes := doJSON(http.MethodPut, "/admin/api/keys/"+keyCropView.ID+"/policy", adminCookie, csrf, store.AppPolicy{
		ImmersiveMethod: strPtr(store.ImmersiveMethodFullscreen),
	})
	if putCropToFSResp.StatusCode != http.StatusOK || !strings.Contains(string(putCropToFSBytes), `"immersiveMethodChanged":true`) {
		t.Fatalf("PUT app-crop -> fullscreen failed: %d %s", putCropToFSResp.StatusCode, putCropToFSBytes)
	}
	cdpCrop.mu.Lock()
	cropFSAfterHot := len(cdpCrop.fullscreenCalls)
	cdpCrop.mu.Unlock()
	if cropFSAfterHot != 1 {
		t.Fatalf("expected app-crop (%s) to hot-switch to fullscreen, fullscreenCalls=%d", wsCrop.WorkspaceKey, cropFSAfterHot)
	}
	_, stCropBytes := doJSON(http.MethodGet, "/shell/api/tabs/blank_0/state", cookieCrop, nil, nil)
	if !strings.Contains(string(stCropBytes), `"chromeTopBarPx":0`) || !strings.Contains(string(stCropBytes), `"windowState":"fullscreen"`) {
		t.Fatalf("expected app-crop state after policy hot-switch to report fullscreen & chromeTopBarPx=0, got %s", stCropBytes)
	}
	_, htmlCropAfterFS := doJSON(http.MethodGet, "/_s/", cookieCrop, nil, nil)
	if !strings.Contains(string(htmlCropAfterFS), "agBlockTopEdge") {
		t.Fatalf("expected app-crop /_s/ after switching to fullscreen to inject top-8px guard")
	}

	// Verify app-inh stayed maximized (chromeTopBarPx=87) and ZERO container recreations happened!
	_, stInhStillCrop := doJSON(http.MethodGet, "/shell/api/tabs/blank_0/state", cookieInh, nil, nil)
	if !strings.Contains(string(stInhStillCrop), `"chromeTopBarPx":87`) {
		t.Fatalf("app-inh (%s) should remain crop/87 when app-crop policy changed, got %s", wsInh.WorkspaceKey, stInhStillCrop)
	}
	if createsAfter := memDocker.createCalls(); createsAfter != createsBefore {
		t.Fatalf("hot-switching immersiveMethod must NOT recreate containers: before=%d after=%d", createsBefore, createsAfter)
	}
}

func TestImmersiveMethodKioskPolicySaveStreamGuardsWindowMetricsAndHotSwitchRecreate(t *testing.T) {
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
				_, _ = io.WriteString(w, `<!doctype html><html><head><title>Selkies</title><script src="/selkies-core.js"></script></head><body>ok</body></html>`)
			}))
			upstreams[addr] = srv
		}
		upMu.Unlock()
		return srv.Listener.DialContext(ctx, network, srv.HostPort)
	}

	cfg := &config.Config{
		Listen:            ":0",
		DataDir:           gwDataDir,
		HostDataDir:       hostDataRoot,
		ChromePolicyDir:   policyDir,
		HostPolicyDir:     policyDir,
		GatewayContainer:  "ange-chrome-gateway",
		Driver:            config.DriverSelkies,
		PoolEnabled:       true,
		PoolNetwork:       "ange-chrome-net",
		MaxActiveBrowsers: 4,
		DefaultUIMode:     config.UIModeImmersive,
		CDPProxyPort:      9223,
		IdleTimeout:       15 * time.Minute,
		DisconnectGrace:   120 * time.Second,
		StopTimeout:       20 * time.Second,
		WakingTimeout:     5 * time.Second,
		SessionTTL:        12 * time.Hour,
		KeepAliveMaxMin:   240,
		AllowPrivateURLs:  true,
		TrustProxy:        true,
		InsecureCookie:    true,
		BrowserTemplate:   config.DefaultBrowserTemplateConfig(),
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	memDocker := newMemPoolDocker(hostDataRoot)

	var cdpMu sync.Mutex
	cdpByContainer := make(map[string]*policyAwareFakeCDP)
	getCDP := func(cname string, allowPrivate bool) *policyAwareFakeCDP {
		cdpMu.Lock()
		defer cdpMu.Unlock()
		ctrl, ok := cdpByContainer[cname]
		if !ok {
			ctrl = newPolicyAwareFakeCDP(allowPrivate)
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
		"password": "Kiosk-Method-Admin-2026!",
	})
	if setupResp.StatusCode != http.StatusOK {
		t.Fatalf("setup failed: %d", setupResp.StatusCode)
	}
	var adminCookie *http.Cookie
	for _, c := range setupResp.Cookies() {
		if c.Name == auth.AdminCookieName {
			adminCookie = c
		}
	}

	// 1. Create API Key for "app-kiosk" and save immersiveMethod="kiosk" via PUT /admin/api/keys/{id}/policy
	createResp, createBytes := doJSON(http.MethodPost, "/admin/api/keys", adminCookie, csrf, map[string]any{
		"name":      "Kiosk App",
		"namespace": "app-kiosk",
		"scopes":    store.AllScopes,
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create key failed: %d %s", createResp.StatusCode, createBytes)
	}
	var keyOut struct {
		Item store.APIKeyView `json:"item"`
		Key  string           `json:"key"`
	}
	_ = json.Unmarshal(createBytes, &keyOut)

	putKioskResp, putKioskBytes := doJSON(http.MethodPut, "/admin/api/keys/"+keyOut.Item.ID+"/policy", adminCookie, csrf, store.AppPolicy{
		DefaultUIMode:   strPtr(store.UIModeImmersive),
		ImmersiveMethod: strPtr(store.ImmersiveMethodKiosk),
	})
	if putKioskResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT kiosk policy failed: %d %s", putKioskResp.StatusCode, putKioskBytes)
	}
	var putKioskOut struct {
		OK                     bool                     `json:"ok"`
		PolicySummary          []string                 `json:"policySummary"`
		Effective              store.EffectiveAppPolicy `json:"effective"`
		ImmersiveMethodChanged bool                     `json:"immersiveMethodChanged"`
	}
	_ = json.Unmarshal(putKioskBytes, &putKioskOut)
	if !putKioskOut.OK || !putKioskOut.ImmersiveMethodChanged || putKioskOut.Effective.ImmersiveMethod != store.ImmersiveMethodKiosk {
		t.Fatalf("unexpected PUT kiosk policy output: %+v", putKioskOut)
	}
	if !strings.Contains(strings.Join(putKioskOut.PolicySummary, ","), "隐栏:Kiosk") {
		t.Fatalf("expected policySummary to include 隐栏:Kiosk, got %v", putKioskOut.PolicySummary)
	}

	// GET /admin/api/keys/{id}/policy must also round-trip "kiosk"
	getKioskResp, getKioskBytes := doJSON(http.MethodGet, "/admin/api/keys/"+keyOut.Item.ID+"/policy", adminCookie, nil, nil)
	if getKioskResp.StatusCode != http.StatusOK || !strings.Contains(string(getKioskBytes), `"immersiveMethod":"kiosk"`) {
		t.Fatalf("GET kiosk policy missing immersiveMethod=kiosk: %d %s", getKioskResp.StatusCode, getKioskBytes)
	}

	// 2. Launch immersive workspace for app-kiosk/u1 -> container gets BROWSER_KIOSK=strict & ange.chrome.kiosk_mode=true
	tkResp, tkBytes := doJSON(http.MethodPost, "/api/v1/tickets", nil, map[string]string{
		"Authorization": "Bearer " + keyOut.Key,
	}, map[string]any{
		"userId":    "u1",
		"uiMode":    store.UIModeImmersive,
		"targetUrl": makeTestAddr("https", "example.com", "/kiosk"),
	})
	if tkResp.StatusCode != http.StatusOK {
		t.Fatalf("ticket app-kiosk failed: %d %s", tkResp.StatusCode, tkBytes)
	}
	var tkOut struct {
		LaunchPath string `json:"launchPath"`
	}
	_ = json.Unmarshal(tkBytes, &tkOut)
	lResp, err := noRedir.Get(gw.BaseURL + tkOut.LaunchPath)
	if err != nil {
		t.Fatalf("launch app-kiosk: %v", err)
	}
	_ = lResp.Body.Close()
	var sessCookie *http.Cookie
	for _, c := range lResp.Cookies() {
		if c.Name == auth.CookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil {
		t.Fatal("missing session cookie")
	}

	wsKiosk, _ := store.DeriveWorkspaceIdentity("app-kiosk", "u1")
	instKiosk, _ := pool.Get(wsKiosk.WorkspaceKey)
	if err := instKiosk.Manager.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake app-kiosk: %v", err)
	}
	specKiosk, ok := memDocker.containerSpec(wsKiosk.ContainerName)
	if !ok {
		t.Fatalf("expected container %s created", wsKiosk.ContainerName)
	}
	if specKiosk.Labels["ange.chrome.kiosk_mode"] != "true" || !strings.Contains(strings.Join(specKiosk.Env, ","), "BROWSER_KIOSK=strict") {
		t.Fatalf("expected kiosk container with BROWSER_KIOSK=strict and ange.chrome.kiosk_mode=true, got env=%v labels=%v", specKiosk.Env, specKiosk.Labels)
	}
	initialConfigBind := specKiosk.Binds[0]

	// 3. reconcileImmersiveWindowState on /shell/api/tabs/open returns chromeTopBarPx=0 (windowState=fullscreen)
	// WITHOUT calling EnsureNonFullscreenMaximized or EnsureWindowFullscreen!
	cdpKiosk := getCDP(wsKiosk.ContainerName, true)
	cdpKiosk.setViewportMetrics(cdp.ViewportChromeMetrics{
		WindowState:  "fullscreen",
		OuterHeight:  1080,
		InnerHeight:  1080,
		TopBarHeight: 0,
	})
	openResp, openBytes := doJSON(http.MethodPost, "/shell/api/tabs/open", sessCookie, map[string]string{
		ShellCSRFHeader: "1",
	}, map[string]string{
		"url": makeTestAddr("https", "example.com", "/kiosk"),
	})
	if openResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /shell/api/tabs/open (kiosk) failed: %d %s", openResp.StatusCode, openBytes)
	}
	var openOut struct {
		TabID             string `json:"tabId"`
		ChromeTopBarPx    int    `json:"chromeTopBarPx"`
		ChromeOuterHeight int    `json:"chromeOuterHeight"`
		ChromeInnerHeight int    `json:"chromeInnerHeight"`
	}
	_ = json.Unmarshal(openBytes, &openOut)
	if openOut.TabID == "" || openOut.ChromeTopBarPx != 0 || openOut.ChromeOuterHeight != 1080 || openOut.ChromeInnerHeight != 1080 {
		t.Fatalf("expected kiosk tab open to return chromeTopBarPx=0 (1080/1080), got %+v", openOut)
	}
	_, stateBytes := doJSON(http.MethodGet, "/shell/api/tabs/"+openOut.TabID+"/state", sessCookie, nil, nil)
	if !strings.Contains(string(stateBytes), `"chromeTopBarPx":0`) || !strings.Contains(string(stateBytes), `"windowState":"fullscreen"`) {
		t.Fatalf("expected kiosk GET /state to report fullscreen & chromeTopBarPx=0, got %s", stateBytes)
	}
	cdpKiosk.mu.Lock()
	kioskFSCalls := len(cdpKiosk.fullscreenCalls)
	kioskHealCalls := len(cdpKiosk.nonFullscreenHealCalls)
	cdpKiosk.mu.Unlock()
	if kioskFSCalls != 0 || kioskHealCalls != 0 {
		t.Fatalf("kiosk mode must skip both EnsureWindowFullscreen (%d) and EnsureNonFullscreenMaximized (%d)", kioskFSCalls, kioskHealCalls)
	}

	// 4. GET /_s/ in immersive + kiosk MUST NOT inject top-8px pointer blocker (agBlockTopEdge / clientY<8), while keeping F11 guard!
	streamResp, streamBytes := doJSON(http.MethodGet, "/_s/", sessCookie, nil, nil)
	if streamResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /_s/ (kiosk) status=%d", streamResp.StatusCode)
	}
	streamHTML := string(streamBytes)
	if !strings.Contains(streamHTML, `e.key==='F11'`) {
		t.Fatalf("immersive+kiosk /_s/ must retain F11 guard:\n%s", streamHTML)
	}
	if strings.Contains(streamHTML, "agBlockTopEdge") || strings.Contains(streamHTML, "clientY<8") || strings.Contains(streamHTML, "pointerrawupdate") {
		t.Fatalf("immersive+kiosk /_s/ must NOT inject top-8px pointer blocker:\n%s", streamHTML)
	}

	// 5. Hot-switch policy from kiosk -> crop via PUT /admin/api/keys/{id}/policy:
	// running immersive workspace automatically recreates container with BROWSER_KIOSK=false & ange.chrome.kiosk_mode=false while preserving identical /config bind!
	createsBeforeLeave := memDocker.createCalls()
	leaveResp, leaveBytes := doJSON(http.MethodPut, "/admin/api/keys/"+keyOut.Item.ID+"/policy", adminCookie, csrf, store.AppPolicy{
		DefaultUIMode:   strPtr(store.UIModeImmersive),
		ImmersiveMethod: strPtr(store.ImmersiveMethodCrop),
	})
	if leaveResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT kiosk->crop policy failed: %d %s", leaveResp.StatusCode, leaveBytes)
	}
	if err := instKiosk.Manager.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake after kiosk->crop hot recreate: %v", err)
	}
	if memDocker.createCalls() != createsBeforeLeave+1 {
		t.Fatalf("expected 1 container recreate when hot-switching kiosk->crop, before=%d after=%d", createsBeforeLeave, memDocker.createCalls())
	}
	specCrop, ok := memDocker.containerSpec(wsKiosk.ContainerName)
	if !ok || specCrop.Labels["ange.chrome.kiosk_mode"] != "false" || !strings.Contains(strings.Join(specCrop.Env, ","), "BROWSER_KIOSK=false") {
		t.Fatalf("expected recreated non-kiosk container after kiosk->crop, got env=%v labels=%v", specCrop.Env, specCrop.Labels)
	}
	if len(specCrop.Binds) == 0 || specCrop.Binds[0] != initialConfigBind {
		t.Fatalf("kiosk->crop recreate must preserve exact same /config bind %q, got %v", initialConfigBind, specCrop.Binds)
	}
}

func TestGlobalChromeExtensionsPropagateToAllNamespacesPreservingCustomChromeSync(t *testing.T) {
	baseDir := t.TempDir()
	gwDataDir := filepath.Join(baseDir, "gateway-data")
	hostDataRoot := filepath.Join(baseDir, "host-data")
	policyDir := filepath.Join(baseDir, "chrome-policy")
	if err := os.MkdirAll(gwDataDir, 0o755); err != nil {
		t.Fatalf("mkdir gwDataDir: %v", err)
	}
	if err := os.MkdirAll(policyDir, 0o755); err != nil {
		t.Fatalf("mkdir policyDir: %v", err)
	}

	cfg := &config.Config{
		Listen:              ":0",
		DataDir:             gwDataDir,
		HostDataDir:         hostDataRoot,
		ChromePolicyDir:     policyDir,
		HostPolicyDir:       policyDir,
		GatewayContainer:    "ange-chrome-gateway",
		Driver:              config.DriverSelkies,
		PoolEnabled:         true,
		PoolNetwork:         "ange-chrome-net",
		MaxActiveBrowsers:   4,
		DefaultUIMode:       config.UIModeImmersive,
		CDPProxyPort:        9223,
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     120 * time.Second,
		StopTimeout:         20 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          12 * time.Hour,
		KeepAliveMaxMin:     240,
		AllowPrivateURLs:    false,
		ProbeMaxConcurrency: 2,
		InsecureCookie:      true,
		BrowserTemplate:     config.DefaultBrowserTemplateConfig(),
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	memDocker := newMemPoolDocker(hostDataRoot)
	pool, err := lifecycle.NewPoolManager(lifecycle.PoolOptions{
		Config:        cfg,
		Docker:        memDocker,
		Store:         st,
		ProbeInterval: 5 * time.Millisecond,
		IdleCheckTick: time.Hour,
		NewDriver: func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
			return &poolTestDriver{
				docker:        memDocker,
				containerName: containerName,
				upstreamAddr:  upstreamAddr,
				cdpAddr:       cdpAddr,
			}, nil
		},
		NewCDP: func(containerName, cdpAddr string, allowPrivate bool) cdp.Inspector {
			return newPolicyAwareFakeCDP(allowPrivate)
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
	csrf := map[string]string{AdminCSRFHeader: "1"}

	doJSON := func(method, path string, cookie *http.Cookie, headers map[string]string, payload any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if payload != nil {
			raw, mErr := json.Marshal(payload)
			if mErr != nil {
				t.Fatalf("marshal payload: %v", mErr)
			}
			rdr = bytes.NewReader(raw)
		}
		req, rErr := http.NewRequest(method, gw.BaseURL+path, rdr)
		if rErr != nil {
			t.Fatalf("NewRequest: %v", rErr)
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
		resp, dErr := rawClient.Do(req)
		if dErr != nil {
			t.Fatalf("%s %s: %v", method, path, dErr)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, b
	}

	setupResp, _ := doJSON(http.MethodPost, "/admin/api/setup", nil, csrf, map[string]string{
		"password": "Admin-Extensions-Policy-2026!",
	})
	if setupResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /admin/api/setup status=%d", setupResp.StatusCode)
	}
	var adminCookie *http.Cookie
	for _, c := range setupResp.Cookies() {
		if c.Name == auth.AdminCookieName {
			adminCookie = c
		}
	}
	if adminCookie == nil {
		t.Fatal("missing admin cookie")
	}

	// Create two API keys: one inheriting ChromeSync ("open-box") and one with custom disabled ChromeSync ("ange-panel").
	createKey := func(name, ns string) string {
		t.Helper()
		resp, body := doJSON(http.MethodPost, "/admin/api/keys", adminCookie, csrf, map[string]any{
			"name":      name,
			"namespace": ns,
			"scopes":    store.AllScopes,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create key %s status=%d body=%s", name, resp.StatusCode, body)
		}
		var out struct {
			Item store.APIKeyView `json:"item"`
		}
		_ = json.Unmarshal(body, &out)
		return out.Item.ID
	}
	_ = createKey("OpenBox-Inherit", "open-box")
	customKeyID := createKey("AnGePanel-CustomSync", "ange-panel")

	customSync := store.ChromeSyncSettings{
		Configured:  true,
		AllowSignin: false,
		SyncEnabled: false,
	}
	polResp, polBytes := doJSON(http.MethodPut, "/admin/api/keys/"+customKeyID+"/policy", adminCookie, csrf, store.AppPolicy{
		ChromeSync: &customSync,
	})
	if polResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT custom ChromeSync policy failed: %d %s", polResp.StatusCode, polBytes)
	}

	readPolicyJSON := func(relDir string) map[string]any {
		t.Helper()
		p := filepath.Join(policyDir, relDir, ChromeManagedPolicyFilename)
		raw, rErr := os.ReadFile(p)
		if rErr != nil {
			t.Fatalf("read %s: %v", p, rErr)
		}
		var m map[string]any
		if uErr := json.Unmarshal(raw, &m); uErr != nil {
			t.Fatalf("unmarshal %s: %v", p, uErr)
		}
		return m
	}

	assertForcelist := func(label string, m map[string]any, want []string) {
		t.Helper()
		rawList, ok := m["ExtensionInstallForcelist"].([]any)
		if !ok {
			t.Fatalf("%s missing ExtensionInstallForcelist array: %#v", label, m)
		}
		got := make([]string, 0, len(rawList))
		for _, v := range rawList {
			s, _ := v.(string)
			got = append(got, s)
		}
		if len(got) != len(want) {
			t.Fatalf("%s ExtensionInstallForcelist = %v, want %v", label, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s ExtensionInstallForcelist[%d] = %q, want %q", label, i, got[i], want[i])
			}
		}
	}

	wantDefaultAdGuard := []string{store.AdGuardExtensionID + ";" + store.DefaultChromeExtensionUpdateURL}
	assertForcelist("root startup", readPolicyJSON(""), wantDefaultAdGuard)
	assertForcelist("standalone startup", readPolicyJSON(store.PolicyDirName(store.StandaloneNamespace)), wantDefaultAdGuard)
	assertForcelist("ange-panel custom sync startup", readPolicyJSON(store.PolicyDirName("ange-panel")), wantDefaultAdGuard)

	// Update global settings via PUT /admin/api/settings: enable AdGuard + Immersive Translate, add disabled Tampermonkey.
	cur := st.GetSettings()
	cur.ChromeExtensions = store.ChromeExtensionsSettings{
		Configured: true,
		Items: []store.ChromeExtensionItem{
			{ID: store.AdGuardExtensionID, Name: "AdGuard 广告拦截器", Enabled: true, Builtin: true},
			{ID: "bpoadfkcbjbfhfodiogcnhhhpibjhbnh", Name: "沉浸式翻译", Enabled: true},
			{ID: "dhdgffkkebhmkfjojejmpbldmpobfkfo", Name: "Tampermonkey", Enabled: false},
		},
	}
	putResp, putBytes := doJSON(http.MethodPut, "/admin/api/settings", adminCookie, csrf, cur)
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings (2 extensions) failed: %d %s", putResp.StatusCode, putBytes)
	}

	wantTwo := []string{
		store.AdGuardExtensionID + ";" + store.DefaultChromeExtensionUpdateURL,
		"bpoadfkcbjbfhfodiogcnhhhpibjhbnh;" + store.DefaultChromeExtensionUpdateURL,
	}
	assertForcelist("root updated", readPolicyJSON(""), wantTwo)
	assertForcelist("standalone updated", readPolicyJSON(store.PolicyDirName(store.StandaloneNamespace)), wantTwo)
	assertForcelist("open-box inheriting updated", readPolicyJSON(store.PolicyDirName("open-box")), wantTwo)

	customPolJSON := readPolicyJSON(store.PolicyDirName("ange-panel"))
	assertForcelist("ange-panel custom sync updated", customPolJSON, wantTwo)
	if customPolJSON["BrowserSignin"] != float64(0) || customPolJSON["SyncDisabled"] != true {
		t.Fatalf("ange-panel custom ChromeSync override must remain intact (BrowserSignin=0, SyncDisabled=true), got %#v", customPolJSON)
	}

	// Clear all extensions globally -> every namespace policy file MUST receive ExtensionInstallForcelist: [].
	curEmpty := st.GetSettings()
	curEmpty.ChromeExtensions = store.ChromeExtensionsSettings{
		Configured: true,
		Items:      []store.ChromeExtensionItem{},
	}
	emptyResp, emptyBytes := doJSON(http.MethodPut, "/admin/api/settings", adminCookie, csrf, curEmpty)
	if emptyResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings (empty extensions) failed: %d %s", emptyResp.StatusCode, emptyBytes)
	}
	for _, rel := range []string{"", store.PolicyDirName(store.StandaloneNamespace), store.PolicyDirName("open-box"), store.PolicyDirName("ange-panel")} {
		assertForcelist("cleared "+rel, readPolicyJSON(rel), []string{})
	}
}

func TestPerAPIKeyEnabledExtensionIDsIsolationAndKeysDrawerUI(t *testing.T) {
	const (
		extDarkReader = "eimadpbcbfnmbkopoojfekhnkhdbieeh"
		extImmersive  = "bpoadfkcbjbfhfodiogcnhhhpibjhbnh"
	)

	baseDir := t.TempDir()
	gwDataDir := filepath.Join(baseDir, "gateway-data")
	hostDataRoot := filepath.Join(baseDir, "host-data")
	policyDir := filepath.Join(baseDir, "chrome-policy")
	if err := os.MkdirAll(gwDataDir, 0o755); err != nil {
		t.Fatalf("mkdir gwDataDir: %v", err)
	}
	if err := os.MkdirAll(policyDir, 0o755); err != nil {
		t.Fatalf("mkdir policyDir: %v", err)
	}

	cfg := &config.Config{
		Listen:              ":0",
		DataDir:             gwDataDir,
		HostDataDir:         hostDataRoot,
		ChromePolicyDir:     policyDir,
		HostPolicyDir:       policyDir,
		GatewayContainer:    "ange-chrome-gateway",
		Driver:              config.DriverSelkies,
		PoolEnabled:         true,
		PoolNetwork:         "ange-chrome-net",
		MaxActiveBrowsers:   4,
		DefaultUIMode:       config.UIModeImmersive,
		CDPProxyPort:        9223,
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     120 * time.Second,
		StopTimeout:         20 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          12 * time.Hour,
		KeepAliveMaxMin:     240,
		AllowPrivateURLs:    false,
		ProbeMaxConcurrency: 2,
		InsecureCookie:      true,
		BrowserTemplate:     config.DefaultBrowserTemplateConfig(),
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	memDocker := newMemPoolDocker(hostDataRoot)
	pool, err := lifecycle.NewPoolManager(lifecycle.PoolOptions{
		Config:        cfg,
		Docker:        memDocker,
		Store:         st,
		ProbeInterval: 5 * time.Millisecond,
		IdleCheckTick: time.Hour,
		NewDriver: func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
			return &poolTestDriver{
				docker:        memDocker,
				containerName: containerName,
				upstreamAddr:  upstreamAddr,
				cdpAddr:       cdpAddr,
			}, nil
		},
		NewCDP: func(containerName, cdpAddr string, allowPrivate bool) cdp.Inspector {
			return newPolicyAwareFakeCDP(allowPrivate)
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
	csrf := map[string]string{AdminCSRFHeader: "1"}

	doJSON := func(method, path string, cookie *http.Cookie, headers map[string]string, payload any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if payload != nil {
			raw, mErr := json.Marshal(payload)
			if mErr != nil {
				t.Fatalf("marshal payload: %v", mErr)
			}
			rdr = bytes.NewReader(raw)
		}
		req, rErr := http.NewRequest(method, gw.BaseURL+path, rdr)
		if rErr != nil {
			t.Fatalf("NewRequest: %v", rErr)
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
		resp, dErr := rawClient.Do(req)
		if dErr != nil {
			t.Fatalf("%s %s: %v", method, path, dErr)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, b
	}

	setupResp, _ := doJSON(http.MethodPost, "/admin/api/setup", nil, csrf, map[string]string{
		"password": "PerKey-Extensions-Admin-2026!",
	})
	if setupResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /admin/api/setup status=%d", setupResp.StatusCode)
	}
	var adminCookie *http.Cookie
	for _, c := range setupResp.Cookies() {
		if c.Name == auth.AdminCookieName {
			adminCookie = c
		}
	}
	if adminCookie == nil {
		t.Fatal("missing admin cookie")
	}

	createKey := func(name, ns string) store.APIKeyView {
		t.Helper()
		resp, body := doJSON(http.MethodPost, "/admin/api/keys", adminCookie, csrf, map[string]any{
			"name":      name,
			"namespace": ns,
			"scopes":    store.AllScopes,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create key %s status=%d body=%s", name, resp.StatusCode, body)
		}
		var out struct {
			Item store.APIKeyView `json:"item"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("unmarshal key %s: %v", name, err)
		}
		return out.Item
	}

	keyA := createKey("KeyA-AnGePanel", "ange-panel")
	keyB := createKey("KeyB-OpenBox", "open-box")
	keyC := createKey("KeyC-Subset", "key-c-app")

	// 1. Global enables 2 extensions: AdGuard + Dark Reader
	cur := st.GetSettings()
	cur.ChromeExtensions = store.ChromeExtensionsSettings{
		Configured: true,
		Items: []store.ChromeExtensionItem{
			{ID: store.AdGuardExtensionID, Name: "AdGuard 广告拦截器", Enabled: true, Builtin: true},
			{ID: extDarkReader, Name: "Dark Reader", Enabled: true},
		},
	}
	if resp, body := doJSON(http.MethodPut, "/admin/api/settings", adminCookie, csrf, cur); resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings (2 extensions) failed: %d %s", resp.StatusCode, body)
	}

	readNamespaceForcelist := func(ns string) []string {
		t.Helper()
		p := filepath.Join(policyDir, store.PolicyDirName(ns), ChromeManagedPolicyFilename)
		raw, rErr := os.ReadFile(p)
		if rErr != nil {
			t.Fatalf("read %s: %v", p, rErr)
		}
		var m map[string]any
		if uErr := json.Unmarshal(raw, &m); uErr != nil {
			t.Fatalf("unmarshal %s: %v", p, uErr)
		}
		rawList, ok := m["ExtensionInstallForcelist"].([]any)
		if !ok {
			t.Fatalf("namespace %s missing ExtensionInstallForcelist array: %#v", ns, m)
		}
		got := make([]string, 0, len(rawList))
		for _, v := range rawList {
			s, _ := v.(string)
			got = append(got, s)
		}
		return got
	}

	assertListEqual := func(label string, got, want []string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s ExtensionInstallForcelist = %v (len=%d), want %v (len=%d)", label, got, len(got), want, len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s ExtensionInstallForcelist[%d] = %q, want %q", label, i, got[i], want[i])
			}
		}
	}

	entryAdGuard := store.AdGuardExtensionID + ";" + store.DefaultChromeExtensionUpdateURL
	entryDarkReader := extDarkReader + ";" + store.DefaultChromeExtensionUpdateURL
	entryImmersive := extImmersive + ";" + store.DefaultChromeExtensionUpdateURL

	// Key A (unoverridden) & standalone both have 2 items
	assertListEqual("Key A initial inherit", readNamespaceForcelist(keyA.EffectiveNamespace), []string{entryAdGuard, entryDarkReader})
	assertListEqual("standalone initial", readNamespaceForcelist(store.StandaloneNamespace), []string{entryAdGuard, entryDarkReader})

	// 2. Key B ("open-box") overrides enabledExtensionIds: [] -> Key B becomes [], Key A & standalone keep 2 items!
	putBResp, putBBytes := doJSON(http.MethodPut, "/admin/api/keys/"+keyB.ID+"/policy", adminCookie, csrf, map[string]any{
		"enabledExtensionIds": []string{},
	})
	if putBResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT Key B empty enabledExtensionIds failed: %d %s", putBResp.StatusCode, putBBytes)
	}
	var putBOut struct {
		HasCustomPolicy   bool            `json:"hasCustomPolicy"`
		PolicySummary     []string        `json:"policySummary"`
		Override          store.AppPolicy `json:"override"`
		ExtensionsChanged bool            `json:"extensionsChanged"`
	}
	if err := json.Unmarshal(putBBytes, &putBOut); err != nil {
		t.Fatalf("unmarshal PUT Key B response: %v", err)
	}
	if !putBOut.HasCustomPolicy || !putBOut.ExtensionsChanged ||
		putBOut.Override.EnabledExtensionIDs == nil || len(*putBOut.Override.EnabledExtensionIDs) != 0 ||
		len(putBOut.PolicySummary) != 1 || putBOut.PolicySummary[0] != "插件:已停用" {
		t.Fatalf("unexpected PUT Key B response: %+v", putBOut)
	}
	assertListEqual("Key B disabled all", readNamespaceForcelist(keyB.EffectiveNamespace), []string{})
	assertListEqual("Key A untouched after Key B", readNamespaceForcelist(keyA.EffectiveNamespace), []string{entryAdGuard, entryDarkReader})
	assertListEqual("standalone untouched after Key B", readNamespaceForcelist(store.StandaloneNamespace), []string{entryAdGuard, entryDarkReader})

	// 3. Key C overrides enabledExtensionIds: [AdGuard] -> Key C has only AdGuard (1 item)!
	putCResp, putCBytes := doJSON(http.MethodPut, "/admin/api/keys/"+keyC.ID+"/policy", adminCookie, csrf, map[string]any{
		"enabledExtensionIds": []string{store.AdGuardExtensionID},
	})
	if putCResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT Key C [AdGuard] failed: %d %s", putCResp.StatusCode, putCBytes)
	}
	var putCOut struct {
		PolicySummary     []string `json:"policySummary"`
		ExtensionsChanged bool     `json:"extensionsChanged"`
	}
	_ = json.Unmarshal(putCBytes, &putCOut)
	if !putCOut.ExtensionsChanged || len(putCOut.PolicySummary) != 1 || putCOut.PolicySummary[0] != "插件:1项" {
		t.Fatalf("unexpected PUT Key C response: %+v", putCOut)
	}
	assertListEqual("Key C subset [AdGuard]", readNamespaceForcelist(keyC.EffectiveNamespace), []string{entryAdGuard})

	// Reject invalid extension ID on PUT /admin/api/keys/{id}/policy
	badResp, _ := doJSON(http.MethodPut, "/admin/api/keys/"+keyC.ID+"/policy", adminCookie, csrf, map[string]any{
		"enabledExtensionIds": []string{"invalid-ext-id"},
	})
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for invalid extension ID in key policy, got %d", badResp.StatusCode)
	}

	// 4. Global adds a 3rd enabled extension (Immersive Translate):
	// Key A & standalone automatically grow to 3 items; Key B stays 0 items; Key C stays 1 item!
	cur3 := st.GetSettings()
	cur3.ChromeExtensions = store.ChromeExtensionsSettings{
		Configured: true,
		Items: []store.ChromeExtensionItem{
			{ID: store.AdGuardExtensionID, Name: "AdGuard 广告拦截器", Enabled: true, Builtin: true},
			{ID: extDarkReader, Name: "Dark Reader", Enabled: true},
			{ID: extImmersive, Name: "沉浸式翻译", Enabled: true},
		},
	}
	if resp, body := doJSON(http.MethodPut, "/admin/api/settings", adminCookie, csrf, cur3); resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings (3 extensions) failed: %d %s", resp.StatusCode, body)
	}
	assertListEqual("Key A auto-inherited 3rd extension", readNamespaceForcelist(keyA.EffectiveNamespace), []string{entryAdGuard, entryDarkReader, entryImmersive})
	assertListEqual("standalone 3 extensions", readNamespaceForcelist(store.StandaloneNamespace), []string{entryAdGuard, entryDarkReader, entryImmersive})
	assertListEqual("Key B still 0 extensions", readNamespaceForcelist(keyB.EffectiveNamespace), []string{})
	assertListEqual("Key C still 1 extension", readNamespaceForcelist(keyC.EffectiveNamespace), []string{entryAdGuard})

	// 5. Verify embedded keys.js (+ i18n.js) contains #kp-block-extensions, enabledExtensionIds, 全选, 全不选, and 继承全局.
	keysJSResp, keysJSBytes := doJSON(http.MethodGet, "/admin/views/keys.js", nil, nil, nil)
	if keysJSResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/views/keys.js status=%d", keysJSResp.StatusCode)
	}
	i18nJSResp, i18nJSBytes := doJSON(http.MethodGet, "/admin/i18n.js", nil, nil, nil)
	if i18nJSResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/i18n.js status=%d", i18nJSResp.StatusCode)
	}
	keysJSSrc := string(keysJSBytes)
	for _, wantStruct := range []string{"kp-block-extensions", "enabledExtensionIds"} {
		if !strings.Contains(keysJSSrc, wantStruct) {
			t.Fatalf("/admin/views/keys.js missing required structural token %q", wantStruct)
		}
	}
	combinedKeysI18n := keysJSSrc + "\n" + string(i18nJSBytes)
	for _, wantCopy := range []string{"全选", "全不选", "继承全局", "通用扩展插件"} {
		if !strings.Contains(combinedKeysI18n, wantCopy) {
			t.Fatalf("/admin/views/keys.js (+ /admin/i18n.js) missing required copy token %q", wantCopy)
		}
	}
}

func TestPerKeyAllowNotificationsPolicyHotSyncIsolation(t *testing.T) {
	tmpRoot := t.TempDir()
	gwDataDir := filepath.Join(tmpRoot, "gw-data")
	hostDataRoot := filepath.Join(tmpRoot, "host-data")
	policyDir := filepath.Join(hostDataRoot, "chrome-policy")
	if err := os.MkdirAll(policyDir, 0o755); err != nil {
		t.Fatalf("mkdir policyDir: %v", err)
	}

	cfg := &config.Config{
		Listen:              ":0",
		DataDir:             gwDataDir,
		HostDataDir:         hostDataRoot,
		ChromePolicyDir:     policyDir,
		HostPolicyDir:       policyDir,
		GatewayContainer:    "ange-chrome-gateway",
		Driver:              config.DriverSelkies,
		PoolEnabled:         true,
		PoolNetwork:         "ange-chrome-net",
		MaxActiveBrowsers:   4,
		DefaultUIMode:       config.UIModeImmersive,
		CDPProxyPort:        9223,
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     120 * time.Second,
		StopTimeout:         20 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          12 * time.Hour,
		KeepAliveMaxMin:     240,
		AllowPrivateURLs:    false,
		ProbeMaxConcurrency: 2,
		InsecureCookie:      true,
		BrowserTemplate:     config.DefaultBrowserTemplateConfig(),
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	memDocker := newMemPoolDocker(hostDataRoot)
	pool, err := lifecycle.NewPoolManager(lifecycle.PoolOptions{
		Config:        cfg,
		Docker:        memDocker,
		Store:         st,
		ProbeInterval: 5 * time.Millisecond,
		IdleCheckTick: time.Hour,
		NewDriver: func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
			return &poolTestDriver{
				docker:        memDocker,
				containerName: containerName,
				upstreamAddr:  upstreamAddr,
				cdpAddr:       cdpAddr,
			}, nil
		},
		NewCDP: func(containerName, cdpAddr string, allowPrivate bool) cdp.Inspector {
			return newPolicyAwareFakeCDP(allowPrivate)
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
	csrf := map[string]string{AdminCSRFHeader: "1"}

	doJSON := func(method, path string, cookie *http.Cookie, headers map[string]string, payload any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if payload != nil {
			raw, mErr := json.Marshal(payload)
			if mErr != nil {
				t.Fatalf("marshal payload: %v", mErr)
			}
			rdr = bytes.NewReader(raw)
		}
		req, rErr := http.NewRequest(method, gw.BaseURL+path, rdr)
		if rErr != nil {
			t.Fatalf("NewRequest: %v", rErr)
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
		resp, dErr := rawClient.Do(req)
		if dErr != nil {
			t.Fatalf("%s %s: %v", method, path, dErr)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, b
	}

	setupResp, _ := doJSON(http.MethodPost, "/admin/api/setup", nil, csrf, map[string]string{
		"password": "PerKey-Notifications-Admin-2026!",
	})
	if setupResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /admin/api/setup status=%d", setupResp.StatusCode)
	}
	var adminCookie *http.Cookie
	for _, c := range setupResp.Cookies() {
		if c.Name == auth.AdminCookieName {
			adminCookie = c
		}
	}
	if adminCookie == nil {
		t.Fatal("missing admin cookie")
	}

	createKey := func(name, ns string) store.APIKeyView {
		t.Helper()
		resp, body := doJSON(http.MethodPost, "/admin/api/keys", adminCookie, csrf, map[string]any{
			"name":      name,
			"namespace": ns,
			"scopes":    store.AllScopes,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create key %s status=%d body=%s", name, resp.StatusCode, body)
		}
		var out struct {
			Item store.APIKeyView `json:"item"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("unmarshal key %s: %v", name, err)
		}
		return out.Item
	}

	keyA := createKey("KeyA-Inherit", "ange-panel")
	keyB := createKey("KeyB-AllowNotif", "open-box")
	keyC := createKey("KeyC-BlockNotif", "downman")

	assertNotifPolicyFile := func(label, policyPath string, wantSetting int, wantBlocked []string) {
		t.Helper()
		raw, rErr := os.ReadFile(policyPath)
		if rErr != nil {
			t.Fatalf("%s: read %s: %v", label, policyPath, rErr)
		}
		var m map[string]any
		if uErr := json.Unmarshal(raw, &m); uErr != nil {
			t.Fatalf("%s: unmarshal %s: %v", label, policyPath, uErr)
		}
		gotSetting, _ := m["DefaultNotificationsSetting"].(float64)
		if int(gotSetting) != wantSetting {
			t.Fatalf("%s: DefaultNotificationsSetting = %v, want %d (raw=%s)", label, m["DefaultNotificationsSetting"], wantSetting, string(raw))
		}
		rawList, ok := m["NotificationsBlockedForUrls"].([]any)
		if !ok || len(rawList) != len(wantBlocked) {
			t.Fatalf("%s: NotificationsBlockedForUrls = %#v, want %v", label, m["NotificationsBlockedForUrls"], wantBlocked)
		}
		for i, wantItem := range wantBlocked {
			if s, _ := rawList[i].(string); s != wantItem {
				t.Fatalf("%s: NotificationsBlockedForUrls[%d] = %q, want %q", label, i, s, wantItem)
			}
		}
	}

	rootFile := filepath.Join(policyDir, ChromeManagedPolicyFilename)
	standaloneFile := filepath.Join(policyDir, store.PolicyDirName(store.StandaloneNamespace), ChromeManagedPolicyFilename)
	keyAFile := filepath.Join(policyDir, store.PolicyDirName(keyA.EffectiveNamespace), ChromeManagedPolicyFilename)
	keyBFile := filepath.Join(policyDir, store.PolicyDirName(keyB.EffectiveNamespace), ChromeManagedPolicyFilename)
	keyCFile := filepath.Join(policyDir, store.PolicyDirName(keyC.EffectiveNamespace), ChromeManagedPolicyFilename)

	// 1. Default baseline: notifications are blocked (2 + ["*"]) across root, standalone, and all keys
	assertNotifPolicyFile("root initial", rootFile, 2, []string{"*"})
	assertNotifPolicyFile("standalone initial", standaloneFile, 2, []string{"*"})
	assertNotifPolicyFile("Key A initial", keyAFile, 2, []string{"*"})
	assertNotifPolicyFile("Key B initial", keyBFile, 2, []string{"*"})
	assertNotifPolicyFile("Key C initial", keyCFile, 2, []string{"*"})

	// 2. PUT /admin/api/keys/{keyB.ID}/policy with allowNotifications=true hot-updates ONLY Key B's namespace!
	putBResp, putBBytes := doJSON(http.MethodPut, "/admin/api/keys/"+keyB.ID+"/policy", adminCookie, csrf, map[string]any{
		"allowNotifications": true,
	})
	if putBResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT Key B allowNotifications=true failed: %d %s", putBResp.StatusCode, putBBytes)
	}
	var putBOut struct {
		HasCustomPolicy      bool            `json:"hasCustomPolicy"`
		PolicySummary        []string        `json:"policySummary"`
		Override             store.AppPolicy `json:"override"`
		NotificationsChanged bool            `json:"notificationsChanged"`
		ChromePolicySynced   bool            `json:"chromePolicySynced"`
	}
	if err := json.Unmarshal(putBBytes, &putBOut); err != nil {
		t.Fatalf("unmarshal PUT Key B: %v", err)
	}
	if !putBOut.HasCustomPolicy || !putBOut.NotificationsChanged || !putBOut.ChromePolicySynced ||
		putBOut.Override.AllowNotifications == nil || !*putBOut.Override.AllowNotifications ||
		len(putBOut.PolicySummary) != 1 || putBOut.PolicySummary[0] != "通知:允许" {
		t.Fatalf("unexpected PUT Key B response: %+v", putBOut)
	}

	assertNotifPolicyFile("Key B overridden allow", keyBFile, 3, []string{})
	assertNotifPolicyFile("root untouched after Key B", rootFile, 2, []string{"*"})
	assertNotifPolicyFile("standalone untouched after Key B", standaloneFile, 2, []string{"*"})
	assertNotifPolicyFile("Key A untouched after Key B", keyAFile, 2, []string{"*"})
	assertNotifPolicyFile("Key C untouched after Key B", keyCFile, 2, []string{"*"})

	// 3. Key C explicitly locks allowNotifications=false ("通知:禁用"), then global settings enables allowNotifications=true:
	//    root, standalone, and inheriting Key A switch to (3 + []), while Key C stays locked at (2 + ["*"])!
	putCResp, putCBytes := doJSON(http.MethodPut, "/admin/api/keys/"+keyC.ID+"/policy", adminCookie, csrf, map[string]any{
		"allowNotifications": false,
	})
	if putCResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT Key C allowNotifications=false failed: %d %s", putCResp.StatusCode, putCBytes)
	}
	var putCOut struct {
		PolicySummary []string `json:"policySummary"`
	}
	_ = json.Unmarshal(putCBytes, &putCOut)
	if len(putCOut.PolicySummary) != 1 || putCOut.PolicySummary[0] != "通知:禁用" {
		t.Fatalf("expected Key C summary [通知:禁用], got %+v", putCOut)
	}

	globSet := st.GetSettings()
	globSet.AllowNotifications = true
	if resp, body := doJSON(http.MethodPut, "/admin/api/settings", adminCookie, csrf, globSet); resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings (allowNotifications=true) failed: %d %s", resp.StatusCode, body)
	}
	assertNotifPolicyFile("root after global true", rootFile, 3, []string{})
	assertNotifPolicyFile("standalone after global true", standaloneFile, 3, []string{})
	assertNotifPolicyFile("Key A inherited global true", keyAFile, 3, []string{})
	assertNotifPolicyFile("Key B explicit true", keyBFile, 3, []string{})
	assertNotifPolicyFile("Key C explicit false stays blocked", keyCFile, 2, []string{"*"})

	// 4. Resetting Key C policy to {} restores inheritance of global allowNotifications=true
	if resp, body := doJSON(http.MethodPut, "/admin/api/keys/"+keyC.ID+"/policy", adminCookie, csrf, map[string]any{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("reset Key C policy failed: %d %s", resp.StatusCode, body)
	}
	assertNotifPolicyFile("Key C after reset inherits global true", keyCFile, 3, []string{})
}
