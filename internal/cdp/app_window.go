package cdp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// AppLauncherTokenHeader is the shared-secret authentication header required by the
	// in-container Chrome --app window launcher service (/health and /launch-app).
	AppLauncherTokenHeader = "X-AnGe-Launcher-Token"

	defaultAppWindowLaunchTimeout = 8 * time.Second
)

// AppLauncherConfigurer is an optional capability on Inspector / TabController implementations
// allowing PoolManager or Server to bind the per-container app window launcher endpoint and secret token.
type AppLauncherConfigurer interface {
	SetAppLauncher(addr, token string)
}

// AppWindowTabCreator is an optional capability on Inspector / TabController implementations
// that creates a standalone Chrome --app window (0px top UI bar, zero fullscreen exit toast,
// preserving native right-click context menu) via the authenticated in-container launcher.
type AppWindowTabCreator interface {
	HasAppLauncher() bool
	CreateAppWindowTab(ctx context.Context, theme string) (TabInfo, error)
}

// WindowMaximizer is an optional capability on Inspector / TabController implementations
// that ensures a browser or --app window is maximized (exiting non-DOM browser fullscreen first if needed).
type WindowMaximizer interface {
	EnsureWindowMaximized(ctx context.Context, targetID string) error
}

// WindowFocusController is an optional capability on Inspector / TabController implementations
// for raising a target tab's OS/Wayland window natively via the compositor and waiting for its double-rAF paint.
type WindowFocusController interface {
	RaiseTabWindow(ctx context.Context, tabID string) error
	WaitTabPainted(ctx context.Context, tabID string) error
}

// ExtensionLauncherBridge is an optional capability on Inspector / TabController implementations
// for resolving an installed extension's native options page URL, extracting its real manifest logo,
// and snapshotting extension templates via the authenticated in-container launcher service.
type ExtensionLauncherBridge interface {
	HasAppLauncher() bool
	ResolveExtensionOptionsURL(ctx context.Context, extID string) (resolvedURL string, installed bool, err error)
	SnapshotExtensionTemplates(ctx context.Context, extIDs []string) error
	FetchExtensionIcon(ctx context.Context, extID string) (contentType string, body []byte, err error)
}

