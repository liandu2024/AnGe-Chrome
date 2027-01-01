package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"
)

const (
	DefaultProbeWaitMs = 1500
	MaxProbeWaitMs     = 10000
	MaxCapturedItems   = 20
	MaxSnippetRunes    = 600
)

// ProbeOptions configures a real-browser diagnostic navigation run.
type ProbeOptions struct {
	URL            string
	WaitMs         int
	Screenshot     bool
	ProxyServer    string
	AllowedProxies []string
	KeepTab        bool
	SingleTabMode  bool
	OnKeepTab      func(string) `json:"-"` // Synchronous notification before navigating the persistent target.
}

// FailedRequest records a failed network subresource or HTTP >= 400 response during probing.
type FailedRequest struct {
	URL       string `json:"url"`
	Type      string `json:"type"`
	Status    int    `json:"status"`
	ErrorText string `json:"errorText"`
}

// ProbeResult holds the structured diagnostic output of POST /api/v1/probe.
type ProbeResult struct {
	OK               bool            `json:"ok"`
	URL              string          `json:"url"`
	FinalURL         string          `json:"finalUrl"`
	Status           int             `json:"status"`
	StatusText       string          `json:"statusText"`
	MimeType         string          `json:"mimeType"`
	RemoteIP         string          `json:"remoteIp"`
	Title            string          `json:"title"`
	TextSnippet      string          `json:"textSnippet"`
	ElapsedMs        int64           `json:"elapsedMs"`
	FailedRequests   []FailedRequest `json:"failedRequests"`
	ConsoleErrors    []string        `json:"consoleErrors"`
	ScreenshotBase64 string          `json:"screenshotBase64"`
	LaunchPath       string          `json:"launchPath"`
}

