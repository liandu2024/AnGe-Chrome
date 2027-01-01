package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// MaxTelemetryDomains caps the per-workspace sanitized domain telemetry ring buffer.
	MaxTelemetryDomains = 200

	// MaxTelemetrySamplePaths caps the number of sanitized pathname samples retained per domain.
	MaxTelemetrySamplePaths = 3

	maxInFlightTelemetryReqs = 2048
)

// DomainTelemetry summarizes sanitized network activity aggregated by normalized domain across all browser targets.
type DomainTelemetry struct {
	Domain         string   `json:"domain"`
	Scheme         string   `json:"scheme,omitempty"`
	Port           int      `json:"port,omitempty"`
	ResourceTypes  []string `json:"resourceTypes"`
	TotalCount     int      `json:"totalCount"`
	FailCount      int      `json:"failCount"`
	FromCacheCount int      `json:"fromCacheCount"`
	LastStatus     int      `json:"lastStatus"`
	LastError      string   `json:"lastError"`
	RemoteIP       string   `json:"remoteIp,omitempty"`
	MaxElapsedMs   int64    `json:"maxElapsedMs"`
	SamplePaths    []string `json:"samplePaths,omitempty"`
	FirstSeenMs    int64    `json:"firstSeenMs"`
	UpdatedAtMs    int64    `json:"updatedAtMs"`
	Seq            uint64   `json:"seq"`
}

// TelemetrySnapshot represents a point-in-time or incremental (sinceSeq) workspace network telemetry view.
type TelemetrySnapshot struct {
	Seq         uint64            `json:"seq"`
	ActiveURL   string            `json:"activeUrl"`
	ActiveTitle string            `json:"activeTitle"`
	Domains     []DomainTelemetry `json:"domains"`
}

// ReloadOptions configures workspace page reload, cache flush, or history back/forward navigation.
type ReloadOptions struct {
	TargetID          string
	IgnoreCache       bool
	ClearBrowserCache bool
	Action            string // "reload" (default), "back", "forward"
}

// WorkspaceTroubleshooter is an optional capability implemented by *Client for browser-wide network telemetry,
// cache-flushing reloads, and full session trace reset.
type WorkspaceTroubleshooter interface {
	Telemetry() *TelemetryCollector
	ExistingTelemetry() *TelemetryCollector
	ReloadWorkspace(ctx context.Context, opts ReloadOptions) error
	ResetWorkspaceSession(ctx context.Context) error
}

type inFlightTelemetryReq struct {
	domain         string
	scheme         string
	port           int
	resType        string
	startSec       float64
	createdMs      int64
	gotHealthyResp bool
	lastRespStatus int
}

type trackedPageTarget struct {
	targetID string
	url      string
	title    string
	order    uint64
}

type telemetryRPCResp struct {
	result json.RawMessage
	err    error
}

const maxTelemetryEventQueueSize = 4096

type telemetryEvent struct {
	sessionID string
	method    string
	params    json.RawMessage
}

type telemetryEventQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	ring   []telemetryEvent
	head   int
	count  int
	closed bool
}

func newTelemetryEventQueue() *telemetryEventQueue {
	q := &telemetryEventQueue{
		ring: make([]telemetryEvent, maxTelemetryEventQueueSize),
	}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *telemetryEventQueue) push(ev telemetryEvent) {
	q.mu.Lock()
	if !q.closed {
		if q.count == len(q.ring) {
			// Bounded ring: evict oldest event so high-traffic pages never OOM.
			q.ring[q.head] = ev
			q.head = (q.head + 1) % len(q.ring)
		} else {
			tail := (q.head + q.count) % len(q.ring)
			q.ring[tail] = ev
			q.count++
		}
		q.cond.Signal()
	}
	q.mu.Unlock()
}

func (q *telemetryEventQueue) pop() (telemetryEvent, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.count == 0 && !q.closed {
		q.cond.Wait()
	}
	if q.count == 0 {
		return telemetryEvent{}, false
	}
	ev := q.ring[q.head]
	q.ring[q.head] = telemetryEvent{}
	q.head = (q.head + 1) % len(q.ring)
	q.count--
	return ev, true
}

func (q *telemetryEventQueue) close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		for i := range q.ring {
			q.ring[i] = telemetryEvent{}
		}
		q.head = 0
		q.count = 0
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

