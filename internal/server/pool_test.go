package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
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
	"ange-chrome/internal/web"
)

type memPoolDocker struct {
	failRemove      bool
	afterRemove     func()
	mu              sync.Mutex
	hostData        string
	gatewayNetworks map[string]dockerctl.ContainerNetwork
	containers      map[string]*memContainer
	createCount     int
}

type memContainer struct {
	spec    dockerctl.CreateContainerSpec
	running bool
}

func newMemPoolDocker(hostData string) *memPoolDocker {
	return &memPoolDocker{
		hostData:   hostData,
		containers: make(map[string]*memContainer),
	}
}

func (m *memPoolDocker) Ping(ctx context.Context) error { return nil }

func (m *memPoolDocker) InspectContainer(ctx context.Context, name string) (dockerctl.ContainerState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if name == "ange-chrome-gateway" {
		var nets map[string]dockerctl.ContainerNetwork
		if len(m.gatewayNetworks) > 0 {
			nets = make(map[string]dockerctl.ContainerNetwork, len(m.gatewayNetworks))
			for k, v := range m.gatewayNetworks {
				nets[k] = v
			}
		}
		return dockerctl.ContainerState{
			ID:      "gw",
			Name:    "ange-chrome-gateway",
			Running: true,
			Status:  "running",
			Mounts: []dockerctl.MountPoint{
				{Type: "bind", Source: filepath.Join(m.hostData, "gateway"), Destination: "/data", RW: true},
			},
			Networks: nets,
		}, nil
	}
	c, ok := m.containers[name]
	if !ok {
		return dockerctl.ContainerState{}, fmt.Errorf("%w: %s", dockerctl.ErrContainerNotFound, name)
	}
	st := "exited"
	if c.running {
		st = "running"
	}
	lbls := make(map[string]string, len(c.spec.Labels))
	for k, v := range c.spec.Labels {
		lbls[k] = v
	}
	return dockerctl.ContainerState{
		ID:        "cid_" + name,
		Name:      name,
		Running:   c.running,
		Status:    st,
		StartedAt: time.Now(),
		Labels:    lbls,
		Env:       append([]string(nil), c.spec.Env...),
	}, nil
}

func (m *memPoolDocker) ListManagedContainers(ctx context.Context) ([]dockerctl.ManagedContainer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]dockerctl.ManagedContainer, 0, len(m.containers))
	for name, c := range m.containers {
		lbls := make(map[string]string, len(c.spec.Labels))
		for k, v := range c.spec.Labels {
			lbls[k] = v
		}
		st := "exited"
		if c.running {
			st = "running"
		}
		out = append(out, dockerctl.ManagedContainer{
			ID:     "cid_" + name,
			Name:   name,
			State:  st,
			Status: st,
			Labels: lbls,
		})
	}
	return out, nil
}

func (m *memPoolDocker) CreateContainer(ctx context.Context, spec dockerctl.CreateContainerSpec) (string, error) {
	if err := dockerctl.ValidateManagedContainerName(spec.Name); err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createCount++
	cp := spec
	cp.Env = append([]string(nil), spec.Env...)
	cp.Binds = append([]string(nil), spec.Binds...)
	cp.Labels = make(map[string]string, len(spec.Labels)+1)
	for k, v := range spec.Labels {
		cp.Labels[k] = v
	}
	cp.Labels[dockerctl.LabelManaged] = "true"
	m.containers[spec.Name] = &memContainer{spec: cp}
	return "cid_" + spec.Name, nil
}

func (m *memPoolDocker) createCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.createCount
}

func (m *memPoolDocker) RemoveContainer(ctx context.Context, name string, force bool) error {
	if err := dockerctl.ValidateManagedContainerName(name); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failRemove {
		return fmt.Errorf("mock removal failure")
	}
	delete(m.containers, name)
	if m.afterRemove != nil {
		m.afterRemove()
	}
	return nil
}

func (m *memPoolDocker) StartContainer(ctx context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.containers[name]
	if !ok {
		return fmt.Errorf("%w: %s", dockerctl.ErrContainerNotFound, name)
	}
	c.running = true
	return nil
}

func (m *memPoolDocker) StopContainer(ctx context.Context, name string, timeoutSec int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.containers[name]; ok {
		c.running = false
	}
	return nil
}

func (m *memPoolDocker) hasContainer(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.containers[name]
	return ok
}

func (m *memPoolDocker) containerSpec(name string) (dockerctl.CreateContainerSpec, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.containers[name]
	if !ok {
		return dockerctl.CreateContainerSpec{}, false
	}
	return c.spec, true
}

type poolTestDriver struct {
	docker        *memPoolDocker
	containerName string
	upstreamAddr  string
	cdpAddr       string
}

func (d *poolTestDriver) Name() string                         { return "selkies" }
func (d *poolTestDriver) UpstreamScheme() string               { return "http" }
func (d *poolTestDriver) UpstreamAddr() string                 { return d.upstreamAddr }
func (d *poolTestDriver) CDPAddr() string                      { return d.cdpAddr }
func (d *poolTestDriver) InjectUpstreamAuth(req *http.Request) {}
func (d *poolTestDriver) IsActiveStreamPath(r *http.Request) bool {
	return true
}
func (d *poolTestDriver) HealthCheck(ctx context.Context) error {
	st, err := d.docker.InspectContainer(ctx, d.containerName)
	if err != nil || !st.Running {
		return fmt.Errorf("not running")
	}
	return nil
}
func (d *poolTestDriver) CDPReady(ctx context.Context) error { return d.HealthCheck(ctx) }

