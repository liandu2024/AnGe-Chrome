package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DeviceProfile identifies the active client device form factor for a workspace.
type DeviceProfile string

const (
	DeviceProfileDesktop DeviceProfile = "desktop"
	DeviceProfileMobile  DeviceProfile = "mobile"
	DeviceProfileTablet  DeviceProfile = "tablet"

	DefaultChromeMajorVersion = "136"
	defaultReconnectBaseDelay = 150 * time.Millisecond
	maxReconnectDelay         = 3 * time.Second
)

// UserAgentBrand represents one brand entry in navigator.userAgentData.
type UserAgentBrand struct {
	Brand   string `json:"brand"`
	Version string `json:"version"`
}

// UserAgentMetadata mirrors CDP Emulation.UserAgentMetadata for Client Hints (Sec-CH-UA-* & navigator.userAgentData).
type UserAgentMetadata struct {
	Brands          []UserAgentBrand `json:"brands"`
	FullVersion     string           `json:"fullVersion"`
	Platform        string           `json:"platform"`
	PlatformVersion string           `json:"platformVersion"`
	Architecture    string           `json:"architecture"`
	Model           string           `json:"model"`
	Mobile          bool             `json:"mobile"`
}

// NormalizeDeviceProfile canonicalizes a raw profile string ("mobile", "tablet", "desktop").
func NormalizeDeviceProfile(raw string) (DeviceProfile, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(DeviceProfileMobile):
		return DeviceProfileMobile, true
	case string(DeviceProfileTablet):
		return DeviceProfileTablet, true
	case string(DeviceProfileDesktop):
		return DeviceProfileDesktop, true
	default:
		return "", false
	}
}

// ClassifyDeviceProfile determines mobile / tablet / desktop from User-Agent and optional Client Hints / platform signals:
//   - mobile: uaDataMobile == true, OR UA contains "iPhone" / "iPod", OR UA contains both "Android" and "Mobile"
//   - tablet: UA contains "iPad", OR (platform == "MacIntel" && maxTouchPoints > 1), OR (UA contains "Android" without "Mobile")
//   - desktop: everything else
func ClassifyDeviceProfile(ua string, uaDataMobile *bool, platform string, maxTouchPoints int) DeviceProfile {
	if uaDataMobile != nil && *uaDataMobile {
		return DeviceProfileMobile
	}
	trimmedUA := strings.TrimSpace(ua)
	hasAndroid := strings.Contains(trimmedUA, "Android")
	hasMobile := strings.Contains(trimmedUA, "Mobile")

	if strings.Contains(trimmedUA, "iPhone") || strings.Contains(trimmedUA, "iPod") || (hasAndroid && hasMobile) {
		return DeviceProfileMobile
	}
	if strings.Contains(trimmedUA, "iPad") ||
		(strings.TrimSpace(platform) == "MacIntel" && maxTouchPoints > 1) ||
		(hasAndroid && !hasMobile) {
		return DeviceProfileTablet
	}
	return DeviceProfileDesktop
}

// ParseChromeMajorVersion extracts the Chrome major version digits (e.g. "159") from /json/version Browser
// (e.g. "Chrome/159.0.7258.0") or User-Agent, falling back to DefaultChromeMajorVersion ("136").
func ParseChromeMajorVersion(browserField, userAgentField string) string {
	for _, candidate := range []string{browserField, userAgentField} {
		for _, prefix := range []string{"Chrome/", "Chromium/"} {
			idx := strings.Index(candidate, prefix)
			if idx < 0 {
				continue
			}
			rest := candidate[idx+len(prefix):]
			end := 0
			for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
				end++
			}
			if end > 0 {
				return rest[:end]
			}
		}
	}
	return DefaultChromeMajorVersion
}

