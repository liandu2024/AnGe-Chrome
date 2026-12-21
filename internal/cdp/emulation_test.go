package cdp

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/testpipe"
)

func TestClassifyDeviceProfileAndParseChromeMajorVersion(t *testing.T) {
	tVal := true
	fVal := false

	cases := []struct {
		name     string
		ua       string
		uaMobile *bool
		platform string
		touchPts int
		want     DeviceProfile
	}{
		{
			name: "iPhone Safari",
			ua:   "Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.2 Mobile/15E148 Safari/604.1",
			want: DeviceProfileMobile,
		},
		{
			name: "iPod Touch",
			ua:   "Mozilla/5.0 (iPod touch; CPU iPhone OS 16_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148",
			want: DeviceProfileMobile,
		},
		{
			name: "Android Chrome Phone",
			ua:   "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Mobile Safari/537.36",
			want: DeviceProfileMobile,
		},
		{
			name:     "Client Hint userAgentData.mobile=true overrides desktop-looking UA",
			ua:       "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/159.0.0.0 Safari/537.36",
			uaMobile: &tVal,
			want:     DeviceProfileMobile,
		},
		{
			name: "Classic iPad UA",
			ua:   "Mozilla/5.0 (iPad; CPU OS 17_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Mobile/15E148 Safari/604.1",
			want: DeviceProfileTablet,
		},
		{
			name:     "iPadOS 13+ desktop-class Safari (MacIntel + maxTouchPoints > 1)",
			ua:       "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15",
			uaMobile: &fVal,
			platform: "MacIntel",
			touchPts: 5,
			want:     DeviceProfileTablet,
		},
		{
			name: "Android Tablet (Android without Mobile)",
			ua:   "Mozilla/5.0 (Linux; Android 14; Pixel Tablet) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36",
			want: DeviceProfileTablet,
		},
		{
			name:     "macOS Desktop (MacIntel + maxTouchPoints == 0)",
			ua:       "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36",
			uaMobile: &fVal,
			platform: "MacIntel",
			touchPts: 0,
			want:     DeviceProfileDesktop,
		},
		{
			name:     "Windows Touch Laptop remains desktop",
			ua:       "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36",
			platform: "Win32",
			touchPts: 10,
			want:     DeviceProfileDesktop,
		},
	}

	for _, tc := range cases {
		if got := ClassifyDeviceProfile(tc.ua, tc.uaMobile, tc.platform, tc.touchPts); got != tc.want {
			t.Fatalf("%s: ClassifyDeviceProfile = %q, want %q", tc.name, got, tc.want)
		}
	}

	if got := ParseChromeMajorVersion("Chrome/159.0.7258.0", ""); got != "159" {
		t.Fatalf("ParseChromeMajorVersion(Chrome/159.0.7258.0) = %q, want 159", got)
	}
	if got := ParseChromeMajorVersion("", "Mozilla/5.0 Chrome/142.0.1.2 Safari/537.36"); got != "142" {
		t.Fatalf("ParseChromeMajorVersion fallback UA = %q, want 142", got)
	}
	if got := ParseChromeMajorVersion("UnknownBrowser", ""); got != DefaultChromeMajorVersion {
		t.Fatalf("ParseChromeMajorVersion fallback default = %q, want %s", got, DefaultChromeMajorVersion)
	}

	ua, meta := BuildMobileUserAgent("159")
	wantUA := "Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Mobile Safari/537.36"
	if ua != wantUA {
		t.Fatalf("BuildMobileUserAgent(159) UA = %q, want %q", ua, wantUA)
	}
	if !meta.Mobile || meta.Platform != "Android" || meta.PlatformVersion != "10.0.0" || meta.Model != "K" || meta.FullVersion != "159.0.0.0" || len(meta.Brands) != 3 {
		t.Fatalf("unexpected UserAgentMetadata: %+v", meta)
	}
}

type recordedCDPCall struct {
	ConnSeq   int
	SessionID string
	Method    string
	Params    map[string]any
}

type fakeEmulCDPServer struct {
	srv *testpipe.Server

	mu         sync.Mutex
	connWrite  sync.Mutex
	connSeq    int
	activeConn net.Conn
	calls      []recordedCDPCall
	targets    []map[string]string
}

