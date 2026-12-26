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
	"testing"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
)

type poolTestDocker struct {
	mu         sync.Mutex
	containers map[string]dockerctl.CreateContainerSpec
	running    map[string]bool
}

func newPoolTestDocker() *poolTestDocker {
	return &poolTestDocker{
		containers: make(map[string]dockerctl.CreateContainerSpec),
		running:    make(map[string]bool),
	}
}

func (d *poolTestDocker) Ping(_ context.Context) error { return nil }

func (d *poolTestDocker) InspectContainer(_ context.Context, name string) (dockerctl.ContainerState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	spec, ok := d.containers[name]
	if !ok {
		return dockerctl.ContainerState{}, dockerctl.ErrContainerNotFound
	}
	lbls := make(map[string]string, len(spec.Labels))
	for k, v := range spec.Labels {
		lbls[k] = v
	}
	run := d.running[name]
	st := "exited"
	if run {
		st = "running"
	}
	return dockerctl.ContainerState{
		Status:  st,
		Running: run,
		Labels:  lbls,
		Env:     append([]string(nil), spec.Env...),
	}, nil
}

func (d *poolTestDocker) StartContainer(_ context.Context, name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.containers[name]; !ok {
		return dockerctl.ErrContainerNotFound
	}
	d.running[name] = true
	return nil
}

func (d *poolTestDocker) StopContainer(_ context.Context, name string, _ int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.containers[name]; !ok {
		return dockerctl.ErrContainerNotFound
	}
	d.running[name] = false
	return nil
}

func (d *poolTestDocker) ListManagedContainers(_ context.Context) ([]dockerctl.ManagedContainer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []dockerctl.ManagedContainer
	for name, spec := range d.containers {
		if spec.Labels[dockerctl.LabelManaged] != "true" {
			continue
		}
		st := "exited"
		if d.running[name] {
			st = "running"
		}
		out = append(out, dockerctl.ManagedContainer{
			ID:     "id-" + name,
			Name:   name,
			State:  st,
			Status: st,
			Labels: spec.Labels,
		})
	}
	return out, nil
}

func (d *poolTestDocker) CreateContainer(_ context.Context, spec dockerctl.CreateContainerSpec) (string, error) {
	if err := dockerctl.ValidateManagedContainerName(spec.Name); err != nil {
		return "", err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.containers[spec.Name] = spec
	return "id-" + spec.Name, nil
}

func (d *poolTestDocker) RemoveContainer(_ context.Context, name string, _ bool) error {
	if err := dockerctl.ValidateManagedContainerName(name); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.containers, name)
	delete(d.running, name)
	return nil
}

type poolTestCDP struct {
	mu      sync.Mutex
	nextTab int
	tabs    map[string]cdp.TabInfo
}

func newPoolTestCDP() *poolTestCDP {
	return &poolTestCDP{
		tabs: make(map[string]cdp.TabInfo),
	}
}

func (c *poolTestCDP) Navigate(_ context.Context, targetURL string) error {
	_, _ = c.CreateTab(context.Background(), targetURL)
	return nil
}

func (c *poolTestCDP) CloseBrowser(_ context.Context) error { return nil }

func (c *poolTestCDP) ListTabs(_ context.Context) ([]cdp.TabInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]cdp.TabInfo, 0, len(c.tabs))
	for _, t := range c.tabs {
		out = append(out, t)
	}
	return out, nil
}

func (c *poolTestCDP) Probe(_ context.Context, opts cdp.ProbeOptions) (*cdp.ProbeResult, error) {
	return &cdp.ProbeResult{OK: true, URL: opts.URL, FinalURL: opts.URL, Status: 200}, nil
}

func (c *poolTestCDP) GetViewportChromeMetrics(_ context.Context, _ string) (cdp.ViewportChromeMetrics, error) {
	return cdp.ViewportChromeMetrics{WindowState: "maximized", OuterHeight: 1080, InnerHeight: 993, TopBarHeight: 87}, nil
}

