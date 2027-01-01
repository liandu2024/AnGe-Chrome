package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

type serverMockCDPWS struct {
	conn    net.Conn
	writeMu sync.Mutex
}

func upgradeServerMockCDPWS(w http.ResponseWriter, r *http.Request) (*serverMockCDPWS, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, fmt.Errorf("no hijacker")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	h := sha1.New()
	_, _ = io.WriteString(h, r.Header.Get("Sec-WebSocket-Key")+"258EAFA5-E914-47DA-95CA-C5AB0DC85B11")
	accept := base64.StdEncoding.EncodeToString(h.Sum(nil))
	_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &serverMockCDPWS{conn: conn}, nil
}

func (m *serverMockCDPWS) readJSON() (map[string]any, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(m.conn, hdr[:]); err != nil {
		return nil, err
	}
	if (hdr[0] & 0x0F) == 0x8 {
		return nil, io.EOF
	}
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(m.conn, ext[:]); err != nil {
			return nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(m.conn, ext[:]); err != nil {
			return nil, err
		}
		length = uint64(binary.BigEndian.Uint64(ext[:]))
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(m.conn, mask[:]); err != nil {
			return nil, err
		}
	}
	payload := make([]byte, int(length))
	if length > 0 {
		if _, err := io.ReadFull(m.conn, payload); err != nil {
			return nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
	}
	var out map[string]any
	if err := json.Unmarshal(payload, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (m *serverMockCDPWS) writeJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	var hdr []byte
	n := len(raw)
	switch {
	case n < 126:
		hdr = []byte{0x81, byte(n)}
	case n <= 65535:
		hdr = []byte{0x81, 126, byte(n >> 8), byte(n)}
	default:
		hdr = make([]byte, 10)
		hdr[0] = 0x81
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:], uint64(n))
	}
	if _, err := m.conn.Write(hdr); err != nil {
		return err
	}
	_, err = m.conn.Write(raw)
	return err
}

func (m *serverMockCDPWS) Close() error {
	return m.conn.Close()
}