type telemetryConn struct {
	collector *TelemetryCollector
	ws        *wsConn

	published atomic.Bool
	nextID    atomic.Int64
	pendingMu sync.Mutex
	pending   map[int]chan telemetryRPCResp
	closedErr error

	events *telemetryEventQueue

	sessMu          sync.Mutex
	attachedSession map[string]string // sessionID -> targetID
	attachedTarget  map[string]string // targetID -> sessionID
	enabledSessions map[string]bool

	startGen  uint64
	enableSem chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

func newTelemetryConn(collector *TelemetryCollector, ws *wsConn, startGen uint64) *telemetryConn {
	tc := &telemetryConn{
		collector:       collector,
		ws:              ws,
		pending:         make(map[int]chan telemetryRPCResp),
		events:          newTelemetryEventQueue(),
		attachedSession: make(map[string]string),
		attachedTarget:  make(map[string]string),
		enabledSessions: make(map[string]bool),
		startGen:        startGen,
		enableSem:       make(chan struct{}, 8),
		done:            make(chan struct{}),
	}
	go tc.readLoop()
	go tc.eventLoop()
	return tc
}

func (tc *telemetryConn) isStale() bool {
	if tc == nil || tc.collector == nil {
		return true
	}
	tc.collector.connMu.Lock()
	stale := tc.collector.stopGen != tc.startGen
	tc.collector.connMu.Unlock()
	return stale
}

func (tc *telemetryConn) isClosed() bool {
	select {
	case <-tc.done:
		return true
	default:
		return false
	}
}

func (tc *telemetryConn) closeWithError(cause error, notifyCollector bool) {
	tc.closeOnce.Do(func() {
		if cause == nil {
			cause = errors.New("cdp telemetry connection closed")
		}
		tc.events.close()
		_ = tc.ws.setDeadline(time.Now().Add(100 * time.Millisecond))
		_ = tc.ws.writeFrame(0x8, nil)
		_ = tc.ws.Close()

		tc.pendingMu.Lock()
		tc.closedErr = cause
		for id, ch := range tc.pending {
			ch <- telemetryRPCResp{err: cause}
			delete(tc.pending, id)
		}
		tc.pendingMu.Unlock()

		close(tc.done)
		if notifyCollector && tc.published.Load() && tc.collector != nil {
			tc.collector.onConnDropped(tc)
		}
	})
}

func (tc *telemetryConn) readLoop() {
	for {
		msg, err := tc.ws.readTextMessage()
		if err != nil {
			tc.closeWithError(err, true)
			return
		}
		var env rpcEnvelope
		if err := json.Unmarshal(msg, &env); err != nil {
			continue
		}
		if env.ID == 0 && env.Method != "" {
			tc.events.push(telemetryEvent{
				sessionID: env.SessionID,
				method:    env.Method,
				params:    env.Params,
			})
			continue
		}
		if env.ID != 0 {
			var resp telemetryRPCResp
			if env.Error != nil {
				resp.err = fmt.Errorf("cdp %d: %s", env.Error.Code, env.Error.Message)
			} else {
				resp.result = env.Result
			}
			tc.pendingMu.Lock()
			ch, ok := tc.pending[env.ID]
			if ok {
				delete(tc.pending, env.ID)
			}
			tc.pendingMu.Unlock()
			if ok {
				ch <- resp
			}
		}
	}
}

func (tc *telemetryConn) callRPC(ctx context.Context, sessionID, method string, params any, resultDst any) error {
	id := int(tc.nextID.Add(1))
	ch := make(chan telemetryRPCResp, 1)

	tc.pendingMu.Lock()
	if tc.closedErr != nil {
		err := tc.closedErr
		tc.pendingMu.Unlock()
		return err
	}
	tc.pending[id] = ch
	tc.pendingMu.Unlock()

	raw, err := json.Marshal(rpcRequest{
		ID:        id,
		Method:    method,
		Params:    params,
		SessionID: sessionID,
	})
	if err != nil {
		tc.pendingMu.Lock()
		delete(tc.pending, id)
		tc.pendingMu.Unlock()
		return err
	}

	if err := tc.ws.writeFrameContext(ctx, 0x1, raw); err != nil {
		tc.pendingMu.Lock()
		delete(tc.pending, id)
		tc.pendingMu.Unlock()
		if ctx.Err() == nil {
			tc.closeWithError(err, true)
		}
		return err
	}

	select {
	case resp := <-ch:
		if resp.err != nil {
			return fmt.Errorf("cdp %s error: %w", method, resp.err)
		}
		if resultDst != nil && len(resp.result) > 0 {
			if err := json.Unmarshal(resp.result, resultDst); err != nil {
				return fmt.Errorf("cdp %s decode: %w", method, err)
			}
		}
		return nil
	case <-tc.done:
		return errors.New("cdp telemetry connection closed during rpc")
	case <-ctx.Done():
		tc.pendingMu.Lock()
		delete(tc.pending, id)
		tc.pendingMu.Unlock()
		return ctx.Err()
	}
}

func isTelemetryEligibleTargetType(typ string) bool {
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case "page", "iframe", "worker", "service_worker", "shared_worker":
		return true
	default:
		return false
	}
}

func (tc *telemetryConn) markSessionAndShouldEnable(sessionID, targetID string) bool {
	tc.sessMu.Lock()
	defer tc.sessMu.Unlock()
	if sessionID == "" {
		return false
	}
	if targetID != "" {
		tc.attachedSession[sessionID] = targetID
		tc.attachedTarget[targetID] = sessionID
	}
	if tc.enabledSessions[sessionID] {
		return false
	}
	tc.enabledSessions[sessionID] = true
	return true
}

func (tc *telemetryConn) hasTargetAttached(targetID string) bool {
	tc.sessMu.Lock()
	_, ok := tc.attachedTarget[targetID]
	tc.sessMu.Unlock()
	return ok
}

func (tc *telemetryConn) forgetSession(sessionID, targetID string) {
	tc.sessMu.Lock()
	defer tc.sessMu.Unlock()
	if sessionID != "" {
		if tid := tc.attachedSession[sessionID]; tid != "" {
			delete(tc.attachedTarget, tid)
		}
		delete(tc.attachedSession, sessionID)
		delete(tc.enabledSessions, sessionID)
	}
	if targetID != "" {
		if sid := tc.attachedTarget[targetID]; sid != "" {
			delete(tc.attachedSession, sid)
			delete(tc.enabledSessions, sid)
		}
		delete(tc.attachedTarget, targetID)
	}
}

func (tc *telemetryConn) enableSessionNetwork(ctx context.Context, sessionID, targetID, targetType string) {
	if !isTelemetryEligibleTargetType(targetType) {
		return
	}
	if !tc.markSessionAndShouldEnable(sessionID, targetID) {
		return
	}
	_ = tc.callRPC(ctx, sessionID, "Network.enable", map[string]any{
		"maxPostDataSize":       0,
		"maxResourceBufferSize": 0,
		"maxTotalBufferSize":    0,
	}, nil)
	normType := strings.ToLower(strings.TrimSpace(targetType))
	if normType == "page" || normType == "iframe" {
		_ = tc.callRPC(ctx, sessionID, "Target.setAutoAttach", map[string]any{
			"autoAttach":             true,
			"waitForDebuggerOnStart": false,
			"flatten":                true,
		}, nil)
	}
}

func (tc *telemetryConn) eventLoop() {
	for {
		ev, ok := tc.events.pop()
		if !ok {
			return
		}
		switch ev.method {
		case "Target.attachedToTarget":
			var payload struct {
				SessionID          string `json:"sessionId"`
				WaitingForDebugger bool   `json:"waitingForDebugger"`
				TargetInfo         struct {
					TargetID string `json:"targetId"`
					Type     string `json:"type"`
					Title    string `json:"title"`
					URL      string `json:"url"`
				} `json:"targetInfo"`
			}
			if err := json.Unmarshal(ev.params, &payload); err != nil || strings.TrimSpace(payload.SessionID) == "" {
				continue
			}
			if payload.TargetInfo.Type == "page" && !tc.isStale() {
				tc.collector.upsertPageTarget(payload.TargetInfo.TargetID, payload.TargetInfo.URL, payload.TargetInfo.Title)
			}
			// Spawn bounded session Network.enable asynchronously so eventLoop never blocks reading responses.
			go func(sid, tid, typ string, waiting bool) {
				select {
				case tc.enableSem <- struct{}{}:
				case <-tc.done:
					return
				}
				defer func() { <-tc.enableSem }()
				opCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				stopDone := make(chan struct{})
				go func() {
					select {
					case <-tc.done:
						cancel()
					case <-stopDone:
					}
				}()
				defer close(stopDone)
				tc.enableSessionNetwork(opCtx, sid, tid, typ)
				if waiting {
					_ = tc.callRPC(opCtx, sid, "Runtime.runIfWaitingForDebugger", nil, nil)
				}
			}(payload.SessionID, payload.TargetInfo.TargetID, payload.TargetInfo.Type, payload.WaitingForDebugger)

		case "Target.targetInfoChanged", "Target.targetCreated":
			var payload struct {
				TargetInfo struct {
					TargetID string `json:"targetId"`
					Type     string `json:"type"`
					Title    string `json:"title"`
					URL      string `json:"url"`
				} `json:"targetInfo"`
			}
			if err := json.Unmarshal(ev.params, &payload); err == nil && payload.TargetInfo.Type == "page" && !tc.isStale() {
				tc.collector.upsertPageTarget(payload.TargetInfo.TargetID, payload.TargetInfo.URL, payload.TargetInfo.Title)
			}

		case "Target.detachedFromTarget":
			var payload struct {
				SessionID string `json:"sessionId"`
				TargetID  string `json:"targetId"`
			}
			if err := json.Unmarshal(ev.params, &payload); err == nil {
				tc.forgetSession(payload.SessionID, payload.TargetID)
				if !tc.isStale() {
					tc.collector.dropSessionInFlight(payload.SessionID)
				}
			}

		case "Target.targetDestroyed":
			var payload struct {
				TargetID string `json:"targetId"`
			}
			if err := json.Unmarshal(ev.params, &payload); err == nil && payload.TargetID != "" {
				tc.forgetSession("", payload.TargetID)
				if !tc.isStale() {
					tc.collector.removePageTarget(payload.TargetID)
				}
			}

		case "Network.requestWillBeSent":
			if !tc.isStale() {
				tc.collector.handleRequestWillBeSent(ev.sessionID, ev.params)
			}
		case "Network.responseReceived":
			if !tc.isStale() {
				tc.collector.handleResponseReceived(ev.sessionID, ev.params)
			}
		case "Network.loadingFinished":
			if !tc.isStale() {
				tc.collector.handleLoadingFinished(ev.sessionID, ev.params)
			}
		case "Network.loadingFailed":
			if !tc.isStale() {
				tc.collector.handleLoadingFailed(ev.sessionID, ev.params)
			}
		}
	}
}

