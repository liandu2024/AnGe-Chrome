package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxy"
	"ange-chrome/internal/store"
	"ange-chrome/internal/web"
)

const (
	ShellCSRFHeader                  = "X-AnGe-Shell"
	ShellLangCookieName              = "ange_chrome_lang"
	ShellThemeCookieName             = "ange_chrome_theme"
	defaultTabCloseGrace             = 1500 * time.Millisecond
	defaultPopupClaimTimeout         = 25 * time.Second
	defaultPendingOpenTTL            = 15 * time.Second
	defaultTabPollInterval           = 250 * time.Millisecond
	defaultWindowBoundsCheckInterval = 2 * time.Second
	defaultWindowResizeSettleDelay   = 400 * time.Millisecond
	defaultExtOptionsPollDelay       = 400 * time.Millisecond
	defaultExtOptionsMaxPolls        = 8
	defaultSwitchPaintSettle         = 80 * time.Millisecond
	maxFaviconBytes                  = 512 * 1024
	faviconCacheTTL                  = 30 * time.Minute
	faviconCacheMaxEntries           = 128
)

var errShellTabNotFound = errors.New("shell tab not found")

type pendingOpenEntry struct {
	expiresAt     time.Time
	seenInPoll    bool
	originWakeURL string
	handoff       bool // Only the ticket's explicit tab ID may claim this page.
}

type tabMediaGateState struct {
	mountSeq   uint64
	armed      bool
	interacted bool
}

type tabSSEEvent struct {
	Type              string `json:"type"` // "meta" | "state" | "popup" | "closed"
	TabID             string `json:"tabId"`
	URL               string `json:"url,omitempty"`
	Title             string `json:"title,omitempty"`
	FaviconVer        string `json:"faviconVer,omitempty"`
	OpenMode          string `json:"openMode,omitempty"`
	SingleTabMode     *bool  `json:"singleTabMode,omitempty"`
	ChromeTopBarPx    *int   `json:"chromeTopBarPx,omitempty"`
	ChromeOuterHeight *int   `json:"chromeOuterHeight,omitempty"`
	ChromeInnerHeight *int   `json:"chromeInnerHeight,omitempty"`
}

type managedTab struct {
	id                  string
	lastURL             string
	lastTitle           string
	lastFavicon         string
	parentID            string
	childIDs            map[string]struct{}
	subs                map[chan tabSSEEvent]struct{}
	closeTimer          *time.Timer
	closeDeadline       time.Time
	adoptedHandoffUntil time.Time
	detachPending       bool
	detachMuted         bool
	createdAt           time.Time
}

type cachedFavicon struct {
	contentType string
	body        []byte
	expiresAt   time.Time
}

type viewportMeasureCall struct {
	done chan struct{}
	res  cdp.ViewportChromeMetrics
	ok   bool
}

type tabViewportState struct {
	cachedMetrics    cdp.ViewportChromeMetrics
	hasCachedMetrics bool
	lastSentMetrics  cdp.ViewportChromeMetrics
	hasSentMetrics   bool
	lastWindowState  string
	lastOuterHeight  int
	lastCheckAt      time.Time
}

type tabRegistry struct {
	ctrl                cdp.TabController
	mgr                 *lifecycle.Manager
	namespace           string
	ensureAwake         func(ctx context.Context) error
	immersiveEnabled    func() bool
	immersiveMethod     func() string
	newTabMediaPolicy   func() string
	allowPrivateURLs    func() bool
	singleTabMode       func() bool
	closeGrace          time.Duration
	pendingOpenTTL      time.Duration
	pollEvery           time.Duration
	windowCheckEvery    time.Duration
	resizeMeasureDelay  time.Duration
	extOptionsPollDelay time.Duration
	switchPaintSettle   time.Duration

	healMu          sync.Mutex
	healInFlight    bool
	healedWakeToken int64
	healedMethod    string

	sweepMu      sync.Mutex
	stdRestoreMu sync.Mutex

	fallbackMu     sync.RWMutex
	fallbackUIMode string

	mu                  sync.Mutex
	lastTheme           string
	tabs                map[string]*managedTab
	tabMetrics          map[string]*tabViewportState
	appWindowTabIDs     map[string]struct{}
	mediaGates          map[string]tabMediaGateState
	pendingOpen         map[string]pendingOpenEntry
	pendingWakeURLs     map[string]time.Time
	knownUnassigned     map[string]struct{}
	recentlyClosed      map[string]time.Time
	recentAppLinks      map[string]time.Time
	activeTabID         string
	pollRunning         bool
	cachedMetrics       cdp.ViewportChromeMetrics
	cachedWakeToken     int64
	hasCachedMetrics    bool
	lastSentMetrics     cdp.ViewportChromeMetrics
	hasSentMetrics      bool
	lastWindowState     string
	lastOuterHeight     int
	lastWindowCheckAt   time.Time
	pendingResizeTimer  *time.Timer
	pendingResizeHeight int
	inFlightMeasures    map[string]*viewportMeasureCall

	favMu     sync.Mutex
	favCache  map[string]cachedFavicon
	favClient *http.Client
	favLANCli *http.Client
}

func newTabRegistry(inspector cdp.Inspector, mgr *lifecycle.Manager) *tabRegistry {
	ctrl, _ := inspector.(cdp.TabController)
	baseTransport := func(skipTLS bool) *http.Transport {
		return &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   3 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:        16,
			IdleConnTimeout:     60 * time.Second,
			TLSHandshakeTimeout: 3 * time.Second,
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: skipTLS},
		}
	}
	return &tabRegistry{
		ctrl:                ctrl,
		mgr:                 mgr,
		closeGrace:          defaultTabCloseGrace,
		pendingOpenTTL:      defaultPendingOpenTTL,
		pollEvery:           defaultTabPollInterval,
		windowCheckEvery:    defaultWindowBoundsCheckInterval,
		resizeMeasureDelay:  defaultWindowResizeSettleDelay,
		extOptionsPollDelay: defaultExtOptionsPollDelay,
		switchPaintSettle:   defaultSwitchPaintSettle,
		tabs:                make(map[string]*managedTab),
		tabMetrics:          make(map[string]*tabViewportState),
		appWindowTabIDs:     make(map[string]struct{}),
		mediaGates:          make(map[string]tabMediaGateState),
		pendingOpen:         make(map[string]pendingOpenEntry),
		pendingWakeURLs:     make(map[string]time.Time),
		knownUnassigned:     make(map[string]struct{}),
		recentlyClosed:      make(map[string]time.Time),
		recentAppLinks:      make(map[string]time.Time),
		inFlightMeasures:    make(map[string]*viewportMeasureCall),
		favCache:            make(map[string]cachedFavicon),
		favClient:           &http.Client{Timeout: 4 * time.Second, Transport: baseTransport(false)},
		favLANCli:           &http.Client{Timeout: 4 * time.Second, Transport: baseTransport(true)},
	}
}

func computeFaviconVersion(rawFavicon, pageURL string) string {
	key := strings.TrimSpace(rawFavicon)
	if key == "" {
		if u, err := url.Parse(strings.TrimSpace(pageURL)); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			key = u.Scheme + "://" + u.Host + "/favicon.ico"
		}
	}
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:6])
}

func (r *tabRegistry) available() bool {
	return r != nil && r.ctrl != nil
}

func (r *tabRegistry) currentWakeToken() int64 {
	if r.mgr == nil {
		return 1
	}
	return r.mgr.WakeGeneration()
}

func (r *tabRegistry) cancelPendingResizeLocked() {
	if r.pendingResizeTimer != nil {
		r.pendingResizeTimer.Stop()
		r.pendingResizeTimer = nil
	}
	r.pendingResizeHeight = 0
}

func (r *tabRegistry) ensureTabViewportStateLocked(tabID string) *tabViewportState {
	if r.tabMetrics == nil {
		r.tabMetrics = make(map[string]*tabViewportState)
	}
	ts, ok := r.tabMetrics[tabID]
	if !ok {
		ts = &tabViewportState{}
		r.tabMetrics[tabID] = ts
	}
	return ts
}

func (r *tabRegistry) isPerTabMetricsMode() bool {
	if !r.isImmersive() {
		return false
	}
	if r.effectiveImmersiveMethod() == store.ImmersiveMethodApp {
		return true
	}
	r.mu.Lock()
	hasAppTabs := len(r.appWindowTabIDs) > 0
	r.mu.Unlock()
	return hasAppTabs
}

func (r *tabRegistry) resetWakeMetricsLocked(wakeToken int64) {
	r.hasCachedMetrics = false
	r.cachedWakeToken = wakeToken
	r.lastWindowState = ""
	r.lastOuterHeight = 0
	r.lastWindowCheckAt = time.Time{}
	r.tabMetrics = make(map[string]*tabViewportState)
	r.appWindowTabIDs = make(map[string]struct{})
	r.cancelPendingResizeLocked()
}

func (r *tabRegistry) invalidateMetricsCache() {
	r.mu.Lock()
	r.hasCachedMetrics = false
	for _, ts := range r.tabMetrics {
		if ts != nil {
			ts.hasCachedMetrics = false
		}
	}
	r.mu.Unlock()
}

func (r *tabRegistry) invalidateTabMetricsCache(tabID string) {
	tabID = strings.TrimSpace(tabID)
	if tabID == "" {
		return
	}
	r.mu.Lock()
	if ts, ok := r.tabMetrics[tabID]; ok && ts != nil {
		ts.hasCachedMetrics = false
	}
	r.mu.Unlock()
}

func (r *tabRegistry) hasValidCachedAppMetrics(tabID string) bool {
	tabID = strings.TrimSpace(tabID)
	if tabID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tabMetrics == nil {
		return false
	}
	ts, ok := r.tabMetrics[tabID]
	return ok && ts != nil && ts.hasCachedMetrics && ts.cachedMetrics.TopBarHeight == 0 && ts.cachedMetrics.OuterHeight > 0
}

func (r *tabRegistry) setFallbackUIMode(mode string) {
	if strings.TrimSpace(mode) == "" {
		return
	}
	r.fallbackMu.Lock()
	r.fallbackUIMode = mode
	r.fallbackMu.Unlock()
}

func (r *tabRegistry) getFallbackUIMode() string {
	r.fallbackMu.RLock()
	m := r.fallbackUIMode
	r.fallbackMu.RUnlock()
	return m
}

func (r *tabRegistry) isImmersive() bool {
	if !r.available() {
		return false
	}
	if r.immersiveEnabled != nil {
		return r.immersiveEnabled()
	}
	return true
}

func (r *tabRegistry) effectiveImmersiveMethod() string {
	if r.immersiveMethod != nil {
		return store.NormalizeImmersiveMethod(r.immersiveMethod())
	}
	return store.ImmersiveMethodApp
}

func (r *tabRegistry) effectiveNewTabMediaPolicy() string {
	if r.newTabMediaPolicy != nil {
		return store.NormalizeNewTabMediaPolicy(r.newTabMediaPolicy())
	}
	return store.NewTabMediaPolicyPause
}

func (r *tabRegistry) effectiveAllowPrivateURLs() bool {
	if r.allowPrivateURLs != nil {
		return r.allowPrivateURLs()
	}
	if ap, ok := r.ctrl.(interface{ AllowPrivate() bool }); ok {
		return ap.AllowPrivate()
	}
	return false
}

func (r *tabRegistry) effectiveSingleTabMode() bool {
	if r == nil {
		return false
	}
	if r.singleTabMode != nil {
		return r.singleTabMode()
	}
	if stg, ok := r.ctrl.(cdp.SingleTabGuardController); ok {
		return stg.IsSingleTabGuardActive()
	}
	return false
}

func (r *tabRegistry) preferredSingleTabPrimaryID() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	if mt := r.findActiveSubscriberTabLocked(); mt != nil && mt.id != "" {
		id := mt.id
		r.mu.Unlock()
		return id
	}
	if r.activeTabID != "" {
		if _, ok := r.tabs[r.activeTabID]; ok {
			id := r.activeTabID
			r.mu.Unlock()
			return id
		}
	}
	var newestID string
	var newestAt time.Time
	for id, mt := range r.tabs {
		if mt == nil || id == "" {
			continue
		}
		if newestID == "" || mt.createdAt.After(newestAt) {
			newestID = id
			newestAt = mt.createdAt
		}
	}
	r.mu.Unlock()
	if newestID != "" {
		return newestID
	}
	if stg, ok := r.ctrl.(cdp.SingleTabGuardController); ok {
		return stg.SingleTabPrimaryTarget()
	}
	return ""
}

func (r *tabRegistry) canUseAppWindowPlaceholder() bool {
	if !r.isImmersive() || r.effectiveImmersiveMethod() != store.ImmersiveMethodApp {
		return false
	}
	ac, ok := r.ctrl.(cdp.AppWindowTabCreator)
	return ok && ac.HasAppLauncher()
}

const defaultAppLinkDedupWindow = 250 * time.Millisecond

func (r *tabRegistry) syncAppLinkInterceptor(ctx context.Context) {
	if !r.available() {
		return
	}
	if r.mgr != nil && r.mgr.State() != lifecycle.StateReady {
		return
	}
	single := r.effectiveSingleTabMode()
	if single {
		if ali, ok := r.ctrl.(cdp.AppLinkInterceptor); ok {
			ali.DisableAppLinkIntercept()
		}
		if stg, ok := r.ctrl.(cdp.SingleTabGuardController); ok {
			pref := r.preferredSingleTabPrimaryID()
			eCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
			_ = stg.EnableSingleTabGuard(eCtx, pref)
			cancel()
		}
		return
	}
	if stg, ok := r.ctrl.(cdp.SingleTabGuardController); ok {
		stg.DisableSingleTabGuard()
	}
	if ali, ok := r.ctrl.(cdp.AppLinkInterceptor); ok {
		if r.isImmersive() && r.effectiveImmersiveMethod() == store.ImmersiveMethodApp {
			eCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			_ = ali.EnableAppLinkIntercept(eCtx, r.handleAppLinkOpen)
			cancel()
		} else {
			ali.DisableAppLinkIntercept()
		}
	}
}

// SyncSingleTabPolicy hot-applies SingleTabGuard / AppLinkBridge mutual exclusion, converges excess stock tabs,
// and broadcasts updated singleTabMode state to live SSE shell subscribers without restarting the container.
func (r *tabRegistry) SyncSingleTabPolicy(ctx context.Context) {
	if r == nil {
		return
	}
	r.syncAppLinkInterceptor(ctx)
	single := r.effectiveSingleTabMode()
	r.mu.Lock()
	for id, mt := range r.tabs {
		if mt == nil || len(mt.subs) == 0 {
			continue
		}
		sVal := single
		broadcastTabEventLocked(mt, tabSSEEvent{
			Type:          "state",
			TabID:         id,
			SingleTabMode: &sVal,
		})
	}
	r.mu.Unlock()
	if single && r.available() && (r.mgr == nil || r.mgr.State() == lifecycle.StateReady) {
		lCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		pages, err := r.ctrl.ListTabs(lCtx)
		cancel()
		if err == nil {
			r.reconcilePages(pages)
		}
	}
}

func (r *tabRegistry) handleAppLinkOpen(sourceTabID, targetURL string) {
	if r.effectiveSingleTabMode() || !r.isImmersive() || r.effectiveImmersiveMethod() != store.ImmersiveMethodApp {
		return
	}
	cleanURL, err := cdp.ValidateTargetURL(strings.TrimSpace(targetURL), r.effectiveAllowPrivateURLs())
	if err != nil || cleanURL == "" {
		return
	}

	sourceTabID = strings.TrimSpace(sourceTabID)
	now := time.Now()

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.recentAppLinks == nil {
		r.recentAppLinks = make(map[string]time.Time)
	}
	for k, ts := range r.recentAppLinks {
		if now.Sub(ts) > 2*time.Second {
			delete(r.recentAppLinks, k)
		}
	}

	var mt *managedTab
	if sourceTabID != "" {
		if cand, ok := r.tabs[sourceTabID]; ok && len(cand.subs) > 0 {
			mt = cand
		}
	}
	if mt == nil {
		mt = r.findActiveSubscriberTabLocked()
	}
	if mt == nil {
		return
	}

	srcKey := sourceTabID + "\x00" + cleanURL
	dstKey := mt.id + "\x00" + cleanURL
	if ts, exists := r.recentAppLinks[srcKey]; exists && now.Sub(ts) < defaultAppLinkDedupWindow {
		return
	}
	if ts, exists := r.recentAppLinks[dstKey]; exists && now.Sub(ts) < defaultAppLinkDedupWindow {
		return
	}
	r.recentAppLinks[srcKey] = now
	r.recentAppLinks[dstKey] = now

	broadcastTabEventLocked(mt, tabSSEEvent{
		Type:     "popup",
		TabID:    "",
		URL:      cleanURL,
		OpenMode: "fresh",
	})
}

// syncTabMediaGateOnMount arms the pre-interaction cloud media gate on tabID whenever a host browser
// shell mounts or claims a cloud tab (new tab open, #__t= popup handoff, or F5 reload) and the effective
// namespace newTabMediaPolicy is "pause"; when "autoplay", any prior gate on tabID is disarmed.
func (r *tabRegistry) syncTabMediaGateOnMount(ctx context.Context, tabID string) {
	tabID = strings.TrimSpace(tabID)
	if tabID == "" || !r.available() {
		return
	}
	gc, ok := r.ctrl.(cdp.TabMediaGateController)
	if !ok {
		return
	}
	if r.effectiveNewTabMediaPolicy() != store.NewTabMediaPolicyPause {
		r.disarmTabMediaGateIfArmed(ctx, tabID)
		return
	}

	r.mu.Lock()
	if r.mediaGates == nil {
		r.mediaGates = make(map[string]tabMediaGateState)
	}
	st := r.mediaGates[tabID]
	st.mountSeq++
	st.armed = true
	st.interacted = false
	seq := st.mountSeq
	r.mediaGates[tabID] = st
	r.mu.Unlock()

	armOnce := func() error {
		aCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		defer cancel()
		return gc.ArmTabMediaGate(aCtx, tabID, func(releasedID string) {
			r.onTabMediaGateReleased(releasedID, seq)
		})
	}
	err := armOnce()
	if err != nil && ctx.Err() == nil {
		timer := time.NewTimer(80 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
			err = armOnce()
		}
	}
	if err != nil {
		log.Printf("[ange-chrome] ArmTabMediaGate failed for tab %s: %v", tabID, err)
		r.mu.Lock()
		if cur, exists := r.mediaGates[tabID]; exists && cur.mountSeq == seq {
			cur.armed = false
			r.mediaGates[tabID] = cur
		}
		r.mu.Unlock()
	}
}

func (r *tabRegistry) disarmTabMediaGateIfArmed(ctx context.Context, tabID string) {
	tabID = strings.TrimSpace(tabID)
	if tabID == "" || !r.available() {
		return
	}
	gc, hasGC := r.ctrl.(cdp.TabMediaGateController)
	r.mu.Lock()
	st, exists := r.mediaGates[tabID]
	wasArmed := exists && st.armed
	if exists {
		st.mountSeq++
		st.armed = false
		r.mediaGates[tabID] = st
	}
	r.mu.Unlock()
	if wasArmed && hasGC {
		dCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		_ = gc.DisarmTabMediaGate(dCtx, tabID)
		cancel()
	}
}

func (r *tabRegistry) onTabMediaGateReleased(tabID string, mountSeq uint64) {
	tabID = strings.TrimSpace(tabID)
	if tabID == "" {
		return
	}
	gc, hasGC := r.ctrl.(cdp.TabMediaGateController)
	shouldDisarm := false
	r.mu.Lock()
	if st, ok := r.mediaGates[tabID]; ok && st.mountSeq == mountSeq {
		st.armed = false
		st.interacted = true
		r.mediaGates[tabID] = st
		shouldDisarm = hasGC
	}
	r.mu.Unlock()
	if shouldDisarm {
		dCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		_ = gc.DisarmTabMediaGate(dCtx, tabID)
		cancel()
	}
}

func (r *tabRegistry) cleanupTabMediaGate(ctx context.Context, tabID string) {
	tabID = strings.TrimSpace(tabID)
	if tabID == "" {
		return
	}
	r.mu.Lock()
	st, ok := r.mediaGates[tabID]
	delete(r.mediaGates, tabID)
	r.mu.Unlock()
	if ok && st.armed {
		if gc, hasGC := r.ctrl.(cdp.TabMediaGateController); hasGC {
			dCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
			_ = gc.DisarmTabMediaGate(dCtx, tabID)
			cancel()
		}
	}
}

// SyncMediaGatePolicy hot-syncs active tab media gates when a namespace's newTabMediaPolicy changes.
// Switching to "autoplay" immediately revokes Page.addScriptToEvaluateOnNewDocument and disarms active gates.
func (r *tabRegistry) SyncMediaGatePolicy(ctx context.Context) {
	if !r.available() {
		return
	}
	if r.mgr != nil && r.mgr.State() != lifecycle.StateReady {
		return
	}
	if r.effectiveNewTabMediaPolicy() != store.NewTabMediaPolicyAutoplay {
		return
	}
	gc, ok := r.ctrl.(cdp.TabMediaGateController)
	if !ok {
		return
	}
	r.mu.Lock()
	var toDisarm []string
	for id, st := range r.mediaGates {
		if st.armed {
			st.mountSeq++
			st.armed = false
			r.mediaGates[id] = st
			toDisarm = append(toDisarm, id)
		}
	}
	r.mu.Unlock()
	for _, id := range toDisarm {
		dCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		_ = gc.DisarmTabMediaGate(dCtx, id)
		cancel()
	}
}

