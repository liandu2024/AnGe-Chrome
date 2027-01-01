package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxy"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
	"ange-chrome/internal/web"
)

func TestAdminConsoleZeroCLISetupCSRFIsolationScopesRevealAndHotReload(t *testing.T) {
	var containerRunning atomic.Bool

	dockerSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_ping":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.45/containers/ange-chrome-browser/json":
			running := containerRunning.Load()
			status := "exited"
			if running {
				status = "running"
			}
			_, _ = fmt.Fprintf(w, `{"State":{"Status":%q,"Running":%v,"ExitCode":0}}`, status, running)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.45/containers/ange-chrome-browser/start":
			containerRunning.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.45/containers/ange-chrome-browser/stop":
			containerRunning.Store(false)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer dockerSrv.Close()

	selkiesSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !containerRunning.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if strings.Contains(r.Header.Get("Cookie"), auth.AdminCookieName) || strings.Contains(r.Header.Get("Cookie"), auth.CookieName) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("DESKTOP_OK"))
	}))
	defer selkiesSrv.Close()

	var cdpHealthSrv *testpipe.Server
	cdpHealthSrv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !containerRunning.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"Browser":"Chrome/136.0","webSocketDebuggerUrl":"ws://%s/devtools/browser/1"}`, cdpHealthSrv.HostPort)
	}))
	defer cdpHealthSrv.Close()

	routerDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case selkiesSrv.HostPort:
			return selkiesSrv.Listener.DialContext(ctx, network, addr)
		case cdpHealthSrv.HostPort:
			return cdpHealthSrv.Listener.DialContext(ctx, network, addr)
		case "/var/run/docker-proxy/docker.sock":
			return dockerSrv.Listener.DialContext(ctx, network, addr)
		default:
			return nil, errors.New("unexpected dial: " + addr)
		}
	}

	// Zero-CLI config: empty APISecret and empty SessionSecret with persistent DataDir!
	dataDir := t.TempDir()
	wantPublicURL := buildTestURL("https", "://", "chrome.ange.invalid:4433", "")
	cfg := &config.Config{
		Listen:              ":0",
		PublicURL:           wantPublicURL,
		DataDir:             dataDir,
		Stateless:           false,
		Driver:              config.DriverSelkies,
		DockerAddr:          "unix:///var/run/docker-proxy/docker.sock",
		DockerAPIVersion:    "v1.45",
		TargetContainer:     "ange-chrome-browser",
		UpstreamAddr:        selkiesSrv.HostPort,
		UpstreamUser:        "ange",
		UpstreamPass:        "pass",
		CDPAddr:             cdpHealthSrv.HostPort,
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     120 * time.Second,
		StopTimeout:         20 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          12 * time.Hour,
		KeepAliveMaxMin:     360,
		AllowPrivateURLs:    true,
		AllowedProbeProxies: nil,
		ProbeMaxConcurrency: 2,
		TrustProxy:          true,
		InsecureCookie:      false,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate zero-secret persistent mode: %v", err)
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	dockerCli, _ := dockerctl.NewClientWithDialer(cfg.DockerAddr, cfg.DockerAPIVersion, routerDial)
	drv, _ := driver.NewWithDialer(cfg, routerDial)
	fakeCDP := &fakeCDPInspector{}
	mgr := lifecycle.NewManager(dockerCli, drv, fakeCDP, lifecycle.Options{
		TargetContainer: cfg.TargetContainer,
		IdleTimeout:     cfg.IdleTimeout,
		DisconnectGrace: cfg.DisconnectGrace,
		StopTimeout:     cfg.StopTimeout,
		WakingTimeout:   cfg.WakingTimeout,
		KeepAliveMaxMin: cfg.KeepAliveMaxMin,
		ProbeInterval:   10 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()

	px, _ := proxy.New(drv, proxy.Hooks{Dial: routerDial})
	srvHandler, err := New(Dependencies{
		Config:    cfg,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       fakeCDP,
		Store:     st,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	gw := testpipe.NewServer(srvHandler)
	defer gw.Close()
	rawClient := gw.Client()

	doAdmin := func(method, path string, cookie *http.Cookie, headers map[string]string, payload any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if payload != nil {
			raw, _ := json.Marshal(payload)
			rdr = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, gw.BaseURL+path, rdr)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("X-Forwarded-Proto", "https")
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

	// 1. Verify embedded /admin HTML and ESM JS serve cleanly with Cache-Control: no-store
	htmlResp, htmlBytes := doAdmin(http.MethodGet, "/admin", nil, nil, nil)
	if htmlResp.StatusCode != http.StatusOK || !strings.Contains(string(htmlBytes), "/admin/app.js") || htmlResp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /admin unexpected response: status=%d cc=%q", htmlResp.StatusCode, htmlResp.Header.Get("Cache-Control"))
	}
	jsResp, jsBytes := doAdmin(http.MethodGet, "/admin/app.js", nil, nil, nil)
	if jsResp.StatusCode != http.StatusOK || !strings.Contains(jsResp.Header.Get("Content-Type"), "javascript") || len(jsBytes) < 100 {
		t.Fatalf("GET /admin/app.js failed: status=%d ct=%q", jsResp.StatusCode, jsResp.Header.Get("Content-Type"))
	}

	// 2. Verify GET /admin/api/bootstrap reports initialized=false and hides runtime version from unauthenticated guests
	bootResp, bootBytes := doAdmin(http.MethodGet, "/admin/api/bootstrap", nil, nil, nil)
	if bootResp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status=%d body=%s", bootResp.StatusCode, bootBytes)
	}
	if strings.Contains(string(bootBytes), "goVersion") || strings.Contains(string(bootBytes), "runtimeOS") || strings.Contains(string(bootBytes), "runtimeArch") || strings.Contains(string(bootBytes), "publicUrl") {
		t.Fatalf("unauthenticated /admin/api/bootstrap must not expose runtimeOS/runtimeArch/goVersion/publicUrl: %s", bootBytes)
	}
	var bootData struct {
		Initialized   bool   `json:"initialized"`
		Authenticated bool   `json:"authenticated"`
		Version       string `json:"version"`
	}
	_ = json.Unmarshal(bootBytes, &bootData)
	if bootData.Initialized || bootData.Authenticated || bootData.Version != "0.4.8" {
		t.Fatalf("unexpected initial bootstrap: %+v", bootData)
	}

	// 3. Setup without X-AnGe-Admin header must be rejected with 403 CSRF
	csrfSetupResp, _ := doAdmin(http.MethodPost, "/admin/api/setup", nil, nil, map[string]string{
		"password": "Initial-Admin-Password-2026!",
	})
	if csrfSetupResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on setup without X-AnGe-Admin, got %d", csrfSetupResp.StatusCode)
	}

	// 4. Valid Zero-CLI POST /admin/api/setup -> issues ange_chrome_admin_sid with Path=/admin, HttpOnly, Secure
	csrfHdr := map[string]string{AdminCSRFHeader: "1"}
	setupResp, setupBytes := doAdmin(http.MethodPost, "/admin/api/setup", nil, csrfHdr, map[string]string{
		"password": "Initial-Admin-Password-2026!",
	})
	if setupResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /admin/api/setup failed: status=%d body=%s", setupResp.StatusCode, setupBytes)
	}
	var adminCookie *http.Cookie
	for _, c := range setupResp.Cookies() {
		if c.Name == auth.AdminCookieName {
			adminCookie = c
		}
	}
	if adminCookie == nil || adminCookie.Path != "/admin" || !adminCookie.HttpOnly || !adminCookie.Secure || adminCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected admin cookie attributes: %+v", adminCookie)
	}
	authBootResp, authBootBytes := doAdmin(http.MethodGet, "/admin/api/bootstrap", adminCookie, nil, nil)
	if authBootResp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated bootstrap status=%d body=%s", authBootResp.StatusCode, authBootBytes)
	}
	var authBootData struct {
		Authenticated bool   `json:"authenticated"`
		PublicURL     string `json:"publicUrl"`
		RuntimeOS     string `json:"runtimeOS"`
		RuntimeArch   string `json:"runtimeArch"`
		GoVersion     string `json:"goVersion"`
	}
	_ = json.Unmarshal(authBootBytes, &authBootData)
	if !authBootData.Authenticated || authBootData.PublicURL != wantPublicURL || authBootData.RuntimeOS != runtime.GOOS || authBootData.RuntimeArch != runtime.GOARCH || authBootData.GoVersion != runtime.Version() {
		t.Fatalf("unexpected authenticated bootstrap runtime metadata: %+v", authBootData)
	}

	// Re-running setup must permanently return 409 Conflict
	dupSetupResp, _ := doAdmin(http.MethodPost, "/admin/api/setup", nil, csrfHdr, map[string]string{
		"password": "Another-Password-2026!",
	})
	if dupSetupResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate setup, got %d", dupSetupResp.StatusCode)
	}

	// 5. Logout then Login flow -> issues fresh ange_chrome_admin_sid
	logoutResp, _ := doAdmin(http.MethodPost, "/admin/api/logout", adminCookie, csrfHdr, map[string]any{})
	if logoutResp.StatusCode != http.StatusOK {
		t.Fatalf("logout status=%d", logoutResp.StatusCode)
	}

	loginResp, loginBytes := doAdmin(http.MethodPost, "/admin/api/login", nil, csrfHdr, map[string]string{
		"password": "Initial-Admin-Password-2026!",
	})
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: status=%d body=%s", loginResp.StatusCode, loginBytes)
	}
	adminCookie = nil
	for _, c := range loginResp.Cookies() {
		if c.Name == auth.AdminCookieName {
			adminCookie = c
		}
	}
	if adminCookie == nil || adminCookie.Path != "/admin" {
		t.Fatalf("missing admin cookie after login: %+v", loginResp.Cookies())
	}

	// 6. Verify CSRF enforcement on authenticated write requests (missing header & cross-origin Origin)
	noCSRFKeyResp, _ := doAdmin(http.MethodPost, "/admin/api/keys", adminCookie, nil, map[string]any{
		"name":   "Should Fail CSRF",
		"scopes": []string{store.ScopeBrowserRead},
	})
	if noCSRFKeyResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when X-AnGe-Admin header missing, got %d", noCSRFKeyResp.StatusCode)
	}

	evilOriginResp, _ := doAdmin(http.MethodPost, "/admin/api/keys", adminCookie, map[string]string{
		AdminCSRFHeader: "1",
		"Origin":        buildTestURL("https", "://", "evil.invalid", ""),
	}, map[string]any{
		"name":   "Should Fail Origin",
		"scopes": []string{store.ScopeBrowserRead},
	})
	if evilOriginResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-origin Origin header, got %d", evilOriginResp.StatusCode)
	}

	// 7. Create two named API keys:
	//    - probeKey: ["browser:read", "browser:probe"]
	//    - fullKey:  AllScopes
	createProbeResp, createProbeBytes := doAdmin(http.MethodPost, "/admin/api/keys", adminCookie, csrfHdr, map[string]any{
		"name":   "Open-Box 排错专用",
		"caller": "open-box",
		"scopes": []string{store.ScopeBrowserRead, store.ScopeBrowserProbe},
	})
	if createProbeResp.StatusCode != http.StatusCreated {
		t.Fatalf("create probe key failed: status=%d body=%s", createProbeResp.StatusCode, createProbeBytes)
	}
	var createdProbe struct {
		Item store.APIKeyView `json:"item"`
		Key  string           `json:"key"`
	}
	_ = json.Unmarshal(createProbeBytes, &createdProbe)
	if !strings.HasPrefix(createdProbe.Key, "agc_") || createdProbe.Item.ID == "" {
		t.Fatalf("unexpected created probe key: %+v", createdProbe)
	}

	createFullResp, createFullBytes := doAdmin(http.MethodPost, "/admin/api/keys", adminCookie, csrfHdr, map[string]any{
		"name":   "AnGe-Panel 全权",
		"caller": "ange-panel",
		"scopes": store.AllScopes,
	})
	if createFullResp.StatusCode != http.StatusCreated {
		t.Fatalf("create full key failed: status=%d body=%s", createFullResp.StatusCode, createFullBytes)
	}
	var createdFull struct {
		Item store.APIKeyView `json:"item"`
		Key  string           `json:"key"`
	}
	_ = json.Unmarshal(createFullBytes, &createdFull)

	// 8. Verify GET /admin/api/keys never leaks plaintext, KeyHash, or SealedSecret
	listKeysResp, listKeysBytes := doAdmin(http.MethodGet, "/admin/api/keys", adminCookie, nil, nil)
	if listKeysResp.StatusCode != http.StatusOK {
		t.Fatalf("list keys status=%d", listKeysResp.StatusCode)
	}
	if strings.Contains(string(listKeysBytes), createdProbe.Key) ||
		strings.Contains(string(listKeysBytes), "sealedSecret") ||
		strings.Contains(string(listKeysBytes), "keyHash") {
		t.Fatalf("GET /admin/api/keys leaked sensitive secret fields: %s", listKeysBytes)
	}
	var listedPayload struct {
		PublicURL string             `json:"publicUrl"`
		Keys      []store.APIKeyView `json:"keys"`
	}
	if err := json.Unmarshal(listKeysBytes, &listedPayload); err != nil || len(listedPayload.Keys) != 2 || listedPayload.PublicURL != wantPublicURL {
		t.Fatalf("decode /admin/api/keys failed: err=%v publicUrl=%q want=%q keys=%+v", err, listedPayload.PublicURL, wantPublicURL, listedPayload.Keys)
	}
	for _, kv := range listedPayload.Keys {
		if kv.SecretLength != len(createdProbe.Key) {
			t.Fatalf("expected key %s SecretLength=%d, got %d", kv.ID, len(createdProbe.Key), kv.SecretLength)
		}
	}

	// 9. Verify API Key & Desktop Session Cookie are strictly rejected with 401 on /admin/api/*
	apiKeyOnAdminResp, _ := doAdmin(http.MethodGet, "/admin/api/overview", nil, map[string]string{
		"Authorization": "Bearer " + createdFull.Key,
	}, nil)
	if apiKeyOnAdminResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when calling /admin/api/overview with Bearer API Key, got %d", apiKeyOnAdminResp.StatusCode)
	}
	apiKeyRevealResp, _ := doAdmin(http.MethodPost, "/admin/api/keys/"+createdProbe.Item.ID+"/reveal", nil, map[string]string{
		"Authorization": "Bearer " + createdFull.Key,
		AdminCSRFHeader: "1",
	}, map[string]string{"mode": "view"})
	if apiKeyRevealResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when calling reveal with Bearer API Key, got %d", apiKeyRevealResp.StatusCode)
	}

	// Issue a regular desktop cookie via POST /admin/api/browser/launch -> /launch?ticket=... and verify it gets 401 on /admin/api/overview
	admLaunchResp, admLaunchBytes := doAdmin(http.MethodPost, "/admin/api/browser/launch", adminCookie, csrfHdr, map[string]any{})
	if admLaunchResp.StatusCode != http.StatusOK {
		t.Fatalf("admin browser launch failed: %d %s", admLaunchResp.StatusCode, admLaunchBytes)
	}
	var admLaunchData struct {
		LaunchURL string `json:"launchUrl"`
	}
	_ = json.Unmarshal(admLaunchBytes, &admLaunchData)

	noRedir := &http.Client{
		Transport: gw.Transport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	redeemResp, err := noRedir.Get(gw.BaseURL + admLaunchData.LaunchURL)
	if err != nil {
		t.Fatalf("redeem launchUrl: %v", err)
	}
	_ = redeemResp.Body.Close()
	var desktopCookie *http.Cookie
	for _, c := range redeemResp.Cookies() {
		if c.Name == auth.CookieName {
			desktopCookie = c
		}
	}
	if desktopCookie == nil {
		t.Fatal("expected desktop cookie from /launch")
	}
	desktopOnAdminResp, _ := doAdmin(http.MethodGet, "/admin/api/overview", desktopCookie, nil, nil)
	if desktopOnAdminResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when desktop ange_chrome_sid accesses /admin/api/overview, got %d", desktopOnAdminResp.StatusCode)
	}

	// 10. Verify Open API Scope Isolation (/api/v1/*)
	doOpenAPI := func(method, path, bearer string, payload any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if payload != nil {
			raw, _ := json.Marshal(payload)
			rdr = bytes.NewReader(raw)
		}
		req, _ := http.NewRequest(method, gw.BaseURL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+bearer)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := rawClient.Do(req)
		if err != nil {
			t.Fatalf("openAPI %s %s: %v", method, path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, b
	}

	// Invalid API keys always return 401 (never per-IP 429 lockout on Bearer API),
	// and valid keys strictly enforce their configured granular scopes.
	for i := 0; i < 15; i++ {
		badResp, _ := doOpenAPI(http.MethodGet, "/api/v1/whoami", "agc_invalid_revoked_old_key", nil)
		if badResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("iter %d: expected 401 (never 429 lockout) for invalid API key, got %d", i, badResp.StatusCode)
		}
	}
	whoamiResp, whoamiBytes := doOpenAPI(http.MethodGet, "/api/v1/whoami", createdProbe.Key, nil)
	if whoamiResp.StatusCode != http.StatusOK ||
		!strings.Contains(string(whoamiBytes), `"browser:probe"`) ||
		strings.Contains(string(whoamiBytes), `"browser:launch"`) ||
		strings.Contains(string(whoamiBytes), `"browser:control"`) {
		t.Fatalf("expected 200 OK with exact probe scopes on /api/v1/whoami immediately after 15 bad-key attempts, got %d: %s", whoamiResp.StatusCode, whoamiBytes)
	}

	// Probe key calling /api/v1/sleep -> 403 insufficient_scope
	sleepDeniedResp, sleepDeniedBytes := doOpenAPI(http.MethodPost, "/api/v1/sleep", createdProbe.Key, nil)
	if sleepDeniedResp.StatusCode != http.StatusForbidden || !strings.Contains(string(sleepDeniedBytes), "insufficient_scope") {
		t.Fatalf("expected 403 insufficient_scope on /api/v1/sleep, got %d: %s", sleepDeniedResp.StatusCode, sleepDeniedBytes)
	}

	// Probe key calling /api/v1/probe (keepTab=false) -> 200 OK
	googleURL := "https://www.google.com"
	probeOKResp, probeOKBytes := doOpenAPI(http.MethodPost, "/api/v1/probe", createdProbe.Key, map[string]any{
		"url":    googleURL,
		"waitMs": 0,
	})
	if probeOKResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on /api/v1/probe with probe key, got %d: %s", probeOKResp.StatusCode, probeOKBytes)
	}

	// Probe key calling /api/v1/probe with keepTab=true -> 403 insufficient_scope (requires browser:launch!)
	probeKeepDeniedResp, probeKeepDeniedBytes := doOpenAPI(http.MethodPost, "/api/v1/probe", createdProbe.Key, map[string]any{
		"url":     googleURL,
		"waitMs":  0,
		"keepTab": true,
	})
	if probeKeepDeniedResp.StatusCode != http.StatusForbidden || !strings.Contains(string(probeKeepDeniedBytes), store.ScopeBrowserLaunch) {
		t.Fatalf("expected 403 requiring browser:launch on keepTab=true, got %d: %s", probeKeepDeniedResp.StatusCode, probeKeepDeniedBytes)
	}

	// Full key calling /api/v1/sleep -> 200 OK
	sleepOKResp, _ := doOpenAPI(http.MethodPost, "/api/v1/sleep", createdFull.Key, nil)
	if sleepOKResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on /api/v1/sleep with full key, got %d", sleepOKResp.StatusCode)
	}

	// 11. Verify POST /admin/api/keys/:id/reveal returns plaintext, sets Cache-Control: no-store, and logs KEY_REVEAL audit
	revealResp, revealBytes := doAdmin(http.MethodPost, "/admin/api/keys/"+createdProbe.Item.ID+"/reveal", adminCookie, csrfHdr, map[string]string{
		"mode": "view",
	})
	if revealResp.StatusCode != http.StatusOK || revealResp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("reveal failed: status=%d cc=%q body=%s", revealResp.StatusCode, revealResp.Header.Get("Cache-Control"), revealBytes)
	}
	var revealData struct {
		ID           string `json:"id"`
		Key          string `json:"key"`
		MaskAfterSec int    `json:"maskAfterSec"`
	}
	_ = json.Unmarshal(revealBytes, &revealData)
	if revealData.Key != createdProbe.Key || revealData.MaskAfterSec != 30 {
		t.Fatalf("unexpected reveal payload: %+v", revealData)
	}

	auditResp, auditBytes := doAdmin(http.MethodGet, "/admin/api/audit?category=reveal", adminCookie, nil, nil)
	if auditResp.StatusCode != http.StatusOK || !strings.Contains(string(auditBytes), "KEY_REVEAL") {
		t.Fatalf("expected KEY_REVEAL in audit log, got status=%d body=%s", auditResp.StatusCode, auditBytes)
	}

	// 12. Verify POST /admin/api/probe allows dynamic proxyServer without allowlist & Hot-Reload PUT /admin/api/settings
	lanProxy := "socks5://" + strings.Join([]string{"127", "0", "0", "1"}, ".") + ":1080"
	admProbeOK, admProbeOKBytes := doAdmin(http.MethodPost, "/admin/api/probe", adminCookie, csrfHdr, map[string]any{
		"url":         googleURL,
		"waitMs":      0,
		"proxyServer": lanProxy,
	})
	if admProbeOK.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK without proxy allowlist, got %d: %s", admProbeOK.StatusCode, admProbeOKBytes)
	}

	// Hot-update settings: idleTimeoutMin=30, allowPrivateUrls=false, standaloneLoginEnabled=true
	// Before enabling standaloneLoginEnabled, GET /login must be 404 (OD-1 default false when no .env hash)
	preLoginPageResp, _ := doAdmin(http.MethodGet, "/login", nil, nil, nil)
	if preLoginPageResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected /login to be 404 when standaloneLoginEnabled=false, got %d", preLoginPageResp.StatusCode)
	}

	putSettingsResp, putSettingsBytes := doAdmin(http.MethodPut, "/admin/api/settings", adminCookie, csrfHdr, store.RuntimeSettings{
		IdleTimeoutMin:         30,
		DisconnectGraceSec:     90,
		KeepAliveMaxMin:        180,
		AllowPrivateURLs:       false,
		StandaloneLoginEnabled: true,
		ProbeMaxConcurrency:    4,
		AllowedProbeProxies:    []string{"127.0.0.1"},
	})
	if putSettingsResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings failed: %d %s", putSettingsResp.StatusCode, putSettingsBytes)
	}

	// Verify hot-reload took effect immediately on lifecycle.Manager, /login, and private URL blocking!
	if snap := mgr.Status(); snap.IdleTimeoutSec != 1800 || snap.DisconnectGraceSec != 90 {
		t.Fatalf("lifecycle manager did not hot-reload settings: %+v", snap)
	}

	// Hot-disable auto-sleep (idleTimeoutMin=0) and verify overview reports idleTimeoutSec=0 and sleepInSec=null
	disableSleepResp, disableSleepBytes := doAdmin(http.MethodPut, "/admin/api/settings", adminCookie, csrfHdr, store.RuntimeSettings{
		IdleTimeoutMin:         0,
		DisconnectGraceSec:     90,
		KeepAliveMaxMin:        180,
		AllowPrivateURLs:       false,
		StandaloneLoginEnabled: true,
		ProbeMaxConcurrency:    4,
		AllowedProbeProxies:    []string{"127.0.0.1"},
	})
	if disableSleepResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings (idleTimeoutMin=0) failed: %d %s", disableSleepResp.StatusCode, disableSleepBytes)
	}
	if snap := mgr.Status(); snap.IdleTimeoutSec != 0 || snap.SleepInSec != nil {
		t.Fatalf("expected idleTimeoutSec=0 and sleepInSec=nil after disabling auto-sleep, got %+v", snap)
	}
	ovDisabledResp, ovDisabledBytes := doAdmin(http.MethodGet, "/admin/api/overview", adminCookie, nil, nil)
	if ovDisabledResp.StatusCode != http.StatusOK ||
		!strings.Contains(string(ovDisabledBytes), `"idleTimeoutSec":0`) ||
		!strings.Contains(string(ovDisabledBytes), `"sleepInSec":null`) {
		t.Fatalf("expected overview to report idleTimeoutSec=0 & sleepInSec=null, got %d: %s", ovDisabledResp.StatusCode, ovDisabledBytes)
	}
	postLoginPageResp, _ := doAdmin(http.MethodGet, "/login", nil, nil, nil)
	if postLoginPageResp.StatusCode != http.StatusOK {
		t.Fatalf("expected /login to be 200 immediately after standaloneLoginEnabled=true, got %d", postLoginPageResp.StatusCode)
	}
	privOpenResp, _ := doOpenAPI(http.MethodPost, "/api/v1/open", createdFull.Key, map[string]any{
		"url": buildTestURL("http", "://", strings.Join([]string{"192", "168", "1", "1"}, "."), "/"),
	})
	if privOpenResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected private URL to be blocked immediately after allowPrivateUrls=false, got %d", privOpenResp.StatusCode)
	}

	// 13. Verify POST /admin/api/settings/password rotates password, refreshes caller cookie, and IMMEDIATELY revokes old adminCookie!
	oldAdminCookie := adminCookie
	chgPwdResp, chgPwdBytes := doAdmin(http.MethodPost, "/admin/api/settings/password", oldAdminCookie, csrfHdr, map[string]string{
		"currentPassword": "Initial-Admin-Password-2026!",
		"newPassword":     "Rotated-Admin-Password-2027!",
	})
	if chgPwdResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /admin/api/settings/password failed: %d %s", chgPwdResp.StatusCode, chgPwdBytes)
	}
	var newAdminCookie *http.Cookie
	for _, c := range chgPwdResp.Cookies() {
		if c.Name == auth.AdminCookieName {
			newAdminCookie = c
		}
	}
	if newAdminCookie == nil {
		t.Fatal("expected refreshed admin cookie after password rotation")
	}

	// Old cookie MUST now fail with 401!
	oldCookieResp, _ := doAdmin(http.MethodGet, "/admin/api/overview", oldAdminCookie, nil, nil)
	if oldCookieResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected revoked old admin cookie to return 401, got %d", oldCookieResp.StatusCode)
	}

	// New cookie MUST succeed with 200!
	newCookieResp, ovBytes := doAdmin(http.MethodGet, "/admin/api/overview", newAdminCookie, nil, nil)
	if newCookieResp.StatusCode != http.StatusOK || !strings.Contains(string(ovBytes), `"allocBytes"`) {
		t.Fatalf("expected new admin cookie to access overview 200 OK, got %d: %s", newCookieResp.StatusCode, ovBytes)
	}
}

func TestAdminChromeManagedPolicyHotWriteAndInternalSyncLaunch(t *testing.T) {
	dataDir := t.TempDir()
	policyDir := filepath.Join(t.TempDir(), "chrome-policy")

	cfg := &config.Config{
		Listen:              ":0",
		DataDir:             dataDir,
		ChromePolicyDir:     policyDir,
		Stateless:           false,
		Driver:              config.DriverSelkies,
		DockerAddr:          "unix:///var/run/docker-proxy/docker.sock",
		DockerAPIVersion:    "v1.45",
		TargetContainer:     "ange-chrome-browser",
		UpstreamAddr:        "127.0.0.1:3000",
		UpstreamUser:        "ange",
		UpstreamPass:        "pass",
		CDPAddr:             "127.0.0.1:9222",
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     120 * time.Second,
		StopTimeout:         20 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          12 * time.Hour,
		KeepAliveMaxMin:     360,
		AllowPrivateURLs:    true,
		ProbeMaxConcurrency: 2,
		TrustProxy:          true,
		InsecureCookie:      true,
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	ctrl := &fakeTabController{
		tabs: []cdp.TabInfo{{ID: "blank_0", URL: "about:blank", Title: "about:blank"}},
	}
	drv := fakeShellDriver{}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, ctrl, lifecycle.Options{
		TargetContainer: cfg.TargetContainer,
		IdleTimeout:     cfg.IdleTimeout,
		DisconnectGrace: cfg.DisconnectGrace,
		StopTimeout:     cfg.StopTimeout,
		WakingTimeout:   cfg.WakingTimeout,
		KeepAliveMaxMin: cfg.KeepAliveMaxMin,
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	px, err := proxy.New(drv, proxy.Hooks{})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config:    cfg,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
		Store:     st,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	gw := testpipe.NewServer(srv)
	defer gw.Close()
	rawClient := gw.Client()

	// 1. Server startup immediately writes initial ange-chrome-managed.json with mode 0644
	policyPath := filepath.Join(policyDir, ChromeManagedPolicyFilename)
	fi, err := os.Stat(policyPath)
	if err != nil {
		t.Fatalf("stat initial %s: %v", policyPath, err)
	}
	if perm := fi.Mode().Perm(); perm != 0o644 {
		t.Fatalf("initial policy perm = %04o, want 0644", perm)
	}

	doAdmin := func(method, path string, cookie *http.Cookie, payload any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if payload != nil {
			raw, _ := json.Marshal(payload)
			rdr = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, gw.BaseURL+path, rdr)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set(AdminCSRFHeader, "1")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := rawClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, b
	}

	setupResp, _ := doAdmin(http.MethodPost, "/admin/api/setup", nil, map[string]string{
		"password": "Initial-Admin-Password-2026!",
	})
	if setupResp.StatusCode != http.StatusOK {
		t.Fatalf("setup status=%d", setupResp.StatusCode)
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

	// 2. GET /admin/api/settings reports readonlyEnv.chromePolicyActive == true
	getSetResp, getSetBytes := doAdmin(http.MethodGet, "/admin/api/settings", adminCookie, nil)
	if getSetResp.StatusCode != http.StatusOK || !strings.Contains(string(getSetBytes), `"chromePolicyActive":true`) {
		t.Fatalf("expected chromePolicyActive:true, got %d: %s", getSetResp.StatusCode, getSetBytes)
	}

	// 3. PUT /admin/api/settings atomically updates ange-chrome-managed.json (0644) with exact policy content
	nextSettings := st.GetSettings()
	nextSettings.ChromeSync = store.ChromeSyncSettings{
		Configured:      true,
		AllowSignin:     true,
		SyncEnabled:     true,
		SyncExtensions:  true,
		SyncBookmarks:   false,
		SyncPasswords:   false,
		SyncHistory:     true,
		SyncTabs:        false,
		SyncAutofill:    true,
		SyncPreferences: true,
	}
	putResp, putBytes := doAdmin(http.MethodPut, "/admin/api/settings", adminCookie, nextSettings)
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings failed: %d %s", putResp.StatusCode, putBytes)
	}

	fiAfter, err := os.Stat(policyPath)
	if err != nil {
		t.Fatalf("stat updated policy: %v", err)
	}
	if perm := fiAfter.Mode().Perm(); perm != 0o644 {
		t.Fatalf("updated policy perm = %04o, want 0644", perm)
	}
	policyBytes, err := os.ReadFile(policyPath)
	if err != nil {
		t.Fatalf("read policy JSON: %v", err)
	}
	var gotPolicy struct {
		BrowserSignin         int      `json:"BrowserSignin"`
		SyncDisabled          bool     `json:"SyncDisabled"`
		SyncTypesListDisabled []string `json:"SyncTypesListDisabled"`
	}
	if err := json.Unmarshal(policyBytes, &gotPolicy); err != nil {
		t.Fatalf("unmarshal policy JSON: %v", err)
	}
	if gotPolicy.BrowserSignin != 1 || gotPolicy.SyncDisabled {
		t.Fatalf("unexpected policy header: %+v", gotPolicy)
	}
	wantDisabled := "bookmarks,readingList,passwords,tabs"
	if got := strings.Join(gotPolicy.SyncTypesListDisabled, ","); got != wantDisabled {
		t.Fatalf("SyncTypesListDisabled = %q, want %q", got, wantDisabled)
	}

	// 4. POST /admin/api/browser/launch supports https://accounts.google.com/ and chrome://settings/syncSetup
	noRedir := &http.Client{
		Transport: gw.Transport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	for _, tc := range []struct {
		target   string
		wantNext string
	}{
		{"https://accounts.google.com/", "/@https://accounts.google.com/"},
		{"chrome://settings/syncSetup", "/@chrome://settings/syncSetup"},
		{"chrome://policy", "/@chrome://policy"},
	} {
		resp, bodyBytes := doAdmin(http.MethodPost, "/admin/api/browser/launch", adminCookie, map[string]string{
			"targetUrl": tc.target,
			"theme":     "dark",
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("launch(%s) status=%d body=%s", tc.target, resp.StatusCode, bodyBytes)
		}
		var lData struct {
			LaunchPath string `json:"launchPath"`
		}
		_ = json.Unmarshal(bodyBytes, &lData)
		if !strings.HasPrefix(lData.LaunchPath, "/launch?ticket=") {
			t.Fatalf("unexpected launchPath for %s: %q", tc.target, lData.LaunchPath)
		}
		rRedeem, err := noRedir.Get(gw.BaseURL + lData.LaunchPath)
		if err != nil {
			t.Fatalf("redeem %s: %v", tc.target, err)
		}
		_ = rRedeem.Body.Close()
		if rRedeem.StatusCode != http.StatusFound || rRedeem.Header.Get("Location") != tc.wantNext {
			t.Fatalf("redeem(%s): status=%d Location=%q, want %q", tc.target, rRedeem.StatusCode, rRedeem.Header.Get("Location"), tc.wantNext)
		}
	}

	// Non-whitelisted internal chrome://flags must still be rejected with 400
	badLaunchResp, _ := doAdmin(http.MethodPost, "/admin/api/browser/launch", adminCookie, map[string]string{
		"targetUrl": "chrome://flags",
	})
	if badLaunchResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-whitelisted chrome://flags, got %d", badLaunchResp.StatusCode)
	}
}

func TestBrandLogoEndpointAndUnifiedAPIBrandMetadata(t *testing.T) {
	apiSecret := strings.Repeat("B", 32)
	st, err := store.Open(store.Options{
		DataDir:       t.TempDir(),
		EnvAPISecret:  apiSecret,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	ctrl := &fakeTabController{
		tabs: []cdp.TabInfo{{ID: "blank_0", URL: "about:blank", Title: "about:blank"}},
	}
	drv := fakeShellDriver{}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	px, err := proxy.New(drv, proxy.Hooks{})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config: &config.Config{
			SessionTTL:     time.Hour,
			WakingTimeout:  5 * time.Second,
			InsecureCookie: true,
			APISecret:      apiSecret,
		},
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
		Store:     st,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	gw := testpipe.NewServer(srv)
	defer gw.Close()
	cli := gw.Client()

	// 1. Public unauthenticated GET & HEAD /brand/logo.svg
	logoResp, err := cli.Get(gw.BaseURL + web.BrandLogoPath)
	if err != nil {
		t.Fatalf("GET %s: %v", web.BrandLogoPath, err)
	}
	logoBytes, _ := io.ReadAll(logoResp.Body)
	_ = logoResp.Body.Close()
	if logoResp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status=%d, want 200", web.BrandLogoPath, logoResp.StatusCode)
	}
	if ct := logoResp.Header.Get("Content-Type"); ct != "image/svg+xml" {
		t.Fatalf("Content-Type = %q, want image/svg+xml", ct)
	}
	if csp := logoResp.Header.Get("Content-Security-Policy"); csp != "sandbox" {
		t.Fatalf("Content-Security-Policy = %q, want sandbox", csp)
	}
	if xcto := logoResp.Header.Get("X-Content-Type-Options"); xcto != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", xcto)
	}
	if cc := logoResp.Header.Get("Cache-Control"); cc != "public, max-age=0, must-revalidate" {
		t.Fatalf("Cache-Control = %q, want public, max-age=0, must-revalidate", cc)
	}
	etag := logoResp.Header.Get("ETag")
	if etag == "" || etag != web.BrandLogoETag() || len(etag) != 18 {
		t.Fatalf("ETag = %q, want 16-hex quoted %q", etag, web.BrandLogoETag())
	}
	if !strings.Contains(string(logoBytes), "<svg") ||
		!strings.Contains(string(logoBytes), "ag-ring-red") ||
		!strings.Contains(string(logoBytes), "ag-mark-right") ||
		strings.Contains(strings.ToLower(string(logoBytes)), "<script") {
		t.Fatalf("unexpected SVG content: %s", string(logoBytes))
	}
	if !bytes.Equal(logoBytes, web.BrandLogoSVG()) {
		t.Fatalf("GET %s bytes differ from web.BrandLogoSVG()", web.BrandLogoPath)
	}

	condReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+web.BrandLogoPath, nil)
	condReq.Header.Set("If-None-Match", etag)
	condResp, err := cli.Do(condReq)
	if err != nil {
		t.Fatalf("conditional GET %s: %v", web.BrandLogoPath, err)
	}
	condBody, _ := io.ReadAll(condResp.Body)
	_ = condResp.Body.Close()
	if condResp.StatusCode != http.StatusNotModified || len(condBody) != 0 || condResp.Header.Get("ETag") != etag {
		t.Fatalf("conditional GET %s: status=%d bodyLen=%d etag=%q, want 304/0/%q", web.BrandLogoPath, condResp.StatusCode, len(condBody), condResp.Header.Get("ETag"), etag)
	}

	headReq, _ := http.NewRequest(http.MethodHead, gw.BaseURL+web.BrandLogoPath, nil)
	headResp, err := cli.Do(headReq)
	if err != nil {
		t.Fatalf("HEAD %s: %v", web.BrandLogoPath, err)
	}
	headBody, _ := io.ReadAll(headResp.Body)
	_ = headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK || len(headBody) != 0 || headResp.Header.Get("Content-Security-Policy") != "sandbox" || headResp.Header.Get("ETag") != etag {
		t.Fatalf("HEAD %s unexpected response: status=%d len=%d csp=%q etag=%q", web.BrandLogoPath, headResp.StatusCode, len(headBody), headResp.Header.Get("Content-Security-Policy"), headResp.Header.Get("ETag"))
	}

	// 2. Verify GET /admin/api/bootstrap, GET /api/v1/whoami, and GET /api/v1/health expose exact SSOT brand fields
	assertBrandPayload := func(label string, rawJSON []byte) {
		t.Helper()
		var meta struct {
			BrandName string `json:"brandName"`
			LogoPath  string `json:"logoPath"`
			LogoData  string `json:"logoData"`
		}
		if err := json.Unmarshal(rawJSON, &meta); err != nil {
			t.Fatalf("%s unmarshal: %v", label, err)
		}
		if meta.BrandName != web.BrandName || meta.BrandName == "" {
			t.Fatalf("%s brandName = %q, want %q", label, meta.BrandName, web.BrandName)
		}
		if meta.LogoPath != web.BrandLogoPath || meta.LogoPath == "" {
			t.Fatalf("%s logoPath = %q, want %q", label, meta.LogoPath, web.BrandLogoPath)
		}
		const prefix = "data:image/svg+xml;base64,"
		if !strings.HasPrefix(meta.LogoData, prefix) {
			t.Fatalf("%s logoData missing base64 SVG prefix: %q", label, meta.LogoData)
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(meta.LogoData, prefix))
		if err != nil {
			t.Fatalf("%s decode logoData base64: %v", label, err)
		}
		if !bytes.Equal(decoded, logoBytes) {
			t.Fatalf("%s decoded logoData does not match GET %s bytes 100%%", label, web.BrandLogoPath)
		}
	}

	bootResp, err := cli.Get(gw.BaseURL + "/admin/api/bootstrap")
	if err != nil {
		t.Fatalf("GET /admin/api/bootstrap: %v", err)
	}
	bootBytes, _ := io.ReadAll(bootResp.Body)
	_ = bootResp.Body.Close()
	if bootResp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status=%d", bootResp.StatusCode)
	}
	assertBrandPayload("GET /admin/api/bootstrap", bootBytes)

	for _, apiPath := range []string{"/api/v1/whoami", "/api/v1/health"} {
		req, _ := http.NewRequest(http.MethodGet, gw.BaseURL+apiPath, nil)
		req.Header.Set("Authorization", "Bearer "+apiSecret)
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", apiPath, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", apiPath, resp.StatusCode, string(body))
		}
		assertBrandPayload("GET "+apiPath, body)
	}

	// 3. Verify X-Frame-Options invariants remain intact (/admin, /error, /@ -> DENY; /_s/ -> SAMEORIGIN)
	admHTMLResp, err := cli.Get(gw.BaseURL + "/admin")
	if err != nil {
		t.Fatalf("GET /admin: %v", err)
	}
	admHTML, _ := io.ReadAll(admHTMLResp.Body)
	_ = admHTMLResp.Body.Close()
	if admHTMLResp.Header.Get("X-Frame-Options") != "DENY" || !strings.Contains(string(admHTML), web.BrandLogoPath) {
		t.Fatalf("GET /admin xfo=%q or missing %s", admHTMLResp.Header.Get("X-Frame-Options"), web.BrandLogoPath)
	}
}

func findNodeBinaryForTest() string {
	if p, err := exec.LookPath("node"); err == nil && p != "" {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, c := range []string{
			filepath.Join(home, ".local", "bin", "node"),
			"/opt/homebrew/bin/node",
			"/usr/local/bin/node",
		} {
			if fi, sErr := os.Stat(c); sErr == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
				return c
			}
		}
	}
	return ""
}

func TestAdminViewsNewTabMediaPolicyCardsCopyAndESMCheck(t *testing.T) {
	wantViewTokens := []string{
		`newTabMediaPolicy`,
		`data-media-policy="pause"`,
		`data-media-policy="autoplay"`,
		`media.pauseTitle`,
		`media.autoplayTitle`,
	}
	wantCopyPhrases := []string{
		`先暂停（推荐）`,
		`打开新页签先暂停视频，点击播放同步出声`,
		`自动播放`,
		`新页签需先点击页面才出声`,
	}

	i18nRaw, err := os.ReadFile(filepath.Join("..", "web", "admin", "i18n.js"))
	if err != nil {
		t.Fatalf("ReadFile(i18n.js): %v", err)
	}
	i18nSrc := string(i18nRaw)

	nodeBin := findNodeBinaryForTest()

	for _, rel := range []string{
		filepath.Join("..", "web", "admin", "views", "settings.js"),
		filepath.Join("..", "web", "admin", "views", "keys.js"),
	} {
		raw, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", rel, err)
		}
		src := string(raw)
		for _, tok := range wantViewTokens {
			if !strings.Contains(src, tok) {
				t.Fatalf("%s missing required UI/policy token %q", rel, tok)
			}
		}
		combined := src + "\n" + i18nSrc
		for _, phrase := range wantCopyPhrases {
			if !strings.Contains(combined, phrase) {
				t.Fatalf("%s (+ i18n.js) missing required UI/policy copy %q", rel, phrase)
			}
		}
		if nodeBin != "" {
			cmd := exec.Command(nodeBin, "--check", "--input-type=module")
			cmd.Stdin = bytes.NewReader(raw)
			if out, cErr := cmd.CombinedOutput(); cErr != nil {
				t.Fatalf("node --check failed on %s: %v\n%s", rel, cErr, string(out))
			}
		}
	}
}

func TestAdminViewsImmersiveAppMethodCardCopyAndESMCheck(t *testing.T) {
	wantViewTokens := []string{
		`data-method="fullscreen"`,
		`data-method="kiosk"`,
		`data-method="crop"`,
		`data-method="app"`,
		`method.appTitle`,
		`method.cropTitle`,
		`method.fullscreenTitle`,
		`method.kioskTitle`,
	}
	wantCopyPhrases := []string{
		`全屏隐栏`,
		`原生全屏，保留右键，有退出提示`,
		`Kiosk 全屏`,
		`无提示，禁用原生右键，切换需重建`,
		`窗口裁切`,
		`裁切顶栏，无提示，保留右键`,
		`应用窗口`,
		`独立无栏窗口，无提示，保留右键`,
		`全屏、裁切与新容器应用窗口零重建切换，进出 Kiosk 自动平滑重建`,
	}

	i18nRaw, err := os.ReadFile(filepath.Join("..", "web", "admin", "i18n.js"))
	if err != nil {
		t.Fatalf("ReadFile(i18n.js): %v", err)
	}
	i18nSrc := string(i18nRaw)

	nodeBin := findNodeBinaryForTest()

	for _, rel := range []string{
		filepath.Join("..", "web", "admin", "views", "settings.js"),
		filepath.Join("..", "web", "admin", "views", "keys.js"),
	} {
		raw, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", rel, err)
		}
		src := string(raw)
		for _, tok := range wantViewTokens {
			if !strings.Contains(src, tok) {
				t.Fatalf("%s missing required hidebar UI/policy token %q", rel, tok)
			}
		}
		combined := src + "\n" + i18nSrc
		for _, phrase := range wantCopyPhrases {
			if !strings.Contains(combined, phrase) {
				t.Fatalf("%s (+ i18n.js) missing required hidebar UI/policy copy %q", rel, phrase)
			}
		}
		if nodeBin != "" {
			cmd := exec.Command(nodeBin, "--check", "--input-type=module")
			cmd.Stdin = bytes.NewReader(raw)
			if out, cErr := cmd.CombinedOutput(); cErr != nil {
				t.Fatalf("node --check failed on %s: %v\n%s", rel, cErr, string(out))
			}
		}
	}
}

func isEmojiRune(r rune) bool {
	switch {
	case r >= 0x1F300 && r <= 0x1FAFF:
		return true
	case r >= 0x2600 && r <= 0x27BF:
		return true
	case r == 0xFE0F:
		return true
	default:
		return false
	}
}

func TestAdminV2ArchitectureThemeAuditRouteAndAntiSlopRedlines(t *testing.T) {
	adminBase := filepath.Join("..", "web", "admin")
	jsModules := []string{
		"app.js",
		"api.js",
		"i18n.js",
		"icons.js",
		filepath.Join("views", "overview.js"),
		filepath.Join("views", "keys.js"),
		filepath.Join("views", "probe.js"),
		filepath.Join("views", "settings.js"),
		filepath.Join("views", "audit.js"),
		filepath.Join("views", "about.js"),
	}
	allAdminFiles := append([]string{"index.html", "admin.css"}, jsModules...)

	nodeBin := findNodeBinaryForTest()
	fileContents := make(map[string]string, len(allAdminFiles))

	forbiddenColors := []string{
		"#000000",
		"#6366f1", "#4f46e5", "#4338ca", "#818cf8",
		"#8b5cf6", "#7c3aed", "#6d28d9", "#a78bfa",
		"indigo", "violet",
	}
	forbiddenEyebrows := []string{
		"POOL & LIFECYCLE",
		"PROBE & AUTH",
		"STREAM & QUALITY",
		"GOOGLE ACCOUNT & SYNC",
		"HARDENED",
	}

	for _, rel := range allAdminFiles {
		fullPath := filepath.Join(adminBase, rel)
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", fullPath, err)
		}
		src := string(raw)
		fileContents[rel] = src

		for idx, r := range src {
			if isEmojiRune(r) {
				t.Fatalf("%s contains forbidden Emoji rune U+%04X at byte %d", rel, r, idx)
			}
		}

		lower := strings.ToLower(src)
		for _, bad := range forbiddenColors {
			if strings.Contains(lower, bad) {
				t.Fatalf("%s contains forbidden color token %q", rel, bad)
			}
		}
		for _, badEyebrow := range forbiddenEyebrows {
			if strings.Contains(src, badEyebrow) {
				t.Fatalf("%s contains legacy uppercase eyebrow %q", rel, badEyebrow)
			}
		}
	}

	// 1. All 8 ESM modules must pass node --check --input-type=module
	for _, jsRel := range jsModules {
		raw := []byte(fileContents[jsRel])
		if nodeBin != "" {
			cmd := exec.Command(nodeBin, "--check", "--input-type=module")
			cmd.Stdin = bytes.NewReader(raw)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("node --check failed on %s: %v\n%s", jsRel, err, string(out))
			}
		}
		for _, nativeDialog := range []string{"window.alert(", "window.confirm(", "window.prompt("} {
			if strings.Contains(fileContents[jsRel], nativeDialog) {
				t.Fatalf("%s uses forbidden native dialog %s", jsRel, nativeDialog)
			}
		}
	}

	// 2. Verify 3-way theme (system / light / dark) across index.html, app.js, and admin.css
	for _, want := range []string{
		`data-theme-mode="system"`,
		`ange_chrome_admin_theme`,
		`prefers-color-scheme: dark`,
	} {
		if !strings.Contains(fileContents["index.html"], want) {
			t.Fatalf("index.html missing 3-way theme init token %q", want)
		}
	}
	if !strings.Contains(fileContents["icons.js"], "chevronDown:") {
		t.Fatal("icons.js missing chevronDown icon")
	}
	if !strings.Contains(fileContents["i18n.js"], `'nav.about': '关于'`) {
		t.Fatal("i18n.js missing 'nav.about': '关于' entry")
	}
	for _, want := range []string{
		`VALID_ROUTES = ['overview', 'keys', 'probe', 'settings', 'audit', 'about']`,
		`data-route="audit"`,
		`data-route="about"`,
		`<span>${t('nav.about')}</span>`,
		`#/audit`,
		`#/about`,
		`buildThemeDropdownHTML`,
		`side-foot-bar`,
		`theme-dd-trigger`,
		`theme-dd-menu`,
		`data-theme-mode-btn="system"`,
		`data-theme-mode-btn="light"`,
		`data-theme-mode-btn="dark"`,
		`prefers-color-scheme: dark`,
		`export function setTopbar`,
		`workspace-topbar`,
		`workspace-scroll`,
		`createPasswordInput`,
	} {
		// `#/audit` is routed via VALID_ROUTES + overview security baseline link; check app.js or overview.js
		if want == `#/audit` {
			if !strings.Contains(fileContents["app.js"], want) && !strings.Contains(fileContents[filepath.Join("views", "overview.js")], want) {
				t.Fatalf("admin frontend missing %q route reference", want)
			}
			continue
		}
		if !strings.Contains(fileContents["app.js"], want) {
			t.Fatalf("app.js missing required v2 shell/theme/route token %q", want)
		}
	}
	if strings.Contains(fileContents["app.js"], "buildThemeSegmentedHTML") || strings.Contains(fileContents["app.js"], "theme-seg") {
		t.Fatal("app.js must not retain legacy .theme-seg segmented theme bar")
	}

	// 3. Verify CSS fixed two-pane layout, single-line brand-name nowrap, sticky 56px topbar, and calibrated Teal tokens
	cssLower := strings.ToLower(fileContents["admin.css"])
	for _, wantCSS := range []string{
		"color-scheme: light",
		"color-scheme: dark",
		"#0f766e",
		"#2dd4bf",
		".brand-name",
		"white-space: nowrap",
		".console-layout",
		"height: 100dvh",
		".workspace-topbar",
		"height: 56px",
		".icon-btn.topbar-menu-btn",
		"input[type=\"checkbox\"]",
		"input[type=\"radio\"]",
		"accent-color: var(--accent)",
		".key-meta-row",
		".key-secret-row",
		".key-title-inline",
		".key-cred-row",
		".cred-prefix",
		".secret-line",
		".secret-dot",
		"width: 1ch",
		".side-foot-bar",
		"justify-content: space-between",
		".theme-dd",
		".theme-dd-trigger",
		".theme-dd-menu",
		"--page-max-width: 1160px",
		"--page-pad-y: 24px",
		"--page-pad-x: 32px",
		"--card-gap: 16px",
		"--card-pad-y: 18px",
		"--card-pad-x: 20px",
		"--card-pad: var(--card-pad-y) var(--card-pad-x)",
		"--card-head-pad: 14px var(--card-pad-x)",
		"scrollbar-gutter: stable",
	} {
		if !strings.Contains(cssLower, wantCSS) {
			t.Fatalf("admin.css missing required v2 layout/theme rule %q", wantCSS)
		}
	}
	if strings.Contains(cssLower, ".secret-pill") {
		t.Fatal("admin.css must not retain boxed .secret-pill card styling")
	}
	if strings.Contains(cssLower, ".theme-seg") {
		t.Fatal("admin.css must not retain legacy .theme-seg segmented bar styling")
	}
	if strings.Contains(cssLower, "is-narrow") || strings.Contains(fileContents["app.js"], "is-narrow") {
		t.Fatal("admin layout must keep a globally unified max-width and must not retain .is-narrow overrides")
	}

	// 4. Verify all 5 views mount into persistent topbar via setTopbar, plus Eye reveal & independent audit view
	for _, viewRel := range []string{
		filepath.Join("views", "overview.js"),
		filepath.Join("views", "keys.js"),
		filepath.Join("views", "probe.js"),
		filepath.Join("views", "settings.js"),
		filepath.Join("views", "audit.js"),
		filepath.Join("views", "about.js"),
	} {
		if !strings.Contains(fileContents[viewRel], "setTopbar(") {
			t.Fatalf("%s does not wire persistent topbar via setTopbar()", viewRel)
		}
	}
	keysSrc := fileContents[filepath.Join("views", "keys.js")]
	for _, wantKeys := range []string{
		`export function buildExactMaskedSecret`,
		`export function formatServiceBaseUrl`,
		`export function resolveSnippetEndpointMeta`,
		`resolveServiceBaseUrl`,
		`key-meta-row`,
		`key-secret-row`,
		`key-secret-cell`,
		`key-title-inline`,
		`key-cred-row`,
		`cred-prefix`,
		`keys.urlPrefix`,
		`keys.apiKeyPrefix`,
		`keys.copyUrlTitle`,
		`keys.copiedUrlToast`,
		`secret-line`,
		`secret-dot`,
		`api.revealKey(`,
		`data-countdown-for`,
		`/api/v1/tickets`,
		`/api/v1/probe`,
	} {
		if !strings.Contains(keysSrc, wantKeys) {
			t.Fatalf("views/keys.js missing required secret/snippet token %q", wantKeys)
		}
	}
	for _, unwantedKeys := range []string{`<th>密钥</th>`, `secret-pill`, `key-secret-cell nowrap`} {
		if strings.Contains(keysSrc, unwantedKeys) {
			t.Fatalf("views/keys.js must not contain legacy %q", unwantedKeys)
		}
	}
	if nodeBin != "" {
		keysModuleAbs, absErr := filepath.Abs(filepath.Join(adminBase, "views", "keys.js"))
		if absErr != nil {
			t.Fatalf("filepath.Abs(keys.js): %v", absErr)
		}
		i18nModuleAbs, i18nErr := filepath.Abs(filepath.Join(adminBase, "i18n.js"))
		if i18nErr != nil {
			t.Fatalf("filepath.Abs(i18n.js): %v", i18nErr)
		}
		parityScript := `
import assert from 'node:assert';
import { pathToFileURL } from 'node:url';
const mod = await import(pathToFileURL(process.env.KEYS_JS_PATH).href);
const i18n = await import(pathToFileURL(process.env.I18N_JS_PATH).href);
const m47 = mod.buildExactMaskedSecret('agc_AbCd', '9xYz', 'agc_AbCd••••••••9xYz', 47);
assert.strictEqual(m47.totalLen, 47);
assert.strictEqual(m47.hiddenCount, 35);
assert.strictEqual([...m47.text].length, 47);
const mEnv = mod.buildExactMaskedSecret('agc_env_', 'ef01', 'agc_env_••••••••ef01', 38);
assert.strictEqual(mEnv.totalLen, 38);
assert.strictEqual(mEnv.hiddenCount, 26);
assert.strictEqual([...mEnv.text].length, 38);
const mShort = mod.buildExactMaskedSecret('abcd', '', 'abcd••••••••', 4);
assert.strictEqual(mShort.totalLen, 4);
assert.strictEqual([...mShort.text].length, 4);

const pubLanConfigured = ['https:', '', '192.168.3.21:8443', ''].join('/');
const domainNonStdOrigin = ['https:', '', 'test-chrome.ok1248.cn:4433', ''].join('/');
const pubDomainConfigured = ['https:', '', 'chrome.ange.invalid:4433', ''].join('/');
const lanSample = ['http:', '', '192.168.1.20:8080', ''].join('/');
// 1. Both configuredPublicUrl and currentOrigin present -> always return currentOrigin (stripped of trailing /)
assert.strictEqual(mod.formatServiceBaseUrl(pubLanConfigured, domainNonStdOrigin), ['https:', '', 'test-chrome.ok1248.cn:4433'].join('/'));
// 2. Address bar is LAN IP while another publicUrl is configured -> always return currentOrigin LAN IP
assert.strictEqual(mod.formatServiceBaseUrl(pubDomainConfigured, pubLanConfigured), ['https:', '', '192.168.3.21:8443'].join('/'));
assert.strictEqual(mod.formatServiceBaseUrl('', lanSample), ['http:', '', '192.168.1.20:8080'].join('/'));
// 3. Only when currentOrigin is empty -> fall back to configuredPublicUrl (stripped of trailing ///)
assert.strictEqual(mod.formatServiceBaseUrl(pubDomainConfigured + '//', ''), ['https:', '', 'chrome.ange.invalid:4433'].join('/'));
assert.strictEqual(mod.formatServiceBaseUrl(pubDomainConfigured, '   '), ['https:', '', 'chrome.ange.invalid:4433'].join('/'));
assert.strictEqual(mod.formatServiceBaseUrl('', ''), '');
assert.ok(!mod.formatServiceBaseUrl(pubLanConfigured, domainNonStdOrigin).endsWith('/api'));
const metaDomain = mod.resolveSnippetEndpointMeta(mod.formatServiceBaseUrl(pubLanConfigured, domainNonStdOrigin), domainNonStdOrigin, 'test-chrome.ok1248.cn:4433');
assert.strictEqual(metaDomain.origin, ['https:', '', 'test-chrome.ok1248.cn:4433'].join('/'));
assert.strictEqual(metaDomain.host, 'test-chrome.ok1248.cn:4433');
const metaFallback = mod.resolveSnippetEndpointMeta('not a url', lanSample, '192.168.1.20:8080');
assert.strictEqual(metaFallback.origin, ['http:', '', '192.168.1.20:8080'].join('/'));
assert.strictEqual(metaFallback.host, '192.168.1.20:8080');

i18n.setLangMode('zh-CN', false);
assert.strictEqual(i18n.t('keys.urlPrefix'), 'URL:');
assert.strictEqual(i18n.t('keys.apiKeyPrefix'), 'API Key:');
assert.strictEqual(i18n.t('keys.copyUrlTitle'), '复制服务地址');
assert.strictEqual(i18n.t('keys.copiedUrlToast'), '已复制服务地址');
i18n.setLangMode('zh-TW', false);
assert.strictEqual(i18n.t('keys.urlPrefix'), 'URL:');
assert.strictEqual(i18n.t('keys.apiKeyPrefix'), 'API Key:');
assert.strictEqual(i18n.t('keys.copyUrlTitle'), '複製服務位址');
assert.strictEqual(i18n.t('keys.copiedUrlToast'), '已複製服務位址');
i18n.setLangMode('en', false);
assert.strictEqual(i18n.t('keys.urlPrefix'), 'URL:');
assert.strictEqual(i18n.t('keys.apiKeyPrefix'), 'API Key:');
assert.strictEqual(i18n.t('keys.copyUrlTitle'), 'Copy service URL');
assert.strictEqual(i18n.t('keys.copiedUrlToast'), 'Copied service URL');
`
		cmd := exec.Command(nodeBin, "--input-type=module", "-e", parityScript)
		cmd.Env = append(os.Environ(), "KEYS_JS_PATH="+keysModuleAbs, "I18N_JS_PATH="+i18nModuleAbs)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("buildExactMaskedSecret & serviceBaseUrl Node verification failed: %v\n%s", runErr, string(out))
		}
	}
	settingsSrc := fileContents[filepath.Join("views", "settings.js")]
	if !strings.Contains(settingsSrc, "PUBLIC_URL=${publicUrlVal}") {
		t.Fatal("views/settings.js missing optional PUBLIC_URL display in #st-readonly-env")
	}
	auditSrc := fileContents[filepath.Join("views", "audit.js")]
	if !strings.Contains(auditSrc, `api.listAudit(`) {
		t.Fatal("views/audit.js missing api.listAudit(")
	}
	auditCombined := auditSrc + "\n" + fileContents["i18n.js"]
	for _, wantAudit := range []string{
		`导出 JSON`,
		`登录认证`,
		`API 密钥`,
		`工作区`,
		`系统设置`,
	} {
		if !strings.Contains(auditCombined, wantAudit) {
			t.Fatalf("views/audit.js (+ i18n.js) missing required audit feature %q", wantAudit)
		}
	}
	aboutSrc := fileContents[filepath.Join("views", "about.js")]
	aboutCombined := aboutSrc + "\n" + fileContents["i18n.js"]
	for _, wantAbout := range []string{
		`export function renderAboutView`,
		`AnGe-Panel`,
		`官方推荐联动`,
		`https://panel.angeworld.cc`,
		`https://github.com/liandu2024/AnGe-Panel`,
		`https://github.com/liandu2024/AnGe-Chrome`,
		`https://github.com/liandu2024/AnGe-Chrome/releases`,
		`https://www.youtube.com/@Ange-Digital-Life`,
		`https://t.me/angeworld2024`,
		`https://blog.angeworld.cc/market`,
		`Open-Box`,
		`https://github.com/liandu2024/Open-Box`,
		`OPENDOOR`,
		`https://ai.opendoor.sbs`,
		`DownMan`,
		`https://downman.sbs`,
		`TOPIP`,
		`https://topip.sbs`,
		`/admin/api/about/site-icon/`,
		`iconKey: 'openbox'`,
		`iconKey: 'opendoor'`,
		`iconKey: 'downman'`,
		`iconKey: 'topip'`,
		`iconKey: 'market'`,
		`about-site-favicon`,
		`#2396ED`,
		`ag-stream-bg`,
		`ag-gw-shield`,
		`#FF0000`,
		`#2AABEE`,
		`rel="noopener noreferrer"`,
		`rel = 'noopener noreferrer'`,
		`开源许可声明`,
	} {
		targetSrc := aboutSrc
		if wantAbout == `官方推荐联动` || wantAbout == `开源许可声明` {
			targetSrc = aboutCombined
		}
		if !strings.Contains(targetSrc, wantAbout) {
			t.Fatalf("views/about.js (+ i18n.js) missing required ecosystem/promo token %q", wantAbout)
		}
	}
	if strings.Contains(aboutSrc, "https://open-box.sbs") {
		t.Fatal("views/about.js Open-Box card link must point to GitHub repository https://github.com/liandu2024/Open-Box")
	}
	// Verify About view GitHub buttons & community links layout updates
	if !strings.Contains(aboutSrc, `class="btn about-release-btn" href="${ANGE_CHROME_REPO_URL}"`) ||
		!strings.Contains(aboutSrc, `t('about.githubRepoBtn')`) ||
		!strings.Contains(fileContents["i18n.js"], `'about.githubRepoBtn': 'GitHub 仓库'`) {
		t.Fatal("views/about.js hero button must link to ANGE_CHROME_REPO_URL with GitHub icon and 'GitHub 仓库' label")
	}
	if !strings.Contains(aboutSrc, `href="${ANGE_PANEL_REPO_URL}" target="_blank" rel="noopener noreferrer">`+"\n            ${BRAND_GITHUB_COLOR_SVG}\n            <span>GitHub</span>") {
		t.Fatal("views/about.js AnGe-Panel GitHub button must include BRAND_GITHUB_COLOR_SVG icon")
	}
	if strings.Contains(aboutSrc, `{ label: 'GitHub', href: ANGE_CHROME_REPO_URL`) {
		t.Fatal("views/about.js communityLinks must remove the duplicate GitHub chip")
	}
	// Verify .select dropdown chevron keeps safe right-edge padding without background shorthand overriding background-image
	cssSrc := fileContents["admin.css"]
	for _, wantCSS := range []string{
		"appearance: none;",
		"padding-right: 34px;",
		"background-position: right 12px center;",
		"background-color: var(--surface);",
		"background-color: var(--surface-well);",
	} {
		if !strings.Contains(cssSrc, wantCSS) {
			t.Fatalf("admin.css missing required .select safe-margin style %q", wantCSS)
		}
	}

	// 5. Verify HTTP serving of audit.js via both /admin/views/audit.js and /admin/assets/views/audit.js
	st, err := store.Open(store.Options{
		DataDir:       t.TempDir(),
		EnvAPISecret:  strings.Repeat("K", 32),
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	drv := fakeShellDriver{}
	ctrl := &fakeTabController{}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: false}, drv, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   50 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()

	px, err := proxy.New(drv, proxy.Hooks{})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config: &config.Config{
			SessionTTL:     time.Hour,
			WakingTimeout:  5 * time.Second,
			InsecureCookie: true,
			APISecret:      strings.Repeat("K", 32),
		},
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
		Store:     st,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	gw := testpipe.NewServer(srv)
	defer gw.Close()
	cli := gw.Client()

	for _, tc := range []struct {
		path       string
		wantExport string
	}{
		{"/admin/views/audit.js", "renderAuditView"},
		{"/admin/assets/views/audit.js", "renderAuditView"},
		{"/admin/views/about.js", "renderAboutView"},
		{"/admin/assets/views/about.js", "renderAboutView"},
	} {
		resp, err := cli.Get(gw.BaseURL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d, want 200", tc.path, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "javascript") {
			t.Fatalf("GET %s Content-Type=%q, want javascript", tc.path, ct)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("GET %s Cache-Control=%q, want no-store", tc.path, cc)
		}
		if xfo := resp.Header.Get("X-Frame-Options"); xfo != "DENY" {
			t.Fatalf("GET %s X-Frame-Options=%q, want DENY", tc.path, xfo)
		}
		if !strings.Contains(string(body), tc.wantExport) {
			t.Fatalf("GET %s missing %s export", tc.path, tc.wantExport)
		}
	}
}

