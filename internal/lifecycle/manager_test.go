package lifecycle

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ange-chrome/internal/dockerctl"
)

type fakeDocker struct {
	mu            sync.Mutex
	running       bool
	startedAt     time.Time
	netnsOrphaned bool
	cdpDead       bool
	nowFn         func() time.Time
	startCalls    atomic.Int32
	stopCalls     atomic.Int32
	startDelay    time.Duration
	startErr      error
}

func (f *fakeDocker) Ping(ctx context.Context) error { return nil }

func (f *fakeDocker) InspectContainer(ctx context.Context, name string) (dockerctl.ContainerState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	status := "exited"
	if f.running {
		status = "running"
	}
	return dockerctl.ContainerState{Running: f.running, Status: status, StartedAt: f.startedAt}, nil
}

func (f *fakeDocker) StartContainer(ctx context.Context, name string) error {
	f.startCalls.Add(1)
	if f.startDelay > 0 {
		time.Sleep(f.startDelay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return f.startErr
	}
	if !f.running {
		f.running = true
		f.netnsOrphaned = false
		f.cdpDead = false
		if f.nowFn != nil {
			f.startedAt = f.nowFn()
		} else {
			f.startedAt = time.Now()
		}
	}
	return nil
}

func (f *fakeDocker) StopContainer(ctx context.Context, name string, timeoutSec int) error {
	f.stopCalls.Add(1)
	f.mu.Lock()
	f.running = false
	f.netnsOrphaned = false
	f.cdpDead = false
	f.mu.Unlock()
	return nil
}

type fakeDriver struct {
	docker *fakeDocker
}

func (d *fakeDriver) Name() string                         { return "selkies" }
func (d *fakeDriver) UpstreamScheme() string               { return "http" }
func (d *fakeDriver) UpstreamAddr() string                 { return "127.0.0.1:3000" }
func (d *fakeDriver) CDPAddr() string                      { return "127.0.0.1:9222" }
func (d *fakeDriver) InjectUpstreamAuth(req *http.Request) {}
func (d *fakeDriver) IsActiveStreamPath(r *http.Request) bool {
	return true
}
func (d *fakeDriver) HealthCheck(ctx context.Context) error {
	st, _ := d.docker.InspectContainer(ctx, "ange-chrome-browser")
	if !st.Running {
		return errors.New("not running")
	}
	d.docker.mu.Lock()
	orphaned := d.docker.netnsOrphaned
	d.docker.mu.Unlock()
	if orphaned {
		return errors.New("connect: connection refused (orphaned netns)")
	}
	return nil
}
func (d *fakeDriver) CDPReady(ctx context.Context) error {
	if err := d.HealthCheck(ctx); err != nil {
		return err
	}
	d.docker.mu.Lock()
	dead := d.docker.cdpDead
	d.docker.mu.Unlock()
	if dead {
		return errors.New("dial tcp 127.0.0.1:9222: connect: connection refused")
	}
	return nil
}

type fakeCDP struct {
	mu        sync.Mutex
	navigated []string
	closed    atomic.Int32
}

func (c *fakeCDP) Navigate(ctx context.Context, targetURL string) error {
	c.mu.Lock()
	c.navigated = append(c.navigated, targetURL)
	c.mu.Unlock()
	return nil
}

func (c *fakeCDP) CloseBrowser(ctx context.Context) error {
	c.closed.Add(1)
	return nil
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestConcurrentWakeCoalescingAndNavigation(t *testing.T) {
	clk := newFakeClock()
	dk := &fakeDocker{startDelay: 40 * time.Millisecond}
	drv := &fakeDriver{docker: dk}
	nav := &fakeCDP{}

	mgr := NewManager(dk, drv, nav, Options{
		TargetContainer: "ange-chrome-browser",
		IdleTimeout:     15 * time.Minute,
		DisconnectGrace: 120 * time.Second,
		StopTimeout:     20 * time.Second,
		WakingTimeout:   5 * time.Second,
		ProbeInterval:   10 * time.Millisecond,
		IdleCheckTick:   time.Hour, // disable spontaneous idle check during this test
		Now:             clk.Now,
	})
	defer mgr.Close()

	const workers = 5
	var wg sync.WaitGroup
	wg.Add(workers)
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			target := ""
			if idx == 0 {
				target = "https://example.com/one"
			} else if idx == 1 {
				target = "https://example.org/two"
			}
			errs <- mgr.EnsureAwake(context.Background(), NewReqID(), target)
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("EnsureAwake error: %v", err)
		}
	}
	if got := dk.startCalls.Load(); got != 1 {
		t.Fatalf("expected concurrent wakes to coalesce into 1 StartContainer call, got %d", got)
	}
	if mgr.State() != StateReady {
		t.Fatalf("State = %s, want READY", mgr.State())
	}
	nav.mu.Lock()
	navCount := len(nav.navigated)
	nav.mu.Unlock()
	if navCount != 2 {
		t.Fatalf("expected 2 URL navigations, got %d", navCount)
	}
}