// reconcileImmersiveWindowState enforces the effective immersive window method ("fullscreen", "kiosk", "crop", or "app")
// when binding or activating an immersive shell tab.
func (r *tabRegistry) reconcileImmersiveWindowState(ctx context.Context, tabID string) {
	r.syncAppLinkInterceptor(ctx)
	tabID = strings.TrimSpace(tabID)
	if !r.isImmersive() || tabID == "" {
		return
	}
	if r.mgr != nil && r.mgr.State() != lifecycle.StateReady {
		return
	}
	switch r.effectiveImmersiveMethod() {
	case store.ImmersiveMethodCrop:
		r.triggerCropWindowHealAsync(tabID)
	case store.ImmersiveMethodKiosk:
		r.ensureKioskWindowMetrics(ctx, tabID)
	case store.ImmersiveMethodApp:
		r.ensureAppWindowMetrics(ctx, tabID)
	default:
		r.ensureFullscreenWindow(ctx, tabID)
	}
}

func (r *tabRegistry) ensureAppWindowMetrics(ctx context.Context, tabID string) {
	token := r.currentWakeToken()
	wCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()

	if wm, ok := r.ctrl.(cdp.WindowMaximizer); ok {
		_ = wm.EnsureWindowMaximized(wCtx, tabID)
	} else {
		_ = r.ctrl.EnsureNonFullscreenMaximized(wCtx, tabID)
	}

	r.healMu.Lock()
	r.healInFlight = false
	r.healedWakeToken = token
	r.healedMethod = store.ImmersiveMethodApp
	r.healMu.Unlock()

	const (
		maxSettleRetries = 5
		settleRetryDelay = 60 * time.Millisecond
	)
	for attempt := 0; attempt <= maxSettleRetries; attempt++ {
		r.invalidateTabMetricsCache(tabID)
		m, ok := r.MeasureViewportMetrics(wCtx, tabID, true)
		if ok && m.OuterHeight > 0 {
			return
		}
		if attempt == maxSettleRetries || wCtx.Err() != nil {
			return
		}
		timer := time.NewTimer(settleRetryDelay)
		select {
		case <-timer.C:
		case <-wCtx.Done():
			timer.Stop()
			return
		}
	}
}

func (r *tabRegistry) ensureKioskWindowMetrics(ctx context.Context, tabID string) {
	token := r.currentWakeToken()

	r.mu.Lock()
	r.cancelPendingResizeLocked()
	outerH := r.cachedMetrics.OuterHeight
	r.mu.Unlock()

	if outerH <= 0 && tabID != "" {
		if wbi, ok := r.ctrl.(cdp.WindowBoundsInspector); ok {
			bCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			if bounds, err := wbi.GetWindowBounds(bCtx, tabID); err == nil && bounds.Height > 0 {
				outerH = bounds.Height
			}
			cancel()
		}
	}
	if outerH <= 0 {
		outerH = 1080
	}

	r.healMu.Lock()
	r.healInFlight = false
	r.healedWakeToken = token
	r.healedMethod = store.ImmersiveMethodKiosk
	r.healMu.Unlock()

	r.recordAndBroadcastTabMetrics(tabID, cdp.ViewportChromeMetrics{
		WindowState:  "fullscreen",
		OuterHeight:  outerH,
		InnerHeight:  outerH,
		TopBarHeight: 0,
	}, token, false)
}

func (r *tabRegistry) ensureFullscreenWindow(ctx context.Context, tabID string) {
	token := r.currentWakeToken()
	wCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()

	alreadyFullscreen := false
	if wbi, ok := r.ctrl.(cdp.WindowBoundsInspector); ok {
		if pre, err := wbi.GetWindowBounds(wCtx, tabID); err == nil {
			alreadyFullscreen = strings.EqualFold(strings.TrimSpace(pre.WindowState), "fullscreen")
		}
	}

	if !alreadyFullscreen {
		if err := r.ctrl.EnsureWindowFullscreen(wCtx, tabID, true); err != nil {
			return
		}
	}

	r.healMu.Lock()
	r.healInFlight = false
	r.healedWakeToken = token
	r.healedMethod = store.ImmersiveMethodFullscreen
	r.healMu.Unlock()

	r.mu.Lock()
	staleCache := !r.hasCachedMetrics || !strings.EqualFold(r.cachedMetrics.WindowState, "fullscreen") || r.cachedMetrics.TopBarHeight != 0
	r.mu.Unlock()

	if !alreadyFullscreen || staleCache {
		r.invalidateMetricsCache()
		m, ok := r.MeasureViewportMetrics(wCtx, tabID, true)
		if !ok || !strings.EqualFold(strings.TrimSpace(m.WindowState), "fullscreen") {
			go func(target string, wakeTok int64) {
				time.Sleep(100 * time.Millisecond)
				if r.currentWakeToken() != wakeTok || !r.isImmersive() || r.effectiveImmersiveMethod() != store.ImmersiveMethodFullscreen {
					return
				}
				mCtx, mCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
				_, _ = r.MeasureViewportMetrics(mCtx, target, true)
				mCancel()
			}(tabID, token)
		}
	}
}

// triggerCropWindowHealAsync asynchronously ensures once per (wake cycle, crop method) that an
// immersive crop-mode window is in normal/maximized state rather than browser fullscreen,
// without disrupting HTML5 video DOM fullscreen.
func (r *tabRegistry) triggerCropWindowHealAsync(tabID string) {
	token := r.currentWakeToken()
	if token == 0 {
		return
	}

	r.healMu.Lock()
	if r.healInFlight || (r.healedWakeToken == token && r.healedMethod == store.ImmersiveMethodCrop) {
		r.healMu.Unlock()
		return
	}
	r.healInFlight = true
	r.healMu.Unlock()

	go func(targetID string, wakeToken int64) {
		ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
		var wasFullscreen bool
		if wbi, ok := r.ctrl.(cdp.WindowBoundsInspector); ok {
			if pre, preErr := wbi.GetWindowBounds(ctx, targetID); preErr == nil {
				wasFullscreen = strings.EqualFold(strings.TrimSpace(pre.WindowState), "fullscreen")
			}
		} else {
			r.mu.Lock()
			wasFullscreen = r.hasCachedMetrics && strings.EqualFold(r.cachedMetrics.WindowState, "fullscreen")
			r.mu.Unlock()
		}
		err := r.ctrl.EnsureNonFullscreenMaximized(ctx, targetID)
		var healedFromFullscreen bool
		if err == nil && wasFullscreen {
			if wbi, ok := r.ctrl.(cdp.WindowBoundsInspector); ok {
				if post, postErr := wbi.GetWindowBounds(ctx, targetID); postErr == nil && !strings.EqualFold(strings.TrimSpace(post.WindowState), "fullscreen") {
					healedFromFullscreen = true
				}
			} else {
				healedFromFullscreen = true
			}
		}
		cancel()

		r.healMu.Lock()
		r.healInFlight = false
		if err == nil {
			r.healedWakeToken = wakeToken
			r.healedMethod = store.ImmersiveMethodCrop
		}
		r.healMu.Unlock()

		if healedFromFullscreen {
			r.invalidateMetricsCache()
			mCtx, mCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			_, _ = r.MeasureViewportMetrics(mCtx, targetID, true)
			mCancel()
		}
	}(tabID, token)
}

func (r *tabRegistry) resolveAnyTabID(ctx context.Context) string {
	if id := r.activeSubscriberTabID(); id != "" {
		return id
	}
	r.mu.Lock()
	id := r.activeTabID
	if id != "" {
		if _, exists := r.tabs[id]; !exists {
			id = ""
		}
	}
	if id == "" {
		for k := range r.tabs {
			id = k
			break
		}
	}
	r.mu.Unlock()
	if id != "" {
		return id
	}
	lCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	pages, err := r.ctrl.ListTabs(lCtx)
	cancel()
	if err == nil && len(pages) > 0 {
		r.mu.Lock()
		chosen := ""
		for _, p := range pages {
			if p.ID == "" {
				continue
			}
			_, closing := r.recentlyClosed[p.ID]
			if !closing && cdp.IsAppLauncherBlankURL(p.URL) {
				r.appWindowTabIDs[p.ID] = struct{}{}
			}
			if !closing && chosen == "" {
				chosen = p.ID
			}
		}
		r.mu.Unlock()
		if chosen != "" {
			return chosen
		}
		return pages[0].ID
	}
	return ""
}

// ApplyImmersiveMethod hot-switches or reconciles the Chrome window state of a running immersive workspace
// across "fullscreen", "kiosk", "crop", and "app".
func (r *tabRegistry) ApplyImmersiveMethod(ctx context.Context, rawMethod string) error {
	if !r.isImmersive() {
		r.syncAppLinkInterceptor(ctx)
		return nil
	}
	if r.mgr != nil && r.mgr.State() != lifecycle.StateReady {
		return nil
	}
	method := store.NormalizeImmersiveMethod(rawMethod)
	if r.effectiveSingleTabMode() {
		r.syncAppLinkInterceptor(ctx)
	} else if ali, ok := r.ctrl.(cdp.AppLinkInterceptor); ok {
		if method == store.ImmersiveMethodApp {
			eCtx, eCancel := context.WithTimeout(ctx, 2*time.Second)
			_ = ali.EnableAppLinkIntercept(eCtx, r.handleAppLinkOpen)
			eCancel()
		} else {
			ali.DisableAppLinkIntercept()
		}
	}

	opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	if method == store.ImmersiveMethodKiosk {
		tabID := r.resolveAnyTabID(opCtx)
		r.ensureKioskWindowMetrics(opCtx, tabID)
		return nil
	}

	// Wait for any in-flight final-tab teardown holding sweepMu to settle before snapshotting len(r.tabs).
	r.sweepMu.Lock()
	r.sweepMu.Unlock()

	r.mu.Lock()
	managedCount := len(r.tabs)
	r.mu.Unlock()

	if method == store.ImmersiveMethodApp {
		if managedCount == 0 {
			if ac, ok := r.ctrl.(cdp.AppWindowTabCreator); ok && ac.HasAppLauncher() {
				_ = r.sweepOrphanTabsForMethod(opCtx, nil, method)
			}
		}
	} else if managedCount == 0 {
		_ = r.sweepOrphanTabsForMethod(opCtx, nil, method)
	}

	tabID := r.resolveAnyTabID(opCtx)
	if tabID == "" {
		return nil
	}

	token := r.currentWakeToken()
	r.mu.Lock()
	targets := make([]string, 0, len(r.tabs)+1)
	seen := make(map[string]bool, len(r.tabs)+1)
	if tabID != "" {
		seen[tabID] = true
		targets = append(targets, tabID)
	}
	for id := range r.tabs {
		if id != "" && !seen[id] {
			seen[id] = true
			targets = append(targets, id)
		}
	}
	r.mu.Unlock()

	if method == store.ImmersiveMethodApp {
		r.healMu.Lock()
		r.healInFlight = false
		r.healedWakeToken = token
		r.healedMethod = method
		r.healMu.Unlock()
		r.invalidateMetricsCache()
		var firstErr error
		for _, id := range targets {
			var stepErr error
			if wm, ok := r.ctrl.(cdp.WindowMaximizer); ok {
				stepErr = wm.EnsureWindowMaximized(opCtx, id)
			} else {
				stepErr = r.ctrl.EnsureNonFullscreenMaximized(opCtx, id)
			}
			if stepErr != nil && firstErr == nil {
				firstErr = stepErr
			}
			_, _ = r.MeasureViewportMetrics(opCtx, id, true)
		}
		return firstErr
	}

	var firstErr error
	for _, id := range targets {
		var stepErr error
		if method == store.ImmersiveMethodCrop {
			stepErr = r.ctrl.EnsureNonFullscreenMaximized(opCtx, id)
		} else {
			stepErr = r.ctrl.EnsureWindowFullscreen(opCtx, id, true)
		}
		if stepErr != nil && firstErr == nil {
			firstErr = stepErr
		}
	}
	if firstErr != nil && len(targets) == 1 {
		return firstErr
	}

	r.healMu.Lock()
	r.healInFlight = false
	r.healedWakeToken = token
	r.healedMethod = method
	r.healMu.Unlock()

	r.invalidateMetricsCache()
	wantFullscreen := method == store.ImmersiveMethodFullscreen
	measureTargets := []string{tabID}
	if r.isPerTabMetricsMode() {
		measureTargets = targets
	}
	for _, mID := range measureTargets {
		m, ok := r.MeasureViewportMetrics(opCtx, mID, true)
		gotFullscreen := ok && strings.EqualFold(strings.TrimSpace(m.WindowState), "fullscreen")
		if wantFullscreen != gotFullscreen {
			go func(target string, expectFS bool, wakeTok int64) {
				time.Sleep(120 * time.Millisecond)
				if r.currentWakeToken() != wakeTok || !r.isImmersive() {
					return
				}
				if (r.effectiveImmersiveMethod() == store.ImmersiveMethodFullscreen) != expectFS {
					return
				}
				mCtx, mCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
				_, _ = r.MeasureViewportMetrics(mCtx, target, true)
				mCancel()
			}(mID, wantFullscreen, token)
		}
	}
	return firstErr
}

func (r *tabRegistry) cacheStandardTabMetrics(wakeToken int64, tabID string, m cdp.ViewportChromeMetrics) {
	tabID = strings.TrimSpace(tabID)
	if tabID == "" || m.TopBarHeight <= 0 {
		return
	}
	r.mu.Lock()
	if r.cachedWakeToken != wakeToken {
		r.resetWakeMetricsLocked(wakeToken)
	}
	ts := r.ensureTabViewportStateLocked(tabID)
	ts.cachedMetrics = m
	ts.hasCachedMetrics = true
	ts.lastWindowState = m.WindowState
	ts.lastOuterHeight = m.OuterHeight
	ts.lastCheckAt = time.Now()
	r.mu.Unlock()
}

// RestoreStandardWindows self-heals a running Chrome container into standard browser window mode
// (restoring Chrome's native tab bar and address bar with TopBarHeight > 0): disabling AppLinkIntercept,
// exiting browser fullscreen, migrating non-blank URLs out of chromeless --app windows into a maximized
// regular Chrome window, and closing all leftover --app windows (including 127.0.0.1:9224/blank placeholders).
func (r *tabRegistry) RestoreStandardWindows(ctx context.Context) error {
	if !r.available() {
		return nil
	}
	if r.mgr != nil && r.mgr.State() != lifecycle.StateReady {
		return nil
	}
	if ali, ok := r.ctrl.(cdp.AppLinkInterceptor); ok {
		ali.DisableAppLinkIntercept()
	}

	r.stdRestoreMu.Lock()
	defer r.stdRestoreMu.Unlock()

	if r.mgr != nil && r.mgr.State() != lifecycle.StateReady {
		return nil
	}

	// Wait for any in-flight final-tab sweep to settle before inspecting live pages.
	r.sweepMu.Lock()
	r.sweepMu.Unlock()

	opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	pages, err := r.ctrl.ListTabs(opCtx)
	if err != nil {
		return err
	}

	wakeToken := r.currentWakeToken()
	r.healMu.Lock()
	healedWasFS := r.healedMethod == store.ImmersiveMethodFullscreen
	r.healMu.Unlock()

	now := time.Now()
	r.mu.Lock()
	if r.cachedWakeToken != wakeToken {
		r.resetWakeMetricsLocked(wakeToken)
	}
	for id, ts := range r.recentlyClosed {
		if now.Sub(ts) > 30*time.Second {
			delete(r.recentlyClosed, id)
		}
	}
	closingIDs := make(map[string]bool, len(r.recentlyClosed))
	for id := range r.recentlyClosed {
		closingIDs[id] = true
	}
	knownAppIDs := make(map[string]bool, len(r.appWindowTabIDs))
	for id := range r.appWindowTabIDs {
		knownAppIDs[id] = true
	}
	cachedNormalIDs := make(map[string]bool, len(r.tabMetrics))
	for id, ts := range r.tabMetrics {
		if ts != nil && ts.hasCachedMetrics && ts.cachedMetrics.TopBarHeight > 0 &&
			!strings.EqualFold(strings.TrimSpace(ts.cachedMetrics.WindowState), "fullscreen") &&
			!knownAppIDs[id] {
			cachedNormalIDs[id] = true
		}
	}
	r.mu.Unlock()

	var appTabs []cdp.TabInfo
	var fullscreenTabs []cdp.TabInfo
	var normalTabs []cdp.TabInfo

	for _, p := range pages {
		id := strings.TrimSpace(p.ID)
		if id == "" || closingIDs[id] {
			continue
		}
		p.ID = id
		if cdp.IsAppLauncherBlankURL(p.URL) || knownAppIDs[id] {
			appTabs = append(appTabs, p)
			continue
		}
		if cachedNormalIDs[id] && !healedWasFS {
			normalTabs = append(normalTabs, p)
			continue
		}
		m, mErr := r.ctrl.GetViewportChromeMetrics(opCtx, id)
		if mErr == nil {
			ws := strings.ToLower(strings.TrimSpace(m.WindowState))
		Switch:
			switch {
			case ws == "fullscreen":
				fullscreenTabs = append(fullscreenTabs, p)
			case m.OuterHeight > 0 && m.InnerHeight > 0 && m.TopBarHeight == 0:
				appTabs = append(appTabs, p)
			default:
				normalTabs = append(normalTabs, p)
				if m.TopBarHeight > 0 {
					r.cacheStandardTabMetrics(wakeToken, id, m)
				}
				break Switch
			}
			continue
		}
		if wbi, ok := r.ctrl.(cdp.WindowBoundsInspector); ok {
			if b, bErr := wbi.GetWindowBounds(opCtx, id); bErr == nil && strings.EqualFold(strings.TrimSpace(b.WindowState), "fullscreen") {
				fullscreenTabs = append(fullscreenTabs, p)
				continue
			}
		}
		normalTabs = append(normalTabs, p)
	}

	cleanupDetachedImmersiveState := func(primaryID string, closed []cdp.TabInfo) {
		r.healMu.Lock()
		r.healInFlight = false
		r.healedMethod = ""
		r.healMu.Unlock()

		closedAt := time.Now()
		r.mu.Lock()
		clear(r.appWindowTabIDs)
		if r.recentlyClosed == nil {
			r.recentlyClosed = make(map[string]time.Time)
		}
		for _, ct := range closed {
			r.recentlyClosed[ct.ID] = closedAt
			delete(r.tabMetrics, ct.ID)
			delete(r.knownUnassigned, ct.ID)
			delete(r.pendingOpen, ct.ID)
		}
		if !r.isImmersive() {
			for id, mt := range r.tabs {
				if mt != nil && mt.closeTimer != nil {
					mt.closeTimer.Stop()
					mt.closeTimer = nil
				}
				r.unlinkTabFromGroupLocked(id)
				delete(r.tabs, id)
			}
		} else {
			for _, ct := range closed {
				if mt, exists := r.tabs[ct.ID]; exists {
					if mt != nil && mt.closeTimer != nil {
						mt.closeTimer.Stop()
						mt.closeTimer = nil
					}
					r.unlinkTabFromGroupLocked(ct.ID)
					delete(r.tabs, ct.ID)
				}
			}
		}
		if primaryID != "" {
			r.activeTabID = primaryID
		}
		r.hasCachedMetrics = false
		r.mu.Unlock()
	}

	// Steady-state fast path: already at least one regular Chrome window and zero --app / fullscreen windows.
	if len(appTabs) == 0 && len(fullscreenTabs) == 0 && len(normalTabs) > 0 {
		cleanupDetachedImmersiveState("", nil)
		return nil
	}

	// Step 1: Exit browser-level fullscreen on any fullscreen windows (immersive+fullscreen -> standard).
	if len(fullscreenTabs) > 0 {
		for _, ft := range fullscreenTabs {
			_ = r.ctrl.EnsureNonFullscreenMaximized(opCtx, ft.ID)
			if wm, ok := r.ctrl.(cdp.WindowMaximizer); ok {
				_ = wm.EnsureWindowMaximized(opCtx, ft.ID)
			}
			m, mErr := r.ctrl.GetViewportChromeMetrics(opCtx, ft.ID)
			if mErr == nil && !strings.EqualFold(strings.TrimSpace(m.WindowState), "fullscreen") &&
				m.OuterHeight > 0 && m.InnerHeight > 0 && m.TopBarHeight == 0 {
				appTabs = append(appTabs, ft)
				continue
			}
			normalTabs = append(normalTabs, ft)
			if mErr == nil && m.TopBarHeight > 0 {
				r.cacheStandardTabMetrics(wakeToken, ft.ID, m)
			}
		}
		if len(appTabs) == 0 && len(normalTabs) > 0 {
			cleanupDetachedImmersiveState(normalTabs[0].ID, nil)
			return nil
		}
	}

	// Step 2: Migrate business URLs out of chromeless --app windows into a regular Chrome window and close --app windows.
	stg, hasSTG := r.ctrl.(cdp.SingleTabGuardController)
	if hasSTG {
		endTransition := stg.BeginManagedSingleTabTransition(8 * time.Second)
		defer endTransition()
	}

	stgPrim := ""
	if hasSTG {
		stgPrim = strings.TrimSpace(stg.SingleTabPrimaryTarget())
	}
	prefID := strings.TrimSpace(r.preferredSingleTabPrimaryID())

	orderedAppTabs := make([]cdp.TabInfo, 0, len(appTabs))
	usedAppIdx := make([]bool, len(appTabs))
	appendMatchingApp := func(wantID string) {
		if wantID == "" {
			return
		}
		for i, at := range appTabs {
			if !usedAppIdx[i] && at.ID == wantID {
				usedAppIdx[i] = true
				orderedAppTabs = append(orderedAppTabs, at)
			}
		}
	}
	appendMatchingApp(stgPrim)
	appendMatchingApp(prefID)
	for i, at := range appTabs {
		if !usedAppIdx[i] {
			orderedAppTabs = append(orderedAppTabs, at)
		}
	}

	var businessURLs []string
	for _, at := range orderedAppTabs {
		u := strings.TrimSpace(at.URL)
		if u == "" || isBlankLikeURL(u) || cdp.IsAppLauncherBlankURL(u) {
			continue
		}
		businessURLs = append(businessURLs, u)
	}

	singleMode := r.effectiveSingleTabMode()
	var primaryNormalID string
	var createdIDs []string

	selectPreferredNormal := func(cands []cdp.TabInfo) cdp.TabInfo {
		for _, want := range []string{stgPrim, prefID} {
			if want == "" {
				continue
			}
			for _, nt := range cands {
				if nt.ID == want {
					return nt
				}
			}
		}
		for _, nt := range cands {
			u := strings.TrimSpace(nt.URL)
			if u != "" && !isBlankLikeURL(u) && !cdp.IsAppLauncherBlankURL(u) {
				return nt
			}
		}
		return cands[0]
	}

	if singleMode {
		if len(normalTabs) > 0 {
			chosen := selectPreferredNormal(normalTabs)
			primaryNormalID = chosen.ID
			if (isBlankLikeURL(chosen.URL) || cdp.IsAppLauncherBlankURL(chosen.URL)) && len(businessURLs) > 0 {
				_ = r.ctrl.NavigateTab(opCtx, chosen.ID, businessURLs[0])
			}
		} else {
			targetURL := "about:blank"
			if len(businessURLs) > 0 {
				targetURL = businessURLs[0]
			}
			created, cErr := r.ctrl.CreateTab(opCtx, targetURL)
			if cErr != nil {
				return cErr
			}
			if strings.TrimSpace(created.ID) != "" {
				created.ID = strings.TrimSpace(created.ID)
				if hasSTG {
					stg.AllowTemporarySingleTabTarget(created.ID, 8*time.Second)
					stg.SetSingleTabPrimaryTarget(created.ID)
				}
				normalTabs = append(normalTabs, created)
				createdIDs = append(createdIDs, created.ID)
				primaryNormalID = created.ID
			}
		}
	} else {
		for _, u := range businessURLs {
			created, cErr := r.ctrl.CreateTab(opCtx, u)
			if cErr == nil && strings.TrimSpace(created.ID) != "" {
				created.ID = strings.TrimSpace(created.ID)
				if hasSTG {
					stg.AllowTemporarySingleTabTarget(created.ID, 8*time.Second)
				}
				normalTabs = append(normalTabs, created)
				createdIDs = append(createdIDs, created.ID)
				if primaryNormalID == "" {
					primaryNormalID = created.ID
				}
			}
		}
		if len(normalTabs) == 0 {
			created, cErr := r.ctrl.CreateTab(opCtx, "about:blank")
			if cErr != nil {
				return cErr
			}
			if strings.TrimSpace(created.ID) != "" {
				created.ID = strings.TrimSpace(created.ID)
				if hasSTG {
					stg.AllowTemporarySingleTabTarget(created.ID, 8*time.Second)
				}
				normalTabs = append(normalTabs, created)
				createdIDs = append(createdIDs, created.ID)
				primaryNormalID = created.ID
			}
		}
	}

	if len(normalTabs) == 0 {
		return nil
	}
	if primaryNormalID == "" {
		primaryNormalID = selectPreferredNormal(normalTabs).ID
	}

	if hasSTG && primaryNormalID != "" {
		stg.AllowTemporarySingleTabTarget(primaryNormalID, 8*time.Second)
		stg.SetSingleTabPrimaryTarget(primaryNormalID)
	}
	if primaryNormalID != "" {
		_ = r.ctrl.EnsureNonFullscreenMaximized(opCtx, primaryNormalID)
		if wm, ok := r.ctrl.(cdp.WindowMaximizer); ok {
			_ = wm.EnsureWindowMaximized(opCtx, primaryNormalID)
		}
		_ = r.ctrl.ActivateTab(opCtx, primaryNormalID)
		if fc, ok := r.ctrl.(cdp.WindowFocusController); ok {
			_ = fc.RaiseTabWindow(opCtx, primaryNormalID)
		}
	}

	for _, at := range appTabs {
		r.cleanupTabMediaGate(opCtx, at.ID)
		r.clearPendingOpen(at.ID)
		_ = r.ctrl.CloseTab(opCtx, at.ID)
	}
	if primaryNormalID != "" && len(appTabs) > 0 {
		_ = r.ctrl.ActivateTab(opCtx, primaryNormalID)
		if fc, ok := r.ctrl.(cdp.WindowFocusController); ok {
			_ = fc.RaiseTabWindow(opCtx, primaryNormalID)
		}
	}
	for _, cid := range createdIDs {
		if m, mErr := r.ctrl.GetViewportChromeMetrics(opCtx, cid); mErr == nil && m.TopBarHeight > 0 {
			r.cacheStandardTabMetrics(wakeToken, cid, m)
		}
	}

	cleanupDetachedImmersiveState(primaryNormalID, appTabs)
	return nil
}

