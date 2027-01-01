package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"ange-chrome/internal/cdp"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/driver"
)

// State represents the browser container lifecycle state.
type State string

const (
	StateSleeping State = "SLEEPING"
	StateWaking   State = "WAKING"
	StateReady    State = "READY"
	StateDraining State = "DRAINING"
	StateError    State = "ERROR"
)

// Wake progress stages pushed to SSE /waking/events clients.
const (
	StageStarting      = "starting"
	StageWaitingStream = "waiting_stream"
	StageWaitingCDP    = "waiting_cdp"
	StageNavigating    = "navigating"
	StageReady         = "ready"
	StageError         = "error"
)

var (
	ErrInvalidKeepAlive = errors.New("keepalive minutes out of allowed range")
)

// WakeEvent describes a real-time wake progression milestone.
type WakeEvent struct {
	ReqID   string `json:"reqId"`
	Stage   string `json:"stage"`
	State   State  `json:"state"`
	Message string `json:"message"`
	Error   string `json:"error,omitempty"`
}

// StatusSnapshot matches the JSON contract of GET /api/v1/status.
type StatusSnapshot struct {
	State              State  `json:"state"`
	ActiveWS           int64  `json:"activeWs"`
	LastActiveAt       int64  `json:"lastActiveAt"`
	IdleTimeoutSec     int64  `json:"idleTimeoutSec"`
	DisconnectGraceSec int64  `json:"disconnectGraceSec"`
	SleepInSec         *int64 `json:"sleepInSec"`
	KeepAliveUntil     *int64 `json:"keepAliveUntil"`
	LastError          string `json:"lastError"`
}

// Options configures lifecycle timing, dependencies, and test hooks.
type Options struct {
	TargetContainer       string
	AllowMissingContainer bool // True in dynamic container pool mode where containers are created on demand.
	IdleTimeout           time.Duration
	DisableAutoSleep      bool // When true, IdleTimeout=0 disables automatic idle sleep (manual SleepNow still works).
	DisconnectGrace       time.Duration
	StopTimeout           time.Duration
	WakingTimeout         time.Duration
	KeepAliveMaxMin       int

	ProbeInterval time.Duration // Readiness poll interval while WAKING (default 300ms)
	IdleCheckTick time.Duration // Background idle check interval (default 5s)
	Now           func() time.Time
	CloseAllWS    func() int
	BeforeStart   func(ctx context.Context) error
	OnSleep       func()
}

type wakeFlight struct {
	done  chan struct{}
	stage string
	err   error
}

type drainFlight struct {
	done  chan struct{}
	state State
	err   error
}

type reqTracker struct {
	evicted   bool
	last      WakeEvent
	updatedAt time.Time
	subs      map[chan WakeEvent]struct{}
}

// Manager coordinates container cold-starts, readiness checks, CDP navigation, activity tracking, and idle sleep.
type Manager struct {
	docker dockerctl.Controller
	drv    driver.BrowserDriver
	cdp    cdp.Navigator
	opts   Options

	activeWS     atomic.Int64
	activeTasks  int // guarded by mu, excludes WebSocket streams
	wakeRequests int // guarded by mu, protects capacity until wake and navigation finish
	wakeSeq      atomic.Int64

	mu               sync.Mutex
	startedAt        time.Time
	state            State
	lastError        string
	lastActiveAt     time.Time
	lastDisconnectAt time.Time
	keepAliveUntil   time.Time
	flight           *wakeFlight
	drain            *drainFlight
	drainSeq         uint64
	requests         map[string]*reqTracker
	reqOrder         []string

	stopBg   chan struct{}
	bgDone   chan struct{}
	stopOnce sync.Once
}

// NewManager creates and starts a lifecycle Manager background idle watcher.
func NewManager(docker dockerctl.Controller, drv driver.BrowserDriver, cdpNav cdp.Navigator, opts Options) *Manager {
	if opts.DisableAutoSleep {
		opts.IdleTimeout = 0
	} else if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = 15 * time.Minute
	}
	if opts.DisconnectGrace < 0 {
		opts.DisconnectGrace = 120 * time.Second
	}
	if opts.StopTimeout <= 0 {
		opts.StopTimeout = 20 * time.Second
	}
	if opts.WakingTimeout <= 0 {
		opts.WakingTimeout = 45 * time.Second
	}
	if opts.KeepAliveMaxMin <= 0 {
		opts.KeepAliveMaxMin = 360
	}
	if opts.ProbeInterval <= 0 {
		opts.ProbeInterval = 300 * time.Millisecond
	}
	if opts.IdleCheckTick <= 0 {
		opts.IdleCheckTick = 5 * time.Second
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}

	now := opts.Now()
	m := &Manager{
		docker:       docker,
		drv:          drv,
		cdp:          cdpNav,
		opts:         opts,
		startedAt:    now,
		state:        StateSleeping,
		lastActiveAt: now,
		requests:     make(map[string]*reqTracker),
		stopBg:       make(chan struct{}),
		bgDone:       make(chan struct{}),
	}
	go m.idleLoop()
	return m
}

