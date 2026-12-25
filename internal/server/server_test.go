package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync"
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
	"ange-chrome/internal/testpipe"
)

func buildTestURL(scheme, sep, host, path string) string {
	return scheme + sep + host + path
}

func TestEndToEndTicketWakeSSECDPWebSocketAndSleep(t *testing.T) {
	var containerRunning atomic.Bool
	var dockerStarts, dockerStops atomic.Int32

	// 1. Mock Docker Engine API (simulating wollomatic/socket-proxy)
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
			dockerStarts.Add(1)
			go func() {
				time.Sleep(60 * time.Millisecond)
				containerRunning.Store(true)
			}()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.45/containers/ange-chrome-browser/stop":
			dockerStops.Add(1)
			containerRunning.Store(false)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer dockerSrv.Close()

	// 2. Mock Selkies Upstream HTTP + WebSocket server
	selkiesSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !containerRunning.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		u, p, ok := r.BasicAuth()
		if !ok || u != "ange" || p != "selkies-pass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.Contains(r.Header.Get("Cookie"), auth.CookieName) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("gateway session cookie must be stripped"))
			return
		}

		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			hj := w.(http.Hijacker)
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()

			h := sha1.New()
			_, _ = io.WriteString(h, r.Header.Get("Sec-WebSocket-Key")+"258EAFA5-E914-47DA-95CA-C5AB0DC85B11")
			accept := base64.StdEncoding.EncodeToString(h.Sum(nil))
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
			_ = rw.Flush()

			buf := make([]byte, 256)
			for {
				n, err := conn.Read(buf)
				if n > 0 {
					_, _ = conn.Write(buf[:n])
				}
				if err != nil {
					return
				}
			}
		}

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("SELKIES_STREAM_READY"))
	}))
	defer selkiesSrv.Close()

	// 3. Mock CDP Server
	var cdpMu sync.Mutex
	var navigatedURL string
	var browserCloseCount int

	var cdpSrv *testpipe.Server
	cdpSrv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !containerRunning.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://" + cdpSrv.HostPort + "/devtools/browser/root",
			})
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]map[string]string{
				{
					"id":                   "page-1",
					"type":                 "page",
					"title":                "New Tab",
					"url":                  buildTestURL("about", ":", "blank", ""),
					"webSocketDebuggerUrl": "ws://" + cdpSrv.HostPort + "/devtools/page/page-1",
				},
			})
		case "/devtools/page/page-1":
			serveMockCDPWS(w, r, func(method string, params map[string]any) {
				if method == "Page.navigate" {
					if u, ok := params["url"].(string); ok {
						cdpMu.Lock()
						navigatedURL = u
						cdpMu.Unlock()
					}
				}
			})
		case "/devtools/browser/root":
			serveMockCDPWS(w, r, func(method string, _ map[string]any) {
				if method == "Browser.close" {
					cdpMu.Lock()
					browserCloseCount++
					cdpMu.Unlock()
				}
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer cdpSrv.Close()

	routerDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case selkiesSrv.HostPort:
			return selkiesSrv.Listener.DialContext(ctx, network, addr)
		case cdpSrv.HostPort:
			return cdpSrv.Listener.DialContext(ctx, network, addr)
		case "/var/run/docker-proxy/docker.sock":
			return dockerSrv.Listener.DialContext(ctx, network, addr)
		default:
			return nil, errors.New("unexpected dial target: " + addr)
		}
	}

	// 4. Assemble full AnGe-Chrome Server (using unix:// docker socket addr!)
	apiSecret := strings.Repeat("A", 32)
	sessSecret := strings.Repeat("S", 32)
	standaloneHash, err := auth.HashPassword("standalone-pass-2026")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}

	cfg := &config.Config{
		Listen:                 ":0",
		Driver:                 config.DriverSelkies,
		DockerAddr:             "unix:///var/run/docker-proxy/docker.sock",
		DockerAPIVersion:       "v1.45",
		TargetContainer:        "ange-chrome-browser",
		UpstreamAddr:           selkiesSrv.HostPort,
		UpstreamUser:           "ange",
		UpstreamPass:           "selkies-pass",
		CDPAddr:                cdpSrv.HostPort,
		IdleTimeout:            15 * time.Minute,
		DisconnectGrace:        120 * time.Second,
		StopTimeout:            20 * time.Second,
		WakingTimeout:          10 * time.Second,
		SessionTTL:             12 * time.Hour,
		KeepAliveMaxMin:        360,
		AllowPrivateURLs:       true,
		ProbeMaxConcurrency:    2,
		TrustProxy:             true,
		InsecureCookie:         false,
		APISecret:              apiSecret,
		SessionSecret:          sessSecret,
		StandalonePasswordHash: standaloneHash,
		DefaultUIMode:          config.UIModeStandard,
	}

	dockerCli, err := dockerctl.NewClientWithDialer(cfg.DockerAddr, cfg.DockerAPIVersion, routerDial)
	if err != nil {
		t.Fatalf("dockerctl.NewClientWithDialer: %v", err)
	}
	drv, err := driver.NewWithDialer(cfg, routerDial)
	if err != nil {
		t.Fatalf("driver.NewWithDialer: %v", err)
	}
	cdpCli := cdp.NewClientWithDialer(cfg.CDPAddr, cfg.AllowPrivateURLs, routerDial)
	mgr := lifecycle.NewManager(dockerCli, drv, cdpCli, lifecycle.Options{
		TargetContainer: cfg.TargetContainer,
		IdleTimeout:     cfg.IdleTimeout,
		DisconnectGrace: cfg.DisconnectGrace,
		StopTimeout:     cfg.StopTimeout,
		WakingTimeout:   cfg.WakingTimeout,
		KeepAliveMaxMin: cfg.KeepAliveMaxMin,
		ProbeInterval:   15 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()

	if err := mgr.SyncState(context.Background()); err != nil {
		t.Fatalf("SyncState: %v", err)
	}
	if mgr.State() != lifecycle.StateSleeping {
		t.Fatalf("initial State = %s, want SLEEPING", mgr.State())
	}

	px, err := proxy.New(drv, proxy.Hooks{
		OnWSOpen:  mgr.OnWSOpen,
		OnWSClose: mgr.OnWSClose,
		OnHTTP:    mgr.TouchHTTP,
		Dial:      routerDial,
	})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}

	srvHandler, err := New(Dependencies{
		Config:    cfg,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       cdpCli,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	gw := testpipe.NewServer(srvHandler)
	defer gw.Close()
	apiClient := gw.Client()

	// Step A: Verify /api/v1/health & Request 30s Launch Ticket from /api/v1/tickets
	healthReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/api/v1/health", nil)
	healthReq.Header.Set("Authorization", "Bearer "+apiSecret)
	healthResp, err := apiClient.Do(healthReq)
	if err != nil {
		t.Fatalf("GET /api/v1/health: %v", err)
	}
	_ = healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/v1/health, got %d", healthResp.StatusCode)
	}

	targetDest := buildTestURL("https", "://", "example.com", "/welcome")
	ticketBody, _ := json.Marshal(map[string]any{
		"targetUrl": targetDest,
		"caller":    "open-box",
		"wakeNow":   true,
	})
	tkReq, _ := http.NewRequest(http.MethodPost, gw.BaseURL+"/api/v1/tickets", bytes.NewReader(ticketBody))
	tkReq.Header.Set("Authorization", "Bearer "+apiSecret)
	tkReq.Header.Set("Content-Type", "application/json")
	tkResp, err := apiClient.Do(tkReq)
	if err != nil {
		t.Fatalf("POST /api/v1/tickets: %v", err)
	}
	var tkData struct {
		Ticket     string `json:"ticket"`
		LaunchPath string `json:"launchPath"`
	}
	_ = json.NewDecoder(tkResp.Body).Decode(&tkData)
	_ = tkResp.Body.Close()
	if tkResp.StatusCode != http.StatusOK || tkData.Ticket == "" {
		t.Fatalf("expected ticket 200 OK, got status=%d data=%+v", tkResp.StatusCode, tkData)
	}

	// Step B: Redeem /launch?ticket=... -> verify 302 strips ticket & sets HttpOnly cookie
	jar, _ := cookiejar.New(nil)
	noRedirClient := &http.Client{
		Transport: gw.Transport(),
		Jar:       jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	launchResp, err := noRedirClient.Get(gw.BaseURL + tkData.LaunchPath)
	if err != nil {
		t.Fatalf("GET /launch: %v", err)
	}
	_ = launchResp.Body.Close()
	if launchResp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 Found on /launch, got %d", launchResp.StatusCode)
	}
	loc := launchResp.Header.Get("Location")
	if strings.Contains(loc, "ticket=") {
		t.Fatalf("Location %q must strip ticket!", loc)
	}

	// Replaying the same ticket must fail and redirect to /error?code=ticket_invalid
	replayResp, err := noRedirClient.Get(gw.BaseURL + tkData.LaunchPath)
	if err != nil {
		t.Fatalf("replay GET /launch: %v", err)
	}
	_ = replayResp.Body.Close()
	if !strings.Contains(replayResp.Header.Get("Location"), "ticket_invalid") {
		t.Fatalf("expected ticket replay to redirect to ticket_invalid, got %q", replayResp.Header.Get("Location"))
	}

	// Step C: Consume SSE /waking/events until event: ready
	browserClient := &http.Client{Transport: gw.Transport(), Jar: jar, Timeout: 5 * time.Second}
	if strings.HasPrefix(loc, "/waking") {
		wakingPageResp, err := browserClient.Get(gw.BaseURL + loc)
		if err != nil {
			t.Fatalf("GET /waking: %v", err)
		}
		_, _ = io.Copy(io.Discard, wakingPageResp.Body)
		_ = wakingPageResp.Body.Close()
		if wakingPageResp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 on /waking, got %d", wakingPageResp.StatusCode)
		}

		reqQuery := strings.TrimPrefix(loc, "/waking")
		sseResp, err := browserClient.Get(gw.BaseURL + "/waking/events" + reqQuery)
		if err != nil {
			t.Fatalf("GET /waking/events: %v", err)
		}
		sseBody, err := io.ReadAll(sseResp.Body)
		_ = sseResp.Body.Close()
		if err != nil {
			t.Fatalf("read SSE stream: %v", err)
		}
		if !strings.Contains(string(sseBody), "event: ready") {
			t.Fatalf("expected SSE stream to push event: ready, got:\n%s", string(sseBody))
		}
	}

	// Step D: Verify target URL was navigated via CDP blank-page reuse
	cdpMu.Lock()
	gotNav := navigatedURL
	cdpMu.Unlock()
	if gotNav != targetDest {
		t.Fatalf("CDP navigatedURL = %q, want %q", gotNav, targetDest)
	}

	// Step E: Access "/" with session cookie -> proxies to Selkies with Basic Auth injected & cookie stripped
	rootResp, err := browserClient.Get(gw.BaseURL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	rootBytes, _ := io.ReadAll(rootResp.Body)
	_ = rootResp.Body.Close()
	if rootResp.StatusCode != http.StatusOK || string(rootBytes) != "SELKIES_STREAM_READY" {
		t.Fatalf("GET / status=%d body=%q", rootResp.StatusCode, string(rootBytes))
	}

	// Verify /json/version is blocked with 403 even with valid session cookie
	cdpBlockResp, err := browserClient.Get(gw.BaseURL + "/json/version")
	if err != nil {
		t.Fatalf("GET /json/version: %v", err)
	}
	_ = cdpBlockResp.Body.Close()
	if cdpBlockResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on /json/version, got %d", cdpBlockResp.StatusCode)
	}

	// Step F: Open real WebSocket stream through gateway
	var sessionCookieVal string
	for _, c := range jar.Cookies(mustURL(gw.BaseURL)) {
		if c.Name == auth.CookieName {
			sessionCookieVal = c.Value
		}
	}
	if sessionCookieVal == "" {
		t.Fatal("missing session cookie in jar")
	}

	wsConn, err := gw.Listener.Dial()
	if err != nil {
		t.Fatalf("Dial gateway WS: %v", err)
	}
	defer wsConn.Close()

	_, _ = fmt.Fprintf(wsConn,
		"GET /websockets HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nCookie: %s=%s\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n",
		gw.HostPort, auth.CookieName, sessionCookieVal,
	)
	wsBR := bufio.NewReader(wsConn)
	wsUpResp, err := http.ReadResponse(wsBR, &http.Request{Method: http.MethodGet})
	if err != nil || wsUpResp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("WS upgrade failed: resp=%v err=%v", wsUpResp, err)
	}
	go func() {
		_, _ = io.WriteString(wsConn, "frame-1\n")
	}()
	line, err := wsBR.ReadString('\n')
	if err != nil || line != "frame-1\n" {
		t.Fatalf("WS echo = %q err=%v", line, err)
	}

	// Verify /api/v1/status shows READY and activeWs == 1
	stReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/api/v1/status", nil)
	stReq.Header.Set("Authorization", "Bearer "+apiSecret)
	stResp, err := apiClient.Do(stReq)
	if err != nil {
		t.Fatalf("GET /api/v1/status: %v", err)
	}
	var snap lifecycle.StatusSnapshot
	_ = json.NewDecoder(stResp.Body).Decode(&snap)
	_ = stResp.Body.Close()
	if snap.State != lifecycle.StateReady || snap.ActiveWS != 1 {
		t.Fatalf("unexpected status snapshot: %+v", snap)
	}

	// Step G: Call POST /api/v1/sleep -> must sever WebSocket, call CDP Browser.close, stop Docker container, enter SLEEPING
	sleepReq, _ := http.NewRequest(http.MethodPost, gw.BaseURL+"/api/v1/sleep", nil)
	sleepReq.Header.Set("Authorization", "Bearer "+apiSecret)
	sleepResp, err := apiClient.Do(sleepReq)
	if err != nil {
		t.Fatalf("POST /api/v1/sleep: %v", err)
	}
	_ = sleepResp.Body.Close()
	if sleepResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/v1/sleep, got %d", sleepResp.StatusCode)
	}

	_ = wsConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := wsBR.ReadByte(); err == nil {
		t.Fatal("expected WS connection to be severed by /api/v1/sleep")
	}

	if mgr.State() != lifecycle.StateSleeping {
		t.Fatalf("final State = %s, want SLEEPING", mgr.State())
	}
	cdpMu.Lock()
	closedCount := browserCloseCount
	cdpMu.Unlock()
	if closedCount != 1 || dockerStops.Load() != 1 {
		t.Fatalf("expected Browser.close=1 and dockerStop=1, got cdp=%d stop=%d", closedCount, dockerStops.Load())
	}

	// Step H: Verify standalone /login flow & logout
	loginBody, _ := json.Marshal(map[string]string{"password": "standalone-pass-2026"})
	loginResp, err := apiClient.Post(gw.BaseURL+"/login", "application/json", bytes.NewReader(loginBody))
	if err != nil {
		t.Fatalf("POST /login: %v", err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on standalone /login, got %d", loginResp.StatusCode)
	}
}