// MeasureViewportMetrics measures Chrome window and visual viewport heights on demand with per-tab isolation
// in app-window mode (and shared workspace caching in single-window modes), singleflight deduplication, and
// change-only SSE "state" delivery.
func (r *tabRegistry) MeasureViewportMetrics(ctx context.Context, tabID string, force bool) (cdp.ViewportChromeMetrics, bool) {
	if !r.available() {
		return cdp.ViewportChromeMetrics{}, false
	}
	if r.mgr != nil && r.mgr.State() != lifecycle.StateReady {
		return cdp.ViewportChromeMetrics{}, false
	}

	wakeToken := r.currentWakeToken()
	perTab := r.isPerTabMetricsMode()
	tabID = strings.TrimSpace(tabID)

	r.mu.Lock()
	if r.cachedWakeToken != wakeToken {
		r.resetWakeMetricsLocked(wakeToken)
	}
	if tabID == "" {
		tabID = r.activeTabID
		if tabID == "" {
			for id := range r.tabs {
				tabID = id
				break
			}
		}
	}
	if !force {
		if tabID != "" {
			if ts := r.tabMetrics[tabID]; ts != nil && ts.hasCachedMetrics {
				m := ts.cachedMetrics
				r.mu.Unlock()
				return m, true
			}
		}
		if !perTab && r.hasCachedMetrics {
			m := r.cachedMetrics
			r.mu.Unlock()
			return m, true
		}
	}
	if tabID == "" {
		r.mu.Unlock()
		return cdp.ViewportChromeMetrics{}, false
	}
	sfKey := tabID
	if !perTab {
		sfKey = "*"
	}
	if r.inFlightMeasures == nil {
		r.inFlightMeasures = make(map[string]*viewportMeasureCall)
	}
	if existingCall, inflight := r.inFlightMeasures[sfKey]; inflight {
		r.mu.Unlock()
		select {
		case <-existingCall.done:
			return existingCall.res, existingCall.ok
		case <-ctx.Done():
			r.mu.Lock()
			if ts := r.tabMetrics[tabID]; ts != nil && ts.hasCachedMetrics {
				m := ts.cachedMetrics
				r.mu.Unlock()
				return m, true
			}
			if !perTab && r.hasCachedMetrics {
				m := r.cachedMetrics
				r.mu.Unlock()
				return m, true
			}
			r.mu.Unlock()
			return cdp.ViewportChromeMetrics{}, false
		}
	}
	call := &viewportMeasureCall{done: make(chan struct{})}
	r.inFlightMeasures[sfKey] = call
	r.mu.Unlock()

	mCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	m, err := r.ctrl.GetViewportChromeMetrics(mCtx, tabID)
	cancel()

	if err == nil {
		r.recordAndBroadcastTabMetrics(tabID, m, wakeToken, perTab)
		call.res = m
		call.ok = true
	} else {
		r.mu.Lock()
		if ts := r.tabMetrics[tabID]; ts != nil && ts.hasCachedMetrics {
			call.res = ts.cachedMetrics
			call.ok = true
		} else if !perTab && r.hasCachedMetrics {
			call.res = r.cachedMetrics
			call.ok = true
		}
		r.mu.Unlock()
	}

	r.mu.Lock()
	delete(r.inFlightMeasures, sfKey)
	r.mu.Unlock()
	close(call.done)
	return call.res, call.ok
}

func (r *tabRegistry) recordAndBroadcastTabMetrics(tabID string, m cdp.ViewportChromeMetrics, wakeToken int64, onlyTargetTab bool) {
	isCropImmersive := r.isImmersive() && r.effectiveImmersiveMethod() == store.ImmersiveMethodCrop
	r.mu.Lock()
	defer r.mu.Unlock()

	if wakeToken != 0 && r.cachedWakeToken != wakeToken {
		r.cachedWakeToken = wakeToken
	}
	tabID = strings.TrimSpace(tabID)
	_, isAppWinTab := r.appWindowTabIDs[tabID]
	isolateTarget := onlyTargetTab || (isCropImmersive && isAppWinTab && m.TopBarHeight == 0)
	normWinState := strings.ToLower(strings.TrimSpace(m.WindowState))
	if !isolateTarget {
		r.cachedMetrics = m
		r.hasCachedMetrics = true
		r.lastWindowState = normWinState
		if m.OuterHeight > 0 {
			r.lastOuterHeight = m.OuterHeight
		}
	} else if m.OuterHeight > 0 && r.cachedMetrics.OuterHeight <= 0 && !(isCropImmersive && isAppWinTab) {
		r.cachedMetrics.OuterHeight = m.OuterHeight
	}

	if tabID != "" {
		ts := r.ensureTabViewportStateLocked(tabID)
		ts.cachedMetrics = m
		ts.hasCachedMetrics = true
		ts.lastWindowState = normWinState
		if m.OuterHeight > 0 {
			ts.lastOuterHeight = m.OuterHeight
		}
	}

	topBar := m.TopBarHeight
	outerH := m.OuterHeight
	innerH := m.InnerHeight

	if isolateTarget {
		if tabID == "" {
			return
		}
		ts := r.ensureTabViewportStateLocked(tabID)
		mt, exists := r.tabs[tabID]
		if !exists || len(mt.subs) == 0 {
			return
		}
		if ts.hasSentMetrics && ts.lastSentMetrics.TopBarHeight == m.TopBarHeight {
			return
		}
		ts.lastSentMetrics = m
		ts.hasSentMetrics = true
		broadcastTabEventLocked(mt, tabSSEEvent{
			Type:              "state",
			TabID:             tabID,
			ChromeTopBarPx:    &topBar,
			ChromeOuterHeight: &outerH,
			ChromeInnerHeight: &innerH,
		})
		return
	}

	// 单窗口共享模式（fullscreen / kiosk / crop）：仅对 topBar 高度真正变化的订阅页签推送 SSE state
	pushedAny := false
	for id, mt := range r.tabs {
		its := r.ensureTabViewportStateLocked(id)
		its.cachedMetrics = m
		its.hasCachedMetrics = true
		its.lastWindowState = normWinState
		if m.OuterHeight > 0 {
			its.lastOuterHeight = m.OuterHeight
		}
		if len(mt.subs) == 0 {
			continue
		}
		if its.hasSentMetrics && its.lastSentMetrics.TopBarHeight == m.TopBarHeight && r.hasSentMetrics && r.lastSentMetrics.TopBarHeight == m.TopBarHeight {
			continue
		}
		its.lastSentMetrics = m
		its.hasSentMetrics = true
		pushedAny = true
		broadcastTabEventLocked(mt, tabSSEEvent{
			Type:              "state",
			TabID:             id,
			ChromeTopBarPx:    &topBar,
			ChromeOuterHeight: &outerH,
			ChromeInnerHeight: &innerH,
		})
	}
	if pushedAny {
		r.lastSentMetrics = m
		r.hasSentMetrics = true
	}
}

// TabState returns sanitized metadata and live/cached viewport chrome metrics for tabID.
func (r *tabRegistry) TabState(ctx context.Context, tabID string) (cdp.TabInfo, cdp.ViewportChromeMetrics, error) {
	if !r.available() {
		return cdp.TabInfo{}, cdp.ViewportChromeMetrics{}, errors.New("cdp tab controller unavailable")
	}
	tabID = strings.TrimSpace(tabID)
	if tabID == "" {
		return cdp.TabInfo{}, cdp.ViewportChromeMetrics{}, errShellTabNotFound
	}

	var info cdp.TabInfo
	found := false
	r.mu.Lock()
	if mt, ok := r.tabs[tabID]; ok {
		info = cdp.TabInfo{
			ID:         tabID,
			URL:        mt.lastURL,
			Title:      cdp.StripInternalFocusTitleTag(mt.lastTitle),
			FaviconURL: mt.lastFavicon,
		}
		found = true
	}
	r.mu.Unlock()

	if !found || info.URL == "" {
		if pages, err := r.ctrl.ListTabs(ctx); err == nil {
			for _, p := range pages {
				if p.ID == tabID {
					p.Title = cdp.StripInternalFocusTitleTag(p.Title)
					info = p
					found = true
					break
				}
			}
		} else if !found {
			return cdp.TabInfo{}, cdp.ViewportChromeMetrics{}, err
		}
	}
	if !found {
		return cdp.TabInfo{}, cdp.ViewportChromeMetrics{}, errShellTabNotFound
	}
	info.Title = cdp.StripInternalFocusTitleTag(info.Title)

	metrics, _ := r.MeasureViewportMetrics(ctx, tabID, false)
	return info, metrics, nil
}

func isBlankLikeURL(raw string) bool {
	if cdp.IsAppLauncherBlankURL(raw) {
		return true
	}
	u := strings.ToLower(strings.TrimSpace(raw))
	switch u {
	case "", "about:blank", "chrome://newtab", "chrome://newtab/",
		"chrome://new-tab-page", "chrome://new-tab-page/", "chrome://welcome", "chrome://welcome/":
		return true
	default:
		return false
	}
}

func normalizeCompareURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// OpenOrAttach ensures a cloud Chrome tab exists for the calling host browser tab, returning its TabInfo.
func (r *tabRegistry) OpenOrAttach(ctx context.Context, wantTabID, wantURL string) (cdp.TabInfo, error) {
	return r.OpenOrAttachWithOptions(ctx, wantTabID, wantURL, "", "")
}

// OpenOrAttachWithLang ensures a cloud Chrome tab exists and aligns its Accept-Language / navigator.language before navigating.
func (r *tabRegistry) OpenOrAttachWithLang(ctx context.Context, wantTabID, wantURL, lang string) (cdp.TabInfo, error) {
	return r.OpenOrAttachWithOptions(ctx, wantTabID, wantURL, lang, "")
}

// OpenOrAttachWithOptions ensures a cloud Chrome tab exists and aligns language + color scheme before navigating.
func (r *tabRegistry) OpenOrAttachWithOptions(ctx context.Context, wantTabID, wantURL, lang, theme string) (cdp.TabInfo, error) {
	return r.OpenOrAttachWithFullOptions(ctx, wantTabID, wantURL, lang, theme, false)
}

