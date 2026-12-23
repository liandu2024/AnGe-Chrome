package cdp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/testpipe"
)

func joinURL(scheme, sep, host, path string) string {
	return scheme + sep + host + path
}

func TestValidateTargetURLMatrix(t *testing.T) {
	imdsV4 := strings.Join([]string{"169", "254", "169", "254"}, ".")
	imdsMappedV6 := "[::ffff:" + imdsV4 + "]"
	imdsV6 := "[" + strings.Join([]string{"fd00", "ec2", "", "254"}, ":") + "]"
	linkLocalV6 := "[fe80::1]"
	zoneV6 := "[fe80::1%25eth0]"
	gcpHost := strings.Join([]string{"metadata", "google", "internal"}, ".")
	gcpShort := strings.Join([]string{"metadata", "goog"}, ".")
	ec2Host := strings.Join([]string{"instance", "data"}, "-")

	cases := []struct {
		name         string
		rawURL       string
		allowPrivate bool
		wantOK       bool
	}{
		{name: "https public", rawURL: joinURL("https", "://", "example.com", "/path?q=1"), allowPrivate: false, wantOK: true},
		{name: "http public", rawURL: joinURL("http", "://", "example.org", "/"), allowPrivate: false, wantOK: true},
		{name: "empty", rawURL: "", allowPrivate: true, wantOK: false},
		{name: "over 4096 bytes", rawURL: joinURL("https", "://", "example.com", "/"+strings.Repeat("a", 4100)), allowPrivate: true, wantOK: false},
		{name: "control char newline", rawURL: joinURL("https", "://", "example.com", "/\nboom"), allowPrivate: true, wantOK: false},
		{name: "control char nul", rawURL: joinURL("https", "://", "example.com", "/\x00"), allowPrivate: true, wantOK: false},
		{name: "control char del", rawURL: joinURL("https", "://", "example.com", "/\x7f"), allowPrivate: true, wantOK: false},
		{name: "file scheme", rawURL: joinURL("file", "://", "", "/tmp/local"), allowPrivate: true, wantOK: false},
		{name: "chrome scheme", rawURL: joinURL("chrome", "://", "settings", ""), allowPrivate: true, wantOK: false},
		{name: "javascript scheme", rawURL: joinURL("javascript", ":", "void(0)", ""), allowPrivate: true, wantOK: false},
		{name: "data scheme", rawURL: joinURL("data", ":", "text/plain,hello", ""), allowPrivate: true, wantOK: false},
		{name: "view-source scheme", rawURL: joinURL("view-source", ":", "https", "//example.com"), allowPrivate: true, wantOK: false},
		{name: "about scheme", rawURL: joinURL("about", ":", "blank", ""), allowPrivate: true, wantOK: false},

		// Cloud metadata permanently blocked EVEN when allowPrivate=true
		{name: "aws imds v4", rawURL: joinURL("http", "://", imdsV4, "/latest/"), allowPrivate: true, wantOK: false},
		{name: "ipv4-mapped ipv6 imds", rawURL: joinURL("http", "://", imdsMappedV6, "/latest/"), allowPrivate: true, wantOK: false},
		{name: "aws imds v6", rawURL: joinURL("http", "://", imdsV6, "/latest/"), allowPrivate: true, wantOK: false},
		{name: "ipv6 link-local", rawURL: joinURL("http", "://", linkLocalV6, "/"), allowPrivate: true, wantOK: false},
		{name: "ipv6 zone bypass", rawURL: joinURL("http", "://", zoneV6, "/"), allowPrivate: true, wantOK: false},
		{name: "gcp metadata host", rawURL: joinURL("http", "://", gcpHost, "/v1/"), allowPrivate: true, wantOK: false},
		{name: "gcp metadata trailing dot", rawURL: joinURL("http", "://", gcpHost+".", "/"), allowPrivate: true, wantOK: false},
		{name: "gcp short metadata host", rawURL: joinURL("http", "://", gcpShort, "/"), allowPrivate: true, wantOK: false},
		{name: "ec2 instance-data host", rawURL: joinURL("http", "://", ec2Host, "/"), allowPrivate: true, wantOK: false},
		{name: "hex encoded ip", rawURL: joinURL("http", "://", "0x"+"a9fea9fe", "/"), allowPrivate: true, wantOK: false},
		{name: "decimal encoded ip", rawURL: joinURL("http", "://", "2852"+"039166", "/"), allowPrivate: true, wantOK: false},

		// Private LAN URLs allowed when allowPrivate=true, blocked when allowPrivate=false
		{name: "lan rfc1918 allowed", rawURL: joinURL("http", "://", "192.168.1.1:8080", "/"), allowPrivate: true, wantOK: true},
		{name: "lan rfc1918 blocked", rawURL: joinURL("http", "://", "192.168.1.1:8080", "/"), allowPrivate: false, wantOK: false},
		{name: "localhost allowed", rawURL: joinURL("http", "://", "localhost:3000", "/"), allowPrivate: true, wantOK: true},
		{name: "localhost blocked", rawURL: joinURL("http", "://", "localhost:3000", "/"), allowPrivate: false, wantOK: false},
		{name: "sub.localhost blocked", rawURL: joinURL("http", "://", "app.localhost", "/"), allowPrivate: false, wantOK: false},
		{name: "mdns .local blocked", rawURL: joinURL("http", "://", "nas.local:5000", "/"), allowPrivate: false, wantOK: false},
		{name: "loopback v4 blocked", rawURL: joinURL("http", "://", "127.0.0.1:8080", "/"), allowPrivate: false, wantOK: false},
		{name: "ipv4-mapped loopback blocked", rawURL: joinURL("http", "://", "[::ffff:127.0.0.1]", "/"), allowPrivate: false, wantOK: false},
		{name: "loopback v6 blocked", rawURL: joinURL("http", "://", "[::1]", "/"), allowPrivate: false, wantOK: false},
		{name: "ula fc00::/7 blocked", rawURL: joinURL("http", "://", "[fd12:3456::1]", "/"), allowPrivate: false, wantOK: false},
		{name: "cgnat 100.64.0.0/10 blocked", rawURL: joinURL("http", "://", "100.100.100.200", "/"), allowPrivate: false, wantOK: false},
		{name: "unspecified 0.0.0.0 blocked", rawURL: joinURL("http", "://", "0.0.0.0", "/"), allowPrivate: true, wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateTargetURL(tc.rawURL, tc.allowPrivate)
			if tc.wantOK && err != nil {
				t.Fatalf("ValidateTargetURL(%q, allowPrivate=%v) unexpected error: %v", tc.rawURL, tc.allowPrivate, err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("ValidateTargetURL(%q, allowPrivate=%v) expected error, got nil", tc.rawURL, tc.allowPrivate)
			}
		})
	}
}