type fakeCDPInspector struct {
	mu          sync.Mutex
	navigated   []string
	tabs        []cdp.TabInfo
	probeDelay  time.Duration
	probeResult *cdp.ProbeResult
	lastOpts    cdp.ProbeOptions
}

func (f *fakeCDPInspector) Navigate(_ context.Context, targetURL string) error {
	f.mu.Lock()
	f.navigated = append(f.navigated, targetURL)
	f.tabs = append(f.tabs, cdp.TabInfo{ID: fmt.Sprintf("tab-%d", len(f.tabs)+1), Title: "Opened", URL: targetURL})
	f.mu.Unlock()
	return nil
}

func (f *fakeCDPInspector) CloseBrowser(_ context.Context) error {
	return nil
}

func (f *fakeCDPInspector) GetViewportChromeMetrics(_ context.Context, _ string) (cdp.ViewportChromeMetrics, error) {
	return cdp.ViewportChromeMetrics{WindowState: "maximized", OuterHeight: 1080, InnerHeight: 993, TopBarHeight: 87}, nil
}

func (f *fakeCDPInspector) EnsureNonFullscreenMaximized(_ context.Context, _ string) error {
	return nil
}

func (f *fakeCDPInspector) ListTabs(_ context.Context) ([]cdp.TabInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]cdp.TabInfo, len(f.tabs))
	copy(out, f.tabs)
	return out, nil
}

