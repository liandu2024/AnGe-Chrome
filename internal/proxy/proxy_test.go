package proxy

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/config"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/testpipe"
)

func TestStripGatewayCookieAndBlockCDP(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Cookie", "selkies_pref=dark; "+auth.CookieName+"=secret.hmac; theme=teal")
	StripGatewayCookie(req)
	got := req.Header.Get("Cookie")
	if got != "selkies_pref=dark; theme=teal" {
		t.Fatalf("Cookie = %q, want 'selkies_pref=dark; theme=teal'", got)
	}

	reqOnly := httptest.NewRequest(http.MethodGet, "/", nil)
	reqOnly.Header.Set("Cookie", auth.CookieName+"=only-this")
	StripGatewayCookie(reqOnly)
	if reqOnly.Header.Get("Cookie") != "" {
		t.Fatalf("expected empty Cookie header when only gateway cookie was present, got %q", reqOnly.Header.Get("Cookie"))
	}

	blocked := []string{"/json", "/json/version", "/json/list", "/json/new", "/devtools", "/devtools/browser/123", "/foo/../json/version"}
	for _, p := range blocked {
		if !IsBlockedCDPPath(p) {
			t.Errorf("expected path %q to be blocked", p)
		}
	}
	allowed := []string{"/", "/websockets", "/assets/app.js", "/json-config.js"}
	for _, p := range allowed {
		if IsBlockedCDPPath(p) {
			t.Errorf("expected path %q to be allowed", p)
		}
	}
}

func TestReverseProxyHTTPAuthCookieAndWebSocketLifecycle(t *testing.T) {
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "ange" || p != "upstreampw" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-AnGe-Embed-Sig") != "" || r.Header.Get("X-AnGe-Embed-User") != "" {
			t.Error("gateway embed credentials reached upstream")
		}
		if strings.Contains(r.Header.Get("Cookie"), auth.CookieName) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("leaked gateway cookie"))
			return
		}

		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			hj := w.(http.Hijacker)
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()

			h := sha1.New()
			_, _ = io.WriteString(h, r.Header.Get("Sec-WebSocket-Key")+"258EAFA5-E914-47DA-95CA-C5AB0DC85B11")
			accept := base64.StdEncoding.EncodeToString(h.Sum(nil))
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
			_ = rw.Flush()

			buf := make([]byte, 256)
			for {
				n, err := conn.Read(buf)
				if n > 0 {
					_, _ = conn.Write(buf[:n])
				}
				if err != nil {
					return
				}
			}
		}

		w.Header().Set("X-Seen-Cookie", r.Header.Get("Cookie"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("selkies-index-ok"))
	}))
	defer upstream.Close()

	drv, err := driver.NewWithDialer(&config.Config{
		Driver:       config.DriverSelkies,
		UpstreamAddr: upstream.HostPort,
		CDPAddr:      "127.0.0.1:9222",
		UpstreamUser: "ange",
		UpstreamPass: "upstreampw",
	}, upstream.Listener.DialContext)
	if err != nil {
		t.Fatalf("driver.NewWithDialer: %v", err)
	}

	var opened, closed, httpHits atomic.Int32
	px, err := New(drv, Hooks{
		OnWSOpen:  func() { opened.Add(1) },
		OnWSClose: func() { closed.Add(1) },
		OnHTTP:    func() { httpHits.Add(1) },
		Dial:      upstream.Listener.DialContext,
	})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}

	gw := testpipe.NewServer(px)
	defer gw.Close()
	gwClient := gw.Client()

	// 1. Blocked CDP endpoint returns 403
	resp403, err := gwClient.Get(gw.BaseURL + "/json/version")
	if err != nil {
		t.Fatalf("GET /json/version: %v", err)
	}
	_ = resp403.Body.Close()
	if resp403.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on /json/version, got %d", resp403.StatusCode)
	}

	// 2. Normal HTTP proxies Basic Auth & strips ONLY ange_chrome_sid
	req, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/index.html", nil)
	req.Header.Set("X-AnGe-Embed-Sig", "test")
	req.Header.Set("Cookie", "upstream_pref=1; "+auth.CookieName+"=tok123")
	resp, err := gwClient.Do(req)
	if err != nil {
		t.Fatalf("GET /index.html: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "selkies-index-ok" {
		t.Fatalf("unexpected HTTP response: status=%d body=%q", resp.StatusCode, string(body))
	}
	if resp.Header.Get("X-Seen-Cookie") != "upstream_pref=1" {
		t.Fatalf("X-Seen-Cookie = %q, want upstream_pref=1", resp.Header.Get("X-Seen-Cookie"))
	}
	if httpHits.Load() != 1 {
		t.Fatalf("httpHits = %d, want 1", httpHits.Load())
	}

	// 3. WebSocket 101 upgrade, bidirectional traffic, ActiveWS tracking, and CloseAllWS()
	conn, err := gw.Listener.Dial()
	if err != nil {
		t.Fatalf("Dial gw: %v", err)
	}
	defer conn.Close()

	upgradeReq := "GET /websockets HTTP/1.1\r\n" +
		"Host: " + gw.HostPort + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"X-AnGe-Embed-User: test\r\n" +
		"Cookie: " + auth.CookieName + "=tok123; keep=ok\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(conn, upgradeReq); err != nil {
		t.Fatalf("write upgrade: %v", err)
	}

	br := bufio.NewReader(conn)
	upResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read upgrade resp: %v", err)
	}
	if upResp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 Switching Protocols, got %d", upResp.StatusCode)
	}

	msg := "ping-selkies-stream\n"
	errCh := make(chan error, 1)
	go func() {
		_, wErr := io.WriteString(conn, msg)
		errCh <- wErr
	}()
	echo, err := br.ReadString('\n')
	if wErr := <-errCh; wErr != nil {
		t.Fatalf("write ws payload: %v", wErr)
	}
	if err != nil || echo != msg {
		t.Fatalf("ws echo = %q err=%v, want %q", echo, err, msg)
	}

	if px.ActiveWS() != 1 || opened.Load() != 1 {
		t.Fatalf("ActiveWS = %d opened = %d, want 1/1", px.ActiveWS(), opened.Load())
	}

	// Force disconnect via CloseAllWS()
	if n := px.CloseAllWS(); n != 1 {
		t.Fatalf("CloseAllWS = %d, want 1", n)
	}

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("expected upgraded connection to close after CloseAllWS()")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (px.ActiveWS() != 0 || closed.Load() != 1) {
		time.Sleep(10 * time.Millisecond)
	}
	if px.ActiveWS() != 0 || closed.Load() != 1 {
		t.Fatalf("after CloseAllWS: ActiveWS=%d closed=%d, want 0/1", px.ActiveWS(), closed.Load())
	}
}

