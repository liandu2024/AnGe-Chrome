package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"

	"ange-chrome/internal/testpipe"
)

func TestCrossContainerAddrAndLoopbackHostInjection(t *testing.T) {
	const crossContainerAddr = "ange-chrome-u-a1b2c3d4e5f67890:9223"

	var mu sync.Mutex
	var dialedAddrs []string
	var seenHosts []string
	var navigatedURL string
	var browserClosed bool

	srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenHosts = append(seenHosts, r.URL.Path+"="+r.Host)
		mu.Unlock()

		// Simulate Chrome 136+/159 strict Host header security check on 127.0.0.1:9222
		if r.Host != CDPLoopbackHost {
			http.Error(w, "Host header is specified and is not an IP address or localhost: "+r.Host, http.StatusInternalServerError)
			return
		}

		switch r.URL.Path {
		case "/json/list":
			// Chrome inside the browser container always advertises ws://127.0.0.1:9222/...
			_ = json.NewEncoder(w).Encode([]cdpTarget{
				{
					ID:                   "page-cross-1",
					Type:                 "page",
					Title:                "Isolated Tab",
					URL:                  "about:blank",
					WebSocketDebuggerURL: "ws://127.0.0.1:9222/devtools/page/page-cross-1",
				},
			})
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"Browser":              "Chrome/159.0",
				"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/cross-root",
			})
		case "/devtools/page/page-cross-1":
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
					_ = json.Unmarshal(raw, &req)
					switch req.Method {
					case "Page.navigate":
						mu.Lock()
						navigatedURL = req.Params.URL
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					case "Page.getLayoutMetrics":
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"cssVisualViewport":{"clientWidth":1920,"clientHeight":993}}}`, req.ID)))
					default:
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					}
				}
			})
		case "/devtools/browser/cross-root":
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
					_ = json.Unmarshal(raw, &req)
					switch req.Method {
					case "Browser.getWindowForTarget":
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"windowId":3,"bounds":{"width":1920,"height":1080,"windowState":"maximized"}}}`, req.ID)))
					case "Browser.close":
						mu.Lock()
						browserClosed = true
						mu.Unlock()
						return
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

	dialer := func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dialedAddrs = append(dialedAddrs, addr)
		mu.Unlock()
		if addr != crossContainerAddr {
			return nil, fmt.Errorf("unexpected dial addr %q (must always dial container c.addr %q, never 127.0.0.1:9222)", addr, crossContainerAddr)
		}
		return srv.Listener.DialContext(ctx, network, srv.HostPort)
	}

	cli := NewClientWithDialer(crossContainerAddr, true, dialer)

	tabs, err := cli.ListTabs(context.Background())
	if err != nil || len(tabs) != 1 || tabs[0].ID != "page-cross-1" {
		t.Fatalf("ListTabs over cross-container forwarder failed: tabs=%+v err=%v", tabs, err)
	}

	wantURL := joinURL("https", "://", "example.com", "/isolated")
	if err := cli.Navigate(context.Background(), wantURL); err != nil {
		t.Fatalf("Navigate over cross-container forwarder failed: %v", err)
	}
	m, err := cli.GetViewportChromeMetrics(context.Background(), "page-cross-1")
	if err != nil || m.TopBarHeight != 87 || m.OuterHeight != 1080 || m.InnerHeight != 993 {
		t.Fatalf("GetViewportChromeMetrics over cross-container forwarder failed: m=%+v err=%v", m, err)
	}
	if err := cli.EnsureNonFullscreenMaximized(context.Background(), "page-cross-1"); err != nil {
		t.Fatalf("EnsureNonFullscreenMaximized over cross-container forwarder failed: %v", err)
	}
	if err := cli.CloseBrowser(context.Background()); err != nil {
		t.Fatalf("CloseBrowser over cross-container forwarder failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if navigatedURL != wantURL {
		t.Fatalf("navigatedURL = %q, want %q", navigatedURL, wantURL)
	}
	if !browserClosed {
		t.Fatal("expected Browser.close over cross-container WS")
	}
	if len(dialedAddrs) < 4 {
		t.Fatalf("expected >=4 dials to %s, got %v", crossContainerAddr, dialedAddrs)
	}
	for _, h := range seenHosts {
		if !strings.HasSuffix(h, "="+CDPLoopbackHost) {
			t.Fatalf("expected every HTTP/WS request to carry Host=%s, got %q", CDPLoopbackHost, h)
		}
	}
}