// Close stops the background idle checker goroutine and releases any persistent CDP connections cleanly.
func (m *Manager) Close() {
	m.stopOnce.Do(func() {
		close(m.stopBg)
		<-m.bgDone
		if m.cdp != nil {
			if closer, ok := m.cdp.(interface{ Close() error }); ok {
				_ = closer.Close()
			}
		}
	})
}

// SetCloseAllWS wires the proxy's active WebSocket termination callback after initialization.
func (m *Manager) SetCloseAllWS(fn func() int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opts.CloseAllWS = fn
}

// SetBeforeStart wires an optional pre-start hook (used by PoolManager to create or recreate containers on demand).
func (m *Manager) SetBeforeStart(fn func(ctx context.Context) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opts.BeforeStart = fn
}

// SetOnSleep wires an optional callback invoked whenever this manager transitions into SLEEPING state.
func (m *Manager) SetOnSleep(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opts.OnSleep = fn
}

// ActiveWS returns the live count of open WebSocket streams for this manager.
func (m *Manager) ActiveWS() int64 {
	return m.activeWS.Load()
}

// LastActiveTime returns the exact last activity timestamp (including sub-second precision for LRU eviction).
func (m *Manager) LastActiveTime() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activeWS.Load() > 0 {
		m.lastActiveAt = m.opts.Now()
	}
	return m.lastActiveAt
}

// ResetSleeping resets a non-running container manager back to clean SLEEPING state (e.g. after container cleanup).
func (m *Manager) ResetSleeping() {
	m.mu.Lock()
	if m.flight == nil && m.drain == nil {
		m.state = StateSleeping
		m.lastError = ""
		m.keepAliveUntil = time.Time{}
	}
	m.mu.Unlock()
}

// UpdateRuntimeConfig hot-reloads idle timeout (0 disables auto-sleep), disconnect grace period, and max keepalive minutes without restarting.
func (m *Manager) UpdateRuntimeConfig(idleTimeout, disconnectGrace time.Duration, keepAliveMaxMin int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if idleTimeout >= 0 {
		wasDisabled := m.opts.IdleTimeout <= 0
		m.opts.IdleTimeout = idleTimeout
		m.opts.DisableAutoSleep = idleTimeout == 0
		if idleTimeout == 0 && !wasDisabled {
			m.keepAliveUntil = time.Time{}
		} else if idleTimeout > 0 && wasDisabled && m.state == StateReady {
			// Start the fresh idle timer from now when re-enabling auto-sleep on a running container.
			m.lastActiveAt = m.opts.Now()
		}
	}
	if disconnectGrace >= 0 {
		m.opts.DisconnectGrace = disconnectGrace
	}
	if keepAliveMaxMin > 0 {
		m.opts.KeepAliveMaxMin = keepAliveMaxMin
	}
}

// SyncState inspects actual Docker & browser readiness on startup so running sessions survive gateway restarts.
func (m *Manager) SyncState(ctx context.Context) error {
	st, err := m.docker.InspectContainer(ctx, m.opts.TargetContainer)
	if err != nil {
		if m.opts.AllowMissingContainer && errors.Is(err, dockerctl.ErrContainerNotFound) {
			m.mu.Lock()
			m.state = StateSleeping
			m.lastError = ""
			m.mu.Unlock()
			return nil
		}
		m.recordSyncError(err)
		return err
	}

	now := m.opts.Now()
	if st.Running {
		streamErr := m.drv.HealthCheck(ctx)
		cdpErr := m.drv.CDPReady(ctx)
		m.mu.Lock()
		if streamErr == nil && cdpErr == nil {
			m.state = StateReady
			m.wakeSeq.Add(1)
			m.lastError = ""
			m.lastActiveAt = now
			m.mu.Unlock()
			return nil
		}
		// Container is already running (e.g. fresh `docker compose up -d`) but still initializing.
		// Track it asynchronously until READY so idle auto-sleep and SleepNow stay accurate.
		m.state = StateSleeping
		m.lastError = ""
		m.mu.Unlock()
		m.TriggerWake("", "")
		return nil
	}

	m.mu.Lock()
	m.state = StateSleeping
	m.lastError = ""
	m.mu.Unlock()
	return nil
}