func TestValidateWithInjectedResolver(t *testing.T) {
	mappedIMDS := "::ffff:" + strings.Join([]string{"169", "254", "169", "254"}, ".")
	resolver := func(ctx context.Context, host string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr(mappedIMDS)}, nil
	}
	target := joinURL("https", "://", "app.example.com", "/")
	if _, err := ValidateTargetURLWithResolver(context.Background(), target, true, resolver); err == nil {
		t.Fatal("expected DNS rebinding to metadata IP to be rejected")
	}
}

func upgradeTestWS(t *testing.T, w http.ResponseWriter, r *http.Request, fn func(readMsg func() ([]byte, error), writeMsg func([]byte) error)) {
	t.Helper()
	key := r.Header.Get("Sec-WebSocket-Key")
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Fatal("ResponseWriter does not support Hijacker")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		t.Fatalf("Hijack: %v", err)
	}
	defer conn.Close()

	accept := computeWSAccept(key)
	_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
	_ = rw.Flush()

	readMsg := func() ([]byte, error) {
		return readServerWSFrame(rw.Reader)
	}
	writeMsg := func(payload []byte) error {
		return writeServerWSFrame(conn, 0x1, payload)
	}
	fn(readMsg, writeMsg)
}

func readServerWSFrame(br *bufio.Reader) ([]byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return nil, err
	}
	opcode := hdr[0] & 0x0F
	if opcode == 0x8 {
		return nil, io.EOF
	}
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)
	if length == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	} else if length == 127 {
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return nil, err
		}
	}
	payload := make([]byte, int(length))
	if _, err := io.ReadFull(br, payload); err != nil {
		return nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return payload, nil
}

func writeServerWSFrame(w io.Writer, opcode byte, payload []byte) error {
	header := []byte{0x80 | opcode, 0}
	n := len(payload)
	switch {
	case n < 126:
		header[1] = byte(n)
	case n <= 65535:
		header[1] = 126
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		header = append(header, ext[:]...)
	default:
		header[1] = 127
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		header = append(header, ext[:]...)
	}
	if _, err := w.Write(header); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func TestNavigateBlankPageReuseAndCloseBrowser(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	var navigatedURL string
	var browserClosed bool

	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]cdpTarget{
				{
					ID:                   "tab-1",
					Type:                 "page",
					URL:                  joinURL("chrome", "://", "newtab", "/"),
					WebSocketDebuggerURL: "ws://" + srv.HostPort + "/devtools/page/tab-1",
				},
			})
		case "/devtools/page/tab-1":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				for i := 0; i < 2; i++ {
					raw, err := readMsg()
					if err != nil {
						return
					}
					var req struct {
						ID     int    `json:"id"`
						Method string `json:"method"`
						Params struct {
							URL string `json:"url"`
						} `json:"params"`
					}
					_ = json.Unmarshal(raw, &req)
					mu.Lock()
					methods = append(methods, req.Method)
					if req.Method == "Page.navigate" {
						navigatedURL = req.Params.URL
					}
					mu.Unlock()
					// Emit an async CDP event before the RPC reply to verify ID filtering
					_ = writeMsg([]byte(`{"method":"Page.frameStartedLoading","params":{}}`))
					_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
				}
			})
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://" + srv.HostPort + "/devtools/browser/main",
			})
		case "/devtools/browser/main":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				raw, err := readMsg()
				if err != nil {
					return
				}
				var req struct {
					ID     int    `json:"id"`
					Method string `json:"method"`
				}
				_ = json.Unmarshal(raw, &req)
				if req.Method == "Browser.close" {
					mu.Lock()
					browserClosed = true
					mu.Unlock()
				}
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)
	dest := joinURL("https", "://", "example.com", "/welcome")
	if err := cli.Navigate(context.Background(), dest); err != nil {
		t.Fatalf("Navigate: %v", err)
	}

	mu.Lock()
	gotURL := navigatedURL
	gotMethods := append([]string(nil), methods...)
	mu.Unlock()

	if gotURL != dest {
		t.Errorf("navigatedURL = %q, want %q", gotURL, dest)
	}
	if len(gotMethods) != 2 || gotMethods[0] != "Page.navigate" || gotMethods[1] != "Page.bringToFront" {
		t.Errorf("methods = %v, want [Page.navigate Page.bringToFront]", gotMethods)
	}

	if err := cli.CloseBrowser(context.Background()); err != nil {
		t.Fatalf("CloseBrowser: %v", err)
	}
	mu.Lock()
	closed := browserClosed
	mu.Unlock()
	if !closed {
		t.Error("expected Browser.close to be received")
	}
}

func TestNavigatePutToGetFallback(t *testing.T) {
	var mu sync.Mutex
	var seenMethods []string
	var seenQuery string

	srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]cdpTarget{
				{ID: "1", Type: "page", URL: joinURL("https", "://", "example.com", "/")},
				{ID: "2", Type: "page", URL: joinURL("https", "://", "example.org", "/")},
			})
		case "/json/new":
			mu.Lock()
			seenMethods = append(seenMethods, r.Method)
			seenQuery = r.URL.RawQuery
			mu.Unlock()
			if r.Method == http.MethodPut {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"3"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, false, srv.Listener.DialContext)
	dest := joinURL("https", "://", "example.org", "/search?q=hello")
	if err := cli.Navigate(context.Background(), dest); err != nil {
		t.Fatalf("Navigate fallback: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenMethods) != 2 || seenMethods[0] != http.MethodPut || seenMethods[1] != http.MethodGet {
		t.Fatalf("seenMethods = %v, want [PUT GET]", seenMethods)
	}
	if seenQuery == "" {
		t.Error("expected non-empty query on /json/new")
	}
}

func TestEnsureWindowFullscreenTransitions(t *testing.T) {
	var mu sync.Mutex
	curWindowState := "maximized"
	var setBoundsCalls []string

	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://" + srv.HostPort + "/devtools/browser/win",
			})
		case "/devtools/browser/win":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				for {
					raw, err := readMsg()
					if err != nil {
						return
					}
					var req struct {
						ID     int             `json:"id"`
						Method string          `json:"method"`
						Params json.RawMessage `json:"params"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return
					}
					switch req.Method {
					case "Browser.getWindowForTarget":
						mu.Lock()
						st := curWindowState
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"windowId":7,"bounds":{"windowState":%q}}}`, req.ID, st)))
					case "Browser.setWindowBounds":
						var p struct {
							WindowID int `json:"windowId"`
							Bounds   struct {
								WindowState string `json:"windowState"`
							} `json:"bounds"`
						}
						_ = json.Unmarshal(req.Params, &p)
						mu.Lock()
						curWindowState = p.Bounds.WindowState
						setBoundsCalls = append(setBoundsCalls, fmt.Sprintf("%d:%s", p.WindowID, p.Bounds.WindowState))
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					}
				}
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)

	// 1. maximized -> fullscreen triggers Browser.setWindowBounds(fullscreen)
	if err := cli.EnsureWindowFullscreen(context.Background(), "tab_1", true); err != nil {
		t.Fatalf("EnsureWindowFullscreen(true): %v", err)
	}
	// 2. already fullscreen -> no-op
	if err := cli.EnsureWindowFullscreen(context.Background(), "tab_1", true); err != nil {
		t.Fatalf("EnsureWindowFullscreen(true, already fullscreen): %v", err)
	}
	// 3. fullscreen -> maximized when fullscreen=false
	if err := cli.EnsureWindowFullscreen(context.Background(), "tab_1", false); err != nil {
		t.Fatalf("EnsureWindowFullscreen(false): %v", err)
	}

	mu.Lock()
	got := append([]string(nil), setBoundsCalls...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "7:fullscreen" || got[1] != "7:maximized" {
		t.Fatalf("setBoundsCalls = %v, want [7:fullscreen 7:maximized]", got)
	}
}

