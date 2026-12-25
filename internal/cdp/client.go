package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultAsyncCommitWait is the default maximum wait duration for Page.navigate RPC confirmation when OpenOptions.Async is true.
const DefaultAsyncCommitWait = 2500 * time.Millisecond

// OpenOptions controls in-place tab reuse and bounded asynchronous Page.navigate waiting.
type OpenOptions struct {
	InPlace    bool          // 优先复用当前已有的活动 page 标签页原位导航（保持前进/后退历史栈连续，不堆叠多余标签页）
	Async      bool          // 发送 Page.navigate 后最多等待 CommitWait（默认 2500ms）；若超时仍未 commit，视为慢站点/故障站点已在浏览器中开始加载，不作为错误返回
	CommitWait time.Duration // Async 为 true 时的最大等待时长（<=0 时默认 2500ms）
}

// Navigator abstracts CDP navigation and graceful browser close operations for lifecycle management.
type Navigator interface {
	Navigate(ctx context.Context, targetURL string) error
	CloseBrowser(ctx context.Context) error
}

// OptionsNavigator is an optional capability on Navigator / Inspector implementations supporting OpenOptions.
type OptionsNavigator interface {
	NavigateWithOptions(ctx context.Context, targetURL string, opts OpenOptions) error
}

// Inspector extends Navigator with open-API tab listing, diagnostic probing, and viewport chrome metrics.
type Inspector interface {
	Navigator
	ListTabs(ctx context.Context) ([]TabInfo, error)
	Probe(ctx context.Context, opts ProbeOptions) (*ProbeResult, error)
	GetViewportChromeMetrics(ctx context.Context, targetID string) (ViewportChromeMetrics, error)
	EnsureNonFullscreenMaximized(ctx context.Context, targetID string) error
}