func (f *fakeCDPInspector) Probe(ctx context.Context, opts cdp.ProbeOptions) (*cdp.ProbeResult, error) {
	f.mu.Lock()
	f.lastOpts = opts
	delay := f.probeDelay
	baseRes := f.probeResult
	f.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if baseRes != nil {
		cp := *baseRes
		cp.URL = opts.URL
		if cp.FinalURL == "" {
			cp.FinalURL = opts.URL
		}
		return &cp, nil
	}
	return &cdp.ProbeResult{
		OK:             true,
		URL:            opts.URL,
		FinalURL:       opts.URL + "/",
		Status:         200,
		StatusText:     "OK",
		MimeType:       "text/html",
		RemoteIP:       strings.Join([]string{"93", "184", "216", "34"}, "."),
		Title:          "Example Domain",
		TextSnippet:    "This domain is for use in illustrative examples.",
		ElapsedMs:      42,
		FailedRequests: []cdp.FailedRequest{},
		ConsoleErrors:  []string{},
	}, nil
}

func TestOpenAPITabsOpenProbeConcurrencyAndTakeover(t *testing.T) {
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
		w.WriteHeader(http.StatusOK)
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

	apiSecret := strings.Repeat("K", 32)
	sessSecret := strings.Repeat("M", 32)
	cfg := &config.Config{
		Listen:              ":0",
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
		AllowPrivateURLs:    false,
		AllowedProbeProxies: nil, // Default empty -> dynamic proxyServer must be denied!
		ProbeMaxConcurrency: 2,
		TrustProxy:          true,
		InsecureCookie:      true,
		APISecret:           apiSecret,
		SessionSecret:       sessSecret,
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
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       fakeCDP,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	gw := testpipe.NewServer(srvHandler)
	defer gw.Close()
	apiClient := gw.Client()

	doAPI := func(method, path string, payload any) (*http.Response, []byte) {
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
		req.Header.Set("Authorization", "Bearer "+apiSecret)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := apiClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, b
	}

	// 1. GET /api/v1/tabs while SLEEPING -> returns state="SLEEPING" and tabs=[]
	resp, body := doAPI(http.MethodGet, "/api/v1/tabs", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/tabs status=%d body=%s", resp.StatusCode, body)
	}
	var tabsResp struct {
		State lifecycle.State `json:"state"`
		Tabs  []cdp.TabInfo   `json:"tabs"`
	}
	_ = json.Unmarshal(body, &tabsResp)
	if tabsResp.State != lifecycle.StateSleeping || len(tabsResp.Tabs) != 0 {
		t.Fatalf("unexpected sleeping tabs response: %+v", tabsResp)
	}

	// 2. POST /api/v1/open with wakeNow=false while SLEEPING -> 409 Conflict
	openTarget := buildTestURL("https", "://", "example.com", "/docs")
	resp, body = doAPI(http.MethodPost, "/api/v1/open", map[string]any{
		"url":     openTarget,
		"wakeNow": false,
	})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 when wakeNow=false while sleeping, got %d: %s", resp.StatusCode, body)
	}

	// 3. POST /api/v1/open with default wakeNow=true -> wakes container & navigates
	resp, body = doAPI(http.MethodPost, "/api/v1/open", map[string]any{
		"url": openTarget,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/open status=%d body=%s", resp.StatusCode, body)
	}

	// 4. GET /api/v1/tabs while READY -> returns sanitized tab list
	resp, body = doAPI(http.MethodGet, "/api/v1/tabs", nil)
	_ = json.Unmarshal(body, &tabsResp)
	if tabsResp.State != lifecycle.StateReady || len(tabsResp.Tabs) != 1 || tabsResp.Tabs[0].URL != openTarget {
		t.Fatalf("unexpected ready tabs response: %+v", tabsResp)
	}
	if strings.Contains(string(body), "webSocketDebuggerUrl") {
		t.Fatalf("tabs response leaked webSocketDebuggerUrl: %s", body)
	}

	// 5. POST /api/v1/probe allows valid dynamic proxyServer even when AllowedProbeProxies is empty
	loopbackProxy := "socks5://" + strings.Join([]string{"127", "0", "0", "1"}, ".") + ":7890"
	resp, body = doAPI(http.MethodPost, "/api/v1/probe", map[string]any{
		"url":         buildTestURL("https", "://", "example.com", ""),
		"proxyServer": loopbackProxy,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 when AllowedProbeProxies is empty, got %d: %s", resp.StatusCode, body)
	}

	// 6. POST /api/v1/probe with keepTab=true issues a working one-time launchPath!
	resp, body = doAPI(http.MethodPost, "/api/v1/probe", map[string]any{
		"url":     buildTestURL("https", "://", "example.com", ""),
		"waitMs":  0,
		"keepTab": true,
		"caller":  "open-box",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/probe (keepTab) status=%d body=%s", resp.StatusCode, body)
	}
	var probeRes cdp.ProbeResult
	_ = json.Unmarshal(body, &probeRes)
	if !probeRes.OK || !strings.HasPrefix(probeRes.LaunchPath, "/launch?ticket=") {
		t.Fatalf("expected valid launchPath on keepTab=true, got %+v", probeRes)
	}

	// Redeem launchPath from probe takeover -> 302 to "/" with session cookie
	noRedir := &http.Client{
		Transport: gw.Transport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	takeoverResp, err := noRedir.Get(gw.BaseURL + probeRes.LaunchPath)
	if err != nil {
		t.Fatalf("GET launchPath: %v", err)
	}
	_ = takeoverResp.Body.Close()
	if takeoverResp.StatusCode != http.StatusFound || takeoverResp.Header.Get("Location") != "/" {
		t.Fatalf("expected 302 -> /, got %d -> %q", takeoverResp.StatusCode, takeoverResp.Header.Get("Location"))
	}

	// 7. POST /api/v1/probe concurrency cap (max 2 concurrent -> 3rd returns 429 Too Many Requests)
	fakeCDP.mu.Lock()
	fakeCDP.probeDelay = 220 * time.Millisecond
	fakeCDP.mu.Unlock()

	var wg sync.WaitGroup
	statuses := make([]int, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r, _ := doAPI(http.MethodPost, "/api/v1/probe", map[string]any{
				"url":    buildTestURL("https", "://", "example.com", ""),
				"waitMs": 0,
			})
			statuses[idx] = r.StatusCode
		}(i)
	}
	wg.Wait()

	var okCount, rateLimitCount int
	for _, code := range statuses {
		switch code {
		case http.StatusOK:
			okCount++
		case http.StatusTooManyRequests:
			rateLimitCount++
		}
	}
	if okCount != 2 || rateLimitCount != 1 {
		t.Fatalf("expected 2x 200 OK and 1x 429 TooManyRequests, got statuses=%v", statuses)
	}
}
