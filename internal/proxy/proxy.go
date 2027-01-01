package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/driver"
)

// DialContextFunc matches net.Dialer.DialContext.
type DialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

type trackedWS struct {
	client       net.Conn
	upstream     net.Conn
	workspaceKey string
	valid        func() bool
}

const maxHTMLInjectBytes = 2 << 20 // 2 MiB

type ctxKeyOrigRequest struct{}
type ctxKeyWorkspace struct{}
type ctxKeyStreamCheck struct{}

// WithStreamCheck allows revocation to cover upgrades that are still handshaking.
func WithStreamCheck(ctx context.Context, valid func() bool) context.Context {
	return context.WithValue(ctx, ctxKeyStreamCheck{}, valid)
}

type ctxKeyImmersiveStream struct{}

// WithWorkspaceKey tags an incoming HTTP/WebSocket request context with its authenticated workspaceKey
// so active WebSocket streams can be selectively severed upon workspace session revocation.
func WithWorkspaceKey(ctx context.Context, workspaceKey string) context.Context {
	return context.WithValue(ctx, ctxKeyWorkspace{}, strings.TrimSpace(workspaceKey))
}

// WorkspaceKeyFromContext extracts the workspaceKey tagged onto ctx by WithWorkspaceKey.
func WorkspaceKeyFromContext(ctx context.Context) string {
	return workspaceKeyFromCtx(ctx)
}

// WithImmersiveStream tags an incoming /_s/ stream proxy request when its workspace is running in immersive UI mode.
func WithImmersiveStream(ctx context.Context, immersive bool) context.Context {
	return context.WithValue(ctx, ctxKeyImmersiveStream{}, immersive)
}

// ImmersiveStreamFromContext reports whether ctx was tagged as an immersive /_s/ stream request.
func ImmersiveStreamFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(ctxKeyImmersiveStream{}).(bool)
	return v
}

func workspaceKeyFromCtx(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(ctxKeyWorkspace{}).(string); ok {
		return v
	}
	return ""
}

// Hooks wires proxy traffic events into lifecycle activity tracking and optional HTML head injection.
type Hooks struct {
	OnWSOpen        func()
	OnWSClose       func()
	OnHTTP          func()
	Dial            DialContextFunc
	HTMLHeadSnippet func(r *http.Request) string
}

// Handler proxies authenticated HTTP and WebSocket traffic to the configured upstream browser container.
type Handler struct {
	drv        driver.BrowserDriver
	hooks      Hooks
	httpProxy  *httputil.ReverseProxy
	dialTimout time.Duration
	dialFn     DialContextFunc

	snippetMu sync.RWMutex
	snippetFn func(r *http.Request) string

	activeWS atomic.Int64
	mu       sync.Mutex
	wsConns  map[*trackedWS]struct{}
}

// New constructs a reverse proxy Handler for drv.
func New(drv driver.BrowserDriver, hooks Hooks) (*Handler, error) {
	targetURL, err := url.Parse(drv.UpstreamScheme() + "://" + drv.UpstreamAddr())
	if err != nil {
		return nil, fmt.Errorf("invalid upstream url: %w", err)
	}

	dialFn := hooks.Dial
	if dialFn == nil {
		dialFn = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}

	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialFn,
		MaxIdleConns:          32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if strings.EqualFold(drv.UpstreamScheme(), "https") {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}

	h := &Handler{
		drv:        drv,
		hooks:      hooks,
		dialTimout: 5 * time.Second,
		dialFn:     dialFn,
		snippetFn:  hooks.HTMLHeadSnippet,
		wsConns:    make(map[*trackedWS]struct{}),
	}

	rp := &httputil.ReverseProxy{
		Transport: tr,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.SetXForwarded()
			if pr.In.Method == http.MethodGet && ((isSelkiesEntryPath(pr.In.URL.Path) && h.htmlHeadSnippet() != nil) || isSelkiesCoreJSPath(pr.In.URL.Path)) {
				pr.Out.Header.Del("Accept-Encoding")
				pr.Out = pr.Out.WithContext(context.WithValue(pr.Out.Context(), ctxKeyOrigRequest{}, pr.In))
			}
			stripGatewayHeaders(pr.Out)
			drv.InjectUpstreamAuth(pr.Out)
		},
		ModifyResponse: h.modifyResponse,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, proxyErr error) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "upstream browser stream unavailable", http.StatusBadGateway)
		},
	}
	h.httpProxy = rp
	return h, nil
}

// SetHTMLHeadSnippet sets or replaces the optional HTML <head> snippet callback.
func (h *Handler) SetHTMLHeadSnippet(fn func(r *http.Request) string) {
	h.snippetMu.Lock()
	h.snippetFn = fn
	h.snippetMu.Unlock()
}