// TelemetryCollector maintains a Browser-wide flattened multi-target CDP Network session
// and aggregates strictly sanitized domain-level telemetry into a bounded 200-domain ring buffer.
type TelemetryCollector struct {
	client *Client

	startMu sync.Mutex // serializes EnsureStarted bootstrap outside connMu to prevent re-entrant deadlocks

	connMu  sync.Mutex
	conn    *telemetryConn
	stopGen uint64

	mu          sync.RWMutex
	seq         uint64
	clearGen    uint64
	evictGen    uint64
	domains     map[string]*DomainTelemetry
	inFlight    map[string]inFlightTelemetryReq // key: sessionID + "\x00" + requestID
	pageTargets map[string]*trackedPageTarget
	pageOrder   uint64

	subMu  sync.Mutex
	nextID uint64
	subs   map[uint64]chan struct{}
}

// NewTelemetryCollector constructs a TelemetryCollector bound to client.
func NewTelemetryCollector(client *Client) *TelemetryCollector {
	return &TelemetryCollector{
		client:      client,
		domains:     make(map[string]*DomainTelemetry),
		inFlight:    make(map[string]inFlightTelemetryReq),
		pageTargets: make(map[string]*trackedPageTarget),
		subs:        make(map[uint64]chan struct{}),
	}
}

// EnsureStarted opens and bootstraps the Browser-level CDP WebSocket if not already active.
func (c *TelemetryCollector) EnsureStarted(ctx context.Context) error {
	if c == nil || c.client == nil {
		return errors.New("cdp telemetry client is nil")
	}

	c.startMu.Lock()
	defer c.startMu.Unlock()

	c.connMu.Lock()
	if c.conn != nil && !c.conn.isClosed() {
		c.connMu.Unlock()
		return nil
	}
	gen := c.stopGen
	c.connMu.Unlock()

	wsURL, err := c.client.browserWSURL(ctx)
	if err != nil {
		return err
	}
	ws, err := c.client.dialCDPWS(ctx, wsURL)
	if err != nil {
		return err
	}
	_ = ws.setDeadline(time.Time{})

	// Bootstrap all initial CDP RPCs completely outside connMu (tc.published is false so closeWithError
	// can never re-enter connMu via onConnDropped).
	tc := newTelemetryConn(c, ws, gen)
	if err := tc.callRPC(ctx, "", "Target.setAutoAttach", map[string]any{
		"autoAttach":             true,
		"waitForDebuggerOnStart": false,
		"flatten":                true,
	}, nil); err != nil {
		tc.closeWithError(err, false)
		return err
	}

	if err := tc.callRPC(ctx, "", "Target.setDiscoverTargets", map[string]any{
		"discover": true,
	}, nil); err != nil && ctx.Err() != nil {
		tc.closeWithError(err, false)
		return err
	}

	var targetsRes struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
			Title    string `json:"title"`
			URL      string `json:"url"`
		} `json:"targetInfos"`
	}
	if err := tc.callRPC(ctx, "", "Target.getTargets", nil, &targetsRes); err != nil {
		tc.closeWithError(err, false)
		return err
	}
	for _, t := range targetsRes.TargetInfos {
		if ctx.Err() != nil {
			tc.closeWithError(ctx.Err(), false)
			return ctx.Err()
		}
		if t.Type == "page" && !tc.isStale() {
			c.upsertPageTarget(t.TargetID, t.URL, t.Title)
		}
		if !isTelemetryEligibleTargetType(t.Type) || strings.TrimSpace(t.TargetID) == "" {
			continue
		}
		if tc.hasTargetAttached(t.TargetID) {
			continue
		}
		var attachRes struct {
			SessionID string `json:"sessionId"`
		}
		if aErr := tc.callRPC(ctx, "", "Target.attachToTarget", map[string]any{
			"targetId": t.TargetID,
			"flatten":  true,
		}, &attachRes); aErr == nil && strings.TrimSpace(attachRes.SessionID) != "" {
			tc.enableSessionNetwork(ctx, attachRes.SessionID, t.TargetID, t.Type)
		} else if ctx.Err() != nil {
			tc.closeWithError(ctx.Err(), false)
			return ctx.Err()
		}
	}

	if tc.isClosed() {
		return errors.New("cdp telemetry websocket closed during startup")
	}

	c.connMu.Lock()
	if c.stopGen != gen || tc.isClosed() {
		c.connMu.Unlock()
		tc.closeWithError(errors.New("cdp telemetry stopped during startup"), false)
		return errors.New("cdp telemetry stopped during startup")
	}
	c.conn = tc
	tc.published.Store(true)
	c.connMu.Unlock()

	if tc.isClosed() {
		c.onConnDropped(tc)
		return errors.New("cdp telemetry websocket closed right after publish")
	}
	return nil
}

func (c *TelemetryCollector) onConnDropped(tc *telemetryConn) {
	c.connMu.Lock()
	matched := c.conn == tc
	if matched {
		c.conn = nil
	}
	c.connMu.Unlock()

	if matched {
		c.mu.Lock()
		clear(c.inFlight)
		c.mu.Unlock()
		c.notifySubscribers()
	}
}

