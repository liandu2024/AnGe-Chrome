package cdp

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/testpipe"
)

func buildCDPTelTestURL(scheme, host, pathAndQuery string) string {
	return scheme + "://" + host + pathAndQuery
}

type mockCDPServerConn struct {
	conn    net.Conn
	writeMu sync.Mutex
}

func upgradeMockCDPWS(w http.ResponseWriter, r *http.Request) (*mockCDPServerConn, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, fmt.Errorf("response writer does not implement Hijacker")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	h := sha1.New()
	_, _ = io.WriteString(h, r.Header.Get("Sec-WebSocket-Key")+wsGUID)
	accept := base64.StdEncoding.EncodeToString(h.Sum(nil))
	_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &mockCDPServerConn{conn: conn}, nil
}

func (m *mockCDPServerConn) readJSON() (map[string]any, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(m.conn, hdr[:]); err != nil {
		return nil, err
	}
	opcode := hdr[0] & 0x0F
	if opcode == 0x8 {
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

func (m *mockCDPServerConn) writeJSON(v any) error {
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

func (m *mockCDPServerConn) Close() error {
	return m.conn.Close()
}

type telemetryRecordedCDPCall struct {
	SessionID string
	Method    string
	Params    map[string]any
}

func TestTelemetryCollector_MultiTargetSanitizationEvictionAndClearVsReset(t *testing.T) {
	hostApp := strings.Join([]string{"app", "example", "com"}, ".")
	hostAppMixed := strings.Join([]string{"App", "Example", "COM"}, ".")
	hostDocs := strings.Join([]string{"docs", "example", "org"}, ".")
	hostCF := strings.Join([]string{"challenges", "turnstile-test", "example"}, ".")
	hostAPI := strings.Join([]string{"api", "provider-test", "example"}, ".")
	hostCDN := strings.Join([]string{"cdn", "example", "net"}, ".")

	var (
		mu             sync.Mutex
		calls          []telemetryRecordedCDPCall
		browserConn    *mockCDPServerConn
		closedTabs     []string
		cookiesCleared int
		cacheCleared   int
		clearedOrigins []string
		reloadedIgnore []bool
		navigatedHist  []int
		networkEnabled = make(map[string]map[string]any)
	)

	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"Browser":              "Chrome/136.0.0.0",
				"webSocketDebuggerUrl": buildCDPTelTestURL("ws", srv.HostPort, "/devtools/browser/root"),
			})
		case r.URL.Path == "/json/list":
			_ = json.NewEncoder(w).Encode([]map[string]string{
				{
					"id":                   "page-main",
					"type":                 "page",
					"title":                "Example Console",
					"url":                  buildCDPTelTestURL("https", hostApp, "/dashboard?jwt=topsecret"),
					"webSocketDebuggerUrl": buildCDPTelTestURL("ws", srv.HostPort, "/devtools/page/page-main"),
				},
				{
					"id":                   "page-extra",
					"type":                 "page",
					"title":                "Extra Tab",
					"url":                  buildCDPTelTestURL("https", hostDocs, "/guide"),
					"webSocketDebuggerUrl": buildCDPTelTestURL("ws", srv.HostPort, "/devtools/page/page-extra"),
				},
			})
		case strings.HasPrefix(r.URL.Path, "/json/close/"):
			tabID := strings.TrimPrefix(r.URL.Path, "/json/close/")
			mu.Lock()
			closedTabs = append(closedTabs, tabID)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case strings.HasPrefix(r.URL.Path, "/devtools/page/"):
			sc, err := upgradeMockCDPWS(w, r)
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

				mu.Lock()
				calls = append(calls, telemetryRecordedCDPCall{Method: method, Params: params})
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
					reloadedIgnore = append(reloadedIgnore, ig)
				case "Page.navigateToHistoryEntry":
					if eid, ok := params["entryId"].(float64); ok {
						navigatedHist = append(navigatedHist, int(eid))
					}
				}
				mu.Unlock()

				if method == "Page.getNavigationHistory" {
					_ = sc.writeJSON(map[string]any{
						"id": int(id),
						"result": map[string]any{
							"currentIndex": 1,
							"entries": []map[string]any{
								{"id": 101, "url": buildCDPTelTestURL("https", hostApp, "/step1")},
								{"id": 102, "url": buildCDPTelTestURL("https", hostApp, "/step2")},
								{"id": 103, "url": buildCDPTelTestURL("https", hostApp, "/step3")},
							},
						},
					})
					continue
				}
				_ = sc.writeJSON(map[string]any{"id": int(id), "result": map[string]any{}})
			}
		case r.URL.Path == "/devtools/browser/root":
			sc, err := upgradeMockCDPWS(w, r)
			if err != nil {
				return
			}
			mu.Lock()
			browserConn = sc
			mu.Unlock()
			defer sc.Close()

			for {
				msg, err := sc.readJSON()
				if err != nil {
					return
				}
				id, _ := msg["id"].(float64)
				method, _ := msg["method"].(string)
				sid, _ := msg["sessionId"].(string)
				params, _ := msg["params"].(map[string]any)

				mu.Lock()
				calls = append(calls, telemetryRecordedCDPCall{SessionID: sid, Method: method, Params: params})
				if method == "Network.enable" && sid != "" {
					networkEnabled[sid] = params
				}
				if method == "Network.clearBrowserCookies" {
					cookiesCleared++
				}
				if method == "Network.clearBrowserCache" {
					cacheCleared++
				}
				if method == "Storage.clearDataForOrigin" {
					if orig, _ := params["origin"].(string); orig != "" {
						clearedOrigins = append(clearedOrigins, orig)
					}
				}
				mu.Unlock()

				switch method {
				case "Target.setAutoAttach":
					_ = sc.writeJSON(map[string]any{"id": int(id), "sessionId": sid, "result": map[string]any{}})
					if sid == "" {
						for _, item := range []struct {
							sid, tid, typ, url, title string
						}{
							{"sess-page", "page-main", "page", buildCDPTelTestURL("https", hostApp, "/dashboard?jwt=topsecret"), "Example Console"},
							{"sess-oopif", "iframe-cf", "iframe", buildCDPTelTestURL("https", hostCF, "/turnstile?sitekey=secret"), ""},
							{"sess-sw", "sw-1", "service_worker", buildCDPTelTestURL("https", hostApp, "/sw"), ""},
						} {
							_ = sc.writeJSON(map[string]any{
								"method": "Target.attachedToTarget",
								"params": map[string]any{
									"sessionId":          item.sid,
									"waitingForDebugger": false,
									"targetInfo": map[string]any{
										"targetId": item.tid,
										"type":     item.typ,
										"url":      item.url,
										"title":    item.title,
									},
								},
							})
						}
					}
				case "Target.getTargets":
					_ = sc.writeJSON(map[string]any{
						"id": int(id),
						"result": map[string]any{
							"targetInfos": []map[string]any{
								{"targetId": "page-main", "type": "page", "url": buildCDPTelTestURL("https", hostApp, "/dashboard?jwt=topsecret"), "title": "Example Console"},
								{"targetId": "worker-1", "type": "shared_worker", "url": buildCDPTelTestURL("https", hostCDN, "/shared"), "title": ""},
							},
						},
					})
				case "Target.attachToTarget":
					tid, _ := params["targetId"].(string)
					newSID := "sess-" + tid
					_ = sc.writeJSON(map[string]any{
						"id":     int(id),
						"result": map[string]any{"sessionId": newSID},
					})
				default:
					_ = sc.writeJSON(map[string]any{"id": int(id), "sessionId": sid, "result": map[string]any{}})
				}
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, func(ctx context.Context, network, addr string) (net.Conn, error) {
		return srv.Listener.DialContext(ctx, network, addr)
	})
	defer cli.Close()

	tc := cli.Telemetry()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := tc.EnsureStarted(ctx); err != nil {
		t.Fatalf("EnsureStarted: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		nEnabled := len(networkEnabled)
		mu.Unlock()
		if nEnabled >= 4 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	for _, wantSID := range []string{"sess-page", "sess-oopif", "sess-sw", "sess-worker-1"} {
		p, ok := networkEnabled[wantSID]
		if !ok {
			mu.Unlock()
			t.Fatalf("expected Network.enable on session %q, got %v", wantSID, networkEnabled)
		}
		if p["maxPostDataSize"] != float64(0) || p["maxResourceBufferSize"] != float64(0) || p["maxTotalBufferSize"] != float64(0) {
			mu.Unlock()
			t.Fatalf("Network.enable on %s must pass zero buffer limits, got %+v", wantSID, p)
		}
	}
	sc := browserConn
	mu.Unlock()

	emit := func(sessionID, method string, params map[string]any) {
		if err := sc.writeJSON(map[string]any{
			"sessionId": sessionID,
			"method":    method,
			"params":    params,
		}); err != nil {
			t.Fatalf("emit %s: %v", method, err)
		}
	}

	for idx, ignoredURL := range []string{
		"data:text/plain;base64,SGVsbG8=",
		"blob:" + buildCDPTelTestURL("https", hostApp, "/uuid-1"),
		"about:blank",
		buildCDPTelTestURL("chrome", "settings", "/people"),
		buildCDPTelTestURL("chrome-extension", "abcdefghijklmnopabcdefghijklmnop", "/popup"),
		buildCDPTelTestURL("devtools", "devtools", "/bundled/inspector"),
	} {
		emit("sess-page", "Network.requestWillBeSent", map[string]any{
			"requestId": fmt.Sprintf("ign-%d", idx),
			"timestamp": 10.0,
			"type":      "Other",
			"request":   map[string]any{"url": ignoredURL},
		})
	}

	for i, pth := range []string{"/login", "/api/v1/user", "/api/v1/keys", "/api/v1/extra"} {
		reqID := fmt.Sprintf("main-%d", i)
		rType := "XHR"
		if i == 0 {
			rType = "Document"
		}
		emit("sess-page", "Network.requestWillBeSent", map[string]any{
			"requestId": reqID,
			"timestamp": 100.0,
			"type":      rType,
			"request": map[string]any{
				"url":     buildCDPTelTestURL("https", "leakedUser:leakedPass@"+hostAppMixed+".", pth+"?access_token=SUPER_SECRET_123&code=abc#fragSecret"),
				"headers": map[string]any{"Cookie": "sid=TOP_SECRET_COOKIE", "Authorization": "Bearer TOP_SECRET_BEARER"},
			},
		})
		emit("sess-page", "Network.responseReceived", map[string]any{
			"requestId": reqID,
			"timestamp": 100.12,
			"type":      rType,
			"response": map[string]any{
				"url":             buildCDPTelTestURL("https", hostAppMixed, pth),
				"status":          200,
				"remoteIPAddress": strings.Join([]string{"93", "184", "216", "34"}, "."),
				"fromDiskCache":   i == 2,
				"headers":         map[string]any{"Set-Cookie": "sid=TOP_SECRET_COOKIE"},
			},
		})
		emit("sess-page", "Network.loadingFinished", map[string]any{
			"requestId": reqID,
			"timestamp": 100.25,
		})
	}

	emit("sess-oopif", "Network.requestWillBeSent", map[string]any{
		"requestId": "cf-1",
		"timestamp": 50.0,
		"type":      "Script",
		"request": map[string]any{
			"url": buildCDPTelTestURL("https", hostCF, "/turnstile/v0/challenge?sitekey=0x4AAAAAA_SECRET"),
		},
	})
	emit("sess-oopif", "Network.loadingFailed", map[string]any{
		"requestId": "cf-1",
		"timestamp": 51.5,
		"type":      "Script",
		"errorText": "net::ERR_PROXY_CONNECTION_FAILED",
	})

	emit("sess-sw", "Network.requestWillBeSent", map[string]any{
		"requestId": "sw-req-1",
		"timestamp": 110.0,
		"type":      "Fetch",
		"request": map[string]any{
			"url": buildCDPTelTestURL("https", hostAPI, "/v1/models?key=sk-secret"),
		},
	})
	emit("sess-sw", "Network.responseReceived", map[string]any{
		"requestId": "sw-req-1",
		"timestamp": 110.05,
		"type":      "Fetch",
		"response": map[string]any{
			"url":               buildCDPTelTestURL("https", hostAPI, "/v1/models"),
			"status":            403,
			"fromServiceWorker": true,
		},
	})
	emit("sess-sw", "Network.loadingFinished", map[string]any{
		"requestId": "sw-req-1",
		"timestamp": 110.08,
	})

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap := tc.Snapshot(0)
		if len(snap.Domains) >= 3 {
			var foundApp, foundCF, foundOA bool
			for _, d := range snap.Domains {
				if d.Domain == hostApp && d.TotalCount == 4 && d.MaxElapsedMs >= 249 {
					foundApp = true
				}
				if d.Domain == hostCF && d.FailCount == 1 {
					foundCF = true
				}
				if d.Domain == hostAPI && d.LastStatus == 403 {
					foundOA = true
				}
			}
			if foundApp && foundCF && foundOA {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}

	snap := tc.Snapshot(0)
	if len(snap.Domains) != 3 {
		t.Fatalf("expected exactly 3 domains (ignored schemes excluded), got %d: %+v", len(snap.Domains), snap.Domains)
	}
	rawJSON, _ := json.Marshal(snap)
	for _, forbidden := range []string{"leakedUser", "leakedPass", "SUPER_SECRET_123", "fragSecret", "TOP_SECRET_COOKIE", "TOP_SECRET_BEARER", "0x4AAAAAA_SECRET", "sk-secret", "jwt=topsecret"} {
		if strings.Contains(string(rawJSON), forbidden) {
			t.Fatalf("telemetry snapshot leaked sensitive substring %q: %s", forbidden, rawJSON)
		}
	}

	byDom := make(map[string]DomainTelemetry, len(snap.Domains))
	for _, d := range snap.Domains {
		byDom[d.Domain] = d
	}
	appDom := byDom[hostApp]
	wantIP := strings.Join([]string{"93", "184", "216", "34"}, ".")
	if appDom.TotalCount != 4 || appDom.FromCacheCount != 1 || appDom.LastStatus != 200 || appDom.RemoteIP != wantIP {
		t.Fatalf("unexpected app telemetry: %+v", appDom)
	}
	if len(appDom.SamplePaths) != 3 || appDom.SamplePaths[0] != "/login" || appDom.SamplePaths[2] != "/api/v1/keys" {
		t.Fatalf("expected max 3 sanitized samplePaths, got %+v", appDom.SamplePaths)
	}
	cfDom := byDom[hostCF]
	if cfDom.FailCount != 1 || cfDom.LastError != "net::ERR_PROXY_CONNECTION_FAILED" || cfDom.MaxElapsedMs < 1499 {
		t.Fatalf("unexpected cf telemetry: %+v", cfDom)
	}

	for i := 0; i < 205; i++ {
		reqID := fmt.Sprintf("bulk-%d", i)
		host := fmt.Sprintf("static-%03d-cdn-test", i) + ".example"
		emit("sess-page", "Network.requestWillBeSent", map[string]any{
			"requestId": reqID,
			"timestamp": 200.0 + float64(i),
			"type":      "Image",
			"request":   map[string]any{"url": buildCDPTelTestURL("https", host, "/img?sig=secret")},
		})
		emit("sess-page", "Network.loadingFinished", map[string]any{
			"requestId": reqID,
			"timestamp": 200.01 + float64(i),
		})
	}

	// Each request produces two sequence changes. A final ordered event
	// confirms all 410 queued updates have run before checking eviction/clear.
	emit("", "Target.targetInfoChanged", map[string]any{
		"targetInfo": map[string]any{"targetId": "page-main", "type": "page", "url": "https://app.example.com/done", "title": "bulk complete"},
	})
	deadline = time.Now().Add(2 * time.Second)
	for tc.Snapshot(0).ActiveTitle != "bulk complete" {
		if time.Now().After(deadline) {
			t.Fatal("telemetry queue did not process the final event")
		}
		time.Sleep(5 * time.Millisecond)
	}

	evictedSnap := tc.Snapshot(0)
	if len(evictedSnap.Domains) != MaxTelemetryDomains {
		t.Fatalf("expected ring bounded at %d domains, got %d", MaxTelemetryDomains, len(evictedSnap.Domains))
	}
	var cfSurvived bool
	appEvicted := true
	for _, d := range evictedSnap.Domains {
		if d.Domain == hostCF {
			cfSurvived = true
		}
		if d.Domain == hostApp {
			appEvicted = false
		}
	}
	if !cfSurvived {
		t.Fatal("expected failed domain (FailCount=1) to survive 200-domain eviction")
	}
	if !appEvicted {
		t.Fatal("expected oldest FailCount=0 domain to be evicted first")
	}

	prevSeq := evictedSnap.Seq
	newSeq := tc.Clear()
	if newSeq <= prevSeq {
		t.Fatalf("Clear() seq = %d, want > %d", newSeq, prevSeq)
	}
	clearedSnap := tc.Snapshot(0)
	if len(clearedSnap.Domains) != 0 {
		t.Fatalf("expected 0 domains after Clear(), got %d", len(clearedSnap.Domains))
	}
	mu.Lock()
	if cookiesCleared != 0 {
		mu.Unlock()
		t.Fatalf("Clear() must NOT clear browser cookies, got cookiesCleared=%d", cookiesCleared)
	}
	mu.Unlock()

	if err := cli.ReloadWorkspace(ctx, ReloadOptions{
		IgnoreCache:       true,
		ClearBrowserCache: true,
		Action:            "reload",
	}); err != nil {
		t.Fatalf("ReloadWorkspace(reload): %v", err)
	}
	if err := cli.ReloadWorkspace(ctx, ReloadOptions{Action: "back"}); err != nil {
		t.Fatalf("ReloadWorkspace(back): %v", err)
	}
	if err := cli.ReloadWorkspace(ctx, ReloadOptions{Action: "forward"}); err != nil {
		t.Fatalf("ReloadWorkspace(forward): %v", err)
	}
	mu.Lock()
	if cacheCleared < 1 || len(reloadedIgnore) != 1 || !reloadedIgnore[0] {
		mu.Unlock()
		t.Fatalf("unexpected reload calls: cacheCleared=%d reloadedIgnore=%v", cacheCleared, reloadedIgnore)
	}
	if len(navigatedHist) != 2 || navigatedHist[0] != 101 || navigatedHist[1] != 103 {
		mu.Unlock()
		t.Fatalf("expected back->101 and forward->103, got %v", navigatedHist)
	}
	mu.Unlock()

	if err := cli.ResetWorkspaceSession(ctx); err != nil {
		t.Fatalf("ResetWorkspaceSession: %v", err)
	}
	mu.Lock()
	gotCookies := cookiesCleared
	gotCache := cacheCleared
	gotOrigins := append([]string(nil), clearedOrigins...)
	gotClosed := append([]string(nil), closedTabs...)
	mu.Unlock()

	if gotCookies < 1 || gotCache < 2 {
		t.Fatalf("expected cookies and cache cleared on reset, got cookies=%d cache=%d", gotCookies, gotCache)
	}
	if len(gotOrigins) < 2 {
		t.Fatalf("expected Storage.clearDataForOrigin for open tabs, got %v", gotOrigins)
	}
	if len(gotClosed) != 1 || gotClosed[0] != "page-extra" {
		t.Fatalf("expected extra tab page-extra closed during reset, got %v", gotClosed)
	}
}

func TestReloadWorkspace_HangingTargetReturnsBoundedSuccess(t *testing.T) {
	var (
		mu         sync.Mutex
		gotCache   bool
		gotReload  bool
		reloadDone = make(chan struct{})
	)
	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `[{"id":"page-hang","type":"page","title":"Hang","url":"https://hang.example/","webSocketDebuggerUrl":"ws://%s/devtools/page/hang"}]`, srv.HostPort)
		case "/devtools/page/hang":
			ws, err := upgradeMockCDPWS(w, r)
			if err != nil {
				return
			}
			defer ws.Close()
			for {
				req, err := ws.readJSON()
				if err != nil {
					return
				}
				method, _ := req["method"].(string)
				switch method {
				case "Network.clearBrowserCache":
					mu.Lock()
					gotCache = true
					mu.Unlock()
					_ = ws.writeJSON(map[string]any{"id": req["id"], "result": map[string]any{}})
				case "Page.reload":
					mu.Lock()
					if !gotReload {
						gotReload = true
						close(reloadDone)
					}
					mu.Unlock()
					// Intentionally do not respond to simulate a slow/hanging proxy target blocking commit.
				}
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, false, srv.Listener.DialContext)
	defer cli.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	if err := cli.ReloadWorkspace(ctx, ReloadOptions{
		IgnoreCache:       true,
		ClearBrowserCache: true,
		Action:            "reload",
	}); err != nil {
		t.Fatalf("expected hanging Page.reload to return bounded nil, got %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 3*time.Second {
		t.Fatalf("expected ReloadWorkspace to return within bounded commit wait, took %v", elapsed)
	}

	select {
	case <-reloadDone:
	case <-time.After(time.Second):
		t.Fatal("expected Page.reload frame to reach browser")
	}

	mu.Lock()
	defer mu.Unlock()
	if !gotCache || !gotReload {
		t.Fatalf("expected cache=%v reload=%v both true", gotCache, gotReload)
	}
}

func TestReloadWorkspace_RecoversFromNotAttachedToActivePage(t *testing.T) {
	var (
		mu         sync.Mutex
		reloadHits int
		navURL     string
		closedID   string
	)
	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/json/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(
				w,
				`[{"id":"chrome-ui","type":"page","title":"Tab Search","url":"chrome://tab-search.top-chrome/","webSocketDebuggerUrl":"ws://%s/devtools/page/ui"},{"id":"tab-detached","type":"page","title":"Cloudflare","url":"https://www.cloudflare.com/cdn-cgi/trace","webSocketDebuggerUrl":"ws://%s/devtools/page/detached"}]`,
				srv.HostPort, srv.HostPort,
			)
		case r.URL.Path == "/devtools/page/detached":
			ws, err := upgradeMockCDPWS(w, r)
			if err != nil {
				return
			}
			defer ws.Close()
			for {
				req, err := ws.readJSON()
				if err != nil {
					return
				}
				method, _ := req["method"].(string)
				switch method {
				case "Network.clearBrowserCache":
					_ = ws.writeJSON(map[string]any{"id": req["id"], "result": map[string]any{}})
				case "Page.reload":
					mu.Lock()
					reloadHits++
					mu.Unlock()
					_ = ws.writeJSON(map[string]any{
						"id": req["id"],
						"error": map[string]any{
							"code":    -32000,
							"message": "Not attached to an active page",
						},
					})
				}
			}
		case r.URL.Path == "/json/new":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":"tab-fresh","type":"page","url":"about:blank","webSocketDebuggerUrl":"ws://%s/devtools/page/fresh"}`, srv.HostPort)
		case r.URL.Path == "/devtools/page/fresh":
			ws, err := upgradeMockCDPWS(w, r)
			if err != nil {
				return
			}
			defer ws.Close()
			for {
				req, err := ws.readJSON()
				if err != nil {
					return
				}
				method, _ := req["method"].(string)
				if method == "Page.navigate" {
					if params, ok := req["params"].(map[string]any); ok {
						mu.Lock()
						navURL, _ = params["url"].(string)
						mu.Unlock()
					}
				}
				_ = ws.writeJSON(map[string]any{"id": req["id"], "result": map[string]any{}})
			}
		case strings.HasPrefix(r.URL.Path, "/json/close/"):
			mu.Lock()
			closedID = strings.TrimPrefix(r.URL.Path, "/json/close/")
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Target is closing"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, false, srv.Listener.DialContext)
	defer cli.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := cli.ReloadWorkspace(ctx, ReloadOptions{
		IgnoreCache:       true,
		ClearBrowserCache: true,
		Action:            "reload",
	}); err != nil {
		t.Fatalf("expected ReloadWorkspace to recover from -32000 detached page, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if reloadHits != 2 {
		t.Fatalf("expected 2 reload attempts before fresh-tab fallback, got %d", reloadHits)
	}
	if navURL != "https://www.cloudflare.com/cdn-cgi/trace" {
		t.Fatalf("expected fallback Page.navigate to https://www.cloudflare.com/cdn-cgi/trace, got %q", navURL)
	}
	if closedID != "tab-detached" {
		t.Fatalf("expected detached tab tab-detached closed after replacement, got %q", closedID)
	}
}

func TestTelemetryCollector_BootstrapFailureNoDeadlockAndCanceledIgnored(t *testing.T) {
	// 1. Bootstrap failure (server closes WS immediately after upgrade) must NOT deadlock EnsureStarted / StopAndRelease.
	var failSrv *testpipe.Server
	failSrv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"Browser":              "Chrome/136.0.0.0",
				"webSocketDebuggerUrl": buildCDPTelTestURL("ws", failSrv.HostPort, "/devtools/browser/drop"),
			})
		case "/devtools/browser/drop":
			sc, err := upgradeMockCDPWS(w, r)
			if err != nil {
				return
			}
			_ = sc.Close()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer failSrv.Close()

	cliFail := NewClientWithDialer(failSrv.HostPort, true, failSrv.Listener.DialContext)
	defer cliFail.Close()
	tcFail := cliFail.Telemetry()

	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := tcFail.EnsureStarted(ctx)
		tcFail.StopAndRelease()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected EnsureStarted to fail when browser WS closes during bootstrap")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("EnsureStarted / StopAndRelease deadlocked on bootstrap WS failure")
	}

	// 2. Normal browser cancellation (canceled=true, empty blockedReason) must NOT inflate FailCount.
	tc := NewTelemetryCollector(cliFail)
	reqRaw, _ := json.Marshal(map[string]any{
		"requestId": "req-cancel",
		"timestamp": 10.0,
		"type":      "Fetch",
		"request":   map[string]any{"url": "https://cancel.example.com/api"},
	})
	failRaw, _ := json.Marshal(map[string]any{
		"requestId": "req-cancel",
		"timestamp": 10.05,
		"type":      "Fetch",
		"errorText": "net::ERR_ABORTED",
		"canceled":  true,
	})
	tc.handleRequestWillBeSent("sess-1", json.RawMessage(reqRaw))
	tc.handleLoadingFailed("sess-1", json.RawMessage(failRaw))
	snap := tc.Snapshot(0)
	if len(snap.Domains) != 1 || snap.Domains[0].FailCount != 0 {
		t.Fatalf("expected user/navigation canceled request to keep FailCount=0, got %+v", snap.Domains)
	}
}