// OpenOrAttachWithFullOptions ensures a cloud Chrome tab exists, aligns language + color scheme, and strictly
// applies the effective namespace newTabMediaPolicy media gate across all new/claimed/reloaded tabs.
func (r *tabRegistry) OpenOrAttachWithFullOptions(ctx context.Context, wantTabID, wantURL, lang, theme string, _ bool) (cdp.TabInfo, error) {
	if !r.available() {
		return cdp.TabInfo{}, errors.New("cdp tab controller unavailable")
	}
	if r.ensureAwake != nil {
		if err := r.ensureAwake(ctx); err != nil {
			return cdp.TabInfo{}, err
		}
	} else if r.mgr != nil {
		if err := r.mgr.EnsureAwake(ctx, "", ""); err != nil {
			return cdp.TabInfo{}, err
		}
	}

	wantTabID = strings.TrimSpace(wantTabID)
	wantURL = r.resolveExtensionOptionsWantURL(ctx, strings.TrimSpace(wantURL))
	cleanLang := sanitizeShellLang(lang)
	cleanTheme := auth.NormalizeTheme(theme)

	r.mu.Lock()
	wasEmpty := len(r.tabs) == 0
	if cleanTheme != "" {
		r.lastTheme = cleanTheme
	}
	r.mu.Unlock()
	if wasEmpty {
		// Wait for any in-flight final-tab close + placeholder spawn to settle before snapshotting ListTabs.
		r.sweepMu.Lock()
		r.sweepMu.Unlock()
		r.mu.Lock()
		wasEmpty = len(r.tabs) == 0
		r.mu.Unlock()
	}

	r.syncAppLinkInterceptor(ctx)

	pages, err := r.ctrl.ListTabs(ctx)
	if err != nil {
		return cdp.TabInfo{}, err
	}
	r.mu.Lock()
	for _, p := range pages {
		if p.ID != "" && cdp.IsAppLauncherBlankURL(p.URL) {
			if _, closing := r.recentlyClosed[p.ID]; !closing {
				r.appWindowTabIDs[p.ID] = struct{}{}
			}
		}
	}
	r.mu.Unlock()

	emulProvider, hasEmulController := r.ctrl.(cdp.EmulationProvider)
	if hasEmulController {
		if cleanLang != "" {
			_ = emulProvider.Emulation().SetLanguage(ctx, cleanLang)
		} else {
			_ = emulProvider.Emulation().ResumeIfConfigured(ctx)
		}
	}

	applyTabPrefs := func(tabID string) {
		if cleanLang != "" && !hasEmulController {
			_ = r.ctrl.ApplyTabLanguage(ctx, tabID, cleanLang)
		}
		if cleanTheme != "" {
			_ = r.ctrl.ApplyTabTheme(ctx, tabID, cleanTheme)
		}
	}

	var forceSweepPlaceholders bool
	finalizeOpened := func(info cdp.TabInfo) cdp.TabInfo {
		info.Title = cdp.StripInternalFocusTitleTag(info.Title)
		r.registerTab(info, pages, true)
		isAppImmersive := r.isImmersive() && r.effectiveImmersiveMethod() == store.ImmersiveMethodApp
		r.mu.Lock()
		toMute := r.silenceBackgroundTabsLocked(info.ID)
		hasForeignBlankPlaceholder := false
		if r.isImmersive() {
			now := time.Now()
			for _, p := range pages {
				if p.ID == info.ID || r.isPendingOpenPageLocked(p, now) {
					continue
				}
				if _, managed := r.tabs[p.ID]; managed {
					continue
				}
				if isAppImmersive && isBlankLikeURL(p.URL) && !cdp.IsAppLauncherBlankURL(p.URL) {
					hasForeignBlankPlaceholder = true
					break
				}
				if !isAppImmersive && cdp.IsAppLauncherBlankURL(p.URL) {
					hasForeignBlankPlaceholder = true
					break
				}
			}
		}
		shouldSweep := r.isImmersive() && (wasEmpty || forceSweepPlaceholders || hasForeignBlankPlaceholder)
		var candidates map[string]bool
		if shouldSweep {
			// Only the opening snapshot can tell us which tabs predate this
			// session. A later ListTabs may already contain a new popup.
			candidates = make(map[string]bool, len(pages))
			now := time.Now()
			for _, p := range pages {
				if p.ID == info.ID || r.isPendingOpenPageLocked(p, now) {
					continue
				}
				if _, managed := r.tabs[p.ID]; managed {
					continue
				}
				candidates[p.ID] = true
				if !isBlankLikeURL(p.URL) {
					r.recentlyClosed[p.ID] = now
				}
			}
		}
		r.mu.Unlock()
		if len(toMute) > 0 {
			r.muteTabsAsync(true, toMute...)
		}
		if shouldSweep {
			if isAppImmersive || hasForeignBlankPlaceholder || forceSweepPlaceholders {
				sweepCtx, sweepCancel := context.WithTimeout(ctx, 2500*time.Millisecond)
				closed := r.sweepOrphanTabs(sweepCtx, candidates)
				sweepCancel()
				if closed > 0 {
					_ = r.ctrl.ActivateTab(ctx, info.ID)
				}
			} else {
				r.sweepOrphanTabsAsync(candidates)
			}
		}
		if isAppImmersive {
			if fc, ok := r.ctrl.(cdp.WindowFocusController); ok {
				_ = fc.RaiseTabWindow(ctx, info.ID)
			}
		}
		if r.effectiveSingleTabMode() {
			if stg, ok := r.ctrl.(cdp.SingleTabGuardController); ok {
				stg.SetSingleTabPrimaryTarget(info.ID)
			}
		}
		r.reconcileImmersiveWindowState(ctx, info.ID)
		return info
	}

	singleMode := r.effectiveSingleTabMode()
	canUseAppCreator := false
	if r.isImmersive() && r.effectiveImmersiveMethod() == store.ImmersiveMethodApp {
		if ac, ok := r.ctrl.(cdp.AppWindowTabCreator); ok && ac.HasAppLauncher() {
			canUseAppCreator = true
		}
	}

	// 0. Strict Single-Tab Mode (Scheme A): always reuse the sole primary tab in-place instead of opening a 2nd tab.
	if singleMode && len(pages) > 0 {
		var primary *cdp.TabInfo
		r.mu.Lock()
		isReusableInSingleMode := func(p cdp.TabInfo) bool {
			if p.ID == "" {
				return false
			}
			if _, closing := r.recentlyClosed[p.ID]; closing {
				return false
			}
			if canUseAppCreator {
				_, isManaged := r.tabs[p.ID]
				_, isAppWin := r.appWindowTabIDs[p.ID]
				if !isManaged && !isAppWin && !cdp.IsAppLauncherBlankURL(p.URL) && isBlankLikeURL(p.URL) {
					return false
				}
			} else if cdp.IsAppLauncherBlankURL(p.URL) {
				return false
			}
			return true
		}
		findPageByID := func(id string) *cdp.TabInfo {
			if id == "" {
				return nil
			}
			for i := range pages {
				if pages[i].ID == id && isReusableInSingleMode(pages[i]) {
					cp := pages[i]
					return &cp
				}
			}
			return nil
		}
		r.mu.Unlock()

		if wantTabID != "" {
			primary = findPageByID(wantTabID)
		}
		if primary == nil {
			primary = findPageByID(r.preferredSingleTabPrimaryID())
		}
		if primary == nil {
			if stg, ok := r.ctrl.(cdp.SingleTabGuardController); ok {
				primary = findPageByID(stg.SingleTabPrimaryTarget())
			}
		}
		if primary == nil {
			r.mu.Lock()
			for i := len(pages) - 1; i >= 0; i-- {
				if isReusableInSingleMode(pages[i]) {
					cp := pages[i]
					primary = &cp
					break
				}
			}
			r.mu.Unlock()
		}
		if primary != nil {
			isAppBlank := cdp.IsAppLauncherBlankURL(primary.URL)
			r.mu.Lock()
			delete(r.knownUnassigned, primary.ID)
			if wantURL != "" {
				delete(r.pendingWakeURLs, normalizeCompareURL(wantURL))
			}
			r.mu.Unlock()
			r.markPendingOpen(primary.ID)
			r.syncTabMediaGateOnMount(ctx, primary.ID)
			r.cancelCloseTimerAndUnmute(primary.ID)
			applyTabPrefs(primary.ID)
			if isAppBlank {
				if wm, ok := r.ctrl.(cdp.WindowMaximizer); ok {
					_ = wm.EnsureWindowMaximized(ctx, primary.ID)
				}
			}
			if wantURL != "" && (!isAppBlank || !isBlankLikeURL(wantURL)) && normalizeCompareURL(wantURL) != normalizeCompareURL(primary.URL) {
				if err := r.ctrl.NavigateTab(ctx, primary.ID, wantURL); err != nil {
					r.clearPendingOpen(primary.ID)
					return cdp.TabInfo{}, err
				}
				primary.URL = wantURL
			} else {
				_ = r.ctrl.ActivateTab(ctx, primary.ID)
			}
			return finalizeOpened(*primary), nil
		}
	}

	// 1. Re-attach to an existing tab (F5 refresh, popup claim, or /launch handoff).
	if wantTabID != "" {
		for _, p := range pages {
			if p.ID == wantTabID {
				r.mu.Lock()
				mt, managed := r.tabs[wantTabID]
				activelyHeld := managed && mt != nil && len(mt.subs) > 0 && !mt.detachPending
				r.mu.Unlock()
				if activelyHeld && wantURL != "" && normalizeCompareURL(wantURL) != normalizeCompareURL(p.URL) {
					break
				}
				r.markPendingOpen(p.ID)
				r.syncTabMediaGateOnMount(ctx, p.ID)
				r.cancelCloseTimerAndUnmute(p.ID)
				applyTabPrefs(p.ID)
				if wantURL != "" && normalizeCompareURL(wantURL) != normalizeCompareURL(p.URL) {
					if err := r.ctrl.NavigateTab(ctx, p.ID, wantURL); err != nil {
						r.clearPendingOpen(p.ID)
						return cdp.TabInfo{}, err
					}
					p.URL = wantURL
				} else {
					_ = r.ctrl.ActivateTab(ctx, p.ID)
				}
				return finalizeOpened(p), nil
			}
		}
	}

	// 2. Claim an unmanaged pre-warmed tab matching wantURL (created by /api/v1/tickets wakeNow pre-navigation)
	// or reuse a single unmanaged blank placeholder tab so we never duplicate or accumulate empty tabs.
	r.mu.Lock()
	now := time.Now()
	r.pruneExpiredPendingLocked(now)
	var claimedMatch *cdp.TabInfo
	if wantURL != "" {
		normWant := normalizeCompareURL(wantURL)
		for i := len(pages) - 1; i >= 0; i-- {
			p := pages[i]
			if _, managed := r.tabs[p.ID]; managed {
				continue
			}
			if r.pendingOpen[p.ID].handoff {
				continue
			}
			if normalizeCompareURL(p.URL) == normWant || r.matchesPromotedWakeOriginLocked(p.ID, normWant, now) {
				cp := p
				claimedMatch = &cp
				break
			}
		}
		if claimedMatch != nil {
			r.markPendingOpenLocked(claimedMatch.ID, now)
			delete(r.pendingWakeURLs, normWant)
		}
	}
	useAppWindow := false
	var appCreator cdp.AppWindowTabCreator
	if r.isImmersive() && r.effectiveImmersiveMethod() == store.ImmersiveMethodApp {
		if ac, ok := r.ctrl.(cdp.AppWindowTabCreator); ok && ac.HasAppLauncher() {
			useAppWindow = true
			appCreator = ac
		}
	}
	var reusable *cdp.TabInfo
	reusedAppWindow := false
	if !useAppWindow {
		for _, p := range pages {
			if _, managed := r.tabs[p.ID]; managed {
				continue
			}
			if _, closing := r.recentlyClosed[p.ID]; closing {
				continue
			}
			if r.isPendingOpenPageLocked(p, now) {
				continue
			}
			if cdp.IsAppLauncherBlankURL(p.URL) {
				forceSweepPlaceholders = true
			}
		}
	}
	if !useAppWindow && claimedMatch == nil {
		// Strictly never reuse a 0px --app /blank window in crop/fullscreen/regular modes.
		var regularLive []cdp.TabInfo
		for _, p := range pages {
			if _, closing := r.recentlyClosed[p.ID]; closing {
				continue
			}
			if cdp.IsAppLauncherBlankURL(p.URL) {
				continue
			}
			regularLive = append(regularLive, p)
		}
		if len(regularLive) == 1 && isBlankLikeURL(regularLive[0].URL) {
			if _, managed := r.tabs[regularLive[0].ID]; !managed && !r.isPendingOpenPageLocked(regularLive[0], now) {
				cp := regularLive[0]
				reusable = &cp
				delete(r.knownUnassigned, reusable.ID)
				r.markPendingOpenLocked(reusable.ID, now)
				if wantURL != "" {
					delete(r.pendingWakeURLs, normalizeCompareURL(wantURL))
				}
			}
		}
	} else if useAppWindow && claimedMatch == nil {
		// Strictly never reuse regular Chrome about:blank / chrome://newtab/ windows in app mode,
		// but atomically claim an unassigned 0px --app /blank placeholder created by ensurePlaceholderTabLocked.
		for i := len(pages) - 1; i >= 0; i-- {
			p := pages[i]
			if _, managed := r.tabs[p.ID]; managed {
				continue
			}
			if !cdp.IsAppLauncherBlankURL(p.URL) {
				continue
			}
			if _, known := r.knownUnassigned[p.ID]; !known {
				continue
			}
			if _, pending := r.pendingOpen[p.ID]; pending {
				continue
			}
			if r.isPendingOpenPageLocked(p, now) {
				continue
			}
			cp := p
			reusable = &cp
			reusedAppWindow = true
			delete(r.knownUnassigned, reusable.ID)
			r.markPendingOpenLocked(reusable.ID, now)
			if wantURL != "" {
				delete(r.pendingWakeURLs, normalizeCompareURL(wantURL))
			}
			break
		}
		if reusable != nil {
			for _, p := range pages {
				if p.ID == reusable.ID {
					continue
				}
				if _, managed := r.tabs[p.ID]; !managed && isBlankLikeURL(p.URL) && !cdp.IsAppLauncherBlankURL(p.URL) {
					forceSweepPlaceholders = true
					break
				}
			}
		}
	}
	r.mu.Unlock()

	if claimedMatch != nil {
		applyTabPrefs(claimedMatch.ID)
		r.syncTabMediaGateOnMount(ctx, claimedMatch.ID)
		_ = r.ctrl.ActivateTab(ctx, claimedMatch.ID)
		return finalizeOpened(*claimedMatch), nil
	}

	if reusable != nil {
		applyTabPrefs(reusable.ID)
		r.syncTabMediaGateOnMount(ctx, reusable.ID)
		if reusedAppWindow {
			if wm, ok := r.ctrl.(cdp.WindowMaximizer); ok {
				_ = wm.EnsureWindowMaximized(ctx, reusable.ID)
			}
		}
		if wantURL != "" && (!reusedAppWindow || !isBlankLikeURL(wantURL)) {
			if err := r.ctrl.NavigateTab(ctx, reusable.ID, wantURL); err != nil {
				r.cleanupTabMediaGate(ctx, reusable.ID)
				r.clearPendingOpen(reusable.ID)
				if reusedAppWindow {
					r.mu.Lock()
					r.knownUnassigned[reusable.ID] = struct{}{}
					r.mu.Unlock()
				}
				return cdp.TabInfo{}, err
			}
			reusable.URL = wantURL
		} else {
			_ = r.ctrl.ActivateTab(ctx, reusable.ID)
		}
		return finalizeOpened(*reusable), nil
	}

	// 3. Create a brand new isolated tab in cloud Chrome.
	// In app-window mode, spawn a standalone 0px --app window via the authenticated in-container launcher
	// (gracefully falling back to a regular tab if the launcher fails), and immediately mark pendingOpen before navigation.
	var endSingleCreateTransition func()
	if singleMode {
		if stg, ok := r.ctrl.(cdp.SingleTabGuardController); ok {
			endSingleCreateTransition = stg.BeginManagedSingleTabTransition(5 * time.Second)
		}
	}
	finishSingleCreateTransition := func() {
		if endSingleCreateTransition != nil {
			endSingleCreateTransition()
			endSingleCreateTransition = nil
		}
	}
	defer finishSingleCreateTransition()

	var created cdp.TabInfo
	createdAsAppWindow := false
	if useAppWindow && appCreator != nil {
		appTab, appErr := appCreator.CreateAppWindowTab(ctx, cleanTheme)
		if appErr == nil && appTab.ID != "" {
			created = appTab
			createdAsAppWindow = true
			forceSweepPlaceholders = true
			r.mu.Lock()
			r.appWindowTabIDs[appTab.ID] = struct{}{}
			r.mu.Unlock()
		} else if appErr != nil {
			log.Printf("[ange-chrome] CreateAppWindowTab failed (fallback to regular tab): %v", appErr)
		}
	}
	if !createdAsAppWindow {
		var createErr error
		created, createErr = r.ctrl.CreateTab(ctx, "about:blank")
		if createErr != nil {
			return cdp.TabInfo{}, createErr
		}
		if useAppWindow {
			forceSweepPlaceholders = true
		}
	}
	if created.ID != "" {
		if singleMode {
			if stg, ok := r.ctrl.(cdp.SingleTabGuardController); ok {
				stg.AllowTemporarySingleTabTarget(created.ID, 5*time.Second)
				stg.SetSingleTabPrimaryTarget(created.ID)
			}
		}
		r.markPendingOpen(created.ID)
		if wantURL != "" {
			r.ClearPendingWakeURL(wantURL)
		}
		applyTabPrefs(created.ID)
		r.syncTabMediaGateOnMount(ctx, created.ID)
		if createdAsAppWindow {
			if wm, ok := r.ctrl.(cdp.WindowMaximizer); ok {
				_ = wm.EnsureWindowMaximized(ctx, created.ID)
			}
		}
		if wantURL != "" && !isBlankLikeURL(wantURL) {
			if navErr := r.ctrl.NavigateTab(ctx, created.ID, wantURL); navErr != nil {
				r.cleanupTabMediaGate(ctx, created.ID)
				r.clearPendingOpen(created.ID)
				r.closeTabEnsuringPlaceholder(ctx, created.ID)
				return cdp.TabInfo{}, navErr
			}
			created.URL = wantURL
		}
	}
	if created.URL == "" && wantURL != "" {
		created.URL = wantURL
	}
	return finalizeOpened(created), nil
}

func (r *tabRegistry) effectivePendingOpenTTL() time.Duration {
	if r != nil && r.pendingOpenTTL > 0 {
		return r.pendingOpenTTL
	}
	return defaultPendingOpenTTL
}

func (r *tabRegistry) markPendingOpenLocked(tabID string, now time.Time) {
	tabID = strings.TrimSpace(tabID)
	if tabID == "" {
		return
	}
	if r.pendingOpen == nil {
		r.pendingOpen = make(map[string]pendingOpenEntry)
	}
	prev := r.pendingOpen[tabID]
	prev.expiresAt = now.Add(r.effectivePendingOpenTTL())
	r.pendingOpen[tabID] = prev
}

// reserveHandoff protects a kept probe target from popup detection and orphan
// sweeps until the shell registers it or its ticket expires.
func (r *tabRegistry) reserveHandoff(tabID string, expiresAt time.Time) {
	if tabID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.pendingOpen[tabID]
	entry.handoff = true
	entry.expiresAt = expiresAt
	r.pendingOpen[tabID] = entry
}

func (r *tabRegistry) markPendingOpen(tabID string) {
	tabID = strings.TrimSpace(tabID)
	if tabID == "" {
		return
	}
	r.mu.Lock()
	r.markPendingOpenLocked(tabID, time.Now())
	r.mu.Unlock()
}

func (r *tabRegistry) clearPendingOpen(tabID string) {
	tabID = strings.TrimSpace(tabID)
	if tabID == "" {
		return
	}
	r.mu.Lock()
	delete(r.pendingOpen, tabID)
	r.mu.Unlock()
}

// MarkPendingWakeURL records a target URL about to be opened/pre-navigated during workspace wake
// so reconcilePages never misidentifies the pre-warmed tab as a user popup before shell claim.
func (r *tabRegistry) MarkPendingWakeURL(rawURL string, ttl time.Duration) {
	if r == nil {
		return
	}
	norm := normalizeCompareURL(rawURL)
	if norm == "" || isBlankLikeURL(norm) {
		return
	}
	if ttl <= 0 {
		ttl = r.effectivePendingOpenTTL()
	}
	r.mu.Lock()
	if r.pendingWakeURLs == nil {
		r.pendingWakeURLs = make(map[string]time.Time)
	}
	r.pendingWakeURLs[norm] = time.Now().Add(ttl)
	r.mu.Unlock()
}

// ClearPendingWakeURL removes a pre-registered wake URL reservation (e.g. on wake failure or immediate claim).
func (r *tabRegistry) ClearPendingWakeURL(rawURL string) {
	if r == nil {
		return
	}
	norm := normalizeCompareURL(rawURL)
	if norm == "" {
		return
	}
	r.mu.Lock()
	delete(r.pendingWakeURLs, norm)
	r.mu.Unlock()
}

func (r *tabRegistry) pruneExpiredPendingLocked(now time.Time) {
	for id, entry := range r.pendingOpen {
		if !now.Before(entry.expiresAt) {
			delete(r.pendingOpen, id)
		}
	}
	for u, exp := range r.pendingWakeURLs {
		if !now.Before(exp) {
			delete(r.pendingWakeURLs, u)
		}
	}
}

func (r *tabRegistry) reconcilePendingOpensLocked(byID map[string]cdp.TabInfo, now time.Time) {
	for id, entry := range r.pendingOpen {
		if !now.Before(entry.expiresAt) {
			delete(r.pendingOpen, id)
			continue
		}
		if _, exists := byID[id]; exists {
			if !entry.seenInPoll {
				entry.seenInPoll = true
				r.pendingOpen[id] = entry
			}
		} else if entry.seenInPoll {
			delete(r.pendingOpen, id)
		}
	}
	for u, exp := range r.pendingWakeURLs {
		if !now.Before(exp) {
			delete(r.pendingWakeURLs, u)
		}
	}
}

func (r *tabRegistry) matchesPromotedWakeOriginLocked(tabID, normWant string, now time.Time) bool {
	if tabID == "" || normWant == "" {
		return false
	}
	entry, ok := r.pendingOpen[tabID]
	return ok && now.Before(entry.expiresAt) && entry.originWakeURL != "" && entry.originWakeURL == normWant
}

func (r *tabRegistry) isPendingOpenPageLocked(p cdp.TabInfo, now time.Time) bool {
	if p.ID != "" {
		if entry, ok := r.pendingOpen[p.ID]; ok {
			if now.Before(entry.expiresAt) {
				return true
			}
			delete(r.pendingOpen, p.ID)
		}
	}
	norm := normalizeCompareURL(p.URL)
	if norm != "" && !isBlankLikeURL(norm) {
		if exp, ok := r.pendingWakeURLs[norm]; ok {
			if now.Before(exp) {
				delete(r.pendingWakeURLs, norm)
				if p.ID != "" {
					if r.pendingOpen == nil {
						r.pendingOpen = make(map[string]pendingOpenEntry)
					}
					pinExp := now.Add(r.effectivePendingOpenTTL())
					if exp.After(pinExp) {
						pinExp = exp
					}
					r.pendingOpen[p.ID] = pendingOpenEntry{
						expiresAt:     pinExp,
						seenInPoll:    true,
						originWakeURL: norm,
					}
				}
				return true
			}
			delete(r.pendingWakeURLs, norm)
		}
	}
	return false
}

func (r *tabRegistry) registerTab(info cdp.TabInfo, snapshot []cdp.TabInfo, setActive bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Only mark pre-existing blank placeholder tabs in knownUnassigned; never whitelist non-blank web pages.
	for _, p := range snapshot {
		if p.ID == info.ID {
			continue
		}
		if !isBlankLikeURL(p.URL) {
			delete(r.knownUnassigned, p.ID)
			continue
		}
		if _, managed := r.tabs[p.ID]; !managed {
			r.knownUnassigned[p.ID] = struct{}{}
		}
	}
	delete(r.knownUnassigned, info.ID)
	delete(r.recentlyClosed, info.ID)
	delete(r.pendingOpen, info.ID)
	if norm := normalizeCompareURL(info.URL); norm != "" && !isBlankLikeURL(norm) {
		delete(r.pendingWakeURLs, norm)
	}

	mt, ok := r.tabs[info.ID]
	if !ok {
		mt = &managedTab{
			id:        info.ID,
			subs:      make(map[chan tabSSEEvent]struct{}),
			createdAt: time.Now(),
		}
		r.tabs[info.ID] = mt
	}
	mt.detachPending = false
	r.stopCloseTimerLocked(mt)
	r.cancelAncestorTimersLocked(info.ID)
	if info.URL != "" {
		mt.lastURL = info.URL
	}
	if cleanTitle := cdp.StripInternalFocusTitleTag(info.Title); cleanTitle != "" {
		mt.lastTitle = cleanTitle
	}
	if info.FaviconURL != "" {
		mt.lastFavicon = info.FaviconURL
	}
	if setActive {
		r.activeTabID = info.ID
	}
}

func (r *tabRegistry) silenceBackgroundTabsLocked(activeTabID string) []string {
	if !r.isImmersive() || activeTabID == "" {
		return nil
	}
	var toMute []string
	for id, mt := range r.tabs {
		if id == activeTabID || mt == nil || mt.detachMuted {
			continue
		}
		mt.detachMuted = true
		toMute = append(toMute, id)
	}
	return toMute
}

// candidates is an immutable snapshot. A nil snapshot requests a full
// cleanup after the last managed tab has gone, an empty one matches nothing.
func (r *tabRegistry) sweepOrphanTabsAsync(candidates map[string]bool) {
	if !r.isImmersive() || (r.mgr != nil && r.mgr.State() != lifecycle.StateReady) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.sweepOrphanTabs(ctx, candidates)
	}()
}