func TestMultiWorkspaceTicketsRevokeIsolationAdminWorkspacesAndBrandRegression(t *testing.T) {
	hostDataRoot := t.TempDir()
	gwDataDir := filepath.Join(hostDataRoot, "gateway")
	if err := os.MkdirAll(gwDataDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Per-container upstream stream servers identify which exact container target received the proxied dial!
	var upMu sync.Mutex
	upstreams := make(map[string]*testpipe.Server)
	t.Cleanup(func() {
		upMu.Lock()
		defer upMu.Unlock()
		for _, s := range upstreams {
			s.Close()
		}
	})
	dialContainerUpstream := func(ctx context.Context, network, addr string) (net.Conn, error) {
		upMu.Lock()
		srv, ok := upstreams[addr]
		if !ok {
			targetAddr := addr
			srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = fmt.Fprintf(w, "UPSTREAM_CONTAINER=%s PATH=%s", targetAddr, r.URL.Path)
			}))
			upstreams[addr] = srv
		}
		upMu.Unlock()
		return srv.Listener.DialContext(ctx, network, srv.HostPort)
	}

	cfg := &config.Config{
		Listen:              ":0",
		DataDir:             gwDataDir,
		HostDataDir:         hostDataRoot,
		GatewayContainer:    "ange-chrome-gateway",
		Driver:              config.DriverSelkies,
		PoolEnabled:         true,
		PoolNetwork:         "ange-chrome-net",
		MaxActiveBrowsers:   3,
		DefaultUIMode:       config.UIModeStandard,
		CDPProxyPort:        9223,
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
		BrowserTemplate:     config.DefaultBrowserTemplateConfig(),
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	memDocker := newMemPoolDocker(hostDataRoot)

	var cdpMu sync.Mutex
	cdpByContainer := make(map[string]*fakeTabController)
	getCDP := func(cname string) *fakeTabController {
		cdpMu.Lock()
		defer cdpMu.Unlock()
		ctrl, ok := cdpByContainer[cname]
		if !ok {
			ctrl = &fakeTabController{
				tabs: []cdp.TabInfo{{ID: "blank_0", URL: "about:blank", Title: "about:blank"}},
			}
			cdpByContainer[cname] = ctrl
		}
		return ctrl
	}

	pool, err := lifecycle.NewPoolManager(lifecycle.PoolOptions{
		Config:        cfg,
		Docker:        memDocker,
		Store:         st,
		ProbeInterval: 5 * time.Millisecond,
		IdleCheckTick: time.Hour,
		Dial:          dialContainerUpstream,
		NewDriver: func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
			return &poolTestDriver{
				docker:        memDocker,
				containerName: containerName,
				upstreamAddr:  upstreamAddr,
				cdpAddr:       cdpAddr,
			}, nil
		},
		NewCDP: func(containerName, cdpAddr string, allowPrivate bool) cdp.Inspector {
			return getCDP(containerName)
		},
	})
	if err != nil {
		t.Fatalf("NewPoolManager: %v", err)
	}
	defer pool.Close()

	srv, err := New(Dependencies{
		ProxyBridgeListenFn: newServerPipeNet().listen,
		Config:              cfg,
		Pool:                pool,
		Store:               st,
	})
	if err != nil {
		t.Fatalf("server.New(Pool): %v", err)
	}

	defer srv.Close()
	gw := testpipe.NewServer(srv)
	defer gw.Close()
	rawClient := gw.Client()
	noRedir := &http.Client{
		Transport: gw.Transport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	doJSON := func(method, path string, cookie *http.Cookie, headers map[string]string, payload any) (*http.Response, []byte) {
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

	csrf := map[string]string{AdminCSRFHeader: "1"}

	// 1. Setup Admin password & verify /brand/logo.svg regression
	setupResp, _ := doJSON(http.MethodPost, "/admin/api/setup", nil, csrf, map[string]string{
		"password": "Pool-Admin-Password-2026!",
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
		t.Fatal("missing adminCookie")
	}

	logoResp, logoBytes := doJSON(http.MethodGet, web.BrandLogoPath, nil, nil, nil)
	if logoResp.StatusCode != http.StatusOK || logoResp.Header.Get("Content-Type") != "image/svg+xml" || !bytes.Equal(logoBytes, web.BrandLogoSVG()) {
		t.Fatalf("GET %s regression failed: status=%d", web.BrandLogoPath, logoResp.StatusCode)
	}

	// 2. Create Key A (namespace="ange-panel") and Key B (empty namespace -> PATCH to "open-box"; verify "standalone" rejected)
	resKeyA, bytesKeyA := doJSON(http.MethodPost, "/admin/api/keys", adminCookie, csrf, map[string]any{
		"name":      "AnGe-Panel Key",
		"namespace": "ange-panel",
		"scopes":    store.AllScopes,
	})
	if resKeyA.StatusCode != http.StatusCreated {
		t.Fatalf("create Key A failed: %d %s", resKeyA.StatusCode, bytesKeyA)
	}
	var keyAData struct {
		Item store.APIKeyView `json:"item"`
		Key  string           `json:"key"`
	}
	_ = json.Unmarshal(bytesKeyA, &keyAData)
	if keyAData.Item.Namespace != "ange-panel" || keyAData.Item.EffectiveNamespace != "ange-panel" {
		t.Fatalf("unexpected Key A namespace: %+v", keyAData.Item)
	}

	resKeyB, bytesKeyB := doJSON(http.MethodPost, "/admin/api/keys", adminCookie, csrf, map[string]any{
		"name":   "Open-Box Key",
		"scopes": store.AllScopes,
	})
	if resKeyB.StatusCode != http.StatusCreated {
		t.Fatalf("create Key B failed: %d %s", resKeyB.StatusCode, bytesKeyB)
	}
	var keyBData struct {
		Item store.APIKeyView `json:"item"`
		Key  string           `json:"key"`
	}
	_ = json.Unmarshal(bytesKeyB, &keyBData)
	if keyBData.Item.Namespace != "" || keyBData.Item.EffectiveNamespace != "key_"+keyBData.Item.ID {
		t.Fatalf("expected empty namespace to isolate per key ID, got %+v", keyBData.Item)
	}

	// Reject PATCH namespace="standalone"
	badPatchResp, _ := doJSON(http.MethodPatch, "/admin/api/keys/"+keyBData.Item.ID, adminCookie, csrf, map[string]any{
		"namespace": "standalone",
	})
	if badPatchResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when PATCHing namespace=standalone, got %d", badPatchResp.StatusCode)
	}

	// PATCH Key B namespace -> "open-box"
	okPatchResp, okPatchBytes := doJSON(http.MethodPatch, "/admin/api/keys/"+keyBData.Item.ID, adminCookie, csrf, map[string]any{
		"name":      "Open-Box Prod",
		"namespace": "open-box",
	})
	if okPatchResp.StatusCode != http.StatusOK || !strings.Contains(string(okPatchBytes), `"namespace":"open-box"`) {
		t.Fatalf("PATCH Key B namespace failed: %d %s", okPatchResp.StatusCode, okPatchBytes)
	}

	// Verify /api/v1/whoami & /api/v1/health preserve SSOT brand metadata and report namespace
	whoamiResp, whoamiBytes := doJSON(http.MethodGet, "/api/v1/whoami", nil, map[string]string{
		"Authorization": "Bearer " + keyAData.Key,
	}, nil)
	if whoamiResp.StatusCode != http.StatusOK ||
		!strings.Contains(string(whoamiBytes), `"brandName":"AnGe-Chrome"`) ||
		!strings.Contains(string(whoamiBytes), `"namespace":"ange-panel"`) {
		t.Fatalf("unexpected /api/v1/whoami: %d %s", whoamiResp.StatusCode, whoamiBytes)
	}
	healthResp, healthBytes := doJSON(http.MethodGet, "/api/v1/health", nil, map[string]string{
		"Authorization": "Bearer " + keyAData.Key,
	}, nil)
	if healthResp.StatusCode != http.StatusOK || !strings.Contains(string(healthBytes), `"poolEnabled":true`) {
		t.Fatalf("unexpected /api/v1/health: %d %s", healthResp.StatusCode, healthBytes)
	}

	// 3. Issue tickets for the SAME userId "alice" from Key A (standard mode) and Key B (immersive mode)
	wsPanelAlice, _ := store.DeriveWorkspaceIdentity("ange-panel", "alice")
	wsOpenBoxAlice, _ := store.DeriveWorkspaceIdentity("open-box", "alice")

	tkAResp, tkABytes := doJSON(http.MethodPost, "/api/v1/tickets", nil, map[string]string{
		"Authorization": "Bearer " + keyAData.Key,
	}, map[string]any{
		"userId":    "alice",
		"uiMode":    "standard",
		"targetUrl": "https://panel.example.com",
	})
	if tkAResp.StatusCode != http.StatusOK {
		t.Fatalf("ticket A failed: %d %s", tkAResp.StatusCode, tkABytes)
	}
	var tkA struct {
		LaunchPath   string `json:"launchPath"`
		WorkspaceKey string `json:"workspaceKey"`
		UIMode       string `json:"uiMode"`
	}
	_ = json.Unmarshal(tkABytes, &tkA)
	if tkA.WorkspaceKey != "ange-panel/alice" || tkA.UIMode != "standard" {
		t.Fatalf("unexpected ticket A response: %+v", tkA)
	}

	tkBResp, tkBBytes := doJSON(http.MethodPost, "/api/v1/tickets", nil, map[string]string{
		"Authorization": "Bearer " + keyBData.Key,
	}, map[string]any{
		"userId":    "alice",
		"uiMode":    "immersive",
		"targetUrl": "https://box.example.com",
	})
	if tkBResp.StatusCode != http.StatusOK {
		t.Fatalf("ticket B failed: %d %s", tkBResp.StatusCode, tkBBytes)
	}
	var tkB struct {
		LaunchPath   string `json:"launchPath"`
		WorkspaceKey string `json:"workspaceKey"`
		UIMode       string `json:"uiMode"`
	}
	_ = json.Unmarshal(tkBBytes, &tkB)
	if tkB.WorkspaceKey != "open-box/alice" || tkB.UIMode != "immersive" {
		t.Fatalf("unexpected ticket B response: %+v", tkB)
	}

	// Redeem Ticket A (standard) -> redirects to / (or /?req=...), NEVER /@...
	redA, err := noRedir.Get(gw.BaseURL + tkA.LaunchPath)
	if err != nil {
		t.Fatalf("redeem A: %v", err)
	}
	_ = redA.Body.Close()
	locA := redA.Header.Get("Location")
	if redA.StatusCode != http.StatusFound || strings.HasPrefix(locA, "/@") {
		t.Fatalf("standard uiMode /launch must not redirect to /@..., got status=%d loc=%q", redA.StatusCode, locA)
	}
	var cookieA *http.Cookie
	for _, c := range redA.Cookies() {
		if c.Name == auth.CookieName {
			cookieA = c
		}
	}
	if cookieA == nil {
		t.Fatal("missing session cookie A")
	}

	// Redeem Ticket B (immersive) -> redirects to /@https://box.example.com
	redB, err := noRedir.Get(gw.BaseURL + tkB.LaunchPath)
	if err != nil {
		t.Fatalf("redeem B: %v", err)
	}
	_ = redB.Body.Close()
	locB := redB.Header.Get("Location")
	if redB.StatusCode != http.StatusFound || !strings.HasPrefix(locB, "/@https://box.example.com") {
		t.Fatalf("immersive uiMode /launch must redirect to /@https://box.example.com, got status=%d loc=%q", redB.StatusCode, locB)
	}
	var cookieB *http.Cookie
	for _, c := range redB.Cookies() {
		if c.Name == auth.CookieName {
			cookieB = c
		}
	}
	if cookieB == nil {
		t.Fatal("missing session cookie B")
	}

	// Wait until both containers finish waking to StateReady
	instA, _ := pool.Get(wsPanelAlice.WorkspaceKey)
	instB, _ := pool.Get(wsOpenBoxAlice.WorkspaceKey)
	if err := instA.Manager.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake A: %v", err)
	}
	if err := instB.Manager.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake B: %v", err)
	}

	// Regression: when pool mode is active and a namespace has a running user workspace (ange-panel/alice)
	// while ange-panel/shared was never started, /api/v1/whoami, /health, and /status without userId MUST
	// report READY for ange-panel, remain SLEEPING for an explicit unused userId (bob), and remain strictly
	// isolated (SLEEPING) for a separate namespace with no running workspaces (idle-probe).
	idleKeyResp, idleKeyBytes := doJSON(http.MethodPost, "/admin/api/keys", adminCookie, csrf, map[string]any{
		"name":      "Idle Probe",
		"namespace": "idle-probe",
		"scopes":    []string{"browser:read"},
	})
	if idleKeyResp.StatusCode != http.StatusCreated {
		t.Fatalf("create idle-probe key failed: %d %s", idleKeyResp.StatusCode, idleKeyBytes)
	}
	var idleKeyData struct {
		Key string `json:"key"`
	}
	_ = json.Unmarshal(idleKeyBytes, &idleKeyData)
	for _, ep := range []string{"/api/v1/whoami", "/api/v1/health", "/api/v1/status"} {
		rA, bA := doJSON(http.MethodGet, ep, nil, map[string]string{"Authorization": "Bearer " + keyAData.Key}, nil)
		if rA.StatusCode != http.StatusOK || !strings.Contains(string(bA), `"state":"READY"`) {
			t.Fatalf("expected %s for active ange-panel namespace to report READY, got %d %s", ep, rA.StatusCode, bA)
		}
		rIdle, bIdle := doJSON(http.MethodGet, ep, nil, map[string]string{"Authorization": "Bearer " + idleKeyData.Key}, nil)
		if rIdle.StatusCode != http.StatusOK || !strings.Contains(string(bIdle), `"state":"SLEEPING"`) {
			t.Fatalf("expected %s for idle-probe namespace to stay SLEEPING, got %d %s", ep, rIdle.StatusCode, bIdle)
		}
	}
	bobResp, bobBytes := doJSON(http.MethodGet, "/api/v1/status?userId=bob", nil, map[string]string{"Authorization": "Bearer " + keyAData.Key}, nil)
	if bobResp.StatusCode != http.StatusOK || !strings.Contains(string(bobBytes), `"state":"SLEEPING"`) {
		t.Fatalf("expected explicit idle userId=bob status to stay SLEEPING, got %d %s", bobResp.StatusCode, bobBytes)
	}

	// 4. Verify strict upstream proxy routing & shell tabRegistry isolation between cookieA and cookieB!
	streamAResp, streamABytes := doJSON(http.MethodGet, "/_s/", cookieA, nil, nil)
	if streamAResp.StatusCode != http.StatusOK || !strings.Contains(string(streamABytes), wsPanelAlice.ContainerName+":3000") {
		t.Fatalf("cookieA routed to wrong container: status=%d body=%s", streamAResp.StatusCode, streamABytes)
	}
	streamBResp, streamBBytes := doJSON(http.MethodGet, "/_s/", cookieB, nil, nil)
	if streamBResp.StatusCode != http.StatusOK || !strings.Contains(string(streamBBytes), wsOpenBoxAlice.ContainerName+":3000") {
		t.Fatalf("cookieB routed to wrong container: status=%d body=%s", streamBResp.StatusCode, streamBBytes)
	}

	// Open a tab in immersive Workspace B -> enforces fullscreen on B's CDP, while A's CDP remains untouched
	openTabBResp, openTabBBytes := doJSON(http.MethodPost, "/shell/api/tabs/open", cookieB, map[string]string{
		ShellCSRFHeader: "1",
	}, map[string]string{"url": "https://box.example.com"})
	if openTabBResp.StatusCode != http.StatusOK {
		t.Fatalf("tab open B failed: %d %s", openTabBResp.StatusCode, openTabBBytes)
	}
	if !strings.Contains(string(openTabBBytes), `"chromeTopBarPx":87`) {
		t.Fatalf("expected openTabB (default app immersiveMethod fallback without launcher) response to carry measured chromeTopBarPx=87, got %s", openTabBBytes)
	}
	cdpA := getCDP(wsPanelAlice.ContainerName)
	cdpB := getCDP(wsOpenBoxAlice.ContainerName)
	cdpB.mu.Lock()
	bFullscreenCount := len(cdpB.fullscreenCalls)
	bHealCount := len(cdpB.nonFullscreenHealCalls)
	cdpB.mu.Unlock()
	if bFullscreenCount != 0 || bHealCount != 1 {
		t.Fatalf("expected immersive workspace B (default app method) to call 0 EnsureWindowFullscreen (got %d) and 1 EnsureNonFullscreenMaximized (got %d)", bFullscreenCount, bHealCount)
	}
	// If cookieA calls /shell/api/tabs/open in standard workspace A, it only operates on cdpA and NEVER forces fullscreen!
	openTabAResp, _ := doJSON(http.MethodPost, "/shell/api/tabs/open", cookieA, map[string]string{
		ShellCSRFHeader: "1",
	}, map[string]string{"url": "https://panel.example.com"})
	if openTabAResp.StatusCode != http.StatusOK {
		t.Fatalf("tab open A failed: %d", openTabAResp.StatusCode)
	}
	time.Sleep(25 * time.Millisecond)
	cdpA.mu.Lock()
	aFullscreenCount := len(cdpA.fullscreenCalls)
	aHealCount := len(cdpA.nonFullscreenHealCalls)
	cdpA.mu.Unlock()
	if aFullscreenCount != 0 || aHealCount != 0 {
		t.Fatalf("standard workspace A must NEVER call EnsureWindowFullscreen (%d) or EnsureNonFullscreenMaximized (%d)", aFullscreenCount, aHealCount)
	}

	// 5. Cross-app POST /api/v1/sessions/revoke security & immediate cookie invalidation:
	// Key A revoking userId="alice" MUST immediately invalidate cookieA (ange-panel/alice),
	// while cookieB (open-box/alice) MUST remain 100% valid!
	missingUIDRevoke, _ := doJSON(http.MethodPost, "/api/v1/sessions/revoke", nil, map[string]string{
		"Authorization": "Bearer " + keyAData.Key,
	}, map[string]any{})
	if missingUIDRevoke.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when userId missing on /api/v1/sessions/revoke, got %d", missingUIDRevoke.StatusCode)
	}

	revAResp, revABytes := doJSON(http.MethodPost, "/api/v1/sessions/revoke", nil, map[string]string{
		"Authorization": "Bearer " + keyAData.Key,
	}, map[string]string{"userId": "alice"})
	if revAResp.StatusCode != http.StatusOK || !strings.Contains(string(revABytes), `"workspaceKey":"ange-panel/alice"`) {
		t.Fatalf("POST /api/v1/sessions/revoke failed: %d %s", revAResp.StatusCode, revABytes)
	}

	// cookieA must now be rejected immediately (401 on API/XHR or redirect on browser nav, clearing cookie)!
	postRevokeAReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/_s/", nil)
	postRevokeAReq.AddCookie(cookieA)
	postRevokeAResp, err := noRedir.Do(postRevokeAReq)
	if err != nil {
		t.Fatalf("postRevokeA request: %v", err)
	}
	_ = postRevokeAResp.Body.Close()
	if postRevokeAResp.StatusCode == http.StatusOK {
		t.Fatal("revoked cookieA must NOT succeed with 200 OK!")
	}
	var clearedCookieA bool
	for _, c := range postRevokeAResp.Cookies() {
		if c.Name == auth.CookieName && (c.Value == "" || c.MaxAge < 0) {
			clearedCookieA = true
		}
	}
	if !clearedCookieA {
		t.Fatalf("expected revoked cookieA response to clear %s cookie, got cookies=%+v", auth.CookieName, postRevokeAResp.Cookies())
	}

	// Meanwhile, cookieB (open-box/alice) MUST still work!
	stillValidBResp, stillValidBBytes := doJSON(http.MethodGet, "/_s/", cookieB, nil, nil)
	if stillValidBResp.StatusCode != http.StatusOK || !strings.Contains(string(stillValidBBytes), wsOpenBoxAlice.ContainerName+":3000") {
		t.Fatalf("Key A revoking alice must NOT affect Key B's open-box/alice session! got status=%d body=%s", stillValidBResp.StatusCode, stillValidBBytes)
	}

	// 6. Admin Console Endpoints: GET /admin/api/overview, /admin/api/workspaces/{slug}/{sleep,wake,revoke,container}, and PUT /admin/api/settings
	ovResp, ovBytes := doJSON(http.MethodGet, "/admin/api/overview", adminCookie, nil, nil)
	if ovResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/api/overview status=%d body=%s", ovResp.StatusCode, ovBytes)
	}
	var ovPayload struct {
		PoolEnabled       bool             `json:"poolEnabled"`
		MaxActiveBrowsers int              `json:"maxActiveBrowsers"`
		ActiveCount       int              `json:"activeCount"`
		DefaultUIMode     string           `json:"defaultUiMode"`
		Workspaces        []map[string]any `json:"workspaces"`
	}
	if err := json.Unmarshal(ovBytes, &ovPayload); err != nil {
		t.Fatalf("unmarshal overview: %v", err)
	}
	if !ovPayload.PoolEnabled || ovPayload.MaxActiveBrowsers != 3 || ovPayload.ActiveCount != 2 || len(ovPayload.Workspaces) < 2 {
		t.Fatalf("unexpected overview summary: %+v", ovPayload)
	}
	for _, item := range ovPayload.Workspaces {
		for _, reqField := range []string{"workspaceKey", "namespace", "userId", "slug", "containerName", "uiMode", "state", "activeWs", "lastActiveAt"} {
			if _, exists := item[reqField]; !exists {
				t.Fatalf("workspace item missing required field %q: %+v", reqField, item)
			}
		}
	}

	// Create a sentinel marker file in Open-Box Alice's persistent host Chrome config dir to prove revoke & container delete preserve user data!
	aliceConfigDir := store.HostConfigDir(hostDataRoot, wsOpenBoxAlice)
	if err := os.MkdirAll(aliceConfigDir, 0o700); err != nil {
		t.Fatalf("MkdirAll aliceConfigDir: %v", err)
	}
	markerFile := filepath.Join(aliceConfigDir, "Cookies.sqlite")
	if err := os.WriteFile(markerFile, []byte("persistent-user-cookies"), 0o600); err != nil {
		t.Fatalf("WriteFile marker: %v", err)
	}

	// POST /admin/api/workspaces/{slug}/sleep
	slpResp, slpBytes := doJSON(http.MethodPost, "/admin/api/workspaces/"+wsOpenBoxAlice.Slug+"/sleep", adminCookie, csrf, map[string]any{})
	if slpResp.StatusCode != http.StatusOK || instB.Manager.State() != lifecycle.StateSleeping {
		t.Fatalf("workspace sleep failed: %d %s (state=%s)", slpResp.StatusCode, slpBytes, instB.Manager.State())
	}

	// POST /admin/api/workspaces/{slug}/wake
	wkResp, wkBytes := doJSON(http.MethodPost, "/admin/api/workspaces/"+wsOpenBoxAlice.Slug+"/wake", adminCookie, csrf, map[string]any{})
	if wkResp.StatusCode != http.StatusOK {
		t.Fatalf("workspace wake failed: %d %s", wkResp.StatusCode, wkBytes)
	}
	if err := instB.Manager.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake after admin wake: %v", err)
	}

	pending, err := srv.tickets.IssueTicket(auth.TicketOptions{
		WorkspaceKey: wsOpenBoxAlice.WorkspaceKey, Namespace: wsOpenBoxAlice.Namespace, UserID: wsOpenBoxAlice.UserID,
	})
	if err != nil {
		t.Fatal(err)
	}
	// POST /admin/api/workspaces/{slug}/revoke -> invalidates cookieB while preserving markerFile
	admRevResp, admRevBytes := doJSON(http.MethodPost, "/admin/api/workspaces/"+wsOpenBoxAlice.Slug+"/revoke", adminCookie, csrf, map[string]any{})
	if admRevResp.StatusCode != http.StatusOK {
		t.Fatalf("admin workspace revoke failed: %d %s", admRevResp.StatusCode, admRevBytes)
	}
	postRevokeBReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/_s/", nil)
	postRevokeBReq.AddCookie(cookieB)
	postRevokeBResp, _ := noRedir.Do(postRevokeBReq)
	_ = postRevokeBResp.Body.Close()
	if postRevokeBResp.StatusCode == http.StatusOK {
		t.Fatal("cookieB must be invalidated after POST /admin/api/workspaces/{slug}/revoke")
	}

	redeem, err := noRedir.Get(gw.BaseURL + "/launch?ticket=" + pending.Token)
	if err != nil {
		t.Fatal(err)
	}
	_ = redeem.Body.Close()
	if redeem.Header.Get("Location") != "/error?code=ticket_invalid" || len(redeem.Cookies()) != 0 {
		t.Error("revoked ticket was exchanged for a new session")
	}

	// DELETE /admin/api/workspaces/{slug}/container -> removes container while preserving markerFile!
	delContResp, delContBytes := doJSON(http.MethodDelete, "/admin/api/workspaces/"+wsOpenBoxAlice.Slug+"/container", adminCookie, csrf, nil)
	if delContResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE workspace container failed: %d %s", delContResp.StatusCode, delContBytes)
	}
	if memDocker.hasContainer(wsOpenBoxAlice.ContainerName) {
		t.Fatalf("expected container %s removed from docker", wsOpenBoxAlice.ContainerName)
	}
	if gotBytes, err := os.ReadFile(markerFile); err != nil || string(gotBytes) != "persistent-user-cookies" {
		t.Fatalf("user Chrome data directory MUST be preserved after revoke & container delete! err=%v data=%q", err, string(gotBytes))
	}

	// PUT /admin/api/settings hot-updates maxActiveBrowsers & defaultUiMode
	curSet := st.GetSettings()
	curSet.MaxActiveBrowsers = 8
	curSet.DefaultUIMode = store.UIModeImmersive
	putSetResp, putSetBytes := doJSON(http.MethodPut, "/admin/api/settings", adminCookie, csrf, curSet)
	if putSetResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings failed: %d %s", putSetResp.StatusCode, putSetBytes)
	}
	if pool.MaxActiveBrowsers() != 8 || pool.DefaultUIMode() != store.UIModeImmersive {
		t.Fatalf("PoolManager did not hot-reload settings: max=%d mode=%s", pool.MaxActiveBrowsers(), pool.DefaultUIMode())
	}

	// DELETE /admin/api/workspaces/standalone/delete -> rejected with 409 cannot_delete_standalone
	delStdResp, delStdBytes := doJSON(http.MethodDelete, "/admin/api/workspaces/standalone/delete", adminCookie, csrf, nil)
	if delStdResp.StatusCode != http.StatusConflict || !strings.Contains(string(delStdBytes), "cannot_delete_standalone") {
		t.Fatalf("expected 409 cannot_delete_standalone, got %d %s", delStdResp.StatusCode, delStdBytes)
	}

	// DELETE /admin/api/workspaces/{slug}/delete -> stops container, drops instance & removes workspace record
	delWsResp, delWsBytes := doJSON(http.MethodDelete, "/admin/api/workspaces/"+wsOpenBoxAlice.Slug+"/delete", adminCookie, csrf, nil)
	if delWsResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE workspace failed: %d %s", delWsResp.StatusCode, delWsBytes)
	}
	if _, stillExists := st.GetWorkspace(wsOpenBoxAlice.WorkspaceKey); stillExists {
		t.Fatalf("expected workspace %s deleted from store", wsOpenBoxAlice.WorkspaceKey)
	}

	afterDelete, err := noRedir.Do(postRevokeBReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = afterDelete.Body.Close()
	if afterDelete.StatusCode == http.StatusOK {
		t.Error("deleted workspace accepted stale session")
	}
	if _, ok := pool.Get(wsOpenBoxAlice.WorkspaceKey); ok {
		t.Error("deleted workspace instance recreated by stale cookie")
	}
	if _, err := os.Stat(markerFile); err != nil {
		t.Errorf("deleting a record destroyed browser data: %v", err)
	}

	// Last-key cleanup must also work when no browser has been launched.
	one, _, err := st.CreateAPIKey(store.CreateKeyInput{Name: "shared-1", Namespace: "shared"}, "")
	if err != nil {
		t.Fatal(err)
	}
	two, _, err := st.CreateAPIKey(store.CreateKeyInput{Name: "shared-2", Namespace: "shared"}, "")
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	if _, _, err := st.UpdateAppPolicy("shared", store.AppPolicy{SingleTabMode: &enabled}, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := srv.proxyBridge.Bind("shared", &url.URL{Scheme: "http", Host: "example.test:8080"}, time.Minute, false); err != nil {
		t.Fatal(err)
	}
	for i, key := range []store.APIKeyView{one, two} {
		resp, _ := doJSON(http.MethodDelete, "/admin/api/keys/"+key.ID, adminCookie, csrf, nil)
		_, policy := st.GetAppPolicy("shared")
		bound := srv.activeNamespaceLocalProxy("shared") != ""
		if resp.StatusCode != 200 || policy != (i == 0) || bound != (i == 0) {
			t.Fatalf("after key %d: status=%d policy=%v proxy=%v", i, resp.StatusCode, policy, bound)
		}
	}

	// Revoking an API key whose namespace is unshared automatically purges its orphaned workspaces & running containers
	tempKeyView, tempToken, err := st.CreateAPIKey(store.CreateKeyInput{Name: "TempDiag"}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey temp: %v", err)
	}
	wakeTempResp, wakeTempBytes := doJSON(http.MethodPost, "/api/v1/wake", nil, map[string]string{
		"Authorization": "Bearer " + tempToken,
	}, map[string]any{"userId": "openbox-diag"})
	if wakeTempResp.StatusCode != http.StatusOK && wakeTempResp.StatusCode != http.StatusAccepted {
		t.Fatalf("wake temp workspace: %d %s", wakeTempResp.StatusCode, wakeTempBytes)
	}
	tempWsID, _ := store.DeriveWorkspaceIdentity(tempKeyView.EffectiveNamespace, "openbox-diag")
	delKeyResp, delKeyBytes := doJSON(http.MethodDelete, "/admin/api/keys/"+tempKeyView.ID, adminCookie, csrf, nil)
	if delKeyResp.StatusCode != http.StatusOK || !strings.Contains(string(delKeyBytes), `"cleanedWorkspaces":1`) {
		t.Fatalf("expected DELETE key to clean 1 orphan workspace, got %d %s", delKeyResp.StatusCode, delKeyBytes)
	}
	if _, stillExists := st.GetWorkspace(tempWsID.WorkspaceKey); stillExists {
		t.Fatalf("expected orphan workspace %s purged after key revocation", tempWsID.WorkspaceKey)
	}
	if memDocker.hasContainer(tempWsID.ContainerName) {
		t.Fatalf("expected orphan container %s removed after key revocation", tempWsID.ContainerName)
	}

	// A failed Docker cleanup must leave a visible, retryable record, but never restore the key.
	retryKey, _, err := st.CreateAPIKey(store.CreateKeyInput{Name: "retry"}, "")
	if err != nil {
		t.Fatal(err)
	}
	retryID, _ := store.DeriveWorkspaceIdentity(retryKey.EffectiveNamespace, "retry")
	if _, err := pool.EnsureAwake(context.Background(), retryID, store.UIModeStandard, "", ""); err != nil {
		t.Fatal(err)
	}
	memDocker.mu.Lock()
	memDocker.failRemove = true
	memDocker.mu.Unlock()
	resp, body := doJSON(http.MethodDelete, "/admin/api/keys/"+retryKey.ID, adminCookie, csrf, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"failedWorkspaces":1`) || st.ActiveIssuer(retryKey.ID, retryID.Namespace) {
		t.Fatalf("partial failure: %d %s", resp.StatusCode, body)
	}
	if _, ok := pool.Get(retryID.WorkspaceKey); !ok {
		t.Error("failed removal lost pool instance")
	}
	if _, ok := st.GetWorkspace(retryID.WorkspaceKey); !ok {
		t.Error("failed removal lost store record")
	}
	memDocker.mu.Lock()
	memDocker.failRemove = false
	memDocker.mu.Unlock()
	resp, body = doJSON(http.MethodDelete, "/admin/api/workspaces/"+retryID.Slug+"/delete", adminCookie, csrf, nil)
	if resp.StatusCode != 200 || memDocker.hasContainer(retryID.ContainerName) {
		t.Fatalf("retry: %d %s", resp.StatusCode, body)
	}
}

func TestTicketsUserNameVariantsOverviewWorkspaceDisplayAndFrontendESM(t *testing.T) {
	hostDataRoot := t.TempDir()
	gwDataDir := filepath.Join(hostDataRoot, "gateway")
	if err := os.MkdirAll(gwDataDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	up := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	cfg := &config.Config{
		Listen:              ":0",
		DataDir:             gwDataDir,
		HostDataDir:         hostDataRoot,
		GatewayContainer:    "ange-chrome-gateway",
		Driver:              config.DriverSelkies,
		PoolEnabled:         true,
		PoolNetwork:         "ange-chrome-net",
		MaxActiveBrowsers:   4,
		DefaultUIMode:       config.UIModeImmersive,
		CDPProxyPort:        9223,
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     60 * time.Second,
		StopTimeout:         5 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          12 * time.Hour,
		KeepAliveMaxMin:     120,
		AllowPrivateURLs:    true,
		ProbeMaxConcurrency: 2,
		InsecureCookie:      true,
		BrowserTemplate:     config.DefaultBrowserTemplateConfig(),
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	memDocker := newMemPoolDocker(hostDataRoot)
	pool, err := lifecycle.NewPoolManager(lifecycle.PoolOptions{
		Config:        cfg,
		Docker:        memDocker,
		Store:         st,
		ProbeInterval: 5 * time.Millisecond,
		IdleCheckTick: time.Hour,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return up.Listener.DialContext(ctx, network, up.HostPort)
		},
		NewDriver: func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
			return &poolTestDriver{docker: memDocker, containerName: containerName, upstreamAddr: upstreamAddr, cdpAddr: cdpAddr}, nil
		},
		NewCDP: func(containerName, cdpAddr string, allowPrivate bool) cdp.Inspector {
			return &fakeTabController{tabs: []cdp.TabInfo{{ID: "blank_0", URL: "about:blank"}}}
		},
	})
	if err != nil {
		t.Fatalf("NewPoolManager: %v", err)
	}
	defer pool.Close()

	// Ensure standalone/admin workspace exists so overview includes it.
	_, _ = st.EnsureWorkspace(store.StandaloneWorkspace(), store.UIModeImmersive)

	srv, err := New(Dependencies{Config: cfg, Pool: pool, Store: st})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	gw := testpipe.NewServer(srv)
	defer gw.Close()
	client := gw.Client()

	doReq := func(method, path, bearer string, cookie *http.Cookie, csrf string, payload any) (*http.Response, []byte) {
		var bodyReader io.Reader
		if payload != nil {
			raw, _ := json.Marshal(payload)
			bodyReader = bytes.NewReader(raw)
		}
		req, _ := http.NewRequest(method, gw.BaseURL+path, bodyReader)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if csrf != "" {
			req.Header.Set(AdminCSRFHeader, csrf)
		}
		resp, reqErr := client.Do(req)
		if reqErr != nil {
			t.Fatalf("%s %s: %v", method, path, reqErr)
		}
		rawBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, rawBytes
	}

	// Setup admin session.
	setupResp, setupBytes := doReq(http.MethodPost, "/admin/api/setup", "", nil, "1", map[string]string{"password": "StrongAdmin#2026!"})
	if setupResp.StatusCode != http.StatusOK {
		t.Fatalf("setup failed: %d %s", setupResp.StatusCode, setupBytes)
	}
	var adminCookie *http.Cookie
	for _, c := range setupResp.Cookies() {
		if c.Name == auth.AdminCookieName {
			adminCookie = c
		}
	}
	if adminCookie == nil {
		t.Fatal("missing adminCookie")
	}

	createKey := func(name, ns string) (id, secret string) {
		resp, raw := doReq(http.MethodPost, "/admin/api/keys", "", adminCookie, "1", map[string]any{
			"name":      name,
			"namespace": ns,
			"scopes":    []string{store.ScopeBrowserRead, store.ScopeBrowserLaunch, store.ScopeBrowserControl},
		})
		if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
			t.Fatalf("create key %s failed: %d %s", name, resp.StatusCode, raw)
		}
		var doc struct {
			Item store.APIKeyView `json:"item"`
			Key  string           `json:"key"`
		}
		_ = json.Unmarshal(raw, &doc)
		return doc.Item.ID, doc.Key
	}

	panelKeyID, panelSecret := createKey("AnGe-Panel", "")
	_, sharedSecretB := createKey("Key B", "team-shared")
	_, _ = createKey("Key A", "team-shared")

	targetURL := makeTestAddr("https", "panel.local", "/dashboard")
	fals := false

	// 1. POST /api/v1/tickets with userName > userDisplayName > userLabel priority
	tResp1, tBytes1 := doReq(http.MethodPost, "/api/v1/tickets", panelSecret, nil, "", map[string]any{
		"targetUrl":       targetURL,
		"userId":          "user:1",
		"userName":        "Admin",
		"userDisplayName": "IgnoredDisplay",
		"userLabel":       "IgnoredLabel",
		"wakeNow":         &fals,
	})
	if tResp1.StatusCode != http.StatusOK {
		t.Fatalf("ticket user:1 failed: %d %s", tResp1.StatusCode, tBytes1)
	}
	var tDoc1 struct {
		WorkspaceKey string `json:"workspaceKey"`
	}
	_ = json.Unmarshal(tBytes1, &tDoc1)

	// 2. POST /api/v1/tickets without userName -> falls back to userId ("user:2")
	tResp2, _ := doReq(http.MethodPost, "/api/v1/tickets", panelSecret, nil, "", map[string]any{
		"targetUrl": targetURL,
		"userId":    "user:2",
		"wakeNow":   &fals,
	})
	if tResp2.StatusCode != http.StatusOK {
		t.Fatalf("ticket user:2 status=%d", tResp2.StatusCode)
	}

	// 3. Shared namespace ticket using userDisplayName fallback ("Alice")
	tRespShared, _ := doReq(http.MethodPost, "/api/v1/tickets", sharedSecretB, nil, "", map[string]any{
		"targetUrl":       targetURL,
		"userId":          "u_alice",
		"userDisplayName": "Alice",
		"wakeNow":         &fals,
	})
	if tRespShared.StatusCode != http.StatusOK {
		t.Fatalf("ticket shared status=%d", tRespShared.StatusCode)
	}

	// 4. Verify GET /admin/api/overview before deleting AnGe-Panel key
	ovResp, ovBytes := doReq(http.MethodGet, "/admin/api/overview", "", adminCookie, "", nil)
	if ovResp.StatusCode != http.StatusOK {
		t.Fatalf("overview failed: %d %s", ovResp.StatusCode, ovBytes)
	}
	type ovWS struct {
		WorkspaceKey   string   `json:"workspaceKey"`
		Namespace      string   `json:"namespace"`
		UserID         string   `json:"userId"`
		UserName       string   `json:"userName"`
		UserLabel      string   `json:"userLabel"`
		SourceType     string   `json:"sourceType"`
		SourceLabel    string   `json:"sourceLabel"`
		SourceKeyNames []string `json:"sourceKeyNames"`
		Slug           string   `json:"slug"`
	}
	var ovDoc struct {
		Workspaces []ovWS `json:"workspaces"`
	}
	if err := json.Unmarshal(ovBytes, &ovDoc); err != nil {
		t.Fatalf("unmarshal overview: %v", err)
	}
	byKey := make(map[string]ovWS, len(ovDoc.Workspaces))
	for _, item := range ovDoc.Workspaces {
		byKey[item.WorkspaceKey] = item
	}

	wsStandalone := byKey[store.StandaloneWorkspaceKey]
	if wsStandalone.SourceType != "standalone" || wsStandalone.UserLabel != "admin" {
		t.Fatalf("unexpected standalone overview item: %+v", wsStandalone)
	}
	wsPanel1 := byKey[tDoc1.WorkspaceKey]
	if wsPanel1.SourceType != "key" || wsPanel1.SourceLabel != "AnGe-Panel" || wsPanel1.UserName != "Admin" || wsPanel1.UserLabel != "Admin" {
		t.Fatalf("unexpected AnGe-Panel/Admin overview item: %+v", wsPanel1)
	}
	wsPanel2 := byKey[wsPanel1.Namespace+"/user:2"]
	if wsPanel2.SourceType != "key" || wsPanel2.SourceLabel != "AnGe-Panel" || wsPanel2.UserName != "" || wsPanel2.UserLabel != "user:2" {
		t.Fatalf("unexpected AnGe-Panel/user:2 fallback overview item: %+v", wsPanel2)
	}
	wsShared := byKey["team-shared/u_alice"]
	if wsShared.SourceType != "namespace" || wsShared.SourceLabel != "Key A" || len(wsShared.SourceKeyNames) != 2 || wsShared.SourceKeyNames[0] != "Key A" || wsShared.SourceKeyNames[1] != "Key B" || wsShared.UserLabel != "Alice" {
		t.Fatalf("unexpected shared namespace overview item: %+v", wsShared)
	}

	// 5. Rename user:1 via userLabel ("Admin" -> "RootAdmin") -> slug unchanged; then delete AnGe-Panel key -> sourceType="deleted_key" with preserved "AnGe-Panel"!
	tRespRename, tBytesRename := doReq(http.MethodPost, "/api/v1/tickets", panelSecret, nil, "", map[string]any{
		"targetUrl": targetURL,
		"userId":    "user:1",
		"userLabel": "RootAdmin",
		"wakeNow":   &fals,
	})
	if tRespRename.StatusCode != http.StatusOK {
		t.Fatalf("ticket rename failed: %d %s", tRespRename.StatusCode, tBytesRename)
	}
	var tDocRename struct {
		WorkspaceKey string `json:"workspaceKey"`
	}
	_ = json.Unmarshal(tBytesRename, &tDocRename)
	if tDocRename.WorkspaceKey != tDoc1.WorkspaceKey {
		t.Fatalf("renaming userName MUST NOT change workspaceKey: before=%q after=%q", tDoc1.WorkspaceKey, tDocRename.WorkspaceKey)
	}

	delKeyResp, delKeyBytes := doReq(http.MethodDelete, "/admin/api/keys/"+panelKeyID, "", adminCookie, "1", nil)
	if delKeyResp.StatusCode != http.StatusOK {
		t.Fatalf("delete key failed: %d %s", delKeyResp.StatusCode, delKeyBytes)
	}

	ovAfterResp, ovAfterBytes := doReq(http.MethodGet, "/admin/api/overview", "", adminCookie, "", nil)
	if ovAfterResp.StatusCode != http.StatusOK {
		t.Fatalf("overview after key delete failed: %d", ovAfterResp.StatusCode)
	}
	var ovAfterDoc struct {
		Workspaces []ovWS `json:"workspaces"`
	}
	_ = json.Unmarshal(ovAfterBytes, &ovAfterDoc)
	for _, item := range ovAfterDoc.Workspaces {
		if item.WorkspaceKey == tDoc1.WorkspaceKey {
			t.Fatalf("expected unshared workspace %s to be automatically purged upon key deletion, still got %+v", tDoc1.WorkspaceKey, item)
		}
	}

	// 6. Verify views/overview.js resolveWorkspaceDisplay across zh-CN / zh-TW / en in Node ESM
	nodeBin := findNodeBinaryForTest()
	if nodeBin != "" {
		overviewAbs, err := filepath.Abs(filepath.Join("..", "web", "admin", "views", "overview.js"))
		if err != nil {
			t.Fatalf("filepath.Abs(overview.js): %v", err)
		}
		i18nAbs, err := filepath.Abs(filepath.Join("..", "web", "admin", "i18n.js"))
		if err != nil {
			t.Fatalf("filepath.Abs(i18n.js): %v", err)
		}
		esmScript := `
import assert from 'node:assert';
import { pathToFileURL } from 'node:url';
const i18n = await import(pathToFileURL(process.env.I18N_PATH).href);
const ov = await import(pathToFileURL(process.env.OV_PATH).href);

i18n.setLangMode('zh-CN');
const dKey = ov.resolveWorkspaceDisplay({ workspaceKey: 'key_k_1/user:1', namespace: 'key_k_1', userId: 'user:1', sourceType: 'key', sourceLabel: 'AnGe-Panel', userLabel: 'Admin' });
assert.strictEqual(dKey.displayIdentity, 'AnGe-Panel / Admin');
assert.strictEqual(dKey.rawKey, 'key_k_1/user:1');

const dFallback = ov.resolveWorkspaceDisplay({ workspaceKey: 'key_k_1/user:2', namespace: 'key_k_1', userId: 'user:2', sourceType: 'key', sourceLabel: 'AnGe-Panel', userLabel: 'user:2' });
assert.strictEqual(dFallback.displayIdentity, 'AnGe-Panel / user:2');

const dStandaloneZH = ov.resolveWorkspaceDisplay({ workspaceKey: 'standalone/admin', namespace: 'standalone', userId: 'admin', sourceType: 'standalone', userLabel: 'admin' });
assert.strictEqual(dStandaloneZH.displayIdentity, '管理控制台 / admin');

const dShared = ov.resolveWorkspaceDisplay({ workspaceKey: 'team-shared/u_alice', namespace: 'team-shared', userId: 'u_alice', sourceType: 'namespace', sourceLabel: 'Key A', sourceKeyNames: ['Key A', 'Key B'], userLabel: 'Alice' });
assert.strictEqual(dShared.displayIdentity, 'Key A (+1) / Alice');
assert.ok(dShared.tooltip.includes('team-shared') && dShared.tooltip.includes('Key A, Key B'));

const dDelZH = ov.resolveWorkspaceDisplay({ workspaceKey: 'key_k_1/user:1', namespace: 'key_k_1', userId: 'user:1', sourceType: 'deleted_key', sourceLabel: 'AnGe-Panel', userLabel: 'Admin' });
assert.strictEqual(dDelZH.displayIdentity, 'AnGe-Panel (已删除) / Admin');

i18n.setLangMode('zh-TW');
assert.strictEqual(ov.resolveWorkspaceDisplay({ namespace: 'standalone', userId: 'admin', sourceType: 'standalone', userLabel: 'admin' }).displayIdentity, '管理主控台 / admin');
assert.strictEqual(ov.resolveWorkspaceDisplay({ namespace: 'key_k_1', userId: 'user:1', sourceType: 'deleted_key', sourceLabel: 'AnGe-Panel', userLabel: 'Admin' }).displayIdentity, 'AnGe-Panel (已刪除) / Admin');

i18n.setLangMode('en');
assert.strictEqual(ov.resolveWorkspaceDisplay({ namespace: 'standalone', userId: 'admin', sourceType: 'standalone', userLabel: 'admin' }).displayIdentity, 'Admin Console / admin');
assert.strictEqual(ov.resolveWorkspaceDisplay({ namespace: 'key_k_1', userId: 'user:1', sourceType: 'deleted_key', sourceLabel: 'AnGe-Panel', userLabel: 'Admin' }).displayIdentity, 'AnGe-Panel (Deleted) / Admin');
console.log('OVERVIEW_DISPLAY_ESM_OK');
`
		cmd := exec.Command(nodeBin, "--input-type=module", "-e", esmScript)
		cmd.Env = append(os.Environ(), "I18N_PATH="+i18nAbs, "OV_PATH="+overviewAbs)
		out, runErr := cmd.CombinedOutput()
		if runErr != nil || !strings.Contains(string(out), "OVERVIEW_DISPLAY_ESM_OK") {
			t.Fatalf("Node ESM overview display verification failed: %v\n%s", runErr, string(out))
		}
	}
}

func TestAuditURLDropsCredentialsAndFragments(t *testing.T) {
	raw := "https://user:private@example.test/p?code=private&sig=private&token=private&ok=1#access_token=private"
	got := sanitizeAuditURL(raw)
	if strings.Contains(got, "private") || !strings.Contains(got, "ok=1") {
		t.Fatalf("unsafe URL: %s", got)
	}
}