func TestTelemetryCollector_SchemePortAndRecoveredMediaHealth(t *testing.T) {
	tc := NewTelemetryCollector(nil)

	// 1. Explicit non-standard port & scheme are captured on DomainTelemetry.
	reqCustomPort, _ := json.Marshal(map[string]any{
		"requestId": "req-port",
		"timestamp": 1.0,
		"type":      "Document",
		"request":   map[string]any{"url": "https://panel.example.cn:4433/home"},
	})
	respCustomPort, _ := json.Marshal(map[string]any{
		"requestId": "req-port",
		"timestamp": 1.02,
		"type":      "Document",
		"response":  map[string]any{"url": "https://panel.example.cn:4433/home", "status": 200},
	})
	tc.handleRequestWillBeSent("s1", json.RawMessage(reqCustomPort))
	tc.handleResponseReceived("s1", json.RawMessage(respCustomPort))

	// 2. HTTP 206 media range abort & ERR_CACHE_OPERATION_NOT_SUPPORTED must NOT count as failures.
	reqMedia1, _ := json.Marshal(map[string]any{
		"requestId": "req-m1",
		"timestamp": 2.0,
		"type":      "Media",
		"request":   map[string]any{"url": "https://v3-web.vod.example.com/seg1.mp4"},
	})
	respMedia1, _ := json.Marshal(map[string]any{
		"requestId": "req-m1",
		"timestamp": 2.02,
		"type":      "Media",
		"response":  map[string]any{"url": "https://v3-web.vod.example.com/seg1.mp4", "status": 206},
	})
	failMedia1, _ := json.Marshal(map[string]any{
		"requestId": "req-m1",
		"timestamp": 2.05,
		"type":      "Media",
		"errorText": "net::ERR_FAILED",
		"canceled":  false,
	})
	reqMedia2, _ := json.Marshal(map[string]any{
		"requestId": "req-m2",
		"timestamp": 2.1,
		"type":      "Media",
		"request":   map[string]any{"url": "https://v3-web.vod.example.com/seg2.mp4"},
	})
	failMedia2, _ := json.Marshal(map[string]any{
		"requestId": "req-m2",
		"timestamp": 2.12,
		"type":      "Media",
		"errorText": "net::ERR_CACHE_OPERATION_NOT_SUPPORTED",
		"canceled":  false,
	})
	tc.handleRequestWillBeSent("s1", json.RawMessage(reqMedia1))
	tc.handleResponseReceived("s1", json.RawMessage(respMedia1))
	tc.handleLoadingFailed("s1", json.RawMessage(failMedia1))
	tc.handleRequestWillBeSent("s1", json.RawMessage(reqMedia2))
	tc.handleLoadingFailed("s1", json.RawMessage(failMedia2))

	// 3. Transient failure followed by healthy 206 response clears stale LastError.
	reqRec1, _ := json.Marshal(map[string]any{
		"requestId": "req-r1",
		"timestamp": 3.0,
		"type":      "Media",
		"request":   map[string]any{"url": "http://recover.example.com/video.mp4"},
	})
	failRec1, _ := json.Marshal(map[string]any{
		"requestId": "req-r1",
		"timestamp": 3.05,
		"type":      "Media",
		"errorText": "net::ERR_CONNECTION_RESET",
		"canceled":  false,
	})
	reqRec2, _ := json.Marshal(map[string]any{
		"requestId": "req-r2",
		"timestamp": 3.1,
		"type":      "Media",
		"request":   map[string]any{"url": "http://recover.example.com/video.mp4"},
	})
	respRec2, _ := json.Marshal(map[string]any{
		"requestId": "req-r2",
		"timestamp": 3.12,
		"type":      "Media",
		"response":  map[string]any{"url": "http://recover.example.com/video.mp4", "status": 206},
	})
	finRec2, _ := json.Marshal(map[string]any{
		"requestId": "req-r2",
		"timestamp": 3.15,
	})
	tc.handleRequestWillBeSent("s1", json.RawMessage(reqRec1))
	tc.handleLoadingFailed("s1", json.RawMessage(failRec1))
	tc.handleRequestWillBeSent("s1", json.RawMessage(reqRec2))
	tc.handleResponseReceived("s1", json.RawMessage(respRec2))
	tc.handleLoadingFinished("s1", json.RawMessage(finRec2))

	snap := tc.Snapshot(0)
	byDom := make(map[string]DomainTelemetry, len(snap.Domains))
	for _, d := range snap.Domains {
		byDom[d.Domain] = d
	}

	if d := byDom["panel.example.cn"]; d.Scheme != "https" || d.Port != 4433 {
		t.Fatalf("panel.example.cn scheme/port = (%q, %d), want (https, 4433)", d.Scheme, d.Port)
	}
	if d := byDom["v3-web.vod.example.com"]; d.FailCount != 0 || d.LastError != "" || d.LastStatus != 206 {
		t.Fatalf("v3-web.vod.example.com should stay healthy, got %+v", d)
	}
	if d := byDom["recover.example.com"]; d.Scheme != "http" || d.Port != 80 || d.LastStatus != 206 || d.LastError != "" {
		t.Fatalf("recover.example.com should clear LastError after healthy 206, got %+v", d)
	}
}