func TestProxyHTMLHeadInjectionAndGatewayCookieStripping(t *testing.T) {
	// 1. StripGatewayCookie strips sid, lang, and theme cookies while preserving upstream cookies
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Cookie", "selkies_pref=1; "+auth.CookieName+"=sid; ange_chrome_lang=zh-CN; ange_chrome_theme=dark; keep=yes")
	StripGatewayCookie(req)
	if got := req.Header.Get("Cookie"); got != "selkies_pref=1; keep=yes" {
		t.Fatalf("StripGatewayCookie = %q, want 'selkies_pref=1; keep=yes'", got)
	}

	// 2. Reverse proxy injects HTMLHeadSnippet on entry HTML and leaves non-HTML assets untouched
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream-Cookie", r.Header.Get("Cookie"))
		switch r.URL.Path {
		case "/", "/index.html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Selkies</title></head><body>ok</body></html>`))
		case "/assets/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = w.Write([]byte(`console.log("<head>untouched</head>");`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	drv, err := driver.NewWithDialer(&config.Config{
		Driver:       config.DriverSelkies,
		UpstreamAddr: upstream.HostPort,
		CDPAddr:      "127.0.0.1:9222",
		UpstreamUser: "ange",
		UpstreamPass: "pw",
	}, upstream.Listener.DialContext)
	if err != nil {
		t.Fatalf("driver.NewWithDialer: %v", err)
	}

	px, err := New(drv, Hooks{
		Dial: upstream.Listener.DialContext,
		HTMLHeadSnippet: func(r *http.Request) string {
			c, err := r.Cookie("ange_chrome_theme")
			theme := ""
			if err == nil {
				theme = c.Value
			}
			return `<script>window.__ANGE_TEST_THEME__="` + theme + `";</script>`
		},
	})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}

	gw := testpipe.NewServer(px)
	defer gw.Close()
	cli := gw.Client()

	// Entry HTML receives snippet using original request's ange_chrome_theme cookie, while upstream never sees gateway cookies
	htmlReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/", nil)
	htmlReq.Header.Set("Cookie", "up=1; "+auth.CookieName+"=s1; ange_chrome_theme=dark; ange_chrome_lang=zh-CN")
	htmlResp, err := cli.Do(htmlReq)
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	htmlBody, _ := io.ReadAll(htmlResp.Body)
	_ = htmlResp.Body.Close()

	if htmlResp.Header.Get("X-Upstream-Cookie") != "up=1" {
		t.Fatalf("upstream Cookie = %q, want 'up=1'", htmlResp.Header.Get("X-Upstream-Cookie"))
	}
	if htmlResp.Header.Get("Cache-Control") != "no-store" || htmlResp.Header.Get("ETag") != "" {
		t.Fatalf("expected Cache-Control: no-store and empty ETag, got cc=%q etag=%q", htmlResp.Header.Get("Cache-Control"), htmlResp.Header.Get("ETag"))
	}
	wantSub := `<head><script>window.__ANGE_TEST_THEME__="dark";</script><title>Selkies</title>`
	if !strings.Contains(string(htmlBody), wantSub) {
		t.Fatalf("injected HTML missing expected snippet:\ngot:  %s\nwant: %s", string(htmlBody), wantSub)
	}

	// Non-HTML JS asset must NOT be modified
	jsReq, _ := http.NewRequest(http.MethodGet, gw.BaseURL+"/assets/app.js", nil)
	jsResp, err := cli.Do(jsReq)
	if err != nil {
		t.Fatalf("GET /assets/app.js: %v", err)
	}
	jsBody, _ := io.ReadAll(jsResp.Body)
	_ = jsResp.Body.Close()
	if string(jsBody) != `console.log("<head>untouched</head>");` {
		t.Fatalf("non-HTML asset was unexpectedly modified: %q", string(jsBody))
	}
}