func (h *Handler) htmlHeadSnippet() func(r *http.Request) string {
	h.snippetMu.RLock()
	fn := h.snippetFn
	h.snippetMu.RUnlock()
	return fn
}

func isSelkiesEntryPath(rawPath string) bool {
	p := strings.TrimPrefix(rawPath, "/_s")
	return p == "" || p == "/" || p == "/index.html"
}

func isSelkiesCoreJSPath(rawPath string) bool {
	p := strings.TrimPrefix(rawPath, "/_s")
	return p == "/selkies-core.js"
}

var (
	selkiesSecureCheckNeedle = []byte("window.isSecureContext?(window.VideoDecoder===void 0?")
	selkiesSecureCheckPatch  = []byte("(window.isSecureContext||window.__angeAllowInsecureStream)?(window.VideoDecoder===void 0?")
)

func (h *Handler) modifyResponse(resp *http.Response) error {
	if resp == nil || resp.Request == nil {
		return nil
	}
	if resp.Request.Method != http.MethodGet || resp.StatusCode != http.StatusOK {
		return nil
	}
	if strings.TrimSpace(resp.Header.Get("Content-Encoding")) != "" {
		return nil
	}

	// Patch Selkies preflight secure-context gate so WebKit/iOS Safari (where window.isSecureContext
	// is non-configurable) can still initialize JPEG video + HTTP audio fallback on LAN HTTP origins.
	if isSelkiesCoreJSPath(resp.Request.URL.Path) {
		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		if !strings.Contains(ct, "javascript") && !strings.Contains(ct, "ecmascript") {
			return nil
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxHTMLInjectBytes+1))
		if err != nil {
			return err
		}
		if len(body) > maxHTMLInjectBytes {
			restoreResponsePrefix(resp, body)
			return nil
		}
		_ = resp.Body.Close()
		patched := bytes.Replace(body, selkiesSecureCheckNeedle, selkiesSecureCheckPatch, 1)
		resp.Body = io.NopCloser(bytes.NewReader(patched))
		resp.ContentLength = int64(len(patched))
		resp.Header.Set("Content-Length", strconv.Itoa(len(patched)))
		if !bytes.Equal(patched, body) {
			resp.Header.Set("Cache-Control", "no-store")
			resp.Header.Del("ETag")
		}
		return nil
	}

	if !isSelkiesEntryPath(resp.Request.URL.Path) {
		return nil
	}
	fn := h.htmlHeadSnippet()
	if fn == nil {
		return nil
	}
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
		return nil
	}

	origReq := resp.Request
	if v, ok := resp.Request.Context().Value(ctxKeyOrigRequest{}).(*http.Request); ok && v != nil {
		origReq = v
	}
	snippet := fn(origReq)
	if snippet == "" {
		return nil
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHTMLInjectBytes+1))
	if err != nil {
		return err
	}
	if len(body) > maxHTMLInjectBytes {
		restoreResponsePrefix(resp, body)
		return nil
	}
	_ = resp.Body.Close()

	injected, ok := injectAfterHeadTag(body, snippet)
	if !ok {
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return nil
	}

	resp.Body = io.NopCloser(bytes.NewReader(injected))
	resp.ContentLength = int64(len(injected))
	resp.Header.Set("Content-Length", strconv.Itoa(len(injected)))
	resp.Header.Set("Cache-Control", "no-store")
	resp.Header.Del("ETag")
	return nil
}

// Keep the transport's Close when a large body must pass through unmodified.
func restoreResponsePrefix(resp *http.Response, prefix []byte) {
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(prefix), resp.Body), resp.Body}
}

func injectAfterHeadTag(body []byte, snippet string) ([]byte, bool) {
	// Search the original bytes. Unicode case conversion can shift byte offsets.
	searchFrom := 0
	for searchFrom < len(body) {
		idx := bytes.IndexByte(body[searchFrom:], '<')
		if idx < 0 {
			return nil, false
		}
		pos := searchFrom + idx
		afterTag := pos + len("<head")
		if afterTag > len(body) || !bytes.EqualFold(body[pos:afterTag], []byte("<head")) {
			searchFrom = pos + 1
			continue
		}
		if afterTag < len(body) {
			next := body[afterTag]
			if next != '>' && next != ' ' && next != '\t' && next != '\n' && next != '\r' && next != '/' {
				searchFrom = afterTag
				continue
			}
		}
		closeRel := bytes.IndexByte(body[afterTag:], '>')
		if closeRel < 0 {
			return nil, false
		}
		insertAt := afterTag + closeRel + 1
		out := make([]byte, 0, len(body)+len(snippet))
		out = append(out, body[:insertAt]...)
		out = append(out, snippet...)
		out = append(out, body[insertAt:]...)
		return out, true
	}
	return nil, false
}

