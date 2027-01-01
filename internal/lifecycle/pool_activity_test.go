package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/initscripts"
	"ange-chrome/internal/store"
)

func TestConcurrentKeepAliveLimitUpdates(t *testing.T) {
	m := NewManager(nil, nil, nil, Options{IdleCheckTick: time.Hour})
	defer m.Close()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 1; i < 2000; i++ {
			m.UpdateRuntimeConfig(time.Minute, time.Minute, 1+i%5)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 1; i < 2000; i++ {
			if _, err := m.SetKeepAlive(1); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	wg.Wait()
}

type delayedMountDocker struct {
	*fakePoolDocker
	ready bool
}

func (d *delayedMountDocker) InspectContainer(ctx context.Context, name string) (dockerctl.ContainerState, error) {
	if !d.ready {
		return dockerctl.ContainerState{}, errors.New("docker not ready at startup")
	}
	return d.fakePoolDocker.InspectContainer(ctx, name)
}

func TestResolveHostMountsRetriesFailedInspection(t *testing.T) {
	dir := t.TempDir()
	_, _, err := initscripts.SyncToDir(filepath.Join(dir, "init"))
	if err != nil {
		t.Fatal(err)
	}
	dk := &delayedMountDocker{fakePoolDocker: newFakePoolDocker(time.Now)}
	dk.gatewayMounts[0].Destination = dir
	cfg := &config.Config{DataDir: dir, FontsDir: "/fonts", InitScriptsDir: "/init-scripts", ChromePolicyDir: "/chrome-policy", GatewayContainer: "ange-chrome-gateway"}
	st, err := store.Open(store.Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p, err := NewPoolManager(PoolOptions{Config: cfg, Store: st, Docker: dk})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx := context.Background()
	if err := p.ResolveHostMounts(ctx); err == nil {
		t.Fatal("expected temp error")
	}
	if p.HostInitDir() != "" || p.HostDataDir() != "" {
		t.Fatal("failed gateway lookup must not populate the mount cache")
	}
	dk.ready = true
	if err := p.ResolveHostMounts(ctx); err != nil {
		t.Fatal(err)
	}
	spec := p.BuildContainerSpec(store.StandaloneWorkspace(), store.UIModeStandard)
	if !strings.HasPrefix(spec.Binds[0], "/srv/ange-chrome/data/") || p.HostInitDir() != "/srv/ange-chrome/data/gateway/init" {
		t.Errorf("wrong host mounts after recovery. profile=%s init=%s", spec.Binds[0], p.HostInitDir())
	}
}

func TestNativeGatewayUsesExplicitLocalPaths(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.LoadFromLookup(func(key string) (string, bool) {
		switch key {
		case "ANGE_CHROME_GATEWAY_CONTAINER":
			return "", true
		case "ANGE_CHROME_DATA_DIR":
			return filepath.Join(dir, "gateway"), true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(store.Options{DataDir: cfg.DataDir})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	dk := &delayedMountDocker{fakePoolDocker: newFakePoolDocker(time.Now)}
	p, err := NewPoolManager(PoolOptions{Config: cfg, Store: st, Docker: dk})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.ResolveHostMounts(context.Background()); err != nil || p.HostDataDir() != dir {
		t.Fatalf("local host path=%s err=%v", p.HostDataDir(), err)
	}
}

func newActivityTestPool(t *testing.T, max int) (*PoolManager, *fakePoolDocker, *store.Store) {
	t.Helper()
	return newActivityTestPoolAt(t, max, t.TempDir())
}

func newActivityTestPoolAt(t *testing.T, max int, dir string) (*PoolManager, *fakePoolDocker, *store.Store) {
	t.Helper()
	dk := newFakePoolDocker(time.Now)
	def := store.DefaultRuntimeSettings()
	def.MaxActiveBrowsers = max
	st, err := store.Open(store.Options{DataDir: dir, DefaultSettings: def})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{
		DataDir: "/data", InitScriptsDir: "/init-scripts", GatewayContainer: "ange-chrome-gateway",
		Driver: config.DriverSelkies, PoolEnabled: true, WakingTimeout: time.Second,
		BrowserTemplate: config.DefaultBrowserTemplateConfig(),
	}
	p, err := NewPoolManager(PoolOptions{
		Config: cfg, Store: st, Docker: dk, IdleCheckTick: time.Hour,
		NewDriver: func(name, stream, cdpAddr string) (driver.BrowserDriver, error) {
			return &fakePoolDriver{docker: dk, containerName: name, upstreamAddr: stream, cdpAddr: cdpAddr}, nil
		},
		NewCDP: func(_, _ string, _ bool) cdp.Inspector { return fakePoolCDP{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p, dk, st
}

func TestActiveSessionDefersStyleChangeOnReopen(t *testing.T) {
	p, dk, st := newActivityTestPool(t, 2)
	id, _ := store.DeriveWorkspaceIdentity("appa", "user1")
	ctx := context.Background()
	inst, err := p.EnsureAwake(ctx, id, store.UIModeStandard, "", "")
	if err != nil {
		t.Fatal(err)
	}
	inst.Manager.OnWSOpen()
	rt := st.GetSettings()
	rt.ScrollbarStyle = store.ScrollbarStyleClassic
	if _, err = st.UpdateSettings(rt, ""); err != nil {
		t.Fatal(err)
	}
	if n, a := p.ReconcileRuntimeContainersForNamespaces(ctx); n != 0 || a != 1 {
		t.Fatalf("unexpected reconcile %d %d", n, a)
	}
	if _, err := p.EnsureAwake(ctx, id, store.UIModeStandard, "", ""); err != nil {
		t.Fatal(err)
	}
	dk.mu.Lock()
	stops, creates := dk.stopCount[id.ContainerName], dk.createCount[id.ContainerName]
	dk.mu.Unlock()
	if stops != 0 || creates != 1 {
		t.Fatalf("active browser restarted, stop=%d create=%d", stops, creates)
	}
	inst.Manager.OnWSClose()
	if _, err := inst.Manager.SleepNow(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := p.EnsureAwake(ctx, id, store.UIModeStandard, "", ""); err != nil {
		t.Fatal(err)
	}
	spec, ok := dk.containerSpec(id.ContainerName)
	if !ok || spec.Labels[dockerctl.LabelScrollbarStyle] != store.ScrollbarStyleClassic {
		t.Fatal("new style not applied after sleep")
	}
}

func TestPoolSynchronousWakeCannotRestartAfterSleep(t *testing.T) {
	p, dk, _ := newActivityTestPool(t, 2)
	id, _ := store.DeriveWorkspaceIdentity("appa", "user2")
	ctx := context.Background()
	for i := 0; i < 80; i++ {
		inst, err := p.EnsureAwake(ctx, id, store.UIModeStandard, fmt.Sprint("wake", i), "")
		if err != nil {
			t.Fatal(err)
		}
		state, err := inst.Manager.SleepNow(ctx)
		if err != nil || state != StateSleeping {
			t.Fatal(state, err)
		}
		time.Sleep(2 * time.Millisecond)
		st, err := dk.InspectContainer(ctx, id.ContainerName)
		if err != nil {
			t.Fatal(err)
		}
		if st.Running || inst.Manager.State() != StateSleeping {
			dk.mu.Lock()
			defer dk.mu.Unlock()
			t.Fatalf("SleepNow returned SLEEPING, current=%s running=%t, %d starts vs %d stops on loop %d", inst.Manager.State(), st.Running, dk.startCount[id.ContainerName], dk.stopCount[id.ContainerName], i)
		}
	}
}

func TestLRUHonorsKeepAliveUntilCleared(t *testing.T) {
	p, _, _ := newActivityTestPool(t, 1)
	ctx := context.Background()
	a, _ := store.DeriveWorkspaceIdentity("appa", "worker")
	b, _ := store.DeriveWorkspaceIdentity("appa", "visitor")
	inst, err := p.EnsureAwake(ctx, a, store.UIModeStandard, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inst.Manager.SetKeepAlive(30); err != nil {
		t.Fatal(err)
	}
	_, err = p.EnsureAwake(ctx, b, store.UIModeStandard, "", "")
	var capacity *CapacityReachedError
	if !errors.As(err, &capacity) || inst.Manager.State() != StateReady || inst.Manager.Status().KeepAliveUntil == nil {
		t.Fatalf("protected workspace evicted or wrong error: state=%s err=%v", inst.Manager.State(), err)
	}
	if _, err := inst.Manager.SetKeepAlive(0); err != nil {
		t.Fatal(err)
	}
	if _, err := p.EnsureAwake(ctx, b, store.UIModeStandard, "", ""); err != nil {
		t.Fatal(err)
	}
	if inst.Manager.State() != StateSleeping {
		t.Fatal("cleared workspace was not evicted")
	}
}

func TestAutomaticCleanupRechecksUsageBeforeDraining(t *testing.T) {
	p, _, _ := newActivityTestPool(t, 1)
	ctx := context.Background()
	id, _ := store.DeriveWorkspaceIdentity("app", "active")
	inst, err := p.EnsureAwake(ctx, id, store.UIModeStandard, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if inst.Manager.inUse() {
		t.Fatal("expected an idle candidate")
	}
	release := inst.Manager.BeginTask()
	defer release()
	if err := p.cleanupWorkspaceContainer(ctx, id, true); !errors.Is(err, errWorkspaceBusy) {
		t.Fatalf("automatic removal ignored new activity: %v", err)
	}
	if inst.Manager.State() != StateReady {
		t.Fatal("active task lost its browser")
	}
}

type heldNavigation struct {
	fakePoolCDP
	entered chan struct{}
	proceed chan struct{}
}

func (n *heldNavigation) Navigate(ctx context.Context, targetURL string) error {
	close(n.entered)
	select {
	case <-n.proceed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestLRUProtectsInFlightWakeNavigation(t *testing.T) {
	for _, async := range []bool{false, true} {
		t.Run(fmt.Sprintf("async=%v", async), func(t *testing.T) {
			p, _, _ := newActivityTestPool(t, 1)
			nav := &heldNavigation{entered: make(chan struct{}), proceed: make(chan struct{})}
			p.opts.NewCDP = func(_, _ string, _ bool) cdp.Inspector { return nav }
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			id, _ := store.DeriveWorkspaceIdentity("app", "navigating")
			other, _ := store.DeriveWorkspaceIdentity("app", "visitor")
			finished := make(chan error, 1)
			go func() {
				if async {
					_, _, _, err := p.TriggerWake(ctx, id, store.UIModeStandard, "nav", "https://example.org")
					finished <- err
				} else {
					_, err := p.EnsureAwake(ctx, id, store.UIModeStandard, "nav", "https://example.org")
					finished <- err
				}
			}()
			select {
			case <-nav.entered:
			case <-ctx.Done():
				t.Fatal("navigation did not start")
			}
			inst, _ := p.Get(id.WorkspaceKey)
			_, ch, unsub := inst.Manager.SubscribeWake("nav")
			defer unsub()
			_, err := p.EnsureAwake(ctx, other, store.UIModeStandard, "", "")
			close(nav.proceed)
			if navErr := <-finished; navErr != nil {
				t.Fatal(navErr)
			}
			select {
			case ev := <-ch:
				if ev.Stage != StageReady {
					t.Fatalf("navigation error: %+v", ev)
				}
			case <-ctx.Done():
				t.Fatal("navigation did not finish")
			}
			var full *CapacityReachedError
			if !errors.As(err, &full) || inst.Manager.State() != StateReady {
				t.Fatalf("workspace evicted during navigation: state=%s err=%v", inst.Manager.State(), err)
			}
		})
	}
}

type unavailableInspectDocker struct {
	*fakePoolDocker
	name string
	err  error
}

func (d *unavailableInspectDocker) InspectContainer(ctx context.Context, name string) (dockerctl.ContainerState, error) {
	if d.name == name {
		return dockerctl.ContainerState{}, d.err
	}
	return d.fakePoolDocker.InspectContainer(ctx, name)
}

func TestSleepAndCapacityRetainUnverifiedContainer(t *testing.T) {
	p, dk, _ := newActivityTestPool(t, 1)
	ctx := context.Background()
	id, _ := store.DeriveWorkspaceIdentity("app", "first")
	next, _ := store.DeriveWorkspaceIdentity("app", "second")
	fault := &unavailableInspectDocker{dk, id.ContainerName, errors.New("inspection unavailable")}
	p.docker = fault
	inst, err := p.GetOrCreate(id, store.UIModeStandard)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inst.Manager.SleepNow(ctx); !errors.Is(err, fault.err) {
		t.Errorf("cached sleep suppressed inspection failure: %v", err)
	}
	if err := inst.Manager.SyncState(ctx); !errors.Is(err, fault.err) {
		t.Fatal(err)
	}
	if _, err := p.EnsureAwake(ctx, next, store.UIModeStandard, "", ""); err == nil || inst.Manager.State() != StateError {
		t.Errorf("unverified workspace freed a seat: state=%s err=%v", inst.Manager.State(), err)
	}
}

type failedNavigation struct {
	fakePoolCDP
	entered chan struct{}
	proceed chan struct{}
}

func (n *failedNavigation) Navigate(context.Context, string) error {
	select {
	case <-n.entered:
		return errors.New("unexpected navigation retry")
	default:
		close(n.entered)
	}
	<-n.proceed
	return errors.New("browser closed")
}

func TestFailedNavigationDoesNotUndoSleepOrDeletion(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(fmt.Sprintf("delete=%v", remove), func(t *testing.T) {
			p, dk, _ := newActivityTestPool(t, 1)
			nav := &failedNavigation{entered: make(chan struct{}), proceed: make(chan struct{})}
			p.opts.NewCDP = func(_, _ string, _ bool) cdp.Inspector { return nav }
			id, _ := store.DeriveWorkspaceIdentity("app", "navigating")
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			finished := make(chan error, 1)
			go func() {
				_, err := p.EnsureAwake(ctx, id, store.UIModeStandard, "nav", "https://example.org")
				finished <- err
			}()
			select {
			case <-nav.entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			inst, _ := p.Get(id.WorkspaceKey)
			var err error
			if remove {
				err = p.DeleteWorkspaceAndRecord(ctx, id, "", "removed")
			} else {
				_, err = inst.Manager.SleepNow(ctx)
			}
			close(nav.proceed)
			navErr := <-finished
			if err != nil || navErr == nil {
				t.Fatalf("sleep/delete err=%v, navigation err=%v", err, navErr)
			}
			st, _ := dk.InspectContainer(ctx, id.ContainerName)
			if st.Running || inst.Manager.State() != StateSleeping || (remove && st.ID != "") {
				t.Fatalf("stale navigation recovered stopped workspace: exists=%v running=%v state=%s", st.ID != "", st.Running, inst.Manager.State())
			}
		})
	}
}

func TestDisabledIdleTimerReloadKeepsExplicitLRULock(t *testing.T) {
	p, _, st := newActivityTestPool(t, 1)
	ctx := context.Background()
	id, _ := store.DeriveWorkspaceIdentity("app", "current")
	other, _ := store.DeriveWorkspaceIdentity("app", "another")
	inst, err := p.EnsureAwake(ctx, id, store.UIModeStandard, "", "")
	if err != nil {
		t.Fatal(err)
	}
	rt := st.GetSettings()
	rt.IdleTimeoutMin = 0
	if _, err = st.UpdateSettings(rt, ""); err != nil {
		t.Fatal(err)
	}
	p.UpdateRuntimeSettings(rt)
	if _, err = inst.Manager.SetKeepAlive(30); err != nil {
		t.Fatal(err)
	}
	p.UpdateRuntimeSettings(rt)
	_, err = p.EnsureAwake(ctx, other, store.UIModeStandard, "", "")
	var busy *CapacityReachedError
	if !errors.As(err, &busy) || inst.Manager.Status().KeepAliveUntil == nil {
		t.Fatalf("settings refresh lost keepalive: state=%v,err=%v", inst.Manager.State(), err)
	}
}

func TestOverlayMergesExtraChromeFeatures(t *testing.T) {
	p, _, _ := newActivityTestPool(t, 1)
	for extra, want := range map[string]string{
		"--enable-features=VaapiVideoDecoder --foo":                   "--enable-features=VaapiVideoDecoder,OverlayScrollbar --foo",
		"--enable-features=OverlayScrollbarFlashAfterAnyScrollUpdate": "--enable-features=OverlayScrollbarFlashAfterAnyScrollUpdate,OverlayScrollbar",
		"--disable-features=OverlayScrollbar":                         "--disable-features=OverlayScrollbar",
		"--enable-features=OverlayScrollbar,VaapiVideoDecoder":        "--enable-features=OverlayScrollbar,VaapiVideoDecoder",
	} {
		p.cfg.BrowserTemplate.ExtraChromeFlags = extra
		spec := p.BuildContainerSpec(store.StandaloneWorkspace(), store.UIModeStandard)
		for _, kv := range spec.Env {
			if strings.HasPrefix(kv, "CHROME_CLI=") && !strings.HasSuffix(kv, " "+want) {
				t.Errorf("extra %q expected suffix %q, got %q", extra, want, kv)
			}
		}
	}
}

func TestDeleteWorkspaceAndRecordStorageFailureCanRetry(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, "gateway")
	p, dk, st := newActivityTestPoolAt(t, 1, dir)
	dk.gatewayMounts[0].Source = dir
	failure := errors.New("docker remove failed")
	d := &failingPoolDocker{fakePoolDocker: dk, removeErr: failure}
	p.docker = d
	id, _ := store.DeriveWorkspaceIdentity("app", "retry")
	if _, err := p.EnsureAwake(ctx, id, store.UIModeStandard, "", ""); err != nil {
		t.Fatal(err)
	}
	rec, ok := st.GetWorkspace(id.WorkspaceKey)
	if !ok {
		t.Fatal("missing workspace record")
	}
	profile := store.HostConfigDir(p.HostDataDir(), id)
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(profile, "Cookies")
	if err := os.WriteFile(marker, []byte("preserved"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Docker failures must leave the record intact and are not partial commits.
	remove := func() error { return p.DeleteWorkspaceAndRecord(ctx, id, "", "test") }
	if err := remove(); !errors.Is(err, failure) || errors.Is(err, ErrWorkspaceRecordDeleteFailed) {
		t.Fatalf("misclassified Docker failure: %v", err)
	}
	if got, ok := st.GetWorkspace(id.WorkspaceKey); !ok || got != rec {
		t.Fatal("record removed before Docker cleanup succeeded")
	}
	if _, ok := dk.containerSpec(id.ContainerName); !ok {
		t.Fatal("container vanished after failed removal")
	}
	d.removeErr = nil

	// Simulate loss of the writable state mount after Docker becomes available.
	if err := os.Rename(dir, dir+".offline"); err != nil {
		t.Fatal(err)
	}
	err := remove()
	if restoreErr := os.Rename(dir+".offline", dir); restoreErr != nil {
		t.Fatal(restoreErr)
	}
	if !errors.Is(err, ErrWorkspaceRecordDeleteFailed) || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing partial commit status or storage cause: %v", err)
	}
	if got, ok := st.GetWorkspace(id.WorkspaceKey); !ok || got != rec {
		t.Fatal("record lost after failed persistence")
	}
	if _, ok := dk.containerSpec(id.ContainerName); ok {
		t.Fatal("Docker cleanup did not finish")
	}
	if _, ok := p.Get(id.WorkspaceKey); ok {
		t.Fatal("removed runtime is still registered")
	}
	if err := remove(); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.GetWorkspace(id.WorkspaceKey); ok {
		t.Fatal("retry did not delete the record")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(store.Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, ok := reopened.GetWorkspace(id.WorkspaceKey); ok {
		t.Fatal("deleted record returned after reopening the store")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "preserved" {
		t.Fatalf("browser profile lost: %v", err)
	}
}