// Probe navigates to opts.URL inside a real Chrome instance, using an isolated ephemeral
// BrowserContext by default (or keeping the tab in the primary context when KeepTab is true),
// and captures HTTP status, remote IP, redirects, DOM title/snippet, failed requests, console errors,
// and an optional PNG screenshot.
func (c *Client) Probe(ctx context.Context, opts ProbeOptions) (*ProbeResult, error) {
	startedAt := time.Now()

	cleanURL, err := ValidateTargetURLWithResolver(ctx, opts.URL, c.AllowPrivate(), c.resolver)
	if err != nil {
		return nil, err
	}

	var cleanProxy string
	if strings.TrimSpace(opts.ProxyServer) != "" {
		if opts.KeepTab {
			return nil, fmt.Errorf("%w: keepTab cannot be combined with proxyServer", ErrInvalidProbeProxy)
		}
		cleanProxy, err = ValidateProbeProxyServer(opts.ProxyServer, opts.AllowedProxies)
		if err != nil {
			return nil, err
		}
	}

	waitMs := opts.WaitMs
	if waitMs < 0 {
		waitMs = 0
	} else if waitMs > MaxProbeWaitMs {
		waitMs = MaxProbeWaitMs
	}

	var (
		browserWS        *wsConn
		browserRPCID     int
		browserContextID string
		targetID         string
		pageWSURL        string
	)
	nextBrowserID := func() int {
		browserRPCID++
		return browserRPCID
	}

	if opts.KeepTab {
		singleTab := opts.SingleTabMode || c.IsSingleTabGuardActive()
		if pages, listErr := c.listPages(ctx); listErr == nil && len(pages) > 0 {
			if singleTab {
				if chosen := selectReloadPageTarget(pages, c.SingleTabPrimaryTarget()); chosen != nil && chosen.WebSocketDebuggerURL != "" {
					targetID = chosen.ID
					pageWSURL = chosen.WebSocketDebuggerURL
				}
			} else if len(pages) == 1 && isReusableInitialURL(pages[0].URL) && pages[0].WebSocketDebuggerURL != "" {
				targetID = pages[0].ID
				pageWSURL = pages[0].WebSocketDebuggerURL
			}
		}
		if targetID == "" {
			endTransition := c.BeginManagedSingleTabTransition(5 * time.Second)
			defer endTransition()
			bwsURL, err := c.browserWSURL(ctx)
			if err != nil {
				return nil, err
			}
			bws, err := c.dialCDPWS(ctx, bwsURL)
			if err != nil {
				return nil, err
			}
			var createTargetRes struct {
				TargetID string `json:"targetId"`
			}
			err = bws.callRPCWithEvents(nextBrowserID(), "Target.createTarget", map[string]any{
				"url": "about:blank",
			}, &createTargetRes, nil)
			_ = bws.writeFrame(0x8, nil)
			_ = bws.Close()
			if err != nil {
				return nil, err
			}
			if createTargetRes.TargetID == "" {
				return nil, errors.New("cdp Target.createTarget returned empty targetId")
			}
			targetID = createTargetRes.TargetID
			if singleTab {
				c.SetSingleTabPrimaryTarget(targetID)
			}
		}
	} else {
		// Default isolated mode: create an ephemeral cookie-free BrowserContext and always dispose on exit.
		bwsURL, err := c.browserWSURL(ctx)
		if err != nil {
			return nil, err
		}
		browserWS, err = c.dialCDPWS(ctx, bwsURL)
		if err != nil {
			return nil, err
		}
		defer func() {
			_ = browserWS.setDeadline(time.Now().Add(4 * time.Second))
			if targetID != "" {
				_ = browserWS.callRPC(nextBrowserID(), "Target.closeTarget", map[string]any{"targetId": targetID})
			}
			if browserContextID != "" {
				_ = browserWS.callRPC(nextBrowserID(), "Target.disposeBrowserContext", map[string]any{"browserContextId": browserContextID})
				c.unregisterEphemeralBrowserContext(browserContextID)
			}
			_ = browserWS.writeFrame(0x8, nil)
			_ = browserWS.Close()
		}()

		createCtxParams := map[string]any{
			"disposeOnDetach": true,
		}
		if cleanProxy != "" {
			createCtxParams["proxyServer"] = cleanProxy
		}
		var createCtxRes struct {
			BrowserContextID string `json:"browserContextId"`
		}
		if err := browserWS.callRPCWithEvents(nextBrowserID(), "Target.createBrowserContext", createCtxParams, &createCtxRes, nil); err != nil {
			return nil, err
		}
		if createCtxRes.BrowserContextID == "" {
			return nil, errors.New("cdp Target.createBrowserContext returned empty browserContextId")
		}
		browserContextID = createCtxRes.BrowserContextID
		c.registerEphemeralBrowserContext(browserContextID)

		var createTargetRes struct {
			TargetID string `json:"targetId"`
		}
		if err := browserWS.callRPCWithEvents(nextBrowserID(), "Target.createTarget", map[string]any{
			"url":              "about:blank",
			"browserContextId": browserContextID,
		}, &createTargetRes, nil); err != nil {
			return nil, err
		}
		if createTargetRes.TargetID == "" {
			return nil, errors.New("cdp Target.createTarget returned empty targetId")
		}
		targetID = createTargetRes.TargetID
	}

	if opts.KeepTab && opts.OnKeepTab != nil {
		opts.OnKeepTab(targetID)
	}
	if pageWSURL == "" {
		pageWSURL = c.resolvePageWSURL(ctx, targetID)
	}

	pageWS, err := c.dialCDPWS(ctx, pageWSURL)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = pageWS.setDeadline(time.Now().Add(2 * time.Second))
		_ = pageWS.writeFrame(0x8, nil)
		_ = pageWS.Close()
	}()

	return c.runPageProbe(ctx, pageWS, cleanURL, waitMs, opts.Screenshot, opts.KeepTab, startedAt)
}

func (c *Client) resolvePageWSURL(ctx context.Context, targetID string) string {
	lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	if pages, err := c.listPages(lookupCtx); err == nil {
		for _, p := range pages {
			if p.ID == targetID && p.WebSocketDebuggerURL != "" {
				return p.WebSocketDebuggerURL
			}
		}
	}
	return "ws://" + c.addr + "/devtools/page/" + targetID
}