// BuildMobileUserAgent constructs the Android Chrome mobile User-Agent string and matching UserAgentMetadata
// using the cloud Chrome's real major version (used for both Android phones and iPhones to avoid iOS App Store banners).
func BuildMobileUserAgent(major string) (string, UserAgentMetadata) {
	ver := strings.TrimSpace(major)
	if ver == "" {
		ver = DefaultChromeMajorVersion
	}
	for i := 0; i < len(ver); i++ {
		if ver[i] < '0' || ver[i] > '9' {
			ver = DefaultChromeMajorVersion
			break
		}
	}
	ua := fmt.Sprintf(
		"Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s.0.0.0 Mobile Safari/537.36",
		ver,
	)
	meta := UserAgentMetadata{
		Brands: []UserAgentBrand{
			{Brand: "Google Chrome", Version: ver},
			{Brand: "Chromium", Version: ver},
			{Brand: "Not_A Brand", Version: "24"},
		},
		FullVersion:     ver + ".0.0.0",
		Platform:        "Android",
		PlatformVersion: "10.0.0",
		Architecture:    "",
		Model:           "K",
		Mobile:          true,
	}
	return ua, meta
}

type emulRPCResp struct {
	result json.RawMessage
	err    error
}

type emulEvent struct {
	sessionID string
	method    string
	params    json.RawMessage
}

type emulEventQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []emulEvent
	closed bool
}

func newEmulEventQueue() *emulEventQueue {
	q := &emulEventQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *emulEventQueue) push(ev emulEvent) {
	q.mu.Lock()
	if !q.closed {
		q.items = append(q.items, ev)
		q.cond.Signal()
	}
	q.mu.Unlock()
}

func (q *emulEventQueue) pop() (emulEvent, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.closed {
		q.cond.Wait()
	}
	if len(q.items) == 0 {
		return emulEvent{}, false
	}
	ev := q.items[0]
	q.items[0] = emulEvent{}
	q.items = q.items[1:]
	if len(q.items) == 0 {
		q.items = nil
	}
	return ev, true
}

func (q *emulEventQueue) close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

type attachedPageSession struct {
	sessionID  string
	targetID   string
	appliedGen uint64
	unpaused   bool
}

type emulConn struct {
	ctrl      *EmulationController
	ws        *wsConn
	majorVer  string
	desktopUA string

	nextID    atomic.Int64
	pendingMu sync.Mutex
	pending   map[int]chan emulRPCResp
	closedErr error

	events *emulEventQueue

	applyMu    sync.Mutex
	sessionsMu sync.Mutex
	bySession  map[string]*attachedPageSession
	byTarget   map[string]string

	done      chan struct{}
	closeOnce sync.Once
}

func newEmulConn(ctrl *EmulationController, ws *wsConn, majorVer, desktopUA string) *emulConn {
	ec := &emulConn{
		ctrl:      ctrl,
		ws:        ws,
		majorVer:  majorVer,
		desktopUA: desktopUA,
		pending:   make(map[int]chan emulRPCResp),
		events:    newEmulEventQueue(),
		bySession: make(map[string]*attachedPageSession),
		byTarget:  make(map[string]string),
		done:      make(chan struct{}),
	}
	go ec.readLoop()
	go ec.eventLoop()
	return ec
}

func (ec *emulConn) isClosed() bool {
	select {
	case <-ec.done:
		return true
	default:
		return false
	}
}

func (ec *emulConn) closeWithError(cause error, notifyLost bool) {
	ec.closeOnce.Do(func() {
		if cause == nil {
			cause = errors.New("cdp emulation connection closed")
		}
		ec.events.close()
		_ = ec.ws.writeFrame(0x8, nil)
		_ = ec.ws.Close()

		ec.pendingMu.Lock()
		ec.closedErr = cause
		for id, ch := range ec.pending {
			ch <- emulRPCResp{err: cause}
			delete(ec.pending, id)
		}
		ec.pendingMu.Unlock()

		close(ec.done)
		if notifyLost && ec.ctrl != nil {
			ec.ctrl.onConnUnexpectedClose(ec)
		}
	})
}

func (ec *emulConn) readLoop() {
	for {
		msg, err := ec.ws.readTextMessage()
		if err != nil {
			ec.closeWithError(err, true)
			return
		}
		var env rpcEnvelope
		if err := json.Unmarshal(msg, &env); err != nil {
			continue
		}
		if env.ID == 0 && env.Method != "" {
			ec.events.push(emulEvent{
				sessionID: env.SessionID,
				method:    env.Method,
				params:    env.Params,
			})
			continue
		}
		if env.ID != 0 {
			var resp emulRPCResp
			if env.Error != nil {
				resp.err = fmt.Errorf("cdp %d: %s", env.Error.Code, env.Error.Message)
			} else {
				resp.result = env.Result
			}
			ec.pendingMu.Lock()
			ch, ok := ec.pending[env.ID]
			if ok {
				delete(ec.pending, env.ID)
			}
			ec.pendingMu.Unlock()
			if ok {
				ch <- resp
			}
		}
	}
}