// ensurePlaceholderTabLocked creates a keep-alive placeholder tab when closing the final Chrome tab.
// Callers MUST hold r.sweepMu and MUST NOT hold r.mu.
// In immersive app-window mode with a healthy launcher, it spawns a maximized 0px --app /blank window
// and records it in r.knownUnassigned for atomic reuse on the next tab open; otherwise it falls back to about:blank.
func (r *tabRegistry) ensurePlaceholderTabLocked(ctx context.Context, theme string) (cdp.TabInfo, error) {
	return r.ensurePlaceholderTabForMethodLocked(ctx, theme, r.effectiveImmersiveMethod())
}

func (r *tabRegistry) ensurePlaceholderTabForMethodLocked(ctx context.Context, theme, method string) (cdp.TabInfo, error) {
	if strings.TrimSpace(method) == "" {
		method = r.effectiveImmersiveMethod()
	}
	effTheme := strings.TrimSpace(theme)
	if effTheme != "" {
		effTheme = auth.NormalizeTheme(effTheme)
	} else {
		r.mu.Lock()
		effTheme = r.lastTheme
		r.mu.Unlock()
		if effTheme == "" {
			effTheme = "dark"
		}
	}

	var endTransition func()
	stg, hasSTG := r.ctrl.(cdp.SingleTabGuardController)
	if hasSTG {
		endTransition = stg.BeginManagedSingleTabTransition(5 * time.Second)
		defer endTransition()
	}

	if r.isImmersive() && store.NormalizeImmersiveMethod(method) == store.ImmersiveMethodApp {
		if ac, ok := r.ctrl.(cdp.AppWindowTabCreator); ok && ac.HasAppLauncher() {
			appTab, appErr := ac.CreateAppWindowTab(ctx, effTheme)
			if appErr == nil && appTab.ID != "" {
				if hasSTG {
					stg.AllowTemporarySingleTabTarget(appTab.ID, 5*time.Second)
					stg.SetSingleTabPrimaryTarget(appTab.ID)
				}
				if wm, hasWM := r.ctrl.(cdp.WindowMaximizer); hasWM {
					_ = wm.EnsureWindowMaximized(ctx, appTab.ID)
				}
				r.mu.Lock()
				delete(r.recentlyClosed, appTab.ID)
				r.knownUnassigned[appTab.ID] = struct{}{}
				r.appWindowTabIDs[appTab.ID] = struct{}{}
				r.mu.Unlock()
				return appTab, nil
			}
			if appErr != nil {
				log.Printf("[ange-chrome] CreateAppWindowTab failed (fallback to regular tab): %v", appErr)
			}
		}
	}

	blank, createErr := r.ctrl.CreateTab(ctx, "about:blank")
	if createErr == nil && blank.ID != "" {
		if hasSTG {
			stg.AllowTemporarySingleTabTarget(blank.ID, 5*time.Second)
			stg.SetSingleTabPrimaryTarget(blank.ID)
		}
		r.mu.Lock()
		delete(r.recentlyClosed, blank.ID)
		r.knownUnassigned[blank.ID] = struct{}{}
		r.mu.Unlock()
	}
	return blank, createErr
}

func (r *tabRegistry) sweepOrphanTabs(ctx context.Context, candidates map[string]bool) int {
	return r.sweepOrphanTabsForMethod(ctx, candidates, "")
}

func (r *tabRegistry) sweepOrphanTabsForMethod(ctx context.Context, candidates map[string]bool, method string) int {
	if !r.isImmersive() {
		return 0
	}
	if r.mgr != nil && r.mgr.State() != lifecycle.StateReady {
		return 0
	}
	r.sweepMu.Lock()
	defer r.sweepMu.Unlock()

	if !r.isImmersive() || (r.mgr != nil && r.mgr.State() != lifecycle.StateReady) {
		return 0
	}
	if strings.TrimSpace(method) == "" {
		method = r.effectiveImmersiveMethod()
	}
	pages, err := r.ctrl.ListTabs(ctx)
	if err != nil || len(pages) == 0 {
		return 0
	}

	isAppMethod := store.NormalizeImmersiveMethod(method) == store.ImmersiveMethodApp
	canAppPlaceholder := false
	if isAppMethod {
		if ac, ok := r.ctrl.(cdp.AppWindowTabCreator); ok && ac.HasAppLauncher() {
			canAppPlaceholder = true
		}
	}
	r.mu.Lock()
	now := time.Now()
	for id, ts := range r.recentlyClosed {
		if now.Sub(ts) > 30*time.Second {
			delete(r.recentlyClosed, id)
		}
	}
	for _, p := range pages {
		if p.ID != "" && cdp.IsAppLauncherBlankURL(p.URL) {
			if _, closing := r.recentlyClosed[p.ID]; !closing {
				r.appWindowTabIDs[p.ID] = struct{}{}
			}
		}
	}
	hasManagedTabs := len(r.tabs) > 0
	var orphans []string
	var nonBlankOrphans []string
	orphanSet := make(map[string]bool)
	for _, p := range pages {
		if candidates != nil && !candidates[p.ID] {
			continue
		}
		if _, managed := r.tabs[p.ID]; managed {
			continue
		}
		if r.isPendingOpenPageLocked(p, now) {
			continue
		}
		if isBlankLikeURL(p.URL) {
			// In app-window mode: sweep regular about:blank placeholders when managed tabs exist or a 0px --app placeholder can replace it.
			// In non-app modes (crop / fullscreen / kiosk): sweep leftover 0px --app /blank placeholders so they never pollute single-window metrics.
			if isAppMethod && (hasManagedTabs || canAppPlaceholder) && !cdp.IsAppLauncherBlankURL(p.URL) {
				delete(r.knownUnassigned, p.ID)
				r.recentlyClosed[p.ID] = now
				orphans = append(orphans, p.ID)
				orphanSet[p.ID] = true
				continue
			}
			if !isAppMethod && cdp.IsAppLauncherBlankURL(p.URL) {
				delete(r.knownUnassigned, p.ID)
				r.recentlyClosed[p.ID] = now
				orphans = append(orphans, p.ID)
				orphanSet[p.ID] = true
				continue
			}
			if _, closing := r.recentlyClosed[p.ID]; !closing {
				r.knownUnassigned[p.ID] = struct{}{}
			}
			continue
		}
		delete(r.knownUnassigned, p.ID)
		r.recentlyClosed[p.ID] = now
		orphans = append(orphans, p.ID)
		orphanSet[p.ID] = true
		nonBlankOrphans = append(nonBlankOrphans, p.ID)
	}
	surviving := 0
	for _, p := range pages {
		if p.ID == "" || orphanSet[p.ID] {
			continue
		}
		if _, closing := r.recentlyClosed[p.ID]; closing {
			continue
		}
		surviving++
	}
	r.mu.Unlock()

	if len(orphans) == 0 {
		return 0
	}

	if len(nonBlankOrphans) > 0 {
		if mc, ok := r.ctrl.(cdp.TabMediaController); ok {
			var wg sync.WaitGroup
			for _, oid := range nonBlankOrphans {
				wg.Add(1)
				go func(target string) {
					defer wg.Done()
					mCtx, mCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
					_ = mc.SetTabMediaMuted(mCtx, target, true)
					mCancel()
				}(oid)
			}
			wg.Wait()
		}
	}

	if surviving == 0 {
		ph, createErr := r.ensurePlaceholderTabForMethodLocked(ctx, "", method)
		if createErr != nil || ph.ID == "" {
			return 0
		}
		if isAppMethod && !hasManagedTabs && len(nonBlankOrphans) == 0 && !cdp.IsAppLauncherBlankURL(ph.URL) {
			// Launcher degraded while only regular blank tabs existed: close just the newly created extra blank.
			r.mu.Lock()
			delete(r.knownUnassigned, ph.ID)
			delete(r.appWindowTabIDs, ph.ID)
			r.recentlyClosed[ph.ID] = time.Now()
			for _, oid := range orphans {
				r.knownUnassigned[oid] = struct{}{}
				delete(r.recentlyClosed, oid)
			}
			r.mu.Unlock()
			_ = r.ctrl.CloseTab(ctx, ph.ID)
			return 0
		}
	}

	closedCount := 0
	for _, oid := range orphans {
		r.mu.Lock()
		_, nowManaged := r.tabs[oid]
		if pending, ok := r.pendingOpen[oid]; ok && time.Now().Before(pending.expiresAt) {
			delete(r.recentlyClosed, oid)
			r.mu.Unlock()
			continue
		}
		if !nowManaged {
			r.recentlyClosed[oid] = time.Now()
			delete(r.knownUnassigned, oid)
		}
		r.mu.Unlock()
		if !nowManaged {
			if r.closeTabEnsuringPlaceholderForMethodLocked(ctx, oid, method) {
				closedCount++
			}
		}
	}
	return closedCount
}

// closeTabEnsuringPlaceholder serializes CDP ListTabs + placeholder creation + CloseTab
// under r.sweepMu so concurrent tab closures can never drop Chrome to 0 tabs.
// Callers must NOT hold r.mu or r.sweepMu.
func (r *tabRegistry) closeTabEnsuringPlaceholder(ctx context.Context, tabID string) {
	tabID = strings.TrimSpace(tabID)
	if tabID == "" || !r.available() {
		return
	}
	if r.mgr != nil && r.mgr.State() != lifecycle.StateReady {
		return
	}
	r.sweepMu.Lock()
	defer r.sweepMu.Unlock()
	_ = r.closeTabEnsuringPlaceholderLocked(ctx, tabID)
}

// closeTabEnsuringPlaceholderLocked must be called with r.sweepMu held (and r.mu NOT held).
func (r *tabRegistry) closeTabEnsuringPlaceholderLocked(ctx context.Context, tabID string) bool {
	return r.closeTabEnsuringPlaceholderForMethodLocked(ctx, tabID, "")
}

// closeTabEnsuringPlaceholderForMethodLocked must be called with r.sweepMu held (and r.mu NOT held).
func (r *tabRegistry) closeTabEnsuringPlaceholderForMethodLocked(ctx context.Context, tabID, method string) bool {
	if tabID == "" || !r.available() {
		return false
	}
	if r.mgr != nil && r.mgr.State() != lifecycle.StateReady {
		return false
	}
	if strings.TrimSpace(method) == "" {
		method = r.effectiveImmersiveMethod()
	}
	// Chrome may close the parent independently while a popup is being
	// dismissed. Recheck a lone surviving peer before relying on it.
	var surviving int
	for attempt := 0; attempt < 2; attempt++ {
		pages, err := r.ctrl.ListTabs(ctx)
		if err != nil {
			surviving = 0
			break
		}
		now := time.Now()
		r.mu.Lock()
		for id, ts := range r.recentlyClosed {
			if now.Sub(ts) > 30*time.Second {
				delete(r.recentlyClosed, id)
			}
		}
		found := false
		surviving = 0
		for _, p := range pages {
			if p.ID == tabID {
				found = true
				continue
			}
			// Asynchronous Chrome teardown can leave closing tabs in /json/list.
			if _, closing := r.recentlyClosed[p.ID]; !closing && p.ID != "" {
				surviving++
			}
		}
		if !found {
			delete(r.appWindowTabIDs, tabID)
			r.mu.Unlock()
			return false
		}
		r.mu.Unlock()
		if surviving != 1 {
			break
		}
	}
	var endCloseTransition func()
	if surviving == 0 {
		if stg, ok := r.ctrl.(cdp.SingleTabGuardController); ok {
			endCloseTransition = stg.BeginManagedSingleTabTransition(5 * time.Second)
		}
		if ph, err := r.ensurePlaceholderTabForMethodLocked(ctx, "", method); err != nil || ph.ID == "" {
			if endCloseTransition != nil {
				endCloseTransition()
			}
			// Even if listing failed, never close the possible last tab without a replacement.
			navErr := r.ctrl.NavigateTab(ctx, tabID, "about:blank")
			r.mu.Lock()
			delete(r.recentlyClosed, tabID)
			if navErr == nil {
				r.knownUnassigned[tabID] = struct{}{}
			}
			r.mu.Unlock()
			return false
		}
	}
	if endCloseTransition != nil {
		defer endCloseTransition()
	}
	r.cleanupTabMediaGate(ctx, tabID)
	r.clearPendingOpen(tabID)
	r.mu.Lock()
	r.recentlyClosed[tabID] = time.Now()
	delete(r.knownUnassigned, tabID)
	delete(r.appWindowTabIDs, tabID)
	r.mu.Unlock()
	_ = r.ctrl.CloseTab(ctx, tabID)
	return true
}

func (r *tabRegistry) GetTabMeta(tabID string) (pageURL, faviconURL string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	mt, exists := r.tabs[tabID]
	if !exists {
		return "", "", false
	}
	return mt.lastURL, mt.lastFavicon, true
}

func (r *tabRegistry) muteTabsAsync(muted bool, tabIDs ...string) {
	if !r.available() || len(tabIDs) == 0 {
		return
	}
	mc, ok := r.ctrl.(cdp.TabMediaController)
	if !ok {
		return
	}
	seen := make(map[string]struct{}, len(tabIDs))
	uniq := make([]string, 0, len(tabIDs))
	for _, raw := range tabIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniq = append(uniq, id)
	}
	for _, id := range uniq {
		go func(target string) {
			mCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			_ = mc.SetTabMediaMuted(mCtx, target, muted)
			cancel()
		}(id)
	}
}

func (r *tabRegistry) stopCloseTimerLocked(mt *managedTab) {
	if mt == nil {
		return
	}
	if mt.closeTimer != nil {
		mt.closeTimer.Stop()
		mt.closeTimer = nil
	}
	mt.closeDeadline = time.Time{}
}

func (r *tabRegistry) cancelAncestorTimersLocked(tabID string) {
	visited := make(map[string]bool, 4)
	curID := tabID
	for curID != "" && !visited[curID] {
		visited[curID] = true
		mt, ok := r.tabs[curID]
		if !ok || mt.parentID == "" {
			break
		}
		if parent, pok := r.tabs[mt.parentID]; pok {
			parent.detachPending = false
			r.stopCloseTimerLocked(parent)
		}
		curID = mt.parentID
	}
}

func (r *tabRegistry) cancelCloseTimer(tabID string) {
	r.mu.Lock()
	if mt, ok := r.tabs[tabID]; ok {
		mt.detachPending = false
		r.stopCloseTimerLocked(mt)
		r.cancelAncestorTimersLocked(tabID)
	}
	r.mu.Unlock()
}

func (r *tabRegistry) cancelCloseTimerAndUnmute(tabID string) {
	shouldUnmute := false
	r.mu.Lock()
	if mt, ok := r.tabs[tabID]; ok {
		mt.detachPending = false
		r.stopCloseTimerLocked(mt)
		mt.adoptedHandoffUntil = time.Time{}
		r.cancelAncestorTimersLocked(tabID)
		if mt.detachMuted {
			mt.detachMuted = false
			shouldUnmute = true
		}
	}
	r.mu.Unlock()
	if shouldUnmute {
		r.muteTabsAsync(false, tabID)
	}
}

func (r *tabRegistry) linkParentChildLocked(parentID, childID string) {
	if parentID == "" || childID == "" || parentID == childID {
		return
	}
	parent, pok := r.tabs[parentID]
	child, cok := r.tabs[childID]
	if !pok || !cok {
		return
	}
	visited := make(map[string]bool, 4)
	for cur := parentID; cur != "" && !visited[cur]; {
		if cur == childID {
			return
		}
		visited[cur] = true
		p, ok := r.tabs[cur]
		if !ok {
			break
		}
		cur = p.parentID
	}
	if child.parentID != "" && child.parentID != parentID {
		if oldP, ok := r.tabs[child.parentID]; ok && oldP.childIDs != nil {
			delete(oldP.childIDs, childID)
		}
	}
	child.parentID = parentID
	if parent.childIDs == nil {
		parent.childIDs = make(map[string]struct{})
	}
	parent.childIDs[childID] = struct{}{}
}

func (r *tabRegistry) unlinkTabFromGroupLocked(tabID string) {
	mt, ok := r.tabs[tabID]
	if !ok {
		return
	}
	parentID := mt.parentID
	if parentID != "" {
		if parent, pok := r.tabs[parentID]; pok && parent.childIDs != nil {
			delete(parent.childIDs, tabID)
		}
	}
	for cid := range mt.childIDs {
		c, cok := r.tabs[cid]
		if !cok {
			continue
		}
		c.parentID = parentID
		if parentID != "" {
			if parent, pok := r.tabs[parentID]; pok {
				if parent.childIDs == nil {
					parent.childIDs = make(map[string]struct{})
				}
				parent.childIDs[cid] = struct{}{}
			}
		}
	}
	mt.parentID = ""
	mt.childIDs = nil
}

func (r *tabRegistry) isNodeActivelyHeldLocked(mt *managedTab, now time.Time) bool {
	if mt == nil || mt.detachPending {
		return false
	}
	return len(mt.subs) > 0 || (!mt.adoptedHandoffUntil.IsZero() && now.Before(mt.adoptedHandoffUntil))
}

func (r *tabRegistry) hasActiveDescendantLocked(tabID string, visited map[string]bool) bool {
	if visited == nil {
		visited = make(map[string]bool, 4)
	}
	if visited[tabID] {
		return false
	}
	visited[tabID] = true
	mt, ok := r.tabs[tabID]
	if !ok || len(mt.childIDs) == 0 {
		return false
	}
	now := time.Now()
	for cid := range mt.childIDs {
		child, cok := r.tabs[cid]
		if !cok {
			continue
		}
		if r.isNodeActivelyHeldLocked(child, now) {
			return true
		}
		if r.hasActiveDescendantLocked(cid, visited) {
			return true
		}
	}
	return false
}

func (r *tabRegistry) collectGroupTabIDsLocked(tabID string) []string {
	mt, ok := r.tabs[tabID]
	if !ok {
		return nil
	}
	rootID := tabID
	seenUp := make(map[string]bool, 4)
	for mt != nil && mt.parentID != "" && !seenUp[mt.id] {
		seenUp[mt.id] = true
		p, pok := r.tabs[mt.parentID]
		if !pok {
			break
		}
		rootID = p.id
		mt = p
	}
	var out []string
	visited := make(map[string]bool, 4)
	var dfs func(id string)
	dfs = func(id string) {
		if id == "" || visited[id] {
			return
		}
		node, exists := r.tabs[id]
		if !exists {
			return
		}
		visited[id] = true
		out = append(out, id)
		for cid := range node.childIDs {
			dfs(cid)
		}
	}
	dfs(rootID)
	return out
}

func (r *tabRegistry) groupHasAnyActiveSubLocked(groupIDs []string) bool {
	now := time.Now()
	for _, gid := range groupIDs {
		if mt, ok := r.tabs[gid]; ok {
			if r.isNodeActivelyHeldLocked(mt, now) {
				return true
			}
		}
	}
	return false
}

// AdoptPopup silently binds popupTabID as an adopted child of hostTabID within the same host browser tab,
// cancelling the popup's 25s auto-close timer, protecting hostTabID from premature close while popupTabID is active,
// and activating popupTabID in cloud Chrome.
func (r *tabRegistry) AdoptPopup(ctx context.Context, hostTabID, popupTabID string) (cdp.TabInfo, error) {
	if !r.available() {
		return cdp.TabInfo{}, errors.New("cdp tab controller unavailable")
	}
	hostTabID = strings.TrimSpace(hostTabID)
	popupTabID = strings.TrimSpace(popupTabID)
	if hostTabID == "" || popupTabID == "" || hostTabID == popupTabID {
		return cdp.TabInfo{}, errShellTabNotFound
	}

	var livePopup *cdp.TabInfo
	if pages, err := r.ctrl.ListTabs(ctx); err == nil {
		for _, p := range pages {
			if p.ID == popupTabID {
				cp := p
				livePopup = &cp
				break
			}
		}
	}

	r.mu.Lock()
	popupMT, hasPopup := r.tabs[popupTabID]
	if !hasPopup && livePopup == nil {
		r.mu.Unlock()
		return cdp.TabInfo{}, errShellTabNotFound
	}
	hostMT, hasHost := r.tabs[hostTabID]
	if !hasHost {
		hostMT = &managedTab{
			id:        hostTabID,
			subs:      make(map[chan tabSSEEvent]struct{}),
			createdAt: time.Now(),
		}
		r.tabs[hostTabID] = hostMT
	}
	if !hasPopup {
		popupMT = &managedTab{
			id:        popupTabID,
			subs:      make(map[chan tabSSEEvent]struct{}),
			createdAt: time.Now(),
		}
		r.tabs[popupTabID] = popupMT
	}
	delete(r.knownUnassigned, popupTabID)
	delete(r.recentlyClosed, popupTabID)
	delete(r.pendingOpen, popupTabID)
	delete(r.pendingOpen, hostTabID)

	popupMT.detachPending = false
	hostMT.detachPending = false
	r.stopCloseTimerLocked(popupMT)
	r.stopCloseTimerLocked(hostMT)
	r.cancelAncestorTimersLocked(hostTabID)
	r.linkParentChildLocked(hostTabID, popupTabID)

	handoff := r.closeGrace
	if handoff <= 0 || handoff > 3*time.Second {
		handoff = 3 * time.Second
	}
	popupMT.adoptedHandoffUntil = time.Now().Add(handoff)

	wasMuted := popupMT.detachMuted
	popupMT.detachMuted = false

	var toMute []string
	visitedAnc := make(map[string]bool, 4)
	for curID := hostTabID; curID != "" && curID != popupTabID && !visitedAnc[curID]; {
		visitedAnc[curID] = true
		anc, ok := r.tabs[curID]
		if !ok {
			break
		}
		if !anc.detachMuted {
			anc.detachMuted = true
			toMute = append(toMute, curID)
		}
		curID = anc.parentID
	}
	toMute = append(toMute, r.silenceBackgroundTabsLocked(popupTabID)...)

	if livePopup != nil {
		if livePopup.URL != "" {
			popupMT.lastURL = livePopup.URL
		}
		if cleanTitle := cdp.StripInternalFocusTitleTag(livePopup.Title); cleanTitle != "" {
			popupMT.lastTitle = cleanTitle
		}
		if livePopup.FaviconURL != "" {
			popupMT.lastFavicon = livePopup.FaviconURL
		}
	}
	r.activeTabID = popupTabID
	info := cdp.TabInfo{
		ID:         popupTabID,
		URL:        popupMT.lastURL,
		Title:      cdp.StripInternalFocusTitleTag(popupMT.lastTitle),
		FaviconURL: popupMT.lastFavicon,
	}
	r.mu.Unlock()

	if len(toMute) > 0 {
		r.muteTabsAsync(true, toMute...)
	}
	if wasMuted {
		r.muteTabsAsync(false, popupTabID)
	}
	r.syncTabMediaGateOnMount(ctx, popupTabID)
	if r.isImmersive() {
		if fc, ok := r.ctrl.(cdp.WindowFocusController); ok {
			_ = fc.RaiseTabWindow(ctx, popupTabID)
		}
	}
	if err := r.ctrl.ActivateTab(ctx, popupTabID); err != nil {
		return cdp.TabInfo{}, err
	}
	r.reconcileImmersiveWindowState(ctx, popupTabID)
	return info, nil
}