func TestWorkspaceTelemetrySSE_ClearReloadAndReset(t *testing.T) {
	pn := newServerPipeNet()
	upstreamAddr := startMinimalSOCKS5HandshakeServer(t, pn, "ob", "secret")
	_, upstreamPort, _ := net.SplitHostPort(upstreamAddr)
	socksPrefix := "socks5" + "://"

	hostApp := strings.Join([]string{"app", "example", "com"}, ".")
	hostCF := strings.Join([]string{"challenges", "turnstile-test", "example"}, ".")
	hostExtra := strings.Join([]string{"extra", "example", "org"}, ".")

	var (
		containerRunning atomic.Bool
		dockerStarts     atomic.Int32
		dockerStops      atomic.Int32

		cdpMu          sync.Mutex
		browserWS      *serverMockCDPWS
		pageNetEnabled bool
		cookiesCleared int
		cacheCleared   int
		clearedOrigins []string
		reloads        []bool
		historyEntries []int
		closedTabs     []string
	)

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
			dockerStarts.Add(1)
			containerRunning.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop"):
			dockerStops.Add(1)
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
		w.WriteHeader(http.StatusOK)
	}))
	defer selkiesSrv.Close()

	var cdpSrv *testpipe.Server
	cdpSrv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !containerRunning.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch {
		case r.URL.Path == "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"Browser":              "Chrome/136.0",
				"webSocketDebuggerUrl": buildTestURL("ws", "://", cdpSrv.HostPort, "/devtools/browser/root"),
			})
		case r.URL.Path == "/json/list":
			_ = json.NewEncoder(w).Encode([]map[string]string{
				{
					"id":                   "tab-main",
					"type":                 "page",
					"title":                "Example Console",
					"url":                  buildTestURL("https", "://", hostApp, "/dashboard?token=SHOULD_NOT_LEAK"),
					"webSocketDebuggerUrl": buildTestURL("ws", "://", cdpSrv.HostPort, "/devtools/page/tab-main"),
				},
				{
					"id":                   "tab-2",
					"type":                 "page",
					"title":                "Second Tab",
					"url":                  buildTestURL("https", "://", hostExtra, "/page"),
					"webSocketDebuggerUrl": buildTestURL("ws", "://", cdpSrv.HostPort, "/devtools/page/tab-2"),
				},
			})
		case strings.HasPrefix(r.URL.Path, "/json/close/"):
			tid := strings.TrimPrefix(r.URL.Path, "/json/close/")
			cdpMu.Lock()
			closedTabs = append(closedTabs, tid)
			cdpMu.Unlock()
			w.WriteHeader(http.StatusOK)
		case strings.HasPrefix(r.URL.Path, "/devtools/page/"):
			sc, err := upgradeServerMockCDPWS(w, r)
			if err != nil {
				return
			}
			defer sc.Close()
			for {
				msg, err := sc.readJSON()
				if err != nil {
					return
				}
				id, _ := msg["id"].(float64)
				method, _ := msg["method"].(string)
				params, _ := msg["params"].(map[string]any)

				cdpMu.Lock()
				switch method {
				case "Network.clearBrowserCookies":
					cookiesCleared++
				case "Network.clearBrowserCache":
					cacheCleared++
				case "Storage.clearDataForOrigin":
					if orig, _ := params["origin"].(string); orig != "" {
						clearedOrigins = append(clearedOrigins, orig)
					}
				case "Page.reload":
					ig, _ := params["ignoreCache"].(bool)
					reloads = append(reloads, ig)
				case "Page.navigateToHistoryEntry":
					if eid, ok := params["entryId"].(float64); ok {
						historyEntries = append(historyEntries, int(eid))
					}
				}
				cdpMu.Unlock()

				if method == "Page.getNavigationHistory" {
					_ = sc.writeJSON(map[string]any{
						"id": int(id),
						"result": map[string]any{
							"currentIndex": 1,
							"entries": []map[string]any{
								{"id": 11, "url": buildTestURL("https", "://", hostApp, "/a")},
								{"id": 22, "url": buildTestURL("https", "://", hostApp, "/b")},
								{"id": 33, "url": buildTestURL("https", "://", hostApp, "/c")},
							},
						},
					})
					continue
				}
				_ = sc.writeJSON(map[string]any{"id": int(id), "result": map[string]any{}})
			}
		case r.URL.Path == "/devtools/browser/root":
			sc, err := upgradeServerMockCDPWS(w, r)
			if err != nil {
				return
			}
			defer sc.Close()
			for {
				msg, err := sc.readJSON()
				if err != nil {
					return
				}
				id, _ := msg["id"].(float64)
				method, _ := msg["method"].(string)
				sid, _ := msg["sessionId"].(string)

				switch method {
				case "Browser.close":
					_ = sc.writeJSON(map[string]any{"id": int(id), "result": map[string]any{}})
					return
				case "Target.setAutoAttach":
					_ = sc.writeJSON(map[string]any{"id": int(id), "sessionId": sid, "result": map[string]any{}})
					if sid == "" {
						cdpMu.Lock()
						browserWS = sc
						cdpMu.Unlock()
						_ = sc.writeJSON(map[string]any{
							"method": "Target.attachedToTarget",
							"params": map[string]any{
								"sessionId":          "sess-main",
								"waitingForDebugger": false,
								"targetInfo": map[string]any{
									"targetId": "tab-main",
									"type":     "page",
									"title":    "Example Console",
									"url":      buildTestURL("https", "://", hostApp, "/dashboard?token=SHOULD_NOT_LEAK"),
								},
							},
						})
						_ = sc.writeJSON(map[string]any{
							"method": "Target.attachedToTarget",
							"params": map[string]any{
								"sessionId":          "sess-cf",
								"waitingForDebugger": false,
								"targetInfo": map[string]any{
									"targetId": "oopif-cf",
									"type":     "iframe",
									"title":    "",
									"url":      buildTestURL("https", "://", hostCF, "/turnstile"),
								},
							},
						})
					}
				case "Target.getTargets":
					_ = sc.writeJSON(map[string]any{
						"id": int(id),
						"result": map[string]any{
							"targetInfos": []map[string]any{
								{
									"targetId": "tab-main",
									"type":     "page",
									"title":    "Example Console",
									"url":      buildTestURL("https", "://", hostApp, "/dashboard?token=SHOULD_NOT_LEAK"),
								},
							},
						},
					})
				case "Network.enable":
					if sid == "sess-main" {
						cdpMu.Lock()
						pageNetEnabled = true
						cdpMu.Unlock()
					}
					_ = sc.writeJSON(map[string]any{"id": int(id), "sessionId": sid, "result": map[string]any{}})
				default:
					_ = sc.writeJSON(map[string]any{"id": int(id), "sessionId": sid, "result": map[string]any{}})
				}
			}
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
			return pn.dial(ctx, network, addr)
		}
	}

	policyDir := t.TempDir()
	dataDir := t.TempDir()
	cfg := &config.Config{
		Listen:              ":8080",
		Driver:              config.DriverSelkies,
		DockerAddr:          "unix:///var/run/docker-proxy/docker.sock",
		DockerAPIVersion:    "v1.45",
		TargetContainer:     "ange-chrome-browser",
		UpstreamAddr:        selkiesSrv.HostPort,
		UpstreamUser:        "ange",
		UpstreamPass:        "pass",
		CDPAddr:             cdpSrv.HostPort,
		DataDir:             dataDir,
		ChromePolicyDir:     policyDir,
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     120 * time.Second,
		StopTimeout:         5 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          time.Hour,
		KeepAliveMaxMin:     360,
		AllowedProbeProxies: []string{"127.0.0.1"},
		ProbeMaxConcurrency: 2,
		TrustProxy:          true,
		InsecureCookie:      true,
		APISecret:           strings.Repeat("Z", 32),
		SessionSecret:       strings.Repeat("S", 32),
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	_, diagKey, err := st.CreateAPIKey(store.CreateKeyInput{
		Name:      "Open-Box Diag",
		Caller:    "open-box",
		Namespace: "open-box",
		Scopes:    []string{store.ScopeBrowserRead, store.ScopeBrowserLaunch, store.ScopeBrowserControl},
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	_, roKey, err := st.CreateAPIKey(store.CreateKeyInput{
		Name:      "ReadOnly",
		Caller:    "ro",
		Namespace: "open-box",
		Scopes:    []string{store.ScopeBrowserRead},
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey ro: %v", err)
	}

	dockerCli, _ := dockerctl.NewClientWithDialer(cfg.DockerAddr, cfg.DockerAPIVersion, routerDial)
	drv, _ := driver.NewWithDialer(cfg, routerDial)
	cdpCli := cdp.NewClientWithDialer(cfg.CDPAddr, true, routerDial)
	defer cdpCli.Close()
	mgr := lifecycle.NewManager(dockerCli, drv, cdpCli, lifecycle.Options{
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
		Config:              cfg,
		Store:               st,
		Driver:              drv,
		Lifecycle:           mgr,
		Proxy:               px,
		CDP:                 cdpCli,
		ProxyBridgeListenFn: pn.listen,
		ProxyBridgeDialFn:   pn.dial,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer srvHandler.Close()

	gw := testpipe.NewServer(srvHandler)
	defer gw.Close()
	apiClient := gw.Client()

	doReq := func(token, method, path string, payload any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if payload != nil {
			raw, _ := json.Marshal(payload)
			rdr = bytes.NewReader(raw)
		}
		req, _ := http.NewRequest(method, gw.BaseURL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+token)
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

	// 1) Non-streaming GET /api/v1/workspaces/telemetry while SLEEPING -> 200 OK without waking!
	resp, body := doReq(roKey, http.MethodGet, "/api/v1/workspaces/telemetry?userId=openbox-diag", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sleeping telemetry status=%d body=%s", resp.StatusCode, body)
	}
	var telResp struct {
		State       lifecycle.State       `json:"state"`
		Seq         uint64                `json:"seq"`
		ActiveURL   string                `json:"activeUrl"`
		ActiveTitle string                `json:"activeTitle"`
		Domains     []cdp.DomainTelemetry `json:"domains"`
	}
	if err := json.Unmarshal(body, &telResp); err != nil {
		t.Fatalf("unmarshal sleeping telemetry: %v", err)
	}
	if telResp.State != lifecycle.StateSleeping || telResp.Seq != 0 || len(telResp.Domains) != 0 || dockerStarts.Load() != 0 {
		t.Fatalf("unexpected sleeping telemetry or unwanted wake: resp=%+v starts=%d", telResp, dockerStarts.Load())
	}

	// 2) Bind workspace proxy and wake container to READY.
	resp, _ = doReq(diagKey, http.MethodPut, "/api/v1/workspaces/proxy", map[string]any{
		"userId":      "openbox-diag",
		"proxyServer": socksPrefix + "ob:secret@127.0.0.1:" + upstreamPort,
		"ttlSec":      120,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bind proxy status=%d", resp.StatusCode)
	}
	containerRunning.Store(true)
	if err := mgr.SyncState(context.Background()); err != nil || mgr.State() != lifecycle.StateReady {
		t.Fatalf("SyncState READY failed: err=%v state=%s", err, mgr.State())
	}

	// 3) Connect SSE stream GET /api/v1/workspaces/telemetry?userId=openbox-diag&stream=1
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, gw.BaseURL+"/api/v1/workspaces/telemetry?userId=openbox-diag&stream=1", nil)
	sseReq.Header.Set("Authorization", "Bearer "+roKey)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseHTTP := &http.Client{Transport: gw.Transport()}
	sseResp, err := sseHTTP.Do(sseReq)
	if err != nil {
		t.Fatalf("open SSE telemetry: %v", err)
	}
	defer sseResp.Body.Close()

	if !strings.Contains(sseResp.Header.Get("Content-Type"), "text/event-stream") || sseResp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("unexpected SSE headers: %+v", sseResp.Header)
	}

	sseReader := bufio.NewReader(sseResp.Body)
	nextTelemetryFrame := func() ([]byte, error) {
		var evName string
		var dataLine string
		for {
			line, err := sseReader.ReadString('\n')
			if err != nil {
				return nil, err
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				if evName == "telemetry" && dataLine != "" {
					return []byte(dataLine), nil
				}
				evName = ""
				dataLine = ""
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			if strings.HasPrefix(line, "event:") {
				evName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				dataLine = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
		}
	}

	// Read initial SSE frame.
	frame1Raw, err := nextTelemetryFrame()
	if err != nil {
		t.Fatalf("read initial SSE frame: %v", err)
	}
	if strings.Contains(string(frame1Raw), "SHOULD_NOT_LEAK") {
		t.Fatalf("initial SSE frame leaked activeUrl query token: %s", frame1Raw)
	}

	// Wait for page Network.enable, then emit an OOPIF Turnstile error & main page XHR.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cdpMu.Lock()
		ok := pageNetEnabled && browserWS != nil
		cdpMu.Unlock()
		if ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	cdpMu.Lock()
	bws := browserWS
	cdpMu.Unlock()
	if bws == nil {
		t.Fatal("expected active browserWS after telemetry SSE connected")
	}

	_ = bws.writeJSON(map[string]any{
		"sessionId": "sess-cf",
		"method":    "Network.requestWillBeSent",
		"params": map[string]any{
			"requestId": "req-cf-1",
			"timestamp": 10.0,
			"type":      "Script",
			"request":   map[string]any{"url": buildTestURL("https", "://", hostCF, "/turnstile/api?secret=123")},
		},
	})
	_ = bws.writeJSON(map[string]any{
		"sessionId": "sess-cf",
		"method":    "Network.loadingFailed",
		"params": map[string]any{
			"requestId": "req-cf-1",
			"timestamp": 10.4,
			"type":      "Script",
			"errorText": "net::ERR_CONNECTION_TIMED_OUT",
		},
	})

	// Read incremental SSE frame pushed after 300ms throttle window.
	var gotCF bool
	for attempt := 0; attempt < 4 && !gotCF; attempt++ {
		frameRaw, fErr := nextTelemetryFrame()
		if fErr != nil {
			t.Fatalf("read incremental SSE frame: %v", fErr)
		}
		if strings.Contains(string(frameRaw), "secret=123") || strings.Contains(string(frameRaw), "SHOULD_NOT_LEAK") {
			t.Fatalf("SSE frame leaked query secret: %s", frameRaw)
		}
		var frame struct {
			State   lifecycle.State       `json:"state"`
			Seq     uint64                `json:"seq"`
			Domains []cdp.DomainTelemetry `json:"domains"`
		}
		_ = json.Unmarshal(frameRaw, &frame)
		for _, d := range frame.Domains {
			if d.Domain == hostCF && d.FailCount == 1 {
				gotCF = true
			}
		}
	}
	if !gotCF {
		t.Fatalf("did not receive %s failure domain over SSE", hostCF)
	}
	// A reconnect frame marked reset must repopulate the entire list even
	// when the client last saw the current sequence or a previous process.
	currentSeq := cdpCli.Telemetry().Snapshot(0).Seq
	for _, tc := range []struct {
		cursor uint64
		reset  bool
	}{{currentSeq, true}, {currentSeq + 1000, false}} {
		got, _, _ := srvHandler.buildWorkspaceTelemetryPayload(sseCtx, &workspaceRuntime{cdp: cdpCli}, mgr.Status(), tc.cursor, tc.reset)
		if !got.Reset || len(got.Domains) == 0 {
			t.Fatalf("reconnect at seq=%d failed to restore snapshot: %+v", tc.cursor, got)
		}
	}
	sseCancel()

	// 4) Invalid key returns 401; read-only key gets 403; diagKey clears telemetry while preserving cookies!
	resp, _ = doReq("agc_invalid_key", http.MethodPost, "/api/v1/workspaces/telemetry/clear", map[string]any{"userId": "openbox-diag"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid key on telemetry/clear, got %d", resp.StatusCode)
	}
	resp, _ = doReq(roKey, http.MethodPost, "/api/v1/workspaces/telemetry/clear", map[string]any{"userId": "openbox-diag"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only key on telemetry/clear, got %d", resp.StatusCode)
	}

	resp, body = doReq(diagKey, http.MethodPost, "/api/v1/workspaces/telemetry/clear", map[string]any{
		"userId": "openbox-diag",
		"reload": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("telemetry/clear expected 200, got %d: %s", resp.StatusCode, body)
	}
	resp, body = doReq(roKey, http.MethodGet, "/api/v1/workspaces/telemetry?userId=openbox-diag", nil)
	_ = json.Unmarshal(body, &telResp)
	if len(telResp.Domains) != 0 {
		t.Fatalf("expected 0 domains after telemetry/clear, got %+v", telResp.Domains)
	}
	cdpMu.Lock()
	if cookiesCleared != 0 || len(reloads) == 0 {
		cdpMu.Unlock()
		t.Fatalf("telemetry/clear(reload=true) must NOT clear cookies (got %d) and MUST reload (got %v)", cookiesCleared, reloads)
	}
	cdpMu.Unlock()

	// 5) POST /api/v1/workspaces/reload (clearBrowserCache + ignoreCache + back + forward)
	for _, act := range []string{"reload", "back", "forward"} {
		resp, body = doReq(diagKey, http.MethodPost, "/api/v1/workspaces/reload", map[string]any{
			"userId":            "openbox-diag",
			"ignoreCache":       true,
			"clearBrowserCache": act == "reload",
			"action":            act,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("workspaces/reload(%s) failed: %d %s", act, resp.StatusCode, body)
		}
	}
	cdpMu.Lock()
	if cacheCleared < 1 || len(historyEntries) != 2 || historyEntries[0] != 11 || historyEntries[1] != 33 {
		cdpMu.Unlock()
		t.Fatalf("unexpected reload/history state: cacheCleared=%d historyEntries=%v", cacheCleared, historyEntries)
	}
	cdpMu.Unlock()

	// 6) POST /api/v1/workspaces/reset -> clears cookies/cache/storage, closes extra tabs, unbinds proxy + cleans ManagedPolicy, sleeps container!
	resp, body = doReq(diagKey, http.MethodPost, "/api/v1/workspaces/reset", map[string]any{
		"userId": "openbox-diag",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("workspaces/reset expected 200, got %d: %s", resp.StatusCode, body)
	}
	var resetOut struct {
		OK    bool            `json:"ok"`
		State lifecycle.State `json:"state"`
	}
	_ = json.Unmarshal(body, &resetOut)
	if !resetOut.OK || resetOut.State != lifecycle.StateSleeping || mgr.State() != lifecycle.StateSleeping {
		t.Fatalf("expected SLEEPING after reset, got resp=%+v mgr=%s", resetOut, mgr.State())
	}

	cdpMu.Lock()
	gotCookies := cookiesCleared
	gotOrigins := append([]string(nil), clearedOrigins...)
	gotClosedTabs := append([]string(nil), closedTabs...)
	cdpMu.Unlock()
	if gotCookies < 1 || len(gotOrigins) < 2 || len(gotClosedTabs) != 1 || gotClosedTabs[0] != "tab-2" {
		t.Fatalf("reset trace cleanup incomplete: cookies=%d origins=%v closedTabs=%v", gotCookies, gotOrigins, gotClosedTabs)
	}

	// Verify ManagedPolicy ProxySettings was stripped upon reset!
	polRaw, err := os.ReadFile(filepath.Join(policyDir, store.PolicyDirName("open-box"), store.ChromeManagedPolicyFileName))
	if err != nil {
		t.Fatalf("read policy after reset: %v", err)
	}
	var polMap map[string]any
	_ = json.Unmarshal(polRaw, &polMap)
	if _, hasProxy := polMap["ProxySettings"]; hasProxy {
		t.Fatalf("expected ProxySettings removed after workspaces/reset, got %+v", polMap)
	}
}

func TestHandleAPIOpenInPlaceAndAsyncSlowTarget(t *testing.T) {
	hostExisting := strings.Join([]string{"console", "example", "com"}, ".")
	hostBlackhole := strings.Join([]string{"stalled", "example", "net"}, ".")

	var (
		containerRunning atomic.Bool
		dockerStarts     atomic.Int32
		newTabHits       atomic.Int32
		autoAttached     atomic.Bool

		cdpMu         sync.Mutex
		pageMethods   []string
		navigatedURLs []string
		releaseStall  = make(chan struct{})
	)
	defer close(releaseStall)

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
			dockerStarts.Add(1)
			containerRunning.Store(true)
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
		w.WriteHeader(http.StatusOK)
	}))
	defer selkiesSrv.Close()

	var cdpSrv *testpipe.Server
	cdpSrv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !containerRunning.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch {
		case r.URL.Path == "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"Browser":              "Chrome/136.0",
				"webSocketDebuggerUrl": buildTestURL("ws", "://", cdpSrv.HostPort, "/devtools/browser/root"),
			})
		case r.URL.Path == "/json/list":
			_ = json.NewEncoder(w).Encode([]map[string]string{
				{
					"id":                   "tab-active",
					"type":                 "page",
					"title":                "Existing Page",
					"url":                  buildTestURL("https", "://", hostExisting, "/step1"),
					"webSocketDebuggerUrl": buildTestURL("ws", "://", cdpSrv.HostPort, "/devtools/page/tab-active"),
				},
			})
		case r.URL.Path == "/json/new":
			newTabHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/devtools/browser/root":
			sc, err := upgradeServerMockCDPWS(w, r)
			if err != nil {
				return
			}
			defer sc.Close()
			for {
				msg, err := sc.readJSON()
				if err != nil {
					return
				}
				id, _ := msg["id"].(float64)
				method, _ := msg["method"].(string)
				sid, _ := msg["sessionId"].(string)
				if method == "Target.setAutoAttach" && sid == "" {
					autoAttached.Store(true)
				}
				if method == "Target.getTargets" {
					_ = sc.writeJSON(map[string]any{
						"id":     int(id),
						"result": map[string]any{"targetInfos": []map[string]any{}},
					})
					continue
				}
				_ = sc.writeJSON(map[string]any{"id": int(id), "sessionId": sid, "result": map[string]any{}})
			}
		case r.URL.Path == "/devtools/page/tab-active":
			sc, err := upgradeServerMockCDPWS(w, r)
			if err != nil {
				return
			}
			defer sc.Close()
			for {
				msg, err := sc.readJSON()
				if err != nil {
					return
				}
				id, _ := msg["id"].(float64)
				method, _ := msg["method"].(string)
				params, _ := msg["params"].(map[string]any)
				cdpMu.Lock()
				pageMethods = append(pageMethods, method)
				if method == "Page.navigate" {
					if u, _ := params["url"].(string); u != "" {
						navigatedURLs = append(navigatedURLs, u)
					}
				}
				cdpMu.Unlock()

				if method == "Page.navigate" {
					// Simulate a broken/blackholed site stalling Page.navigate RPC response > 3.5s.
					select {
					case <-releaseStall:
					case <-time.After(3800 * time.Millisecond):
					}
					return
				}
				_ = sc.writeJSON(map[string]any{"id": int(id), "result": map[string]any{}})
			}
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
		default:
			return dockerSrv.Listener.DialContext(ctx, network, addr)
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
		CDPAddr:             cdpSrv.HostPort,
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
		InsecureCookie:      true,
		APISecret:           strings.Repeat("Z", 32),
		SessionSecret:       strings.Repeat("S", 32),
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	_, launchKey, err := st.CreateAPIKey(store.CreateKeyInput{
		Name:      "Open-Box Troubleshoot",
		Caller:    "open-box",
		Namespace: "open-box",
		Scopes:    []string{store.ScopeBrowserRead, store.ScopeBrowserLaunch, store.ScopeBrowserControl},
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	dockerCli, _ := dockerctl.NewClientWithDialer(cfg.DockerAddr, cfg.DockerAPIVersion, routerDial)
	drv, _ := driver.NewWithDialer(cfg, routerDial)
	cdpCli := cdp.NewClientWithDialer(cfg.CDPAddr, true, routerDial)
	defer cdpCli.Close()
	mgr := lifecycle.NewManager(dockerCli, drv, cdpCli, lifecycle.Options{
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
		CDP:       cdpCli,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer srvHandler.Close()

	gw := testpipe.NewServer(srvHandler)
	defer gw.Close()

	stalledTarget := buildTestURL("https", "://", hostBlackhole, "/broken-tls")
	rawPayload, _ := json.Marshal(map[string]any{
		"userId":  "openbox-diag",
		"url":     stalledTarget,
		"wakeNow": true,
		"inPlace": true,
		"async":   true,
	})
	req, _ := http.NewRequest(http.MethodPost, gw.BaseURL+"/api/v1/open", bytes.NewReader(rawPayload))
	req.Header.Set("Authorization", "Bearer "+launchKey)
	req.Header.Set("Content-Type", "application/json")

	start := time.Now()
	resp, err := gw.Client().Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/open: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	elapsed := time.Since(start)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on stalled site with inPlace+async, got %d: %s", resp.StatusCode, respBody)
	}
	if elapsed < 2200*time.Millisecond || elapsed > 3400*time.Millisecond {
		t.Fatalf("expected /api/v1/open to return in ~2.5s without 502, took %v", elapsed)
	}
	if dockerStarts.Load() != 1 {
		t.Fatalf("expected container cold-wake with empty wake target (1 start), got %d", dockerStarts.Load())
	}
	if !autoAttached.Load() {
		t.Fatal("expected TelemetryCollector Target.setAutoAttach mounted before navigating")
	}
	if newTabHits.Load() != 0 {
		t.Fatalf("expected existing non-blank tab reused in-place (0 /json/new calls), got %d", newTabHits.Load())
	}

	cdpMu.Lock()
	gotMethods := append([]string(nil), pageMethods...)
	gotURLs := append([]string(nil), navigatedURLs...)
	cdpMu.Unlock()
	if len(gotMethods) != 2 || gotMethods[0] != "Page.bringToFront" || gotMethods[1] != "Page.navigate" {
		t.Fatalf("unexpected page RPC methods: %v, want [Page.bringToFront Page.navigate]", gotMethods)
	}
	if len(gotURLs) != 1 || gotURLs[0] != stalledTarget {
		t.Fatalf("unexpected navigated URLs: %v, want [%s]", gotURLs, stalledTarget)
	}
}