func (ec *emulConn) callRPC(ctx context.Context, sessionID, method string, params any, resultDst any) error {
	id := int(ec.nextID.Add(1))
	ch := make(chan emulRPCResp, 1)

	ec.pendingMu.Lock()
	if ec.closedErr != nil {
		err := ec.closedErr
		ec.pendingMu.Unlock()
		return err
	}
	ec.pending[id] = ch
	ec.pendingMu.Unlock()

	raw, err := json.Marshal(rpcRequest{
		ID:        id,
		Method:    method,
		Params:    params,
		SessionID: sessionID,
	})
	if err != nil {
		ec.pendingMu.Lock()
		delete(ec.pending, id)
		ec.pendingMu.Unlock()
		return err
	}

	if err := ec.ws.writeFrameContext(ctx, 0x1, raw); err != nil {
		ec.pendingMu.Lock()
		delete(ec.pending, id)
		ec.pendingMu.Unlock()
		if ctx.Err() == nil {
			ec.closeWithError(err, true)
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
	case <-ec.done:
		return errors.New("cdp emulation connection closed during rpc")
	case <-ctx.Done():
		ec.pendingMu.Lock()
		delete(ec.pending, id)
		ec.pendingMu.Unlock()
		return ctx.Err()
	}
}

func (ec *emulConn) registerPageSession(sessionID, targetID string) *attachedPageSession {
	ec.sessionsMu.Lock()
	defer ec.sessionsMu.Unlock()
	if existing, ok := ec.bySession[sessionID]; ok {
		if targetID != "" && existing.targetID == "" {
			existing.targetID = targetID
			ec.byTarget[targetID] = sessionID
		}
		return existing
	}
	ps := &attachedPageSession{
		sessionID: sessionID,
		targetID:  targetID,
	}
	ec.bySession[sessionID] = ps
	if targetID != "" {
		ec.byTarget[targetID] = sessionID
	}
	return ps
}

func (ec *emulConn) unregisterSession(sessionID, targetID string) {
	ec.sessionsMu.Lock()
	defer ec.sessionsMu.Unlock()
	if sessionID != "" {
		if ps, ok := ec.bySession[sessionID]; ok {
			if ps.targetID != "" {
				delete(ec.byTarget, ps.targetID)
			}
			delete(ec.bySession, sessionID)
		}
	}
	if targetID != "" {
		if sid, ok := ec.byTarget[targetID]; ok {
			delete(ec.bySession, sid)
			delete(ec.byTarget, targetID)
		}
	}
}

func (ec *emulConn) hasTargetSession(targetID string) bool {
	ec.sessionsMu.Lock()
	_, ok := ec.byTarget[targetID]
	ec.sessionsMu.Unlock()
	return ok
}

func (ec *emulConn) snapshotPageSessions() []*attachedPageSession {
	ec.sessionsMu.Lock()
	defer ec.sessionsMu.Unlock()
	out := make([]*attachedPageSession, 0, len(ec.bySession))
	for _, ps := range ec.bySession {
		out = append(out, ps)
	}
	return out
}

func (ec *emulConn) eventLoop() {
	for {
		ev, ok := ec.events.pop()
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
				} `json:"targetInfo"`
			}
			if err := json.Unmarshal(ev.params, &payload); err != nil || strings.TrimSpace(payload.SessionID) == "" {
				continue
			}
			opCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			if payload.TargetInfo.Type != "page" {
				// Non-page targets (service_worker, shared_worker, etc.) are unpaused immediately without page emulation.
				_ = ec.callRPC(opCtx, payload.SessionID, "Runtime.runIfWaitingForDebugger", nil, nil)
				cancel()
				continue
			}
			ps := ec.registerPageSession(payload.SessionID, payload.TargetInfo.TargetID)
			profile, lang, gen := ec.ctrl.desiredState()
			ec.applyMu.Lock()
			_ = ec.applyToPageSessionLocked(opCtx, ps, profile, lang, gen, true)
			ec.applyMu.Unlock()
			cancel()

		case "Target.detachedFromTarget":
			var payload struct {
				SessionID string `json:"sessionId"`
				TargetID  string `json:"targetId"`
			}
			if err := json.Unmarshal(ev.params, &payload); err == nil {
				ec.unregisterSession(payload.SessionID, payload.TargetID)
			}
		}
	}
}