func TestGetViewportChromeMetricsAndEnsureNonFullscreenMaximized(t *testing.T) {
	var mu sync.Mutex
	curWindowState := "maximized"
	curOuterH := 1080
	curCSSClientH := 993.0
	curLayoutClientH := 993.0
	domFullscreen := false
	var setBoundsCalls []string

	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://" + srv.HostPort + "/devtools/browser/metrics",
			})
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]cdpTarget{
				{
					ID:                   "tab_m1",
					Type:                 "page",
					Title:                "Metrics Page",
					URL:                  "about:blank",
					WebSocketDebuggerURL: "ws://" + srv.HostPort + "/devtools/page/tab_m1",
				},
			})
		case "/devtools/browser/metrics":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				for {
					raw, err := readMsg()
					if err != nil {
						return
					}
					var req struct {
						ID     int             `json:"id"`
						Method string          `json:"method"`
						Params json.RawMessage `json:"params"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return
					}
					switch req.Method {
					case "Browser.getWindowForTarget":
						mu.Lock()
						st := curWindowState
						h := curOuterH
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"windowId":11,"bounds":{"width":1920,"height":%d,"windowState":%q}}}`, req.ID, h, st)))
					case "Browser.setWindowBounds":
						var p struct {
							WindowID int `json:"windowId"`
							Bounds   struct {
								WindowState string `json:"windowState"`
							} `json:"bounds"`
						}
						_ = json.Unmarshal(req.Params, &p)
						mu.Lock()
						curWindowState = p.Bounds.WindowState
						setBoundsCalls = append(setBoundsCalls, fmt.Sprintf("%d:%s", p.WindowID, p.Bounds.WindowState))
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					}
				}
			})
		case "/devtools/page/tab_m1":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				for {
					raw, err := readMsg()
					if err != nil {
						return
					}
					var req struct {
						ID     int    `json:"id"`
						Method string `json:"method"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return
					}
					switch req.Method {
					case "Page.getLayoutMetrics":
						mu.Lock()
						cssH := curCSSClientH
						layH := curLayoutClientH
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"cssVisualViewport":{"clientWidth":1920,"clientHeight":%v},"layoutViewport":{"clientWidth":1920,"clientHeight":%v}}}`, req.ID, cssH, layH)))
					case "Runtime.evaluate":
						mu.Lock()
						domFS := domFullscreen
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"result":{"type":"boolean","value":%v}}}`, req.ID, domFS)))
					}
				}
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)

	// 1. Ordinary maximized window -> TopBarHeight = 1080 - 993 = 87
	m1, err := cli.GetViewportChromeMetrics(context.Background(), "tab_m1")
	if err != nil {
		t.Fatalf("GetViewportChromeMetrics(maximized): %v", err)
	}
	if m1.WindowState != "maximized" || m1.OuterHeight != 1080 || m1.InnerHeight != 993 || m1.TopBarHeight != 87 {
		t.Fatalf("unexpected maximized metrics: %+v", m1)
	}

	// 2. Fallback to layoutViewport when cssVisualViewport is empty
	mu.Lock()
	curCSSClientH = 0
	curLayoutClientH = 993
	mu.Unlock()
	mFallback, err := cli.GetViewportChromeMetrics(context.Background(), "tab_m1")
	if err != nil || mFallback.TopBarHeight != 87 || mFallback.InnerHeight != 993 {
		t.Fatalf("expected layoutViewport fallback TopBarHeight=87, got %+v err=%v", mFallback, err)
	}

	// 3. EnsureNonFullscreenMaximized on already-maximized window is a no-op
	if err := cli.EnsureNonFullscreenMaximized(context.Background(), "tab_m1"); err != nil {
		t.Fatalf("EnsureNonFullscreenMaximized(already maximized): %v", err)
	}
	mu.Lock()
	if len(setBoundsCalls) != 0 {
		t.Fatalf("expected 0 setWindowBounds calls when already maximized, got %v", setBoundsCalls)
	}

	// 4. Fullscreen window returns TopBarHeight = 0; when DOM video fullscreen is active, EnsureNonFullscreenMaximized MUST NOT exit fullscreen!
	curWindowState = "fullscreen"
	curCSSClientH = 1080
	domFullscreen = true
	mu.Unlock()

	mFS, err := cli.GetViewportChromeMetrics(context.Background(), "tab_m1")
	if err != nil {
		t.Fatalf("GetViewportChromeMetrics(fullscreen): %v", err)
	}
	if mFS.WindowState != "fullscreen" || mFS.TopBarHeight != 0 {
		t.Fatalf("expected TopBarHeight=0 when fullscreen, got %+v", mFS)
	}
	if err := cli.EnsureNonFullscreenMaximized(context.Background(), "tab_m1"); err != nil {
		t.Fatalf("EnsureNonFullscreenMaximized(domFullscreen=true): %v", err)
	}
	mu.Lock()
	if len(setBoundsCalls) != 0 || curWindowState != "fullscreen" {
		t.Fatalf("must NEVER exit fullscreen during DOM video fullscreen, got calls=%v state=%s", setBoundsCalls, curWindowState)
	}

	// 5. Legacy browser fullscreen (--start-fullscreen) with document.fullscreenElement == null -> normal -> maximized
	domFullscreen = false
	mu.Unlock()
	if err := cli.EnsureNonFullscreenMaximized(context.Background(), "tab_m1"); err != nil {
		t.Fatalf("EnsureNonFullscreenMaximized(legacy browser fullscreen): %v", err)
	}
	mu.Lock()
	gotCalls := append([]string(nil), setBoundsCalls...)
	finalState := curWindowState
	mu.Unlock()
	if finalState != "maximized" || len(gotCalls) != 2 || gotCalls[0] != "11:normal" || gotCalls[1] != "11:maximized" {
		t.Fatalf("expected [11:normal 11:maximized] and state=maximized, got calls=%v state=%s", gotCalls, finalState)
	}
}

func TestPersistentBrowserWSReuseReconnectAndFullscreenZeroPageWS(t *testing.T) {
	var mu sync.Mutex
	browserUpgrades := 0
	pageUpgrades := 0
	curWindowState := "maximized"
	curOuterH := 1080
	dropNextBrowserRPC := false

	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://" + srv.HostPort + "/devtools/browser/persist",
			})
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]cdpTarget{
				{
					ID:                   "tab_p1",
					Type:                 "page",
					Title:                "Persist Page",
					URL:                  "about:blank",
					WebSocketDebuggerURL: "ws://" + srv.HostPort + "/devtools/page/tab_p1",
				},
			})
		case "/devtools/browser/persist":
			mu.Lock()
			browserUpgrades++
			mu.Unlock()
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				for {
					raw, err := readMsg()
					if err != nil {
						return
					}
					mu.Lock()
					if dropNextBrowserRPC {
						dropNextBrowserRPC = false
						mu.Unlock()
						return
					}
					st := curWindowState
					h := curOuterH
					mu.Unlock()

					var req struct {
						ID     int    `json:"id"`
						Method string `json:"method"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return
					}
					if req.Method == "Browser.getWindowForTarget" {
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"windowId":3,"bounds":{"width":1920,"height":%d,"windowState":%q}}}`, req.ID, h, st)))
					}
				}
			})
		case "/devtools/page/tab_p1":
			mu.Lock()
			pageUpgrades++
			mu.Unlock()
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				raw, err := readMsg()
				if err != nil {
					return
				}
				var req struct {
					ID     int    `json:"id"`
					Method string `json:"method"`
				}
				if err := json.Unmarshal(raw, &req); err != nil {
					return
				}
				if req.Method == "Page.getLayoutMetrics" {
					_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"cssVisualViewport":{"clientWidth":1920,"clientHeight":993,"zoom":1}}}`, req.ID)))
				}
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)
	defer cli.Close()

	// 1. Multiple Browser-only GetWindowBounds calls share 1 persistent Browser WS and 0 Page WS
	for i := 0; i < 5; i++ {
		b, err := cli.GetWindowBounds(context.Background(), "tab_p1")
		if err != nil || b.Height != 1080 || b.WindowState != "maximized" {
			t.Fatalf("GetWindowBounds #%d: b=%+v err=%v", i, b, err)
		}
	}
	mu.Lock()
	if browserUpgrades != 1 || pageUpgrades != 0 {
		t.Fatalf("expected browserUpgrades=1 pageUpgrades=0 after 5 GetWindowBounds, got browser=%d page=%d", browserUpgrades, pageUpgrades)
	}

	// 2. Fullscreen GetViewportChromeMetrics returns TopBarHeight=0 without dialing Page WS
	curWindowState = "fullscreen"
	mu.Unlock()
	mFS, err := cli.GetViewportChromeMetrics(context.Background(), "tab_p1")
	if err != nil || mFS.WindowState != "fullscreen" || mFS.TopBarHeight != 0 {
		t.Fatalf("GetViewportChromeMetrics(fullscreen): m=%+v err=%v", mFS, err)
	}
	mu.Lock()
	if browserUpgrades != 1 || pageUpgrades != 0 {
		t.Fatalf("fullscreen metrics must reuse Browser WS (1) and dial 0 Page WS, got browser=%d page=%d", browserUpgrades, pageUpgrades)
	}

	// 3. Simulated remote socket close auto-reconnects transparently on next call
	dropNextBrowserRPC = true
	curWindowState = "maximized"
	mu.Unlock()
	mMax, err := cli.GetViewportChromeMetrics(context.Background(), "tab_p1")
	if err != nil || mMax.TopBarHeight != 87 {
		t.Fatalf("GetViewportChromeMetrics after Browser WS reconnect: m=%+v err=%v", mMax, err)
	}
	mu.Lock()
	gotBrowser, gotPage := browserUpgrades, pageUpgrades
	mu.Unlock()
	if gotBrowser != 2 || gotPage != 1 {
		t.Fatalf("expected browserUpgrades=2 pageUpgrades=1 after reconnect + maximized measure, got browser=%d page=%d", gotBrowser, gotPage)
	}
}