// SwitchBackFromPopup immediately silences and closes closeChildID (if non-empty) and switches active
// cloud focus back to targetParentID.
func (r *tabRegistry) SwitchBackFromPopup(ctx context.Context, targetParentID, closeChildID string) (cdp.TabInfo, error) {
	if !r.available() {
		return cdp.TabInfo{}, errors.New("cdp tab controller unavailable")
	}
	targetParentID = strings.TrimSpace(targetParentID)
	closeChildID = strings.TrimSpace(closeChildID)
	if targetParentID == "" {
		return cdp.TabInfo{}, errShellTabNotFound
	}

	if closeChildID != "" && closeChildID != targetParentID {
		var closedChildURL string
		r.mu.Lock()
		if childMT, ok := r.tabs[closeChildID]; ok {
			closedChildURL = childMT.lastURL
			r.stopCloseTimerLocked(childMT)
			r.unlinkTabFromGroupLocked(closeChildID)
			delete(r.tabs, closeChildID)
		}
		delete(r.tabMetrics, closeChildID)
		delete(r.pendingOpen, closeChildID)
		r.recentlyClosed[closeChildID] = time.Now()
		if r.activeTabID == closeChildID {
			r.activeTabID = targetParentID
		}
		r.mu.Unlock()
		if extID, ok := extractExtensionIDForTemplateSnapshot(closedChildURL); ok {
			r.triggerExtensionTemplateSnapshotAsync(extID)
		}

		if r.mgr == nil || r.mgr.State() == lifecycle.StateReady {
			if mc, ok := r.ctrl.(cdp.TabMediaController); ok {
				mCtx, mCancel := context.WithTimeout(ctx, 400*time.Millisecond)
				_ = mc.SetTabMediaMuted(mCtx, closeChildID, true)
				mCancel()
			}
			cCtx, cCancel := context.WithTimeout(ctx, 3*time.Second)
			r.closeTabEnsuringPlaceholder(cCtx, closeChildID)
			cCancel()
		}
	}

	r.cancelCloseTimerAndUnmute(targetParentID)
	return r.Activate(ctx, targetParentID)
}