// StopAndRelease closes any active Browser WebSocket and releases all in-memory telemetry buffers
// (invoked when the browser closes, resets, or transitions to SLEEPING).
func (c *TelemetryCollector) StopAndRelease() {
	if c == nil {
		return
	}
	c.connMu.Lock()
	c.stopGen++
	tc := c.conn
	c.conn = nil
	c.connMu.Unlock()

	if tc != nil {
		tc.closeWithError(errors.New("workspace telemetry stopped"), false)
	}

	c.mu.Lock()
	c.domains = make(map[string]*DomainTelemetry)
	c.inFlight = make(map[string]inFlightTelemetryReq)
	c.pageTargets = make(map[string]*trackedPageTarget)
	c.pageOrder = 0
	c.seq = 0
	c.clearGen++
	c.mu.Unlock()

	c.notifySubscribers()
}

// Clear resets only the in-memory domain telemetry ring (preserving all browser cookies, storage, and login sessions)
// and returns the incremented monotonic sequence number.
func (c *TelemetryCollector) Clear() uint64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	c.domains = make(map[string]*DomainTelemetry)
	c.inFlight = make(map[string]inFlightTelemetryReq)
	c.seq++
	c.clearGen++
	newSeq := c.seq
	c.mu.Unlock()

	c.notifySubscribers()
	return newSeq
}

// ClearGen returns the monotonically increasing generation bumped on every Clear or StopAndRelease.
func (c *TelemetryCollector) ClearGen() uint64 {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	gen := c.clearGen
	c.mu.RUnlock()
	return gen
}

// Subscribe registers an event notification channel signaled whenever telemetry state mutates.
func (c *TelemetryCollector) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	c.subMu.Lock()
	c.nextID++
	id := c.nextID
	c.subs[id] = ch
	c.subMu.Unlock()

	unsub := func() {
		c.subMu.Lock()
		delete(c.subs, id)
		c.subMu.Unlock()
	}
	return ch, unsub
}

func (c *TelemetryCollector) notifySubscribers() {
	c.subMu.Lock()
	for _, ch := range c.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	c.subMu.Unlock()
}

// Snapshot returns the current monotonic sequence number, sanitized active page URL/title,
// and all domain records updated after sinceSeq (sinceSeq == 0 returns all retained domains).
func (c *TelemetryCollector) Snapshot(sinceSeq uint64) TelemetrySnapshot {
	snap, _, _ := c.SnapshotWithMeta(sinceSeq)
	return snap
}

// SnapshotWithMeta atomically reads the telemetry snapshot together with clearGen and evictGen under one lock
// so SSE loops never miss a concurrent Clear() or 200-domain eviction.
func (c *TelemetryCollector) SnapshotWithMeta(sinceSeq uint64) (TelemetrySnapshot, uint64, uint64) {
	if c == nil {
		return TelemetrySnapshot{Domains: []DomainTelemetry{}}, 0, 0
	}
	c.mu.RLock()
	seq := c.seq
	clearGen := c.clearGen
	evictGen := c.evictGen
	activeURL, activeTitle := c.selectActivePageLocked()
	domains := make([]DomainTelemetry, 0, len(c.domains))
	for _, d := range c.domains {
		if sinceSeq > 0 && d.Seq <= sinceSeq {
			continue
		}
		cp := *d
		if len(d.ResourceTypes) > 0 {
			cp.ResourceTypes = append([]string(nil), d.ResourceTypes...)
		} else {
			cp.ResourceTypes = []string{}
		}
		if len(d.SamplePaths) > 0 {
			cp.SamplePaths = append([]string(nil), d.SamplePaths...)
		}
		domains = append(domains, cp)
	}
	c.mu.RUnlock()

	sort.Slice(domains, func(i, j int) bool {
		if domains[i].FirstSeenMs != domains[j].FirstSeenMs {
			return domains[i].FirstSeenMs < domains[j].FirstSeenMs
		}
		if domains[i].Seq != domains[j].Seq {
			return domains[i].Seq < domains[j].Seq
		}
		return domains[i].Domain < domains[j].Domain
	})

	return TelemetrySnapshot{
		Seq:         seq,
		ActiveURL:   activeURL,
		ActiveTitle: activeTitle,
		Domains:     domains,
	}, clearGen, evictGen
}

func (c *TelemetryCollector) selectActivePageLocked() (string, string) {
	var best *trackedPageTarget
	for _, pt := range c.pageTargets {
		if best == nil {
			best = pt
			continue
		}
		bestBlank := isReusableInitialURL(best.url)
		curBlank := isReusableInitialURL(pt.url)
		if bestBlank && !curBlank {
			best = pt
			continue
		}
		if bestBlank == curBlank && pt.order > best.order {
			best = pt
		}
	}
	if best == nil {
		return "", ""
	}
	return best.url, best.title
}

func (c *TelemetryCollector) upsertPageTarget(targetID, rawURL, rawTitle string) {
	if strings.TrimSpace(targetID) == "" {
		return
	}
	cleanURL := SanitizeActivePageURL(rawURL)
	cleanTitle := SanitizeActivePageTitle(rawURL, rawTitle)

	c.mu.Lock()
	existing, ok := c.pageTargets[targetID]
	changed := false
	if !ok {
		c.pageOrder++
		c.pageTargets[targetID] = &trackedPageTarget{
			targetID: targetID,
			url:      cleanURL,
			title:    cleanTitle,
			order:    c.pageOrder,
		}
		changed = true
	} else if existing.url != cleanURL || existing.title != cleanTitle {
		existing.url = cleanURL
		existing.title = cleanTitle
		changed = true
	}
	if changed {
		c.seq++
	}
	c.mu.Unlock()

	if changed {
		c.notifySubscribers()
	}
}

func (c *TelemetryCollector) removePageTarget(targetID string) {
	c.mu.Lock()
	_, existed := c.pageTargets[targetID]
	if existed {
		delete(c.pageTargets, targetID)
		c.seq++
	}
	c.mu.Unlock()

	if existed {
		c.notifySubscribers()
	}
}

func (c *TelemetryCollector) dropSessionInFlight(sessionID string) {
	if sessionID == "" {
		return
	}
	prefix := sessionID + "\x00"
	c.mu.Lock()
	for k := range c.inFlight {
		if strings.HasPrefix(k, prefix) {
			delete(c.inFlight, k)
		}
	}
	c.mu.Unlock()
}

