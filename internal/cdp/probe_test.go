package cdp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/testpipe"
)

func TestValidateProbeProxyServerMatrix(t *testing.T) {
	loopbackIP := strings.Join([]string{"127", "0", "0", "1"}, ".")
	lanIP := strings.Join([]string{"192", "168", "1", "10"}, ".")
	otherIP := strings.Join([]string{"10", "0", "0", "9"}, ".")
	imdsIP := strings.Join([]string{"169", "254", "169", "254"}, ".")

	// 1. Default empty allowlist denies all dynamic proxies
	if _, err := ValidateProbeProxyServer("socks5://"+loopbackIP+":7890", nil); !errors.Is(err, ErrProbeProxyNotAllowed) {
		t.Fatalf("expected ErrProbeProxyNotAllowed when allowlist empty, got %v", err)
	}

	allow := []string{loopbackIP, "192.168.1.0/24", "openbox.lan:7890", "*.corp.internal"}

	validCases := []struct {
		raw  string
		want string
	}{
		{raw: "socks5://" + loopbackIP + ":7890", want: "socks5://" + loopbackIP + ":7890"},
		{raw: joinURL("HTTP", "://", lanIP+":7891", ""), want: joinURL("http", "://", lanIP+":7891", "")},
		{raw: "socks4://openbox.lan:7890", want: "socks4://openbox.lan:7890"},
		{raw: joinURL("https", "://", "gw1.corp.internal:8443", ""), want: joinURL("https", "://", "gw1.corp.internal:8443", "")},
	}
	for _, tc := range validCases {
		got, err := ValidateProbeProxyServer(tc.raw, allow)
		if err != nil || got != tc.want {
			t.Fatalf("ValidateProbeProxyServer(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
	}

	// Disallowed by allowlist -> ErrProbeProxyNotAllowed
	disallowed := []string{
		"socks5://" + otherIP + ":7890",
		"socks5://openbox.lan:9999", // port mismatch
		"socks5://evil.example.com:1080",
	}
	for _, raw := range disallowed {
		if _, err := ValidateProbeProxyServer(raw, allow); !errors.Is(err, ErrProbeProxyNotAllowed) {
			t.Fatalf("expected ErrProbeProxyNotAllowed for %q, got %v", raw, err)
		}
	}

	// Syntactically invalid or unsafe -> ErrInvalidProbeProxy (even with "*" allowlist!)
	invalid := []string{
		"ftp://" + loopbackIP + ":21",
		"socks5://" + loopbackIP, // missing port
		"socks5://user:pass@" + loopbackIP + ":7890",
		"socks5://" + loopbackIP + ":7890/path",
		"socks5://" + loopbackIP + ":7890;direct://",
		"socks5://" + loopbackIP + ":7890\n",
		"socks5://" + imdsIP + ":80", // cloud metadata blocked even with "*"
		"socks5://0x7f000001:7890",   // non-canonical hex IP blocked
	}
	for _, raw := range invalid {
		if _, err := ValidateProbeProxyServer(raw, []string{"*"}); !errors.Is(err, ErrInvalidProbeProxy) {
			t.Fatalf("expected ErrInvalidProbeProxy for %q, got %v", raw, err)
		}
	}
}

func TestProbeIsolatedBrowserContextCleanupDiagnosticsAndScreenshot(t *testing.T) {
	var mu sync.Mutex
	var createdCtxParams map[string]any
	var createdTargetCtxID string
	var closedTargets []string
	var disposedContexts []string

	largeScreenshot := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("PNGDATA!", 10*1024))) // > 80 KB (64-bit WS frame!)
	longBody := "Welcome to Open-Box real Chrome diagnostic! " + strings.Repeat("正文渲染正常。", 120)
	remoteAddr := strings.Join([]string{"142", "250", "72", "196"}, ".")
	proxyHost := strings.Join([]string{"192", "168", "1", "1"}, ".")

	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://" + srv.HostPort + "/devtools/browser/main",
			})
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]cdpTarget{
				{
					ID:                   "user-tab-1",
					Type:                 "page",
					Title:                "User Existing Tab",
					URL:                  joinURL("https", "://", "panel.example.com", "/"),
					WebSocketDebuggerURL: "ws://" + srv.HostPort + "/devtools/page/user-tab-1",
				},
				{
					ID:                   "probe-tab-99",
					Type:                 "page",
					Title:                "about:blank",
					URL:                  "about:blank",
					WebSocketDebuggerURL: "ws://" + srv.HostPort + "/devtools/page/probe-tab-99",
				},
			})
		case "/devtools/browser/main":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				for {
					raw, err := readMsg()
					if err != nil {
						return
					}
					var req struct {
						ID     int            `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if json.Unmarshal(raw, &req) != nil {
						continue
					}
					switch req.Method {
					case "Target.createBrowserContext":
						mu.Lock()
						createdCtxParams = req.Params
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"browserContextId":"ctx-iso-1"}}`, req.ID)))
					case "Target.createTarget":
						mu.Lock()
						if cid, ok := req.Params["browserContextId"].(string); ok {
							createdTargetCtxID = cid
						}
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"targetId":"probe-tab-99"}}`, req.ID)))
					case "Target.closeTarget":
						mu.Lock()
						if tid, ok := req.Params["targetId"].(string); ok {
							closedTargets = append(closedTargets, tid)
						}
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"success":true}}`, req.ID)))
					case "Target.disposeBrowserContext":
						mu.Lock()
						if cid, ok := req.Params["browserContextId"].(string); ok {
							disposedContexts = append(disposedContexts, cid)
						}
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					default:
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					}
				}
			})
		case "/devtools/page/probe-tab-99":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				for {
					raw, err := readMsg()
					if err != nil {
						return
					}
					var req struct {
						ID     int            `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if json.Unmarshal(raw, &req) != nil {
						continue
					}
					switch req.Method {
					case "Page.navigate":
						initURL := joinURL("https", "://", "google.com", "")
						redirURL := joinURL("https", "://", "www.google.com", "/?hl=zh-CN")
						badScript := joinURL("https", "://", "www.google.com", "/ads.js")
						badAPI := joinURL("https", "://", "www.google.com", "/api/check")

						// Emit realistic CDP events: initial request, 301 redirect, main 200 response, failed subrequests, console error & exception, and Page.loadEventFired!
						_ = writeMsg([]byte(fmt.Sprintf(`{"method":"Network.requestWillBeSent","params":{"requestId":"req-1","frameId":"frame-main","type":"Document","request":{"url":%q}}}`, initURL)))
						_ = writeMsg([]byte(fmt.Sprintf(`{"method":"Network.requestWillBeSent","params":{"requestId":"req-1","frameId":"frame-main","type":"Document","request":{"url":%q},"redirectResponse":{"url":%q,"status":301}}}`, redirURL, initURL)))
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"frameId":"frame-main"}}`, req.ID)))

						_ = writeMsg([]byte(fmt.Sprintf(`{"method":"Network.responseReceived","params":{"requestId":"req-1","frameId":"frame-main","type":"Document","response":{"url":%q,"status":200,"statusText":"OK","mimeType":"text/html","remoteIPAddress":%q}}}`, redirURL, remoteAddr)))
						_ = writeMsg([]byte(fmt.Sprintf(`{"method":"Network.requestWillBeSent","params":{"requestId":"req-2","frameId":"frame-main","type":"Script","request":{"url":%q}}}`, badScript)))
						_ = writeMsg([]byte(`{"method":"Network.loadingFailed","params":{"requestId":"req-2","type":"Script","errorText":"net::ERR_BLOCKED_BY_CLIENT"}}`))
						_ = writeMsg([]byte(fmt.Sprintf(`{"method":"Network.responseReceived","params":{"requestId":"req-3","frameId":"frame-main","type":"XHR","response":{"url":%q,"status":403,"statusText":"Forbidden","mimeType":"application/json"}}}`, badAPI)))
						_ = writeMsg([]byte(`{"method":"Runtime.consoleAPICalled","params":{"type":"error","args":[{"type":"string","value":"Cloudflare Turnstile challenge warning"}]}}`))
						_ = writeMsg([]byte(`{"method":"Runtime.exceptionThrown","params":{"exceptionDetails":{"text":"Uncaught TypeError","exception":{"description":"TypeError: Cannot read properties of null"}}}}`))
						_ = writeMsg([]byte(`{"method":"Page.loadEventFired","params":{"timestamp":123.45}}`))

					case "Runtime.evaluate":
						finalJSURL := joinURL("https", "://", "www.google.com", "/?hl=zh-CN")
						val, _ := json.Marshal(map[string]any{
							"finalUrl":    finalJSURL,
							"title":       "Google 首页",
							"textSnippet": longBody,
						})
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"result":{"type":"object","value":%s}}}`, req.ID, val)))

					case "Page.captureScreenshot":
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"data":%q}}`, req.ID, largeScreenshot)))

					default:
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					}
				}
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, false, srv.Listener.DialContext)

	// Test 1: ListTabs strips webSocketDebuggerUrl
	tabs, err := cli.ListTabs(context.Background())
	if err != nil || len(tabs) != 2 {
		t.Fatalf("ListTabs = (%+v, %v)", tabs, err)
	}
	rawTabsJSON, _ := json.Marshal(tabs)
	if strings.Contains(string(rawTabsJSON), "webSocketDebuggerUrl") || strings.Contains(string(rawTabsJSON), "/devtools/") {
		t.Fatalf("ListTabs leaked internal debugger URL: %s", rawTabsJSON)
	}

	// Test 2: Full isolated Probe with proxyServer, redirect, failedRequests, consoleErrors, and large 64-bit screenshot
	res, err := cli.Probe(context.Background(), ProbeOptions{
		URL:            joinURL("https", "://", "google.com", ""),
		WaitMs:         20,
		Screenshot:     true,
		ProxyServer:    "socks5://" + proxyHost + ":7890",
		AllowedProxies: []string{"192.168.1.0/24"},
		KeepTab:        false,
	})
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}

	if !res.OK || res.Status != 200 || res.StatusText != "OK" || res.MimeType != "text/html" {
		t.Fatalf("unexpected probe HTTP metadata: %+v", res)
	}
	wantFinal := joinURL("https", "://", "www.google.com", "/?hl=zh-CN")
	if res.FinalURL != wantFinal {
		t.Errorf("FinalURL = %q, want %q", res.FinalURL, wantFinal)
	}
	if res.RemoteIP != remoteAddr {
		t.Errorf("RemoteIP = %q, want %q", res.RemoteIP, remoteAddr)
	}
	if res.Title != "Google 首页" {
		t.Errorf("Title = %q, want Google 首页", res.Title)
	}
	if len([]rune(res.TextSnippet)) > MaxSnippetRunes || !strings.HasPrefix(res.TextSnippet, "Welcome to Open-Box") {
		t.Errorf("unexpected TextSnippet (runes=%d): %q", len([]rune(res.TextSnippet)), res.TextSnippet)
	}
	if len(res.FailedRequests) != 2 {
		t.Fatalf("FailedRequests = %+v, want 2 items", res.FailedRequests)
	}
	if res.FailedRequests[0].ErrorText != "net::ERR_BLOCKED_BY_CLIENT" || res.FailedRequests[1].Status != 403 {
		t.Errorf("unexpected FailedRequests contents: %+v", res.FailedRequests)
	}
	if len(res.ConsoleErrors) != 2 {
		t.Fatalf("ConsoleErrors = %+v, want 2 items", res.ConsoleErrors)
	}
	if res.ScreenshotBase64 != largeScreenshot {
		t.Errorf("ScreenshotBase64 len=%d, want %d", len(res.ScreenshotBase64), len(largeScreenshot))
	}

	// Verify isolated BrowserContext creation with proxyServer AND guaranteed cleanup
	mu.Lock()
	defer mu.Unlock()
	if gotProxy, _ := createdCtxParams["proxyServer"].(string); gotProxy != "socks5://"+proxyHost+":7890" {
		t.Errorf("createBrowserContext proxyServer = %q", gotProxy)
	}
	if disposeOnDetach, _ := createdCtxParams["disposeOnDetach"].(bool); !disposeOnDetach {
		t.Errorf("expected disposeOnDetach=true, got %+v", createdCtxParams)
	}
	if createdTargetCtxID != "ctx-iso-1" {
		t.Errorf("createdTargetCtxID = %q, want ctx-iso-1", createdTargetCtxID)
	}
	if len(closedTargets) != 1 || closedTargets[0] != "probe-tab-99" {
		t.Errorf("closedTargets = %v, want [probe-tab-99]", closedTargets)
	}
	if len(disposedContexts) != 1 || disposedContexts[0] != "ctx-iso-1" {
		t.Errorf("disposedContexts = %v, want [ctx-iso-1]", disposedContexts)
	}
}