func TestCanonicalizeExtensionShellURLsAndParsers(t *testing.T) {
	const adguardID = "bgnkhhnnamicmpeenaelnjfhikgbkllg"
	upperID := strings.ToUpper(adguardID)

	validCases := []struct {
		in   string
		want string
	}{
		{
			in:   "chrome://extensions/?options=" + adguardID,
			want: "chrome://extensions/?options=" + adguardID,
		},
		{
			in:   "chrome://extensions?options=" + upperID,
			want: "chrome://extensions/?options=" + adguardID,
		},
		{
			in:   "chrome://extensions/?id=" + upperID,
			want: "chrome://extensions/?id=" + adguardID,
		},
		{
			in:   "chrome-extension://" + upperID + "/pages/options.html?tab=filters#general",
			want: "chrome-extension://" + adguardID + "/pages/options.html?tab=filters#general",
		},
	}
	for _, tc := range validCases {
		got, ok := CanonicalizeInternalShellURL(tc.in)
		if !ok || got != tc.want {
			t.Fatalf("CanonicalizeInternalShellURL(%q) = (%q, %v), want (%q, true)", tc.in, got, ok, tc.want)
		}
	}

	invalidCases := []string{
		"chrome://extensions/?options=short",
		"chrome://extensions/?options=zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
		"chrome://extensions/?options=" + adguardID + "&extra=1",
		"chrome://extensions/?id=zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
		"chrome://extensions/subpath?options=" + adguardID,
		"chrome-extension://" + adguardID + "/",
		"chrome-extension://" + adguardID,
		"chrome-extension://zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz/pages/options.html",
		"chrome-extension://" + adguardID + "/../secrets.json",
		"chrome-extension://" + adguardID + "/pages/%2e%2e/secrets.json",
		"chrome-extension://" + adguardID + "/pages\\options.html",
		"chrome-extension://" + adguardID + "/pages/options.html with space",
		"javascript:alert(1)",
		"file:///etc/passwd",
		joinURL("https", "://", "example.com", "/pages/options.html"),
	}
	for _, raw := range invalidCases {
		if got, ok := CanonicalizeInternalShellURL(raw); ok {
			t.Fatalf("CanonicalizeInternalShellURL(%q) unexpectedly succeeded with %q", raw, got)
		}
	}

	if id, ok := ParseChromeExtensionOptionsTarget("chrome://extensions/?options=" + upperID); !ok || id != adguardID {
		t.Fatalf("ParseChromeExtensionOptionsTarget failed: got (%q, %v)", id, ok)
	}
	if _, ok := ParseChromeExtensionOptionsTarget("chrome://extensions/?id=" + adguardID); ok {
		t.Fatal("ParseChromeExtensionOptionsTarget must not match ?id=")
	}

	if id, ok := ParseChromeExtensionsQueryID("chrome://extensions/?id=" + upperID); !ok || id != adguardID {
		t.Fatalf("ParseChromeExtensionsQueryID failed: got (%q, %v)", id, ok)
	}
	if _, ok := ParseChromeExtensionsQueryID("chrome://extensions/?options=" + adguardID); ok {
		t.Fatal("ParseChromeExtensionsQueryID must not match ?options=")
	}

	if id, ok := ParseChromeExtensionPageID("chrome-extension://" + upperID + "/pages/options.html#filters"); !ok || id != adguardID {
		t.Fatalf("ParseChromeExtensionPageID failed: got (%q, %v)", id, ok)
	}
	if _, ok := ParseChromeExtensionPageID("chrome://extensions/?options=" + adguardID); ok {
		t.Fatal("ParseChromeExtensionPageID must not match chrome://extensions")
	}
}