func (m *Manager) recordSyncError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = StateError
	m.lastError = err.Error()
}

// State returns the current lifecycle state.
func (m *Manager) State() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

// Count a reserved wake even between a preceding drain and the next start.
func (m *Manager) slotState() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.wakeRequests > 0 {
		return StateWaking
	}
	return m.state
}

func (m *Manager) beginWakeRequest() func() {
	m.mu.Lock()
	m.wakeRequests++
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		m.wakeRequests--
		m.mu.Unlock()
	}
}

// WakeGeneration returns a positive monotonically increasing token for the current READY wake cycle, or 0 when not READY.
func (m *Manager) WakeGeneration() int64 {
	m.mu.Lock()
	st := m.state
	m.mu.Unlock()
	if st != StateReady {
		return 0
	}
	if seq := m.wakeSeq.Load(); seq > 0 {
		return seq
	}
	return 1
}

// NewReqID generates a short URL-safe wake request identifier.
func NewReqID() string {
	var b [9]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// TriggerWake asynchronously starts/joins a wake & optional URL navigation flow, returning reqID and current state.
func (m *Manager) TriggerWake(reqID, targetURL string) (string, State) {
	if reqID == "" {
		reqID = NewReqID()
	}
	release := m.beginWakeRequest()
	m.mu.Lock()
	cur := m.state
	m.mu.Unlock()

	// Fast-path: when cached state is READY, verify local stream + CDP health (< 2ms on loopback)
	// before claiming READY so a dead Chrome process never drops users into a black desktop or 9222 error.
	if cur == StateReady {
		probeCtx, probeCancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
		liveErr := m.probeLive(probeCtx)
		probeCancel()
		if liveErr == nil {
			if targetURL == "" {
				m.mu.Lock()
				if m.state == StateReady {
					m.lastActiveAt = m.opts.Now()
					m.publishReqLocked(WakeEvent{
						ReqID:   reqID,
						Stage:   StageReady,
						State:   StateReady,
						Message: "云浏览器已就绪",
					})
					m.mu.Unlock()
					release()
					return reqID, StateReady
				}
				m.mu.Unlock()
			}
		} else {
			m.mu.Lock()
			if m.state == StateReady {
				m.state = StateError
				m.lastError = liveErr.Error()
			}
			m.mu.Unlock()
		}
	}

	fl := m.reserveWake(reqID)
	go func() {
		defer release()
		ctx, cancel := context.WithTimeout(context.Background(), m.opts.WakingTimeout+m.opts.StopTimeout+15*time.Second)
		defer cancel()
		_ = m.finishWakeRequest(ctx, reqID, targetURL, fl)
	}()

	st := m.State()
	if st == StateSleeping || st == StateError {
		st = StateWaking
	}
	return reqID, st
}

// reserveWake publishes WAKING before the pool releases its capacity lock.
// Waiters retain the exact flight, even if it finishes before they are scheduled.
func (m *Manager) reserveWake(reqID string) *wakeFlight {
	m.mu.Lock()
	defer m.mu.Unlock()
	stage := StageStarting
	if m.state == StateReady {
		stage = StageNavigating
	} else if m.flight != nil {
		stage = m.flight.stage
	} else if m.drain == nil {
		m.startWakeLocked()
	}
	m.publishReqLocked(WakeEvent{ReqID: reqID, Stage: stage, State: StateWaking, Message: stageMessage(stage)})
	return m.flight
}

func (m *Manager) startWakeLocked() {
	fl := &wakeFlight{done: make(chan struct{}), stage: StageStarting}
	m.flight = fl
	m.state = StateWaking
	m.lastError = ""
	go m.finishPreStartedFlight(fl)
}

func waitForWake(ctx context.Context, fl *wakeFlight) error {
	select {
	case <-fl.done:
		return fl.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) finishPreStartedFlight(fl *wakeFlight) {
	wakeErr := m.runWakeCycle(fl)

	m.mu.Lock()
	fl.err = wakeErr
	if wakeErr != nil {
		m.state = StateError
		m.lastError = wakeErr.Error()
	} else {
		m.state = StateReady
		m.wakeSeq.Add(1)
		m.lastError = ""
		m.lastActiveAt = m.opts.Now()
	}
	m.flight = nil
	// Subscribers without a known request follow the container flight, not a
	// particular navigation. No request-specific completion will reach them.
	if _, ok := m.requests[""]; ok {
		m.publishReqLocked(m.synthesizeEventLocked(""))
		delete(m.requests, "")
	}
	close(fl.done)
	m.mu.Unlock()
}

// EnsureAwake synchronously wakes the browser container (coalescing concurrent callers) and navigates to targetURL if non-empty.
func (m *Manager) EnsureAwake(ctx context.Context, reqID, targetURL string) error {
	if reqID == "" {
		reqID = NewReqID()
	}

	release := m.beginWakeRequest()
	defer release()
	return m.finishWakeRequest(ctx, reqID, targetURL, nil)
}

func (m *Manager) finishWakeRequest(ctx context.Context, reqID, targetURL string, fl *wakeFlight) error {
	var err error
	if fl != nil {
		err = waitForWake(ctx, fl)
	} else {
		err = m.ensureContainerReady(ctx, reqID, nil)
	}
	if err != nil {
		m.mu.Lock()
		m.publishReqLocked(WakeEvent{
			ReqID:   reqID,
			Stage:   StageError,
			State:   StateError,
			Message: "云浏览器唤醒失败",
			Error:   err.Error(),
		})
		m.mu.Unlock()
		return err
	}

	if targetURL != "" {
		m.mu.Lock()
		m.publishReqLocked(WakeEvent{
			ReqID:   reqID,
			Stage:   StageNavigating,
			State:   StateReady,
			Message: "正在导航至目标网址...",
		})
		m.mu.Unlock()

		navErr := m.navigateWithRecovery(ctx, reqID, targetURL)
		if navErr != nil {
			m.mu.Lock()
			m.publishReqLocked(WakeEvent{
				ReqID:   reqID,
				Stage:   StageError,
				State:   m.state,
				Message: "目标网址打开失败",
				Error:   navErr.Error(),
			})
			m.mu.Unlock()
			return navErr
		}
	}

	m.mu.Lock()
	m.lastActiveAt = m.opts.Now()
	m.publishReqLocked(WakeEvent{
		ReqID:   reqID,
		Stage:   StageReady,
		State:   StateReady,
		Message: "云浏览器已就绪",
	})
	m.mu.Unlock()
	return nil
}

func (m *Manager) probeLive(ctx context.Context) error {
	if err := m.drv.HealthCheck(ctx); err != nil {
		return fmt.Errorf("stream unavailable: %w", err)
	}
	if err := m.drv.CDPReady(ctx); err != nil {
		return fmt.Errorf("cdp unavailable: %w", err)
	}
	return nil
}

func (m *Manager) navigateWithRecovery(ctx context.Context, reqID, targetURL string) error {
	m.mu.Lock()
	if m.state != StateReady {
		m.mu.Unlock()
		return errors.New("browser stopped before navigation")
	}
	drainSeq := m.drainSeq
	m.mu.Unlock()

	navCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	err := m.cdp.Navigate(navCtx, targetURL)
	cancel()
	if err == nil {
		return nil
	}
	if m.State() != StateReady || ctx.Err() != nil {
		return err
	}

	// If CDP became unreachable mid-flight (e.g. user closed the last browser window or Chrome
	// is mid-respawn), wait briefly or auto-heal the container once before failing.
	probeCtx, probeCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	liveErr := m.probeLive(probeCtx)
	probeCancel()
	if liveErr == nil {
		return err
	}

	// Brief pause so an in-container Chrome respawn loop can come back up in ~1s without a full stop/start.
	timer := time.NewTimer(1200 * time.Millisecond)
	select {
	case <-timer.C:
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	}

	if healErr := m.ensureContainerReady(ctx, reqID, &drainSeq); healErr != nil {
		return healErr
	}

	m.mu.Lock()
	m.publishReqLocked(WakeEvent{
		ReqID:   reqID,
		Stage:   StageNavigating,
		State:   StateReady,
		Message: "正在重试打开目标网址...",
	})
	m.mu.Unlock()

	retryCtx, retryCancel := context.WithTimeout(ctx, 8*time.Second)
	retryErr := m.cdp.Navigate(retryCtx, targetURL)
	retryCancel()
	return retryErr
}

func (m *Manager) ensureContainerReady(ctx context.Context, reqID string, recoveryDrainSeq *uint64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		m.mu.Lock()
		// A failed navigation may heal a crashed browser, but must never undo
		// a subsequent sleep or workspace deletion while waiting to retry.
		if recoveryDrainSeq != nil && *recoveryDrainSeq != m.drainSeq {
			m.mu.Unlock()
			return errors.New("browser stopped during navigation")
		}
		select {
		case <-m.stopBg:
			m.mu.Unlock()
			return errors.New("browser manager closed")
		default:
		}
		// If currently draining, wait for drain completion before starting fresh.
		if m.state == StateDraining && m.drain != nil {
			waitDrain := m.drain.done
			m.mu.Unlock()
			select {
			case <-waitDrain:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		if m.state == StateReady {
			probeDrainSeq := m.drainSeq
			m.mu.Unlock()
			probeCtx, probeCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			liveErr := m.probeLive(probeCtx)
			probeCancel()
			// A canceled caller says nothing about the shared browser's health.
			if err := ctx.Err(); err != nil {
				return err
			}
			if liveErr == nil {
				m.mu.Lock()
				if m.state == StateReady && probeDrainSeq == m.drainSeq {
					m.lastActiveAt = m.opts.Now()
					m.mu.Unlock()
					return nil
				}
				m.mu.Unlock()
				continue
			}
			// Cached StateReady is stale (e.g. Chrome exited inside container or container stopped externally).
			// Downgrade and fall through into singleflight wake & auto-heal.
			m.mu.Lock()
			if m.state == StateReady && probeDrainSeq == m.drainSeq {
				m.state = StateError
				m.lastError = liveErr.Error()
			}
			m.mu.Unlock()
			continue
		}

		if m.flight == nil {
			m.startWakeLocked()
		}
		fl := m.flight
		m.publishReqLocked(WakeEvent{ReqID: reqID, Stage: fl.stage, State: StateWaking, Message: stageMessage(fl.stage)})
		m.mu.Unlock()
		return waitForWake(ctx, fl)
	}
}

func (m *Manager) runWakeCycle(fl *wakeFlight) error {
	m.broadcastFlightStage(fl, StageStarting)

	m.mu.Lock()
	beforeStart := m.opts.BeforeStart
	m.mu.Unlock()
	if beforeStart != nil {
		prepCtx, prepCancel := context.WithTimeout(context.Background(), m.opts.WakingTimeout+m.opts.StopTimeout+10*time.Second)
		prepErr := beforeStart(prepCtx)
		prepCancel()
		if prepErr != nil {
			return prepErr
		}
	}

	// Detect stale or zombie running container:
	// 1. Orphaned shared-netns: browser started before gateway restarted under `network_mode: "service:gateway"`.
	// 2. Dead Chrome / lost CDP inside a long-running container (e.g. user closed the last Chrome window
	//    in labwc/openbox, leaving the container running with no process listening on 127.0.0.1:9222).
	inspectCtx, inspectCancel := context.WithTimeout(context.Background(), 3*time.Second)
	st, inspectErr := m.docker.InspectContainer(inspectCtx, m.opts.TargetContainer)
	inspectCancel()
	if inspectErr == nil && st.Running && !st.StartedAt.IsZero() {
		orphanedNetns := st.StartedAt.Before(m.startedAt)
		staleRunning := m.opts.Now().Sub(st.StartedAt) >= 10*time.Second
		if orphanedNetns || staleRunning {
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			liveErr := m.probeLive(probeCtx)
			probeCancel()
			if liveErr != nil {
				stopSec := int(m.opts.StopTimeout.Seconds())
				if stopSec <= 0 {
					stopSec = 20
				}
				stopCtx, stopCancel := context.WithTimeout(context.Background(), m.opts.StopTimeout+15*time.Second)
				stopErr := m.docker.StopContainer(stopCtx, m.opts.TargetContainer, stopSec)
				stopCancel()
				if stopErr != nil {
					return fmt.Errorf("restart unhealthy browser container stop failed: %w", stopErr)
				}
			}
		}
	}

	wakeCtx, cancel := context.WithTimeout(context.Background(), m.opts.WakingTimeout)
	defer cancel()

	if err := m.docker.StartContainer(wakeCtx, m.opts.TargetContainer); err != nil {
		return fmt.Errorf("start container failed: %w", err)
	}

	m.broadcastFlightStage(fl, StageWaitingStream)
	if err := m.pollUntil(wakeCtx, m.drv.HealthCheck); err != nil {
		return fmt.Errorf("stream readiness timeout: %w", err)
	}

	m.broadcastFlightStage(fl, StageWaitingCDP)
	if err := m.pollUntil(wakeCtx, m.drv.CDPReady); err != nil {
		return fmt.Errorf("cdp readiness timeout: %w", err)
	}

	return nil
}

func (m *Manager) pollUntil(ctx context.Context, probe func(context.Context) error) error {
	var lastErr error
	if err := probe(ctx); err == nil {
		return nil
	} else {
		lastErr = err
	}

	ticker := time.NewTicker(m.opts.ProbeInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("%w (last probe: %v)", ctx.Err(), lastErr)
			}
			return ctx.Err()
		case <-ticker.C:
			if err := probe(ctx); err == nil {
				return nil
			} else {
				lastErr = err
			}
		}
	}
}

func (m *Manager) broadcastFlightStage(fl *wakeFlight, stage string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fl.stage = stage
	msg := stageMessage(stage)
	for reqID, tr := range m.requests {
		if tr.last.Stage == StageReady || tr.last.Stage == StageError {
			continue
		}
		m.publishReqLocked(WakeEvent{
			ReqID:   reqID,
			Stage:   stage,
			State:   StateWaking,
			Message: msg,
		})
	}
}

func stageMessage(stage string) string {
	switch stage {
	case StageStarting:
		return "正在启动云浏览器容器..."
	case StageWaitingStream:
		return "正在等待远程画面服务就绪..."
	case StageWaitingCDP:
		return "正在初始化浏览器调试通道..."
	case StageNavigating:
		return "正在打开目标页面..."
	case StageReady:
		return "云浏览器已就绪"
	default:
		return "正在处理..."
	}
}

func (m *Manager) publishReqLocked(ev WakeEvent) {
	tr, ok := m.requests[ev.ReqID]
	if !ok {
		tr = &reqTracker{
			subs: make(map[chan WakeEvent]struct{}),
		}
		m.requests[ev.ReqID] = tr
		m.reqOrder = append(m.reqOrder, ev.ReqID)
		if len(m.reqOrder) > 64 {
			evictID := m.reqOrder[0]
			m.reqOrder = m.reqOrder[1:]
			if old, exists := m.requests[evictID]; exists {
				old.evicted = true
				if len(old.subs) == 0 {
					delete(m.requests, evictID)
				}
			}
		}
	}
	tr.last = ev
	tr.updatedAt = m.opts.Now()
	for ch := range tr.subs {
		select {
		case ch <- ev:
		default:
			// Replace stale buffered event with newest milestone
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

// SubscribeWake returns the latest WakeEvent snapshot for reqID (or synthesized from current state),
// a buffered channel of subsequent events, and an unsubscribe function.
func (m *Manager) SubscribeWake(reqID string) (WakeEvent, <-chan WakeEvent, func()) {
	m.mu.Lock()
	defer m.mu.Unlock()

	ch := make(chan WakeEvent, 8)
	tr, ok := m.requests[reqID]
	if !ok {
		// Never store arbitrary client-supplied IDs in the 64-entry history.
		snap := m.synthesizeEventLocked(reqID)
		if m.flight == nil {
			if snap.Stage != StageReady && snap.Stage != StageError {
				snap.Stage, snap.Message = StageError, "唤醒请求已失效，请重试"
			}
			return snap, ch, func() {}
		}
		reqID = ""
		tr = m.requests[reqID]
		if tr == nil {
			tr = &reqTracker{last: m.synthesizeEventLocked(reqID), evicted: true, subs: make(map[chan WakeEvent]struct{})}
			m.requests[reqID] = tr
		}
	}

	tr.subs[ch] = struct{}{}
	initial := tr.last
	unsub := func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if cur := m.requests[reqID]; cur == tr {
			delete(cur.subs, ch)
			if cur.evicted && len(cur.subs) == 0 {
				delete(m.requests, reqID)
			}
		}
	}
	return initial, ch, unsub
}

func (m *Manager) synthesizeEventLocked(reqID string) WakeEvent {
	switch m.state {
	case StateReady:
		return WakeEvent{ReqID: reqID, Stage: StageReady, State: StateReady, Message: stageMessage(StageReady)}
	case StateWaking:
		st := StageStarting
		if m.flight != nil && m.flight.stage != "" {
			st = m.flight.stage
		}
		return WakeEvent{ReqID: reqID, Stage: st, State: StateWaking, Message: stageMessage(st)}
	case StateError:
		return WakeEvent{ReqID: reqID, Stage: StageError, State: StateError, Message: "云浏览器唤醒失败", Error: m.lastError}
	default:
		return WakeEvent{ReqID: reqID, Stage: StageStarting, State: m.state, Message: stageMessage(StageStarting)}
	}
}

// OnWSOpen records a newly established active WebSocket stream.
func (m *Manager) OnWSOpen() {
	m.mu.Lock()
	m.activeWS.Add(1)
	m.lastActiveAt = m.opts.Now()
	m.mu.Unlock()
}

// OnWSClose records a closed WebSocket stream and stamps lastDisconnectAt when active streams hit zero.
func (m *Manager) OnWSClose() {
	m.mu.Lock()
	defer m.mu.Unlock()
	rem := m.activeWS.Add(-1)
	if rem < 0 {
		m.activeWS.Store(0)
		rem = 0
	}
	now := m.opts.Now()
	m.lastActiveAt = now
	if rem == 0 {
		m.lastDisconnectAt = now
	}
}

// TouchHTTP refreshes activity timestamp on authenticated HTTP proxy traffic.
func (m *Manager) TouchHTTP() {
	m.mu.Lock()
	m.lastActiveAt = m.opts.Now()
	m.mu.Unlock()
}

// BeginTask protects a browser operation without inflating the desktop WS count.
// The caller must defer the returned function before starting the operation.
func (m *Manager) BeginTask() func() {
	m.mu.Lock()
	m.activeTasks++
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		m.activeTasks--
		m.lastActiveAt = m.opts.Now()
		m.mu.Unlock()
	}
}

func (m *Manager) inUseLocked() bool {
	return m.activeWS.Load() > 0 || m.activeTasks > 0 || m.wakeRequests > 0 || m.keepAliveUntil.After(m.opts.Now())
}

func (m *Manager) inUse() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inUseLocked()
}

// SetKeepAlive sets or clears (minutes == 0) the temporary keepalive lock.
func (m *Manager) SetKeepAlive(minutes int) (*time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if minutes < 0 || minutes > m.opts.KeepAliveMaxMin {
		return nil, fmt.Errorf("%w: must be between 0 and %d", ErrInvalidKeepAlive, m.opts.KeepAliveMaxMin)
	}

	if minutes == 0 {
		m.keepAliveUntil = time.Time{}
		return nil, nil
	}
	until := m.opts.Now().Add(time.Duration(minutes) * time.Minute)
	m.keepAliveUntil = until
	return &until, nil
}

// SleepNow clears any keepalive lock, severs active WebSocket streams, and gracefully stops the browser container.
func (m *Manager) SleepNow(ctx context.Context) (State, error) {
	return m.sleep(ctx, false)
}

var errWorkspaceBusy = errors.New("workspace is no longer idle")

func (m *Manager) sleep(ctx context.Context, onlyIdle bool) (State, error) {
	for {
		m.mu.Lock()
		// Recheck at the transition to DRAINING. Activity can start after LRU selection.
		if onlyIdle && (m.state != StateReady || m.inUseLocked()) {
			state := m.state
			m.mu.Unlock()
			return state, errWorkspaceBusy
		}
		m.keepAliveUntil = time.Time{}
		closeWS := m.opts.CloseAllWS

		// If a wake cycle is currently in flight, wait for it to settle before stopping so
		// the wake completion cannot overwrite StateSleeping back to StateReady.
		if m.flight != nil {
			waitFlight := m.flight.done
			m.mu.Unlock()
			select {
			case <-waitFlight:
				continue
			case <-ctx.Done():
				return m.State(), ctx.Err()
			}
		}
		if pending := m.drain; pending != nil {
			m.mu.Unlock()
			if closeWS != nil {
				closeWS()
			}
			select {
			case <-pending.done:
				if pending.state == StateReady && pending.err == nil {
					// An automatic drain was canceled by new activity. Manual sleep still applies.
					continue
				}
				return pending.state, pending.err
			case <-ctx.Done():
				return m.State(), ctx.Err()
			}
		}

		wasSleeping := m.state == StateSleeping
		drain := m.startDrainLocked()
		m.mu.Unlock()
		if closeWS != nil {
			closeWS()
		}
		if wasSleeping {
			// Never blindly trust cached SLEEPING: an external `docker compose up -d` or
			// `docker start` may have started the container after gateway SyncState ran.
			st, err := m.docker.InspectContainer(ctx, m.opts.TargetContainer)
			if err != nil || !st.Running {
				return m.finishDrain(drain, err, false)
			}
		}
		return m.finishDrain(drain, m.executeGracefulStop(ctx), true)
	}
}

func (m *Manager) startDrainLocked() *drainFlight {
	m.drainSeq++
	m.state = StateDraining
	m.drain = &drainFlight{done: make(chan struct{})}
	return m.drain
}

func (m *Manager) finishDrain(drain *drainFlight, err error, notify bool) (State, error) {
	if m.opts.AllowMissingContainer && errors.Is(err, dockerctl.ErrContainerNotFound) {
		err = nil
	}
	m.mu.Lock()
	if err != nil {
		m.state = StateError
		m.lastError = err.Error()
	} else {
		m.state = StateSleeping
		m.lastError = ""
	}
	drain.state, drain.err = m.state, err
	m.drain = nil
	close(drain.done)
	onSleep := m.opts.OnSleep
	m.mu.Unlock()
	if notify && err == nil && onSleep != nil {
		onSleep()
	}
	return drain.state, drain.err
}

func (m *Manager) executeGracefulStop(ctx context.Context) error {
	if m.cdp != nil {
		_ = m.cdp.CloseBrowser(ctx)
	}
	stopSec := int(m.opts.StopTimeout.Seconds())
	if stopSec <= 0 {
		stopSec = 20
	}
	stopCtx, cancel := context.WithTimeout(ctx, m.opts.StopTimeout+15*time.Second)
	defer cancel()
	return m.docker.StopContainer(stopCtx, m.opts.TargetContainer, stopSec)
}

// Status returns a consistent point-in-time StatusSnapshot.
func (m *Manager) Status() StatusSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	ws := m.activeWS.Load()
	now := m.opts.Now()
	lastActive := m.lastActiveAt
	if ws > 0 || m.activeTasks > 0 || m.wakeRequests > 0 {
		lastActive = now
	}

	snap := StatusSnapshot{
		State:              m.state,
		ActiveWS:           ws,
		LastActiveAt:       lastActive.Unix(),
		IdleTimeoutSec:     int64(m.opts.IdleTimeout.Seconds()),
		DisconnectGraceSec: int64(m.opts.DisconnectGrace.Seconds()),
		LastError:          m.lastError,
	}

	if !m.keepAliveUntil.IsZero() && now.Before(m.keepAliveUntil) {
		ka := m.keepAliveUntil.Unix()
		snap.KeepAliveUntil = &ka
	}

	if m.state == StateReady && m.opts.IdleTimeout > 0 {
		deadline := m.computeSleepDeadlineLocked(now, ws)
		rem := int64(deadline.Sub(now).Seconds())
		if rem < 0 {
			rem = 0
		}
		snap.SleepInSec = &rem
	}

	return snap
}

