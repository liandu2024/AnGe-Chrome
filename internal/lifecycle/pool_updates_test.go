package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/store"
)

type imageAwarePoolDocker struct {
	*fakePoolDocker
	mu          sync.Mutex
	imageByCont map[string]string
	listErr     error
}

func newImageAwarePoolDocker(nowFn func() time.Time) *imageAwarePoolDocker {
	return &imageAwarePoolDocker{
		fakePoolDocker: newFakePoolDocker(nowFn),
		imageByCont:    make(map[string]string),
	}
}

func (d *imageAwarePoolDocker) setContainerImageID(name, imgID string) {
	d.mu.Lock()
	d.imageByCont[name] = imgID
	d.mu.Unlock()
}

func (d *imageAwarePoolDocker) setListErr(err error) {
	d.mu.Lock()
	d.listErr = err
	d.mu.Unlock()
}

func (d *imageAwarePoolDocker) InspectContainer(ctx context.Context, name string) (dockerctl.ContainerState, error) {
	st, err := d.fakePoolDocker.InspectContainer(ctx, name)
	if err != nil {
		return st, err
	}
	d.mu.Lock()
	st.ImageID = d.imageByCont[name]
	d.mu.Unlock()
	return st, nil
}

func (d *imageAwarePoolDocker) ListManagedContainers(ctx context.Context) ([]dockerctl.ManagedContainer, error) {
	d.mu.Lock()
	lErr := d.listErr
	d.mu.Unlock()
	if lErr != nil {
		return nil, lErr
	}
	list, err := d.fakePoolDocker.ListManagedContainers(ctx)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	for i := range list {
		list[i].ImageID = d.imageByCont[list[i].Name]
	}
	d.mu.Unlock()
	return list, nil
}