// WindowBounds reports Chrome outer window dimensions and state via Browser.getWindowForTarget
// without touching any Page renderer process.
type WindowBounds struct {
	WindowID    int    `json:"windowId"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	WindowState string `json:"windowState"`
}

// WindowBoundsInspector is an optional capability on Inspector / TabController implementations
// for lightweight Browser-only window bounds checks without Page.getLayoutMetrics overhead.
type WindowBoundsInspector interface {
	GetWindowBounds(ctx context.Context, targetID string) (WindowBounds, error)
}

// EmulationProvider is an optional capability on Inspector / TabController implementations
// exposing the persistent Browser-level CDP EmulationController for a workspace.
type EmulationProvider interface {
	Emulation() *EmulationController
}

// DeviceProfileController abstracts workspace-level device profile + language emulation synchronization
// so both real *cdp.Client and unit-test mocks can participate in POST /shell/api/device.
type DeviceProfileController interface {
	ApplyDeviceEmulation(ctx context.Context, profile DeviceProfile, lang string) (changed bool, err error)
	IsDeviceEmulationSynced(profile DeviceProfile, lang string) bool
	SetDesiredDeviceEmulationOffline(profile DeviceProfile, lang string)
}

// BrowserVersion holds metadata returned by Chrome's /json/version endpoint.
type BrowserVersion struct {
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	Browser              string `json:"Browser"`
	UserAgent            string `json:"User-Agent"`
}

// TabController extends Inspector with per-tab lifecycle controls used by the immersive shell.
type TabController interface {
	Inspector
	CreateTab(ctx context.Context, targetURL string) (TabInfo, error)
	ActivateTab(ctx context.Context, tabID string) error
	CloseTab(ctx context.Context, tabID string) error
	NavigateTab(ctx context.Context, tabID, targetURL string) error
	ApplyTabLanguage(ctx context.Context, tabID, lang string) error
	ApplyTabTheme(ctx context.Context, tabID, theme string) error
	HistoryDelta(ctx context.Context, tabID string, delta int) error
	ReloadTab(ctx context.Context, tabID string) error
	EnsureWindowFullscreen(ctx context.Context, tabID string, fullscreen bool) error
}

// TabInfo is a sanitized browser tab summary that omits internal DevTools WebSocket URLs.
type TabInfo struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	URL        string `json:"url"`
	FaviconURL string `json:"faviconUrl,omitempty"`
}

// ViewportChromeMetrics reports live Chrome window bounds and page visual viewport height
// used by the immersive shell to pixel-crop Chrome's top UI bar without native fullscreen.
type ViewportChromeMetrics struct {
	WindowState  string `json:"windowState"`  // "maximized" | "normal" | "fullscreen" | ...
	OuterHeight  int    `json:"outerHeight"`  // Browser.getWindowForTarget bounds.height
	InnerHeight  int    `json:"innerHeight"`  // Page.getLayoutMetrics cssVisualViewport.clientHeight
	TopBarHeight int    `json:"topBarHeight"` // max(0, OuterHeight - InnerHeight); 0 when fullscreen
}

// Client interacts with Chrome DevTools Protocol over 127.0.0.1:9222 or cross-container <containerName>:9223.
type Client struct {
	addr         string
	allowPrivate atomic.Bool
	resolver     HostResolver
	dialFn       DialContextFunc
	httpClient   *http.Client

	browserWSMu  sync.Mutex
	browserWS    *wsConn
	browserRPCID int

	emulMu sync.Mutex
	emul   *EmulationController

	gatesMu sync.Mutex
	gates   map[string]*tabMediaGateSession
	gateSeq atomic.Uint64

	appLinkMu sync.Mutex
	appLinks  *AppLinkBridge

	singleTabMu    sync.Mutex
	singleTabGuard *SingleTabGuard

	ephemeralCtxMu sync.RWMutex
	ephemeralCtxs  map[string]struct{}

	telemetryMu sync.Mutex
	telemetry   *TelemetryCollector

	launcherMu    sync.RWMutex
	launcherAddr  string
	launcherToken string
}

// NewClient constructs a CDP client for addr (e.g. "127.0.0.1:9222" or "ange-chrome-u-xxx:9223").
func NewClient(addr string, allowPrivate bool) *Client {
	return NewClientWithDialer(addr, allowPrivate, nil)
}

// NewClientWithDialer constructs a CDP client with an optional custom dialer (nil uses standard net.Dialer).
func NewClientWithDialer(addr string, allowPrivate bool, dialFn DialContextFunc) *Client {
	c := &Client{
		addr:   strings.TrimSpace(addr),
		dialFn: dialFn,
		httpClient: &http.Client{
			Transport: &http.Transport{
				DialContext:     dialFn,
				MaxIdleConns:    4,
				IdleConnTimeout: 30 * time.Second,
			},
			Timeout: 5 * time.Second,
		},
	}
	c.allowPrivate.Store(allowPrivate)
	return c
}

// Addr returns the configured CDP target TCP address.
func (c *Client) Addr() string {
	return c.addr
}

// SetAllowPrivate atomically hot-updates whether private/LAN destination URLs are permitted.
func (c *Client) SetAllowPrivate(allow bool) {
	c.allowPrivate.Store(allow)
}

// AllowPrivate reports whether private/LAN destination URLs are currently permitted.
func (c *Client) AllowPrivate() bool {
	return c.allowPrivate.Load()
}

// SetResolver overrides optional DNS resolution during URL validation.
func (c *Client) SetResolver(r HostResolver) {
	c.resolver = r
}

// newCDPRequest builds an HTTP request targeting c.addr while explicitly forcing Host: 127.0.0.1:9222.
func (c *Client) newCDPRequest(ctx context.Context, method, pathAndQuery string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://"+c.addr+pathAndQuery, nil)
	if err != nil {
		return nil, err
	}
	req.Host = CDPLoopbackHost
	return req, nil
}

// dialCDPWS dials c.addr directly (rewriting Chrome's ws://127.0.0.1:9222/... target host) while sending Host: 127.0.0.1:9222.
func (c *Client) dialCDPWS(ctx context.Context, rawWSURL string) (*wsConn, error) {
	return dialWSWithTarget(ctx, rawWSURL, c.addr, CDPLoopbackHost, c.dialFn)
}

// Emulation returns the workspace's persistent Browser-level CDP EmulationController, creating it lazily.
func (c *Client) Emulation() *EmulationController {
	c.emulMu.Lock()
	defer c.emulMu.Unlock()
	if c.emul == nil {
		c.emul = NewEmulationController(c)
	}
	return c.emul
}

func (c *Client) existingEmulation() *EmulationController {
	c.emulMu.Lock()
	em := c.emul
	c.emulMu.Unlock()
	return em
}

// AppLinks returns the workspace's persistent Browser-level AppLinkBridge, creating it lazily.
func (c *Client) AppLinks() *AppLinkBridge {
	c.appLinkMu.Lock()
	defer c.appLinkMu.Unlock()
	if c.appLinks == nil {
		c.appLinks = NewAppLinkBridge(c)
	}
	return c.appLinks
}

func (c *Client) existingAppLinks() *AppLinkBridge {
	c.appLinkMu.Lock()
	ab := c.appLinks
	c.appLinkMu.Unlock()
	return ab
}

// Telemetry returns the workspace's persistent Browser-level TelemetryCollector, creating it lazily.
func (c *Client) Telemetry() *TelemetryCollector {
	c.telemetryMu.Lock()
	defer c.telemetryMu.Unlock()
	if c.telemetry == nil {
		c.telemetry = NewTelemetryCollector(c)
	}
	return c.telemetry
}

// ExistingTelemetry returns the TelemetryCollector if one has already been initialized, without allocating.
func (c *Client) ExistingTelemetry() *TelemetryCollector {
	c.telemetryMu.Lock()
	tc := c.telemetry
	c.telemetryMu.Unlock()
	return tc
}

// EnableAppLinkIntercept activates pure-navigation target="_blank" link interception in immersive app-window mode.
func (c *Client) EnableAppLinkIntercept(ctx context.Context, onOpenURL func(sourceTabID, targetURL string)) error {
	if c.IsSingleTabGuardActive() {
		return nil
	}
	return c.AppLinks().Enable(ctx, onOpenURL)
}

// DisableAppLinkIntercept revokes target="_blank" link interception and closes its persistent CDP session.
func (c *Client) DisableAppLinkIntercept() {
	if ab := c.existingAppLinks(); ab != nil {
		ab.Disable()
	}
}

// SingleTabGuard returns the workspace's persistent Browser-level SingleTabGuard, creating it lazily.
func (c *Client) SingleTabGuard() *SingleTabGuard {
	c.singleTabMu.Lock()
	defer c.singleTabMu.Unlock()
	if c.singleTabGuard == nil {
		c.singleTabGuard = NewSingleTabGuard(c)
	}
	return c.singleTabGuard
}

func (c *Client) existingSingleTabGuard() *SingleTabGuard {
	c.singleTabMu.Lock()
	sg := c.singleTabGuard
	c.singleTabMu.Unlock()
	return sg
}

// EnableSingleTabGuard disables AppLinkBridge (mutual exclusion) and activates strict Single-Tab Mode on the workspace.
func (c *Client) EnableSingleTabGuard(ctx context.Context, preferredPrimaryTabID string) error {
	c.DisableAppLinkIntercept()
	return c.SingleTabGuard().Enable(ctx, preferredPrimaryTabID)
}

// DisableSingleTabGuard disarms SingleTabInterceptScript and stops Browser-level single-tab enforcement.
func (c *Client) DisableSingleTabGuard() {
	if sg := c.existingSingleTabGuard(); sg != nil {
		sg.Disable()
	}
}

// IsSingleTabGuardActive reports whether strict Single-Tab Mode is currently enabled and active on this client.
func (c *Client) IsSingleTabGuardActive() bool {
	sg := c.existingSingleTabGuard()
	return sg != nil && sg.isEnabled()
}

// SetSingleTabPrimaryTarget updates the protected unique primary tab ID on the SingleTabGuard if present.
func (c *Client) SetSingleTabPrimaryTarget(tabID string) {
	if sg := c.existingSingleTabGuard(); sg != nil {
		sg.SetPrimaryTarget(tabID)
	}
}

// SingleTabPrimaryTarget returns the protected unique primary tab ID when SingleTabGuard is present.
func (c *Client) SingleTabPrimaryTarget() string {
	if sg := c.existingSingleTabGuard(); sg != nil {
		return sg.PrimaryTarget()
	}
	return ""
}

// BeginManagedSingleTabTransition pauses SingleTabGuard auto-closing during internal tab replacement/self-healing.
func (c *Client) BeginManagedSingleTabTransition(ttl time.Duration) func() {
	if sg := c.existingSingleTabGuard(); sg != nil {
		return sg.BeginManagedTransition(ttl)
	}
	return func() {}
}

// AllowTemporarySingleTabTarget exempts a specific temporary targetID from SingleTabGuard closure for ttl.
func (c *Client) AllowTemporarySingleTabTarget(targetID string, ttl time.Duration) {
	if sg := c.existingSingleTabGuard(); sg != nil {
		sg.AllowTemporaryTarget(targetID, ttl)
	}
}

func (c *Client) registerEphemeralBrowserContext(ctxID string) {
	cid := strings.TrimSpace(ctxID)
	if cid == "" {
		return
	}
	c.ephemeralCtxMu.Lock()
	if c.ephemeralCtxs == nil {
		c.ephemeralCtxs = make(map[string]struct{})
	}
	c.ephemeralCtxs[cid] = struct{}{}
	c.ephemeralCtxMu.Unlock()
}

func (c *Client) unregisterEphemeralBrowserContext(ctxID string) {
	cid := strings.TrimSpace(ctxID)
	if cid == "" {
		return
	}
	c.ephemeralCtxMu.Lock()
	delete(c.ephemeralCtxs, cid)
	c.ephemeralCtxMu.Unlock()
}

func (c *Client) isEphemeralBrowserContext(ctxID string) bool {
	cid := strings.TrimSpace(ctxID)
	if cid == "" {
		return false
	}
	c.ephemeralCtxMu.RLock()
	_, ok := c.ephemeralCtxs[cid]
	c.ephemeralCtxMu.RUnlock()
	return ok
}

// ApplyDeviceEmulation reconciles the persistent Browser-level CDP session to (profile, lang).
func (c *Client) ApplyDeviceEmulation(ctx context.Context, profile DeviceProfile, lang string) (bool, error) {
	if profile == DeviceProfileDesktop && strings.TrimSpace(lang) == "" {
		em := c.existingEmulation()
		if em == nil {
			return false, nil
		}
		return em.Apply(ctx, profile, lang)
	}
	return c.Emulation().Apply(ctx, profile, lang)
}

// IsDeviceEmulationSynced reports whether the workspace CDP emulation is already synced to (profile, lang).
func (c *Client) IsDeviceEmulationSynced(profile DeviceProfile, lang string) bool {
	em := c.existingEmulation()
	if em == nil {
		norm, ok := NormalizeDeviceProfile(string(profile))
		if !ok {
			norm = DeviceProfileDesktop
		}
		return norm == DeviceProfileDesktop && strings.TrimSpace(lang) == ""
	}
	return em.IsSynced(profile, lang)
}

// SetDesiredDeviceEmulationOffline stores desired (profile, lang) without opening a CDP socket while sleeping/waking.
func (c *Client) SetDesiredDeviceEmulationOffline(profile DeviceProfile, lang string) {
	if profile == DeviceProfileDesktop && strings.TrimSpace(lang) == "" {
		if em := c.existingEmulation(); em != nil {
			em.SetDesiredOffline(profile, lang)
		}
		return
	}
	c.Emulation().SetDesiredOffline(profile, lang)
}

// Close releases any cached persistent Browser-level CDP WebSocket connection, active tab media gates, AppLinkBridge, and EmulationController.
func (c *Client) Close() error {
	c.closeAllMediaGates()
	if tc := c.ExistingTelemetry(); tc != nil {
		tc.StopAndRelease()
	}
	if sg := c.existingSingleTabGuard(); sg != nil {
		sg.Close()
	}
	if ab := c.existingAppLinks(); ab != nil {
		ab.Close()
	}
	if em := c.existingEmulation(); em != nil {
		em.Close()
	}
	c.browserWSMu.Lock()
	defer c.browserWSMu.Unlock()
	c.closeBrowserWSLocked()
	return nil
}

func (c *Client) closeBrowserWSLocked() {
	if c.browserWS != nil {
		_ = c.browserWS.writeFrame(0x8, nil)
		_ = c.browserWS.Close()
		c.browserWS = nil
	}
}

// callBrowserRPC executes a Browser-domain CDP JSON-RPC command over a reusable persistent Browser WebSocket,
// transparently reconnecting once if a previously cached socket was closed by Chrome or container restart.
func (c *Client) callBrowserRPC(ctx context.Context, method string, params any, resultDst any) error {
	c.browserWSMu.Lock()
	defer c.browserWSMu.Unlock()

	for attempt := 0; attempt < 2; attempt++ {
		reused := c.browserWS != nil
		if c.browserWS == nil {
			wsURL, err := c.browserWSURL(ctx)
			if err != nil {
				return err
			}
			ws, err := c.dialCDPWS(ctx, wsURL)
			if err != nil {
				return err
			}
			c.browserWS = ws
		}

		if dl, ok := ctx.Deadline(); ok {
			_ = c.browserWS.setDeadline(dl)
		} else {
			_ = c.browserWS.setDeadline(time.Now().Add(3 * time.Second))
		}

		if c.browserRPCID >= 1_000_000_000 {
			c.browserRPCID = 0
		}
		c.browserRPCID++
		err := c.browserWS.callRPCWithEvents(c.browserRPCID, method, params, resultDst, nil)
		if err == nil {
			_ = c.browserWS.setDeadline(time.Time{})
			return nil
		}
		// Preserve healthy socket when Chrome returns a well-formed JSON-RPC error response (e.g. target closed).
		if strings.HasPrefix(err.Error(), "cdp "+method+" error (") {
			_ = c.browserWS.setDeadline(time.Time{})
			return err
		}
		c.closeBrowserWSLocked()
		if !reused || ctx.Err() != nil {
			return err
		}
	}
	return errors.New("cdp browser rpc retry exhausted")
}

type cdpTarget struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	FaviconURL           string `json:"faviconUrl"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// ListTabs returns sanitized type=="page" browser tabs without exposing webSocketDebuggerUrl.
func (c *Client) ListTabs(ctx context.Context) ([]TabInfo, error) {
	pages, err := c.listPages(ctx)
	if err != nil {
		return nil, err
	}
	tabs := make([]TabInfo, 0, len(pages))
	for _, p := range pages {
		tabs = append(tabs, TabInfo{
			ID:         p.ID,
			Title:      StripInternalFocusTitleTag(p.Title),
			URL:        p.URL,
			FaviconURL: p.FaviconURL,
		})
	}
	return tabs, nil
}

func (c *Client) validateAndResolveNavigateTarget(ctx context.Context, targetURL string) (string, error) {
	var (
		cleanURL string
		err      error
	)
	if canon, ok := CanonicalizeInternalShellURL(targetURL); ok {
		cleanURL = canon
	} else {
		cleanURL, err = ValidateTargetURLWithResolver(ctx, targetURL, c.AllowPrivate(), c.resolver)
		if err != nil {
			return "", err
		}
	}

	if extID, ok := ParseChromeExtensionOptionsTarget(cleanURL); ok && c.HasAppLauncher() {
		cleanURL = c.resolveExtensionOptionsTarget(ctx, extID)
	}
	return cleanURL, nil
}

// Navigate validates targetURL and opens it inside Chrome, reusing a single initial blank/newtab page
// in-place via Page.navigate + Page.bringToFront, or opening a new tab via PUT /json/new (with GET fallback on 405).
// When strict Single-Tab Mode is active, Navigate always reuses the primary tab in-place.
func (c *Client) Navigate(ctx context.Context, targetURL string) error {
	if c.IsSingleTabGuardActive() {
		return c.NavigateWithOptions(ctx, targetURL, OpenOptions{InPlace: true})
	}
	cleanURL, err := c.validateAndResolveNavigateTarget(ctx, targetURL)
	if err != nil {
		return err
	}

	pages, err := c.listPages(ctx)
	if err == nil && len(pages) == 1 && isReusableInitialURL(pages[0].URL) && pages[0].WebSocketDebuggerURL != "" {
		if err := c.navigateViaWS(ctx, pages[0].WebSocketDebuggerURL, cleanURL); err == nil {
			return nil
		}
	}

	return c.openNewTab(ctx, cleanURL)
}

// NavigateWithOptions validates targetURL and navigates inside Chrome with optional in-place tab reuse
// and bounded asynchronous Page.navigate commit waiting so slow/blackholed sites never trigger 502 timeouts.
func (c *Client) NavigateWithOptions(ctx context.Context, targetURL string, opts OpenOptions) error {
	if c.IsSingleTabGuardActive() {
		opts.InPlace = true
	}
	cleanURL, err := c.validateAndResolveNavigateTarget(ctx, targetURL)
	if err != nil {
		return err
	}

	var pageWSURL string
	pages, listErr := c.listPages(ctx)
	if listErr == nil {
		if opts.InPlace && len(pages) > 0 {
			if chosen := selectReloadPageTarget(pages, c.SingleTabPrimaryTarget()); chosen != nil {
				pageWSURL = strings.TrimSpace(chosen.WebSocketDebuggerURL)
			}
			if pageWSURL == "" {
				for _, p := range pages {
					if wsURL := strings.TrimSpace(p.WebSocketDebuggerURL); wsURL != "" {
						pageWSURL = wsURL
						break
					}
				}
			}
		} else if len(pages) == 1 && isReusableInitialURL(pages[0].URL) {
			pageWSURL = strings.TrimSpace(pages[0].WebSocketDebuggerURL)
		}
	}

	var newBlankTabID string
	if pageWSURL == "" {
		if !opts.Async {
			return c.openNewTab(ctx, cleanURL)
		}
		// Never append potentially stalling external cleanURL to /json/new?<url> in Async mode;
		// create an instant blank tab first, then dispatch Page.navigate over its DevTools WebSocket.
		newBlankTabID, pageWSURL, err = c.openBlankTabTarget(ctx)
		if err != nil {
			return err
		}
	}

	if err := c.navigateWithOptionsViaWS(ctx, pageWSURL, cleanURL, opts); err != nil {
		if isValidTabID(newBlankTabID) {
			closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = c.CloseTab(closeCtx, newBlankTabID)
			cancel()
		}
		return err
	}
	return nil
}

// resolveExtensionOptionsTarget polls the in-container launcher so newly enabled policy extensions
// finish installing before navigation, while keeping navigation on chrome://extensions/?options=<extID>
// (top-level CDP Page.navigate to chrome-extension://... detaches and closes the target on Chrome 159).
func (c *Client) resolveExtensionOptionsTarget(ctx context.Context, extID string) string {
	const (
		maxPolls  = 8
		pollDelay = 400 * time.Millisecond
	)
	optionsTarget := "chrome://extensions/?options=" + extID
	idFallback := "chrome://extensions/?id=" + extID
	for attempt := 0; attempt < maxPolls; attempt++ {
		rCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		resolved, installed, err := c.ResolveExtensionOptionsURL(rCtx, extID)
		cancel()
		if err == nil && installed && resolved != "" {
			if _, isIDFallback := ParseChromeExtensionsQueryID(resolved); isIDFallback {
				return idFallback
			}
			return optionsTarget
		}
		if attempt+1 < maxPolls {
			timer := time.NewTimer(pollDelay)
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

func (c *Client) listPages(ctx context.Context) ([]cdpTarget, error) {
	req, err := c.newCDPRequest(ctx, http.MethodGet, "/json/list")
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cdp /json/list returned HTTP %d", resp.StatusCode)
	}

	var all []cdpTarget
	if err := json.Unmarshal(body, &all); err != nil {
		return nil, err
	}
	pages := make([]cdpTarget, 0, len(all))
	for _, item := range all {
		if item.Type == "page" {
			pages = append(pages, item)
		}
	}
	return pages, nil
}

// BrowserVersion queries /json/version (using Host: 127.0.0.1:9222) for Browser version, User-Agent, and webSocketDebuggerUrl.
func (c *Client) BrowserVersion(ctx context.Context) (BrowserVersion, error) {
	req, err := c.newCDPRequest(ctx, http.MethodGet, "/json/version")
	if err != nil {
		return BrowserVersion{}, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return BrowserVersion{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	if err != nil {
		return BrowserVersion{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return BrowserVersion{}, fmt.Errorf("cdp /json/version returned HTTP %d", resp.StatusCode)
	}

	var ver BrowserVersion
	if err := json.Unmarshal(body, &ver); err != nil {
		return BrowserVersion{}, err
	}
	ver.Browser = strings.TrimSpace(ver.Browser)
	ver.UserAgent = strings.TrimSpace(ver.UserAgent)
	ver.WebSocketDebuggerURL = strings.TrimSpace(ver.WebSocketDebuggerURL)
	return ver, nil
}

func (c *Client) browserVersionInfo(ctx context.Context) (wsURL string, userAgent string, err error) {
	ver, err := c.BrowserVersion(ctx)
	if err != nil {
		return "", "", err
	}
	return ver.WebSocketDebuggerURL, ver.UserAgent, nil
}

func (c *Client) browserWSURL(ctx context.Context) (string, error) {
	wsURL, _, err := c.browserVersionInfo(ctx)
	if err != nil {
		return "", err
	}
	if wsURL == "" {
		return "", errors.New("cdp /json/version missing webSocketDebuggerUrl")
	}
	return wsURL, nil
}

func isReusableInitialURL(raw string) bool {
	u := strings.ToLower(strings.TrimSpace(raw))
	switch u {
	case "", "about:blank", "chrome://newtab", "chrome://newtab/",
		"chrome://new-tab-page", "chrome://new-tab-page/", "chrome://welcome", "chrome://welcome/":
		return true
	default:
		return false
	}
}

func (c *Client) navigateViaWS(ctx context.Context, wsURL string, targetURL string) error {
	ws, err := c.dialCDPWS(ctx, wsURL)
	if err != nil {
		return err
	}
	defer func() {
		_ = ws.writeFrame(0x8, nil)
		_ = ws.Close()
	}()

	if err := ws.callRPC(1, "Page.navigate", map[string]string{"url": targetURL}); err != nil {
		return err
	}
	_ = ws.callRPC(2, "Page.bringToFront", nil)
	return nil
}

func (c *Client) navigateWithOptionsViaWS(ctx context.Context, wsURL, targetURL string, opts OpenOptions) error {
	ws, err := c.dialCDPWS(ctx, wsURL)
	if err != nil {
		return err
	}
	defer func() {
		_ = ws.setDeadline(time.Now().Add(100 * time.Millisecond))
		_ = ws.writeFrame(0x8, nil)
		_ = ws.Close()
	}()

	if !opts.Async {
		_ = ws.callRPC(1, "Page.bringToFront", nil)
		return ws.callRPC(2, "Page.navigate", map[string]string{"url": targetURL})
	}

	// Keep Page.bringToFront strictly bounded so a hanging renderer never blocks Async navigation.
	// If bringToFront times out or errors on I/O, close the potentially desynchronized WS and open a fresh WS
	// directly for Page.navigate instead of aborting navigation with a 502.
	bringDL := time.Now().Add(500 * time.Millisecond)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(bringDL) {
		bringDL = ctxDL
	}
	_ = ws.setDeadline(bringDL)
	if bErr := ws.callRPC(1, "Page.bringToFront", nil); bErr != nil && !strings.HasPrefix(bErr.Error(), "cdp Page.bringToFront error (") {
		if ctx.Err() != nil {
			return bErr
		}
		_ = ws.Close()
		freshWS, dErr := c.dialCDPWS(ctx, wsURL)
		if dErr != nil {
			return dErr
		}
		ws = freshWS
	}

	commitWait := opts.CommitWait
	if commitWait <= 0 {
		commitWait = DefaultAsyncCommitWait
	}
	deadline := time.Now().Add(commitWait)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(deadline) {
		deadline = ctxDL
	}
	_ = ws.setDeadline(deadline)

	raw, err := json.Marshal(rpcRequest{
		ID:     2,
		Method: "Page.navigate",
		Params: map[string]string{"url": targetURL},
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
		if env.ID != 2 {
			continue
		}
		if env.Error != nil {
			return fmt.Errorf("cdp Page.navigate error (%d): %s", env.Error.Code, env.Error.Message)
		}
		return nil
	}
}

// CanonicalizeAdminLaunchInternalURL checks whether raw is one of the admin-whitelisted built-in Chrome
// sync/account/policy management pages, returning its canonical case-sensitive URL when allowed.
func CanonicalizeAdminLaunchInternalURL(raw string) (string, bool) {
	u := strings.ToLower(strings.TrimRight(strings.TrimSpace(raw), "/"))
	switch u {
	case "chrome://settings/syncsetup":
		return "chrome://settings/syncSetup", true
	case "chrome://settings/people":
		return "chrome://settings/people", true
	case "chrome://policy":
		return "chrome://policy", true
	default:
		return "", false
	}
}

func isValidChromeExtensionID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < 32; i++ {
		ch := s[i]
		if ch < 'a' || ch > 'p' {
			return false
		}
	}
	return true
}

func hasControlOrWhitespace(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b <= 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

// canonicalizeChromeExtensionsQueryURL validates chrome://extensions/?options=<32-char a-p>
// and chrome://extensions/?id=<32-char a-p> (also accepting chrome://extensions?...),
// returning the canonical URL and query key ("options" or "id") with lowercase extension ID.
func canonicalizeChromeExtensionsQueryURL(raw string) (canonURL, key, extID string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || hasControlOrWhitespace(trimmed) || strings.Contains(trimmed, "\\") {
		return "", "", "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "chrome") || u.User != nil || !strings.EqualFold(u.Host, "extensions") {
		return "", "", "", false
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery == "" || u.Fragment != "" {
		return "", "", "", false
	}
	if strings.Contains(u.RawQuery, "&") || strings.Contains(u.RawQuery, ";") {
		return "", "", "", false
	}
	k, v, hasEq := strings.Cut(u.RawQuery, "=")
	if !hasEq {
		return "", "", "", false
	}
	normKey := strings.ToLower(k)
	if normKey != "options" && normKey != "id" {
		return "", "", "", false
	}
	normID := strings.ToLower(v)
	if !isValidChromeExtensionID(normID) {
		return "", "", "", false
	}
	return "chrome://extensions/?" + normKey + "=" + normID, normKey, normID, true
}

// canonicalizeChromeExtensionPageURL validates chrome-extension://<32-char a-p>/<relative-path>
// (rejecting invalid IDs, empty paths, ".." path traversal, backslashes, and whitespace/control characters).
func canonicalizeChromeExtensionPageURL(raw string) (canonURL, extID string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || hasControlOrWhitespace(trimmed) || strings.Contains(trimmed, "\\") {
		return "", "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "chrome-extension") || u.User != nil || u.Opaque != "" {
		return "", "", false
	}
	normID := strings.ToLower(u.Host)
	if !isValidChromeExtensionID(normID) {
		return "", "", false
	}
	if !strings.HasPrefix(u.Path, "/") {
		return "", "", false
	}
	escLower := strings.ToLower(u.EscapedPath())
	if strings.Contains(escLower, "%2e") || strings.Contains(escLower, "%2f") ||
		strings.Contains(escLower, "%5c") || strings.Contains(escLower, "%00") {
		return "", "", false
	}
	rel := strings.TrimPrefix(u.Path, "/")
	if strings.Trim(rel, "/") == "" {
		return "", "", false
	}
	trimmedRel := strings.TrimSuffix(rel, "/")
	for _, seg := range strings.Split(trimmedRel, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "\\") || hasControlOrWhitespace(seg) {
			return "", "", false
		}
	}
	canon := &url.URL{
		Scheme:   "chrome-extension",
		Host:     normID,
		Path:     u.Path,
		RawQuery: u.RawQuery,
		Fragment: u.Fragment,
	}
	return canon.String(), normID, true
}

// ParseChromeExtensionOptionsTarget extracts the lowercase 32-character extension ID from
// chrome://extensions/?options=<id> (or chrome://extensions?options=<id>).
func ParseChromeExtensionOptionsTarget(raw string) (extID string, ok bool) {
	_, key, id, valid := canonicalizeChromeExtensionsQueryURL(raw)
	if !valid || key != "options" {
		return "", false
	}
	return id, true
}

// ParseChromeExtensionsQueryID extracts the lowercase 32-character extension ID from
// chrome://extensions/?id=<id> (or chrome://extensions?id=<id>).
func ParseChromeExtensionsQueryID(raw string) (extID string, ok bool) {
	_, key, id, valid := canonicalizeChromeExtensionsQueryURL(raw)
	if !valid || key != "id" {
		return "", false
	}
	return id, true
}

// ParseChromeExtensionPageID extracts the lowercase 32-character extension ID from
// a validated chrome-extension://<id>/<relative-path> page URL.
func ParseChromeExtensionPageID(raw string) (extID string, ok bool) {
	_, id, valid := canonicalizeChromeExtensionPageURL(raw)
	if !valid {
		return "", false
	}
	return id, true
}

// CanonicalizeInternalShellURL reports whether raw is a safe Chrome built-in utility page permitted
// for authenticated immersive-shell navigation, returning its canonical URL.
func CanonicalizeInternalShellURL(raw string) (string, bool) {
	if canon, ok := CanonicalizeAdminLaunchInternalURL(raw); ok {
		return canon, true
	}
	trimmed := strings.TrimSpace(raw)
	u := strings.ToLower(trimmed)
	switch u {
	case "about:blank":
		return "about:blank", true
	case "chrome://extensions", "chrome://extensions/":
		return "chrome://extensions", true
	case "chrome://settings", "chrome://settings/":
		return "chrome://settings", true
	case "chrome://downloads", "chrome://downloads/":
		return "chrome://downloads", true
	case "chrome://history", "chrome://history/":
		return "chrome://history", true
	case "chrome://bookmarks", "chrome://bookmarks/":
		return "chrome://bookmarks", true
	}
	if canon, _, _, ok := canonicalizeChromeExtensionsQueryURL(trimmed); ok {
		return canon, true
	}
	if canon, _, ok := canonicalizeChromeExtensionPageURL(trimmed); ok {
		return canon, true
	}
	return "", false
}

// IsAllowedInternalShellURL reports whether raw is a safe Chrome built-in utility page permitted
// for authenticated immersive-shell navigation (e.g. managing extensions or browser settings without a URL bar).
func IsAllowedInternalShellURL(raw string) bool {
	_, ok := CanonicalizeInternalShellURL(raw)
	return ok
}

func isValidTabID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		ch := id[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			continue
		}
		return false
	}
	return true
}

func (c *Client) validateShellTargetURL(ctx context.Context, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "about:blank", nil
	}
	if canon, ok := CanonicalizeInternalShellURL(trimmed); ok {
		return canon, nil
	}
	return ValidateTargetURLWithResolver(ctx, trimmed, c.AllowPrivate(), c.resolver)
}

// CreateTab creates a new browser tab at targetURL (or about:blank when empty) and activates it.
func (c *Client) CreateTab(ctx context.Context, targetURL string) (TabInfo, error) {
	cleanURL, err := c.validateShellTargetURL(ctx, targetURL)
	if err != nil {
		return TabInfo{}, err
	}
	info, err := c.openNewTabInfo(ctx, cleanURL)
	if err != nil {
		return TabInfo{}, err
	}
	if info.ID != "" {
		_ = c.ActivateTab(ctx, info.ID)
	}
	return info, nil
}

// ActivateTab brings the specified Chrome page target to the front.
func (c *Client) ActivateTab(ctx context.Context, tabID string) error {
	if !isValidTabID(tabID) {
		return errors.New("invalid tab id")
	}
	req, err := c.newCDPRequest(ctx, http.MethodGet, "/json/activate/"+tabID)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("cdp activate tab failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("cdp /json/activate returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// CloseTab closes the specified Chrome page target.
func (c *Client) CloseTab(ctx context.Context, tabID string) error {
	if !isValidTabID(tabID) {
		return errors.New("invalid tab id")
	}
	req, err := c.newCDPRequest(ctx, http.MethodGet, "/json/close/"+tabID)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("cdp close tab failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("cdp /json/close returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// NavigateTab navigates a specific page target to targetURL and brings it to front.
func (c *Client) NavigateTab(ctx context.Context, tabID, targetURL string) error {
	if !isValidTabID(tabID) {
		return errors.New("invalid tab id")
	}
	cleanURL, err := c.validateShellTargetURL(ctx, targetURL)
	if err != nil {
		return err
	}
	pages, err := c.listPages(ctx)
	if err != nil {
		return err
	}
	for _, p := range pages {
		if p.ID == tabID && p.WebSocketDebuggerURL != "" {
			if err := c.navigateViaWS(ctx, p.WebSocketDebuggerURL, cleanURL); err != nil {
				return err
			}
			_ = c.ActivateTab(ctx, tabID)
			return nil
		}
	}
	return fmt.Errorf("tab %s not found", tabID)
}

// BuildAcceptLanguageHeader converts a panel language tag (e.g. zh-CN, zh-TW, en-US) into an Accept-Language value.
func BuildAcceptLanguageHeader(lang string) (acceptLang string, headerVal string) {
	norm := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(lang), "_", "-"))
	switch {
	case norm == "":
		return "", ""
	case norm == "zh-tw" || norm == "zh-hk" || norm == "zh-hant":
		return "zh-TW,zh-HK,zh,en-US,en", "zh-TW,zh-HK;q=0.9,zh;q=0.8,en-US;q=0.6,en;q=0.5"
	case strings.HasPrefix(norm, "zh"):
		return "zh-CN,zh,en-US,en", "zh-CN,zh;q=0.9,en-US;q=0.6,en;q=0.5"
	case strings.HasPrefix(norm, "en"):
		return "en-US,en", "en-US,en;q=0.9"
	default:
		clean := strings.TrimSpace(lang)
		return clean + ",en", clean + ",en;q=0.7"
	}
}

// ApplyTabLanguage aligns navigator.language(s) and Accept-Language headers on a specific tab via CDP.
// When the persistent EmulationController is active, language alignment is merged into it so mobile UA overrides are preserved.
func (c *Client) ApplyTabLanguage(ctx context.Context, tabID, lang string) error {
	if !isValidTabID(tabID) {
		return errors.New("invalid tab id")
	}
	acceptLang, headerVal := BuildAcceptLanguageHeader(lang)
	if acceptLang == "" {
		return nil
	}
	if em := c.existingEmulation(); em != nil && em.IsActive() {
		return em.SetLanguage(ctx, lang)
	}
	pages, err := c.listPages(ctx)
	if err != nil {
		return err
	}
	var wsURL string
	for _, p := range pages {
		if p.ID == tabID {
			wsURL = p.WebSocketDebuggerURL
			break
		}
	}
	if wsURL == "" {
		return fmt.Errorf("tab %s not found", tabID)
	}
	_, ua, _ := c.browserVersionInfo(ctx)
	if ua == "" {
		ua = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"
	}

	ws, err := c.dialCDPWS(ctx, wsURL)
	if err != nil {
		return err
	}
	defer func() {
		_ = ws.writeFrame(0x8, nil)
		_ = ws.Close()
	}()

	_ = ws.callRPC(1, "Emulation.setUserAgentOverride", map[string]any{
		"userAgent":      ua,
		"acceptLanguage": acceptLang,
	})
	_ = ws.callRPC(2, "Network.enable", nil)
	_ = ws.callRPC(3, "Network.setExtraHTTPHeaders", map[string]any{
		"headers": map[string]string{
			"Accept-Language": headerVal,
		},
	})
	return nil
}

// ApplyTabTheme aligns prefers-color-scheme on a specific tab via CDP Emulation.setEmulatedMedia.
func (c *Client) ApplyTabTheme(ctx context.Context, tabID, theme string) error {
	if !isValidTabID(tabID) {
		return errors.New("invalid tab id")
	}
	norm := strings.ToLower(strings.TrimSpace(theme))
	if norm != "light" && norm != "dark" {
		return nil
	}
	pages, err := c.listPages(ctx)
	if err != nil {
		return err
	}
	var wsURL string
	for _, p := range pages {
		if p.ID == tabID {
			wsURL = p.WebSocketDebuggerURL
			break
		}
	}
	if wsURL == "" {
		return fmt.Errorf("tab %s not found", tabID)
	}
	ws, err := c.dialCDPWS(ctx, wsURL)
	if err != nil {
		return err
	}
	defer func() {
		_ = ws.writeFrame(0x8, nil)
		_ = ws.Close()
	}()

	return ws.callRPC(1, "Emulation.setEmulatedMedia", map[string]any{
		"features": []map[string]string{
			{"name": "prefers-color-scheme", "value": norm},
		},
	})
}

// HistoryDelta moves a specific tab backward (delta < 0) or forward (delta > 0) in its navigation history.
func (c *Client) HistoryDelta(ctx context.Context, tabID string, delta int) error {
	if !isValidTabID(tabID) || delta == 0 {
		return errors.New("invalid history request")
	}
	pages, err := c.listPages(ctx)
	if err != nil {
		return err
	}
	var wsURL string
	for _, p := range pages {
		if p.ID == tabID {
			wsURL = p.WebSocketDebuggerURL
			break
		}
	}
	if wsURL == "" {
		return fmt.Errorf("tab %s not found", tabID)
	}
	ws, err := c.dialCDPWS(ctx, wsURL)
	if err != nil {
		return err
	}
	defer func() {
		_ = ws.writeFrame(0x8, nil)
		_ = ws.Close()
	}()

	var hist struct {
		CurrentIndex int `json:"currentIndex"`
		Entries      []struct {
			ID int `json:"id"`
		} `json:"entries"`
	}
	if err := ws.callRPCWithEvents(1, "Page.getNavigationHistory", nil, &hist, nil); err != nil {
		return err
	}
	targetIdx := hist.CurrentIndex + delta
	if targetIdx < 0 || targetIdx >= len(hist.Entries) {
		return nil
	}
	return ws.callRPC(2, "Page.navigateToHistoryEntry", map[string]int{
		"entryId": hist.Entries[targetIdx].ID,
	})
}

// ReloadTab reloads the specified tab via CDP Page.reload.
func (c *Client) ReloadTab(ctx context.Context, tabID string) error {
	if !isValidTabID(tabID) {
		return errors.New("invalid tab id")
	}
	pages, err := c.listPages(ctx)
	if err != nil {
		return err
	}
	for _, p := range pages {
		if p.ID == tabID && p.WebSocketDebuggerURL != "" {
			ws, err := c.dialCDPWS(ctx, p.WebSocketDebuggerURL)
			if err != nil {
				return err
			}
			defer func() {
				_ = ws.writeFrame(0x8, nil)
				_ = ws.Close()
			}()
			return ws.callRPC(1, "Page.reload", map[string]bool{"ignoreCache": false})
		}
	}
	return fmt.Errorf("tab %s not found", tabID)
}

// EnsureWindowFullscreen ensures the Chrome window containing tabID is in native fullscreen
// (hiding tabs, URL bar, and bookmark bar while preserving Chrome's native context menu)
// or restores it to maximized when fullscreen is false.
func (c *Client) EnsureWindowFullscreen(ctx context.Context, tabID string, fullscreen bool) error {
	if !isValidTabID(tabID) {
		return errors.New("invalid tab id")
	}
	opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	bounds, err := c.GetWindowBounds(opCtx, tabID)
	if err != nil {
		return err
	}

	curState := bounds.WindowState
	if fullscreen {
		if curState == "fullscreen" {
			return nil
		}
		return c.callBrowserRPC(opCtx, "Browser.setWindowBounds", map[string]any{
			"windowId": bounds.WindowID,
			"bounds": map[string]string{
				"windowState": "fullscreen",
			},
		}, nil)
	}

	if curState == "fullscreen" {
		return c.callBrowserRPC(opCtx, "Browser.setWindowBounds", map[string]any{
			"windowId": bounds.WindowID,
			"bounds": map[string]string{
				"windowState": "maximized",
			},
		}, nil)
	}
	return nil
}

func (c *Client) pageWSURL(ctx context.Context, targetID string) (string, error) {
	pages, err := c.listPages(ctx)
	if err != nil {
		return "", err
	}
	for _, p := range pages {
		if p.ID == targetID && p.WebSocketDebuggerURL != "" {
			return p.WebSocketDebuggerURL, nil
		}
	}
	return "", fmt.Errorf("tab %s not found", targetID)
}

// GetWindowBounds queries Browser.getWindowForTarget over the reusable Browser-level CDP WebSocket
// without opening any Page-level WebSocket or invoking renderer layout.
func (c *Client) GetWindowBounds(ctx context.Context, targetID string) (WindowBounds, error) {
	if !isValidTabID(targetID) {
		return WindowBounds{}, errors.New("invalid tab id")
	}
	opCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()

	var winInfo struct {
		WindowID int `json:"windowId"`
		Bounds   struct {
			Width       int    `json:"width"`
			Height      int    `json:"height"`
			WindowState string `json:"windowState"`
		} `json:"bounds"`
	}
	if err := c.callBrowserRPC(opCtx, "Browser.getWindowForTarget", map[string]string{"targetId": targetID}, &winInfo); err != nil {
		return WindowBounds{}, err
	}
	return WindowBounds{
		WindowID:    winInfo.WindowID,
		Width:       winInfo.Bounds.Width,
		Height:      winInfo.Bounds.Height,
		WindowState: strings.ToLower(strings.TrimSpace(winInfo.Bounds.WindowState)),
	}, nil
}

const (
	// MaxValidChromeTopBarPx caps normal Chrome top UI height (tabs + toolbar + optional bookmark bar)
	// so transient mid-resize reflow frames never misreport half the screen as the top bar.
	MaxValidChromeTopBarPx = 220
)

// ErrTransientViewportMetrics indicates an out-of-bounds transient layout frame during window resize/reflow.
var ErrTransientViewportMetrics = errors.New("cdp transient viewport metrics out of bounds")

// GetViewportChromeMetrics measures Chrome's outer window height via Browser.getWindowForTarget and
// zoom-independent DIP page visual viewport height via Page.getLayoutMetrics to compute the exact top UI bar height.
// When the window is in fullscreen state, it returns TopBarHeight=0 immediately without any Page-level call.
func (c *Client) GetViewportChromeMetrics(ctx context.Context, targetID string) (ViewportChromeMetrics, error) {
	if !isValidTabID(targetID) {
		return ViewportChromeMetrics{}, errors.New("invalid tab id")
	}
	opCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()

	bounds, err := c.GetWindowBounds(opCtx, targetID)
	if err != nil {
		return ViewportChromeMetrics{}, err
	}
	if bounds.WindowState == "fullscreen" {
		return ViewportChromeMetrics{
			WindowState:  "fullscreen",
			OuterHeight:  bounds.Height,
			InnerHeight:  bounds.Height,
			TopBarHeight: 0,
		}, nil
	}

	pageURL, err := c.pageWSURL(opCtx, targetID)
	if err != nil {
		return ViewportChromeMetrics{}, err
	}
	var layout struct {
		CSSVisualViewport struct {
			ClientWidth  float64 `json:"clientWidth"`
			ClientHeight float64 `json:"clientHeight"`
			Zoom         float64 `json:"zoom"`
		} `json:"cssVisualViewport"`
		CSSLayoutViewport struct {
			ClientWidth  float64 `json:"clientWidth"`
			ClientHeight float64 `json:"clientHeight"`
		} `json:"cssLayoutViewport"`
		LayoutViewport struct {
			ClientWidth  float64 `json:"clientWidth"`
			ClientHeight float64 `json:"clientHeight"`
		} `json:"layoutViewport"`
		VisualViewport struct {
			ClientWidth  float64 `json:"clientWidth"`
			ClientHeight float64 `json:"clientHeight"`
			Zoom         float64 `json:"zoom"`
		} `json:"visualViewport"`
	}
	{
		pWS, err := c.dialCDPWS(opCtx, pageURL)
		if err != nil {
			return ViewportChromeMetrics{}, err
		}
		callErr := pWS.callRPCWithEvents(1, "Page.getLayoutMetrics", nil, &layout, nil)
		_ = pWS.writeFrame(0x8, nil)
		_ = pWS.Close()
		if callErr != nil {
			return ViewportChromeMetrics{}, callErr
		}
	}

	// Resolve zoom-independent DIP viewport height to match Browser.getWindowForTarget DIP bounds.height:
	// 1. Prefer cssVisualViewport.clientHeight * cssVisualViewport.zoom (standard DIP, immune to both HiDPI physical scaling and Ctrl +/- page zoom);
	// 2. Fall back to cssLayoutViewport.clientHeight -> layoutViewport.clientHeight -> visualViewport.clientHeight only when cssVisualViewport is unavailable.
	var rawInnerH float64
	switch {
	case layout.CSSVisualViewport.ClientHeight > 0:
		if layout.CSSVisualViewport.Zoom > 0 {
			rawInnerH = layout.CSSVisualViewport.ClientHeight * layout.CSSVisualViewport.Zoom
		} else {
			rawInnerH = layout.CSSVisualViewport.ClientHeight
		}
	case layout.CSSLayoutViewport.ClientHeight > 0:
		rawInnerH = layout.CSSLayoutViewport.ClientHeight
	case layout.LayoutViewport.ClientHeight > 0:
		rawInnerH = layout.LayoutViewport.ClientHeight
	case layout.VisualViewport.ClientHeight > 0:
		rawInnerH = layout.VisualViewport.ClientHeight
	}

	innerH := int(math.Round(rawInnerH))
	winState := bounds.WindowState
	outerH := bounds.Height
	topBar := 0
	if winState != "fullscreen" && innerH > 0 {
		if outerH > innerH {
			diff := outerH - innerH
			if diff > MaxValidChromeTopBarPx {
				return ViewportChromeMetrics{
					WindowState:  winState,
					OuterHeight:  outerH,
					InnerHeight:  innerH,
					TopBarHeight: 0,
				}, fmt.Errorf("%w: outer=%d inner=%d diff=%d exceeds max %d", ErrTransientViewportMetrics, outerH, innerH, diff, MaxValidChromeTopBarPx)
			}
			topBar = diff
		} else if outerH > 0 && innerH > outerH {
			return ViewportChromeMetrics{
				WindowState:  winState,
				OuterHeight:  outerH,
				InnerHeight:  innerH,
				TopBarHeight: 0,
			}, fmt.Errorf("%w: outer=%d inner=%d transient shrink mismatch", ErrTransientViewportMetrics, outerH, innerH)
		}
	}
	return ViewportChromeMetrics{
		WindowState:  winState,
		OuterHeight:  outerH,
		InnerHeight:  innerH,
		TopBarHeight: topBar,
	}, nil
}

// EnsureNonFullscreenMaximized transitions a legacy browser-level fullscreen window back to normal -> maximized
// ONLY when the page is verified not to be in DOM element fullscreen (e.g. HTML5 video fullscreen).
func (c *Client) EnsureNonFullscreenMaximized(ctx context.Context, targetID string) error {
	if !isValidTabID(targetID) {
		return errors.New("invalid tab id")
	}
	opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	bounds, err := c.GetWindowBounds(opCtx, targetID)
	if err != nil {
		return err
	}
	if bounds.WindowState != "fullscreen" {
		return nil
	}

	// Verify via Page Runtime.evaluate that no DOM element (such as a <video>) owns fullscreen.
	// On any evaluation error or ambiguity, skip exiting fullscreen so video playback is never interrupted.
	pageURL, err := c.pageWSURL(opCtx, targetID)
	if err != nil {
		return nil
	}
	pWS, err := c.dialCDPWS(opCtx, pageURL)
	if err != nil {
		return nil
	}
	var evalRes struct {
		Result struct {
			Type  string `json:"type"`
			Value *bool  `json:"value"`
		} `json:"result"`
		ExceptionDetails any `json:"exceptionDetails"`
	}
	evalErr := pWS.callRPCWithEvents(1, "Runtime.evaluate", map[string]any{
		"expression":    "Boolean(document.fullscreenElement)",
		"returnByValue": true,
	}, &evalRes, nil)
	_ = pWS.writeFrame(0x8, nil)
	_ = pWS.Close()
	if evalErr != nil || evalRes.ExceptionDetails != nil || evalRes.Result.Type != "boolean" || evalRes.Result.Value == nil || *evalRes.Result.Value {
		return nil
	}

	if err := c.callBrowserRPC(opCtx, "Browser.setWindowBounds", map[string]any{
		"windowId": bounds.WindowID,
		"bounds": map[string]string{
			"windowState": "normal",
		},
	}, nil); err != nil {
		return err
	}
	return c.callBrowserRPC(opCtx, "Browser.setWindowBounds", map[string]any{
		"windowId": bounds.WindowID,
		"bounds": map[string]string{
			"windowState": "maximized",
		},
	}, nil)
}

func (c *Client) openNewTab(ctx context.Context, targetURL string) error {
	_, err := c.openNewTabInfo(ctx, targetURL)
	return err
}

func (c *Client) openNewTabInfo(ctx context.Context, targetURL string) (TabInfo, error) {
	pathAndQuery := "/json/new?" + url.QueryEscape(targetURL)
	status, info, err := c.doNewTabRequest(ctx, http.MethodPut, pathAndQuery)
	if err != nil {
		return TabInfo{}, err
	}
	if status == http.StatusOK {
		if info.URL == "" {
			info.URL = targetURL
		}
		return info, nil
	}
	if status == http.StatusMethodNotAllowed {
		fallbackStatus, fallbackInfo, err := c.doNewTabRequest(ctx, http.MethodGet, pathAndQuery)
		if err != nil {
			return TabInfo{}, err
		}
		if fallbackStatus == http.StatusOK {
			if fallbackInfo.URL == "" {
				fallbackInfo.URL = targetURL
			}
			return fallbackInfo, nil
		}
		return TabInfo{}, fmt.Errorf("cdp GET /json/new fallback returned HTTP %d", fallbackStatus)
	}
	return TabInfo{}, fmt.Errorf("cdp PUT /json/new returned HTTP %d", status)
}

func (c *Client) openBlankTabTarget(ctx context.Context) (string, string, error) {
	status, target, err := c.doNewTabTarget(ctx, http.MethodPut, "/json/new")
	if err != nil {
		return "", "", err
	}
	if status == http.StatusMethodNotAllowed {
		status, target, err = c.doNewTabTarget(ctx, http.MethodGet, "/json/new")
		if err != nil {
			return "", "", err
		}
		if status != http.StatusOK {
			return "", "", fmt.Errorf("cdp GET /json/new fallback returned HTTP %d", status)
		}
	} else if status != http.StatusOK {
		return "", "", fmt.Errorf("cdp PUT /json/new returned HTTP %d", status)
	}

	tabID := strings.TrimSpace(target.ID)
	if wsURL := strings.TrimSpace(target.WebSocketDebuggerURL); wsURL != "" {
		return tabID, wsURL, nil
	}
	if tabID == "" {
		return "", "", errors.New("cdp /json/new missing tab id and webSocketDebuggerUrl")
	}
	pages, err := c.listPages(ctx)
	if err != nil {
		return "", "", err
	}
	for _, p := range pages {
		if p.ID == tabID && strings.TrimSpace(p.WebSocketDebuggerURL) != "" {
			return tabID, strings.TrimSpace(p.WebSocketDebuggerURL), nil
		}
	}
	return "", "", errors.New("cdp /json/new missing webSocketDebuggerUrl for newly created tab")
}

func (c *Client) doNewTabRequest(ctx context.Context, method, pathAndQuery string) (int, TabInfo, error) {
	status, t, err := c.doNewTabTarget(ctx, method, pathAndQuery)
	if err != nil {
		return 0, TabInfo{}, err
	}
	return status, TabInfo{
		ID:         t.ID,
		Title:      StripInternalFocusTitleTag(t.Title),
		URL:        t.URL,
		FaviconURL: t.FaviconURL,
	}, nil
}

func (c *Client) doNewTabTarget(ctx context.Context, method, pathAndQuery string) (int, cdpTarget, error) {
	req, err := c.newCDPRequest(ctx, method, pathAndQuery)
	if err != nil {
		return 0, cdpTarget{}, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, cdpTarget{}, fmt.Errorf("cdp %s /json/new failed: %w", method, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	var t cdpTarget
	if resp.StatusCode == http.StatusOK && len(body) > 0 {
		_ = json.Unmarshal(body, &t)
	}
	return resp.StatusCode, t, nil
}

// CloseBrowser suspends any persistent EmulationController and AppLinkBridge, closes active tab media gates, and sends Browser.close over the browser-level CDP WebSocket within <= 3s.
func (c *Client) CloseBrowser(ctx context.Context) error {
	c.closeAllMediaGates()
	if tc := c.ExistingTelemetry(); tc != nil {
		tc.StopAndRelease()
	}
	if sg := c.existingSingleTabGuard(); sg != nil {
		sg.Suspend()
	}
	if ab := c.existingAppLinks(); ab != nil {
		ab.Suspend()
	}
	if em := c.existingEmulation(); em != nil {
		em.Suspend()
	}
	c.browserWSMu.Lock()
	c.closeBrowserWSLocked()
	c.browserWSMu.Unlock()

	closeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	wsURL, err := c.browserWSURL(closeCtx)
	if err != nil {
		return err
	}

	ws, err := c.dialCDPWS(closeCtx, wsURL)
	if err != nil {
		return err
	}
	defer ws.Close()

	err = ws.callRPC(1, "Browser.close", nil)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// FlushNetworkCacheBestEffort clears the Chrome HTTP/socket network cache on the active page target (if available)
// so newly applied proxy settings take effect immediately without reusing stale cached responses.
func (c *Client) FlushNetworkCacheBestEffort(ctx context.Context) error {
	if c == nil {
		return nil
	}
	pages, err := c.listPages(ctx)
	if err == nil {
		for _, p := range pages {
			if p.WebSocketDebuggerURL == "" {
				continue
			}
			ws, dialErr := c.dialCDPWS(ctx, p.WebSocketDebuggerURL)
			if dialErr != nil {
				continue
			}
			if dl, ok := ctx.Deadline(); ok {
				_ = ws.setDeadline(dl)
			} else {
				_ = ws.setDeadline(time.Now().Add(2 * time.Second))
			}
			rpcErr := ws.callRPC(1, "Network.clearBrowserCache", nil)
			_ = ws.Close()
			if rpcErr == nil {
				return nil
			}
		}
	}
	return c.callBrowserRPC(ctx, "Network.clearBrowserCache", nil, nil)
}
