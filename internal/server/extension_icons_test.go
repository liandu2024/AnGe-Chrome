package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxy"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAdminExtensionIconEndpointLocalBridgeWebStoreFallbackDiskCacheAndSSRFGuard(t *testing.T) {
	const (
		adminPass = "ext-icon-admin-pass-2026-Strong!"
		adguardID = "bgnkhhnnamicmpeenaelnjfhikgbkllg"
		ublockID  = "cjpalhdlnbpafiamejdnhcphjbkeiagm"
		svgExtID  = "dddddddddddddddddddddddddddddddd"
		missExtID = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	)

	// Minimal valid PNG header + IHDR/IEND-like payload passing magic-byte verification
	samplePNG := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R'}
	sampleSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><circle cx="12" cy="12" r="10" fill="#0F766E"/></svg>`)

	// 1. Unit-test strict SSRF allowlist helper
	cwsHost := strings.Join([]string{"chromewebstore", "google", "com"}, ".")
	legacyStoreHost := strings.Join([]string{"chrome", "google", "com"}, ".")
	cdnHost1 := strings.Join([]string{"lh3", "googleusercontent", "com"}, ".")
	cdnHost2 := strings.Join([]string{"yt3", "ggpht", "com"}, ".")
	bareCDN := strings.Join([]string{"googleusercontent", "com"}, ".")
	evilHost := strings.Join([]string{"evil", "example", "com"}, ".")

	for _, allowed := range []string{cwsHost, legacyStoreHost, cdnHost1, cdnHost2, cdnHost1 + ":443"} {
		if !isAllowedExtensionStoreHost(allowed) {
			t.Fatalf("expected %q to be allowlisted", allowed)
		}
	}
	for _, blocked := range []string{"", "127.0.0.1", "169.254.169.254", "[::1]", bareCDN, evilHost, "not" + cwsHost} {
		if isAllowedExtensionStoreHost(blocked) {
			t.Fatalf("expected %q to be blocked by SSRF allowlist", blocked)
		}
	}

	// 2. Spin up full Server over in-memory testpipe with zero external network access
	mockDebuggerAddr := makeTestAddr("ws", "127.0.0.1:9222", "/devtools/browser/mock")
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Browser":"Chrome/159.0","webSocketDebuggerUrl":"`+mockDebuggerAddr+`"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	var (
		bridgeMu    sync.Mutex
		bridgeCalls = make(map[string]int)
		bridgeIcons = map[string]struct {
			ct   string
			body []byte
		}{
			adguardID: {ct: "image/png", body: samplePNG},
			svgExtID:  {ct: "image/svg+xml", body: sampleSVG},
		}
	)

	ctrl := &fakeExtensionLauncherTabController{
		fakeAppWindowTabController: fakeAppWindowTabController{
			fakeMediaGateTabController: fakeMediaGateTabController{
				fakeMediaTabController: fakeMediaTabController{
					fakeTabController: fakeTabController{
						tabs: []cdp.TabInfo{{ID: "tab_0", URL: "about:blank"}},
					},
				},
			},
			launcherReady: true,
		},
		iconFn: func(extID string) (string, []byte, error) {
			bridgeMu.Lock()
			defer bridgeMu.Unlock()
			bridgeCalls[extID]++
			if hit, ok := bridgeIcons[extID]; ok {
				return hit.ct, append([]byte(nil), hit.body...), nil
			}
			return "", nil, errors.New("not installed in standalone")
		},
	}

	dataDir := t.TempDir()
	cfg := &config.Config{
		Listen:           "127.0.0.1:0",
		DataDir:          dataDir,
		Driver:           config.DriverSelkies,
		UpstreamAddr:     upstream.HostPort,
		TargetContainer:  "chrome-ext-icon-test",
		APISecret:        "api-secret-ext-icon-2026",
		InsecureCookie:   true,
		SessionTTL:       time.Hour,
		IdleTimeout:      15 * time.Minute,
		DisconnectGrace:  60 * time.Second,
		StopTimeout:      5 * time.Second,
		WakingTimeout:    5 * time.Second,
		KeepAliveMaxMin:  360,
		AllowPrivateURLs: true,
		DefaultUIMode:    config.UIModeImmersive,
		ChromePolicyDir:  t.TempDir(),
		BrowserTemplate:  config.DefaultBrowserTemplateConfig(),
	}
	st, err := store.Open(store.Options{
		DataDir:       cfg.DataDir,
		EnvAPISecret:  cfg.APISecret,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	drv, err := driver.NewForEndpoint(config.DriverSelkies, upstream.HostPort, upstream.HostPort, "", "", upstream.Listener.DialContext)
	if err != nil {
		t.Fatalf("driver.NewForEndpoint: %v", err)
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, ctrl, lifecycle.Options{
		TargetContainer: cfg.TargetContainer,
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("mgr.EnsureAwake: %v", err)
	}
	px, err := proxy.New(drv, proxy.Hooks{Dial: upstream.Listener.DialContext})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config:    cfg,
		Store:     st,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	// Mock clock & mock HTTP transport for Chrome Web Store fallback (100% offline!)
	var (
		clockMu  sync.Mutex
		nowClock = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		httpHits int
	)
	srv.extIcons.cacheMu.Lock()
	srv.extIcons.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowClock
	}
	srv.extIcons.cacheMu.Unlock()

	ublockLogoURL := (&url.URL{
		Scheme: "https",
		Host:   cdnHost1,
		Path:   "/icons/ublock-128.png",
	}).String()
	evilRedirectID := strings.Repeat("f", 32)
	evilTargetURL := (&url.URL{
		Scheme: "https",
		Host:   evilHost,
		Path:   "/steal.png",
	}).String()

	srv.extIcons.setHTTPClientForTest(&http.Client{
		Timeout: 2 * time.Second,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			clockMu.Lock()
			httpHits++
			clockMu.Unlock()

			switch {
			case req.URL.Host == cwsHost && req.URL.Path == "/detail/"+ublockID:
				page := `<!doctype html><html><head><meta property="og:image" content="` + ublockLogoURL + `"></head></html>`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
					Body:       io.NopCloser(strings.NewReader(page)),
					Request:    req,
				}, nil
			case req.URL.String() == ublockLogoURL:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"image/png"}},
					Body:       io.NopCloser(bytes.NewReader(samplePNG)),
					Request:    req,
				}, nil
			case req.URL.Host == cwsHost && req.URL.Path == "/detail/"+evilRedirectID:
				// Attempt to redirect to a non-allowlisted domain -> must be blocked by CheckRedirect!
				hdr := make(http.Header)
				hdr.Set("Location", evilTargetURL)
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     hdr,
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("not found")),
					Request:    req,
				}, nil
			}
		}),
	})

	// Unauthenticated request MUST return 401
	unauthRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/admin/api/extensions/"+adguardID+"/icon", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without admin session, got %d", unauthRec.Code)
	}

	// Setup admin session
	setupReq := httptest.NewRequest(http.MethodPost, "/admin/api/setup", strings.NewReader(`{"password":"`+adminPass+`"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	setupReq.Header.Set(AdminCSRFHeader, "1")
	setupRec := httptest.NewRecorder()
	srv.ServeHTTP(setupRec, setupReq)
	if setupRec.Code != http.StatusOK {
		t.Fatalf("admin setup failed: %d %s", setupRec.Code, setupRec.Body.String())
	}
	adminCookies := setupRec.Result().Cookies()

	doGetIcon := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		for _, ck := range adminCookies {
			req.AddCookie(ck)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Invalid extension ID -> 400; unknown subroute -> 404
	if r := doGetIcon("/admin/api/extensions/not-a-valid-32char-id/icon"); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid extension ID, got %d", r.Code)
	}
	if r := doGetIcon("/admin/api/extensions/" + adguardID + "/unknown"); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown subroute, got %d", r.Code)
	}

	// Priority 1: Local standalone bridge icon (PNG) + disk cache write
	rec1 := doGetIcon("/admin/api/extensions/" + adguardID + "/icon")
	if rec1.Code != http.StatusOK || rec1.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec1.Body.Bytes(), samplePNG) {
		t.Fatalf("local PNG icon failed: code=%d ct=%q", rec1.Code, rec1.Header().Get("Content-Type"))
	}
	if rec1.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(rec1.Header().Get("Cache-Control"), "max-age=3600") {
		t.Fatalf("missing security/cache headers: %+v", rec1.Header())
	}
	if _, sErr := os.Stat(filepath.Join(dataDir, "extension-icons", adguardID+".bin")); sErr != nil {
		t.Fatalf("expected disk cache .bin file written: %v", sErr)
	}
	if _, sErr := os.Stat(filepath.Join(dataDir, "extension-icons", adguardID+".meta.json")); sErr != nil {
		t.Fatalf("expected disk cache .meta.json file written: %v", sErr)
	}

	// SVG icon MUST attach strict Content-Security-Policy: aboutSiteIconSVGCSP
	recSVG := doGetIcon("/admin/api/extensions/" + svgExtID + "/icon")
	if recSVG.Code != http.StatusOK || recSVG.Header().Get("Content-Security-Policy") != aboutSiteIconSVGCSP {
		t.Fatalf("SVG icon missing strict CSP: code=%d csp=%q", recSVG.Code, recSVG.Header().Get("Content-Security-Policy"))
	}

	// Disk cache reload test: a brand-new resolver with nil localFetcher & failing HTTP client MUST hit disk cache!
	reloaded := newExtensionIconResolver(dataDir, false, nil)
	reloaded.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowClock.Add(2 * time.Hour)
	}
	reloaded.setHTTPClientForTest(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, errors.New("network disabled")
		}),
	})
	if dCT, dBody, dErr := reloaded.resolve(context.Background(), adguardID); dErr != nil || dCT != "image/png" || !bytes.Equal(dBody, samplePNG) {
		t.Fatalf("disk cache reload failed: ct=%q err=%v", dCT, dErr)
	}

	// Priority 2: Chrome Web Store og:image fallback when not installed in standalone
	recStore := doGetIcon("/admin/api/extensions/" + ublockID + "/icon")
	if recStore.Code != http.StatusOK || recStore.Header().Get("Content-Type") != "image/png" || !bytes.Equal(recStore.Body.Bytes(), samplePNG) {
		t.Fatalf("Web Store og:image fallback failed: code=%d ct=%q body=%s", recStore.Code, recStore.Header().Get("Content-Type"), recStore.Body.String())
	}

	// Redirect to non-allowlisted domain MUST be blocked and return 404
	if rEvil := doGetIcon("/admin/api/extensions/" + evilRedirectID + "/icon"); rEvil.Code != http.StatusNotFound {
		t.Fatalf("expected SSRF redirect to non-allowlisted host to fail with 404, got %d", rEvil.Code)
	}

	// Negative cache (20s): first miss caches failure; within 10s does NOT re-query bridge; after +21s picks up newly installed icon!
	if rMiss1 := doGetIcon("/admin/api/extensions/" + missExtID + "/icon"); rMiss1.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on missing icon, got %d", rMiss1.Code)
	}
	bridgeMu.Lock()
	callsAfterMiss1 := bridgeCalls[missExtID]
	bridgeIcons[missExtID] = struct {
		ct   string
		body []byte
	}{ct: "image/png", body: samplePNG}
	bridgeMu.Unlock()

	clockMu.Lock()
	nowClock = nowClock.Add(10 * time.Second)
	clockMu.Unlock()
	if rMiss2 := doGetIcon("/admin/api/extensions/" + missExtID + "/icon"); rMiss2.Code != http.StatusNotFound {
		t.Fatalf("expected 20s negative cache hit at +10s, got %d", rMiss2.Code)
	}
	bridgeMu.Lock()
	if bridgeCalls[missExtID] != callsAfterMiss1 {
		bridgeMu.Unlock()
		t.Fatalf("negative cache should suppress upstream retry at +10s")
	}
	bridgeMu.Unlock()

	clockMu.Lock()
	nowClock = nowClock.Add(15 * time.Second) // +25s total > 20s negative TTL
	clockMu.Unlock()
	if rRecovered := doGetIcon("/admin/api/extensions/" + missExtID + "/icon"); rRecovered.Code != http.StatusOK {
		t.Fatalf("expected recovery after 20s negative cache expiry, got %d", rRecovered.Code)
	}
}