// ServeHTTP blocks forbidden CDP endpoints, upgrades WebSockets with active tracking, or proxies HTTP.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if IsBlockedCDPPath(r.URL.Path) {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "403 Forbidden: DevTools endpoint is not exposed", http.StatusForbidden)
		return
	}

	if isWebSocketRequest(r) {
		h.serveWebSocket(w, r)
		return
	}

	if h.hooks.OnHTTP != nil {
		h.hooks.OnHTTP()
	}
	h.httpProxy.ServeHTTP(w, r)
}

// ActiveWS returns the exact count of currently open proxied WebSocket connections.
func (h *Handler) ActiveWS() int64 {
	return h.activeWS.Load()
}

// CloseAllWS actively closes every open proxied WebSocket connection (used by immediate sleep).
func (h *Handler) CloseAllWS() int {
	h.mu.Lock()
	list := make([]*trackedWS, 0, len(h.wsConns))
	for c := range h.wsConns {
		list = append(list, c)
	}
	h.mu.Unlock()

	for _, c := range list {
		_ = c.client.Close()
		_ = c.upstream.Close()
	}
	return len(list)
}

// CloseWorkspaceWS actively closes all open proxied WebSocket connections tagged with workspaceKey.
func (h *Handler) CloseWorkspaceWS(workspaceKey string) int {
	workspaceKey = strings.TrimSpace(workspaceKey)
	if workspaceKey == "" {
		return 0
	}
	h.mu.Lock()
	list := make([]*trackedWS, 0, len(h.wsConns))
	for c := range h.wsConns {
		if c.workspaceKey == workspaceKey {
			list = append(list, c)
		}
	}
	h.mu.Unlock()

	for _, c := range list {
		_ = c.client.Close()
		_ = c.upstream.Close()
	}
	return len(list)
}

// CloseInvalidWS checks each stream outside the connection registry lock.
func (h *Handler) CloseInvalidWS() {
	h.mu.Lock()
	list := make([]*trackedWS, 0, len(h.wsConns))
	for c := range h.wsConns {
		list = append(list, c)
	}
	h.mu.Unlock()
	for _, c := range list {
		if c.valid != nil && !c.valid() {
			_ = c.client.Close()
			_ = c.upstream.Close()
		}
	}
}

func (h *Handler) serveWebSocket(w http.ResponseWriter, r *http.Request) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "websocket hijack unsupported", http.StatusInternalServerError)
		return
	}

	upConn, err := h.dialUpstream(r.Context())
	if err != nil {
		http.Error(w, "upstream websocket unavailable", http.StatusBadGateway)
		return
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	if r.Host != "" && outReq.Header.Get("X-Forwarded-Host") == "" {
		outReq.Header.Set("X-Forwarded-Host", r.Host)
	}
	outReq.Host = h.drv.UpstreamAddr()
	stripGatewayHeaders(outReq)
	h.drv.InjectUpstreamAuth(outReq)
	if clientIP, _, splitErr := net.SplitHostPort(r.RemoteAddr); splitErr == nil && clientIP != "" {
		if prior := outReq.Header.Get("X-Forwarded-For"); prior != "" {
			outReq.Header.Set("X-Forwarded-For", prior+", "+clientIP)
		} else {
			outReq.Header.Set("X-Forwarded-For", clientIP)
		}
	}

	_ = upConn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := outReq.Write(upConn); err != nil {
		_ = upConn.Close()
		http.Error(w, "upstream websocket handshake write failed", http.StatusBadGateway)
		return
	}

	upBR := bufio.NewReaderSize(upConn, 16*1024)
	resp, err := http.ReadResponse(upBR, outReq)
	if err != nil {
		_ = upConn.Close()
		http.Error(w, "upstream websocket handshake read failed", http.StatusBadGateway)
		return
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer resp.Body.Close()
		defer upConn.Close()
		copyResponseHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, io.LimitReader(resp.Body, 64*1024))
		return
	}

	_ = upConn.SetDeadline(time.Time{})

	clientConn, clientRW, err := hj.Hijack()
	if err != nil {
		_ = upConn.Close()
		return
	}

	valid, _ := r.Context().Value(ctxKeyStreamCheck{}).(func() bool)
	item := &trackedWS{
		valid:        valid,
		client:       clientConn,
		upstream:     upConn,
		workspaceKey: workspaceKeyFromCtx(r.Context()),
	}
	countStream := h.drv.IsActiveStreamPath(r)

	h.mu.Lock()
	h.wsConns[item] = struct{}{}
	h.mu.Unlock()

	if countStream {
		h.activeWS.Add(1)
		if h.hooks.OnWSOpen != nil {
			h.hooks.OnWSOpen()
		}
	}

	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			h.mu.Lock()
			delete(h.wsConns, item)
			h.mu.Unlock()

			_ = clientConn.Close()
			_ = upConn.Close()

			if countStream {
				if h.activeWS.Add(-1) < 0 {
					h.activeWS.Store(0)
				}
				if h.hooks.OnWSClose != nil {
					h.hooks.OnWSClose()
				}
			}
		})
	}
	defer cleanup()
	// Register first. Revocation either sees this stream or the check fails.
	if valid != nil && !valid() {
		return
	}

	if err := writeUpgradeResponse(clientRW.Writer, resp); err != nil {
		return
	}
	if err := clientRW.Flush(); err != nil {
		return
	}

	if buffered := upBR.Buffered(); buffered > 0 {
		buf, _ := upBR.Peek(buffered)
		if _, err := clientConn.Write(buf); err != nil {
			return
		}
	}
	if buffered := clientRW.Reader.Buffered(); buffered > 0 {
		buf, _ := clientRW.Reader.Peek(buffered)
		if _, err := upConn.Write(buf); err != nil {
			return
		}
	}

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upConn, clientConn)
		_ = upConn.Close()
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(clientConn, upConn)
		_ = clientConn.Close()
		done <- struct{}{}
	}()

	<-done
	cleanup()
	<-done
}