// IsAppLauncherBlankURL reports whether raw is the loopback /blank bootstrap URL served by the
// in-container app window launcher on 127.0.0.1 or ::1.
func IsAppLauncherBlankURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || !strings.Contains(s, "/blank") {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || !strings.EqualFold(u.Scheme, "http") || u.Path != "/blank" {
		return false
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		return false
	}
	if host != "127.0.0.1" && host != "::1" {
		return false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1024 || port > 65535 {
		return false
	}
	return true
}

// SetAppLauncher configures the in-container app window launcher TCP address and secret token on Client.
func (c *Client) SetAppLauncher(addr, token string) {
	c.launcherMu.Lock()
	c.launcherAddr = strings.TrimSpace(addr)
	c.launcherToken = strings.TrimSpace(token)
	c.launcherMu.Unlock()
}

// AppLauncherConfig returns the currently configured app window launcher TCP address and token.
func (c *Client) AppLauncherConfig() (addr, token string) {
	c.launcherMu.RLock()
	addr, token = c.launcherAddr, c.launcherToken
	c.launcherMu.RUnlock()
	return addr, token
}

// HasAppLauncher reports whether both launcher TCP address and authentication token are configured.
func (c *Client) HasAppLauncher() bool {
	addr, tok := c.AppLauncherConfig()
	return addr != "" && tok != ""
}

// CreateAppWindowTab asks the in-container launcher to spawn a standalone Chrome --app window
// pointing at its local /blank bootstrap page, waits for the new CDP page target ID, and activates it.
func (c *Client) CreateAppWindowTab(ctx context.Context, theme string) (TabInfo, error) {
	addr, tok := c.AppLauncherConfig()
	if addr == "" || tok == "" {
		return TabInfo{}, errors.New("app window launcher not configured")
	}

	endTransition := c.BeginManagedSingleTabTransition(defaultAppWindowLaunchTimeout + 2*time.Second)
	defer endTransition()

	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return TabInfo{}, fmt.Errorf("generate app window nonce: %w", err)
	}
	nonce := hex.EncodeToString(rnd[:])

	normTheme := "dark"
	if strings.EqualFold(strings.TrimSpace(theme), "light") {
		normTheme = "light"
	}

	bodyBytes, err := json.Marshal(map[string]string{
		"nonce": nonce,
		"theme": normTheme,
	})
	if err != nil {
		return TabInfo{}, err
	}

	opCtx, cancel := context.WithTimeout(ctx, defaultAppWindowLaunchTimeout)
	defer cancel()

	endpoint := (&url.URL{
		Scheme: "http",
		Host:   addr,
		Path:   "/launch-app",
	}).String()
	req, err := http.NewRequestWithContext(opCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return TabInfo{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(AppLauncherTokenHeader, tok)

	// Share c.httpClient.Transport (preserving custom dialFn) without Client's 5s fixed httpClient.Timeout
	// so opCtx governs the 6s in-container /json/list target poll.
	hc := &http.Client{
		Transport: c.httpClient.Transport,
	}
	resp, err := hc.Do(req)
	if err != nil {
		return TabInfo{}, fmt.Errorf("app window launcher request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode != http.StatusOK {
		return TabInfo{}, fmt.Errorf("app window launcher returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		TabID string `json:"tabId"`
		URL   string `json:"url"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return TabInfo{}, fmt.Errorf("decode app window launcher response: %w", err)
	}
	tabID := strings.TrimSpace(parsed.TabID)
	if !isValidTabID(tabID) {
		return TabInfo{}, errors.New("app window launcher returned invalid tabId")
	}

	// Wait briefly for Chrome's Wayland window binding to settle on freshly spawned --app targets,
	// best-effort maximizing before activation if the window mapped in non-maximized state.
	bCtx, bCancel := context.WithTimeout(ctx, 800*time.Millisecond)
	if bounds, bErr := c.getWindowBoundsWithRetry(bCtx, tabID); bErr == nil &&
		bounds.WindowID > 0 && bounds.WindowState != "maximized" && bounds.WindowState != "fullscreen" {
		_ = c.callBrowserRPC(bCtx, "Browser.setWindowBounds", map[string]any{
			"windowId": bounds.WindowID,
			"bounds": map[string]string{
				"windowState": "maximized",
			},
		}, nil)
	}
	bCancel()

	_ = c.ActivateTab(ctx, tabID)
	return TabInfo{
		ID:    tabID,
		URL:   strings.TrimSpace(parsed.URL),
		Title: StripInternalFocusTitleTag(parsed.Title),
	}, nil
}

// getWindowBoundsWithRetry queries GetWindowBounds and performs up to 3 short retries (40ms apart)
// when a newly created target has not finished binding to a Browser window yet.
func (c *Client) getWindowBoundsWithRetry(ctx context.Context, targetID string) (WindowBounds, error) {
	const (
		maxRetries = 3
		retryDelay = 40 * time.Millisecond
	)
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		bounds, err := c.GetWindowBounds(ctx, targetID)
		if err == nil {
			return bounds, nil
		}
		lastErr = err
		if attempt == maxRetries || ctx.Err() != nil {
			break
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return WindowBounds{}, ctx.Err()
		}
	}
	return WindowBounds{}, lastErr
}

// EnsureWindowMaximized ensures the window containing targetID is maximized (not fullscreen and not normal/minimized),
// preserving DOM element fullscreen (e.g. HTML5 video fullscreen) if currently active.
func (c *Client) EnsureWindowMaximized(ctx context.Context, targetID string) error {
	if !isValidTabID(targetID) {
		return errors.New("invalid tab id")
	}
	opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	bounds, err := c.getWindowBoundsWithRetry(opCtx, targetID)
	if err != nil {
		return err
	}
	switch bounds.WindowState {
	case "maximized":
		return nil
	case "fullscreen":
		return c.EnsureNonFullscreenMaximized(opCtx, targetID)
	case "minimized":
		// Chromium/Ozone-Wayland requires restoring minimized -> normal before transitioning to maximized.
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
	default:
		return c.callBrowserRPC(opCtx, "Browser.setWindowBounds", map[string]any{
			"windowId": bounds.WindowID,
			"bounds": map[string]string{
				"windowState": "maximized",
			},
		}, nil)
	}
}

const (
	focusTitleTagPrefix = "__ag_focus_"
	focusTitleTagSuffix = "__"
	focusTitleTagHexLen = 8
	focusTitleTagLen    = len(focusTitleTagPrefix) + focusTitleTagHexLen + len(focusTitleTagSuffix)
)

func isLowerHex8(s string) bool {
	if len(s) != focusTitleTagHexLen {
		return false
	}
	for i := 0; i < focusTitleTagHexLen; i++ {
		ch := s[i]
		if (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') {
			continue
		}
		return false
	}
	return true
}

// StripInternalFocusTitleTag strips any leading temporary __ag_focus_[0-9a-f]{8}__ prefix
// used during Wayland compositor window raise matching so internal tags never leak into host tab titles.
func StripInternalFocusTitleTag(title string) string {
	for len(title) >= focusTitleTagLen &&
		strings.HasPrefix(title, focusTitleTagPrefix) &&
		title[focusTitleTagLen-2:focusTitleTagLen] == focusTitleTagSuffix &&
		isLowerHex8(title[len(focusTitleTagPrefix):len(focusTitleTagPrefix)+focusTitleTagHexLen]) {
		title = title[focusTitleTagLen:]
	}
	return title
}

// RaiseTabWindow asks the in-container Wayland native raise endpoint (POST /raise-window)
// to unminimize, maximize, and activate tabID's window without ever minimizing peer windows.
// For http/https pages with a CDP WebSocket URL, it temporarily prepends a unique __ag_focus_<hex8>__
// marker to document.title (always restoring the original title before returning) so identical-title
// windows are disambiguated with 100% precision.
func (c *Client) RaiseTabWindow(ctx context.Context, tabID string) error {
	addr, tok := c.AppLauncherConfig()
	if addr == "" || tok == "" {
		return nil
	}
	if !isValidTabID(tabID) {
		return errors.New("invalid tab id")
	}

	opCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()

	pages, err := c.listPages(opCtx)
	if err != nil {
		return err
	}
	var target *cdpTarget
	for i := range pages {
		if pages[i].ID == tabID {
			target = &pages[i]
			break
		}
	}
	if target == nil {
		return fmt.Errorf("tab %s not found", tabID)
	}

	cleanTitle := StripInternalFocusTitleTag(target.Title)
	wsURL := strings.TrimSpace(target.WebSocketDebuggerURL)
	isHTTPPage := false
	if u, uErr := url.Parse(strings.TrimSpace(target.URL)); uErr == nil &&
		(strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) &&
		wsURL != "" {
		isHTTPPage = true
	}

	if isHTTPPage {
		var rnd [4]byte
		if _, rErr := rand.Read(rnd[:]); rErr == nil {
			tag := focusTitleTagPrefix + hex.EncodeToString(rnd[:]) + focusTitleTagSuffix
			injCtx, injCancel := context.WithTimeout(opCtx, 250*time.Millisecond)
			pWS, dialErr := c.dialCDPWS(injCtx, wsURL)
			if dialErr == nil {
				tagJSON, _ := json.Marshal(tag)
				injExpr := fmt.Sprintf(
					"(() => { const t = %s; const prev = typeof document.title === 'string' ? document.title : ''; document.title = t + prev; return prev; })()",
					string(tagJSON),
				)
				var evalResp struct {
					Result struct {
						Type  string `json:"type"`
						Value string `json:"value"`
					} `json:"result"`
					ExceptionDetails any `json:"exceptionDetails"`
				}
				injErr := pWS.callRPCWithEvents(1, "Runtime.evaluate", map[string]any{
					"expression":    injExpr,
					"returnByValue": true,
				}, &evalResp, nil)
				injCancel()

				if injErr == nil && evalResp.ExceptionDetails == nil {
					origTitle := StripInternalFocusTitleTag(evalResp.Result.Value)
					origJSON, _ := json.Marshal(origTitle)
					restoreExpr := fmt.Sprintf(
						"(() => { const t = %s; const orig = %s; if (typeof document.title === 'string') { if (document.title === t + orig) { document.title = orig; } else if (document.title.startsWith(t)) { document.title = document.title.slice(t.length); } } return document.title; })()",
						string(tagJSON),
						string(origJSON),
					)
					defer func() {
						defer func() {
							_ = pWS.writeFrame(0x8, nil)
							_ = pWS.Close()
						}()
						_ = pWS.setDeadline(time.Now().Add(300 * time.Millisecond))
						var restoreOut map[string]any
						if rErr := pWS.callRPCWithEvents(2, "Runtime.evaluate", map[string]any{
							"expression":    restoreExpr,
							"returnByValue": true,
						}, &restoreOut, nil); rErr != nil {
							rCtx, rCancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
							defer rCancel()
							if pWS2, dErr := c.dialCDPWS(rCtx, wsURL); dErr == nil {
								_ = pWS2.callRPCWithEvents(1, "Runtime.evaluate", map[string]any{
									"expression":    restoreExpr,
									"returnByValue": true,
								}, &restoreOut, nil)
								_ = pWS2.writeFrame(0x8, nil)
								_ = pWS2.Close()
							}
						}
					}()
					return c.postRaiseWindow(opCtx, addr, tok, map[string]any{
						"matchToken": tag,
						"title":      cleanTitle,
						"timeoutMs":  180,
					})
				}
				_ = pWS.writeFrame(0x8, nil)
				_ = pWS.Close()
			} else {
				injCancel()
			}
		}
	}

	return c.postRaiseWindow(opCtx, addr, tok, map[string]any{
		"title":     cleanTitle,
		"timeoutMs": 120,
	})
}

func (c *Client) postRaiseWindow(ctx context.Context, addr, tok string, payload map[string]any) error {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	endpoint := (&url.URL{
		Scheme: "http",
		Host:   addr,
		Path:   "/raise-window",
	}).String()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(AppLauncherTokenHeader, tok)

	hc := &http.Client{
		Transport: c.httpClient.Transport,
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("raise window request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("raise window returned HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return fmt.Errorf("decode raise window response: %w", err)
	}
	if !parsed.OK {
		return errors.New("raise window returned ok=false")
	}
	return nil
}

// WaitTabPainted awaits two animation frames inside tabID over its Page-level CDP WebSocket
// with a hard 200ms timeout, silently ignoring errors so main activation flow never blocks.
func (c *Client) WaitTabPainted(ctx context.Context, tabID string) error {
	if !isValidTabID(tabID) {
		return nil
	}
	pCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()

	pageURL, err := c.pageWSURL(pCtx, tabID)
	if err != nil {
		return nil
	}
	pWS, err := c.dialCDPWS(pCtx, pageURL)
	if err != nil {
		return nil
	}
	var evalOut map[string]any
	_ = pWS.callRPCWithEvents(1, "Runtime.evaluate", map[string]any{
		"expression":    "new Promise(r => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))",
		"awaitPromise":  true,
		"returnByValue": true,
	}, &evalOut, nil)
	_ = pWS.writeFrame(0x8, nil)
	_ = pWS.Close()
	return nil
}

// ResolveExtensionOptionsURL queries GET /extension-options?id=<extID> on the authenticated
// in-container launcher service to resolve the installed extension's native options page URL.
func (c *Client) ResolveExtensionOptionsURL(ctx context.Context, extID string) (string, bool, error) {
	cleanID := strings.ToLower(strings.TrimSpace(extID))
	if !isValidChromeExtensionID(cleanID) {
		return "", false, errors.New("invalid chrome extension id")
	}
	addr, tok := c.AppLauncherConfig()
	if addr == "" || tok == "" {
		return "", false, errors.New("app window launcher not configured")
	}

	opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	endpoint := (&url.URL{
		Scheme:   "http",
		Host:     addr,
		Path:     "/extension-options",
		RawQuery: "id=" + cleanID,
	}).String()
	req, err := http.NewRequestWithContext(opCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set(AppLauncherTokenHeader, tok)

	hc := &http.Client{
		Transport: c.httpClient.Transport,
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("extension options resolver request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("extension options resolver returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		OK        bool   `json:"ok"`
		Installed bool   `json:"installed"`
		URL       string `json:"url"`
		Kind      string `json:"kind"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", false, fmt.Errorf("decode extension options response: %w", err)
	}
	if !parsed.OK {
		return "", false, errors.New("extension options resolver returned ok=false")
	}
	rawURL := strings.TrimSpace(parsed.URL)
	if rawURL == "" {
		return "chrome://extensions/?id=" + cleanID, parsed.Installed, nil
	}
	canonURL, ok := CanonicalizeInternalShellURL(rawURL)
	if !ok {
		return "", false, fmt.Errorf("extension options resolver returned disallowed url %q", rawURL)
	}
	return canonURL, parsed.Installed, nil
}

// SnapshotExtensionTemplates triggers POST /snapshot-extension-templates on the authenticated
// in-container launcher service so standalone admin extension configs are atomically snapshotted.
func (c *Client) SnapshotExtensionTemplates(ctx context.Context, extIDs []string) error {
	addr, tok := c.AppLauncherConfig()
	if addr == "" || tok == "" {
		return errors.New("app window launcher not configured")
	}

	cleanIDs := make([]string, 0, len(extIDs))
	seen := make(map[string]struct{}, len(extIDs))
	for _, raw := range extIDs {
		id := strings.ToLower(strings.TrimSpace(raw))
		if !isValidChromeExtensionID(id) {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		cleanIDs = append(cleanIDs, id)
	}
	if len(extIDs) > 0 && len(cleanIDs) == 0 {
		return errors.New("invalid chrome extension id")
	}

	bodyBytes, err := json.Marshal(map[string]any{
		"ids": cleanIDs,
	})
	if err != nil {
		return err
	}

	opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	endpoint := (&url.URL{
		Scheme: "http",
		Host:   addr,
		Path:   "/snapshot-extension-templates",
	}).String()
	req, err := http.NewRequestWithContext(opCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(AppLauncherTokenHeader, tok)

	hc := &http.Client{
		Transport: c.httpClient.Transport,
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("snapshot extension templates request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("snapshot extension templates returned HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return fmt.Errorf("decode snapshot extension templates response: %w", err)
	}
	if !parsed.OK {
		return errors.New("snapshot extension templates returned ok=false")
	}
	return nil
}

// FetchExtensionIcon queries GET /extension-icon?id=<extID> on the authenticated in-container
// launcher service to extract the highest-resolution real icon from the installed extension bundle.
func (c *Client) FetchExtensionIcon(ctx context.Context, extID string) (string, []byte, error) {
	const maxIconBytes = 512 * 1024

	cleanID := strings.ToLower(strings.TrimSpace(extID))
	if !isValidChromeExtensionID(cleanID) {
		return "", nil, errors.New("invalid chrome extension id")
	}
	addr, tok := c.AppLauncherConfig()
	if addr == "" || tok == "" {
		return "", nil, errors.New("app window launcher not configured")
	}

	opCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()

	endpoint := (&url.URL{
		Scheme:   "http",
		Host:     addr,
		Path:     "/extension-icon",
		RawQuery: "id=" + cleanID,
	}).String()
	req, err := http.NewRequestWithContext(opCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set(AppLauncherTokenHeader, tok)

	hc := &http.Client{
		Transport: c.httpClient.Transport,
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("fetch extension icon request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", nil, fmt.Errorf("fetch extension icon returned HTTP %d", resp.StatusCode)
	}

	ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if !strings.HasPrefix(strings.ToLower(ct), "image/") {
		return "", nil, fmt.Errorf("unexpected extension icon content-type %q", ct)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxIconBytes+1))
	if err != nil {
		return "", nil, fmt.Errorf("read extension icon body: %w", err)
	}
	if len(raw) == 0 || len(raw) > maxIconBytes {
		return "", nil, fmt.Errorf("invalid extension icon byte length %d", len(raw))
	}
	return ct, raw, nil
}