func TestGetViewportChromeMetricsHiDPIDIPPageZoomAndTransientOutlierGuard(t *testing.T) {
	var mu sync.Mutex
	curOuterH := 486
	curWinState := "maximized"
	curLayoutJSON := `{"visualViewport":{"clientWidth":1800,"clientHeight":798,"zoom":1},"cssVisualViewport":{"clientWidth":900,"clientHeight":399,"zoom":1},"cssLayoutViewport":{"clientWidth":900,"clientHeight":399},"layoutViewport":{"clientWidth":1800,"clientHeight":798}}`

	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://" + srv.HostPort + "/devtools/browser/zoom-root",
			})
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]cdpTarget{
				{
					ID:                   "tab_zoom",
					Type:                 "page",
					Title:                "Zoomed Page",
					URL:                  "https://example.com",
					WebSocketDebuggerURL: "ws://" + srv.HostPort + "/devtools/page/tab_zoom",
				},
			})
		case "/devtools/browser/zoom-root":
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
					if req.Method == "Browser.getWindowForTarget" {
						mu.Lock()
						h := curOuterH
						st := curWinState
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":{"windowId":5,"bounds":{"width":1920,"height":%d,"windowState":%q}}}`, req.ID, h, st)))
					}
				}
			})
		case "/devtools/page/tab_zoom":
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
					if req.Method == "Page.getLayoutMetrics" {
						mu.Lock()
						lJSON := curLayoutJSON
						mu.Unlock()
						_ = writeMsg([]byte(fmt.Sprintf(`{"id":%d,"result":%s}`, req.ID, lJSON)))
					}
				}
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)

	// 1. 2x Retina container (real .21 telemetry): bounds.height=486 (DIP), visualViewport.clientHeight=798 (physical px), cssVisualViewport={clientHeight:399, zoom:1} -> TopBarHeight MUST be 87 DIP!
	m2x, err := cli.GetViewportChromeMetrics(context.Background(), "tab_zoom")
	if err != nil {
		t.Fatalf("GetViewportChromeMetrics(2x Retina DIP): %v", err)
	}
	if m2x.OuterHeight != 486 || m2x.InnerHeight != 399 || m2x.TopBarHeight != 87 {
		t.Fatalf("expected 2x Retina OuterHeight=486 InnerHeight=399 TopBarHeight=87, got %+v", m2x)
	}

	// 2. 2x Retina + page zoomed 125%: bounds.height=486, visualViewport.clientHeight=798, cssVisualViewport={clientHeight:319.2, zoom:1.25} -> 319.2 * 1.25 = 399 -> TopBarHeight MUST stay 87 DIP!
	mu.Lock()
	curLayoutJSON = `{"visualViewport":{"clientWidth":1800,"clientHeight":798,"zoom":1.25},"cssVisualViewport":{"clientWidth":720,"clientHeight":319.2,"zoom":1.25}}`
	mu.Unlock()
	m2xZoom, err := cli.GetViewportChromeMetrics(context.Background(), "tab_zoom")
	if err != nil {
		t.Fatalf("GetViewportChromeMetrics(2x Retina + 125%% page zoom): %v", err)
	}
	if m2xZoom.OuterHeight != 486 || m2xZoom.InnerHeight != 399 || m2xZoom.TopBarHeight != 87 {
		t.Fatalf("expected 2x Retina zoomed TopBarHeight=87 InnerHeight=399, got %+v", m2xZoom)
	}

	// 3. 1.5x HiDPI with bookmark bar (real .21 telemetry): bounds.height=789, visualViewport.clientHeight=1002, cssVisualViewport={clientHeight:668, zoom:1} -> TopBarHeight MUST be 121 DIP!
	mu.Lock()
	curOuterH = 789
	curLayoutJSON = `{"visualViewport":{"clientWidth":1920,"clientHeight":1002,"zoom":1},"cssVisualViewport":{"clientWidth":1280,"clientHeight":668,"zoom":1}}`
	mu.Unlock()
	m15xBookmark, err := cli.GetViewportChromeMetrics(context.Background(), "tab_zoom")
	if err != nil {
		t.Fatalf("GetViewportChromeMetrics(1.5x HiDPI with bookmark bar): %v", err)
	}
	if m15xBookmark.OuterHeight != 789 || m15xBookmark.InnerHeight != 668 || m15xBookmark.TopBarHeight != 121 {
		t.Fatalf("expected 1.5x bookmark bar OuterHeight=789 InnerHeight=668 TopBarHeight=121, got %+v", m15xBookmark)
	}

	// 4. Fallback to cssLayoutViewport when cssVisualViewport is omitted
	mu.Lock()
	curOuterH = 1080
	curLayoutJSON = `{"cssLayoutViewport":{"clientWidth":1920,"clientHeight":993}}`
	mu.Unlock()
	mCSSLay, err := cli.GetViewportChromeMetrics(context.Background(), "tab_zoom")
	if err != nil || mCSSLay.InnerHeight != 993 || mCSSLay.TopBarHeight != 87 {
		t.Fatalf("expected cssLayoutViewport fallback TopBarHeight=87, got %+v err=%v", mCSSLay, err)
	}

	// 5. Transient mid-resize outlier frame (diff = 1440 - 993 = 447 > 220) -> MUST NOT report huge topBar; returns ErrTransientViewportMetrics & TopBarHeight=0!
	mu.Lock()
	curOuterH = 1440
	curLayoutJSON = `{"cssVisualViewport":{"clientWidth":1920,"clientHeight":993,"zoom":1}}`
	mu.Unlock()
	mOutlier, err := cli.GetViewportChromeMetrics(context.Background(), "tab_zoom")
	if !errors.Is(err, ErrTransientViewportMetrics) {
		t.Fatalf("expected ErrTransientViewportMetrics when diff=447 > 220, got err=%v m=%+v", err, mOutlier)
	}
	if mOutlier.TopBarHeight != 0 {
		t.Fatalf("expected outlier TopBarHeight=0 (never huge diff), got %+v", mOutlier)
	}

	// 6. Transient shrink-resize frame (outerH=720 < innerH=993 while maximized) -> returns ErrTransientViewportMetrics & TopBarHeight=0!
	mu.Lock()
	curOuterH = 720
	mu.Unlock()
	mShrink, err := cli.GetViewportChromeMetrics(context.Background(), "tab_zoom")
	if !errors.Is(err, ErrTransientViewportMetrics) || mShrink.TopBarHeight != 0 {
		t.Fatalf("expected ErrTransientViewportMetrics on shrink mismatch, got m=%+v err=%v", mShrink, err)
	}
}