func TestIdleSleepDisconnectGraceKeepAliveAndSleepNow(t *testing.T) {
	clk := newFakeClock()
	dk := &fakeDocker{running: true}
	drv := &fakeDriver{docker: dk}
	nav := &fakeCDP{}
	var wsForceClosed atomic.Int32

	mgr := NewManager(dk, drv, nav, Options{
		TargetContainer: "ange-chrome-browser",
		IdleTimeout:     1 * time.Minute, // short idle timeout to verify 2m disconnectGrace still protects!
		DisconnectGrace: 2 * time.Minute,
		StopTimeout:     20 * time.Second,
		WakingTimeout:   5 * time.Second,
		KeepAliveMaxMin: 360,
		ProbeInterval:   10 * time.Millisecond,
		IdleCheckTick:   time.Hour,
		Now:             clk.Now,
		CloseAllWS: func() int {
			wsForceClosed.Add(1)
			return 1
		},
	})
	defer mgr.Close()

	if err := mgr.SyncState(context.Background()); err != nil {
		t.Fatalf("SyncState: %v", err)
	}
	if mgr.State() != StateReady {
		t.Fatalf("expected SyncState to detect READY, got %s", mgr.State())
	}

	// Open WS, stay connected for 10m -> activeWS > 0 must prevent idle sleep
	mgr.OnWSOpen()
	clk.Advance(10 * time.Minute)
	mgr.checkIdleOnce()
	if mgr.State() != StateReady {
		t.Fatal("must not sleep while activeWS > 0")
	}

	// Disconnect WS (mobile user switches app): advance 90s (> 1m IdleTimeout, but < 2m DisconnectGrace!)
	mgr.OnWSClose()
	clk.Advance(90 * time.Second)
	mgr.checkIdleOnce()
	if mgr.State() != StateReady {
		t.Fatal("must not sleep during 2m disconnectGrace period")
	}

	// Set KeepAlive for 60 minutes -> must freeze sleep even after disconnectGrace passes
	if _, err := mgr.SetKeepAlive(400); !errors.Is(err, ErrInvalidKeepAlive) {
		t.Fatalf("expected ErrInvalidKeepAlive for 400 > 360, got %v", err)
	}
	until, err := mgr.SetKeepAlive(60)
	if err != nil || until == nil {
		t.Fatalf("SetKeepAlive(60): %v", err)
	}
	clk.Advance(30 * time.Minute)
	mgr.checkIdleOnce()
	if mgr.State() != StateReady {
		t.Fatal("must not sleep while keepAlive lock is active")
	}

	// Cancel KeepAlive (0) -> now past both idleTimeout and disconnectGrace -> checkIdleOnce sleeps!
	if u, err := mgr.SetKeepAlive(0); err != nil || u != nil {
		t.Fatalf("SetKeepAlive(0): u=%v err=%v", u, err)
	}
	mgr.checkIdleOnce()
	if mgr.State() != StateSleeping {
		t.Fatalf("expected SLEEPING after keepAlive cleared and idle elapsed, got %s", mgr.State())
	}
	if nav.closed.Load() != 1 || dk.stopCalls.Load() != 1 {
		t.Fatalf("expected Browser.close + StopContainer, got cdp=%d stop=%d", nav.closed.Load(), dk.stopCalls.Load())
	}

	// Wake again, set KeepAlive, then test SleepNow() overrides KeepAlive and calls CloseAllWS
	reqID := NewReqID()
	if err := mgr.EnsureAwake(context.Background(), reqID, ""); err != nil {
		t.Fatalf("EnsureAwake #2: %v", err)
	}
	snap, _, unsub := mgr.SubscribeWake(reqID)
	unsub()
	if snap.Stage != StageReady {
		t.Fatalf("SubscribeWake snapshot stage = %q, want ready", snap.Stage)
	}

	_, _ = mgr.SetKeepAlive(60)
	st, err := mgr.SleepNow(context.Background())
	if err != nil || st != StateSleeping {
		t.Fatalf("SleepNow: st=%s err=%v", st, err)
	}
	if wsForceClosed.Load() != 1 {
		t.Fatalf("expected CloseAllWS to be called once, got %d", wsForceClosed.Load())
	}
}