func newFakeEmulCDPServer(t *testing.T) *fakeEmulCDPServer {
	t.Helper()
	f := &fakeEmulCDPServer{
		targets: []map[string]string{
			{"targetId": "tab-existing-1", "type": "page"},
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		if r.Host != CDPLoopbackHost {
			http.Error(w, "bad host header", http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Browser":              "Chrome/159.0.7258.0",
			"User-Agent":           "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36",
			"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/fake-emul",
		})
	})

	mux.HandleFunc("/devtools/browser/fake-emul", func(w http.ResponseWriter, r *http.Request) {
		if r.Host != CDPLoopbackHost {
			http.Error(w, "bad ws host", http.StatusForbidden)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("response writer does not support hijacking")
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		accept := computeWSAccept(r.Header.Get("Sec-WebSocket-Key"))
		_, _ = io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n")
		_ = rw.Flush()

		f.mu.Lock()
		f.connSeq++
		seq := f.connSeq
		f.activeConn = conn
		f.mu.Unlock()

		sendJSON := func(v any) error {
			raw, _ := json.Marshal(v)
			f.connWrite.Lock()
			defer f.connWrite.Unlock()
			return testWriteServerWSFrame(conn, 0x1, raw)
		}

		for {
			op, payload, rErr := testReadClientWSFrame(rw.Reader)
			if rErr != nil {
				_ = conn.Close()
				return
			}
			if op == 0x8 {
				_ = conn.Close()
				return
			}
			if op != 0x1 {
				continue
			}

			var req struct {
				ID        int            `json:"id"`
				SessionID string         `json:"sessionId"`
				Method    string         `json:"method"`
				Params    map[string]any `json:"params"`
			}
			if err := json.Unmarshal(payload, &req); err != nil {
				continue
			}

			f.mu.Lock()
			f.calls = append(f.calls, recordedCDPCall{
				ConnSeq:   seq,
				SessionID: req.SessionID,
				Method:    req.Method,
				Params:    req.Params,
			})
			curTargets := append([]map[string]string(nil), f.targets...)
			f.mu.Unlock()

			switch req.Method {
			case "Target.getTargets":
				_ = sendJSON(map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"targetInfos": curTargets,
					},
				})
			case "Target.attachToTarget":
				tid, _ := req.Params["targetId"].(string)
				sid := "sess-" + tid
				_ = sendJSON(map[string]any{
					"method": "Target.attachedToTarget",
					"params": map[string]any{
						"sessionId":          sid,
						"waitingForDebugger": false,
						"targetInfo": map[string]any{
							"targetId": tid,
							"type":     "page",
						},
					},
				})
				_ = sendJSON(map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"sessionId": sid,
					},
				})
			default:
				resp := map[string]any{
					"id":     req.ID,
					"result": map[string]any{},
				}
				if req.SessionID != "" {
					resp["sessionId"] = req.SessionID
				}
				_ = sendJSON(resp)
			}
		}
	})

	f.srv = testpipe.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEmulCDPServer) newClient() *Client {
	return NewClientWithDialer(f.srv.HostPort, true, f.srv.Listener.DialContext)
}

func (f *fakeEmulCDPServer) emitAttachedTarget(sessionID, targetID, targetType string, waiting bool) error {
	f.mu.Lock()
	conn := f.activeConn
	if targetType == "page" {
		exists := false
		for _, item := range f.targets {
			if item["targetId"] == targetID {
				exists = true
				break
			}
		}
		if !exists {
			f.targets = append(f.targets, map[string]string{"targetId": targetID, "type": "page"})
		}
	}
	f.mu.Unlock()
	if conn == nil {
		return io.ErrClosedPipe
	}
	raw, _ := json.Marshal(map[string]any{
		"method": "Target.attachedToTarget",
		"params": map[string]any{
			"sessionId":          sessionID,
			"waitingForDebugger": waiting,
			"targetInfo": map[string]any{
				"targetId": targetID,
				"type":     targetType,
			},
		},
	})
	f.connWrite.Lock()
	defer f.connWrite.Unlock()
	return testWriteServerWSFrame(conn, 0x1, raw)
}