// SanitizeActivePageURL strips credentials, query and fragment from structured
// page URLs. Opaque URLs can contain entire documents, credentials or local paths.
func SanitizeActivePageURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	switch u.Scheme {
	case "about":
		switch strings.ToLower(u.Opaque) {
		case "blank", "srcdoc":
			return "about:" + u.Opaque
		}
		return ""
	case "http", "https", "ws", "wss", "chrome", "chrome-extension":
		if u.Hostname() == "" || u.Opaque != "" {
			return ""
		}
	default:
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// SanitizeActivePageTitle also handles untitled pages where Chrome uses a URL
// as the display title. Do not expose titles from discarded document URLs.
func SanitizeActivePageTitle(rawURL, rawTitle string) string {
	title := strings.TrimSpace(StripInternalFocusTitleTag(strings.TrimSpace(rawTitle)))
	if title == "" || SanitizeActivePageURL(rawURL) == "" {
		return ""
	}
	if title == strings.TrimSpace(rawURL) {
		return SanitizeActivePageURL(rawURL)
	}
	if u, err := url.Parse(title); err == nil && (u.Host != "" || u.Opaque != "") {
		switch u.Scheme {
		case "http", "https", "ws", "wss", "chrome", "chrome-extension", "about", "data", "blob", "javascript", "file":
			return SanitizeActivePageURL(title)
		}
	}
	return title
}

func parseSanitizedTelemetryURL(raw string) (domain string, scheme string, port int, samplePath string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", 0, "", false
	}
	lower := strings.ToLower(trimmed)
	for _, ignoredPrefix := range []string{
		"data:",
		"blob:",
		"about:",
		"chrome:",
		"chrome-extension:",
		"devtools:",
		"javascript:",
		"file:",
	} {
		if strings.HasPrefix(lower, ignoredPrefix) {
			return "", "", 0, "", false
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", 0, "", false
	}
	scheme = strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" && scheme != "ws" && scheme != "wss" {
		return "", "", 0, "", false
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if host == "" {
		return "", "", 0, "", false
	}
	if portStr := strings.TrimSpace(u.Port()); portStr != "" {
		if p, pErr := strconv.Atoi(portStr); pErr == nil && p >= 1 && p <= 65535 {
			port = p
		}
	}
	if port == 0 {
		if scheme == "https" || scheme == "wss" {
			port = 443
		} else {
			port = 80
		}
	}
	cleanPath := u.Path
	if cleanPath == "" {
		cleanPath = "/"
	} else if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}
	if len(cleanPath) > 160 {
		cleanPath = cleanPath[:160]
	}
	return host, scheme, port, cleanPath, true
}

func isBenignTelemetryError(errText string) bool {
	upper := strings.ToUpper(strings.TrimSpace(errText))
	if upper == "" {
		return false
	}
	return strings.Contains(upper, "ERR_ABORTED") ||
		strings.Contains(upper, "ERR_CACHE_OPERATION_NOT_SUPPORTED")
}

func normalizeTelemetryResourceType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "document":
		return "Document"
	case "image":
		return "Image"
	case "media":
		return "Media"
	case "xhr":
		return "XHR"
	case "fetch":
		return "Fetch"
	case "script":
		return "Script"
	case "stylesheet":
		return "Stylesheet"
	case "font":
		return "Font"
	case "websocket":
		return "WebSocket"
	default:
		return "Other"
	}
}

func sanitizeRemoteIP(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	trimmed = strings.TrimPrefix(strings.TrimSuffix(trimmed, "]"), "[")
	if ip := net.ParseIP(trimmed); ip != nil {
		return ip.String()
	}
	return ""
}

func (c *TelemetryCollector) getOrCreateDomainLocked(domain string, nowMs int64) *DomainTelemetry {
	if existing, ok := c.domains[domain]; ok {
		return existing
	}
	if len(c.domains) >= MaxTelemetryDomains {
		c.evictOneDomainLocked()
	}
	dt := &DomainTelemetry{
		Domain:        domain,
		ResourceTypes: []string{},
		FirstSeenMs:   nowMs,
		UpdatedAtMs:   nowMs,
	}
	c.domains[domain] = dt
	return dt
}

func (c *TelemetryCollector) evictOneDomainLocked() {
	var victimKey string
	var victim *DomainTelemetry

	// Pass 1: prefer evicting the oldest domain with FailCount == 0.
	for k, d := range c.domains {
		if d.FailCount != 0 {
			continue
		}
		if victim == nil || d.FirstSeenMs < victim.FirstSeenMs || (d.FirstSeenMs == victim.FirstSeenMs && d.Seq < victim.Seq) {
			victimKey = k
			victim = d
		}
	}
	// Pass 2: if all 200 domains have errors, evict the oldest domain overall.
	if victim == nil {
		for k, d := range c.domains {
			if victim == nil || d.FirstSeenMs < victim.FirstSeenMs || (d.FirstSeenMs == victim.FirstSeenMs && d.Seq < victim.Seq) {
				victimKey = k
				victim = d
			}
		}
	}
	if victimKey != "" {
		delete(c.domains, victimKey)
		c.evictGen++
	}
}

func addUniqueStringCapped(slice []string, val string, capLimit int) []string {
	if val == "" {
		return slice
	}
	for _, s := range slice {
		if s == val {
			return slice
		}
	}
	if capLimit > 0 && len(slice) >= capLimit {
		return slice
	}
	return append(slice, val)
}

func (c *TelemetryCollector) putInFlightLocked(key string, req inFlightTelemetryReq) {
	if _, exists := c.inFlight[key]; !exists && len(c.inFlight) >= maxInFlightTelemetryReqs {
		var oldestKey string
		var oldestMs int64 = math.MaxInt64
		for k, v := range c.inFlight {
			if v.createdMs < oldestMs {
				oldestMs = v.createdMs
				oldestKey = k
			}
		}
		if oldestKey != "" {
			delete(c.inFlight, oldestKey)
		}
	}
	c.inFlight[key] = req
}

func computeElapsedMs(startSec, endSec float64) int64 {
	if startSec <= 0 || endSec <= startSec {
		return 0
	}
	ms := int64(math.Round((endSec - startSec) * 1000))
	if ms < 0 {
		return 0
	}
	return ms
}

type cdpTelemetryResponseFields struct {
	URL               string `json:"url"`
	Status            int    `json:"status"`
	RemoteIPAddress   string `json:"remoteIPAddress"`
	FromDiskCache     bool   `json:"fromDiskCache"`
	FromServiceWorker bool   `json:"fromServiceWorker"`
	FromPrefetchCache bool   `json:"fromPrefetchCache"`
}