func TestWorkspaceImageSyncSummaryCountsOnlyRealManagedContainersAndIgnoresHistoricalRecords(t *testing.T) {
	clk := newFakeClock()
	dk := newImageAwarePoolDocker(clk.Now)

	oldImageID := "sha256:" + strings.Repeat("1", 64)
	newImageID := "sha256:" + strings.Repeat("2", 64)

	cfg := &config.Config{
		DataDir:           "/data",
		InitScriptsDir:    "/init-scripts",
		ChromePolicyDir:   "/chrome-policy",
		GatewayContainer:  "ange-chrome-gateway",
		Driver:            config.DriverSelkies,
		PoolEnabled:       true,
		PoolNetwork:       "ange-chrome-net",
		MaxActiveBrowsers: 6,
		DefaultUIMode:     config.UIModeStandard,
		CDPProxyPort:      9223,
		IdleTimeout:       15 * time.Minute,
		DisconnectGrace:   120 * time.Second,
		StopTimeout:       5 * time.Second,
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
			MaxActiveBrowsers: 6,
			DefaultUIMode:     store.UIModeStandard,
		},
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Seed 40 historical persisted workspace records in state.json with ZERO Docker containers on host.
	for i := 1; i <= 40; i++ {
		wsID, dErr := store.DeriveWorkspaceIdentity("ange-panel", fmt.Sprintf("hist_user_%02d", i))
		if dErr != nil {
			t.Fatalf("DeriveWorkspaceIdentity #%d: %v", i, dErr)
		}
		if _, eErr := st.EnsureWorkspace(wsID, store.UIModeStandard); eErr != nil {
			t.Fatalf("EnsureWorkspace #%d: %v", i, eErr)
		}
	}
	if got := len(st.ListWorkspaces()); got != 40 {
		t.Fatalf("expected 40 persisted workspace records, got %d", got)
	}

	pool, err := NewPoolManager(PoolOptions{
		Config:        cfg,
		Docker:        dk,
		Store:         st,
		ProbeInterval: 5 * time.Millisecond,
		IdleCheckTick: time.Hour,
		Now:           clk.Now,
		NewDriver: func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
			return &fakePoolDriver{
				docker:        dk.fakePoolDocker,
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
	pool.SetTargetBrowserImageID(newImageID)

	// 1. With 40 persisted records and 0 real containers, Total and UpToDate MUST be 0 (never 40 / 40!).
	sumEmpty := pool.WorkspaceImageSyncSummary(ctx, newImageID)
	if sumEmpty.Total != 0 || sumEmpty.UpToDate != 0 || sumEmpty.PendingSleep != 0 || sumEmpty.ActiveUsingOld != 0 {
		t.Fatalf("expected 0/0 with 40 historical containerless records, got %+v", sumEmpty)
	}

	// 2. Provision 3 real managed containers:
	//    - wsNew: running on newImageID
	//    - wsIdleOld: running idle (ActiveWS == 0) on oldImageID
	//    - wsActiveOld: running active (ActiveWS == 1) on oldImageID
	wsNew, _ := store.DeriveWorkspaceIdentity("ange-panel", "hist_user_01")
	if _, err := pool.EnsureAwake(ctx, wsNew, store.UIModeStandard, "", ""); err != nil {
		t.Fatalf("EnsureAwake wsNew: %v", err)
	}
	dk.setContainerImageID(wsNew.ContainerName, newImageID)

	wsIdleOld, _ := store.DeriveWorkspaceIdentity("ange-panel", "hist_user_02")
	if _, err := pool.EnsureAwake(ctx, wsIdleOld, store.UIModeStandard, "", ""); err != nil {
		t.Fatalf("EnsureAwake wsIdleOld: %v", err)
	}
	dk.setContainerImageID(wsIdleOld.ContainerName, oldImageID)

	wsActiveOld, _ := store.DeriveWorkspaceIdentity("ange-panel", "hist_user_03")
	instActiveOld, err := pool.EnsureAwake(ctx, wsActiveOld, store.UIModeStandard, "", "")
	if err != nil {
		t.Fatalf("EnsureAwake wsActiveOld: %v", err)
	}
	instActiveOld.Manager.OnWSOpen()
	dk.setContainerImageID(wsActiveOld.ContainerName, oldImageID)

	sumBefore := pool.WorkspaceImageSyncSummary(ctx, newImageID)
	if sumBefore.Total != 3 || sumBefore.UpToDate != 1 || sumBefore.PendingSleep != 2 || sumBefore.ActiveUsingOld != 1 {
		t.Fatalf("unexpected WorkspaceImageSyncSummary before reconcile: %+v (want Total=3 UpToDate=1 PendingSleep=2 ActiveUsingOld=1)", sumBefore)
	}

	// 3. ReconcileImageUpdate removes idle old container (wsIdleOld), protects active old container (wsActiveOld),
	//    and never counts the 37 containerless historical workspace records!
	recSum := pool.ReconcileImageUpdate(ctx, newImageID)
	if recSum.ReconciledIdle != 1 || recSum.Total != 2 || recSum.UpToDate != 1 || recSum.PendingSleep != 1 || recSum.ActiveUsingOld != 1 {
		t.Fatalf("unexpected ReconcileImageUpdate summary: %+v (want Total=2 UpToDate=1 PendingSleep=1 ActiveUsingOld=1 ReconciledIdle=1)", recSum)
	}

	sumAfter := pool.WorkspaceImageSyncSummary(ctx, newImageID)
	if sumAfter.Total != 2 || sumAfter.UpToDate != 1 || sumAfter.PendingSleep != 1 || sumAfter.ActiveUsingOld != 1 {
		t.Fatalf("unexpected WorkspaceImageSyncSummary after reconcile: %+v", sumAfter)
	}

	// 4. Fallback when ListManagedContainers fails: counts only running in-memory instances (2), never the 38 sleeping/historical ones!
	dk.setListErr(errors.New("socket-proxy list temporarily unavailable"))
	sumFallback := pool.WorkspaceImageSyncSummary(ctx, newImageID)
	if sumFallback.Total != 2 || sumFallback.UpToDate != 1 || sumFallback.PendingSleep != 1 || sumFallback.ActiveUsingOld != 1 {
		t.Fatalf("unexpected fallback WorkspaceImageSyncSummary: %+v (want Total=2 UpToDate=1 PendingSleep=1 ActiveUsingOld=1)", sumFallback)
	}
}

type failingPoolDocker struct {
	*fakePoolDocker
	inspectErr, stopErr, removeErr error
}

func (d *failingPoolDocker) InspectContainer(ctx context.Context, name string) (dockerctl.ContainerState, error) {
	if d.inspectErr != nil && store.IsValidManagedContainerName(name) {
		return dockerctl.ContainerState{}, d.inspectErr
	}
	st, err := d.fakePoolDocker.InspectContainer(ctx, name)
	st.ImageID = "old"
	return st, err
}

func (d *failingPoolDocker) ListManagedContainers(ctx context.Context) ([]dockerctl.ManagedContainer, error) {
	list, err := d.fakePoolDocker.ListManagedContainers(ctx)
	for i := range list {
		list[i].ImageID = "old"
	}
	return list, err
}

func (d *failingPoolDocker) StopContainer(ctx context.Context, name string, sec int) error {
	if d.stopErr != nil {
		return d.stopErr
	}
	return d.fakePoolDocker.StopContainer(ctx, name, sec)
}

func (d *failingPoolDocker) RemoveContainer(ctx context.Context, name string, force bool) error {
	if d.removeErr != nil {
		return d.removeErr
	}
	return d.fakePoolDocker.RemoveContainer(ctx, name, force)
}

func TestReconcileNeverReplacesUnverifiedOrUnstoppableContainer(t *testing.T) {
	for _, stage := range []string{"inspect", "stop"} {
		t.Run(stage, func(t *testing.T) {
			p, dk, _ := newActivityTestPool(t, 1)
			ctx := context.Background()
			id, _ := store.DeriveWorkspaceIdentity("app", "legacy")
			spec := p.BuildContainerSpec(id, store.UIModeImmersive)
			spec.Labels[dockerctl.LabelInitHash] = "legacy"
			if _, err := dk.CreateContainer(ctx, spec); err != nil {
				t.Fatal(err)
			}
			if err := dk.StartContainer(ctx, id.ContainerName); err != nil {
				t.Fatal(err)
			}
			failure := errors.New(stage + " failed")
			d := &failingPoolDocker{fakePoolDocker: dk}
			if stage == "inspect" {
				d.inspectErr = failure
			} else {
				d.stopErr = failure
			}
			p.docker = d
			if err := p.Reconcile(ctx); !errors.Is(err, failure) {
				t.Errorf("ignored %s failure: %v", stage, err)
			}
			dk.mu.Lock()
			defer dk.mu.Unlock()
			if dk.stopCount[id.ContainerName] != 0 || dk.removeCount[id.ContainerName] != 0 || dk.createCount[id.ContainerName] != 1 {
				t.Errorf("replaced container despite %s failure", stage)
			}
		})
	}
}

func TestImageReconcileRetainsUnverifiedContainersAndMetadata(t *testing.T) {
	for _, stage := range []string{"inspect", "remove", "idle-remove", "success"} {
		t.Run(stage, func(t *testing.T) {
			p, dk, _ := newActivityTestPool(t, 1)
			ctx := context.Background()
			d := &failingPoolDocker{fakePoolDocker: dk}
			p.docker = d
			id, _ := store.DeriveWorkspaceIdentity("app", "existing")
			inst, err := p.EnsureAwake(ctx, id, store.UIModeStandard, "", "")
			if err != nil {
				t.Fatal(err)
			}
			if stage != "idle-remove" {
				if _, err := inst.Manager.SleepNow(ctx); err != nil {
					t.Fatal(err)
				}
			}
			_, token := inst.AppLauncherConfig()
			if stage == "inspect" {
				d.inspectErr = errors.New("inspect failed")
			} else if stage != "success" {
				d.removeErr = errors.New("remove failed")
			}
			got := p.ReconcileImageUpdate(ctx, "new")
			_, stillExists := dk.containerSpec(id.ContainerName)
			exists, _ := inst.containerMeta()
			_, after := inst.AppLauncherConfig()
			if stage == "success" {
				if stillExists || exists || after != "" || got.ReconciledIdle != 1 {
					t.Fatalf("sleeping old container not recycled: %+v", got)
				}
				return
			}
			if !stillExists || !exists || after != token || got.PendingSleep != 1 || got.ReconciledIdle != 0 {
				t.Fatalf("%s failure lost container metadata. remains=%v tracked=%v tokenKept=%v summary=%+v", stage, stillExists, exists, after == token, got)
			}
		})
	}
}