func (c *Client) runPageProbe(
	ctx context.Context,
	pageWS *wsConn,
	cleanURL string,
	waitMs int,
	screenshot bool,
	keepTab bool,
	startedAt time.Time,
) (result *ProbeResult, err error) {
	// Only this probe owns the page socket. Cancel a stalled read immediately
	// while leaving the browser socket available for isolated context cleanup.
	stop := context.AfterFunc(ctx, func() { _ = pageWS.Close() })
	defer func() {
		stop()
		if ctx.Err() != nil {
			result, err = nil, ctx.Err()
		}
	}()
	rpcID := 0
	nextID := func() int {
		rpcID++
		return rpcID
	}

	if err := pageWS.callRPC(nextID(), "Page.enable", nil); err != nil {
		return nil, err
	}
	if err := pageWS.callRPC(nextID(), "Network.enable", nil); err != nil {
		return nil, err
	}
	if err := pageWS.callRPC(nextID(), "Runtime.enable", nil); err != nil {
		return nil, err
	}
	if keepTab {
		_ = pageWS.callRPC(nextID(), "Page.bringToFront", nil)
	}

	// A reused target can emit buffered events for its previous document
	// while the CDP domains are being enabled. Start collecting at navigate.
	col := newProbeCollector(cleanURL)
	var navRes struct {
		FrameID   string `json:"frameId"`
		ErrorText string `json:"errorText"`
	}
	if err := pageWS.callRPCWithEvents(nextID(), "Page.navigate", map[string]any{"url": cleanURL}, &navRes, col.onEvent); err != nil {
		return nil, err
	}
	if navRes.FrameID != "" {
		col.mainFrameID = navRes.FrameID
	}
	if navRes.ErrorText != "" {
		col.navError = navRes.ErrorText
		col.addFailedRequest(FailedRequest{
			URL:       cleanURL,
			Type:      "Document",
			Status:    0,
			ErrorText: navRes.ErrorText,
		})
	}

	hardDeadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		hardDeadline = time.Now().Add(20 * time.Second)
	}

	// Reserve time before hardDeadline so Runtime.evaluate and optional Page.captureScreenshot
	// can still harvest diagnostics even if a slow subresource stalls Page.loadEventFired.
	tailReserve := 1500 * time.Millisecond
	if screenshot {
		tailReserve = 2500 * time.Millisecond
	}
	if rem := time.Until(hardDeadline); rem > 0 && tailReserve > rem/3 {
		tailReserve = rem / 3
	}
	navStageLimit := hardDeadline.Add(-tailReserve)

	for !col.loadFired && col.navError == "" {
		if !time.Now().Before(navStageLimit) {
			break
		}
		_ = pageWS.setReadDeadline(navStageLimit)
		msg, err := pageWS.readTextMessage()
		if err != nil {
			if isNetTimeout(err) {
				break
			}
			return nil, err
		}
		col.dispatchRawMessage(msg)
	}

	if waitMs > 0 && col.navError == "" {
		waitEnd := time.Now().Add(time.Duration(waitMs) * time.Millisecond)
		if waitEnd.After(navStageLimit) {
			waitEnd = navStageLimit
		}
		for time.Now().Before(waitEnd) {
			_ = pageWS.setReadDeadline(waitEnd)
			msg, err := pageWS.readTextMessage()
			if err != nil {
				if isNetTimeout(err) {
					break
				}
				break
			}
			col.dispatchRawMessage(msg)
		}
	}

	// Restore deadline for DOM extraction and optional PNG screenshot capture.
	_ = pageWS.setDeadline(hardDeadline)

	const domExpr = `(() => {
		let bodyText = "";
		try { bodyText = (document.body && document.body.innerText) ? String(document.body.innerText) : ""; } catch (_) {}
		return {
			finalUrl: String(location.href || ""),
			title: String(document.title || ""),
			textSnippet: bodyText.trim().slice(0, 600)
		};
	})()`

	var evalRes struct {
		Result struct {
			Value struct {
				FinalURL    string `json:"finalUrl"`
				Title       string `json:"title"`
				TextSnippet string `json:"textSnippet"`
			} `json:"value"`
		} `json:"result"`
	}
	if err := pageWS.callRPCWithEvents(nextID(), "Runtime.evaluate", map[string]any{
		"expression":    domExpr,
		"returnByValue": true,
	}, &evalRes, col.onEvent); err == nil {
		v := evalRes.Result.Value
		if u := strings.TrimSpace(v.FinalURL); u != "" && u != "about:blank" && !strings.HasPrefix(u, "chrome-error://") {
			col.finalURL = u
		}
		if v.Title != "" {
			col.title = v.Title
		}
		if v.TextSnippet != "" {
			col.textSnippet = truncateRunes(strings.TrimSpace(v.TextSnippet), MaxSnippetRunes)
		}
	}

	var screenshotB64 string
	if screenshot {
		var shotRes struct {
			Data string `json:"data"`
		}
		if err := pageWS.callRPCWithEvents(nextID(), "Page.captureScreenshot", map[string]any{
			"format": "png",
		}, &shotRes, col.onEvent); err != nil {
			return nil, err
		}
		screenshotB64 = shotRes.Data
	}

	ok := col.navError == "" && col.status >= 200 && col.status < 400
	if col.status == 0 && col.navError == "" {
		col.addFailedRequest(FailedRequest{URL: cleanURL, Type: "Document", ErrorText: "no main document HTTP response received"})
	}

	return &ProbeResult{
		OK:               ok,
		URL:              cleanURL,
		FinalURL:         col.finalURL,
		Status:           col.status,
		StatusText:       col.statusText,
		MimeType:         col.mimeType,
		RemoteIP:         col.remoteIP,
		Title:            col.title,
		TextSnippet:      col.textSnippet,
		ElapsedMs:        time.Since(startedAt).Milliseconds(),
		FailedRequests:   col.failedRequests,
		ConsoleErrors:    col.consoleErrors,
		ScreenshotBase64: screenshotB64,
		LaunchPath:       "",
	}, nil
}