func (ec *emulConn) applyToPageSessionLocked(
	ctx context.Context,
	ps *attachedPageSession,
	profile DeviceProfile,
	lang string,
	gen uint64,
	forceRunIfWaiting bool,
) error {
	sid := ps.sessionID
	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if ps.appliedGen < gen {
		acceptLang, acceptHeader := BuildAcceptLanguageHeader(lang)

		switch profile {
		case DeviceProfileMobile:
			mobileUA, mobileMeta := BuildMobileUserAgent(ec.majorVer)
			uaParams := map[string]any{
				"userAgent":         mobileUA,
				"userAgentMetadata": mobileMeta,
			}
			if acceptLang != "" {
				uaParams["acceptLanguage"] = acceptLang
			}
			recordErr(ec.callRPC(ctx, sid, "Emulation.setUserAgentOverride", uaParams, nil))
			if acceptHeader != "" {
				_ = ec.callRPC(ctx, sid, "Network.enable", nil, nil)
				recordErr(ec.callRPC(ctx, sid, "Network.setExtraHTTPHeaders", map[string]any{
					"headers": map[string]string{"Accept-Language": acceptHeader},
				}, nil))
			}
			recordErr(ec.callRPC(ctx, sid, "Emulation.setDeviceMetricsOverride", map[string]any{
				"width":             0,
				"height":            0,
				"deviceScaleFactor": 0,
				"mobile":            true,
			}, nil))
			recordErr(ec.callRPC(ctx, sid, "Emulation.setTouchEmulationEnabled", map[string]any{
				"enabled":        true,
				"maxTouchPoints": 5,
			}, nil))
			recordErr(ec.callRPC(ctx, sid, "Emulation.setEmitTouchEventsForMouse", map[string]any{
				"enabled":       true,
				"configuration": "mobile",
			}, nil))
			recordErr(ec.callRPC(ctx, sid, "Emulation.setScrollbarsHidden", map[string]any{
				"hidden": true,
			}, nil))

		case DeviceProfileTablet:
			uaParams := map[string]any{
				"userAgent": ec.desktopUA,
			}
			if acceptLang != "" {
				uaParams["acceptLanguage"] = acceptLang
			}
			recordErr(ec.callRPC(ctx, sid, "Emulation.setUserAgentOverride", uaParams, nil))
			if acceptHeader != "" {
				_ = ec.callRPC(ctx, sid, "Network.enable", nil, nil)
				recordErr(ec.callRPC(ctx, sid, "Network.setExtraHTTPHeaders", map[string]any{
					"headers": map[string]string{"Accept-Language": acceptHeader},
				}, nil))
			}
			recordErr(ec.callRPC(ctx, sid, "Emulation.clearDeviceMetricsOverride", nil, nil))
			recordErr(ec.callRPC(ctx, sid, "Emulation.setTouchEmulationEnabled", map[string]any{
				"enabled":        true,
				"maxTouchPoints": 5,
			}, nil))
			recordErr(ec.callRPC(ctx, sid, "Emulation.setEmitTouchEventsForMouse", map[string]any{
				"enabled":       true,
				"configuration": "mobile",
			}, nil))
			recordErr(ec.callRPC(ctx, sid, "Emulation.setScrollbarsHidden", map[string]any{
				"hidden": true,
			}, nil))

		default: // DeviceProfileDesktop
			recordErr(ec.callRPC(ctx, sid, "Emulation.clearDeviceMetricsOverride", nil, nil))
			recordErr(ec.callRPC(ctx, sid, "Emulation.setTouchEmulationEnabled", map[string]any{
				"enabled": false,
			}, nil))
			recordErr(ec.callRPC(ctx, sid, "Emulation.setEmitTouchEventsForMouse", map[string]any{
				"enabled": false,
			}, nil))
			recordErr(ec.callRPC(ctx, sid, "Emulation.setScrollbarsHidden", map[string]any{
				"hidden": false,
			}, nil))
			uaParams := map[string]any{
				"userAgent": ec.desktopUA,
			}
			if acceptLang != "" {
				uaParams["acceptLanguage"] = acceptLang
			}
			recordErr(ec.callRPC(ctx, sid, "Emulation.setUserAgentOverride", uaParams, nil))
			if acceptHeader != "" {
				_ = ec.callRPC(ctx, sid, "Network.enable", nil, nil)
				recordErr(ec.callRPC(ctx, sid, "Network.setExtraHTTPHeaders", map[string]any{
					"headers": map[string]string{"Accept-Language": acceptHeader},
				}, nil))
			}
		}

		if firstErr == nil {
			ps.appliedGen = gen
		}
	}

	if forceRunIfWaiting || !ps.unpaused {
		if err := ec.callRPC(ctx, sid, "Runtime.runIfWaitingForDebugger", nil, nil); err == nil {
			ps.unpaused = true
		}
	}
	return firstErr
}