func (r *tabRegistry) Activate(ctx context.Context, tabID string) (cdp.TabInfo, error) {
	if !r.available() {
		return cdp.TabInfo{}, errors.New("cdp tab controller unavailable")
	}
	tabID = strings.TrimSpace(tabID)
	r.cancelCloseTimerAndUnmute(tabID)

	now := time.Now()
	r.mu.Lock()
	prevActiveTabID := r.activeTabID
	var toCloseNow []string
	var closedExtIDs []string
	for otherID, other := range r.tabs {
		if otherID == tabID || other == nil || !other.detachPending {
			continue
		}
		if r.isNodeActivelyHeldLocked(other, now) || r.hasActiveDescendantLocked(otherID, nil) {
			continue
		}
		toCloseNow = append(toCloseNow, otherID)
	}
	if len(toCloseNow) > 1 {
		sort.Strings(toCloseNow)
	}
	for _, closeID := range toCloseNow {
		other, ok := r.tabs[closeID]
		if !ok || other == nil {
			continue
		}
		if extID, hasExt := extractExtensionIDForTemplateSnapshot(other.lastURL); hasExt {
			closedExtIDs = append(closedExtIDs, extID)
		}
		r.stopCloseTimerLocked(other)
		r.unlinkTabFromGroupLocked(closeID)
		delete(r.tabs, closeID)
		delete(r.tabMetrics, closeID)
		delete(r.pendingOpen, closeID)
		r.recentlyClosed[closeID] = now
	}
	r.mu.Unlock()

	if len(closedExtIDs) > 0 {
		r.triggerExtensionTemplateSnapshotAsync(closedExtIDs...)
	}
	if len(toCloseNow) > 0 && (r.mgr == nil || r.mgr.State() == lifecycle.StateReady) {
		for _, closeID := range toCloseNow {
			if mc, ok := r.ctrl.(cdp.TabMediaController); ok {
				mCtx, mCancel := context.WithTimeout(ctx, 400*time.Millisecond)
				_ = mc.SetTabMediaMuted(mCtx, closeID, true)
				mCancel()
			}
			cCtx, cCancel := context.WithTimeout(ctx, 3*time.Second)
			r.closeTabEnsuringPlaceholder(cCtx, closeID)
			cCancel()
		}
	}

	if r.isImmersive() {
		fastAppSwitch := r.effectiveImmersiveMethod() == store.ImmersiveMethodApp &&
			(r.mgr == nil || r.mgr.State() == lifecycle.StateReady) &&
			r.hasValidCachedAppMetrics(tabID)
		if fastAppSwitch {
			r.syncAppLinkInterceptor(ctx)
			if fc, ok := r.ctrl.(cdp.WindowFocusController); ok {
				_ = fc.RaiseTabWindow(ctx, tabID)
			}
			if err := r.ctrl.ActivateTab(ctx, tabID); err != nil {
				return cdp.TabInfo{}, err
			}
			go func(target string) {
				bgCtx, bgCancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
				defer bgCancel()
				r.ensureAppWindowMetrics(bgCtx, target)
			}(tabID)
		} else {
			if fc, ok := r.ctrl.(cdp.WindowFocusController); ok {
				_ = fc.RaiseTabWindow(ctx, tabID)
			}
			r.reconcileImmersiveWindowState(ctx, tabID)
			if err := r.ctrl.ActivateTab(ctx, tabID); err != nil {
				return cdp.TabInfo{}, err
			}
		}
	} else {
		if err := r.ctrl.ActivateTab(ctx, tabID); err != nil {
			return cdp.TabInfo{}, err
		}
		r.reconcileImmersiveWindowState(ctx, tabID)
	}

	r.mu.Lock()
	r.activeTabID = tabID
	toMute := r.silenceBackgroundTabsLocked(tabID)
	mt := r.tabs[tabID]
	var info cdp.TabInfo
	info.ID = tabID
	if mt != nil {
		info.URL = mt.lastURL
		info.Title = cdp.StripInternalFocusTitleTag(mt.lastTitle)
		info.FaviconURL = mt.lastFavicon
	}
	r.mu.Unlock()
	if len(toMute) > 0 {
		r.muteTabsAsync(true, toMute...)
	}

	if pages, err := r.ctrl.ListTabs(ctx); err == nil {
		for _, p := range pages {
			if p.ID == tabID {
				p.Title = cdp.StripInternalFocusTitleTag(p.Title)
				info = p
				r.mu.Lock()
				if cur, ok := r.tabs[tabID]; ok {
					cur.lastURL = p.URL
					cur.lastTitle = p.Title
					cur.lastFavicon = p.FaviconURL
				}
				r.mu.Unlock()
				break
			}
		}
	}

	if (prevActiveTabID != "" && prevActiveTabID != tabID) || len(toCloseNow) > 0 {
		if fc, ok := r.ctrl.(cdp.WindowFocusController); ok {
			_ = fc.WaitTabPainted(ctx, tabID)
		}
		if r.switchPaintSettle > 0 {
			timer := time.NewTimer(r.switchPaintSettle)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
	}
	return info, nil
}

func (r *tabRegistry) Navigate(ctx context.Context, tabID, targetURL string) error {
	return r.NavigateWithOptions(ctx, tabID, targetURL, "", "")
}

func (r *tabRegistry) NavigateWithLang(ctx context.Context, tabID, targetURL, lang string) error {
	return r.NavigateWithOptions(ctx, tabID, targetURL, lang, "")
}

func (r *tabRegistry) NavigateWithOptions(ctx context.Context, tabID, targetURL, lang, theme string) error {
	if !r.available() {
		return errors.New("cdp tab controller unavailable")
	}
	r.cancelCloseTimerAndUnmute(tabID)
	if cleanLang := sanitizeShellLang(lang); cleanLang != "" {
		if ep, ok := r.ctrl.(cdp.EmulationProvider); ok {
			_ = ep.Emulation().SetLanguage(ctx, cleanLang)
		} else {
			_ = r.ctrl.ApplyTabLanguage(ctx, tabID, cleanLang)
		}
	} else if ep, ok := r.ctrl.(cdp.EmulationProvider); ok {
		_ = ep.Emulation().ResumeIfConfigured(ctx)
	}
	if cleanTheme := auth.NormalizeTheme(theme); cleanTheme != "" {
		_ = r.ctrl.ApplyTabTheme(ctx, tabID, cleanTheme)
	}
	targetURL = r.resolveExtensionOptionsWantURL(ctx, strings.TrimSpace(targetURL))
	if err := r.ctrl.NavigateTab(ctx, tabID, targetURL); err != nil {
		return err
	}
	r.mu.Lock()
	r.activeTabID = tabID
	if mt, ok := r.tabs[tabID]; ok {
		mt.lastURL = targetURL
	}
	r.mu.Unlock()
	return nil
}

func (r *tabRegistry) History(ctx context.Context, tabID string, delta int) error {
	if !r.available() {
		return errors.New("cdp tab controller unavailable")
	}
	return r.ctrl.HistoryDelta(ctx, tabID, delta)
}

func (r *tabRegistry) Reload(ctx context.Context, tabID string) error {
	if !r.available() {
		return errors.New("cdp tab controller unavailable")
	}
	return r.ctrl.ReloadTab(ctx, tabID)
}

// Subscribe attaches an SSE listener for a managed tab and starts the background poller if idle.
func (r *tabRegistry) Subscribe(tabID string) (tabSSEEvent, <-chan tabSSEEvent, func()) {
	initial, _, ch, unsub := r.SubscribeWithMetrics(tabID, cdp.ViewportChromeMetrics{}, false)
	return initial, ch, unsub
}

// SubscribeWithMetrics attaches an SSE listener and prepares the initial meta and optional state events atomically.
func (r *tabRegistry) SubscribeWithMetrics(tabID string, m cdp.ViewportChromeMetrics, hasMetrics bool) (tabSSEEvent, *tabSSEEvent, <-chan tabSSEEvent, func()) {
	ch := make(chan tabSSEEvent, 16)
	perTab := r.isPerTabMetricsMode()

	r.mu.Lock()
	mt, ok := r.tabs[tabID]
	if !ok {
		mt = &managedTab{
			id:        tabID,
			subs:      make(map[chan tabSSEEvent]struct{}),
			createdAt: time.Now(),
		}
		r.tabs[tabID] = mt
	}
	mt.detachPending = false
	r.stopCloseTimerLocked(mt)
	mt.adoptedHandoffUntil = time.Time{}
	r.cancelAncestorTimersLocked(tabID)
	wasMuted := mt.detachMuted
	mt.detachMuted = false
	mt.subs[ch] = struct{}{}
	initial := tabSSEEvent{
		Type:       "meta",
		TabID:      tabID,
		URL:        mt.lastURL,
		Title:      cdp.StripInternalFocusTitleTag(mt.lastTitle),
		FaviconVer: computeFaviconVersion(mt.lastFavicon, mt.lastURL),
	}
	var initialState *tabSSEEvent
	singleVal := r.effectiveSingleTabMode()
	if hasMetrics {
		ts := r.ensureTabViewportStateLocked(tabID)
		ts.lastSentMetrics = m
		ts.hasSentMetrics = true
		if !perTab {
			r.lastSentMetrics = m
			r.hasSentMetrics = true
		}
		topBar := m.TopBarHeight
		outerH := m.OuterHeight
		innerH := m.InnerHeight
		initialState = &tabSSEEvent{
			Type:              "state",
			TabID:             tabID,
			SingleTabMode:     &singleVal,
			ChromeTopBarPx:    &topBar,
			ChromeOuterHeight: &outerH,
			ChromeInnerHeight: &innerH,
		}
	} else if singleVal {
		initialState = &tabSSEEvent{
			Type:          "state",
			TabID:         tabID,
			SingleTabMode: &singleVal,
		}
	}
	if !r.pollRunning {
		r.pollRunning = true
		go r.pollLoop()
	}
	r.mu.Unlock()

	if wasMuted {
		r.muteTabsAsync(false, tabID)
	}

	unsub := func() {
		var toMute []string
		r.mu.Lock()
		if cur, exists := r.tabs[tabID]; exists {
			delete(cur.subs, ch)
			if len(cur.subs) == 0 {
				if !r.hasActiveDescendantLocked(tabID, nil) {
					groupIDs := r.collectGroupTabIDsLocked(tabID)
					if !r.groupHasAnyActiveSubLocked(groupIDs) {
						for _, gid := range groupIDs {
							if gmt, ok := r.tabs[gid]; ok {
								gmt.adoptedHandoffUntil = time.Time{}
								gmt.detachPending = true
								gmt.detachMuted = true
								r.scheduleCloseLocked(gid, r.closeGrace)
								toMute = append(toMute, gid)
							}
						}
					} else {
						cur.adoptedHandoffUntil = time.Time{}
						cur.detachPending = true
						cur.detachMuted = true
						r.scheduleCloseLocked(tabID, r.closeGrace)
						toMute = append(toMute, tabID)
					}
				}
			}
		}
		r.mu.Unlock()
		if len(toMute) > 0 {
			r.muteTabsAsync(true, toMute...)
		}
	}
	return initial, initialState, ch, unsub
}

// Detach marks a host browser tab (and any linked parent/child or explicitly passed related tabs) as closing,
// immediately silences their media at 0ms via CDP, and schedules cloud tab cleanup after the short refresh grace period.
func (r *tabRegistry) Detach(tabID string, relatedIDs ...string) {
	r.mu.Lock()
	seen := make(map[string]struct{}, 1+len(relatedIDs))
	addGroup := func(raw string) {
		id := strings.TrimSpace(raw)
		if id == "" {
			return
		}
		for _, gid := range r.collectGroupTabIDsLocked(id) {
			seen[gid] = struct{}{}
		}
	}
	addGroup(tabID)
	for _, rel := range relatedIDs {
		addGroup(rel)
	}
	if len(seen) == 0 {
		r.mu.Unlock()
		return
	}
	now := time.Now()
	wantDeadline := now.Add(r.closeGrace)
	toMute := make([]string, 0, len(seen))
	var extIDs []string
	for gid := range seen {
		gmt, ok := r.tabs[gid]
		if !ok {
			continue
		}
		if extID, hasExt := extractExtensionIDForTemplateSnapshot(gmt.lastURL); hasExt {
			extIDs = append(extIDs, extID)
		}
		gmt.adoptedHandoffUntil = time.Time{}
		gmt.detachPending = true
		gmt.detachMuted = true
		toMute = append(toMute, gid)
		if gmt.closeTimer == nil || gmt.closeDeadline.After(wantDeadline) {
			r.scheduleCloseLocked(gid, r.closeGrace)
		}
	}
	r.mu.Unlock()

	if len(toMute) > 0 {
		r.muteTabsAsync(true, toMute...)
	}
	if len(extIDs) > 0 {
		r.triggerExtensionTemplateSnapshotAsync(extIDs...)
	}
}

func (r *tabRegistry) scheduleCloseLocked(tabID string, delay time.Duration) {
	mt, ok := r.tabs[tabID]
	if !ok {
		return
	}
	if mt.closeTimer != nil {
		mt.closeTimer.Stop()
	}
	mt.closeDeadline = time.Now().Add(delay)
	mt.closeTimer = time.AfterFunc(delay, func() {
		r.destroyCloudTab(tabID)
	})
}

func (r *tabRegistry) destroyCloudTab(tabID string) {
	sweepZero := func() bool {
		r.sweepMu.Lock()
		defer r.sweepMu.Unlock()

		r.mu.Lock()
		mt, ok := r.tabs[tabID]
		if !ok {
			r.mu.Unlock()
			return false
		}
		now := time.Now()
		if r.isNodeActivelyHeldLocked(mt, now) || r.hasActiveDescendantLocked(tabID, nil) {
			mt.closeTimer = nil
			mt.closeDeadline = time.Time{}
			r.mu.Unlock()
			return false
		}
		closedURL := mt.lastURL
		r.stopCloseTimerLocked(mt)
		origParentID := mt.parentID
		r.unlinkTabFromGroupLocked(tabID)
		delete(r.tabs, tabID)
		delete(r.tabMetrics, tabID)
		delete(r.appWindowTabIDs, tabID)
		delete(r.pendingOpen, tabID)
		r.recentlyClosed[tabID] = now
		if r.activeTabID == tabID {
			r.activeTabID = ""
			for id, other := range r.tabs {
				if len(other.subs) > 0 && !other.detachPending {
					r.activeTabID = id
					break
				}
			}
		}
		var muteOrphanParent string
		if origParentID != "" {
			if parent, pok := r.tabs[origParentID]; pok {
				if !r.isNodeActivelyHeldLocked(parent, now) && !r.hasActiveDescendantLocked(origParentID, nil) {
					if parent.detachPending || parent.closeTimer == nil {
						parent.detachPending = true
						if !parent.detachMuted {
							parent.detachMuted = true
							muteOrphanParent = origParentID
						}
						r.scheduleCloseLocked(origParentID, 0)
					}
				}
			}
		}
		r.mu.Unlock()

		if muteOrphanParent != "" {
			r.muteTabsAsync(true, muteOrphanParent)
		}

		if !r.available() || (r.mgr != nil && r.mgr.State() != lifecycle.StateReady) {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_ = r.closeTabEnsuringPlaceholderLocked(ctx, tabID)
		if extID, ok := extractExtensionIDForTemplateSnapshot(closedURL); ok {
			r.triggerExtensionTemplateSnapshotAsync(extID)
		}

		r.mu.Lock()
		isZero := r.isImmersive() && len(r.tabs) == 0
		r.mu.Unlock()
		return isZero
	}()
	if sweepZero {
		r.sweepOrphanTabsAsync(nil)
	}
}

func (r *tabRegistry) pollLoop() {
	ticker := time.NewTicker(r.pollEvery)
	defer ticker.Stop()

	idleTicks := 0
	for range ticker.C {
		r.mu.Lock()
		activeSubs := 0
		for _, mt := range r.tabs {
			activeSubs += len(mt.subs)
		}
		if activeSubs == 0 {
			idleTicks++
			if idleTicks >= 8 {
				r.cancelPendingResizeLocked()
				r.pollRunning = false
				r.mu.Unlock()
				return
			}
			r.mu.Unlock()
			continue
		}
		idleTicks = 0
		r.mu.Unlock()

		if !r.available() || (r.mgr != nil && r.mgr.State() != lifecycle.StateReady) {
			continue
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		pages, err := r.ctrl.ListTabs(ctx)
		cancel()
		if err != nil {
			continue
		}
		r.reconcilePages(pages)

		if activeID := r.activeSubscriberTabID(); activeID != "" {
			r.maybeCheckWindowBounds(activeID)
		}
	}
}

// maybeCheckWindowBounds performs a lightweight Browser-only Browser.getWindowForTarget check at >= 2s
// intervals (never invoking Page.getLayoutMetrics on routine 250ms ticks), triggering on-demand measurement
// only when outer window height changes (after 400ms settle delay) or on video fullscreen transitions.
func (r *tabRegistry) maybeCheckWindowBounds(activeID string) {
	if r.isImmersive() && r.effectiveImmersiveMethod() == store.ImmersiveMethodKiosk {
		return
	}
	checkEvery := r.windowCheckEvery
	if checkEvery <= 0 {
		checkEvery = defaultWindowBoundsCheckInterval
	}
	wakeToken := r.currentWakeToken()
	perTab := r.isPerTabMetricsMode()

	r.mu.Lock()
	if r.cachedWakeToken != wakeToken {
		r.resetWakeMetricsLocked(wakeToken)
	}
	var hasBaseline bool
	var prevState string
	var prevOuterH int
	if perTab {
		ts := r.ensureTabViewportStateLocked(activeID)
		if !ts.lastCheckAt.IsZero() && time.Since(ts.lastCheckAt) < checkEvery {
			r.mu.Unlock()
			return
		}
		ts.lastCheckAt = time.Now()
		hasBaseline = ts.hasCachedMetrics
		prevState = ts.lastWindowState
		prevOuterH = ts.lastOuterHeight
	} else {
		if !r.lastWindowCheckAt.IsZero() && time.Since(r.lastWindowCheckAt) < checkEvery {
			r.mu.Unlock()
			return
		}
		r.lastWindowCheckAt = time.Now()
		hasBaseline = r.hasCachedMetrics
		prevState = r.lastWindowState
		prevOuterH = r.lastOuterHeight
	}
	r.mu.Unlock()

	if !hasBaseline {
		mCtx, mCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		_, _ = r.MeasureViewportMetrics(mCtx, activeID, false)
		mCancel()
		return
	}

	wbi, ok := r.ctrl.(cdp.WindowBoundsInspector)
	if !ok {
		return
	}

	bCtx, bCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	bounds, err := wbi.GetWindowBounds(bCtx, activeID)
	bCancel()
	if err != nil {
		return
	}

	curState := strings.ToLower(strings.TrimSpace(bounds.WindowState))
	curOuterH := bounds.Height

	// 1. 进入视频/窗口全屏：立即推送 topBar = 0，无需任何 Page.getLayoutMetrics 调用
	if curState == "fullscreen" {
		if prevState != "fullscreen" {
			r.mu.Lock()
			r.cancelPendingResizeLocked()
			r.mu.Unlock()
			r.recordAndBroadcastTabMetrics(activeID, cdp.ViewportChromeMetrics{
				WindowState:  "fullscreen",
				OuterHeight:  curOuterH,
				InnerHeight:  curOuterH,
				TopBarHeight: 0,
			}, wakeToken, perTab)
		} else if curOuterH > 0 {
			r.mu.Lock()
			if perTab {
				r.ensureTabViewportStateLocked(activeID).lastOuterHeight = curOuterH
			} else {
				r.lastOuterHeight = curOuterH
			}
			r.mu.Unlock()
		}
		return
	}

	// 2. 离开视频全屏回到普通/最大化窗口：立即做一次单飞完整测量以恢复顶栏裁切
	if prevState == "fullscreen" {
		r.mu.Lock()
		r.cancelPendingResizeLocked()
		r.mu.Unlock()
		mCtx, mCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		_, _ = r.MeasureViewportMetrics(mCtx, activeID, true)
		mCancel()
		return
	}

	// 3. 非全屏状态下云端窗口外高变化：延迟 400ms 后做一次单飞完整测量
	if curOuterH > 0 && curOuterH != prevOuterH {
		r.scheduleDelayedResizeMeasure(activeID, curOuterH, curState, wakeToken)
	}
}

func (r *tabRegistry) scheduleDelayedResizeMeasure(tabID string, targetOuterH int, curState string, wakeToken int64) {
	delay := r.resizeMeasureDelay
	if delay <= 0 {
		delay = defaultWindowResizeSettleDelay
	}
	perTab := r.isPerTabMetricsMode()

	r.mu.Lock()
	if perTab && tabID != "" {
		r.ensureTabViewportStateLocked(tabID).lastWindowState = curState
	} else {
		r.lastWindowState = curState
	}
	if r.pendingResizeTimer != nil && r.pendingResizeHeight == targetOuterH {
		r.mu.Unlock()
		return
	}
	if r.pendingResizeTimer != nil {
		r.pendingResizeTimer.Stop()
	}
	r.pendingResizeHeight = targetOuterH
	r.pendingResizeTimer = time.AfterFunc(delay, func() {
		r.mu.Lock()
		r.pendingResizeTimer = nil
		r.pendingResizeHeight = 0
		if r.currentWakeToken() != wakeToken {
			r.mu.Unlock()
			return
		}
		target := tabID
		if mt := r.findActiveSubscriberTabLocked(); mt != nil {
			target = mt.id
		}
		r.mu.Unlock()

		if !r.available() || (r.mgr != nil && r.mgr.State() != lifecycle.StateReady) {
			return
		}
		if wbi, ok := r.ctrl.(cdp.WindowBoundsInspector); ok {
			bCtx, bCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			bounds, bErr := wbi.GetWindowBounds(bCtx, target)
			bCancel()
			if bErr == nil {
				latestState := strings.ToLower(strings.TrimSpace(bounds.WindowState))
				if latestState == "fullscreen" {
					r.recordAndBroadcastTabMetrics(target, cdp.ViewportChromeMetrics{
						WindowState:  "fullscreen",
						OuterHeight:  bounds.Height,
						InnerHeight:  bounds.Height,
						TopBarHeight: 0,
					}, wakeToken, r.isPerTabMetricsMode())
					return
				}
				if bounds.Height > 0 && bounds.Height != targetOuterH {
					r.scheduleDelayedResizeMeasure(target, bounds.Height, latestState, wakeToken)
					return
				}
			}
		}
		mCtx, mCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		_, _ = r.MeasureViewportMetrics(mCtx, target, true)
		mCancel()
	})
	r.mu.Unlock()
}

func (r *tabRegistry) activeSubscriberTabID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if mt := r.findActiveSubscriberTabLocked(); mt != nil {
		return mt.id
	}
	return ""
}

func (r *tabRegistry) reconcilePages(pages []cdp.TabInfo) {
	now := time.Now()
	byID := make(map[string]cdp.TabInfo, len(pages))
	for i := range pages {
		pages[i].Title = cdp.StripInternalFocusTitleTag(pages[i].Title)
		byID[pages[i].ID] = pages[i]
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	for id, ts := range r.recentlyClosed {
		if now.Sub(ts) > 30*time.Second {
			delete(r.recentlyClosed, id)
		}
	}
	for _, p := range pages {
		if p.ID != "" && cdp.IsAppLauncherBlankURL(p.URL) {
			if _, closing := r.recentlyClosed[p.ID]; !closing {
				r.appWindowTabIDs[p.ID] = struct{}{}
			}
		}
	}
	for id := range r.appWindowTabIDs {
		if _, exists := byID[id]; !exists {
			delete(r.appWindowTabIDs, id)
		}
	}
	r.reconcilePendingOpensLocked(byID, now)

	for id, mt := range r.tabs {
		p, exists := byID[id]
		if !exists {
			if extID, ok := extractExtensionIDForTemplateSnapshot(mt.lastURL); ok {
				r.triggerExtensionTemplateSnapshotAsync(extID)
			}
			if len(mt.subs) > 0 {
				broadcastTabEventLocked(mt, tabSSEEvent{Type: "closed", TabID: id})
			}
			r.stopCloseTimerLocked(mt)
			parentID := mt.parentID
			r.unlinkTabFromGroupLocked(id)
			delete(r.tabs, id)
			delete(r.tabMetrics, id)
			delete(r.appWindowTabIDs, id)
			delete(r.pendingOpen, id)
			if st, hadGate := r.mediaGates[id]; hadGate {
				delete(r.mediaGates, id)
				if st.armed {
					if gc, hasGC := r.ctrl.(cdp.TabMediaGateController); hasGC {
						go func(closedID string) {
							dCtx, cancel := context.WithTimeout(context.Background(), 1000*time.Millisecond)
							_ = gc.DisarmTabMediaGate(dCtx, closedID)
							cancel()
						}(id)
					}
				}
			}
			if parentID != "" {
				if pmt, pok := r.tabs[parentID]; pok && !r.isNodeActivelyHeldLocked(pmt, now) && !r.hasActiveDescendantLocked(parentID, nil) && (pmt.detachPending || pmt.closeTimer == nil) {
					r.scheduleCloseLocked(parentID, r.closeGrace)
				}
			}
			continue
		}
		if p.URL != mt.lastURL || p.Title != mt.lastTitle || p.FaviconURL != mt.lastFavicon {
			mt.lastURL = p.URL
			mt.lastTitle = p.Title
			mt.lastFavicon = p.FaviconURL
			if len(mt.subs) > 0 {
				broadcastTabEventLocked(mt, tabSSEEvent{
					Type:       "meta",
					TabID:      id,
					URL:        p.URL,
					Title:      p.Title,
					FaviconVer: computeFaviconVersion(p.FaviconURL, p.URL),
				})
			}
		}
	}

	if r.isImmersive() {
		for _, p := range pages {
			if p.ID == "" {
				continue
			}
			if _, managed := r.tabs[p.ID]; managed {
				continue
			}
			if _, ignored := r.knownUnassigned[p.ID]; ignored {
				continue
			}
			if _, closing := r.recentlyClosed[p.ID]; closing {
				continue
			}
			if r.isPendingOpenPageLocked(p, now) {
				continue
			}
			if !isBlankLikeURL(p.URL) && isExtensionAutoOnboardingURL(p.URL) {
				r.recentlyClosed[p.ID] = now
				delete(r.knownUnassigned, p.ID)
				go func(closeID string) {
					cCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					r.closeTabEnsuringPlaceholder(cCtx, closeID)
				}(p.ID)
			}
		}
	}

	hostTab := r.findActiveSubscriberTabLocked()
	if hostTab == nil {
		return
	}
	singleMode := r.effectiveSingleTabMode()
	for _, p := range pages {
		if _, managed := r.tabs[p.ID]; managed {
			continue
		}
		if _, ignored := r.knownUnassigned[p.ID]; ignored {
			continue
		}
		if _, closing := r.recentlyClosed[p.ID]; closing {
			continue
		}
		if r.isPendingOpenPageLocked(p, now) {
			continue
		}
		if isBlankLikeURL(p.URL) {
			continue
		}
		if singleMode {
			r.recentlyClosed[p.ID] = now
			delete(r.knownUnassigned, p.ID)
			primaryID := hostTab.id
			redirectURL := strings.TrimSpace(p.URL)
			if isExtensionAutoOnboardingURL(redirectURL) {
				redirectURL = ""
			}
			go func(extraID, keepID, navURL string) {
				cCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				if navURL != "" && keepID != "" && keepID != extraID {
					_ = r.ctrl.NavigateTab(cCtx, keepID, navURL)
					_ = r.ctrl.ActivateTab(cCtx, keepID)
				}
				r.closeTabEnsuringPlaceholder(cCtx, extraID)
			}(p.ID, primaryID, redirectURL)
			continue
		}

		popupMT := &managedTab{
			id:          p.ID,
			lastURL:     p.URL,
			lastTitle:   p.Title,
			lastFavicon: p.FaviconURL,
			subs:        make(map[chan tabSSEEvent]struct{}),
			createdAt:   now,
		}
		r.tabs[p.ID] = popupMT
		r.scheduleCloseLocked(p.ID, defaultPopupClaimTimeout)

		broadcastTabEventLocked(hostTab, tabSSEEvent{
			Type:  "popup",
			TabID: p.ID,
			URL:   p.URL,
			Title: p.Title,
		})
	}
}

func isExtensionAutoOnboardingURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	var onboardingTokens = [...]string{
		"post-install",
		"postinstall",
		"thankyou",
		"thank-you",
		"welcome",
		"onboarding",
	}
	if strings.EqualFold(u.Scheme, "chrome-extension") {
		if !store.IsValidChromeExtensionID(u.Host) {
			return false
		}
		lp := strings.ToLower(u.Path)
		for _, tok := range onboardingTokens {
			if strings.Contains(lp, tok) {
				return true
			}
		}
		return false
	}
	if strings.EqualFold(u.Scheme, "https") || strings.EqualFold(u.Scheme, "http") {
		host := strings.ToLower(u.Hostname())
		if host == "adguard.com" || strings.HasSuffix(host, ".adguard.com") {
			lp := strings.ToLower(u.Path)
			for _, tok := range onboardingTokens {
				if strings.Contains(lp, "/"+tok) {
					return true
				}
			}
		}
	}
	return false
}

func (r *tabRegistry) findActiveSubscriberTabLocked() *managedTab {
	if r.activeTabID != "" {
		if mt, ok := r.tabs[r.activeTabID]; ok && len(mt.subs) > 0 {
			return mt
		}
	}
	for _, mt := range r.tabs {
		if len(mt.subs) > 0 {
			return mt
		}
	}
	return nil
}

func broadcastTabEventLocked(mt *managedTab, ev tabSSEEvent) {
	for ch := range mt.subs {
		select {
		case ch <- ev:
		default:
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

// --- HTTP Handlers for Immersive Shell (/@<targetUrl>, /_s/*, /shell/api/tabs/*) ---

func (s *Server) registerShellRoutes() {
	s.mux.HandleFunc("/_s/", s.handleStreamProxy)
	s.mux.HandleFunc("/shell/api/cursor-map", s.handleShellCursorMap)
	s.mux.HandleFunc("/shell/api/device", s.handleShellDevice)
	s.mux.HandleFunc("/shell/api/tabs", s.handleShellTabsOpen)
	s.mux.HandleFunc("/shell/api/tabs/open", s.handleShellTabsOpen)
	s.mux.HandleFunc("/shell/api/tabs/", s.handleShellTabSubroute)
}

func (s *Server) legacyImmersiveShellEnabled() bool {
	if s.store.GetSettings().ImmersiveShellDisabled || s.tabs == nil || !s.tabs.available() {
		return false
	}
	if fb := s.tabs.getFallbackUIMode(); fb != "" {
		return fb == store.UIModeImmersive
	}
	return true
}

func (s *Server) immersiveEnabledFor(reg *tabRegistry) bool {
	return reg != nil && reg.available()
}

// buildShellRedirectURL constructs `/@<targetURL>#__t=<tabID>` (or `&__t=<tabID>` when targetURL already carries a `#fragment`).
func buildShellRedirectURL(targetURL, tabID string) string {
	base := "/@"
	clean := strings.TrimSpace(targetURL)
	if clean != "" {
		base = "/@" + clean
	}
	if strings.TrimSpace(tabID) != "" {
		if strings.Contains(clean, "#") {
			base += "&__t=" + url.QueryEscape(tabID)
		} else {
			base += "#__t=" + url.QueryEscape(tabID)
		}
	}
	return base
}

// extractShellTargetURL parses the target URL from a request path starting with "/@".
func extractShellTargetURL(r *http.Request) string {
	rawPath := r.URL.EscapedPath()
	if !strings.HasPrefix(rawPath, "/@") {
		return ""
	}
	rest := strings.TrimPrefix(rawPath, "/@")
	if decoded, err := url.PathUnescape(rest); err == nil {
		rest = decoded
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return ""
	}
	if r.URL.RawQuery != "" {
		rest += "?" + r.URL.RawQuery
	}
	if strings.HasPrefix(rest, "https:/") && !strings.HasPrefix(rest, "https://") {
		rest = "https://" + strings.TrimPrefix(rest, "https:/")
	} else if strings.HasPrefix(rest, "http:/") && !strings.HasPrefix(rest, "http://") {
		rest = "http://" + strings.TrimPrefix(rest, "http:/")
	} else if strings.HasPrefix(rest, "chrome:/") && !strings.HasPrefix(rest, "chrome://") {
		rest = "chrome://" + strings.TrimPrefix(rest, "chrome:/")
	} else if strings.HasPrefix(rest, "chrome-extension:/") && !strings.HasPrefix(rest, "chrome-extension://") {
		rest = "chrome-extension://" + strings.TrimPrefix(rest, "chrome-extension:/")
	}
	return rest
}

func (r *tabRegistry) isStandaloneNamespace() bool {
	ns := strings.TrimSpace(r.namespace)
	return ns == "" || ns == store.StandaloneNamespace
}

func extractExtensionIDForTemplateSnapshot(rawURL string) (string, bool) {
	if extID, ok := cdp.ParseChromeExtensionOptionsTarget(rawURL); ok {
		return extID, true
	}
	if extID, ok := cdp.ParseChromeExtensionsQueryID(rawURL); ok {
		return extID, true
	}
	if extID, ok := cdp.ParseChromeExtensionPageID(rawURL); ok {
		return extID, true
	}
	return "", false
}

// resolveExtensionOptionsWantURL waits for newly enabled policy extensions to finish installing via
// ResolveExtensionOptionsURL, then navigates using chrome://extensions/?options=<extID> (never top-level
// chrome-extension://..., which Chrome 159 detaches and closes on CDP Page.navigate), falling back to
// chrome://extensions/?id=<extID> when uninstalled or lacking an options page.
func (r *tabRegistry) resolveExtensionOptionsWantURL(ctx context.Context, wantURL string) string {
	extID, ok := cdp.ParseChromeExtensionOptionsTarget(wantURL)
	if !ok {
		return wantURL
	}
	optionsTarget := "chrome://extensions/?options=" + extID
	idFallback := "chrome://extensions/?id=" + extID
	bridge, hasBridge := r.ctrl.(cdp.ExtensionLauncherBridge)
	if !hasBridge || !bridge.HasAppLauncher() {
		return optionsTarget
	}
	delay := r.extOptionsPollDelay
	if delay <= 0 {
		delay = defaultExtOptionsPollDelay
	}
	for attempt := 0; attempt < defaultExtOptionsMaxPolls; attempt++ {
		rCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		resolvedURL, installed, err := bridge.ResolveExtensionOptionsURL(rCtx, extID)
		cancel()
		if err == nil && installed && resolvedURL != "" {
			if _, isIDFallback := cdp.ParseChromeExtensionsQueryID(resolvedURL); isIDFallback {
				return idFallback
			}
			return optionsTarget
		}
		if attempt+1 < defaultExtOptionsMaxPolls {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return idFallback
			case <-timer.C:
			}
		}
	}
	return idFallback
}

func (r *tabRegistry) triggerExtensionTemplateSnapshotAsync(extIDs ...string) {
	if !r.isStandaloneNamespace() {
		return
	}
	bridge, ok := r.ctrl.(cdp.ExtensionLauncherBridge)
	if !ok || !bridge.HasAppLauncher() {
		return
	}
	seen := make(map[string]struct{}, len(extIDs))
	clean := make([]string, 0, len(extIDs))
	for _, raw := range extIDs {
		id := strings.ToLower(strings.TrimSpace(raw))
		if !store.IsValidChromeExtensionID(id) {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		clean = append(clean, id)
	}
	if len(clean) == 0 {
		return
	}
	go func(ids []string) {
		sCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		_ = bridge.SnapshotExtensionTemplates(sCtx, ids)
	}(clean)
}

func (s *Server) handleShellPage(w http.ResponseWriter, r *http.Request) {
	claims, err := s.verifyBrowserSession(w, r)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		if s.store.StandaloneLoginEnabled() {
			s.redirectBrowser(w, r, "/login", http.StatusFound)
			return
		}
		s.redirectBrowser(w, r, "/error?code=session_required", http.StatusFound)
		return
	}

	rt, err := s.runtimeForSession(claims)
	if err != nil {
		s.redirectBrowser(w, r, "/error?code=session_required", http.StatusFound)
		return
	}

	if rt.mgr.State() != lifecycle.StateReady {
		targetURL := extractShellTargetURL(r)
		_, reqID, _, wakeErr := s.triggerWorkspaceWake(r.Context(), rt.id, rt.uiMode, "", "")
		if wakeErr != nil {
			var capErr *lifecycle.CapacityReachedError
			if errors.As(wakeErr, &capErr) {
				s.redirectBrowser(w, r, "/error?code=capacity_reached", http.StatusFound)
				return
			}
		}
		next := "/@"
		if targetURL != "" {
			next = "/@" + targetURL
		}
		s.redirectBrowser(w, r, "/waking?req="+url.QueryEscape(reqID)+"&next="+url.QueryEscape(next), http.StatusFound)
		return
	}

	effPol := s.effectivePolicy(rt.id.Namespace)
	web.ServeShellWithSingleTab(w, resolveEffectiveShellTheme(r, ""), store.NormalizeImmersiveMethod(effPol.ImmersiveMethod), s.store.UILang(), s.store.UIRadius(), embedPrefixFromRequest(r), effPol.SingleTabMode)
}

func (s *Server) handleStreamProxy(w http.ResponseWriter, r *http.Request) {
	// Allow same-origin framing for internal /_s/ stream iframe (and configured namespace FrameAncestors for nested cross-origin embed).
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
	if embedContextFromRequest(r) != nil {
		w.Header().Del("X-Frame-Options")
	}

	claims, err := s.verifyBrowserSession(w, r)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "session required", http.StatusUnauthorized)
		return
	}
	rt, err := s.runtimeForSession(claims)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "session required", http.StatusUnauthorized)
		return
	}
	if embedContextFromRequest(r) == nil {
		s.applyNamespaceFrameAncestorsHeader(w, rt.id.Namespace)
	}
	if rt.mgr.State() != lifecycle.StateReady {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "browser container is not ready", http.StatusServiceUnavailable)
		return
	}
	if s.proxyBridge != nil {
		s.proxyBridge.Touch(rt.id.Namespace)
	}

	stripped := strings.TrimPrefix(r.URL.Path, "/_s")
	if stripped == "" {
		stripped = "/"
	}
	taggedCtx := s.streamContext(r, rt.id.WorkspaceKey, claims)
	taggedCtx = proxy.WithImmersiveStream(taggedCtx, rt.uiMode == store.UIModeImmersive)
	clone := r.Clone(taggedCtx)
	uCopy := *r.URL
	uCopy.Path = stripped
	uCopy.RawPath = ""
	clone.URL = &uCopy
	rt.px.ServeHTTP(w, clone)
}