func (f *fakeEmulCDPServer) dropActiveConn() {
	f.mu.Lock()
	conn := f.activeConn
	f.activeConn = nil
	f.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

func (f *fakeEmulCDPServer) snapshotCalls() []recordedCDPCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedCDPCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeEmulCDPServer) resetCalls() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

func testWriteServerWSFrame(w io.Writer, opcode byte, payload []byte) error {
	var hdr [10]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	hdrLen := 2
	n := len(payload)
	switch {
	case n < 126:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}
	buf := make([]byte, hdrLen+n)
	copy(buf[:hdrLen], hdr[:hdrLen])
	copy(buf[hdrLen:], payload)
	_, err := w.Write(buf)
	return err
}

func testReadClientWSFrame(r *bufio.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	op := hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint64(ext[:]))
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, int(length))
	if length > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
	}
	return op, payload, nil
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func hasCallMatching(calls []recordedCDPCall, sessionID, method string, check func(params map[string]any) bool) bool {
	for _, c := range calls {
		if c.SessionID == sessionID && c.Method == method {
			if check == nil || check(c.Params) {
				return true
			}
		}
	}
	return false
}

func TestEmulationControllerMobileTabletDesktopLanguageAndReconnect(t *testing.T) {
	fake := newFakeEmulCDPServer(t)
	cli := fake.newClient()
	t.Cleanup(func() { _ = cli.Close() })

	ctrl := cli.Emulation()
	ctrl.SetReconnectBaseDelay(25 * time.Millisecond)

	ctx := context.Background()

	// 1. Apply mobile profile + zh-TW language alignment: existing page must receive mobile UA (Chrome/159 + mobile:true metadata + acceptLanguage),
	//    Accept-Language header, setDeviceMetricsOverride(mobile:true), setTouchEmulationEnabled(true,5), setEmitTouchEventsForMouse(true,"mobile"), setScrollbarsHidden(true), and runIfWaitingForDebugger.
	changed, err := ctrl.Apply(ctx, DeviceProfileMobile, "zh-TW")
	if err != nil || !changed {
		t.Fatalf("ctrl.Apply(mobile, zh-TW) changed=%v err=%v", changed, err)
	}

	calls := fake.snapshotCalls()
	if !hasCallMatching(calls, "", "Target.setAutoAttach", func(p map[string]any) bool {
		return p["autoAttach"] == true && p["waitForDebuggerOnStart"] == true && p["flatten"] == true
	}) {
		t.Fatalf("missing Target.setAutoAttach(flatten:true, waitForDebuggerOnStart:true): %+v", calls)
	}
	if !hasCallMatching(calls, "", "Target.setDiscoverTargets", func(p map[string]any) bool {
		return p["discover"] == true
	}) {
		t.Fatalf("missing Target.setDiscoverTargets(discover:true)")
	}

	assertMobileSessionCalls := func(cList []recordedCDPCall, sid string) {
		t.Helper()
		if !hasCallMatching(cList, sid, "Emulation.setUserAgentOverride", func(p map[string]any) bool {
			ua, _ := p["userAgent"].(string)
			al, _ := p["acceptLanguage"].(string)
			meta, _ := p["userAgentMetadata"].(map[string]any)
			return strings.Contains(ua, "Chrome/159.0.0.0 Mobile Safari/537.36") &&
				strings.HasPrefix(al, "zh-TW") &&
				meta != nil && meta["mobile"] == true && meta["platform"] == "Android"
		}) {
			t.Fatalf("session %s missing mobile Emulation.setUserAgentOverride with Chrome/159 + mobile:true + zh-TW: %+v", sid, cList)
		}
		if !hasCallMatching(cList, sid, "Network.setExtraHTTPHeaders", func(p map[string]any) bool {
			hdrs, _ := p["headers"].(map[string]any)
			al, _ := hdrs["Accept-Language"].(string)
			return strings.HasPrefix(al, "zh-TW")
		}) {
			t.Fatalf("session %s missing Network.setExtraHTTPHeaders Accept-Language", sid)
		}
		if !hasCallMatching(cList, sid, "Emulation.setDeviceMetricsOverride", func(p map[string]any) bool {
			return p["mobile"] == true && p["width"] == float64(0) && p["height"] == float64(0)
		}) {
			t.Fatalf("session %s missing Emulation.setDeviceMetricsOverride(mobile:true)", sid)
		}
		if !hasCallMatching(cList, sid, "Emulation.setTouchEmulationEnabled", func(p map[string]any) bool {
			return p["enabled"] == true && p["maxTouchPoints"] == float64(5)
		}) {
			t.Fatalf("session %s missing Emulation.setTouchEmulationEnabled(true,5)", sid)
		}
		if !hasCallMatching(cList, sid, "Emulation.setEmitTouchEventsForMouse", func(p map[string]any) bool {
			return p["enabled"] == true && p["configuration"] == "mobile"
		}) {
			t.Fatalf("session %s missing Emulation.setEmitTouchEventsForMouse(true,mobile)", sid)
		}
		if !hasCallMatching(cList, sid, "Emulation.setScrollbarsHidden", func(p map[string]any) bool {
			return p["hidden"] == true
		}) {
			t.Fatalf("session %s missing Emulation.setScrollbarsHidden(true)", sid)
		}
		if !hasCallMatching(cList, sid, "Runtime.runIfWaitingForDebugger", nil) {
			t.Fatalf("session %s missing Runtime.runIfWaitingForDebugger", sid)
		}
	}

	assertMobileSessionCalls(calls, "sess-tab-existing-1")

	// Calling SetProfile(mobile) again when unchanged must return changed=false and emit zero CDP commands.
	fake.resetCalls()
	changedAgain, err := ctrl.SetProfile(ctx, DeviceProfileMobile)
	if err != nil || changedAgain {
		t.Fatalf("expected redundant SetProfile(mobile) to return changed=false, got changed=%v err=%v", changedAgain, err)
	}
	if got := len(fake.snapshotCalls()); got != 0 {
		t.Fatalf("expected 0 CDP calls on unchanged mobile profile, got %d", got)
	}

	// 2. Newly attached page target (waitForDebuggerOnStart=true) and non-page service_worker target:
	//    page target gets full mobile emulation + runIfWaitingForDebugger; service_worker gets ONLY runIfWaitingForDebugger.
	if err := fake.emitAttachedTarget("sess-sw-1", "sw-1", "service_worker", true); err != nil {
		t.Fatalf("emitAttachedTarget(service_worker): %v", err)
	}
	if err := fake.emitAttachedTarget("sess-tab-new-2", "tab-new-2", "page", true); err != nil {
		t.Fatalf("emitAttachedTarget(page): %v", err)
	}
	waitForCondition(t, 2*time.Second, "new page & service_worker attachment commands", func() bool {
		snap := fake.snapshotCalls()
		return hasCallMatching(snap, "sess-sw-1", "Runtime.runIfWaitingForDebugger", nil) &&
			hasCallMatching(snap, "sess-tab-new-2", "Runtime.runIfWaitingForDebugger", nil)
	})
	newTargetCalls := fake.snapshotCalls()
	assertMobileSessionCalls(newTargetCalls, "sess-tab-new-2")
	if hasCallMatching(newTargetCalls, "sess-sw-1", "Emulation.setDeviceMetricsOverride", nil) {
		t.Fatal("service_worker target must NOT receive page Emulation commands")
	}

	// 3. Switch to tablet profile: desktop UA restored (preserving zh-TW acceptLanguage), clearDeviceMetricsOverride (no mobile:true!),
	//    while touch emulation + setEmitTouchEventsForMouse("mobile") + setScrollbarsHidden(true) remain enabled.
	fake.resetCalls()
	changedTablet, err := ctrl.SetProfile(ctx, DeviceProfileTablet)
	if err != nil || !changedTablet {
		t.Fatalf("SetProfile(tablet) changed=%v err=%v", changedTablet, err)
	}
	tabletCalls := fake.snapshotCalls()
	for _, sid := range []string{"sess-tab-existing-1", "sess-tab-new-2"} {
		if !hasCallMatching(tabletCalls, sid, "Emulation.setUserAgentOverride", func(p map[string]any) bool {
			ua, _ := p["userAgent"].(string)
			al, _ := p["acceptLanguage"].(string)
			_, hasMeta := p["userAgentMetadata"]
			return strings.Contains(ua, "X11; Linux x86_64") && !strings.Contains(ua, "Mobile") &&
				strings.HasPrefix(al, "zh-TW") && !hasMeta
		}) {
			t.Fatalf("tablet session %s missing desktop UA + preserved acceptLanguage: %+v", sid, tabletCalls)
		}
		if !hasCallMatching(tabletCalls, sid, "Emulation.clearDeviceMetricsOverride", nil) {
			t.Fatalf("tablet session %s missing Emulation.clearDeviceMetricsOverride", sid)
		}
		if hasCallMatching(tabletCalls, sid, "Emulation.setDeviceMetricsOverride", nil) {
			t.Fatalf("tablet session %s must NOT call setDeviceMetricsOverride(mobile:true)", sid)
		}
		if !hasCallMatching(tabletCalls, sid, "Emulation.setEmitTouchEventsForMouse", func(p map[string]any) bool {
			return p["enabled"] == true && p["configuration"] == "mobile"
		}) {
			t.Fatalf("tablet session %s missing Emulation.setEmitTouchEventsForMouse(true,mobile)", sid)
		}
		if !hasCallMatching(tabletCalls, sid, "Emulation.setScrollbarsHidden", func(p map[string]any) bool {
			return p["hidden"] == true
		}) {
			t.Fatalf("tablet session %s missing Emulation.setScrollbarsHidden(true)", sid)
		}
	}

	// 4. Unexpected WebSocket disconnect -> controller automatically reconnects and replays current tablet + zh-TW state.
	fake.resetCalls()
	fake.dropActiveConn()
	waitForCondition(t, 2*time.Second, "auto-reconnect and replay after WS drop", func() bool {
		snap := fake.snapshotCalls()
		return hasCallMatching(snap, "sess-tab-existing-1", "Emulation.setEmitTouchEventsForMouse", func(p map[string]any) bool {
			return p["enabled"] == true && p["configuration"] == "mobile"
		}) && hasCallMatching(snap, "sess-tab-new-2", "Emulation.setScrollbarsHidden", func(p map[string]any) bool {
			return p["hidden"] == true
		})
	})

	// 5. Switch back to desktop: clears device metrics, disables touch emulation / emitTouchEventsForMouse / scrollbarsHidden, and restores desktop UA.
	fake.resetCalls()
	changedDesktop, err := ctrl.SetProfile(ctx, DeviceProfileDesktop)
	if err != nil || !changedDesktop {
		t.Fatalf("SetProfile(desktop) changed=%v err=%v", changedDesktop, err)
	}
	desktopCalls := fake.snapshotCalls()
	for _, sid := range []string{"sess-tab-existing-1", "sess-tab-new-2"} {
		if !hasCallMatching(desktopCalls, sid, "Emulation.clearDeviceMetricsOverride", nil) {
			t.Fatalf("desktop reset session %s missing clearDeviceMetricsOverride", sid)
		}
		if !hasCallMatching(desktopCalls, sid, "Emulation.setTouchEmulationEnabled", func(p map[string]any) bool {
			return p["enabled"] == false
		}) {
			t.Fatalf("desktop reset session %s missing setTouchEmulationEnabled(false)", sid)
		}
		if !hasCallMatching(desktopCalls, sid, "Emulation.setEmitTouchEventsForMouse", func(p map[string]any) bool {
			return p["enabled"] == false
		}) {
			t.Fatalf("desktop reset session %s missing setEmitTouchEventsForMouse(false)", sid)
		}
		if !hasCallMatching(desktopCalls, sid, "Emulation.setScrollbarsHidden", func(p map[string]any) bool {
			return p["hidden"] == false
		}) {
			t.Fatalf("desktop reset session %s missing setScrollbarsHidden(false)", sid)
		}
	}
}