func (c *TelemetryCollector) handleRequestWillBeSent(sessionID string, rawParams json.RawMessage) {
	var ev struct {
		RequestID string  `json:"requestId"`
		Timestamp float64 `json:"timestamp"`
		Type      string  `json:"type"`
		Request   struct {
			URL string `json:"url"`
		} `json:"request"`
		RedirectResponse *cdpTelemetryResponseFields `json:"redirectResponse"`
	}
	if err := json.Unmarshal(rawParams, &ev); err != nil || ev.RequestID == "" {
		return
	}

	nowMs := time.Now().UnixMilli()
	key := sessionID + "\x00" + ev.RequestID

	c.mu.Lock()
	mutated := false

	// If this requestId previously issued an HTTP redirect hop, finalize the previous domain's response metrics first.
	if ev.RedirectResponse != nil {
		if prev, ok := c.inFlight[key]; ok {
			if dom, exists := c.domains[prev.domain]; exists {
				if ev.RedirectResponse.Status > 0 {
					dom.LastStatus = ev.RedirectResponse.Status
					if ev.RedirectResponse.Status >= 200 && ev.RedirectResponse.Status < 400 {
						dom.LastError = ""
					}
				}
				if ev.RedirectResponse.FromDiskCache || ev.RedirectResponse.FromServiceWorker || ev.RedirectResponse.FromPrefetchCache {
					dom.FromCacheCount++
				}
				if ip := sanitizeRemoteIP(ev.RedirectResponse.RemoteIPAddress); ip != "" {
					dom.RemoteIP = ip
				}
				if el := computeElapsedMs(prev.startSec, ev.Timestamp); el > dom.MaxElapsedMs {
					dom.MaxElapsedMs = el
				}
				dom.UpdatedAtMs = nowMs
				c.seq++
				dom.Seq = c.seq
				mutated = true
			}
		}
	}

	domain, scheme, port, samplePath, ok := parseSanitizedTelemetryURL(ev.Request.URL)
	if !ok {
		delete(c.inFlight, key)
		c.mu.Unlock()
		if mutated {
			c.notifySubscribers()
		}
		return
	}

	resType := normalizeTelemetryResourceType(ev.Type)
	dom := c.getOrCreateDomainLocked(domain, nowMs)
	dom.TotalCount++
	if scheme != "" {
		dom.Scheme = scheme
	}
	if port > 0 {
		dom.Port = port
	}
	dom.ResourceTypes = addUniqueStringCapped(dom.ResourceTypes, resType, 16)
	dom.SamplePaths = addUniqueStringCapped(dom.SamplePaths, samplePath, MaxTelemetrySamplePaths)
	dom.UpdatedAtMs = nowMs
	c.seq++
	dom.Seq = c.seq

	c.putInFlightLocked(key, inFlightTelemetryReq{
		domain:    domain,
		scheme:    scheme,
		port:      port,
		resType:   resType,
		startSec:  ev.Timestamp,
		createdMs: nowMs,
	})
	c.mu.Unlock()

	c.notifySubscribers()
}

func (c *TelemetryCollector) handleResponseReceived(sessionID string, rawParams json.RawMessage) {
	var ev struct {
		RequestID string                     `json:"requestId"`
		Timestamp float64                    `json:"timestamp"`
		Type      string                     `json:"type"`
		Response  cdpTelemetryResponseFields `json:"response"`
	}
	if err := json.Unmarshal(rawParams, &ev); err != nil || ev.RequestID == "" {
		return
	}

	nowMs := time.Now().UnixMilli()
	key := sessionID + "\x00" + ev.RequestID

	c.mu.Lock()
	req, hasReq := c.inFlight[key]
	domain := req.domain
	scheme := req.scheme
	port := req.port
	var samplePath string
	if domain == "" {
		var ok bool
		domain, scheme, port, samplePath, ok = parseSanitizedTelemetryURL(ev.Response.URL)
		if !ok {
			c.mu.Unlock()
			return
		}
	}

	dom := c.getOrCreateDomainLocked(domain, nowMs)
	if !hasReq {
		dom.TotalCount++
		if samplePath != "" {
			dom.SamplePaths = addUniqueStringCapped(dom.SamplePaths, samplePath, MaxTelemetrySamplePaths)
		}
	}
	if scheme != "" {
		dom.Scheme = scheme
	}
	if port > 0 {
		dom.Port = port
	}
	if ev.Type != "" {
		dom.ResourceTypes = addUniqueStringCapped(dom.ResourceTypes, normalizeTelemetryResourceType(ev.Type), 16)
	}
	if ev.Response.Status > 0 {
		dom.LastStatus = ev.Response.Status
		if ev.Response.Status >= 200 && ev.Response.Status < 400 {
			// Latest response succeeded: clear stale transient error text so recovered hosts are not stuck as failing.
			dom.LastError = ""
			if hasReq {
				req.gotHealthyResp = true
				req.lastRespStatus = ev.Response.Status
				c.inFlight[key] = req
			}
		} else if hasReq {
			req.lastRespStatus = ev.Response.Status
			c.inFlight[key] = req
		}
	}
	if ev.Response.FromDiskCache || ev.Response.FromServiceWorker || ev.Response.FromPrefetchCache {
		dom.FromCacheCount++
	}
	if ip := sanitizeRemoteIP(ev.Response.RemoteIPAddress); ip != "" {
		dom.RemoteIP = ip
	}
	if hasReq {
		if el := computeElapsedMs(req.startSec, ev.Timestamp); el > dom.MaxElapsedMs {
			dom.MaxElapsedMs = el
		}
	}
	dom.UpdatedAtMs = nowMs
	c.seq++
	dom.Seq = c.seq
	c.mu.Unlock()

	c.notifySubscribers()
}

func (c *TelemetryCollector) handleLoadingFinished(sessionID string, rawParams json.RawMessage) {
	var ev struct {
		RequestID string  `json:"requestId"`
		Timestamp float64 `json:"timestamp"`
	}
	if err := json.Unmarshal(rawParams, &ev); err != nil || ev.RequestID == "" {
		return
	}

	nowMs := time.Now().UnixMilli()
	key := sessionID + "\x00" + ev.RequestID

	c.mu.Lock()
	req, ok := c.inFlight[key]
	if !ok {
		c.mu.Unlock()
		return
	}
	delete(c.inFlight, key)

	mutated := false
	if dom, exists := c.domains[req.domain]; exists {
		if req.gotHealthyResp {
			dom.LastError = ""
		}
		if el := computeElapsedMs(req.startSec, ev.Timestamp); el > dom.MaxElapsedMs {
			dom.MaxElapsedMs = el
		}
		dom.UpdatedAtMs = nowMs
		c.seq++
		dom.Seq = c.seq
		mutated = true
	}
	c.mu.Unlock()

	if mutated {
		c.notifySubscribers()
	}
}

