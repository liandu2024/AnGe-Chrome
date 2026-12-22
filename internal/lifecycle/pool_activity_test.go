package lifecycle

import (
	"context"
	"errors"
	"fmt"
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
	dk := newFakePoolDocker(time.Now)
	def := store.DefaultRuntimeSettings()
	def.MaxActiveBrowsers = max
	st, err := store.Open(store.Options{DataDir: t.TempDir(), DefaultSettings: def})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{
		DataDir: "/data", InitScriptsDir: "/init-scripts", GatewayContainer: "ange-chrome-gateway",
		Driver: config.DriverSelkies, PoolEnabled: true, WakingTimeout: time.Second,
		BrowserTemplate: config.DefaultBrowserTemplateConfig(),
	}
	t.Helper()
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
