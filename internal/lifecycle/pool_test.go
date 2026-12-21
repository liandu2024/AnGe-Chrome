package lifecycle

import (
	"context"
	"errors"
	"fmt"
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
	"ange-chrome/internal/store"
)

type fakePoolContainer struct {
	spec      dockerctl.CreateContainerSpec
	running   bool
	startedAt time.Time
}

type fakePoolDocker struct {
	mu            sync.Mutex
	nowFn         func() time.Time
	gatewayMounts []dockerctl.MountPoint
	containers    map[string]*fakePoolContainer
	createCount   map[string]int
	removeCount   map[string]int
	stopCount     map[string]int
	startCount    map[string]int
}

func newFakePoolDocker(nowFn func() time.Time) *fakePoolDocker {
	return &fakePoolDocker{
		nowFn: nowFn,
		gatewayMounts: []dockerctl.MountPoint{
			{Type: "bind", Source: "/srv/ange-chrome/data/gateway", Destination: "/data", RW: true},
			{Type: "bind", Source: "/srv/ange-chrome/init", Destination: "/init-scripts", RW: false},
			{Type: "bind", Source: "/srv/ange-chrome/data/chrome-policy", Destination: "/chrome-policy", RW: true},
		},
		containers:  make(map[string]*fakePoolContainer),
		createCount: make(map[string]int),
		removeCount: make(map[string]int),
		stopCount:   make(map[string]int),
		startCount:  make(map[string]int),
	}
}

func (d *fakePoolDocker) Ping(ctx context.Context) error { return nil }

func (d *fakePoolDocker) InspectContainer(ctx context.Context, name string) (dockerctl.ContainerState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if name == "ange-chrome-gateway" {
		return dockerctl.ContainerState{
			ID:      "gw_1",
			Name:    "ange-chrome-gateway",
			Running: true,
			Status:  "running",
			Mounts:  append([]dockerctl.MountPoint(nil), d.gatewayMounts...),
		}, nil
	}

	c, ok := d.containers[name]
	if !ok {
		return dockerctl.ContainerState{}, fmt.Errorf("%w: %s", dockerctl.ErrContainerNotFound, name)
	}
	status := "exited"
	if c.running {
		status = "running"
	}
	labels := make(map[string]string, len(c.spec.Labels))
	for k, v := range c.spec.Labels {
		labels[k] = v
	}
	return dockerctl.ContainerState{
		ID:        "id_" + name,
		Name:      name,
		Running:   c.running,
		Status:    status,
		StartedAt: c.startedAt,
		Labels:    labels,
		Env:       append([]string(nil), c.spec.Env...),
	}, nil
}

func (d *fakePoolDocker) ListManagedContainers(ctx context.Context) ([]dockerctl.ManagedContainer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]dockerctl.ManagedContainer, 0, len(d.containers))
	for name, c := range d.containers {
		labels := make(map[string]string, len(c.spec.Labels))
		for k, v := range c.spec.Labels {
			labels[k] = v
		}
		state := "exited"
		if c.running {
			state = "running"
		}
		out = append(out, dockerctl.ManagedContainer{
			ID:     "id_" + name,
			Name:   name,
			State:  state,
			Status: state,
			Labels: labels,
		})
	}
	return out, nil
}

func (d *fakePoolDocker) CreateContainer(ctx context.Context, spec dockerctl.CreateContainerSpec) (string, error) {
	if err := dockerctl.ValidateManagedContainerName(spec.Name); err != nil {
		return "", err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	cpSpec := spec
	cpSpec.Env = append([]string(nil), spec.Env...)
	cpSpec.Binds = append([]string(nil), spec.Binds...)
	cpSpec.Labels = make(map[string]string, len(spec.Labels)+1)
	for k, v := range spec.Labels {
		cpSpec.Labels[k] = v
	}
	cpSpec.Labels[dockerctl.LabelManaged] = "true"
	d.containers[spec.Name] = &fakePoolContainer{spec: cpSpec}
	d.createCount[spec.Name]++
	return "id_" + spec.Name, nil
}

func (d *fakePoolDocker) RemoveContainer(ctx context.Context, name string, force bool) error {
	if err := dockerctl.ValidateManagedContainerName(name); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.containers, name)
	d.removeCount[name]++
	return nil
}

func (d *fakePoolDocker) StartContainer(ctx context.Context, name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.containers[name]
	if !ok {
		return fmt.Errorf("%w: %s", dockerctl.ErrContainerNotFound, name)
	}
	c.running = true
	if d.nowFn != nil {
		c.startedAt = d.nowFn()
	} else {
		c.startedAt = time.Now()
	}
	d.startCount[name]++
	return nil
}

func (d *fakePoolDocker) StopContainer(ctx context.Context, name string, timeoutSec int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if c, ok := d.containers[name]; ok {
		c.running = false
	}
	d.stopCount[name]++
	return nil
}

func (d *fakePoolDocker) containerSpec(name string) (dockerctl.CreateContainerSpec, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.containers[name]
	if !ok {
		return dockerctl.CreateContainerSpec{}, false
	}
	return c.spec, true
}

type fakePoolDriver struct {
	docker        *fakePoolDocker
	containerName string
	upstreamAddr  string
	cdpAddr       string
}

func (d *fakePoolDriver) Name() string                         { return "selkies" }
func (d *fakePoolDriver) UpstreamScheme() string               { return "http" }
func (d *fakePoolDriver) UpstreamAddr() string                 { return d.upstreamAddr }
func (d *fakePoolDriver) CDPAddr() string                      { return d.cdpAddr }
func (d *fakePoolDriver) InjectUpstreamAuth(req *http.Request) {}
func (d *fakePoolDriver) IsActiveStreamPath(r *http.Request) bool {
	return true
}
func (d *fakePoolDriver) HealthCheck(ctx context.Context) error {
	st, err := d.docker.InspectContainer(ctx, d.containerName)
	if err != nil || !st.Running {
		return errors.New("container not running")
	}
	return nil
}
func (d *fakePoolDriver) CDPReady(ctx context.Context) error {
	return d.HealthCheck(ctx)
}

type fakePoolCDP struct{}

func (fakePoolCDP) Navigate(ctx context.Context, targetURL string) error { return nil }
func (fakePoolCDP) CloseBrowser(ctx context.Context) error               { return nil }
func (fakePoolCDP) ListTabs(ctx context.Context) ([]cdp.TabInfo, error)  { return nil, nil }
func (fakePoolCDP) Probe(ctx context.Context, opts cdp.ProbeOptions) (*cdp.ProbeResult, error) {
	return &cdp.ProbeResult{OK: true}, nil
}
func (fakePoolCDP) GetViewportChromeMetrics(ctx context.Context, targetID string) (cdp.ViewportChromeMetrics, error) {
	return cdp.ViewportChromeMetrics{WindowState: "maximized", OuterHeight: 1080, InnerHeight: 993, TopBarHeight: 87}, nil
}
func (fakePoolCDP) EnsureNonFullscreenMaximized(ctx context.Context, targetID string) error {
	return nil
}

func hasEnvEntry(env []string, want string) bool {
	for _, e := range env {
		if e == want {
			return true
		}
	}
	return false
}