func (ec *emulConn) syncAllPages(ctx context.Context, profile DeviceProfile, lang string, gen uint64) error {
	ec.applyMu.Lock()
	defer ec.applyMu.Unlock()

	sessions := ec.snapshotPageSessions()
	var firstErr error
	for _, ps := range sessions {
		if err := ec.applyToPageSessionLocked(ctx, ps, profile, lang, gen, false); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// EmulationController maintains a persistent Browser-level CDP WebSocket per workspace
// to apply device form-factor emulation (mobile / tablet / desktop) and workspace language alignment
// across all existing and newly opened tabs, automatically reconnecting on unexpected drops.
type EmulationController struct {
	client             *Client
	reconnectBaseDelay time.Duration

	opMu sync.Mutex

	stateMu      sync.RWMutex
	profile      DeviceProfile
	lang         string
	stateGen     uint64
	syncedGen    uint64
	suspended    bool
	closed       bool
	reconnecting bool
	activeConn   *emulConn
	stopCh       chan struct{}
}

// NewEmulationController creates a persistent CDP EmulationController bound to client.
func NewEmulationController(client *Client) *EmulationController {
	return &EmulationController{
		client:             client,
		reconnectBaseDelay: defaultReconnectBaseDelay,
		profile:            DeviceProfileDesktop,
		stateGen:           1,
		syncedGen:          1,
		stopCh:             make(chan struct{}),
	}
}

// SetReconnectBaseDelay overrides the initial backoff delay used after unexpected WebSocket disconnects (primarily for tests).
func (c *EmulationController) SetReconnectBaseDelay(d time.Duration) {
	c.stateMu.Lock()
	if d > 0 {
		c.reconnectBaseDelay = d
	}
	c.stateMu.Unlock()
}

// CurrentProfile returns the currently configured DeviceProfile on this controller.
func (c *EmulationController) CurrentProfile() DeviceProfile {
	c.stateMu.RLock()
	p := c.profile
	c.stateMu.RUnlock()
	if p == "" {
		return DeviceProfileDesktop
	}
	return p
}

// CurrentLanguage returns the currently configured workspace language tag on this controller.
func (c *EmulationController) CurrentLanguage() string {
	c.stateMu.RLock()
	l := c.lang
	c.stateMu.RUnlock()
	return l
}

// IsActive reports whether mobile/tablet emulation or persistent language override is currently configured and connected.
func (c *EmulationController) IsActive() bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return !c.closed && !c.suspended && c.activeConn != nil && !c.activeConn.isClosed() &&
		(c.profile != DeviceProfileDesktop || c.lang != "")
}

// IsSynced reports whether the controller is already synchronized with (profile, lang) on a healthy connection
// (or idle when profile == desktop and lang == "" with no active connection to clear).
func (c *EmulationController) IsSynced(profile DeviceProfile, lang string) bool {
	normProf, ok := NormalizeDeviceProfile(string(profile))
	if !ok {
		normProf = DeviceProfileDesktop
	}
	cleanLang := strings.TrimSpace(lang)

	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	if c.closed {
		return false
	}
	if c.profile != normProf || (cleanLang != "" && c.lang != cleanLang) {
		return false
	}
	effLang := c.lang
	if cleanLang != "" {
		effLang = cleanLang
	}
	if normProf == DeviceProfileDesktop && effLang == "" {
		return (c.activeConn == nil || c.activeConn.isClosed()) && c.syncedGen == c.stateGen
	}
	return !c.suspended && c.activeConn != nil && !c.activeConn.isClosed() && c.syncedGen == c.stateGen
}

func (c *EmulationController) desiredState() (DeviceProfile, string, uint64) {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	p := c.profile
	if p == "" {
		p = DeviceProfileDesktop
	}
	return p, c.lang, c.stateGen
}

// SetDesiredOffline updates the desired (profile, lang) without dialing CDP yet (used while a container is sleeping/waking).
func (c *EmulationController) SetDesiredOffline(profile DeviceProfile, lang string) {
	normProf, ok := NormalizeDeviceProfile(string(profile))
	if !ok {
		normProf = DeviceProfileDesktop
	}
	cleanLang := strings.TrimSpace(lang)

	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.closed {
		return
	}
	changed := false
	if c.profile != normProf {
		c.profile = normProf
		changed = true
	}
	if cleanLang != "" && c.lang != cleanLang {
		c.lang = cleanLang
		changed = true
	}
	if changed {
		c.stateGen++
	}
}

// SetProfile updates the workspace device profile, preserving any previously configured workspace language.
// It returns changed=false without issuing redundant CDP commands if the effective state is already applied.
func (c *EmulationController) SetProfile(ctx context.Context, profile DeviceProfile) (bool, error) {
	c.stateMu.RLock()
	curLang := c.lang
	c.stateMu.RUnlock()
	return c.Apply(ctx, profile, curLang)
}

// SetLanguage updates the workspace Accept-Language / navigator.language alignment, preserving the current DeviceProfile.
func (c *EmulationController) SetLanguage(ctx context.Context, lang string) error {
	cleanLang := strings.TrimSpace(lang)
	if cleanLang == "" {
		return nil
	}
	c.stateMu.RLock()
	curProfile := c.profile
	c.stateMu.RUnlock()
	if curProfile == "" {
		curProfile = DeviceProfileDesktop
	}
	_, err := c.Apply(ctx, curProfile, cleanLang)
	return err
}

// Apply atomically reconciles the workspace's persistent CDP session to (profile, lang).
// If lang is empty, any previously stored non-empty workspace language is preserved unless ClearLanguage is used.
// Returns changed=false when (profile, effectiveLang) is already active and synced on Chrome.
func (c *EmulationController) Apply(ctx context.Context, profile DeviceProfile, lang string) (bool, error) {
	normProf, ok := NormalizeDeviceProfile(string(profile))
	if !ok {
		normProf = DeviceProfileDesktop
	}
	cleanLang := strings.TrimSpace(lang)

	c.opMu.Lock()
	defer c.opMu.Unlock()

	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		return false, errors.New("cdp emulation controller is closed")
	}
	effLang := c.lang
	if cleanLang != "" {
		effLang = cleanLang
	}

	alreadySameState := c.profile == normProf && c.lang == effLang
	conn := c.activeConn
	connAlive := conn != nil && !conn.isClosed()
	alreadySynced := alreadySameState && c.syncedGen == c.stateGen

	if normProf == DeviceProfileDesktop && effLang == "" {
		if !connAlive {
			c.profile = DeviceProfileDesktop
			c.lang = ""
			c.suspended = false
			c.syncedGen = c.stateGen
			c.activeConn = nil
			c.stateMu.Unlock()
			return false, nil
		}
	} else if alreadySynced && connAlive && !c.suspended {
		c.stateMu.Unlock()
		return false, nil
	}

	c.profile = normProf
	c.lang = effLang
	c.suspended = false
	c.stateGen++
	gen := c.stateGen
	c.stateMu.Unlock()

	// Switching back to desktop with no language override: explicitly clear all overrides on attached pages, then close the socket.
	if normProf == DeviceProfileDesktop && effLang == "" {
		if connAlive {
			_ = conn.syncAllPages(ctx, DeviceProfileDesktop, "", gen)
			conn.closeWithError(errors.New("switched to idle desktop profile"), false)
		}
		c.stateMu.Lock()
		if c.activeConn == conn {
			c.activeConn = nil
		}
		if c.stateGen == gen {
			c.syncedGen = gen
		}
		c.stateMu.Unlock()
		return true, nil
	}

	// Ensure persistent Browser-level CDP WebSocket is connected and synced.
	if !connAlive {
		var err error
		conn, err = c.connectAndBootstrapLocked(ctx, normProf, effLang, gen)
		if err != nil {
			c.scheduleReconnectIfNeeded()
			return false, err
		}
	} else {
		if err := conn.syncAllPages(ctx, normProf, effLang, gen); err != nil {
			if conn.isClosed() {
				conn, err = c.connectAndBootstrapLocked(ctx, normProf, effLang, gen)
				if err != nil {
					c.scheduleReconnectIfNeeded()
					return false, err
				}
			} else {
				return false, err
			}
		}
	}

	c.stateMu.Lock()
	if c.stateGen == gen && c.activeConn == conn && !conn.isClosed() {
		c.syncedGen = gen
	}
	c.stateMu.Unlock()
	return true, nil
}