func TestTelemetryActivePageRedaction(t *testing.T) {
	for _, test := range []struct{ raw, want string }{
		{"https://user:pass@docs.example/login?code=secret#token", "https://docs.example/login"},
		{"https://docs.example/login?", "https://docs.example/login"},
		{"about:blank#secret", "about:blank"},
		{"chrome://settings/people?secret", "chrome://settings/people"},
		{"data:text/plain,secret", ""},
		{"blob:https://docs.example/secret", ""},
		{"file:///home/secret", ""},
		{"javascript:secret", ""},
		{"https:secret", ""},
		{"about:secret", ""},
	} {
		tc := NewTelemetryCollector(nil)
		tc.upsertPageTarget("tab", test.raw, test.raw)
		got := tc.Snapshot(0)
		if got.ActiveURL != test.want || got.ActiveTitle != test.want {
			t.Errorf("redacting %q: URL %q title %q, want both %q", test.raw, got.ActiveURL, got.ActiveTitle, test.want)
		}
	}
}

func TestResetWorkspaceSessionCleanupFailures(t *testing.T) {
	const cache = "Network.clearBrowserCache"
	for _, test := range []struct {
		name, failMethod    string
		fallbackOK, wantErr bool
	}{
		{"page-cache-browser-fallback", cache, true, false},
		{"cache-failure", cache, false, true},
		{"cookie-failure", "Network.clearBrowserCookies", false, true},
		{"storage-failure", "Storage.clearDataForOrigin", false, true},
		{"navigation-failure", "Page.navigate", false, true},
		{"close-failure", "close", false, true},
		{"list-failure", "list", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			calls := make(map[string]int)
			srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/json/list":
					if test.failMethod == "list" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					_ = json.NewEncoder(w).Encode([]cdpTarget{
						{ID: "extra", Type: "page", URL: "https://other.example/a"},
						{ID: "main", Type: "page", URL: "https://app.example/", WebSocketDebuggerURL: "ws://mock/page"},
					})
				case "/json/version":
					_ = json.NewEncoder(w).Encode(map[string]string{"webSocketDebuggerUrl": "ws://mock/browser"})
				case "/json/close/extra", "/json/close/main":
					mu.Lock()
					calls[r.URL.Path]++
					mu.Unlock()
					if test.failMethod == "close" {
						w.WriteHeader(http.StatusBadGateway)
					}
				case "/page", "/browser":
					ws, err := upgradeMockCDPWS(w, r)
					if err != nil {
						return
					}
					defer ws.Close()
					for {
						req, err := ws.readJSON()
						if err != nil {
							return
						}
						method := req["method"].(string)
						mu.Lock()
						calls[r.URL.Path+"/"+method]++
						mu.Unlock()
						res := map[string]any{"id": req["id"]}
						if test.failMethod == method && !(r.URL.Path == "/browser" && test.fallbackOK) {
							res["error"] = map[string]any{"code": -32000, "message": "test failure"}
						} else {
							res["result"] = map[string]any{}
						}
						if ws.writeJSON(res) != nil {
							return
						}
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			c := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)
			defer c.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			err := c.ResetWorkspaceSession(ctx)
			mu.Lock()
			defer mu.Unlock()
			if (err != nil) != test.wantErr {
				t.Errorf("reset err=%v, want failure=%v", err, test.wantErr)
			}
			if test.failMethod == "list" {
				if calls["/browser/"+cache] != 1 {
					t.Errorf("missing fallback: %v", calls)
				}
				return
			}
			if calls["/page/Storage.clearDataForOrigin"] != 2 || calls["/page/Page.navigate"] != 1 ||
				calls["/json/close/extra"] != 1 || calls["/json/close/main"] != 0 {
				t.Errorf("incomplete cleanup or wrong primary tab: %v", calls)
			}
			if test.failMethod == cache && calls["/browser/"+cache] != 1 {
				t.Errorf("missing fallback: %v", calls)
			}
		})
	}
}