func (c *poolTestCDP) EnsureNonFullscreenMaximized(_ context.Context, _ string) error {
	return nil
}

func (c *poolTestCDP) CreateTab(_ context.Context, initialURL string) (cdp.TabInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextTab++
	id := fmt.Sprintf("tab-%d", c.nextTab)
	if initialURL == "" {
		initialURL = "chrome://newtab/"
	}
	info := cdp.TabInfo{ID: id, Title: "Tab " + id, URL: initialURL}
	c.tabs[id] = info
	return info, nil
}

func (c *poolTestCDP) ActivateTab(_ context.Context, targetID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.tabs[targetID]; !ok {
		return errors.New("tab not found")
	}
	return nil
}

func (c *poolTestCDP) NavigateTab(_ context.Context, targetID, targetURL string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.tabs[targetID]
	if !ok {
		return errors.New("tab not found")
	}
	t.URL = targetURL
	c.tabs[targetID] = t
	return nil
}

func (c *poolTestCDP) CloseTab(_ context.Context, targetID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.tabs, targetID)
	return nil
}

func (c *poolTestCDP) ApplyTabLanguage(_ context.Context, _, _ string) error { return nil }
func (c *poolTestCDP) ApplyTabTheme(_ context.Context, _, _ string) error    { return nil }
func (c *poolTestCDP) HistoryDelta(_ context.Context, _ string, _ int) error { return nil }
func (c *poolTestCDP) ReloadTab(_ context.Context, _ string) error           { return nil }

func (c *poolTestCDP) EnsureWindowFullscreen(_ context.Context, _ string, _ bool) error {
	return nil
}