func verifyShellMutationRequest(r *http.Request) bool {
	if strings.TrimSpace(r.Header.Get(ShellCSRFHeader)) != "1" {
		return false
	}
	if embedContextFromRequest(r) != nil {
		return true
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		u, err := url.Parse(origin)
		if err != nil {
			return false
		}
		fwdHost := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0])
		if !strings.EqualFold(u.Host, r.Host) && (fwdHost == "" || !strings.EqualFold(u.Host, fwdHost)) {
			return false
		}
	}
	return true
}

func sanitizeShellLang(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) < 2 || len(s) > 32 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return ""
	}
	return strings.ReplaceAll(s, "_", "-")
}

func (s *Server) setShellLangCookie(w http.ResponseWriter, r *http.Request, lang string) {
	s.setShellLangCookieWithEmbed(w, r, lang, false)
}

func (s *Server) setShellLangCookieWithEmbed(w http.ResponseWriter, r *http.Request, lang string, crossSiteEmbed bool) {
	secure := auth.IsHTTPSRequest(r, s.cfg.TrustProxy) && !s.cfg.InsecureCookie
	sameSite := http.SameSiteLaxMode
	partitioned := false
	if crossSiteEmbed && auth.IsHTTPSRequest(r, s.cfg.TrustProxy) {
		secure = true
		sameSite = http.SameSiteNoneMode
		partitioned = true
	}
	http.SetCookie(w, &http.Cookie{
		Name:        ShellLangCookieName,
		Value:       lang,
		Path:        "/",
		MaxAge:      int(s.cfg.SessionTTL.Seconds()),
		HttpOnly:    true,
		Secure:      secure,
		SameSite:    sameSite,
		Partitioned: partitioned,
	})
}

func (s *Server) setShellThemeCookie(w http.ResponseWriter, r *http.Request, theme string) {
	s.setShellThemeCookieWithEmbed(w, r, theme, false)
}

func (s *Server) setShellThemeCookieWithEmbed(w http.ResponseWriter, r *http.Request, theme string, crossSiteEmbed bool) {
	clean := auth.NormalizeTheme(theme)
	if clean == "" {
		return
	}
	secure := auth.IsHTTPSRequest(r, s.cfg.TrustProxy) && !s.cfg.InsecureCookie
	sameSite := http.SameSiteLaxMode
	partitioned := false
	if crossSiteEmbed && auth.IsHTTPSRequest(r, s.cfg.TrustProxy) {
		secure = true
		sameSite = http.SameSiteNoneMode
		partitioned = true
	}
	http.SetCookie(w, &http.Cookie{
		Name:        ShellThemeCookieName,
		Value:       clean,
		Path:        "/",
		MaxAge:      int(s.cfg.SessionTTL.Seconds()),
		HttpOnly:    false,
		Secure:      secure,
		SameSite:    sameSite,
		Partitioned: partitioned,
	})
}

func resolveEffectiveShellLang(r *http.Request, bodyLang string) string {
	if c, err := r.Cookie(ShellLangCookieName); err == nil {
		if clean := sanitizeShellLang(c.Value); clean != "" {
			return clean
		}
	}
	if clean := sanitizeShellLang(bodyLang); clean != "" {
		return clean
	}
	return ""
}

func resolveEffectiveShellTheme(r *http.Request, bodyTheme string) string {
	if r != nil {
		if c, err := r.Cookie(ShellThemeCookieName); err == nil {
			if clean := auth.NormalizeTheme(c.Value); clean != "" {
				return clean
			}
		}
	}
	if clean := auth.NormalizeTheme(bodyTheme); clean != "" {
		return clean
	}
	return ""
}

func (s *Server) handleShellTabsOpen(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	claims, err := s.verifyBrowserSession(w, r)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "session_required"})
		return
	}
	if !verifyShellMutationRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "csrf_required"})
		return
	}
	rt, err := s.runtimeForSession(claims)
	if err != nil || rt.tabs == nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "tab_controller_unavailable"})
		return
	}

	var body struct {
		TabID     string `json:"tabId"`
		URL       string `json:"url"`
		Lang      string `json:"lang"`
		Theme     string `json:"theme"`
		FromPopup bool   `json:"fromPopup,omitempty"`
	}
	if err := decodeJSONBody(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json"})
		return
	}

	pol := s.effectivePolicy(rt.id.Namespace)
	var cleanURL string
	if raw := strings.TrimSpace(body.URL); raw != "" {
		if canon, ok := cdp.CanonicalizeInternalShellURL(raw); ok {
			cleanURL = canon
		} else {
			cleanURL, err = cdp.ValidateTargetURL(raw, pol.AllowPrivateURLs)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_target_url", "message": err.Error()})
				return
			}
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.WakingTimeout+15*time.Second)
	defer cancel()

	effectiveLang := resolveEffectiveShellLang(r, body.Lang)
	effectiveTheme := resolveEffectiveShellTheme(r, body.Theme)
	info, err := rt.tabs.OpenOrAttachWithFullOptions(ctx, body.TabID, cleanURL, effectiveLang, effectiveTheme, body.FromPopup)
	if err != nil {
		var capErr *lifecycle.CapacityReachedError
		if errors.As(err, &capErr) {
			writeCapacityError(w, capErr)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "tab_open_failed", "message": err.Error()})
		return
	}
	metrics, _ := rt.tabs.MeasureViewportMetrics(ctx, info.ID, false)
	rt.mgr.TouchHTTP()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"tabId":             info.ID,
		"url":               info.URL,
		"title":             cdp.StripInternalFocusTitleTag(info.Title),
		"faviconVer":        computeFaviconVersion(info.FaviconURL, info.URL),
		"singleTabMode":     pol.SingleTabMode,
		"chromeTopBarPx":    metrics.TopBarHeight,
		"chromeOuterHeight": metrics.OuterHeight,
		"chromeInnerHeight": metrics.InnerHeight,
	})
}

func (s *Server) handleShellTabSubroute(w http.ResponseWriter, r *http.Request) {
	claims, err := s.verifyBrowserSession(w, r)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "session_required"})
		return
	}
	rt, err := s.runtimeForSession(claims)
	if err != nil || rt.tabs == nil {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "tab_controller_unavailable"})
		return
	}

	trimmedRest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/shell/api/tabs/"), "/")
	if trimmedRest == "" && r.Method == http.MethodPost {
		s.handleShellTabsOpen(w, r)
		return
	}
	parts := strings.Split(trimmedRest, "/")
	if len(parts) != 2 {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}
	tabID, action := parts[0], parts[1]

	switch action {
	case "state":
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		info, metrics, err := rt.tabs.TabState(ctx, tabID)
		if err != nil {
			if errors.Is(err, errShellTabNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "tab_not_found", "message": err.Error()})
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "state_failed", "message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                true,
			"tabId":             info.ID,
			"url":               info.URL,
			"title":             cdp.StripInternalFocusTitleTag(info.Title),
			"faviconVer":        computeFaviconVersion(info.FaviconURL, info.URL),
			"windowState":       metrics.WindowState,
			"chromeTopBarPx":    metrics.TopBarHeight,
			"chromeOuterHeight": metrics.OuterHeight,
			"chromeInnerHeight": metrics.InnerHeight,
		})
	case "events":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		s.handleShellTabEvents(w, r, rt, tabID)
	case "favicon":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		s.handleShellTabFavicon(w, r, rt, tabID)
	case "activate":
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		if !verifyShellMutationRequest(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "csrf_required"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		info, err := rt.tabs.Activate(ctx, tabID)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "activate_failed", "message": err.Error()})
			return
		}
		metrics, _ := rt.tabs.MeasureViewportMetrics(ctx, info.ID, false)
		rt.mgr.TouchHTTP()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                true,
			"tabId":             info.ID,
			"url":               info.URL,
			"title":             cdp.StripInternalFocusTitleTag(info.Title),
			"faviconVer":        computeFaviconVersion(info.FaviconURL, info.URL),
			"chromeTopBarPx":    metrics.TopBarHeight,
			"chromeOuterHeight": metrics.OuterHeight,
			"chromeInnerHeight": metrics.InnerHeight,
		})
	case "adopt-popup":
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		if !verifyShellMutationRequest(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "csrf_required"})
			return
		}
		var body struct {
			PopupTabID string `json:"popupTabId"`
		}
		if err := decodeJSONBody(r, &body); err != nil || strings.TrimSpace(body.PopupTabID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_popup_tab_id"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		info, err := rt.tabs.AdoptPopup(ctx, tabID, body.PopupTabID)
		if err != nil {
			if errors.Is(err, errShellTabNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "tab_not_found", "message": err.Error()})
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "adopt_popup_failed", "message": err.Error()})
			return
		}
		metrics, _ := rt.tabs.MeasureViewportMetrics(ctx, info.ID, false)
		rt.mgr.TouchHTTP()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                true,
			"tabId":             info.ID,
			"url":               info.URL,
			"title":             cdp.StripInternalFocusTitleTag(info.Title),
			"faviconVer":        computeFaviconVersion(info.FaviconURL, info.URL),
			"chromeTopBarPx":    metrics.TopBarHeight,
			"chromeOuterHeight": metrics.OuterHeight,
			"chromeInnerHeight": metrics.InnerHeight,
		})
	case "switch-back":
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		if !verifyShellMutationRequest(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "csrf_required"})
			return
		}
		var body struct {
			CloseTabID string `json:"closeTabId"`
		}
		if err := decodeOptionalControlBody(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		info, err := rt.tabs.SwitchBackFromPopup(ctx, tabID, body.CloseTabID)
		if err != nil {
			if errors.Is(err, errShellTabNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "tab_not_found", "message": err.Error()})
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "switch_back_failed", "message": err.Error()})
			return
		}
		metrics, _ := rt.tabs.MeasureViewportMetrics(ctx, info.ID, false)
		rt.mgr.TouchHTTP()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                true,
			"tabId":             info.ID,
			"url":               info.URL,
			"title":             cdp.StripInternalFocusTitleTag(info.Title),
			"faviconVer":        computeFaviconVersion(info.FaviconURL, info.URL),
			"chromeTopBarPx":    metrics.TopBarHeight,
			"chromeOuterHeight": metrics.OuterHeight,
			"chromeInnerHeight": metrics.InnerHeight,
		})
	case "detach":
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if origin != "" {
			if u, err := url.Parse(origin); err != nil || !strings.EqualFold(u.Host, r.Host) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "origin_mismatch"})
				return
			}
		}
		var detachBody struct {
			RelatedTabIDs []string `json:"relatedTabIds"`
		}
		if err := decodeJSONObject(r, &detachBody, 16<<10); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json"})
			return
		}
		rt.tabs.Detach(tabID, detachBody.RelatedTabIDs...)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case "navigate":
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		if !verifyShellMutationRequest(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "csrf_required"})
			return
		}
		var body struct {
			URL   string `json:"url"`
			Lang  string `json:"lang"`
			Theme string `json:"theme"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json"})
			return
		}
		pol := s.effectivePolicy(rt.id.Namespace)
		cleanURL := strings.TrimSpace(body.URL)
		if canon, ok := cdp.CanonicalizeInternalShellURL(cleanURL); ok {
			cleanURL = canon
		} else {
			cleanURL, err = cdp.ValidateTargetURL(cleanURL, pol.AllowPrivateURLs)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_target_url", "message": err.Error()})
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		effectiveLang := resolveEffectiveShellLang(r, body.Lang)
		effectiveTheme := resolveEffectiveShellTheme(r, body.Theme)
		if err := rt.tabs.NavigateWithOptions(ctx, tabID, cleanURL, effectiveLang, effectiveTheme); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "navigate_failed", "message": err.Error()})
			return
		}
		rt.mgr.TouchHTTP()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "url": cleanURL})
	case "history":
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		if !verifyShellMutationRequest(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "csrf_required"})
			return
		}
		var body struct {
			Delta int `json:"delta"`
		}
		if err := decodeJSONBody(r, &body); err != nil || body.Delta == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_delta"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := rt.tabs.History(ctx, tabID, body.Delta); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "history_failed", "message": err.Error()})
			return
		}
		rt.mgr.TouchHTTP()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case "reload":
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		if !verifyShellMutationRequest(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "csrf_required"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := rt.tabs.Reload(ctx, tabID); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "reload_failed", "message": err.Error()})
			return
		}
		rt.mgr.TouchHTTP()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
	}
}

func (s *Server) handleShellTabEvents(w http.ResponseWriter, r *http.Request, rt *workspaceRuntime, tabID string) {
	w.Header().Set("Cache-Control", "no-cache, no-store")
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	m, hasMetrics := rt.tabs.MeasureViewportMetrics(r.Context(), tabID, false)
	initial, initialState, ch, unsub := rt.tabs.SubscribeWithMetrics(tabID, m, hasMetrics)
	defer unsub()

	writeTabSSE(w, initial)
	if initialState != nil {
		writeTabSSE(w, *initialState)
	}
	flusher.Flush()

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			_, _ = io.WriteString(w, ": ping\n\n")
			flusher.Flush()
		case ev := <-ch:
			writeTabSSE(w, ev)
			flusher.Flush()
		}
	}
}

func writeTabSSE(w io.Writer, ev tabSSEEvent) {
	data, _ := json.Marshal(ev)
	evType := ev.Type
	if evType == "" {
		evType = "message"
	}
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evType, data)
}

func (s *Server) handleShellTabFavicon(w http.ResponseWriter, r *http.Request, rt *workspaceRuntime, tabID string) {
	pageURL, faviconURL, ok := rt.tabs.GetTabMeta(tabID)
	if (!ok || faviconURL == "") && rt.tabs.available() && rt.mgr.State() == lifecycle.StateReady {
		listCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		pages, err := rt.tabs.ctrl.ListTabs(listCtx)
		cancel()
		if err == nil {
			for _, p := range pages {
				if p.ID == tabID {
					pageURL = p.URL
					faviconURL = p.FaviconURL
					break
				}
			}
		}
	}

	rawSource := strings.TrimSpace(faviconURL)
	if rawSource == "" {
		if u, err := url.Parse(strings.TrimSpace(pageURL)); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			rawSource = u.Scheme + "://" + u.Host + "/favicon.ico"
		}
	}

	if rawSource == "" {
		writeFaviconBytes(w, r.Method == http.MethodHead, "image/svg+xml", web.BrandLogoSVG(), false)
		return
	}

	if strings.HasPrefix(strings.ToLower(rawSource), "data:") {
		ct, body, err := decodeSafeImageDataURI(rawSource)
		if err == nil && len(body) > 0 {
			writeFaviconBytes(w, r.Method == http.MethodHead, ct, body, true)
			return
		}
		writeFaviconBytes(w, r.Method == http.MethodHead, "image/svg+xml", web.BrandLogoSVG(), false)
		return
	}

	pol := s.effectivePolicy(rt.id.Namespace)
	ct, body, err := rt.tabs.fetchFaviconCached(r.Context(), rawSource, pol.AllowPrivateURLs)
	if err != nil || len(body) == 0 {
		writeFaviconBytes(w, r.Method == http.MethodHead, "image/svg+xml", web.BrandLogoSVG(), false)
		return
	}
	writeFaviconBytes(w, r.Method == http.MethodHead, ct, body, true)
}

func writeFaviconBytes(w http.ResponseWriter, headOnly bool, contentType string, body []byte, cacheable bool) {
	if strings.Contains(strings.ToLower(contentType), "svg") {
		w.Header().Set("Content-Security-Policy", "sandbox")
	}
	w.Header().Set("Content-Type", contentType)
	if cacheable {
		w.Header().Set("Cache-Control", "private, max-age=1800")
	} else {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.WriteHeader(http.StatusOK)
	if !headOnly {
		_, _ = w.Write(body)
	}
}

func decodeSafeImageDataURI(raw string) (string, []byte, error) {
	comma := strings.IndexByte(raw, ',')
	if comma <= 5 || comma >= len(raw)-1 {
		return "", nil, errors.New("malformed data uri")
	}
	meta := raw[5:comma]
	payload := raw[comma+1:]
	isBase64 := false
	mimePart := meta
	if idx := strings.IndexByte(meta, ';'); idx >= 0 {
		mimePart = strings.TrimSpace(meta[:idx])
		if strings.Contains(strings.ToLower(meta[idx+1:]), "base64") {
			isBase64 = true
		}
	}
	ct := normalizeImageContentType(mimePart, nil)
	if ct == "" {
		return "", nil, errors.New("unsupported data uri mime")
	}
	var body []byte
	var err error
	if isBase64 {
		if len(payload) > (maxFaviconBytes*4)/3+16 {
			return "", nil, errors.New("data uri too large")
		}
		body, err = base64.StdEncoding.DecodeString(payload)
	} else {
		if len(payload) > maxFaviconBytes*3 {
			return "", nil, errors.New("data uri too large")
		}
		unesc, uErr := url.PathUnescape(payload)
		if uErr != nil {
			return "", nil, uErr
		}
		body = []byte(unesc)
	}
	if err != nil || len(body) == 0 || len(body) > maxFaviconBytes {
		return "", nil, errors.New("invalid data uri payload")
	}
	return ct, body, nil
}

func (r *tabRegistry) fetchFaviconCached(ctx context.Context, rawURL string, allowPrivate bool) (string, []byte, error) {
	cleanURL, err := cdp.ValidateTargetURL(rawURL, allowPrivate)
	if err != nil {
		return "", nil, err
	}

	now := time.Now()
	r.favMu.Lock()
	if entry, ok := r.favCache[cleanURL]; ok && now.Before(entry.expiresAt) {
		r.favMu.Unlock()
		return entry.contentType, entry.body, nil
	}
	r.favMu.Unlock()

	cli := r.favClient
	if allowPrivate && isPrivateHostURL(cleanURL) {
		cli = r.favLANCli
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cleanURL, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Accept", "image/avif,image/webp,image/png,image/svg+xml,image/x-icon,image/*;q=0.8")
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36")

	resp, err := cli.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("favicon HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFaviconBytes+1))
	if err != nil {
		return "", nil, err
	}
	if len(body) == 0 || len(body) > maxFaviconBytes {
		return "", nil, errors.New("favicon empty or too large")
	}

	ct := normalizeImageContentType(resp.Header.Get("Content-Type"), body)
	if ct == "" {
		return "", nil, errors.New("non-image favicon response")
	}

	r.favMu.Lock()
	if len(r.favCache) >= faviconCacheMaxEntries {
		for k, v := range r.favCache {
			if now.After(v.expiresAt) || len(r.favCache) >= faviconCacheMaxEntries {
				delete(r.favCache, k)
				if len(r.favCache) < faviconCacheMaxEntries {
					break
				}
			}
		}
	}
	r.favCache[cleanURL] = cachedFavicon{
		contentType: ct,
		body:        body,
		expiresAt:   now.Add(faviconCacheTTL),
	}
	r.favMu.Unlock()
	return ct, body, nil
}

func isPrivateHostURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".lan") || strings.HasSuffix(host, ".internal") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsPrivate() || ip.IsLoopback()
	}
	return false
}

func normalizeImageContentType(headerCT string, body []byte) string {
	ct := strings.ToLower(strings.TrimSpace(strings.Split(headerCT, ";")[0]))
	switch ct {
	case "image/png", "image/jpeg", "image/jpg", "image/gif", "image/webp", "image/avif",
		"image/x-icon", "image/vnd.microsoft.icon", "image/svg+xml":
		if ct == "image/jpg" {
			return "image/jpeg"
		}
		return ct
	}
	if len(body) == 0 {
		return ""
	}
	trimmed := bytes.TrimSpace(body)
	if bytes.HasPrefix(trimmed, []byte("<svg")) || (bytes.HasPrefix(trimmed, []byte("<?xml")) && bytes.Contains(trimmed[:min(len(trimmed), 256)], []byte("<svg"))) {
		return "image/svg+xml"
	}
	if len(body) >= 4 && body[0] == 0x00 && body[1] == 0x00 && (body[2] == 0x01 || body[2] == 0x02) && body[3] == 0x00 {
		return "image/x-icon"
	}
	detected := strings.ToLower(http.DetectContentType(body))
	if strings.HasPrefix(detected, "image/") {
		return detected
	}
	return ""
}