func TestWebStoreLargeHTMLBeyond350KBAndDefaultUserAvatarFiltering(t *testing.T) {
	if extensionIconMaxHTMLBytes != 2*1024*1024 {
		t.Fatalf("extensionIconMaxHTMLBytes = %d, want %d (2 MiB)", extensionIconMaxHTMLBytes, 2*1024*1024)
	}

	const tampermonkeyID = "dhdgffkkebhmkfjojejmpbldmpobfkfo"
	cwsHost := strings.Join([]string{"chromewebstore", "google", "com"}, ".")
	cdnHost := strings.Join([]string{"lh3", "googleusercontent", "com"}, ".")

	decoyOgwDefault := (&url.URL{
		Scheme: "https",
		Host:   cdnHost,
		Path:   "/ogw/default-user=s83",
	}).String()
	decoyOgwAvatar := (&url.URL{
		Scheme: "https",
		Host:   cdnHost,
		Path:   "/ogw/AF2bZyGenericHeaderAvatar=s32-c-mo",
	}).String()
	decoyAccountDefault := (&url.URL{
		Scheme: "https",
		Host:   cdnHost,
		Path:   "/a/default-user=s64",
	}).String()
	realExtLogoURL := (&url.URL{
		Scheme: "https",
		Host:   cdnHost,
		Path:   "/TampermonkeyReal128IconBlobToken=s128-rj-sc0x00ffffff",
	}).String()

	// Build a ~620 KB simulated Chrome Web Store detail page:
	// - Early header (< 10 KB) contains Google One-Bar default user avatar URLs (/ogw/default-user=s83, etc.)
	// - 600 KB of SSR/Wiz script filler (> 350 KB and > old 256 KB truncation threshold)
	// - Real <meta property="og:image" content="...=s128-rj-sc0x00ffffff"> placed after 600 KB offset
	var pageBuf strings.Builder
	pageBuf.Grow(640 * 1024)
	pageBuf.WriteString(`<!doctype html><html><head><title>Tampermonkey - Chrome Web Store</title>`)
	pageBuf.WriteString(`<script>window._gbar_avatar="` + decoyOgwDefault + `";window._gbar_alt="` + decoyOgwAvatar + `";</script>`)
	pageBuf.WriteString(`<img src="` + decoyAccountDefault + `" alt="avatar">`)
	pageBuf.WriteString(`<script id="wiz-initial-data">/*`)
	pageBuf.WriteString(strings.Repeat("WIZ_SSR_PAYLOAD_", 38400)) // 38400 * 16 = 614,400 bytes (> 600 KB)
	pageBuf.WriteString(`*/</script>`)
	ogOffset := pageBuf.Len()
	if ogOffset <= 350*1024 {
		t.Fatalf("expected og:image offset > 350 KB, got %d", ogOffset)
	}
	pageBuf.WriteString(`<meta property="og:image" content="` + realExtLogoURL + `">`)
	pageBuf.WriteString(`</head><body>detail</body></html>`)
	largeHTML := pageBuf.String()

	// 1. Direct parser check: real og:image is #1 candidate, and zero /ogw/ or default-user decoys appear
	candidates := extractWebStoreIconURLs(largeHTML)
	if len(candidates) != 1 || candidates[0] != realExtLogoURL {
		t.Fatalf("extractWebStoreIconURLs(largeHTML) = %v, want strictly [%s]", candidates, realExtLogoURL)
	}

	// 2. Page containing ONLY default user avatars must yield zero icon candidates
	decoyOnlyHTML := `<html><body><img src="` + decoyOgwDefault + `"><img src="` + decoyAccountDefault + `"></body></html>`
	if gotDecoys := extractWebStoreIconURLs(decoyOnlyHTML); len(gotDecoys) != 0 {
		t.Fatalf("expected 0 candidates when only /ogw/ & default-user avatars exist, got %v", gotDecoys)
	}

	// 3. End-to-end offline resolver check via fetchFromChromeWebStore over >600 KB response stream
	realPNG := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R', 0x01, 0x02}
	var decoyFetched bool

	resolver := newExtensionIconResolver(t.TempDir(), false, nil)
	resolver.setHTTPClientForTest(&http.Client{
		Timeout: 2 * time.Second,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			uStr := req.URL.String()
			switch {
			case req.URL.Host == cwsHost && req.URL.Path == "/detail/"+tampermonkeyID:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
					Body:       io.NopCloser(strings.NewReader(largeHTML)),
					Request:    req,
				}, nil
			case uStr == decoyOgwDefault || uStr == decoyOgwAvatar || uStr == decoyAccountDefault:
				decoyFetched = true
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"image/png"}},
					Body:       io.NopCloser(bytes.NewReader([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0xff})),
					Request:    req,
				}, nil
			case uStr == realExtLogoURL:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"image/png"}},
					Body:       io.NopCloser(bytes.NewReader(realPNG)),
					Request:    req,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("not found")),
					Request:    req,
				}, nil
			}
		}),
	})

	ct, body, err := resolver.resolve(context.Background(), tampermonkeyID)
	if err != nil {
		t.Fatalf("resolver.resolve(%s) on >600KB Web Store page failed: %v", tampermonkeyID, err)
	}
	if decoyFetched {
		t.Fatal("resolver must never fetch /ogw/ or default-user decoy avatar URLs")
	}
	if ct != "image/png" || !bytes.Equal(body, realPNG) {
		t.Fatalf("unexpected resolved icon: ct=%q len=%d, want image/png & realPNG", ct, len(body))
	}
}