func (c *EmulationController) connectAndBootstrapLocked(
	ctx context.Context,
	profile DeviceProfile,
	lang string,
	gen uint64,
) (*emulConn, error) {
	if c.client == nil {
		return nil, errors.New("cdp client is nil")
	}
	ver, err := c.client.BrowserVersion(ctx)
	if err != nil {
		return nil, err
	}
	if ver.WebSocketDebuggerURL == "" {
		return nil, errors.New("cdp /json/version missing webSocketDebuggerUrl")
	}
	major := ParseChromeMajorVersion(ver.Browser, ver.UserAgent)
	desktopUA := ver.UserAgent
	if desktopUA == "" {
		desktopUA = fmt.Sprintf("Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s.0.0.0 Safari/537.36", major)
	}

	ws, err := c.client.dialCDPWS(ctx, ver.WebSocketDebuggerURL)
	if err != nil {
		return nil, err
	}
	// Clear socket deadline so the persistent Browser WebSocket stays open indefinitely while active.
	_ = ws.setDeadline(time.Time{})

	ec := newEmulConn(c, ws, major, desktopUA)

	c.stateMu.Lock()
	if c.closed || c.suspended {
		c.stateMu.Unlock()
		ec.closeWithError(errors.New("controller suspended or closed during dial"), false)
		return nil, errors.New("cdp emulation controller suspended or closed")
	}
	old := c.activeConn
	c.activeConn = ec
	c.stateMu.Unlock()

	if old != nil && old != ec {
		old.closeWithError(errors.New("superseded by new emulation connection"), false)
	}

	if err := ec.callRPC(ctx, "", "Target.setAutoAttach", map[string]any{
		"autoAttach":             true,
		"waitForDebuggerOnStart": true,
		"flatten":                true,
	}, nil); err != nil {
		ec.closeWithError(err, false)
		c.clearConnIfMatch(ec)
		return nil, err
	}

	_ = ec.callRPC(ctx, "", "Target.setDiscoverTargets", map[string]any{
		"discover": true,
	}, nil)

	// Explicitly attach any pre-existing type=="page" targets that were not auto-attached during Target.setAutoAttach.
	var targetsRes struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfos"`
	}
	if err := ec.callRPC(ctx, "", "Target.getTargets", nil, &targetsRes); err == nil {
		for _, t := range targetsRes.TargetInfos {
			if t.Type != "page" || strings.TrimSpace(t.TargetID) == "" {
				continue
			}
			if ec.hasTargetSession(t.TargetID) {
				continue
			}
			var attachRes struct {
				SessionID string `json:"sessionId"`
			}
			if aErr := ec.callRPC(ctx, "", "Target.attachToTarget", map[string]any{
				"targetId": t.TargetID,
				"flatten":  true,
			}, &attachRes); aErr == nil && strings.TrimSpace(attachRes.SessionID) != "" {
				ec.registerPageSession(attachRes.SessionID, t.TargetID)
			}
		}
	}

	if err := ec.syncAllPages(ctx, profile, lang, gen); err != nil {
		if ec.isClosed() {
			c.clearConnIfMatch(ec)
			return nil, err
		}
	}
	return ec, nil
}