func (m *Manager) computeSleepDeadlineLocked(now time.Time, ws int64) time.Time {
	base := m.lastActiveAt
	if ws > 0 || m.activeTasks > 0 || m.wakeRequests > 0 {
		base = now
	}
	deadline := base.Add(m.opts.IdleTimeout)
	if !m.lastDisconnectAt.IsZero() {
		if graceEnd := m.lastDisconnectAt.Add(m.opts.DisconnectGrace); graceEnd.After(deadline) {
			deadline = graceEnd
		}
	}
	if !m.keepAliveUntil.IsZero() && m.keepAliveUntil.After(deadline) {
		deadline = m.keepAliveUntil
	}
	return deadline
}

func (m *Manager) idleLoop() {
	defer close(m.bgDone)
	ticker := time.NewTicker(m.opts.IdleCheckTick)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopBg:
			return
		case <-ticker.C:
			m.checkIdleOnce()
		}
	}
}

func (m *Manager) checkIdleOnce() {
	m.mu.Lock()
	ws := m.activeWS.Load()
	now := m.opts.Now()
	if ws > 0 || m.activeTasks > 0 || m.wakeRequests > 0 {
		m.lastActiveAt = now
		m.mu.Unlock()
		return
	}
	if m.state == StateSleeping {
		m.mu.Unlock()
		// Adopt containers started externally (e.g. `docker compose up -d` starts browser after gateway).
		inspectCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		st, err := m.docker.InspectContainer(inspectCtx, m.opts.TargetContainer)
		if err == nil && st.Running {
			if m.drv.HealthCheck(inspectCtx) == nil && m.drv.CDPReady(inspectCtx) == nil {
				m.mu.Lock()
				if m.state == StateSleeping && m.flight == nil {
					m.state = StateReady
					m.wakeSeq.Add(1)
					m.lastError = ""
					m.lastActiveAt = m.opts.Now()
				}
				m.mu.Unlock()
			}
		}
		cancel()
		return
	}
	if m.state != StateReady {
		m.mu.Unlock()
		return
	}
	if m.opts.IdleTimeout <= 0 {
		m.mu.Unlock()
		return
	}
	if !m.keepAliveUntil.IsZero() && now.Before(m.keepAliveUntil) {
		m.mu.Unlock()
		return
	}
	deadline := m.computeSleepDeadlineLocked(now, 0)
	if now.Before(deadline) {
		m.mu.Unlock()
		return
	}

	drain := m.startDrainLocked()
	m.mu.Unlock()

	// Last-moment check before closing browser: if a WS stream just connected, abort drain back to READY.
	if m.inUse() {
		m.mu.Lock()
		m.state = StateReady
		m.lastActiveAt = m.opts.Now()
		drain.state = m.state
		m.drain = nil
		close(drain.done)
		m.mu.Unlock()
		return
	}

	m.finishDrain(drain, m.executeGracefulStop(context.Background()), true)
}