func TestAdminAboutSiteIconsAllowlistSVGPriorityCacheAndCSPSandbox(t *testing.T) {
	// Verify Fake-IP (198.18.0.0/15) is permitted while loopback, RFC1918, and cloud metadata IPs are blocked
	if !isAllowedAboutIconRemoteIP(net.ParseIP("198.18.0.25")) || !isAllowedAboutIconRemoteIP(net.ParseIP("198.19.255.1")) {
		t.Fatal("expected Fake-IP 198.18.0.0/15 to be allowed for transparent proxy compatibility")
	}
	for _, blockedIP := range []string{"127.0.0.1", "10.0.0.1", "192.168.1.1", "169.254.169.254", "::1"} {
		if isAllowedAboutIconRemoteIP(net.ParseIP(blockedIP)) {
			t.Fatalf("expected non-public IP %s to be blocked", blockedIP)
		}
	}
	// Verify canonical production allowlist contains all 5 ecosystem targets (and openbox probes https://open-box.sbs)
	for _, k := range []string{"openbox", "opendoor", "downman", "topip", "market"} {
		if aboutEcosystemSiteTargets[k] == "" {
			t.Fatalf("missing production allowlist target for %q", k)
		}
	}
	if aboutEcosystemSiteTargets["openbox"] != "https://open-box.sbs" {
		t.Fatalf("openbox icon source = %q, want https://open-box.sbs", aboutEcosystemSiteTargets["openbox"])
	}

	var upstreamHits atomic.Int32
	const cleanSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><circle cx="16" cy="16" r="14" fill="#0F766E"/></svg>`
	minimalPNG := []byte{
		0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
	}
	minimalICO := []byte{0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x10, 0x10}

	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		switch r.URL.Path {
		case "/topip-home":
			// Lists .ico BEFORE .svg; resolver MUST still prioritize .svg!
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<!doctype html><html><head>
				<link rel="shortcut icon" href="/legacy.ico" type="image/x-icon">
				<link rel="icon" href="/brand/icon.svg">
			</head><body>topip</body></html>`)
		case "/legacy.ico":
			w.Header().Set("Content-Type", "image/x-icon")
			_, _ = w.Write(minimalICO)
		case "/brand/icon.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = io.WriteString(w, cleanSVG)
		case "/guarded-home":
			// First SVG contains <script> (must be rejected!), root /favicon.svg returns SPA HTML fallback (must be rejected!), PNG link succeeds!
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<html><head>
				<link rel="icon" href="/evil.svg" type="image/svg+xml">
				<link rel="apple-touch-icon" href="/good.png">
			</head></html>`)
		case "/evil.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
		case "/favicon.svg":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<!DOCTYPE html><html><body>SPA 404 fallback with <svg></svg></body></html>`)
		case "/good.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(minimalPNG)
		case "/badonly-home":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<html><head><link rel="icon" href="/evil.svg"></head></html>`)
		case "/favicon.ico":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<html>not an icon</html>`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	st, err := store.Open(store.Options{
		DataDir:       t.TempDir(),
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	drv := fakeShellDriver{}
	ctrl := &fakeTabController{}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: false}, drv, ctrl, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   50 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()

	px, err := proxy.New(drv, proxy.Hooks{})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config: &config.Config{
			SessionTTL:     time.Hour,
			WakingTimeout:  5 * time.Second,
			InsecureCookie: true,
		},
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
		Store:     st,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	srv.aboutIcons.setHTTPClientForTest(upstream.Client())
	srv.aboutIcons.setTargetsForTest(map[string]string{
		"topip":   upstream.BaseURL + "/topip-home",
		"openbox": upstream.BaseURL + "/guarded-home",
		"badonly": upstream.BaseURL + "/badonly-home",
	})

	gw := testpipe.NewServer(srv)
	defer gw.Close()
	cli := gw.Client()

	// 1. Setup admin password to obtain authenticated admin session cookie
	setupReq, _ := http.NewRequest(http.MethodPost, gw.BaseURL+"/admin/api/setup", strings.NewReader(`{"password":"SiteIcon-Admin-2026!"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	setupReq.Header.Set(AdminCSRFHeader, "1")
	setupResp, err := cli.Do(setupReq)
	if err != nil {
		t.Fatalf("POST /admin/api/setup: %v", err)
	}
	_ = setupResp.Body.Close()
	var adminCookie *http.Cookie
	for _, c := range setupResp.Cookies() {
		if c.Name == auth.AdminCookieName {
			adminCookie = c
		}
	}
	if adminCookie == nil {
		t.Fatal("missing adminCookie")
	}

	doIconReq := func(method, key string, cookie *http.Cookie) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, gw.BaseURL+"/admin/api/about/site-icon/"+key, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if method == http.MethodPost {
			req.Header.Set(AdminCSRFHeader, "1")
		}
		resp, rErr := cli.Do(req)
		if rErr != nil {
			t.Fatalf("%s site-icon/%s: %v", method, key, rErr)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, b
	}

	// 2. Unauthenticated request -> 401
	unauthResp, _ := doIconReq(http.MethodGet, "topip", nil)
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated site-icon status=%d, want 401", unauthResp.StatusCode)
	}

	// 3. Disallowed HTTP method -> 405
	postResp, _ := doIconReq(http.MethodPost, "topip", adminCookie)
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST site-icon status=%d, want 405", postResp.StatusCode)
	}

	// 4. Unknown key outside allowlist -> 404 (zero upstream requests)
	hitsBefore := upstreamHits.Load()
	unknownResp, _ := doIconReq(http.MethodGet, "unknown", adminCookie)
	if unknownResp.StatusCode != http.StatusNotFound || upstreamHits.Load() != hitsBefore {
		t.Fatalf("unknown site-icon status=%d hits=%d, want 404 with 0 upstream hits", unknownResp.StatusCode, upstreamHits.Load()-hitsBefore)
	}

	// 5. SVG priority over .ico + strict sandbox CSP headers + in-memory cache hit
	svgResp, svgBytes := doIconReq(http.MethodGet, "topip", adminCookie)
	if svgResp.StatusCode != http.StatusOK || string(svgBytes) != cleanSVG {
		t.Fatalf("topip SVG status=%d body=%q, want 200 & cleanSVG", svgResp.StatusCode, string(svgBytes))
	}
	if ct := svgResp.Header.Get("Content-Type"); ct != "image/svg+xml; charset=utf-8" {
		t.Fatalf("SVG Content-Type = %q, want image/svg+xml; charset=utf-8", ct)
	}
	if xcto := svgResp.Header.Get("X-Content-Type-Options"); xcto != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", xcto)
	}
	if cc := svgResp.Header.Get("Cache-Control"); cc != "private, max-age=3600" {
		t.Fatalf("Cache-Control = %q, want private, max-age=3600", cc)
	}
	if csp := svgResp.Header.Get("Content-Security-Policy"); csp != aboutSiteIconSVGCSP {
		t.Fatalf("SVG CSP = %q, want %q", csp, aboutSiteIconSVGCSP)
	}

	hitsAfterFirst := upstreamHits.Load()
	svgCachedResp, svgCachedBytes := doIconReq(http.MethodGet, "topip", adminCookie)
	if svgCachedResp.StatusCode != http.StatusOK || string(svgCachedBytes) != cleanSVG || upstreamHits.Load() != hitsAfterFirst {
		t.Fatalf("expected cached SVG response with 0 extra upstream requests, got status=%d extraHits=%d", svgCachedResp.StatusCode, upstreamHits.Load()-hitsAfterFirst)
	}

	// 6. Rejects <script> SVG and SPA HTML fallback at /favicon.svg, falling back to valid PNG
	pngResp, pngBytes := doIconReq(http.MethodGet, "openbox", adminCookie)
	if pngResp.StatusCode != http.StatusOK || !bytes.Equal(pngBytes, minimalPNG) || pngResp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("expected openbox fallback to valid PNG after rejecting script-SVG & HTML, got status=%d ct=%q", pngResp.StatusCode, pngResp.Header.Get("Content-Type"))
	}

	// 7. Rejects target with only script-SVG & HTML error responses -> 502 + negative cache
	badResp, _ := doIconReq(http.MethodGet, "badonly", adminCookie)
	if badResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 when all icon candidates are invalid/unsafe, got %d", badResp.StatusCode)
	}
}

func TestVerifyAdminCSRFTrustedForwardedHostAndNonStandardPort(t *testing.T) {
	newCSRFReq := func(host string, headers map[string]string) *http.Request {
		req, err := http.NewRequest(http.MethodPost, buildTestURL("http", "://", host, "/admin/api/keys"), nil)
		if err != nil {
			t.Fatalf("http.NewRequest: %v", err)
		}
		req.Host = host
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		return req
	}

	nonStdHost := "test-chrome.ok1248.cn:4433"
	strippedHost := "test-chrome.ok1248.cn"
	nonStdOrigin := buildTestURL("https", "://", nonStdHost, "")
	nonStdReferer := buildTestURL("https", "://", nonStdHost, "/admin")
	evilOrigin := buildTestURL("https", "://", "evil.invalid:4433", "")

	// 1. TrustProxy=true accepts Origin & Referer matching X-Forwarded-Host (including :4433 and multi-hop CSV first host)
	for _, tc := range []struct {
		name    string
		host    string
		trust   bool
		headers map[string]string
		wantOK  bool
		wantErr string
	}{
		{
			name:  "trustProxy=true allows non-standard port Origin via X-Forwarded-Host when proxy sends Host $host",
			host:  strippedHost,
			trust: true,
			headers: map[string]string{
				AdminCSRFHeader:    "1",
				"X-Forwarded-Host": nonStdHost,
				"Origin":           nonStdOrigin,
			},
			wantOK: true,
		},
		{
			name:  "trustProxy=true allows first entry of comma-separated X-Forwarded-Host for Origin",
			host:  "127.0.0.1:8088",
			trust: true,
			headers: map[string]string{
				AdminCSRFHeader:    "1",
				"X-Forwarded-Host": nonStdHost + ", internal-proxy.local:8080",
				"Origin":           nonStdOrigin,
			},
			wantOK: true,
		},
		{
			name:  "trustProxy=true allows first entry of comma-separated X-Forwarded-Host for Referer",
			host:  strippedHost,
			trust: true,
			headers: map[string]string{
				AdminCSRFHeader:    "1",
				"X-Forwarded-Host": nonStdHost + ", internal-proxy.local:8080",
				"Referer":          nonStdReferer,
			},
			wantOK: true,
		},
		{
			name:  "trustProxy=true rejects non-first entry in comma-separated X-Forwarded-Host",
			host:  strippedHost,
			trust: true,
			headers: map[string]string{
				AdminCSRFHeader:    "1",
				"X-Forwarded-Host": nonStdHost + ", internal-proxy.local:8080",
				"Origin":           buildTestURL("https", "://", "internal-proxy.local:8080", ""),
			},
			wantOK:  false,
			wantErr: "csrf_origin_mismatch",
		},
		{
			name:  "trustProxy=true still rejects cross-site Origin",
			host:  strippedHost,
			trust: true,
			headers: map[string]string{
				AdminCSRFHeader:    "1",
				"X-Forwarded-Host": nonStdHost,
				"Origin":           evilOrigin,
			},
			wantOK:  false,
			wantErr: "csrf_origin_mismatch",
		},
		{
			name:  "trustProxy=false rejects Origin that only matches X-Forwarded-Host",
			host:  "127.0.0.1:8088",
			trust: false,
			headers: map[string]string{
				AdminCSRFHeader:    "1",
				"X-Forwarded-Host": nonStdHost,
				"Origin":           nonStdOrigin,
			},
			wantOK:  false,
			wantErr: "csrf_origin_mismatch",
		},
		{
			name:  "trustProxy=false rejects Referer that only matches X-Forwarded-Host",
			host:  "127.0.0.1:8088",
			trust: false,
			headers: map[string]string{
				AdminCSRFHeader:    "1",
				"X-Forwarded-Host": nonStdHost,
				"Referer":          nonStdReferer,
			},
			wantOK:  false,
			wantErr: "csrf_referer_mismatch",
		},
		{
			name:  "trustProxy=false still accepts Origin matching r.Host",
			host:  "192.168.3.21:8443",
			trust: false,
			headers: map[string]string{
				AdminCSRFHeader: "1",
				"Origin":        buildTestURL("https", "://", "192.168.3.21:8443", ""),
			},
			wantOK: true,
		},
	} {
		code, _, ok := verifyAdminCSRF(newCSRFReq(tc.host, tc.headers), tc.trust)
		if ok != tc.wantOK || code != tc.wantErr {
			t.Fatalf("%s: got (code=%q, ok=%v), want (code=%q, ok=%v)", tc.name, code, ok, tc.wantErr, tc.wantOK)
		}
	}

	// 2. End-to-end HTTP integration through Server with TrustProxy=true vs TrustProxy=false
	runEndToEnd := func(trustProxy bool) int {
		st, err := store.Open(store.Options{
			DataDir:       t.TempDir(),
			FlushInterval: time.Hour,
		})
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer st.Close()

		drv := fakeShellDriver{}
		ctrl := &fakeTabController{}
		mgr := lifecycle.NewManager(&fakeShellDocker{running: false}, drv, ctrl, lifecycle.Options{
			TargetContainer: "ange-chrome-browser",
			ProbeInterval:   50 * time.Millisecond,
			IdleCheckTick:   time.Hour,
		})
		defer mgr.Close()

		px, err := proxy.New(drv, proxy.Hooks{})
		if err != nil {
			t.Fatalf("proxy.New: %v", err)
		}
		srv, err := New(Dependencies{
			Config: &config.Config{
				SessionTTL:     time.Hour,
				WakingTimeout:  5 * time.Second,
				TrustProxy:     trustProxy,
				InsecureCookie: true,
			},
			Driver:    drv,
			Lifecycle: mgr,
			Proxy:     px,
			CDP:       ctrl,
			Store:     st,
		})
		if err != nil {
			t.Fatalf("server.New: %v", err)
		}
		gw := testpipe.NewServer(srv)
		defer gw.Close()

		req, _ := http.NewRequest(http.MethodPost, gw.BaseURL+"/admin/api/setup", strings.NewReader(`{"password":"ProxyPort-Admin-2026!"}`))
		req.Host = strippedHost
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(AdminCSRFHeader, "1")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", nonStdHost)
		req.Header.Set("Origin", nonStdOrigin)
		resp, err := gw.Client().Do(req)
		if err != nil {
			t.Fatalf("POST /admin/api/setup (trustProxy=%v): %v", trustProxy, err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if got := runEndToEnd(true); got != http.StatusOK {
		t.Fatalf("TrustProxy=true POST /admin/api/setup via X-Forwarded-Host %s status=%d, want 200", nonStdHost, got)
	}
	if got := runEndToEnd(false); got != http.StatusForbidden {
		t.Fatalf("TrustProxy=false POST /admin/api/setup with mismatched r.Host and spoofed X-Forwarded-Host status=%d, want 403", got)
	}
}
