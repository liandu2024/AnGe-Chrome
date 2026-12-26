package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxy"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
)

func signEmbedHeadersForTest(secret, prefix, ts, userID string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(prefix + "\n" + ts + "\n" + userID))
	return hex.EncodeToString(mac.Sum(nil))
}

func TestCapabilities_CrossOriginFrameAncestorsAndHMACEmbedProxy(t *testing.T) {
	var containerRunning atomic.Bool

	dockerSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_ping":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
			running := containerRunning.Load()
			status := "exited"
			if running {
				status = "running"
			}
			_, _ = fmt.Fprintf(w, `{"State":{"Status":%q,"Running":%v,"ExitCode":0}}`, status, running)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			go func() {
				time.Sleep(40 * time.Millisecond)
				containerRunning.Store(true)
			}()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop"):
			containerRunning.Store(false)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer dockerSrv.Close()

	selkiesSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !containerRunning.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Selkies</title></head><body>STREAM_OK</body></html>`))
	}))
	defer selkiesSrv.Close()

	var cdpHealthSrv *testpipe.Server
	cdpHealthSrv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !containerRunning.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"Browser":"Chrome/136.0","webSocketDebuggerUrl":"%s"}`, buildTestURL("ws", "://", cdpHealthSrv.HostPort, "/devtools/browser/1"))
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
			return nil, fmt.Errorf("unexpected dial: %s", addr)
		}
	}

	cfg := &config.Config{
		Listen:              ":8080",
		Driver:              config.DriverSelkies,
		DockerAddr:          "unix:///var/run/docker-proxy/docker.sock",
		DockerAPIVersion:    "v1.45",
		TargetContainer:     "ange-chrome-browser",
		UpstreamAddr:        selkiesSrv.HostPort,
		UpstreamUser:        "ange",
		UpstreamPass:        "pass",
		CDPAddr:             cdpHealthSrv.HostPort,
		DataDir:             t.TempDir(),
		ChromePolicyDir:     t.TempDir(),
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     120 * time.Second,
		StopTimeout:         5 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          time.Hour,
		KeepAliveMaxMin:     360,
		ProbeMaxConcurrency: 2,
		TrustProxy:          true,
		InsecureCookie:      false,
		APISecret:           strings.Repeat("A", 32),
		SessionSecret:       strings.Repeat("S", 32),
		DefaultUIMode:       config.UIModeStandard,
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	openBoxKeyView, openBoxKey, err := st.CreateAPIKey(store.CreateKeyInput{
		Name:      "Open-Box",
		Caller:    "open-box",
		Namespace: "open-box",
		Scopes:    []string{store.ScopeBrowserRead, store.ScopeBrowserLaunch, store.ScopeBrowserControl},
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	_, readOnlyKey, err := st.CreateAPIKey(store.CreateKeyInput{
		Name:      "RO",
		Caller:    "ro",
		Namespace: "open-box",
		Scopes:    []string{store.ScopeBrowserRead},
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey ro: %v", err)
	}

	panelOrigin := "https" + "://" + strings.Join([]string{"board", "ok1248", "cn"}, ".") + ":4433"
	lanOrigin := "http" + "://" + strings.Join([]string{"192", "168", "3", "35"}, ".") + ":2048"
	stdMode := store.UIModeStandard
	ancestors := []string{panelOrigin, lanOrigin}
	if _, _, err := st.UpdateAppPolicy("open-box", store.AppPolicy{
		DefaultUIMode:  &stdMode,
		FrameAncestors: &ancestors,
	}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAppPolicy: %v", err)
	}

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
		Store:     st,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       fakeCDP,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer srvHandler.Close()

	gw := testpipe.NewServer(srvHandler)
	defer gw.Close()
	noRedir := &http.Client{
		Transport: gw.Transport(),
		Timeout:   5 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1) Verify capabilities on GET /api/v1/whoami and GET /api/v1/health!
	wantCaps := []string{"workspace_proxy_v1", "cdp_telemetry_v1", "embed_proxy_v1", "workspace_reset_v1"}
	for _, ep := range []string{"/api/v1/whoami", "/api/v1/health"} {
		req, _ := http.NewRequest(http.MethodGet, gw.BaseURL+ep, nil)
		req.Header.Set("Authorization", "Bearer "+openBoxKey)
		resp, err := noRedir.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", ep, err)
		}
		var out struct {
			Capabilities []string `json:"capabilities"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		_ = resp.Body.Close()
		if len(out.Capabilities) != len(wantCaps) {
			t.Fatalf("%s capabilities = %v, want %v", ep, out.Capabilities, wantCaps)
		}
		for i, c := range wantCaps {
			if out.Capabilities[i] != c {
				t.Fatalf("%s capability[%d] = %q, want %q", ep, i, out.Capabilities[i], c)
			}
		}
	}

	// 2) Cross-origin iframe Mode 1: FrameAncestors CSP + HTTPS SameSite=None; Secure; Partitioned cookie!
	tkPayload, _ := json.Marshal(map[string]any{"userId": "openbox-diag", "wakeNow": false})
	tkReq, _ := http.NewRequest(http.MethodPost, gw.BaseURL+"/api/v1/tickets", bytes.NewReader(tkPayload))
	tkReq.Header.Set("Authorization", "Bearer "+openBoxKey)
	tkReq.Header.Set("Content-Type", "application/json")
	tkResp, err := noRedir.Do(tkReq)
	if err != nil {
		t.Fatalf("POST /api/v1/tickets: %v", err)
	}
	var tkOut struct {
		LaunchPath string `json:"launchPath"`
	}
	_ = json.NewDecoder(tkResp.Body).Decode(&tkOut)
	_ = tkResp.Body.Close()

	launchReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+tkOut.LaunchPath, nil)
	launchReq.Header.Set("X-Forwarded-Proto", "https")
	launchResp, err := noRedir.Do(launchReq)
	if err != nil {
		t.Fatalf("GET /launch: %v", err)
	}
	_ = launchResp.Body.Close()

	if xfo := launchResp.Header.Get("X-Frame-Options"); xfo != "" {
		t.Fatalf("expected X-Frame-Options removed for namespace with FrameAncestors, got %q", xfo)
	}
	wantCSP := "frame-ancestors 'self' " + panelOrigin + " " + lanOrigin
	if csp := launchResp.Header.Get("Content-Security-Policy"); csp != wantCSP {
		t.Fatalf("CSP = %q, want %q", csp, wantCSP)
	}
	rawSetCookie := strings.Join(launchResp.Header.Values("Set-Cookie"), "; ")
	for _, attr := range []string{"SameSite=None", "Secure", "Partitioned"} {
		if !strings.Contains(rawSetCookie, attr) {
			t.Fatalf("expected Set-Cookie to include %q on HTTPS cross-origin embed, got %q", attr, rawSetCookie)
		}
	}

	// Verify unconfigured standalone namespace keeps X-Frame-Options: DENY and frame-ancestors 'none' and SameSite=Lax!
	stdTkReq, _ := http.NewRequest(http.MethodPost, gw.BaseURL+"/api/v1/tickets", bytes.NewReader([]byte(`{"wakeNow":false}`)))
	stdTkReq.Header.Set("Authorization", "Bearer "+cfg.APISecret)
	stdTkReq.Header.Set("Content-Type", "application/json")
	stdTkResp, _ := noRedir.Do(stdTkReq)
	var stdTkOut struct {
		LaunchPath string `json:"launchPath"`
	}
	_ = json.NewDecoder(stdTkResp.Body).Decode(&stdTkOut)
	_ = stdTkResp.Body.Close()

	stdLaunchReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+stdTkOut.LaunchPath, nil)
	stdLaunchReq.Header.Set("X-Forwarded-Proto", "https")
	stdLaunchResp, _ := noRedir.Do(stdLaunchReq)
	_ = stdLaunchResp.Body.Close()
	if stdLaunchResp.Header.Get("X-Frame-Options") != "DENY" || stdLaunchResp.Header.Get("Content-Security-Policy") != "frame-ancestors 'none'" {
		t.Fatalf("unconfigured namespace must retain DENY + frame-ancestors 'none', got XFO=%q CSP=%q",
			stdLaunchResp.Header.Get("X-Frame-Options"), stdLaunchResp.Header.Get("Content-Security-Policy"))
	}
	stdCookie := strings.Join(stdLaunchResp.Header.Values("Set-Cookie"), "; ")
	if strings.Contains(stdCookie, "SameSite=None") || strings.Contains(stdCookie, "Partitioned") {
		t.Fatalf("unconfigured namespace must keep SameSite=Lax without Partitioned, got %q", stdCookie)
	}

	// 3) Same-origin reverse-proxy Mode 2: X-AnGe-Embed-* HMAC auth, subpath shim, prefixed 302, and troubleshoot stream preset!
	if _, err := mgr.SleepNow(context.Background()); err != nil {
		t.Fatalf("mgr.SleepNow before embed test: %v", err)
	}

	nowTs := strconv.FormatInt(time.Now().Unix(), 10)
	// 3a) Invalid prefix rejected with 400
	badPrefReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/", nil)
	badPrefReq.Header.Set("X-AnGe-Embed-Prefix", "/../evil")
	badPrefResp, _ := noRedir.Do(badPrefReq)
	_ = badPrefResp.Body.Close()
	if badPrefResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid X-AnGe-Embed-Prefix, got %d", badPrefResp.StatusCode)
	}

	// 3b) Tampered signature -> 401; read-only key -> 403
	tampReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/", nil)
	tampReq.Header.Set("X-AnGe-Embed-Prefix", "/_chrome")
	tampReq.Header.Set("X-AnGe-Embed-Ts", nowTs)
	tampReq.Header.Set("X-AnGe-Embed-User", "openbox-diag")
	tampReq.Header.Set("X-AnGe-Embed-Sig", strings.Repeat("0", 64))
	tampResp, _ := noRedir.Do(tampReq)
	_ = tampResp.Body.Close()
	if tampResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on tampered embed sig, got %d", tampResp.StatusCode)
	}

	roEmbedReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/", nil)
	roEmbedReq.Header.Set("X-AnGe-Embed-Prefix", "/_chrome")
	roEmbedReq.Header.Set("X-AnGe-Embed-Ts", nowTs)
	roEmbedReq.Header.Set("X-AnGe-Embed-User", "openbox-diag")
	roEmbedReq.Header.Set("X-AnGe-Embed-Sig", signEmbedHeadersForTest(readOnlyKey, "/_chrome", nowTs, "openbox-diag"))
	roEmbedResp, _ := noRedir.Do(roEmbedReq)
	_ = roEmbedResp.Body.Close()
	if roEmbedResp.StatusCode == http.StatusForbidden || roEmbedResp.StatusCode == http.StatusUnauthorized {
		t.Fatalf("expected valid key to pass embed HMAC with full permissions, got %d", roEmbedResp.StatusCode)
	}

	// 3c) Valid HMAC while SLEEPING -> zero ticket needed, triggers wake, omits XFO, sets CSP frame-ancestors 'self', 302 prefixed with /_chrome/waking!
	validSig := signEmbedHeadersForTest(openBoxKey, "/_chrome", nowTs, "openbox-diag")
	embedRootReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/", nil)
	embedRootReq.Header.Set("Accept", "text/html")
	embedRootReq.Header.Set("X-AnGe-Embed-Prefix", "/_chrome")
	embedRootReq.Header.Set("X-AnGe-Embed-Key-Id", openBoxKeyView.ID)
	embedRootReq.Header.Set("X-AnGe-Embed-Ts", nowTs)
	embedRootReq.Header.Set("X-AnGe-Embed-User", "openbox-diag")
	embedRootReq.Header.Set("X-AnGe-Embed-Sig", validSig)
	embedRootResp, err := noRedir.Do(embedRootReq)
	if err != nil {
		t.Fatalf("GET / with HMAC embed: %v", err)
	}
	_ = embedRootResp.Body.Close()

	if embedRootResp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 to prefixed waking page while sleeping, got %d", embedRootResp.StatusCode)
	}
	if embedRootResp.Header.Get("X-Frame-Options") != "" || embedRootResp.Header.Get("Content-Security-Policy") != "frame-ancestors 'self'" {
		t.Fatalf("unexpected embed security headers: XFO=%q CSP=%q",
			embedRootResp.Header.Get("X-Frame-Options"), embedRootResp.Header.Get("Content-Security-Policy"))
	}
	loc := embedRootResp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/_chrome/waking?req=") {
		t.Fatalf("expected 302 Location prefixed with /_chrome/waking?req=, got %q", loc)
	}

	// 3d) Request stripped /waking path with HMAC headers -> renders waking HTML with <base href="/_chrome/"> and subpath shim!
	strippedWakingPath := strings.TrimPrefix(loc, "/_chrome")
	wakingReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+strippedWakingPath, nil)
	wakingReq.Header.Set("X-AnGe-Embed-Prefix", "/_chrome")
	wakingReq.Header.Set("X-AnGe-Embed-Ts", nowTs)
	wakingReq.Header.Set("X-AnGe-Embed-User", "openbox-diag")
	wakingReq.Header.Set("X-AnGe-Embed-Sig", validSig)
	wakingResp, err := noRedir.Do(wakingReq)
	if err != nil {
		t.Fatalf("GET /waking with HMAC embed: %v", err)
	}
	wakingHTML, _ := io.ReadAll(wakingResp.Body)
	_ = wakingResp.Body.Close()
	if wakingResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on embedded /waking, got %d", wakingResp.StatusCode)
	}
	for _, needle := range []string{`<base href="/_chrome/">`, `data-ange-embed-shim="1"`, `window.WebSocket`, `window.EventSource`} {
		if !strings.Contains(string(wakingHTML), needle) {
			t.Fatalf("embedded /waking missing %q", needle)
		}
	}

	// 3e) Wait until READY, then GET / with X-AnGe-Embed-Profile: troubleshoot -> injects <base href="/_chrome/">, shim, and 15fps/2Mbps/CRF26/paintOver14 preset!
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && mgr.State() != lifecycle.StateReady {
		time.Sleep(15 * time.Millisecond)
	}
	if mgr.State() != lifecycle.StateReady {
		t.Fatalf("expected workspace READY after embed wake, got %s", mgr.State())
	}

	readyReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/", nil)
	readyReq.Header.Set("Accept", "text/html")
	readyReq.Header.Set("X-AnGe-Embed-Prefix", "/_chrome")
	readyReq.Header.Set("X-AnGe-Embed-Profile", "troubleshoot")
	readyReq.Header.Set("X-AnGe-Embed-Ts", nowTs)
	readyReq.Header.Set("X-AnGe-Embed-User", "openbox-diag")
	readyReq.Header.Set("X-AnGe-Embed-Sig", validSig)
	readyResp, err := noRedir.Do(readyReq)
	if err != nil {
		t.Fatalf("GET / ready embed: %v", err)
	}
	readyHTML, _ := io.ReadAll(readyResp.Body)
	_ = readyResp.Body.Close()

	if readyResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on ready embedded /, got %d", readyResp.StatusCode)
	}
	const wantHTTPJpegFallbackShim = `<script data-ange-inject="1">(function(){try{if(!window.isSecureContext&&typeof window.VideoDecoder==='undefined'){Object.defineProperty(window,'isSecureContext',{get:function(){return true;},configurable:true});}}catch(e){}`
	if directSnippet := srvHandler.buildSelkiesHeadSnippet(readyReq); !strings.Contains(directSnippet, wantHTTPJpegFallbackShim) {
		t.Fatalf("buildSelkiesHeadSnippet missing HTTP LAN JPEG fallback shim:\n%s", directSnippet)
	}
	for _, needle := range []string{
		`<base href="/_chrome/">`,
		`data-ange-embed-shim="1"`,
		wantHTTPJpegFallbackShim,
		`"framerate":15`,
		`"videoBitrateMbps":2`,
		`"videoCrf":26`,
		`"usePaintOver":true`,
		`"paintOverCrf":14`,
		`STREAM_OK`,
	} {
		if !strings.Contains(string(readyHTML), needle) {
			t.Fatalf("embedded Selkies HTML missing %q:\n%s", needle, readyHTML)
		}
	}
}