func (c *TelemetryCollector) handleLoadingFailed(sessionID string, rawParams json.RawMessage) {
	var ev struct {
		RequestID     string  `json:"requestId"`
		Timestamp     float64 `json:"timestamp"`
		Type          string  `json:"type"`
		ErrorText     string  `json:"errorText"`
		BlockedReason string  `json:"blockedReason"`
		Canceled      bool    `json:"canceled"`
	}
	if err := json.Unmarshal(rawParams, &ev); err != nil || ev.RequestID == "" {
		return
	}

	nowMs := time.Now().UnixMilli()
	key := sessionID + "\x00" + ev.RequestID

	c.mu.Lock()
	req, ok := c.inFlight[key]
	if !ok {
		c.mu.Unlock()
		return
	}
	delete(c.inFlight, key)

	// Routine browser cancellations (SPA route swaps, AbortController, video ABR switch, HTTP 206 media range abort,
	// or Chrome cache-operation noise) are not network failures.
	if strings.TrimSpace(ev.BlockedReason) == "" {
		if ev.Canceled || isBenignTelemetryError(ev.ErrorText) {
			c.mu.Unlock()
			return
		}
		if req.lastRespStatus == 206 {
			c.mu.Unlock()
			return
		}
	}

	dom := c.getOrCreateDomainLocked(req.domain, nowMs)
	dom.FailCount++
	if ev.Type != "" {
		dom.ResourceTypes = addUniqueStringCapped(dom.ResourceTypes, normalizeTelemetryResourceType(ev.Type), 16)
	}
	errReason := strings.TrimSpace(ev.ErrorText)
	if errReason == "" && strings.TrimSpace(ev.BlockedReason) != "" {
		errReason = "blocked:" + strings.TrimSpace(ev.BlockedReason)
	}
	if errReason == "" && ev.Canceled {
		errReason = "canceled"
	}
	if errReason != "" {
		dom.LastError = errReason
	}
	if el := computeElapsedMs(req.startSec, ev.Timestamp); el > dom.MaxElapsedMs {
		dom.MaxElapsedMs = el
	}
	dom.UpdatedAtMs = nowMs
	c.seq++
	dom.Seq = c.seq
	c.mu.Unlock()

	c.notifySubscribers()
}

const defaultReloadCommitWait = 1500 * time.Millisecond

func callAsyncNavigationRPC(ctx context.Context, ws *wsConn, id int, method string, params any, commitWait time.Duration) error {
	if commitWait <= 0 {
		commitWait = defaultReloadCommitWait
	}
	now := time.Now()
	deadline := now.Add(commitWait)
	if ctxDL, ok := ctx.Deadline(); ok {
		safeDL := ctxDL.Add(-250 * time.Millisecond)
		if safeDL.After(now.Add(100*time.Millisecond)) && safeDL.Before(deadline) {
			deadline = safeDL
		} else if ctxDL.Before(deadline) {
			deadline = ctxDL
		}
	}
	_ = ws.setDeadline(deadline)

	raw, err := json.Marshal(rpcRequest{
		ID:     id,
		Method: method,
		Params: params,
	})
	if err != nil {
		return err
	}
	if err := ws.writeFrame(0x1, raw); err != nil {
		return err
	}

	for {
		msg, err := ws.readTextMessage()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() && ctx.Err() == nil {
				return nil
			}
			return err
		}
		var env rpcEnvelope
		if err := json.Unmarshal(msg, &env); err != nil {
			continue
		}
		if env.ID != id {
			continue
		}
		if env.Error != nil {
			return fmt.Errorf("cdp %s error (%d): %s", method, env.Error.Code, env.Error.Message)
		}
		return nil
	}
}

func isWebPageURL(raw string) bool {
	u := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")
}

func isInternalNonWebPageURL(raw string) bool {
	u := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(u, "chrome-untrusted://") ||
		strings.HasPrefix(u, "devtools://") ||
		strings.HasPrefix(u, "chrome-extension://") ||
		strings.HasPrefix(u, "chrome://tab-search") ||
		strings.HasPrefix(u, "chrome://omnibox")
}

func selectReloadPageTarget(pages []cdpTarget, targetID string) *cdpTarget {
	if strings.TrimSpace(targetID) != "" {
		for i := range pages {
			if pages[i].ID == targetID && pages[i].WebSocketDebuggerURL != "" {
				return &pages[i]
			}
		}
	}
	for i := range pages {
		if pages[i].WebSocketDebuggerURL != "" && isWebPageURL(pages[i].URL) {
			return &pages[i]
		}
	}
	for i := range pages {
		if pages[i].WebSocketDebuggerURL != "" && !isReusableInitialURL(pages[i].URL) && !isInternalNonWebPageURL(pages[i].URL) {
			return &pages[i]
		}
	}
	for i := range pages {
		if pages[i].WebSocketDebuggerURL != "" {
			return &pages[i]
		}
	}
	return nil
}

func isDetachedPageReloadErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not attached to an active page") ||
		strings.Contains(msg, "target closed") ||
		strings.Contains(msg, "inspected target navigated or closed") ||
		strings.Contains(msg, "session with given id not found")
}