func (c *EmulationController) clearConnIfMatch(ec *emulConn) {
	c.stateMu.Lock()
	if c.activeConn == ec {
		c.activeConn = nil
	}
	c.stateMu.Unlock()
}

func (c *EmulationController) onConnUnexpectedClose(ec *emulConn) {
	c.stateMu.Lock()
	if c.activeConn == ec {
		c.activeConn = nil
	}
	shouldReconnect := !c.closed && !c.suspended && (c.profile != DeviceProfileDesktop || c.lang != "")
	c.stateMu.Unlock()

	if shouldReconnect {
		c.scheduleReconnectIfNeeded()
	}
}

func (c *EmulationController) scheduleReconnectIfNeeded() {
	c.stateMu.Lock()
	if c.closed || c.suspended || c.reconnecting || (c.profile == DeviceProfileDesktop && c.lang == "") {
		c.stateMu.Unlock()
		return
	}
	c.reconnecting = true
	baseDelay := c.reconnectBaseDelay
	if baseDelay <= 0 {
		baseDelay = defaultReconnectBaseDelay
	}
	stopCh := c.stopCh
	c.stateMu.Unlock()

	go func() {
		delay := baseDelay
		for {
			timer := time.NewTimer(delay)
			select {
			case <-stopCh:
				timer.Stop()
				c.stateMu.Lock()
				c.reconnecting = false
				c.stateMu.Unlock()
				return
			case <-timer.C:
			}

			c.opMu.Lock()
			c.stateMu.Lock()
			if c.closed || c.suspended || (c.profile == DeviceProfileDesktop && c.lang == "") {
				c.reconnecting = false
				c.stateMu.Unlock()
				c.opMu.Unlock()
				return
			}
			if c.activeConn != nil && !c.activeConn.isClosed() {
				c.reconnecting = false
				c.stateMu.Unlock()
				c.opMu.Unlock()
				return
			}
			// Bump generation so all freshly attached sessions on the new connection replay the full state.
			c.stateGen++
			prof, lang, gen := c.profile, c.lang, c.stateGen
			c.stateMu.Unlock()

			rCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			conn, err := c.connectAndBootstrapLocked(rCtx, prof, lang, gen)
			cancel()

			if err == nil && conn != nil && !conn.isClosed() {
				c.stateMu.Lock()
				if c.stateGen == gen {
					c.syncedGen = gen
				}
				c.reconnecting = false
				c.stateMu.Unlock()
				c.opMu.Unlock()
				return
			}
			c.opMu.Unlock()

			delay *= 2
			if delay > maxReconnectDelay {
				delay = maxReconnectDelay
			}
		}
	}()
}