func TestSleepNowWhileWakingWaitsForFlightAndEndsSleeping(t *testing.T) {
	dk := &fakeDocker{startDelay: 120 * time.Millisecond}
	drv := &fakeDriver{docker: dk}
	cdpNav := &fakeCDP{}

	mgr := NewManager(dk, drv, cdpNav, Options{
		TargetContainer: "ange-chrome-browser",
		IdleTimeout:     10 * time.Minute,
		ProbeInterval:   10 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()

	wakeDone := make(chan error, 1)
	go func() {
		wakeDone <- mgr.EnsureAwake(context.Background(), "w1", "")
	}()

	// Wait until wake enters WAKING
	deadline := time.Now().Add(time.Second)
	for mgr.State() != StateWaking && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if mgr.State() != StateWaking {
		t.Fatalf("expected StateWaking before SleepNow, got %s", mgr.State())
	}

	st, err := mgr.SleepNow(context.Background())
	if err != nil || st != StateSleeping {
		t.Fatalf("SleepNow during wake: st=%s err=%v", st, err)
	}
	<-wakeDone

	// Final state and actual container state must both be stopped/SLEEPING
	if got := mgr.State(); got != StateSleeping {
		t.Fatalf("expected final StateSleeping, got %s", got)
	}
	cSt, _ := dk.InspectContainer(context.Background(), "ange-chrome-browser")
	if cSt.Running {
		t.Fatalf("expected container stopped after SleepNow during wake")
	}
}

func TestSleepNowStopsExternallyStartedContainer(t *testing.T) {
	dk := &fakeDocker{running: true}
	drv := &fakeDriver{docker: dk}
	cdpNav := &fakeCDP{}

	mgr := NewManager(dk, drv, cdpNav, Options{
		TargetContainer: "ange-chrome-browser",
		IdleTimeout:     10 * time.Minute,
		ProbeInterval:   10 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()

	// Manager starts in StateSleeping (simulating compose starting browser after gateway SyncState).
	if mgr.State() != StateSleeping {
		t.Fatalf("expected initial StateSleeping, got %s", mgr.State())
	}

	st, err := mgr.SleepNow(context.Background())
	if err != nil || st != StateSleeping {
		t.Fatalf("SleepNow externally started container: st=%s err=%v", st, err)
	}
	cSt, _ := dk.InspectContainer(context.Background(), "ange-chrome-browser")
	if cSt.Running {
		t.Fatalf("expected externally started container to be stopped")
	}
	if dk.stopCalls.Load() != 1 {
		t.Fatalf("expected 1 StopContainer call, got %d", dk.stopCalls.Load())
	}
}

func TestDisableAutoSleepStaysAwakeAndAllowsManualSleep(t *testing.T) {
	clk := newFakeClock()
	dk := &fakeDocker{}
	drv := &fakeDriver{docker: dk}
	nav := &fakeCDP{}

	mgr := NewManager(dk, drv, nav, Options{
		TargetContainer:  "ange-chrome-browser",
		IdleTimeout:      0,
		DisableAutoSleep: true,
		DisconnectGrace:  2 * time.Minute,
		ProbeInterval:    5 * time.Millisecond,
		IdleCheckTick:    time.Hour,
		Now:              clk.Now,
	})
	defer mgr.Close()

	if err := mgr.EnsureAwake(context.Background(), NewReqID(), ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	snap := mgr.Status()
	if snap.State != StateReady || snap.IdleTimeoutSec != 0 || snap.SleepInSec != nil {
		t.Fatalf("unexpected status with auto-sleep disabled: %+v", snap)
	}

	// Advance 24 hours with zero WS clients -> must NEVER auto-sleep
	clk.Advance(24 * time.Hour)
	mgr.checkIdleOnce()
	if mgr.State() != StateReady {
		t.Fatalf("expected StateReady after 24h with auto-sleep disabled, got %s", mgr.State())
	}
	if dk.stopCalls.Load() != 0 {
		t.Fatalf("expected 0 StopContainer calls while auto-sleep disabled, got %d", dk.stopCalls.Load())
	}

	// Re-enable auto-sleep via hot reload (15m) -> starts fresh 15m countdown instead of immediately sleeping
	mgr.UpdateRuntimeConfig(15*time.Minute, 2*time.Minute, 360)
	snap = mgr.Status()
	if snap.IdleTimeoutSec != 900 || snap.SleepInSec == nil || *snap.SleepInSec < 890 {
		t.Fatalf("expected fresh ~900s countdown after re-enabling auto-sleep, got %+v", snap)
	}
	mgr.checkIdleOnce()
	if mgr.State() != StateReady {
		t.Fatalf("must not immediately sleep right after re-enabling auto-sleep, got %s", mgr.State())
	}

	// Hot-disable auto-sleep again -> clears keepAlive and stops countdown
	_, _ = mgr.SetKeepAlive(60)
	mgr.UpdateRuntimeConfig(0, 2*time.Minute, 360)
	snap = mgr.Status()
	if snap.IdleTimeoutSec != 0 || snap.SleepInSec != nil || snap.KeepAliveUntil != nil {
		t.Fatalf("expected idleTimeoutSec=0, sleepInSec=nil, keepAliveUntil=nil after hot-disabling, got %+v", snap)
	}

	// Manual SleepNow still stops the container cleanly
	st, err := mgr.SleepNow(context.Background())
	if err != nil || st != StateSleeping {
		t.Fatalf("manual SleepNow with auto-sleep disabled: st=%s err=%v", st, err)
	}
	if dk.stopCalls.Load() != 1 {
		t.Fatalf("expected 1 StopContainer call after manual SleepNow, got %d", dk.stopCalls.Load())
	}
}

func TestWakeAutoHealsOrphanedSharedNetnsAfterGatewayRestart(t *testing.T) {
	clk := newFakeClock()
	// Simulate browser started 5 minutes before gateway restarted, stuck on gateway's previous netns.
	dk := &fakeDocker{
		running:       true,
		startedAt:     clk.Now().Add(-5 * time.Minute),
		netnsOrphaned: true,
	}
	drv := &fakeDriver{docker: dk}
	nav := &fakeCDP{}

	mgr := NewManager(dk, drv, nav, Options{
		TargetContainer: "ange-chrome-browser",
		IdleTimeout:     15 * time.Minute,
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
		Now:             clk.Now,
	})
	defer mgr.Close()

	if err := mgr.EnsureAwake(context.Background(), NewReqID(), ""); err != nil {
		t.Fatalf("EnsureAwake should auto-heal orphaned netns, got error: %v", err)
	}
	if mgr.State() != StateReady {
		t.Fatalf("expected StateReady after auto-heal, got %s", mgr.State())
	}
	if dk.stopCalls.Load() != 1 || dk.startCalls.Load() != 1 {
		t.Fatalf("expected 1 stop + 1 start to re-attach netns, got stop=%d start=%d", dk.stopCalls.Load(), dk.startCalls.Load())
	}
}

func TestReadyStateAutoHealsWhenChromeCDPExitsInsideRunningContainer(t *testing.T) {
	clk := newFakeClock()
	dk := &fakeDocker{nowFn: clk.Now}
	drv := &fakeDriver{docker: dk}
	nav := &fakeCDP{}

	mgr := NewManager(dk, drv, nav, Options{
		TargetContainer:  "ange-chrome-browser",
		IdleTimeout:      0,
		DisableAutoSleep: true,
		ProbeInterval:    5 * time.Millisecond,
		IdleCheckTick:    time.Hour,
		Now:              clk.Now,
	})
	defer mgr.Close()

	// 1. Initial cold wake -> READY
	if err := mgr.EnsureAwake(context.Background(), NewReqID(), ""); err != nil {
		t.Fatalf("initial EnsureAwake: %v", err)
	}
	if mgr.State() != StateReady {
		t.Fatalf("expected StateReady, got %s", mgr.State())
	}

	// 2. Advance 30m and simulate user closing last Chrome window (container stays Running, but 9222 CDP refuses connections).
	clk.Advance(30 * time.Minute)
	dk.mu.Lock()
	dk.cdpDead = true
	dk.mu.Unlock()

	// 3. Launching with a target URL must detect dead CDP, stop+start the zombie container, and navigate successfully.
	if err := mgr.EnsureAwake(context.Background(), NewReqID(), "https://chat.openai.com/"); err != nil {
		t.Fatalf("EnsureAwake should auto-heal dead CDP inside running container, got error: %v", err)
	}
	if mgr.State() != StateReady {
		t.Fatalf("expected StateReady after CDP auto-heal, got %s", mgr.State())
	}
	if dk.stopCalls.Load() != 1 || dk.startCalls.Load() != 2 {
		t.Fatalf("expected 1 stop + 2 starts total (initial + heal), got stop=%d start=%d", dk.stopCalls.Load(), dk.startCalls.Load())
	}
	nav.mu.Lock()
	gotNav := append([]string(nil), nav.navigated...)
	nav.mu.Unlock()
	if len(gotNav) != 1 || gotNav[0] != "https://chat.openai.com/" {
		t.Fatalf("expected navigation to target URL after heal, got %v", gotNav)
	}
}

func TestWakeSubscribersBoundedAndUnknownRequestFinishes(t *testing.T) {
	dk := &fakeDocker{}
	started := make(chan struct{})
	release := make(chan struct{})
	m := NewManager(dk, &fakeDriver{docker: dk}, &fakeCDP{}, Options{
		IdleCheckTick: time.Hour, BeforeStart: func(ctx context.Context) error {
			close(started)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	defer m.Close()
	for range 100 {
		snap, _, unsub := m.SubscribeWake(NewReqID())
		unsub()
		if snap.Stage != StageError {
			t.Fatal("sleeping manager left stale wake request pending")
		}
	}
	fl := m.reserveWake("current")
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("wake not started")
	}
	_, events, unsub := m.SubscribeWake("evicted")
	defer unsub()
	_, _, drop := m.SubscribeWake("current")
	close(release)
	if err := m.finishWakeRequest(context.Background(), "current", "", fl); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for done := false; !done; {
		select {
		case ev := <-events:
			done = ev.Stage == StageReady
		case <-ctx.Done():
			t.Fatal("missing terminal event")
		}
	}
	unsub()
	m.mu.Lock()
	for range 100 {
		m.publishReqLocked(WakeEvent{ReqID: NewReqID(), Stage: StageReady})
	}
	m.mu.Unlock()
	drop()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.requests) != 64 || len(m.reqOrder) != 64 {
		t.Fatalf("leaked wake history: %d records, %d ids", len(m.requests), len(m.reqOrder))
	}
}

type failedStopDocker struct {
	*fakeDocker
	entered chan struct{}
	proceed chan struct{}
	err     error
}

func (d *failedStopDocker) StopContainer(context.Context, string, int) error {
	close(d.entered)
	<-d.proceed
	return d.err
}

func TestSleepWaitersReceiveStopFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := &failedStopDocker{&fakeDocker{running: true}, make(chan struct{}), make(chan struct{}), errors.New("stop failed")}
	closed := make(chan struct{}, 2)
	m := NewManager(d, &fakeDriver{d.fakeDocker}, &fakeCDP{}, Options{IdleCheckTick: time.Hour, CloseAllWS: func() int { closed <- struct{}{}; return 0 }})
	defer m.Close()
	if err := m.SyncState(ctx); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	sleep := func() { _, err := m.SleepNow(ctx); results <- err }
	go sleep()
	<-d.entered
	<-closed
	go sleep()
	select {
	case <-closed:
	case <-ctx.Done():
		close(d.proceed)
		t.Fatal(ctx.Err())
	}
	close(d.proceed)
	for range 2 {
		if err := <-results; !errors.Is(err, d.err) {
			t.Errorf("sleep waiter lost stop error: %v", err)
		}
	}
}

type cancelProbeDriver struct {
	*fakeDriver
	cancel context.CancelFunc
}

func (d *cancelProbeDriver) HealthCheck(ctx context.Context) error {
	if d.cancel != nil {
		d.cancel()
		return ctx.Err()
	}
	return d.fakeDriver.HealthCheck(ctx)
}

func TestCanceledReadinessCheckPreservesHealthyBrowser(t *testing.T) {
	d := &fakeDocker{running: true}
	drv := &cancelProbeDriver{fakeDriver: &fakeDriver{d}}
	m := NewManager(d, drv, &fakeCDP{}, Options{IdleCheckTick: time.Hour})
	defer m.Close()
	if err := m.SyncState(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	drv.cancel = cancel
	if err := m.EnsureAwake(ctx, "cancel", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled request, got %v", err)
	}
	if m.State() != StateReady || d.startCalls.Load() != 0 {
		t.Fatal("client cancellation started a recovery cycle")
	}
}

func TestRecoveryCannotStartAfterInterveningDrain(t *testing.T) {
	ctx := context.Background()
	d := &fakeDocker{running: true}
	m := NewManager(d, &fakeDriver{d}, &fakeCDP{}, Options{IdleCheckTick: time.Hour})
	defer m.Close()
	if err := m.SyncState(ctx); err != nil {
		t.Fatal(err)
	}
	seq := m.drainSeq
	if _, err := m.SleepNow(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.ensureContainerReady(ctx, "stale", &seq); err == nil || d.startCalls.Load() != 0 {
		t.Fatalf("a delayed retry started a stopped container: err=%v starts=%d", err, d.startCalls.Load())
	}
	if err := m.EnsureAwake(ctx, "fresh", ""); err != nil {
		t.Fatal(err)
	}
}