func (h *Handler) dialUpstream(ctx context.Context) (net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, h.dialTimout)
	defer cancel()

	rawConn, err := h.dialFn(dialCtx, "tcp", h.drv.UpstreamAddr())
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(h.drv.UpstreamScheme(), "https") {
		tlsConn := tls.Client(rawConn, &tls.Config{InsecureSkipVerify: true})
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			_ = rawConn.Close()
			return nil, err
		}
		return tlsConn, nil
	}
	return rawConn, nil
}

func writeUpgradeResponse(bw *bufio.Writer, resp *http.Response) error {
	statusText := resp.Status
	if statusText == "" {
		statusText = "101 Switching Protocols"
	}
	if _, err := fmt.Fprintf(bw, "HTTP/1.1 %s\r\n", statusText); err != nil {
		return err
	}
	if err := resp.Header.Write(bw); err != nil {
		return err
	}
	_, err := bw.WriteString("\r\n")
	return err
}

func copyResponseHeaders(dst, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

func isWebSocketRequest(r *http.Request) bool {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for _, part := range strings.Split(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(part), "upgrade") {
			return true
		}
	}
	return false
}

// IsBlockedCDPPath returns true if rawPath attempts to access Chrome DevTools Protocol endpoints (/json*, /devtools*).
func IsBlockedCDPPath(rawPath string) bool {
	check := func(p string) bool {
		lower := strings.ToLower(p)
		return lower == "/json" ||
			strings.HasPrefix(lower, "/json/") ||
			lower == "/devtools" ||
			strings.HasPrefix(lower, "/devtools/")
	}
	if rawPath == "" {
		return false
	}
	if check(rawPath) {
		return true
	}
	cleaned := path.Clean("/" + rawPath)
	return check(cleaned)
}

func stripGatewayHeaders(req *http.Request) {
	StripGatewayCookie(req)
	for name := range req.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-ange-") {
			delete(req.Header, name)
		}
	}
	req.Header.Del("Proxy-Authorization")
}

// StripGatewayCookie removes internal gateway cookies (ange_chrome_sid, ange_chrome_admin_sid,
// ange_chrome_lang, ange_chrome_theme) from req's Cookie header(s), preserving all other upstream cookies untouched.
func StripGatewayCookie(req *http.Request) {
	rawHeaders := req.Header.Values("Cookie")
	if len(rawHeaders) == 0 {
		return
	}
	var kept []string
	for _, line := range rawHeaders {
		for _, part := range strings.Split(line, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			eq := strings.IndexByte(part, '=')
			name := part
			if eq >= 0 {
				name = strings.TrimSpace(part[:eq])
			}
			if name == auth.CookieName ||
				name == auth.AdminCookieName ||
				name == "ange_chrome_lang" ||
				name == "ange_chrome_theme" {
				continue
			}
			kept = append(kept, part)
		}
	}
	req.Header.Del("Cookie")
	if len(kept) > 0 {
		req.Header.Set("Cookie", strings.Join(kept, "; "))
	}
}