func TestPoolManagerDynamicCreateModeSwitchLRUEvictionAndCapacityReached(t *testing.T) {
	clk := newFakeClock()
	dk := newFakePoolDocker(clk.Now)

	cfg := &config.Config{
		DataDir:           "/data",
		InitScriptsDir:    "/init-scripts",
		ChromePolicyDir:   "/chrome-policy",
		GatewayContainer:  "ange-chrome-gateway",
		Driver:            config.DriverSelkies,
		PoolEnabled:       true,
		PoolNetwork:       "ange-chrome-net",
		MaxActiveBrowsers: 2,
		DefaultUIMode:     config.UIModeStandard,
		CDPProxyPort:      9223,
		IdleTimeout:       15 * time.Minute,
		DisconnectGrace:   120 * time.Second,
		StopTimeout:       20 * time.Second,
		WakingTimeout:     5 * time.Second,
		KeepAliveMaxMin:   360,
		AllowPrivateURLs:  true,
		BrowserTemplate:   config.DefaultBrowserTemplateConfig(),
	}

	st, err := store.Open(store.Options{
		DataDir:       t.TempDir(),
		FlushInterval: time.Hour,
		Now:           clk.Now,
		DefaultSettings: store.RuntimeSettings{
			IdleTimeoutMin:    15,
			KeepAliveMaxMin:   360,
			MaxActiveBrowsers: 2,
			DefaultUIMode:     store.UIModeStandard,
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	pool, err := NewPoolManager(PoolOptions{
		Config:        cfg,
		Docker:        dk,
		Store:         st,
		ProbeInterval: 5 * time.Millisecond,
		IdleCheckTick: time.Hour,
		Now:           clk.Now,
		NewDriver: func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
			return &fakePoolDriver{
				docker:        dk,
				containerName: containerName,
				upstreamAddr:  upstreamAddr,
				cdpAddr:       cdpAddr,
			}, nil
		},
		NewCDP: func(containerName, cdpAddr string, allowPrivate bool) cdp.Inspector {
			return fakePoolCDP{}
		},
	})
	if err != nil {
		t.Fatalf("NewPoolManager: %v", err)
	}
	defer pool.Close()

	ctx := context.Background()
	if err := pool.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// 1. Dynamic creation of User 1 in standard mode -> BROWSER_KIOSK=false + derived host /config bind mount
	u1, err := store.DeriveWorkspaceIdentity("ange-panel", "user_1")
	if err != nil {
		t.Fatalf("DeriveWorkspaceIdentity u1: %v", err)
	}
	inst1, err := pool.EnsureAwake(ctx, u1, store.UIModeStandard, "", "")
	if err != nil {
		t.Fatalf("EnsureAwake u1(standard): %v", err)
	}
	spec1, ok := dk.containerSpec(u1.ContainerName)
	if !ok {
		t.Fatalf("container %s was not created", u1.ContainerName)
	}
	if !hasEnvEntry(spec1.Env, "BROWSER_KIOSK=false") {
		t.Fatalf("expected BROWSER_KIOSK=false for standard mode, got env=%v", spec1.Env)
	}
	wantBindU1 := "/srv/ange-chrome/data/users/" + u1.Slug + "/config:/config"
	if len(spec1.Binds) == 0 || spec1.Binds[0] != wantBindU1 {
		t.Fatalf("expected bind %q from gateway mount auto-discovery, got %v", wantBindU1, spec1.Binds)
	}
	if !strings.Contains(strings.Join(spec1.Binds, ","), "/srv/ange-chrome/init/20-chrome-keepalive.sh:/custom-cont-init.d/20-chrome-keepalive.sh:ro") {
		t.Fatalf("expected init script bind in %v", spec1.Binds)
	}

	// Verify BuildContainerSpec uses non-fullscreen BROWSER_KIOSK=false for BOTH standard and immersive modes,
	// and always includes --autoplay-policy=no-user-gesture-required in CHROME_CLI.
	immSpecCheck := pool.BuildContainerSpec(u1, store.UIModeImmersive)
	if !hasEnvEntry(immSpecCheck.Env, "BROWSER_KIOSK=false") || hasEnvEntry(immSpecCheck.Env, "BROWSER_KIOSK=true") {
		t.Fatalf("expected BROWSER_KIOSK=false for immersive BuildContainerSpec, got env=%v", immSpecCheck.Env)
	}
	foundAutoplayStd := false
	for _, kv := range spec1.Env {
		if strings.HasPrefix(kv, "CHROME_CLI=") && strings.Contains(kv, "--autoplay-policy=no-user-gesture-required") {
			foundAutoplayStd = true
		}
	}
	foundAutoplayImm := false
	for _, kv := range immSpecCheck.Env {
		if strings.HasPrefix(kv, "CHROME_CLI=") && strings.Contains(kv, "--autoplay-policy=no-user-gesture-required") {
			foundAutoplayImm = true
		}
	}
	if !foundAutoplayStd || !foundAutoplayImm {
		t.Fatalf("expected CHROME_CLI to contain --autoplay-policy=no-user-gesture-required in both standard and immersive specs, std=%v imm=%v", spec1.Env, immSpecCheck.Env)
	}

	// 2. Switching User 1 from standard -> immersive updates workspace UIMode metadata instantaneously WITHOUT stopping or recreating the container!
	inst1Switched, err := pool.EnsureAwake(ctx, u1, store.UIModeImmersive, "", "")
	if err != nil {
		t.Fatalf("EnsureAwake u1(immersive switch): %v", err)
	}
	if inst1Switched != inst1 || inst1.UIMode() != store.UIModeImmersive {
		t.Fatalf("expected same WorkspaceInstance switched to immersive, got mode=%q", inst1Switched.UIMode())
	}
	if rec1, exists := st.GetWorkspace(u1.WorkspaceKey); !exists || rec1.UIMode != store.UIModeImmersive {
		t.Fatalf("expected persisted workspace uiMode=immersive, got %+v (exists=%v)", rec1, exists)
	}
	spec1Imm, ok := dk.containerSpec(u1.ContainerName)
	if !ok || !hasEnvEntry(spec1Imm.Env, "BROWSER_KIOSK=false") {
		t.Fatalf("expected existing container with BROWSER_KIOSK=false preserved, got %+v", spec1Imm)
	}
	if spec1Imm.Binds[0] != wantBindU1 {
		t.Fatalf("mode switch must preserve identical /config bind %q, got %q", wantBindU1, spec1Imm.Binds[0])
	}
	dk.mu.Lock()
	createsU1 := dk.createCount[u1.ContainerName]
	removesU1 := dk.removeCount[u1.ContainerName]
	dk.mu.Unlock()
	if createsU1 != 1 || removesU1 != 0 {
		t.Fatalf("expected 1 create and 0 removes on u1 uiMode switch (no container recreate), got creates=%d removes=%d", createsU1, removesU1)
	}

	// 3. Advance clock and wake User 2 (takes 2nd seat of maxActiveBrowsers=2) and attach an active WS to User 2.
	// User 1 remains READY with activeWs == 0 (idle LRU candidate).
	clk.Advance(2 * time.Minute)
	u2, _ := store.DeriveWorkspaceIdentity("ange-panel", "user_2")
	inst2, err := pool.EnsureAwake(ctx, u2, store.UIModeImmersive, "", "")
	if err != nil {
		t.Fatalf("EnsureAwake u2: %v", err)
	}
	inst2.Manager.OnWSOpen()

	sum2, _ := pool.Snapshots()
	if sum2.ActiveBrowsers != 2 || sum2.MaxActiveBrowsers != 2 {
		t.Fatalf("expected 2/2 active browsers, got %+v", sum2)
	}

	// 4. Wake User 3 while at 2/2 capacity -> must automatically LRU-evict idle User 1 (activeWs==0) and succeed!
	clk.Advance(1 * time.Minute)
	u3, _ := store.DeriveWorkspaceIdentity("open-box", "user_3")
	inst3, err := pool.EnsureAwake(ctx, u3, store.UIModeStandard, "", "")
	if err != nil {
		t.Fatalf("EnsureAwake u3 (should evict idle u1): %v", err)
	}
	if inst1.Manager.State() != StateSleeping {
		t.Fatalf("expected idle LRU u1 to be evicted to StateSleeping, got %s", inst1.Manager.State())
	}
	if inst2.Manager.State() != StateReady || inst3.Manager.State() != StateReady {
		t.Fatalf("expected u2 and u3 to be StateReady, got u2=%s u3=%s", inst2.Manager.State(), inst3.Manager.State())
	}

	// 5. Attach active WS to User 3 so ALL 2/2 active seats have activeWs > 0 -> waking User 4 MUST return CapacityReachedError!
	inst3.Manager.OnWSOpen()
	u4, _ := store.DeriveWorkspaceIdentity("open-box", "user_4")
	var capErr *CapacityReachedError
	if _, err := pool.EnsureAwake(ctx, u4, store.UIModeStandard, "", ""); !errors.As(err, &capErr) {
		t.Fatalf("expected *CapacityReachedError when all 2/2 seats have activeWs>0, got %v", err)
	}
	if capErr.Active != 2 || capErr.MaxActive != 2 {
		t.Fatalf("unexpected CapacityReachedError fields: %+v", capErr)
	}

	// 6. Hot-increasing MaxActiveBrowsers from 2 -> 3 via UpdateRuntimeSettings immediately unblocks User 4!
	rt := st.GetSettings()
	rt.MaxActiveBrowsers = 3
	pool.UpdateRuntimeSettings(rt)
	inst4, err := pool.EnsureAwake(ctx, u4, store.UIModeStandard, "", "")
	if err != nil || inst4.Manager.State() != StateReady {
		t.Fatalf("expected u4 to wake after raising MaxActiveBrowsers=3, err=%v", err)
	}

	// 7. CleanupWorkspaceContainer removes u4's Docker container while leaving workspace metadata intact
	if err := pool.CleanupWorkspaceContainer(ctx, u4); err != nil {
		t.Fatalf("CleanupWorkspaceContainer u4: %v", err)
	}
	if _, exists := dk.containerSpec(u4.ContainerName); exists {
		t.Fatalf("expected container %s removed from docker daemon", u4.ContainerName)
	}
	if inst4.Manager.State() != StateSleeping {
		t.Fatalf("expected inst4 reset to StateSleeping after cleanup, got %s", inst4.Manager.State())
	}
}

type trackableAllowPrivateCDP struct {
	fakePoolCDP
	allowPrivate atomic.Bool
}

func (t *trackableAllowPrivateCDP) SetAllowPrivate(allow bool) {
	t.allowPrivate.Store(allow)
}

func TestPoolManagerNamespacePolicyMountsHotReloadAndLegacyPolicyDirSelfHealing(t *testing.T) {
	clk := newFakeClock()
	dk := newFakePoolDocker(clk.Now)

	hostRoot := t.TempDir()
	policyRoot := filepath.Join(hostRoot, "chrome-policy")
	dk.gatewayMounts = []dockerctl.MountPoint{
		{Type: "bind", Source: filepath.Join(hostRoot, "gateway"), Destination: "/data", RW: true},
		{Type: "bind", Source: filepath.Join(hostRoot, "init"), Destination: "/init-scripts", RW: false},
		{Type: "bind", Source: policyRoot, Destination: policyRoot, RW: true},
	}

	st, err := store.Open(store.Options{
		DataDir:       t.TempDir(),
		FlushInterval: time.Hour,
		Now:           clk.Now,
		DefaultSettings: store.RuntimeSettings{
			IdleTimeoutMin:     20,
			DisconnectGraceSec: 60,
			KeepAliveMaxMin:    300,
			AllowPrivateURLs:   true,
			MaxActiveBrowsers:  4,
			DefaultUIMode:      store.UIModeStandard,
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Configure custom policy for ange-panel (5m idle, 45m keepalive, disallow private, sync off)
	idle5 := 5
	keep45 := 45
	privFalse := false
	syncOff := store.ChromeSyncSettings{Configured: true, AllowSignin: false, SyncEnabled: false}
	if _, _, err := st.UpdateAppPolicy("ange-panel", store.AppPolicy{
		ChromeSync:       &syncOff,
		IdleTimeoutMin:   &idle5,
		KeepAliveMaxMin:  &keep45,
		AllowPrivateURLs: &privFalse,
	}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAppPolicy(ange-panel): %v", err)
	}

	var cdpMu sync.Mutex
	cdpMap := make(map[string]*trackableAllowPrivateCDP)

	cfg := &config.Config{
		DataDir:           "/data",
		InitScriptsDir:    "/init-scripts",
		ChromePolicyDir:   policyRoot,
		HostDataDir:       hostRoot,
		HostPolicyDir:     policyRoot,
		GatewayContainer:  "ange-chrome-gateway",
		Driver:            config.DriverSelkies,
		PoolEnabled:       true,
		PoolNetwork:       "ange-chrome-net",
		MaxActiveBrowsers: 4,
		DefaultUIMode:     config.UIModeStandard,
		CDPProxyPort:      9223,
		StopTimeout:       20 * time.Second,
		WakingTimeout:     5 * time.Second,
		BrowserTemplate:   config.DefaultBrowserTemplateConfig(),
	}

	// Pre-seed a legacy running container for open-box/legacy_user that mounted root /chrome-policy without LabelPolicyDir!
	legacyID, _ := store.DeriveWorkspaceIdentity("open-box", "legacy_user")
	legacyConfigDir := store.HostConfigDir(hostRoot, legacyID)
	if err := os.MkdirAll(legacyConfigDir, 0o700); err != nil {
		t.Fatalf("MkdirAll legacyConfigDir: %v", err)
	}
	cookieMarker := filepath.Join(legacyConfigDir, "Cookies")
	if err := os.WriteFile(cookieMarker, []byte("saved-login-session"), 0o600); err != nil {
		t.Fatalf("WriteFile cookieMarker: %v", err)
	}
	_, _ = dk.CreateContainer(context.Background(), dockerctl.CreateContainerSpec{
		Name:  legacyID.ContainerName,
		Image: "lscr.io/linuxserver/chrome:latest",
		Labels: map[string]string{
			dockerctl.LabelManaged:      "true",
			dockerctl.LabelWorkspaceKey: legacyID.WorkspaceKey,
			dockerctl.LabelNamespace:    legacyID.Namespace,
			dockerctl.LabelUserID:       legacyID.UserID,
			dockerctl.LabelSlug:         legacyID.Slug,
			dockerctl.LabelUIMode:       store.UIModeStandard,
			// Intentionally missing dockerctl.LabelPolicyDir!
		},
		Binds: []string{
			legacyConfigDir + ":/config",
			policyRoot + ":/etc/opt/chrome/policies/managed:ro",
		},
	})
	_ = dk.StartContainer(context.Background(), legacyID.ContainerName)

	pool, err := NewPoolManager(PoolOptions{
		Config:        cfg,
		Docker:        dk,
		Store:         st,
		ProbeInterval: 5 * time.Millisecond,
		IdleCheckTick: time.Hour,
		Now:           clk.Now,
		NewDriver: func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
			return &fakePoolDriver{docker: dk, containerName: containerName, upstreamAddr: upstreamAddr, cdpAddr: cdpAddr}, nil
		},
		NewCDP: func(containerName, _ string, allowPrivate bool) cdp.Inspector {
			cdpMu.Lock()
			defer cdpMu.Unlock()
			c := &trackableAllowPrivateCDP{}
			c.allowPrivate.Store(allowPrivate)
			cdpMap[containerName] = c
			return c
		},
	})
	if err != nil {
		t.Fatalf("NewPoolManager: %v", err)
	}
	defer pool.Close()

	ctx := context.Background()
	if err := pool.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// 1. Verify Reconcile automatically upgraded the legacy container to mount <policyRoot>/<ns-open-box> while preserving /config & running state!
	wantOpenBoxDir := store.PolicyDirName("open-box")
	upgradedSpec, ok := dk.containerSpec(legacyID.ContainerName)
	if !ok {
		t.Fatalf("expected upgraded container %s to exist", legacyID.ContainerName)
	}
	if upgradedSpec.Labels[dockerctl.LabelPolicyDir] != wantOpenBoxDir {
		t.Fatalf("expected LabelPolicyDir=%q after upgrade, got %q", wantOpenBoxDir, upgradedSpec.Labels[dockerctl.LabelPolicyDir])
	}
	wantOpenBoxMount := filepath.Join(policyRoot, wantOpenBoxDir) + ":/etc/opt/chrome/policies/managed:ro"
	if !strings.Contains(strings.Join(upgradedSpec.Binds, ","), wantOpenBoxMount) {
		t.Fatalf("expected bind %q, got %v", wantOpenBoxMount, upgradedSpec.Binds)
	}
	if gotCookie, err := os.ReadFile(cookieMarker); err != nil || string(gotCookie) != "saved-login-session" {
		t.Fatalf("/config volume data lost on legacy policy mount upgrade: err=%v", err)
	}
	dk.mu.Lock()
	removesLegacy := dk.removeCount[legacyID.ContainerName]
	createsLegacy := dk.createCount[legacyID.ContainerName]
	dk.mu.Unlock()
	if removesLegacy != 1 || createsLegacy != 2 {
		t.Fatalf("expected 1 remove and 2 creates on legacy upgrade, got removes=%d creates=%d", removesLegacy, createsLegacy)
	}

	// Subsequent EnsureAwake on already-upgraded container MUST NOT recreate or restart it!
	instOpenBox, err := pool.EnsureAwake(ctx, legacyID, store.UIModeStandard, "", "")
	if err != nil {
		t.Fatalf("EnsureAwake legacyID: %v", err)
	}
	dk.mu.Lock()
	createsLegacyAfter := dk.createCount[legacyID.ContainerName]
	dk.mu.Unlock()
	if createsLegacyAfter != 2 {
		t.Fatalf("expected zero additional container recreates once LabelPolicyDir matches, got creates=%d", createsLegacyAfter)
	}

	// 2. Wake ange-panel workspace and standalone workspace -> verify distinct <policyRoot>/<dirName> mounts & ange-chrome.json pre-creation!
	panelID, _ := store.DeriveWorkspaceIdentity("ange-panel", "alice")
	instPanel, err := pool.EnsureAwake(ctx, panelID, store.UIModeStandard, "", "")
	if err != nil {
		t.Fatalf("EnsureAwake panelID: %v", err)
	}
	standaloneID := store.StandaloneWorkspace()
	instStandalone, err := pool.EnsureAwake(ctx, standaloneID, store.UIModeStandard, "", "")
	if err != nil {
		t.Fatalf("EnsureAwake standalone: %v", err)
	}

	wantPanelDir := store.PolicyDirName("ange-panel")
	specPanel, _ := dk.containerSpec(panelID.ContainerName)
	specStandalone, _ := dk.containerSpec(standaloneID.ContainerName)
	if specPanel.Labels[dockerctl.LabelPolicyDir] != wantPanelDir || specStandalone.Labels[dockerctl.LabelPolicyDir] != "standalone" {
		t.Fatalf("unexpected policy_dir labels: panel=%q standalone=%q", specPanel.Labels[dockerctl.LabelPolicyDir], specStandalone.Labels[dockerctl.LabelPolicyDir])
	}
	if !strings.Contains(strings.Join(specPanel.Binds, ","), filepath.Join(policyRoot, wantPanelDir)+":/etc/opt/chrome/policies/managed:ro") {
		t.Fatalf("panel container missing isolated policy bind: %v", specPanel.Binds)
	}
	if !strings.Contains(strings.Join(specStandalone.Binds, ","), filepath.Join(policyRoot, "standalone")+":/etc/opt/chrome/policies/managed:ro") {
		t.Fatalf("standalone container missing standalone policy bind: %v", specStandalone.Binds)
	}
	if _, err := os.Stat(filepath.Join(policyRoot, wantPanelDir, store.ChromeManagedPolicyFileName)); err != nil {
		t.Fatalf("expected pre-provisioned %s: %v", store.ChromeManagedPolicyFileName, err)
	}

	// 3. Verify independent IdleTimeoutSec, KeepAliveMaxMin, and CDP AllowPrivate!
	if got := instPanel.Manager.Status().IdleTimeoutSec; got != 300 {
		t.Fatalf("ange-panel IdleTimeoutSec = %d, want 300 (5m)", got)
	}
	if got := instOpenBox.Manager.Status().IdleTimeoutSec; got != 1200 {
		t.Fatalf("open-box IdleTimeoutSec = %d, want 1200 (20m global)", got)
	}
	if got := instStandalone.Manager.Status().IdleTimeoutSec; got != 1200 {
		t.Fatalf("standalone IdleTimeoutSec = %d, want 1200 (20m global)", got)
	}
	if _, err := instPanel.Manager.SetKeepAlive(50); !errors.Is(err, ErrInvalidKeepAlive) {
		t.Fatalf("expected ange-panel keepAliveMaxMin=45 to reject 50m, got %v", err)
	}
	if _, err := instOpenBox.Manager.SetKeepAlive(50); err != nil {
		t.Fatalf("expected open-box keepAliveMaxMin=300 to allow 50m, got %v", err)
	}
	cdpMu.Lock()
	panelCDP := cdpMap[panelID.ContainerName]
	openBoxCDP := cdpMap[legacyID.ContainerName]
	cdpMu.Unlock()
	if panelCDP.allowPrivate.Load() || !openBoxCDP.allowPrivate.Load() {
		t.Fatalf("unexpected initial CDP allowPrivate: panel=%v openbox=%v", panelCDP.allowPrivate.Load(), openBoxCDP.allowPrivate.Load())
	}

	// 4. Hot-update open-box policy ONLY -> open-box updates immediately while ange-panel & standalone stay untouched!
	idle45 := 45
	privFalse2 := false
	_, _, _ = st.UpdateAppPolicy("open-box", store.AppPolicy{
		IdleTimeoutMin:   &idle45,
		AllowPrivateURLs: &privFalse2,
	}, "admin", "127.0.0.1")
	pool.UpdateNamespacePolicy("open-box")

	if got := instOpenBox.Manager.Status().IdleTimeoutSec; got != 2700 {
		t.Fatalf("open-box hot-updated IdleTimeoutSec = %d, want 2700 (45m)", got)
	}
	if openBoxCDP.allowPrivate.Load() {
		t.Fatal("expected open-box CDP allowPrivate hot-updated to false")
	}
	if got := instPanel.Manager.Status().IdleTimeoutSec; got != 300 {
		t.Fatalf("ange-panel IdleTimeoutSec should remain 300, got %d", got)
	}
	if got := instStandalone.Manager.Status().IdleTimeoutSec; got != 1200 {
		t.Fatalf("standalone IdleTimeoutSec should remain 1200, got %d", got)
	}
}

type closeTrackingPoolCDP struct {
	fakePoolCDP
	closeCalls atomic.Int32
}

func (c *closeTrackingPoolCDP) CloseBrowser(ctx context.Context) error {
	c.closeCalls.Add(1)
	return nil
}

func TestPoolManagerKioskModeInjectionSmoothRecreateAndZeroRecreateNonKiosk(t *testing.T) {
	clk := newFakeClock()
	dk := newFakePoolDocker(clk.Now)

	hostRoot := t.TempDir()
	policyRoot := filepath.Join(hostRoot, "chrome-policy")
	dk.gatewayMounts = []dockerctl.MountPoint{
		{Type: "bind", Source: filepath.Join(hostRoot, "gateway"), Destination: "/data", RW: true},
		{Type: "bind", Source: filepath.Join(hostRoot, "init"), Destination: "/init-scripts", RW: false},
		{Type: "bind", Source: policyRoot, Destination: policyRoot, RW: true},
	}

	st, err := store.Open(store.Options{
		DataDir:       t.TempDir(),
		FlushInterval: time.Hour,
		Now:           clk.Now,
		DefaultSettings: store.RuntimeSettings{
			IdleTimeoutMin:    15,
			KeepAliveMaxMin:   360,
			MaxActiveBrowsers: 4,
			DefaultUIMode:     store.UIModeImmersive,
			ImmersiveMethod:   store.ImmersiveMethodFullscreen,
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		DataDir:           "/data",
		InitScriptsDir:    "/init-scripts",
		ChromePolicyDir:   policyRoot,
		HostDataDir:       hostRoot,
		HostPolicyDir:     policyRoot,
		GatewayContainer:  "ange-chrome-gateway",
		Driver:            config.DriverSelkies,
		PoolEnabled:       true,
		PoolNetwork:       "ange-chrome-net",
		MaxActiveBrowsers: 4,
		DefaultUIMode:     config.UIModeImmersive,
		CDPProxyPort:      9223,
		StopTimeout:       20 * time.Second,
		WakingTimeout:     5 * time.Second,
		BrowserTemplate:   config.DefaultBrowserTemplateConfig(),
	}

	var cdpMu sync.Mutex
	cdpByContainer := make(map[string]*closeTrackingPoolCDP)

	pool, err := NewPoolManager(PoolOptions{
		Config:        cfg,
		Docker:        dk,
		Store:         st,
		ProbeInterval: 5 * time.Millisecond,
		IdleCheckTick: time.Hour,
		Now:           clk.Now,
		NewDriver: func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
			return &fakePoolDriver{
				docker:        dk,
				containerName: containerName,
				upstreamAddr:  upstreamAddr,
				cdpAddr:       cdpAddr,
			}, nil
		},
		NewCDP: func(containerName, _ string, _ bool) cdp.Inspector {
			cdpMu.Lock()
			defer cdpMu.Unlock()
			c := &closeTrackingPoolCDP{}
			cdpByContainer[containerName] = c
			return c
		},
	})
	if err != nil {
		t.Fatalf("NewPoolManager: %v", err)
	}
	defer pool.Close()

	ctx := context.Background()
	if err := pool.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	u1, err := store.DeriveWorkspaceIdentity("ange-panel", "kiosk_user")
	if err != nil {
		t.Fatalf("DeriveWorkspaceIdentity: %v", err)
	}
	configDir := store.HostConfigDir(hostRoot, u1)
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatalf("MkdirAll configDir: %v", err)
	}
	cookieMarker := filepath.Join(configDir, "Cookies")
	if err := os.WriteFile(cookieMarker, []byte("persistent-cookie-token"), 0o600); err != nil {
		t.Fatalf("WriteFile cookieMarker: %v", err)
	}
	wantConfigBind := configDir + ":/config"

	// 1. Initial wake in immersive + fullscreen -> BROWSER_KIOSK=false & ange.chrome.kiosk_mode=false
	inst, err := pool.EnsureAwake(ctx, u1, store.UIModeImmersive, "", "")
	if err != nil {
		t.Fatalf("EnsureAwake(immersive+fullscreen): %v", err)
	}
	specFS, ok := dk.containerSpec(u1.ContainerName)
	if !ok {
		t.Fatalf("expected container %s created", u1.ContainerName)
	}
	if !hasEnvEntry(specFS.Env, "BROWSER_KIOSK=false") || specFS.Labels[dockerctl.LabelKioskMode] != "false" {
		t.Fatalf("expected BROWSER_KIOSK=false and LabelKioskMode=false for immersive+fullscreen, got env=%v labels=%v", specFS.Env, specFS.Labels)
	}
	if len(specFS.Binds) == 0 || specFS.Binds[0] != wantConfigBind {
		t.Fatalf("expected /config bind %q, got %v", wantConfigBind, specFS.Binds)
	}

	// 2. Switching fullscreen -> crop -> standard -> immersive(crop) MUST perform ZERO container recreations!
	cropVal := store.ImmersiveMethodCrop
	if _, _, err := st.UpdateAppPolicy("ange-panel", store.AppPolicy{ImmersiveMethod: &cropVal}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAppPolicy(crop): %v", err)
	}
	switched, err := pool.HotSwitchImmersiveKiosk(ctx, inst)
	if err != nil || switched {
		t.Fatalf("expected HotSwitchImmersiveKiosk=false on fullscreen->crop, got switched=%v err=%v", switched, err)
	}
	if _, err := pool.EnsureAwake(ctx, u1, store.UIModeStandard, "", ""); err != nil {
		t.Fatalf("EnsureAwake(standard): %v", err)
	}
	if _, err := pool.EnsureAwake(ctx, u1, store.UIModeImmersive, "", ""); err != nil {
		t.Fatalf("EnsureAwake(immersive+crop): %v", err)
	}
	dk.mu.Lock()
	createsAfterNonKiosk := dk.createCount[u1.ContainerName]
	removesAfterNonKiosk := dk.removeCount[u1.ContainerName]
	dk.mu.Unlock()
	if createsAfterNonKiosk != 1 || removesAfterNonKiosk != 0 {
		t.Fatalf("expected zero container recreates across fullscreen<->crop<->standard, got creates=%d removes=%d", createsAfterNonKiosk, removesAfterNonKiosk)
	}

	// 3. Switching namespace policy to immersiveMethod="kiosk" while running in immersive mode:
	// HotSwitchImmersiveKiosk smoothly flushes CDP.CloseBrowser -> stops -> removes -> recreates with BROWSER_KIOSK=strict & ange.chrome.kiosk_mode=true, preserving /config!
	kioskVal := store.ImmersiveMethodKiosk
	if _, _, err := st.UpdateAppPolicy("ange-panel", store.AppPolicy{ImmersiveMethod: &kioskVal}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAppPolicy(kiosk): %v", err)
	}
	if !pool.ContainerNeedsKioskSwitch(ctx, inst) {
		t.Fatal("expected ContainerNeedsKioskSwitch=true when entering kiosk")
	}
	cdpMu.Lock()
	cdpTracker := cdpByContainer[u1.ContainerName]
	cdpMu.Unlock()
	closeBeforeKiosk := cdpTracker.closeCalls.Load()

	switchedToKiosk, err := pool.HotSwitchImmersiveKiosk(ctx, inst)
	if err != nil || !switchedToKiosk {
		t.Fatalf("expected HotSwitchImmersiveKiosk=true on crop->kiosk, got switched=%v err=%v", switchedToKiosk, err)
	}
	if err := inst.Manager.EnsureAwake(ctx, "", ""); err != nil {
		t.Fatalf("wait re-wake after HotSwitchImmersiveKiosk: %v", err)
	}
	if cdpTracker.closeCalls.Load() <= closeBeforeKiosk {
		t.Fatal("expected CDP.CloseBrowser to flush cookies before stopping container for kiosk switch")
	}

	specKiosk, ok := dk.containerSpec(u1.ContainerName)
	if !ok {
		t.Fatalf("expected recreated kiosk container %s", u1.ContainerName)
	}
	if !hasEnvEntry(specKiosk.Env, "BROWSER_KIOSK=strict") || specKiosk.Labels[dockerctl.LabelKioskMode] != "true" {
		t.Fatalf("expected BROWSER_KIOSK=strict and LabelKioskMode=true for immersive+kiosk, got env=%v labels=%v", specKiosk.Env, specKiosk.Labels)
	}
	if len(specKiosk.Binds) == 0 || specKiosk.Binds[0] != wantConfigBind {
		t.Fatalf("kiosk recreate must preserve exact same /config bind %q, got %v", wantConfigBind, specKiosk.Binds)
	}
	if gotCookie, err := os.ReadFile(cookieMarker); err != nil || string(gotCookie) != "persistent-cookie-token" {
		t.Fatalf("kiosk recreate must preserve /config cookie file, err=%v got=%q", err, string(gotCookie))
	}
	dk.mu.Lock()
	createsInKiosk := dk.createCount[u1.ContainerName]
	removesInKiosk := dk.removeCount[u1.ContainerName]
	stopsInKiosk := dk.stopCount[u1.ContainerName]
	dk.mu.Unlock()
	if createsInKiosk != 2 || removesInKiosk != 1 || stopsInKiosk < 1 {
		t.Fatalf("expected 2 creates, 1 remove, >=1 stop after entering kiosk, got creates=%d removes=%d stops=%d", createsInKiosk, removesInKiosk, stopsInKiosk)
	}

	// Re-calling EnsureAwake in immersive+kiosk when already kiosk MUST NOT recreate again
	if _, err := pool.EnsureAwake(ctx, u1, store.UIModeImmersive, "", ""); err != nil {
		t.Fatalf("EnsureAwake steady immersive+kiosk: %v", err)
	}
	dk.mu.Lock()
	createsSteadyKiosk := dk.createCount[u1.ContainerName]
	dk.mu.Unlock()
	if createsSteadyKiosk != 2 {
		t.Fatalf("steady immersive+kiosk must not recreate container, got creates=%d", createsSteadyKiosk)
	}

	// 4. Leaving kiosk by switching workspace uiMode to standard (even though namespace policy is still kiosk):
	// standard mode requires wantKiosk=false, so EnsureAwake smoothly stops/removes/recreates with BROWSER_KIOSK=false while preserving /config!
	closeBeforeLeave := cdpTracker.closeCalls.Load()
	if _, err := pool.EnsureAwake(ctx, u1, store.UIModeStandard, "", ""); err != nil {
		t.Fatalf("EnsureAwake(kiosk->standard): %v", err)
	}
	if cdpTracker.closeCalls.Load() <= closeBeforeLeave {
		t.Fatal("expected CDP.CloseBrowser to flush cookies when leaving kiosk -> standard")
	}
	specStd, ok := dk.containerSpec(u1.ContainerName)
	if !ok {
		t.Fatalf("expected recreated standard container %s", u1.ContainerName)
	}
	if !hasEnvEntry(specStd.Env, "BROWSER_KIOSK=false") || specStd.Labels[dockerctl.LabelKioskMode] != "false" {
		t.Fatalf("expected BROWSER_KIOSK=false and LabelKioskMode=false after leaving kiosk -> standard, got env=%v labels=%v", specStd.Env, specStd.Labels)
	}
	if len(specStd.Binds) == 0 || specStd.Binds[0] != wantConfigBind {
		t.Fatalf("leaving kiosk must preserve exact same /config bind %q, got %v", wantConfigBind, specStd.Binds)
	}
	if gotCookie, err := os.ReadFile(cookieMarker); err != nil || string(gotCookie) != "persistent-cookie-token" {
		t.Fatalf("leaving kiosk must preserve /config cookie file, err=%v got=%q", err, string(gotCookie))
	}
	dk.mu.Lock()
	createsAfterLeave := dk.createCount[u1.ContainerName]
	removesAfterLeave := dk.removeCount[u1.ContainerName]
	dk.mu.Unlock()
	if createsAfterLeave != 3 || removesAfterLeave != 2 {
		t.Fatalf("expected 3 creates and 2 removes after leaving kiosk, got creates=%d removes=%d", createsAfterLeave, removesAfterLeave)
	}
}

type launcherTrackingPoolCDP struct {
	closeTrackingPoolCDP
	mu            sync.Mutex
	launcherAddr  string
	launcherToken string
}

func (c *launcherTrackingPoolCDP) SetAppLauncher(addr, token string) {
	c.mu.Lock()
	c.launcherAddr = addr
	c.launcherToken = token
	c.mu.Unlock()
}

func (c *launcherTrackingPoolCDP) getLauncher() (string, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.launcherAddr, c.launcherToken
}

func TestPoolManagerAppLauncherEnvTokenReconcileAndLegacyAppUpgrade(t *testing.T) {
	clk := newFakeClock()
	dk := newFakePoolDocker(clk.Now)

	hostRoot := t.TempDir()
	policyRoot := filepath.Join(hostRoot, "chrome-policy")
	dk.gatewayMounts = []dockerctl.MountPoint{
		{Type: "bind", Source: filepath.Join(hostRoot, "gateway"), Destination: "/data", RW: true},
		{Type: "bind", Source: filepath.Join(hostRoot, "init"), Destination: "/init-scripts", RW: false},
		{Type: "bind", Source: policyRoot, Destination: policyRoot, RW: true},
	}

	st, err := store.Open(store.Options{
		DataDir:       t.TempDir(),
		FlushInterval: time.Hour,
		Now:           clk.Now,
		DefaultSettings: store.RuntimeSettings{
			IdleTimeoutMin:    15,
			KeepAliveMaxMin:   360,
			MaxActiveBrowsers: 4,
			DefaultUIMode:     store.UIModeImmersive,
			ImmersiveMethod:   store.ImmersiveMethodFullscreen,
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		DataDir:           "/data",
		InitScriptsDir:    "/init-scripts",
		ChromePolicyDir:   policyRoot,
		HostDataDir:       hostRoot,
		HostPolicyDir:     policyRoot,
		GatewayContainer:  "ange-chrome-gateway",
		Driver:            config.DriverSelkies,
		PoolEnabled:       true,
		PoolNetwork:       "ange-chrome-net",
		MaxActiveBrowsers: 4,
		DefaultUIMode:     config.UIModeImmersive,
		CDPProxyPort:      9223,
		AppLauncherPort:   9224,
		StopTimeout:       20 * time.Second,
		WakingTimeout:     5 * time.Second,
		BrowserTemplate:   config.DefaultBrowserTemplateConfig(),
	}

	// Pre-seed a legacy running container WITHOUT APP_LAUNCHER_TOKEN (simulating pre-upgrade container)
	legacyID, _ := store.DeriveWorkspaceIdentity("open-box", "legacy_app_user")
	legacyCfgDir := store.HostConfigDir(hostRoot, legacyID)
	if err := os.MkdirAll(legacyCfgDir, 0o700); err != nil {
		t.Fatalf("MkdirAll legacyCfgDir: %v", err)
	}
	legacyCookie := filepath.Join(legacyCfgDir, "Cookies")
	if err := os.WriteFile(legacyCookie, []byte("legacy-cookie-session"), 0o600); err != nil {
		t.Fatalf("WriteFile legacyCookie: %v", err)
	}
	_, _ = dk.CreateContainer(context.Background(), dockerctl.CreateContainerSpec{
		Name:  legacyID.ContainerName,
		Image: "lscr.io/linuxserver/chrome:latest",
		Env:   []string{"BROWSER_KIOSK=false", "CDP_PROXY_PORT=9223"},
		Labels: map[string]string{
			dockerctl.LabelManaged:      "true",
			dockerctl.LabelWorkspaceKey: legacyID.WorkspaceKey,
			dockerctl.LabelNamespace:    legacyID.Namespace,
			dockerctl.LabelUserID:       legacyID.UserID,
			dockerctl.LabelSlug:         legacyID.Slug,
			dockerctl.LabelUIMode:       store.UIModeImmersive,
			dockerctl.LabelKioskMode:    "false",
			dockerctl.LabelPolicyDir:    store.PolicyDirName("open-box"),
		},
		Binds: []string{legacyCfgDir + ":/config"},
	})
	_ = dk.StartContainer(context.Background(), legacyID.ContainerName)

	var cdpMu sync.Mutex
	cdpMap := make(map[string]*launcherTrackingPoolCDP)
	newPool := func() *PoolManager {
		p, pErr := NewPoolManager(PoolOptions{
			Config:        cfg,
			Docker:        dk,
			Store:         st,
			ProbeInterval: 5 * time.Millisecond,
			IdleCheckTick: time.Hour,
			Now:           clk.Now,
			NewDriver: func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
				return &fakePoolDriver{docker: dk, containerName: containerName, upstreamAddr: upstreamAddr, cdpAddr: cdpAddr}, nil
			},
			NewCDP: func(containerName, _ string, _ bool) cdp.Inspector {
				cdpMu.Lock()
				defer cdpMu.Unlock()
				c := &launcherTrackingPoolCDP{}
				cdpMap[containerName] = c
				return c
			},
		})
		if pErr != nil {
			t.Fatalf("NewPoolManager: %v", pErr)
		}
		return p
	}

	pool1 := newPool()
	ctx := context.Background()
	if err := pool1.Reconcile(ctx); err != nil {
		t.Fatalf("pool1.Reconcile: %v", err)
	}

	// 1. Legacy container in fullscreen mode is NOT unnecessarily recreated on Reconcile
	dk.mu.Lock()
	if dk.removeCount[legacyID.ContainerName] != 0 || dk.createCount[legacyID.ContainerName] != 1 {
		dk.mu.Unlock()
		t.Fatalf("expected legacy fullscreen container untouched on Reconcile")
	}
	dk.mu.Unlock()

	// 2. Newly created container injects APP_LAUNCHER_PORT=9224 and unique 64-hex APP_LAUNCHER_TOKEN,
	// binds onto CDP client, and zero-recreates across fullscreen <-> crop <-> app <-> standard!
	modernID, _ := store.DeriveWorkspaceIdentity("ange-panel", "modern_app_user")
	instModern, err := pool1.EnsureAwake(ctx, modernID, store.UIModeImmersive, "", "")
	if err != nil {
		t.Fatalf("EnsureAwake modernID: %v", err)
	}
	specModern, ok := dk.containerSpec(modernID.ContainerName)
	if !ok {
		t.Fatalf("expected modern container %s", modernID.ContainerName)
	}
	gotPort, gotTok := extractAppLauncherEnv(specModern.Env, 0)
	if gotPort != 9224 || len(gotTok) != 64 {
		t.Fatalf("expected APP_LAUNCHER_PORT=9224 and 64-hex APP_LAUNCHER_TOKEN, got port=%d tokLen=%d", gotPort, len(gotTok))
	}
	cdpMu.Lock()
	modernCDP := cdpMap[modernID.ContainerName]
	cdpMu.Unlock()
	wantLauncherAddr := modernID.ContainerName + ":9224"
	if addr, tok := modernCDP.getLauncher(); addr != wantLauncherAddr || tok != gotTok {
		t.Fatalf("expected CDP SetAppLauncher(%q, 64-hex), got (%q, len=%d)", wantLauncherAddr, addr, len(tok))
	}

	// Switch ange-panel fullscreen -> app -> crop -> standard -> immersive(app): ZERO container recreations!
	for _, m := range []string{store.ImmersiveMethodApp, store.ImmersiveMethodCrop, store.ImmersiveMethodApp} {
		mCopy := m
		if _, _, err := st.UpdateAppPolicy("ange-panel", store.AppPolicy{ImmersiveMethod: &mCopy}, "admin", "127.0.0.1"); err != nil {
			t.Fatalf("UpdateAppPolicy(%s): %v", m, err)
		}
		switched, hErr := pool1.HotSwitchImmersiveKiosk(ctx, instModern)
		if hErr != nil || switched {
			t.Fatalf("expected zero recreate on modern container switching to %s, got switched=%v err=%v", m, switched, hErr)
		}
	}
	if _, err := pool1.EnsureAwake(ctx, modernID, store.UIModeStandard, "", ""); err != nil {
		t.Fatalf("EnsureAwake(standard): %v", err)
	}
	if _, err := pool1.EnsureAwake(ctx, modernID, store.UIModeImmersive, "", ""); err != nil {
		t.Fatalf("EnsureAwake(immersive+app): %v", err)
	}
	dk.mu.Lock()
	modernCreates := dk.createCount[modernID.ContainerName]
	modernRemoves := dk.removeCount[modernID.ContainerName]
	dk.mu.Unlock()
	if modernCreates != 1 || modernRemoves != 0 {
		t.Fatalf("expected 1 create and 0 removes across fullscreen/crop/app/standard on modern container, got creates=%d removes=%d", modernCreates, modernRemoves)
	}

	// 3. Simulate gateway restart: new PoolManager Reconcile MUST recover exact APP_LAUNCHER_TOKEN from InspectContainer Env without recreate!
	pool1.Close()
	pool2 := newPool()
	defer pool2.Close()
	if err := pool2.Reconcile(ctx); err != nil {
		t.Fatalf("pool2.Reconcile: %v", err)
	}
	instModern2, ok := pool2.Get(modernID.WorkspaceKey)
	if !ok {
		t.Fatalf("expected reconciled modern workspace")
	}
	recPort, recTok := instModern2.AppLauncherConfig()
	if recPort != 9224 || recTok != gotTok {
		t.Fatalf("Reconcile failed to recover APP_LAUNCHER_TOKEN from container Env: got port=%d tokLen=%d", recPort, len(recTok))
	}
	cdpMu.Lock()
	modernCDP2 := cdpMap[modernID.ContainerName]
	cdpMu.Unlock()
	if addr2, tok2 := modernCDP2.getLauncher(); addr2 != wantLauncherAddr || tok2 != gotTok {
		t.Fatalf("Reconcile failed to bind recovered token onto CDP client: got addr=%q tokMatch=%v", addr2, tok2 == gotTok)
	}
	dk.mu.Lock()
	if dk.createCount[modernID.ContainerName] != 1 {
		dk.mu.Unlock()
		t.Fatalf("Reconcile must not recreate modern container")
	}
	dk.mu.Unlock()

	// 4. Switching legacy token-less open-box container to immersiveMethod="app" triggers smooth recreate once (preserving /config),
	// injects APP_LAUNCHER_TOKEN, and subsequent switches are zero-recreate!
	instLegacy, ok := pool2.Get(legacyID.WorkspaceKey)
	if !ok {
		t.Fatalf("expected legacy workspace in pool2")
	}
	appMethod := store.ImmersiveMethodApp
	if _, _, err := st.UpdateAppPolicy("open-box", store.AppPolicy{ImmersiveMethod: &appMethod}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAppPolicy(open-box -> app): %v", err)
	}
	if !pool2.ContainerNeedsAppLauncherUpgrade(ctx, instLegacy) || !pool2.ContainerNeedsImmersiveRecreate(ctx, instLegacy) {
		t.Fatal("expected ContainerNeedsAppLauncherUpgrade=true for legacy token-less container in app mode")
	}
	cdpMu.Lock()
	legacyCDPBefore := cdpMap[legacyID.ContainerName]
	cdpMu.Unlock()

	switchedLegacy, err := pool2.HotSwitchImmersiveKiosk(ctx, instLegacy)
	if err != nil || !switchedLegacy {
		t.Fatalf("expected HotSwitchImmersiveKiosk=true for legacy app upgrade, got switched=%v err=%v", switchedLegacy, err)
	}
	if err := instLegacy.Manager.EnsureAwake(ctx, "", ""); err != nil {
		t.Fatalf("EnsureAwake legacy after upgrade: %v", err)
	}
	if legacyCDPBefore.closeCalls.Load() < 1 {
		t.Fatal("expected CDP.CloseBrowser cookie flush before stopping legacy container for app launcher upgrade")
	}
	if gotBytes, rErr := os.ReadFile(legacyCookie); rErr != nil || string(gotBytes) != "legacy-cookie-session" {
		t.Fatalf("legacy upgrade must preserve /config cookie file, err=%v data=%q", rErr, string(gotBytes))
	}
	upgradedPort, upgradedTok := instLegacy.AppLauncherConfig()
	if upgradedPort != 9224 || len(upgradedTok) != 64 {
		t.Fatalf("expected upgraded container to have port=9224 and 64-hex token, got port=%d len=%d", upgradedPort, len(upgradedTok))
	}
	if pool2.ContainerNeedsImmersiveRecreate(ctx, instLegacy) {
		t.Fatal("expected ContainerNeedsImmersiveRecreate=false after legacy container upgraded")
	}
}

func TestPoolManagerExtensionTemplatesMountRolesAndStandaloneSmoothUpgrade(t *testing.T) {
	clk := newFakeClock()
	dk := newFakePoolDocker(clk.Now)

	hostRoot := t.TempDir()
	policyRoot := filepath.Join(hostRoot, "chrome-policy")
	dk.gatewayMounts = []dockerctl.MountPoint{
		{Type: "bind", Source: filepath.Join(hostRoot, "gateway"), Destination: "/data", RW: true},
		{Type: "bind", Source: filepath.Join(hostRoot, "init"), Destination: "/init-scripts", RW: false},
		{Type: "bind", Source: policyRoot, Destination: policyRoot, RW: true},
	}

	st, err := store.Open(store.Options{
		DataDir:       t.TempDir(),
		FlushInterval: time.Hour,
		Now:           clk.Now,
		DefaultSettings: store.RuntimeSettings{
			IdleTimeoutMin:    15,
			KeepAliveMaxMin:   360,
			MaxActiveBrowsers: 4,
			DefaultUIMode:     store.UIModeImmersive,
			ImmersiveMethod:   store.ImmersiveMethodApp,
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		DataDir:           "/data",
		InitScriptsDir:    "/init-scripts",
		ChromePolicyDir:   policyRoot,
		HostDataDir:       hostRoot,
		HostPolicyDir:     policyRoot,
		GatewayContainer:  "ange-chrome-gateway",
		Driver:            config.DriverSelkies,
		PoolEnabled:       true,
		PoolNetwork:       "ange-chrome-net",
		MaxActiveBrowsers: 4,
		DefaultUIMode:     config.UIModeImmersive,
		CDPProxyPort:      9223,
		AppLauncherPort:   9224,
		StopTimeout:       20 * time.Second,
		WakingTimeout:     5 * time.Second,
		BrowserTemplate:   config.DefaultBrowserTemplateConfig(),
	}

	// Pre-seed a legacy standalone container AND a legacy user container without LabelExtTemplates.
	standaloneID := store.StandaloneWorkspace()
	standaloneCfgDir := store.HostConfigDir(hostRoot, standaloneID)
	if err := os.MkdirAll(standaloneCfgDir, 0o700); err != nil {
		t.Fatalf("MkdirAll standaloneCfgDir: %v", err)
	}
	standaloneCookie := filepath.Join(standaloneCfgDir, "Cookies")
	if err := os.WriteFile(standaloneCookie, []byte("admin-cookie-preserved"), 0o600); err != nil {
		t.Fatalf("WriteFile standaloneCookie: %v", err)
	}
	legacyTok := strings.Repeat("a", 64)
	_, _ = dk.CreateContainer(context.Background(), dockerctl.CreateContainerSpec{
		Name:  standaloneID.ContainerName,
		Image: "lscr.io/linuxserver/chrome:latest",
		Env: []string{
			"BROWSER_KIOSK=false",
			"CDP_PROXY_PORT=9223",
			"APP_LAUNCHER_PORT=9224",
			"APP_LAUNCHER_TOKEN=" + legacyTok,
		},
		Labels: map[string]string{
			dockerctl.LabelManaged:      "true",
			dockerctl.LabelWorkspaceKey: standaloneID.WorkspaceKey,
			dockerctl.LabelNamespace:    standaloneID.Namespace,
			dockerctl.LabelUserID:       standaloneID.UserID,
			dockerctl.LabelSlug:         standaloneID.Slug,
			dockerctl.LabelUIMode:       store.UIModeImmersive,
			dockerctl.LabelKioskMode:    "false",
			dockerctl.LabelPolicyDir:    store.PolicyDirName(store.StandaloneNamespace),
		},
		Binds: []string{standaloneCfgDir + ":/config"},
	})
	_ = dk.StartContainer(context.Background(), standaloneID.ContainerName)

	existingUserID, _ := store.DeriveWorkspaceIdentity("open-box", "existing_user")
	existingUserCfgDir := store.HostConfigDir(hostRoot, existingUserID)
	if err := os.MkdirAll(existingUserCfgDir, 0o700); err != nil {
		t.Fatalf("MkdirAll existingUserCfgDir: %v", err)
	}
	_, _ = dk.CreateContainer(context.Background(), dockerctl.CreateContainerSpec{
		Name:  existingUserID.ContainerName,
		Image: "lscr.io/linuxserver/chrome:latest",
		Env: []string{
			"BROWSER_KIOSK=false",
			"CDP_PROXY_PORT=9223",
			"APP_LAUNCHER_PORT=9224",
			"APP_LAUNCHER_TOKEN=" + legacyTok,
		},
		Labels: map[string]string{
			dockerctl.LabelManaged:      "true",
			dockerctl.LabelWorkspaceKey: existingUserID.WorkspaceKey,
			dockerctl.LabelNamespace:    existingUserID.Namespace,
			dockerctl.LabelUserID:       existingUserID.UserID,
			dockerctl.LabelSlug:         existingUserID.Slug,
			dockerctl.LabelUIMode:       store.UIModeImmersive,
			dockerctl.LabelKioskMode:    "false",
			dockerctl.LabelPolicyDir:    store.PolicyDirName("open-box"),
		},
		Binds: []string{existingUserCfgDir + ":/config"},
	})
	_ = dk.StartContainer(context.Background(), existingUserID.ContainerName)

	pool, err := NewPoolManager(PoolOptions{
		Config:        cfg,
		Docker:        dk,
		Store:         st,
		ProbeInterval: 5 * time.Millisecond,
		IdleCheckTick: time.Hour,
		Now:           clk.Now,
		NewDriver: func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
			return &fakePoolDriver{docker: dk, containerName: containerName, upstreamAddr: upstreamAddr, cdpAddr: cdpAddr}, nil
		},
		NewCDP: func(_, _ string, _ bool) cdp.Inspector {
			return &launcherTrackingPoolCDP{}
		},
	})
	if err != nil {
		t.Fatalf("NewPoolManager: %v", err)
	}

	ctx := context.Background()
	if err := pool.Reconcile(ctx); err != nil {
		t.Fatalf("pool.Reconcile: %v", err)
	}

	// Existing non-standalone user container MUST NOT be forcefully recreated during Reconcile.
	dk.mu.Lock()
	if dk.removeCount[existingUserID.ContainerName] != 0 || dk.createCount[existingUserID.ContainerName] != 1 {
		dk.mu.Unlock()
		t.Fatalf("non-standalone existing container must not be forcefully recreated, remove=%d create=%d",
			dk.removeCount[existingUserID.ContainerName], dk.createCount[existingUserID.ContainerName])
	}
	dk.mu.Unlock()

	// Wake standalone: must smoothly recreate once to mount RW extension-templates with role=source while preserving /config.
	standaloneInst, err := pool.GetOrCreate(standaloneID, store.UIModeImmersive)
	if err != nil {
		t.Fatalf("GetOrCreate(standalone): %v", err)
	}
	if err := standaloneInst.Manager.EnsureAwake(ctx, "", ""); err != nil {
		t.Fatalf("EnsureAwake(standalone): %v", err)
	}
	if gotCookie, rErr := os.ReadFile(standaloneCookie); rErr != nil || string(gotCookie) != "admin-cookie-preserved" {
		t.Fatalf("standalone smooth upgrade must preserve /config Cookies: err=%v got=%q", rErr, string(gotCookie))
	}

	wantExtTplHost := filepath.Join(hostRoot, "extension-templates")
	dk.mu.Lock()
	standaloneSpec := dk.containers[standaloneID.ContainerName].spec
	standaloneCreates := dk.createCount[standaloneID.ContainerName]
	dk.mu.Unlock()

	if standaloneCreates != 2 {
		t.Fatalf("expected standalone container recreated once (createCount=2), got %d", standaloneCreates)
	}
	if standaloneSpec.Labels[dockerctl.LabelExtTemplates] != "source" {
		t.Fatalf("standalone LabelExtTemplates = %q, want %q", standaloneSpec.Labels[dockerctl.LabelExtTemplates], "source")
	}
	if !sliceContains(standaloneSpec.Binds, wantExtTplHost+":/ange-ext-templates") {
		t.Fatalf("standalone Binds missing RW extension-templates mount: %v", standaloneSpec.Binds)
	}
	if !sliceContains(standaloneSpec.Env, "ANGE_EXT_TEMPLATE_ROLE=source") {
		t.Fatalf("standalone Env missing ANGE_EXT_TEMPLATE_ROLE=source: %v", standaloneSpec.Env)
	}

	// Provision a new normal user workspace: must get RO extension-templates mount and role=target.
	aliceID, _ := store.DeriveWorkspaceIdentity("open-box", "alice_new")
	aliceInst, err := pool.GetOrCreate(aliceID, store.UIModeImmersive)
	if err != nil {
		t.Fatalf("GetOrCreate(alice): %v", err)
	}
	if err := aliceInst.Manager.EnsureAwake(ctx, "", ""); err != nil {
		t.Fatalf("EnsureAwake(alice): %v", err)
	}

	dk.mu.Lock()
	aliceSpec := dk.containers[aliceID.ContainerName].spec
	dk.mu.Unlock()

	if aliceSpec.Labels[dockerctl.LabelExtTemplates] != "target" {
		t.Fatalf("alice LabelExtTemplates = %q, want %q", aliceSpec.Labels[dockerctl.LabelExtTemplates], "target")
	}
	if !sliceContains(aliceSpec.Binds, wantExtTplHost+":/ange-ext-templates:ro") {
		t.Fatalf("alice Binds missing RO extension-templates mount: %v", aliceSpec.Binds)
	}
	if !sliceContains(aliceSpec.Env, "ANGE_EXT_TEMPLATE_ROLE=target") {
		t.Fatalf("alice Env missing ANGE_EXT_TEMPLATE_ROLE=target: %v", aliceSpec.Env)
	}
}

func sliceContains(items []string, want string) bool {
	for _, it := range items {
		if it == want {
			return true
		}
	}
	return false
}