func (c *Client) reloadChosenTargetOnce(ctx context.Context, chosen *cdpTarget, action string, opts ReloadOptions) error {
	ws, err := c.dialCDPWS(ctx, chosen.WebSocketDebuggerURL)
	if err != nil {
		return err
	}
	defer func() {
		_ = ws.setDeadline(time.Now().Add(100 * time.Millisecond))
		_ = ws.writeFrame(0x8, nil)
		_ = ws.Close()
	}()

	cacheDL := time.Now().Add(2 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(cacheDL) {
		cacheDL = dl
	}
	_ = ws.setDeadline(cacheDL)

	rpcID := 1
	if opts.ClearBrowserCache {
		_ = ws.callRPC(rpcID, "Network.clearBrowserCache", nil)
		rpcID++
	}

	switch action {
	case "reload":
		return callAsyncNavigationRPC(ctx, ws, rpcID, "Page.reload", map[string]bool{
			"ignoreCache": opts.IgnoreCache,
		}, defaultReloadCommitWait)
	case "back", "forward":
		delta := -1
		if action == "forward" {
			delta = 1
		}
		var hist struct {
			CurrentIndex int `json:"currentIndex"`
			Entries      []struct {
				ID int `json:"id"`
			} `json:"entries"`
		}
		if err := ws.callRPCWithEvents(rpcID, "Page.getNavigationHistory", nil, &hist, nil); err != nil {
			return err
		}
		rpcID++
		targetIdx := hist.CurrentIndex + delta
		if targetIdx < 0 || targetIdx >= len(hist.Entries) {
			return nil
		}
		return callAsyncNavigationRPC(ctx, ws, rpcID, "Page.navigateToHistoryEntry", map[string]int{
			"entryId": hist.Entries[targetIdx].ID,
		}, defaultReloadCommitWait)
	default:
		return nil
	}
}

// ReloadWorkspace executes an optional browser cache flush and reloads or navigates back/forward on the active page target.
func (c *Client) ReloadWorkspace(ctx context.Context, opts ReloadOptions) error {
	if c == nil {
		return errors.New("cdp client is nil")
	}
	action := strings.ToLower(strings.TrimSpace(opts.Action))
	if action == "" {
		action = "reload"
	}
	if action != "reload" && action != "back" && action != "forward" {
		return fmt.Errorf("unsupported reload action %q", opts.Action)
	}

	pages, err := c.listPages(ctx)
	if err != nil {
		return err
	}
	opts.TargetID = strings.TrimSpace(opts.TargetID)
	// An explicit target is a constraint. The MRU fallback is only safe
	// for callers that requested the current page.
	choose := func(pages []cdpTarget) *cdpTarget {
		target := selectReloadPageTarget(pages, opts.TargetID)
		if target != nil && opts.TargetID != "" && target.ID != opts.TargetID {
			return nil
		}
		return target
	}
	chosen := choose(pages)
	if chosen == nil {
		return errors.New("no active browser page target")
	}

	err = c.reloadChosenTargetOnce(ctx, chosen, action, opts)
	if err == nil || action != "reload" || !isDetachedPageReloadErr(err) {
		return err
	}

	// Chrome can momentarily return "-32000: Not attached to an active page" during rapid consecutive
	// reloads or error-page cross-process transitions (e.g. right after cutting failed proxy connections).
	// Retry once against a freshly listed active target, then fall back to an in-place / fresh-tab Page.navigate.
	timer := time.NewTimer(150 * time.Millisecond)
	select {
	case <-ctx.Done():
		timer.Stop()
		return err
	case <-timer.C:
	}

	retryPages, listErr := c.listPages(ctx)
	retryChosen := chosen
	if listErr == nil {
		if latest := choose(retryPages); latest != nil {
			retryChosen = latest
		} else if opts.TargetID != "" {
			return err
		}
	}
	retryOpts := opts
	retryOpts.ClearBrowserCache = false
	if retryErr := c.reloadChosenTargetOnce(ctx, retryChosen, "reload", retryOpts); retryErr == nil {
		return nil
	} else if !isDetachedPageReloadErr(retryErr) {
		return retryErr
	} else {
		err = retryErr
	}

	if opts.TargetID != "" {
		return err
	}
	fallbackURL := ""
	if isWebPageURL(retryChosen.URL) {
		fallbackURL = strings.TrimSpace(retryChosen.URL)
	} else if isWebPageURL(chosen.URL) {
		fallbackURL = strings.TrimSpace(chosen.URL)
	} else if tc := c.ExistingTelemetry(); tc != nil {
		if activeURL := strings.TrimSpace(tc.Snapshot(0).ActiveURL); isWebPageURL(activeURL) {
			fallbackURL = activeURL
		}
	}
	if fallbackURL == "" {
		return err
	}

	endTransition := c.BeginManagedSingleTabTransition(5 * time.Second)
	defer endTransition()

	newTabID, blankWS, blankErr := c.openBlankTabTarget(ctx)
	if blankErr != nil {
		return err
	}
	c.AllowTemporarySingleTabTarget(newTabID, 5*time.Second)
	if navErr := c.navigateWithOptionsViaWS(ctx, blankWS, fallbackURL, OpenOptions{
		InPlace:    true,
		Async:      true,
		CommitWait: defaultReloadCommitWait,
	}); navErr != nil {
		if isValidTabID(newTabID) {
			closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = c.CloseTab(closeCtx, newTabID)
			cancel()
		}
		return navErr
	}
	if newTabID != "" {
		c.SetSingleTabPrimaryTarget(newTabID)
	}
	if isValidTabID(retryChosen.ID) && newTabID != "" && newTabID != retryChosen.ID {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = c.CloseTab(closeCtx, retryChosen.ID)
		cancel()
	}
	return nil
}

// ResetWorkspaceSession stops telemetry, clears browser cookies, HTTP cache, and site storage across open origins,
// navigates the primary tab back to about:blank, and closes extra tabs before container sleep.
func (c *Client) ResetWorkspaceSession(ctx context.Context) error {
	if c == nil {
		return nil
	}
	if tc := c.ExistingTelemetry(); tc != nil {
		tc.StopAndRelease()
	}

	pages, listErr := c.listPages(ctx)
	// Fallback to browser-level cookie/cache clear if /json/list is unavailable.
	// Keep the list error because we cannot verify storage or close the extra tabs.
	resetErr := listErr
	origins := make([]string, 0, len(pages))
	seenOrigins := make(map[string]bool, len(pages))
	primary := 0
	for i, p := range pages {
		if pages[primary].WebSocketDebuggerURL == "" && p.WebSocketDebuggerURL != "" {
			primary = i
		}
		if u, uErr := url.Parse(strings.TrimSpace(p.URL)); uErr == nil {
			sch := strings.ToLower(u.Scheme)
			if (sch == "http" || sch == "https") && u.Host != "" {
				orig := sch + "://" + strings.ToLower(u.Host)
				if !seenOrigins[orig] {
					seenOrigins[orig] = true
					origins = append(origins, orig)
				}
			}
		} else if isWebPageURL(p.URL) {
			resetErr = errors.Join(resetErr, errors.New("cdp reset: invalid page origin"))
		}
	}

	var ws *wsConn
	if len(pages) > 0 {
		if raw := pages[primary].WebSocketDebuggerURL; raw != "" {
			var err error
			ws, err = c.dialCDPWS(ctx, raw)
			if err != nil {
				resetErr = errors.Join(resetErr, err)
			} else if _, ok := ctx.Deadline(); !ok {
				_ = ws.setDeadline(time.Now().Add(4 * time.Second))
			}
		} else {
			resetErr = errors.Join(resetErr, errors.New("cdp reset: missing page websocket"))
		}
	}

	// Retry each failed operation independently. A successful cookie clear does
	// not imply the cache and every open origin were cleared successfully.
	rpcID := 0
	clearData := func(method string, params any) {
		if ws != nil {
			rpcID++
			if err := ws.callRPC(rpcID, method, params); err == nil {
				return
			}
		}
		if err := c.callBrowserRPC(ctx, method, params, nil); err != nil {
			resetErr = errors.Join(resetErr, fmt.Errorf("cdp reset %s: %w", method, err))
		}
	}
	clearData("Network.clearBrowserCookies", nil)
	clearData("Network.clearBrowserCache", nil)
	for _, orig := range origins {
		clearData("Storage.clearDataForOrigin", map[string]string{"origin": orig, "storageTypes": "all"})
	}
	if ws != nil {
		var nav struct {
			ErrorText string `json:"errorText"`
		}
		if err := ws.callRPCWithEvents(rpcID+1, "Page.navigate", map[string]string{"url": "about:blank"}, &nav, nil); err != nil {
			resetErr = errors.Join(resetErr, err)
		} else if nav.ErrorText != "" {
			resetErr = errors.Join(resetErr, errors.New("cdp reset: blank navigation failed"))
		}
		_ = ws.writeFrame(0x8, nil)
		_ = ws.Close()
	}
	for i, p := range pages {
		if i != primary {
			if err := c.CloseTab(ctx, p.ID); err != nil {
				resetErr = errors.Join(resetErr, err)
			}
		}
	}
	return resetErr
}