func TestMultiWorkspaceIsolationUIModeSessionRevokeAndCapacity(t *testing.T) {
	dk := newPoolTestDocker()

	var upMu sync.Mutex
	upstreams := make(map[string]*testpipe.Server)
	t.Cleanup(func() {
		upMu.Lock()
		defer upMu.Unlock()
		for _, s := range upstreams {
			s.Close()
		}
	})

	getContainerUpstream := func(containerName string) *testpipe.Server {
		upMu.Lock()
		defer upMu.Unlock()
		if s, ok := upstreams[containerName]; ok {
			return s
		}
		s := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/json/version" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"Browser":"Chrome/159.0","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/1"}`))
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

				sc := bufio.NewScanner(rw.Reader)
				for sc.Scan() {
					_, _ = fmt.Fprintf(conn, "%s:%s\n", containerName, sc.Text())
				}
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, "DESKTOP:%s", containerName)
		}))
		upstreams[containerName] = s
		return s
	}

	dialRouter := func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil || host == "" {
			host = addr
		}
		srv := getContainerUpstream(host)
		return srv.Listener.DialContext(ctx, network, srv.HostPort)
	}

	dataDir := t.TempDir()
	st, err := store.Open(store.Options{
		DataDir:       dataDir,
		FlushInterval: time.Hour,
		DefaultSettings: store.RuntimeSettings{
			IdleTimeoutMin:     15,
			DisconnectGraceSec: 120,
			KeepAliveMaxMin:    360,
			AllowPrivateURLs:   true,
			DefaultUIMode:      store.UIModeStandard,
			MaxActiveBrowsers:  2,
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Create 4 API Keys:
	// - panelKey: namespace="ange-panel" (launch)
	// - openBoxKey: namespace="open-box" (launch, control)
	// - rawKeyC & rawKeyD: empty namespace (must auto-isolate as key_<id>, never merge!)
	_, panelToken, err := st.CreateAPIKey(store.CreateKeyInput{
		Name:      "AnGe-Panel Main",
		Namespace: "ange-panel",
		Scopes:    []string{store.ScopeBrowserLaunch, store.ScopeBrowserRead},
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey panel: %v", err)
	}
	_, openBoxToken, err := st.CreateAPIKey(store.CreateKeyInput{
		Name:      "Open-Box Main",
		Namespace: "open-box",
		Scopes:    []string{store.ScopeBrowserLaunch, store.ScopeBrowserControl},
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey openbox: %v", err)
	}
	keyCView, rawTokenC, _ := st.CreateAPIKey(store.CreateKeyInput{
		Name:   "Unnamed App C",
		Scopes: []string{store.ScopeBrowserLaunch},
	}, "127.0.0.1")
	keyDView, rawTokenD, _ := st.CreateAPIKey(store.CreateKeyInput{
		Name:   "Unnamed App D",
		Scopes: []string{store.ScopeBrowserLaunch},
	}, "127.0.0.1")

	cfg := &config.Config{
		Listen:          ":0",
		Driver:          config.DriverSelkies,
		DataDir:         dataDir,
		HostDataDir:     dataDir,
		PoolEnabled:     true,
		PoolNetwork:     "ange-chrome-net",
		CDPProxyPort:    9223,
		UpstreamUser:    "ange",
		UpstreamPass:    "pass",
		StopTimeout:     5 * time.Second,
		WakingTimeout:   5 * time.Second,
		SessionTTL:      12 * time.Hour,
		TrustProxy:      true,
		InsecureCookie:  true,
		BrowserTemplate: config.DefaultBrowserTemplateConfig(),
	}

	pool, err := lifecycle.NewPoolManager(lifecycle.PoolOptions{
		Config:        cfg,
		Docker:        dk,
		Store:         st,
		ProbeInterval: 10 * time.Millisecond,
		IdleCheckTick: time.Hour,
		Dial:          dialRouter,
		NewDriver: func(cname, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
			return driver.NewForEndpoint(config.DriverSelkies, upstreamAddr, cdpAddr, "ange", "pass", dialRouter)
		},
		NewCDP: func(_, _ string, _ bool) cdp.Inspector {
			return newPoolTestCDP()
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
	apiClient := gw.Client()

	postAPI := func(token, path string, body any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, gw.BaseURL+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := apiClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// 1. Verify two unnamed-namespace API keys do NOT merge into "default" for the same userId!
	codeC, resC := postAPI(rawTokenC, "/api/v1/tickets", map[string]any{"userId": "user:1", "wakeNow": false})
	codeD, resD := postAPI(rawTokenD, "/api/v1/tickets", map[string]any{"userId": "user:1", "wakeNow": false})
	if codeC != http.StatusOK || codeD != http.StatusOK {
		t.Fatalf("unnamed keys ticket failed: codeC=%d codeD=%d", codeC, codeD)
	}
	if resC["workspaceKey"] != "key_"+keyCView.ID+"/user:1" || resD["workspaceKey"] != "key_"+keyDView.ID+"/user:1" {
		t.Fatalf("unnamed keys workspaceKey mismatch: C=%v D=%v", resC["workspaceKey"], resD["workspaceKey"])
	}

	// 2. Wake ange-panel/user:1 with uiMode="immersive" AND open-box/user:1 with omitted uiMode (defaults to "standard")
	panelDest := buildTestURL("https", "://", "example.com", "/panel-home")
	codeA, tkA := postAPI(panelToken, "/api/v1/tickets", map[string]any{
		"userId":    "user:1",
		"targetUrl": panelDest,
		"uiMode":    "immersive",
		"wakeNow":   true,
	})
	if codeA != http.StatusOK || tkA["workspaceKey"] != "ange-panel/user:1" || tkA["uiMode"] != "immersive" {
		t.Fatalf("panel ticket unexpected: code=%d data=%+v", codeA, tkA)
	}

	codeB, tkB := postAPI(openBoxToken, "/api/v1/tickets", map[string]any{
		"userId":  "user:1",
		"wakeNow": true,
	})
	if codeB != http.StatusOK || tkB["workspaceKey"] != "open-box/user:1" || tkB["uiMode"] != "standard" {
		t.Fatalf("openbox ticket unexpected: code=%d data=%+v", codeB, tkB)
	}

	// Wait until both workspace containers finish asynchronous wake -> READY
	wsPanelID, _ := store.DeriveWorkspaceIdentity("ange-panel", "user:1")
	wsOpenBoxID, _ := store.DeriveWorkspaceIdentity("open-box", "user:1")
	instA, _ := pool.Get(wsPanelID.WorkspaceKey)
	instB, _ := pool.Get(wsOpenBoxID.WorkspaceKey)
	if err := instA.Manager.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake A: %v", err)
	}
	if err := instB.Manager.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake B: %v", err)
	}

	// 3. Redeem /launch for both users in separate browser jars and verify uiMode redirect routing!
	redeemTicket := func(jar *cookiejar.Jar, launchPath string) *http.Response {
		t.Helper()
		cli := &http.Client{
			Transport: gw.Transport(),
			Jar:       jar,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		resp, err := cli.Get(gw.BaseURL + launchPath)
		if err != nil {
			t.Fatalf("GET %s: %v", launchPath, err)
		}
		_ = resp.Body.Close()
		return resp
	}

	jarA, _ := cookiejar.New(nil)
	respLaunchA := redeemTicket(jarA, tkA["launchPath"].(string))
	if respLaunchA.StatusCode != http.StatusFound || respLaunchA.Header.Get("Location") != "/@"+panelDest {
		t.Fatalf("immersive /launch expected 302 -> /@%s, got %d -> %q", panelDest, respLaunchA.StatusCode, respLaunchA.Header.Get("Location"))
	}

	jarB, _ := cookiejar.New(nil)
	respLaunchB := redeemTicket(jarB, tkB["launchPath"].(string))
	if respLaunchB.StatusCode != http.StatusFound || respLaunchB.Header.Get("Location") != "/" {
		t.Fatalf("standard /launch expected 302 -> /, got %d -> %q", respLaunchB.StatusCode, respLaunchB.Header.Get("Location"))
	}

	// Verify proxy routing hits each user's isolated container!
	clientA := &http.Client{Transport: gw.Transport(), Jar: jarA}
	clientB := &http.Client{Transport: gw.Transport(), Jar: jarB}

	rA, _ := clientA.Get(gw.BaseURL + "/")
	bA, _ := io.ReadAll(rA.Body)
	_ = rA.Body.Close()
	if string(bA) != "DESKTOP:"+wsPanelID.ContainerName {
		t.Fatalf("user A routed to wrong container: got %q, want DESKTOP:%s", string(bA), wsPanelID.ContainerName)
	}

	rB, _ := clientB.Get(gw.BaseURL + "/")
	bB, _ := io.ReadAll(rB.Body)
	_ = rB.Body.Close()
	if string(bB) != "DESKTOP:"+wsOpenBoxID.ContainerName {
		t.Fatalf("user B routed to wrong container: got %q, want DESKTOP:%s", string(bB), wsOpenBoxID.ContainerName)
	}

	// 4. Open live WebSocket streams for both ange-panel/user:1 and open-box/user:1
	openWS := func(jar *cookiejar.Jar) (net.Conn, *bufio.Reader, string) {
		t.Helper()
		var cookieVal string
		for _, c := range jar.Cookies(mustURL(gw.BaseURL)) {
			if c.Name == auth.CookieName {
				cookieVal = c.Value
			}
		}
		conn, err := gw.Listener.Dial()
		if err != nil {
			t.Fatalf("Dial WS: %v", err)
		}
		_, _ = fmt.Fprintf(conn,
			"GET /websockets HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nCookie: %s=%s\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n",
			gw.HostPort, auth.CookieName, cookieVal,
		)
		br := bufio.NewReader(conn)
		up, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
		if err != nil || up.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("WS upgrade failed: resp=%v err=%v", up, err)
		}
		return conn, br, cookieVal
	}

	wsConnA, wsBRA, rawCookieA := openWS(jarA)
	defer wsConnA.Close()
	wsConnB, wsBRB, _ := openWS(jarB)
	defer wsConnB.Close()

	_, _ = io.WriteString(wsConnA, "pingA\n")
	lineA, err := wsBRA.ReadString('\n')
	if err != nil || strings.TrimSpace(lineA) != wsPanelID.ContainerName+":pingA" {
		t.Fatalf("wsA echo = %q err=%v", lineA, err)
	}

	// An additional issuer for the same user must be independently revocable.
	shared, token, err := st.CreateAPIKey(store.CreateKeyInput{Name: "shared", Namespace: "ange-panel"}, "")
	if err != nil {
		t.Fatal(err)
	}
	issue := func() string {
		t.Helper()
		code, ticket := postAPI(token, "/api/v1/tickets", map[string]any{"userId": "user:1", "uiMode": "immersive", "wakeNow": false})
		if code != http.StatusOK {
			t.Fatalf("shared ticket: %d", code)
		}
		return ticket["launchPath"].(string)
	}
	sharedJar, _ := cookiejar.New(nil)
	redeemTicket(sharedJar, issue())
	conn, reader, _ := openWS(sharedJar)
	defer conn.Close()
	pending := issue()
	if err := st.DeleteAPIKey(shared.ID, ""); err != nil {
		t.Fatal(err)
	}
	srv.closeInvalidStreams()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
		t.Fatalf("revoked stream not closed: %v", err)
	}
	if loc := redeemTicket(sharedJar, pending).Header.Get("Location"); loc != "/error?code=ticket_invalid" {
		t.Fatalf("revoked ticket redirect: %s", loc)
	}
	if loc := redeemTicket(sharedJar, "/").Header.Get("Location"); !strings.Contains(loc, "session_required") {
		t.Fatalf("revoked cookie redirect: %s", loc)
	}

	// 5. Capacity reached protection: both 2/2 active slots now have activeWs == 1!
	// Waking a 3rd workspace (ange-panel/user:2) must return HTTP 429 capacity_reached!
	codeCap, capBody := postAPI(panelToken, "/api/v1/tickets", map[string]any{
		"userId":  "user:2",
		"wakeNow": true,
	})
	if codeCap != http.StatusTooManyRequests || capBody["error"] != "capacity_reached" {
		t.Fatalf("expected 429 capacity_reached when 2/2 slots have active WS, got %d %+v", codeCap, capBody)
	}

	// 6. Cross-application anti-IDOR check on POST /api/v1/sessions/revoke:
	// Open-Box revoking "user:1" must ONLY revoke open-box/user:1 and NEVER touch ange-panel/user:1!
	codeRevB, revBodyB := postAPI(openBoxToken, "/api/v1/sessions/revoke", map[string]any{
		"userId": "user:1",
	})
	if codeRevB != http.StatusOK || revBodyB["workspaceKey"] != "open-box/user:1" || int(revBodyB["closedWs"].(float64)) != 1 {
		t.Fatalf("open-box revoke unexpected: code=%d body=%+v", codeRevB, revBodyB)
	}

	// open-box/user:1 WS must be severed, while ange-panel/user:1 WS & HTTP stay 100% alive!
	_ = wsConnB.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := wsBRB.ReadByte(); err == nil {
		t.Fatal("expected open-box/user:1 WS to be severed after revoke")
	}

	_, _ = io.WriteString(wsConnA, "stillAlive\n")
	lineA2, err := wsBRA.ReadString('\n')
	if err != nil || strings.TrimSpace(lineA2) != wsPanelID.ContainerName+":stillAlive" {
		t.Fatalf("ange-panel/user:1 WS must NOT be affected by open-box revoke: got %q err=%v", lineA2, err)
	}

	// 7. Now AnGe-Panel revokes its own "user:1" on logout!
	codeRevA, revBodyA := postAPI(panelToken, "/api/v1/sessions/revoke", map[string]any{
		"userId": "user:1",
	})
	if codeRevA != http.StatusOK || revBodyA["workspaceKey"] != "ange-panel/user:1" || int(revBodyA["closedWs"].(float64)) != 1 {
		t.Fatalf("ange-panel revoke unexpected: code=%d body=%+v", codeRevA, revBodyA)
	}

	// (a) Active WS for ange-panel/user:1 must be severed immediately
	_ = wsConnA.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := wsBRA.ReadByte(); err == nil {
		t.Fatal("expected ange-panel/user:1 WS to be severed immediately on revoke")
	}

	// (b) Old cookie must be immediately rejected and cleared (Max-Age=0)
	staleReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/", nil)
	staleReq.AddCookie(&http.Cookie{Name: auth.CookieName, Value: rawCookieA})
	noRedirPlain := &http.Client{
		Transport: gw.Transport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	staleResp, err := noRedirPlain.Do(staleReq)
	if err != nil {
		t.Fatalf("stale GET /: %v", err)
	}
	_ = staleResp.Body.Close()
	if staleResp.StatusCode != http.StatusFound || !strings.Contains(staleResp.Header.Get("Location"), "/error?code=session_required") {
		t.Fatalf("expected revoked cookie to redirect to /error?code=session_required, got %d -> %q", staleResp.StatusCode, staleResp.Header.Get("Location"))
	}
	if !strings.Contains(strings.Join(staleResp.Header.Values("Set-Cookie"), "; "), "Max-Age=0") {
		t.Fatalf("expected revoked cookie response to clear stale cookie with Max-Age=0, got %v", staleResp.Header.Values("Set-Cookie"))
	}

	// (c) Persistent WorkspaceRecord & container metadata must remain intact, and session.revoke must be audited!
	recA, exists := st.GetWorkspace("ange-panel/user:1")
	if !exists || recA.ContainerName != wsPanelID.ContainerName || recA.RevokedBefore <= 0 {
		t.Fatalf("expected WorkspaceRecord to be preserved with RevokedBefore>0, got exists=%v rec=%+v", exists, recA)
	}
	audits := st.ListAudit(store.AuditCategoryAuth, 10)
	foundRevokeAudit := false
	for _, a := range audits {
		if a.Action == "session.revoke" && strings.Contains(a.Detail, "ange-panel/user:1") {
			foundRevokeAudit = true
			break
		}
	}
	if !foundRevokeAudit {
		t.Fatalf("expected session.revoke audit log entry, got %+v", audits)
	}

	// 8. Same browser switching accounts: redeeming a new ticket for ange-panel/user:2 in jarA overwrites cookie seamlessly!
	// (Now that WS streams closed, idle LRU eviction will evict one idle container and wake user:2!)
	codeU2, tkU2 := postAPI(panelToken, "/api/v1/tickets", map[string]any{
		"userId":  "user:2",
		"uiMode":  "standard",
		"wakeNow": true,
	})
	if codeU2 != http.StatusOK {
		t.Fatalf("expected user:2 ticket to succeed via LRU idle eviction after WS disconnect, got %d %+v", codeU2, tkU2)
	}
	wsPanelU2, _ := store.DeriveWorkspaceIdentity("ange-panel", "user:2")
	instU2, _ := pool.Get(wsPanelU2.WorkspaceKey)
	if err := instU2.Manager.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake user:2: %v", err)
	}
	_ = redeemTicket(jarA, tkU2["launchPath"].(string))
	rU2, _ := clientA.Get(gw.BaseURL + "/")
	bU2, _ := io.ReadAll(rU2.Body)
	_ = rU2.Body.Close()
	if string(bU2) != "DESKTOP:"+wsPanelU2.ContainerName {
		t.Fatalf("expected cookie overwrite on /launch to route jarA to user:2 container %s, got %q", wsPanelU2.ContainerName, string(bU2))
	}
}