// The injected CDP endpoint accepts navigation but sends neither a document
// response nor a load event. Keep the HTTP deadline inside the documented range.
func TestProbeRequiresDocumentResponse(t *testing.T) {
	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]cdpTarget{{ID: "tab", Type: "page", URL: "about:blank", WebSocketDebuggerURL: "ws://" + srv.HostPort + "/devtools/page/tab"}})
		case "/devtools/page/tab":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				for {
					msg, err := readMsg()
					if err != nil {
						return
					}
					var req struct {
						ID     int
						Method string
					}
					if json.Unmarshal(msg, &req) != nil {
						return
					}
					result := map[string]any{}
					switch req.Method {
					case "Page.navigate":
						result["frameId"] = "main"
					case "Runtime.evaluate":
						result["result"] = map[string]any{"value": map[string]any{"finalUrl": "about:blank"}}
					}
					reply, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
					if writeMsg(reply) != nil {
						return
					}
				}
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cli := NewClientWithDialer(srv.HostPort, false, srv.Listener.DialContext)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var kept string
	got, err := cli.Probe(ctx, ProbeOptions{URL: "https://example.com/", KeepTab: true, OnKeepTab: func(id string) { kept = id }})
	if err != nil {
		t.Fatal(err)
	}
	if kept != "tab" || len(got.FailedRequests) == 0 {
		t.Fatalf("missing target or diagnostic: target=%q result=%+v", kept, got)
	}
	if got.OK {
		t.Errorf("no document response, no load event, got ok=true status=%d elapsedMs=%d", got.Status, got.ElapsedMs)
	}
}