func TestReloadWorkspaceDoesNotUseUnrelatedTarget(t *testing.T) {
	for _, missAt := range []int{1, 2} {
		t.Run(fmt.Sprintf("missing-at-list-%d", missAt), func(t *testing.T) {
			var mu sync.Mutex
			listCount, otherCalls := 0, 0
			srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/json/list" {
					mu.Lock()
					listCount++
					missing := listCount >= missAt
					mu.Unlock()
					page := cdpTarget{Type: "page", ID: "requested", URL: "https://app.example/", WebSocketDebuggerURL: "ws://mock/requested"}
					if missing {
						page.ID = "other"
						page.WebSocketDebuggerURL = "ws://mock/other"
					}
					_ = json.NewEncoder(w).Encode([]cdpTarget{page})
					return
				}
				if r.URL.Path != "/requested" {
					mu.Lock()
					otherCalls++
					mu.Unlock()
					w.WriteHeader(http.StatusNotFound)
					return
				}
				ws, err := upgradeMockCDPWS(w, r)
				if err != nil {
					return
				}
				defer ws.Close()
				req, err := ws.readJSON()
				if err == nil {
					_ = ws.writeJSON(map[string]any{"id": req["id"], "error": map[string]any{"message": "Target closed", "code": -32000}})
				}
			}))
			defer srv.Close()
			client := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)
			defer client.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			err := client.ReloadWorkspace(ctx, ReloadOptions{TargetID: "requested"})
			mu.Lock()
			defer mu.Unlock()
			if err == nil || otherCalls != 0 {
				t.Errorf("target disappeared, err=%v, unrelated calls=%d", err, otherCalls)
			}
		})
	}
}