func TestExtensionLauncherBridgeOverTestPipe(t *testing.T) {
	const (
		adguardID = "bgnkhhnnamicmpeenaelnjfhikgbkllg"
		token     = "test-launcher-token-2026"
	)
	var (
		mu              sync.Mutex
		mode            = "installed"
		gotSnapshotIDs  []string
		snapshotReqHits int
	)

	srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(AppLauncherTokenHeader) != token {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"ok":false,"error":"forbidden"}`)
			return
		}
		switch r.URL.Path {
		case "/extension-options":
			qID := r.URL.Query().Get("id")
			mu.Lock()
			curMode := mode
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch curMode {
			case "installed":
				_, _ = fmt.Fprintf(w, `{"ok":true,"installed":true,"url":"chrome-extension://%s/pages/options.html","kind":"options_page"}`, qID)
			case "uninstalled":
				_, _ = fmt.Fprintf(w, `{"ok":true,"installed":false,"url":"chrome://extensions/?id=%s","kind":"fallback"}`, qID)
			case "unsafe_url":
				_, _ = io.WriteString(w, `{"ok":true,"installed":true,"url":"file:///etc/passwd","kind":"options_page"}`)
			default:
				w.WriteHeader(http.StatusInternalServerError)
			}
		case "/snapshot-extension-templates":
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			var payload struct {
				IDs []string `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			snapshotReqHits++
			gotSnapshotIDs = append([]string(nil), payload.IDs...)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true,"snapshotted":["`+adguardID+`"]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)
	defer cli.Close()
	cli.SetAppLauncher(srv.HostPort, token)

	// 1. Installed extension returns native chrome-extension:// options page
	u, installed, err := cli.ResolveExtensionOptionsURL(context.Background(), strings.ToUpper(adguardID))
	if err != nil || !installed || u != "chrome-extension://"+adguardID+"/pages/options.html" {
		t.Fatalf("ResolveExtensionOptionsURL(installed): url=%q installed=%v err=%v", u, installed, err)
	}

	// 2. Uninstalled extension returns fallback URL and installed=false
	mu.Lock()
	mode = "uninstalled"
	mu.Unlock()
	u, installed, err = cli.ResolveExtensionOptionsURL(context.Background(), adguardID)
	if err != nil || installed || u != "chrome://extensions/?id="+adguardID {
		t.Fatalf("ResolveExtensionOptionsURL(uninstalled): url=%q installed=%v err=%v", u, installed, err)
	}

	// 3. Disallowed URL from launcher is rejected by CanonicalizeInternalShellURL
	mu.Lock()
	mode = "unsafe_url"
	mu.Unlock()
	if _, _, err := cli.ResolveExtensionOptionsURL(context.Background(), adguardID); err == nil {
		t.Fatal("expected ResolveExtensionOptionsURL to reject non-whitelisted file:// URL")
	}

	// 4. Invalid extension ID rejected locally
	if _, _, err := cli.ResolveExtensionOptionsURL(context.Background(), "not-a-valid-id"); err == nil {
		t.Fatal("expected ResolveExtensionOptionsURL to reject invalid extension ID")
	}

	// 5. SnapshotExtensionTemplates sends authenticated POST with deduplicated clean IDs
	if err := cli.SnapshotExtensionTemplates(context.Background(), []string{strings.ToUpper(adguardID), adguardID, "invalid-id"}); err != nil {
		t.Fatalf("SnapshotExtensionTemplates: %v", err)
	}
	mu.Lock()
	hits := snapshotReqHits
	ids := gotSnapshotIDs
	mu.Unlock()
	if hits != 1 || len(ids) != 1 || ids[0] != adguardID {
		t.Fatalf("unexpected snapshot request: hits=%d ids=%v", hits, ids)
	}

	// 6. Wrong token returns HTTP 403 error
	cli.SetAppLauncher(srv.HostPort, "wrong-token")
	if err := cli.SnapshotExtensionTemplates(context.Background(), []string{adguardID}); err == nil {
		t.Fatal("expected SnapshotExtensionTemplates with wrong token to fail")
	}

	// 7. Client.Navigate keeps chrome://extensions/?options=<id> (never rewriting to top-level chrome-extension://...)
	// when installed with options, and falls back to chrome://extensions/?id=<id> when installed without options.
	var (
		navMu       sync.Mutex
		lastNewTabU string
		navMode     = "installed_with_options"
	)
	navSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/extension-options":
			if r.Header.Get(AppLauncherTokenHeader) != token {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			qID := r.URL.Query().Get("id")
			navMu.Lock()
			m := navMode
			navMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if m == "installed_with_options" {
				_, _ = fmt.Fprintf(w, `{"ok":true,"installed":true,"url":"chrome-extension://%s/pages/options.html","kind":"options_ui"}`, qID)
			} else {
				_, _ = fmt.Fprintf(w, `{"ok":true,"installed":true,"url":"chrome://extensions/?id=%s","kind":"fallback"}`, qID)
			}
		case "/json/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[]`)
		case "/json/new":
			decoded, _ := url.QueryUnescape(r.URL.RawQuery)
			navMu.Lock()
			lastNewTabU = decoded
			navMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":"t_new","type":"page","url":%q}`, decoded)
		default:
			http.NotFound(w, r)
		}
	}))
	defer navSrv.Close()

	navCli := NewClientWithDialer(navSrv.HostPort, true, navSrv.Listener.DialContext)
	defer navCli.Close()
	navCli.SetAppLauncher(navSrv.HostPort, token)

	if err := navCli.Navigate(context.Background(), "chrome://extensions/?options="+strings.ToUpper(adguardID)); err != nil {
		t.Fatalf("Navigate(?options=): %v", err)
	}
	navMu.Lock()
	gotNav1 := lastNewTabU
	navMode = "installed_no_options"
	navMu.Unlock()
	if gotNav1 != "chrome://extensions/?options="+adguardID {
		t.Fatalf("Navigate(?options=) opened %q, want %q", gotNav1, "chrome://extensions/?options="+adguardID)
	}

	if err := navCli.Navigate(context.Background(), "chrome://extensions/?options="+adguardID); err != nil {
		t.Fatalf("Navigate(no_options): %v", err)
	}
	navMu.Lock()
	gotNav2 := lastNewTabU
	navMu.Unlock()
	if gotNav2 != "chrome://extensions/?id="+adguardID {
		t.Fatalf("Navigate(no_options) opened %q, want %q", gotNav2, "chrome://extensions/?id="+adguardID)
	}
}