// ResumeIfConfigured reconnects and replays the remembered (profile, lang) after a sleeping workspace wakes back up.
func (c *EmulationController) ResumeIfConfigured(ctx context.Context) error {
	c.stateMu.RLock()
	if c.closed {
		c.stateMu.RUnlock()
		return nil
	}
	prof := c.profile
	lang := c.lang
	c.stateMu.RUnlock()

	if prof == "" {
		prof = DeviceProfileDesktop
	}
	if prof == DeviceProfileDesktop && lang == "" {
		return nil
	}
	_, err := c.Apply(ctx, prof, lang)
	return err
}

// Suspend closes any open persistent Browser WebSocket and halts auto-reconnect while the workspace container sleeps,
// keeping the desired profile and language in memory for seamless replay on next wake.
func (c *EmulationController) Suspend() {
	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		return
	}
	c.suspended = true
	conn := c.activeConn
	c.activeConn = nil
	c.stateMu.Unlock()

	if conn != nil {
		conn.closeWithError(errors.New("workspace suspended for sleep"), false)
	}
}

// Close permanently shuts down the EmulationController and closes any open CDP WebSocket connection.
func (c *EmulationController) Close() {
	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		return
	}
	c.closed = true
	c.suspended = true
	conn := c.activeConn
	c.activeConn = nil
	close(c.stopCh)
	c.stateMu.Unlock()

	if conn != nil {
		conn.closeWithError(errors.New("emulation controller closed"), false)
	}
}