type trackedRequest struct {
	url          string
	resourceType string
	frameID      string
}

type probeCollector struct {
	initialURL     string
	mainFrameID    string
	mainDocReqID   string
	navError       string
	loadFired      bool
	finalURL       string
	status         int
	statusText     string
	mimeType       string
	remoteIP       string
	title          string
	textSnippet    string
	requests       map[string]trackedRequest
	failedRequests []FailedRequest
	failedSeen     map[string]struct{}
	consoleErrors  []string
}

func newProbeCollector(initialURL string) *probeCollector {
	return &probeCollector{
		initialURL:     initialURL,
		finalURL:       initialURL,
		requests:       make(map[string]trackedRequest),
		failedRequests: make([]FailedRequest, 0),
		failedSeen:     make(map[string]struct{}),
		consoleErrors:  make([]string, 0),
	}
}

func (p *probeCollector) dispatchRawMessage(raw []byte) {
	var env rpcEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return
	}
	if env.ID == 0 && env.Method != "" {
		p.onEvent(env.Method, env.Params)
	}
}

func (p *probeCollector) onEvent(method string, params json.RawMessage) {
	switch method {
	case "Page.loadEventFired":
		p.loadFired = true

	case "Network.requestWillBeSent":
		var ev struct {
			RequestID string `json:"requestId"`
			FrameID   string `json:"frameId"`
			Type      string `json:"type"`
			Request   struct {
				URL string `json:"url"`
			} `json:"request"`
			RedirectResponse *struct {
				URL    string `json:"url"`
				Status int    `json:"status"`
			} `json:"redirectResponse"`
		}
		if json.Unmarshal(params, &ev) != nil || ev.RequestID == "" {
			return
		}
		resType := ev.Type
		if prev, ok := p.requests[ev.RequestID]; ok && resType == "" {
			resType = prev.resourceType
		}
		p.requests[ev.RequestID] = trackedRequest{
			url:          ev.Request.URL,
			resourceType: resType,
			frameID:      ev.FrameID,
		}
		isMainDoc := strings.EqualFold(resType, "Document") &&
			(p.mainFrameID == "" || ev.FrameID == "" || ev.FrameID == p.mainFrameID)
		if isMainDoc {
			// Script-driven top-level navigation creates a new request ID.
			sameMainFrame := p.mainFrameID != "" && ev.FrameID == p.mainFrameID
			if p.mainDocReqID == "" || p.mainDocReqID == ev.RequestID || ev.RedirectResponse != nil || sameMainFrame {
				if p.mainDocReqID != ev.RequestID {
					p.status, p.statusText, p.mimeType, p.remoteIP = 0, "", "", ""
					p.navError = ""
					p.loadFired = false
				}
				p.mainDocReqID = ev.RequestID
				if ev.Request.URL != "" && ev.Request.URL != "about:blank" {
					p.finalURL = ev.Request.URL
				}
			}
		}

	case "Network.responseReceived":
		var ev struct {
			RequestID string `json:"requestId"`
			FrameID   string `json:"frameId"`
			Type      string `json:"type"`
			Response  struct {
				URL             string `json:"url"`
				Status          int    `json:"status"`
				StatusText      string `json:"statusText"`
				MimeType        string `json:"mimeType"`
				RemoteIPAddress string `json:"remoteIPAddress"`
			} `json:"response"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		resType := ev.Type
		reqURL := ev.Response.URL
		if tr, ok := p.requests[ev.RequestID]; ok {
			if resType == "" {
				resType = tr.resourceType
			}
			if reqURL == "" {
				reqURL = tr.url
			}
			if ev.FrameID == "" {
				ev.FrameID = tr.frameID
			}
		}
		isMainDoc := strings.EqualFold(resType, "Document") &&
			(p.mainFrameID == "" || ev.FrameID == "" || ev.FrameID == p.mainFrameID) &&
			(p.mainDocReqID == "" || ev.RequestID == "" || ev.RequestID == p.mainDocReqID)
		if isMainDoc {
			p.status = ev.Response.Status
			p.statusText = ev.Response.StatusText
			p.mimeType = ev.Response.MimeType
			if ip := strings.Trim(ev.Response.RemoteIPAddress, "[]"); ip != "" {
				p.remoteIP = ip
			}
			if reqURL != "" && reqURL != "about:blank" {
				p.finalURL = reqURL
			}
		}
		if ev.Response.Status >= 400 {
			p.addFailedRequest(FailedRequest{
				URL:       firstNonEmpty(reqURL, p.initialURL),
				Type:      firstNonEmpty(resType, "Other"),
				Status:    ev.Response.Status,
				ErrorText: ev.Response.StatusText,
			})
		}

	case "Network.loadingFinished":
		var ev struct {
			RequestID string `json:"requestId"`
		}
		if json.Unmarshal(params, &ev) == nil {
			delete(p.requests, ev.RequestID)
		}

	case "Network.loadingFailed":
		var ev struct {
			RequestID string `json:"requestId"`
			Type      string `json:"type"`
			ErrorText string `json:"errorText"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		reqURL := p.initialURL
		resType := ev.Type
		if tr, ok := p.requests[ev.RequestID]; ok {
			if tr.url != "" {
				reqURL = tr.url
			}
			if resType == "" {
				resType = tr.resourceType
			}
		}
		delete(p.requests, ev.RequestID)
		if ev.RequestID != "" && ev.RequestID == p.mainDocReqID && p.navError == "" && ev.ErrorText != "" {
			p.navError = ev.ErrorText
		}
		p.addFailedRequest(FailedRequest{
			URL:       reqURL,
			Type:      firstNonEmpty(resType, "Other"),
			Status:    0,
			ErrorText: firstNonEmpty(ev.ErrorText, "loading failed"),
		})

	case "Runtime.consoleAPICalled":
		var ev struct {
			Type string `json:"type"`
			Args []struct {
				Type                string `json:"type"`
				Value               any    `json:"value"`
				Description         string `json:"description"`
				UnserializableValue string `json:"unserializableValue"`
			} `json:"args"`
		}
		if json.Unmarshal(params, &ev) != nil || !strings.EqualFold(ev.Type, "error") {
			return
		}
		parts := make([]string, 0, len(ev.Args))
		for _, a := range ev.Args {
			switch {
			case a.Description != "":
				parts = append(parts, a.Description)
			case a.Value != nil:
				parts = append(parts, fmt.Sprint(a.Value))
			case a.UnserializableValue != "":
				parts = append(parts, a.UnserializableValue)
			}
		}
		if msg := strings.TrimSpace(strings.Join(parts, " ")); msg != "" {
			p.addConsoleError(msg)
		}

	case "Runtime.exceptionThrown":
		var ev struct {
			ExceptionDetails struct {
				Text      string `json:"text"`
				Exception *struct {
					Description string `json:"description"`
					Value       any    `json:"value"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		var msg string
		if ev.ExceptionDetails.Exception != nil {
			if ev.ExceptionDetails.Exception.Description != "" {
				msg = ev.ExceptionDetails.Exception.Description
			} else if ev.ExceptionDetails.Exception.Value != nil {
				msg = fmt.Sprint(ev.ExceptionDetails.Exception.Value)
			}
		}
		if msg == "" {
			msg = ev.ExceptionDetails.Text
		} else if ev.ExceptionDetails.Text != "" && !strings.Contains(msg, ev.ExceptionDetails.Text) {
			msg = ev.ExceptionDetails.Text + ": " + msg
		}
		if trimmed := strings.TrimSpace(msg); trimmed != "" {
			p.addConsoleError(trimmed)
		}
	}
}

func (p *probeCollector) addFailedRequest(item FailedRequest) {
	if len(p.failedRequests) >= MaxCapturedItems {
		return
	}
	key := fmt.Sprintf("%s|%s|%d|%s", item.URL, item.Type, item.Status, item.ErrorText)
	if _, exists := p.failedSeen[key]; exists {
		return
	}
	p.failedSeen[key] = struct{}{}
	p.failedRequests = append(p.failedRequests, item)
}

func (p *probeCollector) addConsoleError(msg string) {
	if len(p.consoleErrors) >= MaxCapturedItems {
		return
	}
	p.consoleErrors = append(p.consoleErrors, truncateRunes(msg, 500))
}

func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func isNetTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