func TestProxyPatchesSelkiesCoreJSForInsecureWebKit(t *testing.T) {
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/selkies-core.js", "/_s/selkies-core.js":
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			w.Header().Set("ETag", `"core-v1"`)
			_, _ = w.Write([]byte(`function yu(){return Pc(),window.isSecureContext?(window.VideoDecoder===void 0?bu():0,!0):!1}`))
		default:
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = w.Write([]byte(`window.isSecureContext?(window.VideoDecoder===void 0?1:2):0`))
		}
	}))
	defer upstream.Close()

	drv, err := driver.NewWithDialer(&config.Config{
		Driver:       config.DriverSelkies,
		UpstreamAddr: upstream.HostPort,
		CDPAddr:      "127.0.0.1:9222",
	}, upstream.Listener.DialContext)
	if err != nil {
		t.Fatalf("driver.NewWithDialer: %v", err)
	}
	px, err := New(drv, Hooks{Dial: upstream.Listener.DialContext})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}

	gw := testpipe.NewServer(px)
	defer gw.Close()
	cli := gw.Client()

	for _, p := range []string{"/selkies-core.js", "/_s/selkies-core.js"} {
		resp, err := cli.Get(gw.BaseURL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		want := `function yu(){return Pc(),(window.isSecureContext||window.__angeAllowInsecureStream)?(window.VideoDecoder===void 0?bu():0,!0):!1}`
		if string(body) != want {
			t.Fatalf("GET %s body mismatch:\ngot:  %s\nwant: %s", p, string(body), want)
		}
		if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("ETag") != "" {
			t.Fatalf("GET %s expected no-store & stripped ETag, got cc=%q etag=%q", p, resp.Header.Get("Cache-Control"), resp.Header.Get("ETag"))
		}
	}

	// Non-core JS files remain untouched
	otherResp, err := cli.Get(gw.BaseURL + "/other.js")
	if err != nil {
		t.Fatalf("GET /other.js: %v", err)
	}
	otherBody, _ := io.ReadAll(otherResp.Body)
	_ = otherResp.Body.Close()
	if string(otherBody) != `window.isSecureContext?(window.VideoDecoder===void 0?1:2):0` {
		t.Fatalf("GET /other.js was unexpectedly modified: %q", string(otherBody))
	}
}

type closeRecordingBody struct {
	io.Reader
	closed bool
}

func (b *closeRecordingBody) Close() error { b.closed = true; return nil }

func TestOversizePassThroughRetainsUpstreamClose(t *testing.T) {
	h := &Handler{snippetFn: func(*http.Request) string { return "<base>" }}
	for path, contentType := range map[string]string{"/": "text/html", "/selkies-core.js": "application/javascript"} {
		t.Run(path, func(t *testing.T) {
			content := strings.Repeat("a", maxHTMLInjectBytes+80)
			body := &closeRecordingBody{Reader: strings.NewReader(content)}
			resp := &http.Response{Request: httptest.NewRequest("GET", path, nil), StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: body}
			if err := h.modifyResponse(resp); err != nil {
				t.Fatal(err)
			}
			if body.closed {
				t.Fatal("upstream was closed before streaming")
			}
			got, err := io.ReadAll(resp.Body)
			if err != nil || string(got) != content {
				t.Fatalf("pass-through truncated: %d %v", len(got), err)
			}
			if err := resp.Body.Close(); err != nil || !body.closed {
				t.Error("response lost upstream Close")
			}
		})
	}
}

func TestInjectHeadUsesOriginalByteOffsets(t *testing.T) {
	for _, prefix := range []string{"<!-- KKKK -->", "<!-- ȺȺȺ -->", "<!-- prefix -->"} {
		src := prefix + "<HTML><HEAD><title>test</title>"
		got, ok := injectAfterHeadTag([]byte(src), "<base>")
		if !ok || string(got) != strings.Replace(src, "<title>", "<base><title>", 1) {
			t.Errorf("injection shifted: %q, ok=%v", got, ok)
		}
	}
}