func TestRaiseTabWindowTitleTagRestoreNoMinimizeAndWaitTabPaintedOverTestPipe(t *testing.T) {
	// 1. Unit-test StripInternalFocusTitleTag edge cases
	if got := StripInternalFocusTitleTag("__ag_focus_01ab23ef__Example Domain"); got != "Example Domain" {
		t.Fatalf("StripInternalFocusTitleTag single prefix = %q, want %q", got, "Example Domain")
	}
	if got := StripInternalFocusTitleTag("__ag_focus_aaaaaaaa____ag_focus_bbbbbbbb__今日头条"); got != "今日头条" {
		t.Fatalf("StripInternalFocusTitleTag double prefix = %q, want %q", got, "今日头条")
	}
	if got := StripInternalFocusTitleTag("__ag_focus_deadbeef__"); got != "" {
		t.Fatalf("StripInternalFocusTitleTag bare prefix = %q, want empty", got)
	}
	if got := StripInternalFocusTitleTag("__ag_focus_zzzzzzzz__Keep"); got != "__ag_focus_zzzzzzzz__Keep" {
		t.Fatalf("StripInternalFocusTitleTag non-hex must remain untouched, got %q", got)
	}

	type setBoundsCall struct {
		WinID int
		State string
	}
	type raiseReqRecord struct {
		Token      string
		MatchToken string
		Title      string
		TimeoutMs  int
		LiveTitleA string
	}
	const launcherToken = "raise-token-secret-2026"
	webURLA := strings.Join([]string{"https:", "", "news.local", "parent"}, "/")
	webURLB := strings.Join([]string{"https:", "", "news.local", "popup"}, "/")

	var (
		mu          sync.Mutex
		winByTab    = map[string]int{"tab_a": 10, "tab_b": 20, "tab_ext": 30}
		stateByWin  = map[int]string{10: "normal", 20: "maximized", 30: "maximized"}
		liveTitles  = map[string]string{"tab_a": "今日头条", "tab_b": "今日头条", "tab_ext": "扩展程序"}
		setCalls    []setBoundsCall
		evalExprs   []string
		pageAEvals  int
		pageExtConn int
		raiseCalls  []raiseReqRecord
		stallPaint  bool
	)

	var cdpSrv *testpipe.Server
	cdpSrv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://" + cdpSrv.HostPort + "/devtools/browser/focus",
			})
		case "/json/list":
			mu.Lock()
			titleA := liveTitles["tab_a"]
			titleB := liveTitles["tab_b"]
			titleExt := liveTitles["tab_ext"]
			mu.Unlock()
			_ = json.NewEncoder(w).Encode([]cdpTarget{
				{ID: "tab_a", Type: "page", URL: webURLA, Title: titleA, WebSocketDebuggerURL: "ws://" + cdpSrv.HostPort + "/devtools/page/tab_a"},
				{ID: "tab_b", Type: "page", URL: webURLB, Title: "__ag_focus_1234abcd__" + titleB, WebSocketDebuggerURL: "ws://" + cdpSrv.HostPort + "/devtools/page/tab_b"},
				{ID: "tab_ext", Type: "page", URL: "chrome://extensions/", Title: titleExt, WebSocketDebuggerURL: "ws://" + cdpSrv.HostPort + "/devtools/page/tab_ext"},
			})
		case "/devtools/browser/focus":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				for {
					raw, err := readMsg()
					if err != nil {
						return
					}
					var req struct {
						ID     int             `json:"id"`
						Method string          `json:"method"`
						Params json.RawMessage `json:"params"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return
					}
					switch req.Method {
					case "Browser.getWindowForTarget":
						var p struct {
							TargetID string `json:"targetId"`
						}
						_ = json.Unmarshal(req.Params, &p)
						mu.Lock()
						wid := winByTab[p.TargetID]
						st := stateByWin[wid]
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"windowId":%d,"bounds":{"width":1920,"height":1080,"windowState":%q}}}`, req.ID, wid, st)))
					case "Browser.setWindowBounds":
						var p struct {
							WindowID int `json:"windowId"`
							Bounds   struct {
								WindowState string `json:"windowState"`
							} `json:"bounds"`
						}
						_ = json.Unmarshal(req.Params, &p)
						mu.Lock()
						stateByWin[p.WindowID] = p.Bounds.WindowState
						setCalls = append(setCalls, setBoundsCall{WinID: p.WindowID, State: p.Bounds.WindowState})
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					}
				}
			})
		case "/devtools/page/tab_a":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				for {
					raw, err := readMsg()
					if err != nil {
						return
					}
					var req struct {
						ID     int    `json:"id"`
						Method string `json:"method"`
						Params struct {
							Expression   string `json:"expression"`
							AwaitPromise bool   `json:"awaitPromise"`
						} `json:"params"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return
					}
					expr := req.Params.Expression
					mu.Lock()
					evalExprs = append(evalExprs, expr)
					shouldStall := stallPaint && strings.Contains(expr, "requestAnimationFrame")
					mu.Unlock()

					if strings.Contains(expr, "__ag_focus_") && strings.Contains(expr, "document.title = t + prev") {
						// Extract injected tag prefix from const t = "...";
						idx := strings.Index(expr, `const t = "`)
						var tag string
						if idx >= 0 {
							rest := expr[idx+len(`const t = "`):]
							if end := strings.IndexByte(rest, '"'); end >= 0 {
								tag = rest[:end]
							}
						}
						mu.Lock()
						orig := liveTitles["tab_a"]
						pageAEvals++
						liveTitles["tab_a"] = tag + orig
						mu.Unlock()
						respPayload, _ := json.Marshal(map[string]any{
							"id": req.ID,
							"result": map[string]any{
								"result": map[string]any{
									"type":  "string",
									"value": orig,
								},
							},
						})
						_ = writeMsg(respPayload)
						continue
					}
					if strings.Contains(expr, "document.title.startsWith(t)") {
						// Restore original document.title
						idx := strings.Index(expr, `const orig = "`)
						var orig string
						if idx >= 0 {
							rest := expr[idx+len(`const orig = "`):]
							if end := strings.IndexByte(rest, '"'); end >= 0 {
								orig = rest[:end]
							}
						}
						mu.Lock()
						pageAEvals++
						liveTitles["tab_a"] = orig
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"result":{"type":"string","value":%q}}}`, req.ID, orig)))
						continue
					}
					if shouldStall {
						time.Sleep(450 * time.Millisecond)
						return
					}
					_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"result":{"type":"boolean","value":true}}}`, req.ID)))
				}
			})
		case "/devtools/page/tab_ext":
			mu.Lock()
			pageExtConn++
			mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer cdpSrv.Close()

	launcherSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/raise-window" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			MatchToken string `json:"matchToken"`
			Title      string `json:"title"`
			TimeoutMs  int    `json:"timeoutMs"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		raiseCalls = append(raiseCalls, raiseReqRecord{
			Token:      r.Header.Get(AppLauncherTokenHeader),
			MatchToken: body.MatchToken,
			Title:      body.Title,
			TimeoutMs:  body.TimeoutMs,
			LiveTitleA: liveTitles["tab_a"],
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "raised": true})
	}))
	defer launcherSrv.Close()

	dialFn := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == launcherSrv.HostPort {
			return launcherSrv.Listener.DialContext(ctx, network, addr)
		}
		return cdpSrv.Listener.DialContext(ctx, network, addr)
	}

	cli := NewClientWithDialer(cdpSrv.HostPort, true, dialFn)
	defer cli.Close()

	// 2. Without AppLauncher configured, RaiseTabWindow is a fast no-op
	if err := cli.RaiseTabWindow(context.Background(), "tab_a"); err != nil {
		t.Fatalf("RaiseTabWindow without launcher: %v", err)
	}
	mu.Lock()
	if len(raiseCalls) != 0 {
		mu.Unlock()
		t.Fatalf("expected 0 /raise-window calls before SetAppLauncher, got %d", len(raiseCalls))
	}
	mu.Unlock()

	cli.SetAppLauncher(launcherSrv.HostPort, launcherToken)

	// 3. ListTabs strips any transient __ag_focus_<hex8>__ prefix (tab_b)
	tabs, err := cli.ListTabs(context.Background())
	if err != nil {
		t.Fatalf("ListTabs: %v", err)
	}
	for _, tb := range tabs {
		if strings.Contains(tb.Title, "__ag_focus_") {
			t.Fatalf("ListTabs leaked internal focus tag in %+v", tb)
		}
	}

	// 4. RaiseTabWindow on http/https tab_a temporarily prepends __ag_focus_<hex8>__ during /raise-window and restores document.title in defer
	if err := cli.RaiseTabWindow(context.Background(), "tab_a"); err != nil {
		t.Fatalf("RaiseTabWindow(tab_a): %v", err)
	}
	mu.Lock()
	if len(raiseCalls) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 /raise-window call for tab_a, got %+v", raiseCalls)
	}
	rcA := raiseCalls[0]
	restoredTitleA := liveTitles["tab_a"]
	evalCountA := pageAEvals
	setCallsSnap := append([]setBoundsCall(nil), setCalls...)
	mu.Unlock()

	if rcA.Token != launcherToken {
		t.Fatalf("unexpected launcher token %q, want %q", rcA.Token, launcherToken)
	}
	if !strings.HasPrefix(rcA.MatchToken, "__ag_focus_") || len(rcA.MatchToken) != len("__ag_focus_00000000__") {
		t.Fatalf("invalid matchToken %q", rcA.MatchToken)
	}
	if rcA.Title != "今日头条" || rcA.TimeoutMs != 180 {
		t.Fatalf("unexpected /raise-window payload for tab_a: %+v", rcA)
	}
	if rcA.LiveTitleA != rcA.MatchToken+"今日头条" {
		t.Fatalf("expected document.title to carry matchToken while /raise-window executed, got %q", rcA.LiveTitleA)
	}
	if restoredTitleA != "今日头条" || evalCountA != 2 {
		t.Fatalf("expected document.title restored to '今日头条' in defer (2 evals), got title=%q evals=%d", restoredTitleA, evalCountA)
	}
	for _, sc := range setCallsSnap {
		if sc.State == "minimized" {
			t.Fatalf("RaiseTabWindow must NEVER minimize any window, got setWindowBounds %+v", setCallsSnap)
		}
	}

	// 5. RaiseTabWindow on chrome://extensions/ does NOT touch Page WS document.title and posts title-only /raise-window (timeoutMs=120)
	if err := cli.RaiseTabWindow(context.Background(), "tab_ext"); err != nil {
		t.Fatalf("RaiseTabWindow(tab_ext): %v", err)
	}
	mu.Lock()
	if len(raiseCalls) != 2 || pageExtConn != 0 {
		mu.Unlock()
		t.Fatalf("expected chrome:// RaiseTabWindow without Page WS connection, raiseCalls=%+v pageExtConn=%d", raiseCalls, pageExtConn)
	}
	rcExt := raiseCalls[1]
	mu.Unlock()
	if rcExt.MatchToken != "" || rcExt.Title != "扩展程序" || rcExt.TimeoutMs != 120 {
		t.Fatalf("unexpected /raise-window payload for chrome:// tab: %+v", rcExt)
	}

	// 6. EnsureWindowMaximized maximizes non-maximized window without minimizing anything
	if err := cli.EnsureWindowMaximized(context.Background(), "tab_a"); err != nil {
		t.Fatalf("EnsureWindowMaximized(normal): %v", err)
	}
	mu.Lock()
	if len(setCalls) != 1 || setCalls[0] != (setBoundsCall{WinID: 10, State: "maximized"}) {
		mu.Unlock()
		t.Fatalf("expected [maximized] on win 10, got %+v", setCalls)
	}
	evalExprs = nil
	mu.Unlock()

	// 7. WaitTabPainted awaits double requestAnimationFrame and enforces 200ms hard timeout silently
	if err := cli.WaitTabPainted(context.Background(), "tab_a"); err != nil {
		t.Fatalf("WaitTabPainted: %v", err)
	}
	mu.Lock()
	if len(evalExprs) != 1 || !strings.Contains(evalExprs[0], "requestAnimationFrame") {
		mu.Unlock()
		t.Fatalf("expected double-rAF Runtime.evaluate, got %v", evalExprs)
	}
	stallPaint = true
	mu.Unlock()
	start := time.Now()
	if err := cli.WaitTabPainted(context.Background(), "tab_a"); err != nil {
		t.Fatalf("stalled WaitTabPainted must return nil silently, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 420*time.Millisecond {
		t.Fatalf("WaitTabPainted exceeded hard 200ms timeout budget: %v", elapsed)
	}
}

func TestFetchExtensionIconOverTestPipe(t *testing.T) {
	const (
		adguardID = "bgnkhhnnamicmpeenaelnjfhikgbkllg"
		token     = "icon-launcher-token-2026"
	)
	pngPayload := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x01, 0x02, 0x03, 0x04}
	mode := "png"
	var mu sync.Mutex

	srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(AppLauncherTokenHeader) != token {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path != "/extension-icon" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		m := mode
		mu.Unlock()
		switch m {
		case "png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngPayload)
		case "html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<html>nope</html>")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)
	defer cli.Close()
	cli.SetAppLauncher(srv.HostPort, token)

	ct, raw, err := cli.FetchExtensionIcon(context.Background(), strings.ToUpper(adguardID))
	if err != nil || ct != "image/png" || !bytes.Equal(raw, pngPayload) {
		t.Fatalf("FetchExtensionIcon(png): ct=%q len=%d err=%v", ct, len(raw), err)
	}
	if _, _, err := cli.FetchExtensionIcon(context.Background(), "invalid-ext-id"); err == nil {
		t.Fatal("expected invalid extension ID error")
	}
	mu.Lock()
	mode = "html"
	mu.Unlock()
	if _, _, err := cli.FetchExtensionIcon(context.Background(), adguardID); err == nil {
		t.Fatal("expected non-image content-type rejection")
	}
	cli.SetAppLauncher(srv.HostPort, "wrong-tok")
	if _, _, err := cli.FetchExtensionIcon(context.Background(), adguardID); err == nil {
		t.Fatal("expected 403 error on wrong token")
	}
}

func TestNavigateWithOptionsInPlaceAsyncAndProtocolErrors(t *testing.T) {
	var (
		mu             sync.Mutex
		pages          []cdpTarget
		newTabHits     int
		newTabQueries  []string
		wsMethods      []string
		navigatedURLs  []string
		navBehavior    = "ok" // "ok" | "stall" | "rpc_error"
		releaseStallCh = make(chan struct{})
	)
	defer close(releaseStallCh)

	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			mu.Lock()
			out := append([]cdpTarget(nil), pages...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(out)
		case "/json/new":
			mu.Lock()
			newTabHits++
			newTabQueries = append(newTabQueries, r.URL.RawQuery)
			mu.Unlock()
			if r.Method == http.MethodPut {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			tNew := cdpTarget{
				ID:                   "tab-blank-new",
				Type:                 "page",
				URL:                  "about:blank",
				WebSocketDebuggerURL: "ws://" + srv.HostPort + "/devtools/page/tab-blank-new",
			}
			mu.Lock()
			pages = append(pages, tNew)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(tNew)
		case "/devtools/page/tab-existing", "/devtools/page/tab-blank-new":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				for {
					raw, err := readMsg()
					if err != nil {
						return
					}
					var req struct {
						ID     int    `json:"id"`
						Method string `json:"method"`
						Params struct {
							URL string `json:"url"`
						} `json:"params"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return
					}
					mu.Lock()
					wsMethods = append(wsMethods, req.Method)
					behavior := navBehavior
					if req.Method == "Page.navigate" {
						navigatedURLs = append(navigatedURLs, req.Params.URL)
					}
					mu.Unlock()

					if req.Method == "Page.bringToFront" {
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
						continue
					}
					if req.Method == "Page.navigate" {
						switch behavior {
						case "stall":
							select {
							case <-releaseStallCh:
							case <-time.After(3600 * time.Millisecond):
							}
							return
						case "rpc_error":
							_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"error":{"code":-32602,"message":"Cannot navigate to invalid URL"}}`, req.ID)))
							continue
						default:
							_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"frameId":"main"}}`, req.ID)))
						}
					}
				}
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)
	defer cli.Close()

	// 1. InPlace: true reuses existing non-blank page in-place (preserving back/forward history stack without /json/new).
	mu.Lock()
	pages = []cdpTarget{
		{
			ID:                   "tab-existing",
			Type:                 "page",
			URL:                  joinURL("https", "://", "example.com", "/initial"),
			WebSocketDebuggerURL: "ws://" + srv.HostPort + "/devtools/page/tab-existing",
		},
	}
	navBehavior = "ok"
	mu.Unlock()

	dest1 := joinURL("https", "://", "example.org", "/next-step")
	if err := cli.NavigateWithOptions(context.Background(), dest1, OpenOptions{InPlace: true}); err != nil {
		t.Fatalf("NavigateWithOptions(InPlace=true): %v", err)
	}
	mu.Lock()
	if newTabHits != 0 {
		mu.Unlock()
		t.Fatalf("InPlace=true must NOT call /json/new when non-blank page exists, got newTabHits=%d", newTabHits)
	}
	if len(wsMethods) != 2 || wsMethods[0] != "Page.bringToFront" || wsMethods[1] != "Page.navigate" {
		got := append([]string(nil), wsMethods...)
		mu.Unlock()
		t.Fatalf("unexpected WS RPC sequence: %v, want [Page.bringToFront Page.navigate]", got)
	}
	if len(navigatedURLs) != 1 || navigatedURLs[0] != dest1 {
		got := append([]string(nil), navigatedURLs...)
		mu.Unlock()
		t.Fatalf("unexpected navigatedURLs: %v, want [%s]", got, dest1)
	}

	// 2. Async: true with 0 existing pages creates an instant blank tab via /json/new (NO external URL query!)
	// and tolerates a >3.5s stalled Page.navigate within DefaultAsyncCommitWait (~2.5s), returning nil.
	pages = nil
	wsMethods = nil
	navigatedURLs = nil
	navBehavior = "stall"
	mu.Unlock()

	slowDest := joinURL("https", "://", "slow-blackhole.example.net", "/hang")
	start := time.Now()
	if err := cli.NavigateWithOptions(context.Background(), slowDest, OpenOptions{InPlace: true, Async: true}); err != nil {
		t.Fatalf("NavigateWithOptions(Async=true stalled target) returned error: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 2200*time.Millisecond || elapsed > 3200*time.Millisecond {
		t.Fatalf("expected Async default commit wait ~2.5s, took %v", elapsed)
	}

	mu.Lock()
	if newTabHits != 2 { // PUT (405) -> GET (200)
		hits := newTabHits
		mu.Unlock()
		t.Fatalf("expected PUT->GET /json/new blank tab creation (2 hits), got %d", hits)
	}
	for _, q := range newTabQueries {
		if q != "" {
			qs := append([]string(nil), newTabQueries...)
			mu.Unlock()
			t.Fatalf("Async /json/new MUST NOT carry external URL query, got queries=%v", qs)
		}
	}
	if len(navigatedURLs) != 1 || navigatedURLs[0] != slowDest {
		got := append([]string(nil), navigatedURLs...)
		mu.Unlock()
		t.Fatalf("expected Page.navigate to receive %q, got %v", slowDest, got)
	}

	// 3. Async: true still propagates explicit CDP JSON-RPC protocol errors immediately.
	navBehavior = "rpc_error"
	mu.Unlock()
	err := cli.NavigateWithOptions(context.Background(), dest1, OpenOptions{InPlace: true, Async: true, CommitWait: 500 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "Cannot navigate to invalid URL") {
		t.Fatalf("expected explicit CDP RPC error to be returned, got: %v", err)
	}
}
