package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxy"
	"ange-chrome/internal/store"
)

type spyDeviceProfileCDP struct {
	*fakeTabController

	mu         sync.Mutex
	curProfile cdp.DeviceProfile
	curLang    string
	synced     bool
	applyCalls []struct {
		Profile cdp.DeviceProfile
		Lang    string
	}
}

func newSpyDeviceProfileCDP() *spyDeviceProfileCDP {
	return &spyDeviceProfileCDP{
		fakeTabController: &fakeTabController{
			tabs: []cdp.TabInfo{{ID: "tab_dev_1", URL: "about:blank", Title: "about:blank"}},
		},
		curProfile: cdp.DeviceProfileDesktop,
		synced:     true,
	}
}

func (s *spyDeviceProfileCDP) ApplyDeviceEmulation(_ context.Context, profile cdp.DeviceProfile, lang string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	effLang := s.curLang
	if strings.TrimSpace(lang) != "" {
		effLang = strings.TrimSpace(lang)
	}
	if s.synced && s.curProfile == profile && s.curLang == effLang {
		return false, nil
	}
	s.curProfile = profile
	s.curLang = effLang
	s.synced = true
	s.applyCalls = append(s.applyCalls, struct {
		Profile cdp.DeviceProfile
		Lang    string
	}{Profile: profile, Lang: effLang})
	return true, nil
}

func (s *spyDeviceProfileCDP) IsDeviceEmulationSynced(profile cdp.DeviceProfile, lang string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	effLang := s.curLang
	if strings.TrimSpace(lang) != "" {
		effLang = strings.TrimSpace(lang)
	}
	return s.synced && s.curProfile == profile && s.curLang == effLang
}

func (s *spyDeviceProfileCDP) SetDesiredDeviceEmulationOffline(profile cdp.DeviceProfile, lang string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.curProfile = profile
	if strings.TrimSpace(lang) != "" {
		s.curLang = strings.TrimSpace(lang)
	}
	s.synced = false
}

func (s *spyDeviceProfileCDP) callsCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.applyCalls)
}

func (s *spyDeviceProfileCDP) lastCall() (cdp.DeviceProfile, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.applyCalls) == 0 {
		return "", ""
	}
	last := s.applyCalls[len(s.applyCalls)-1]
	return last.Profile, last.Lang
}

func newDeviceProfileTestServer(t *testing.T, spy *spyDeviceProfileCDP) (*Server, *lifecycle.Manager) {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.Open(store.Options{
		DataDir:       dataDir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	drv := fakeShellDriver{}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, spy, lifecycle.Options{
		TargetContainer: "ange-chrome-browser",
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	t.Cleanup(mgr.Close)
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	px, err := proxy.New(drv, proxy.Hooks{})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config: &config.Config{
			DataDir:        dataDir,
			SessionTTL:     time.Hour,
			WakingTimeout:  5 * time.Second,
			InsecureCookie: true,
		},
		Store:     st,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       spy,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	return srv, mgr
}

func issueTestWorkspaceCookie(t *testing.T, srv *Server, ns, userID string) *http.Cookie {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/launch", nil)
	wsKey := store.StandaloneWorkspaceKey
	if ns != "" && ns != store.StandaloneNamespace {
		wsID, err := store.DeriveWorkspaceIdentity(ns, userID)
		if err != nil {
			t.Fatalf("DeriveWorkspaceIdentity: %v", err)
		}
		wsKey = wsID.WorkspaceKey
	}
	if _, err := srv.sess.IssueWorkspaceCookie(rec, req, auth.SessionOptions{
		OperatorID:   userID,
		WorkspaceKey: wsKey,
		Namespace:    ns,
		UserID:       userID,
		UIMode:       store.UIModeImmersive,
	}); err != nil {
		t.Fatalf("IssueWorkspaceCookie: %v", err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie")
	}
	return cookies[0]
}

func TestShellDeviceEndpointAuthCSRFLastWinsDedupAndPolicy(t *testing.T) {
	spy := newSpyDeviceProfileCDP()
	srv, _ := newDeviceProfileTestServer(t, spy)

	// 1. Unauthenticated request -> 401
	{
		req := httptest.NewRequest(http.MethodPost, "/shell/api/device", strings.NewReader(`{"profile":"mobile"}`))
		req.Header.Set(ShellCSRFHeader, "1")
		res := httptest.NewRecorder()
		srv.ServeHTTP(res, req)
		if res.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated POST /shell/api/device status = %d, want 401", res.Code)
		}
	}

	sessCookie := issueTestWorkspaceCookie(t, srv, "ange-panel", "u-1001")

	// 2. Missing X-AnGe-Shell CSRF header -> 403
	{
		req := httptest.NewRequest(http.MethodPost, "/shell/api/device", strings.NewReader(`{"profile":"mobile"}`))
		req.AddCookie(sessCookie)
		res := httptest.NewRecorder()
		srv.ServeHTTP(res, req)
		if res.Code != http.StatusForbidden {
			t.Fatalf("missing CSRF POST /shell/api/device status = %d, want 403", res.Code)
		}
	}

	// 3. Cross-origin Origin header mismatch -> 403
	{
		req := httptest.NewRequest(http.MethodPost, "/shell/api/device", strings.NewReader(`{"profile":"mobile"}`))
		req.Host = "chrome.internal.test"
		req.Header.Set("Origin", strings.Join([]string{"https:", "", "evil.invalid"}, "/"))
		req.Header.Set(ShellCSRFHeader, "1")
		req.AddCookie(sessCookie)
		res := httptest.NewRecorder()
		srv.ServeHTTP(res, req)
		if res.Code != http.StatusForbidden {
			t.Fatalf("cross-origin POST /shell/api/device status = %d, want 403", res.Code)
		}
	}

	postDevice := func(payload map[string]any, langCookie string) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/shell/api/device", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(ShellCSRFHeader, "1")
		req.AddCookie(sessCookie)
		if langCookie != "" {
			req.AddCookie(&http.Cookie{Name: ShellLangCookieName, Value: langCookie})
		}
		res := httptest.NewRecorder()
		srv.ServeHTTP(res, req)
		var out map[string]any
		_ = json.Unmarshal(res.Body.Bytes(), &out)
		return res.Code, out
	}

	// 4. First mobile report -> applies mobile + language alignment once
	code, resp := postDevice(map[string]any{
		"profile": "mobile",
		"dpr":     3,
		"ua":      "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X)",
	}, "zh-CN")
	if code != http.StatusOK || resp["profile"] != "mobile" || resp["changed"] != true {
		t.Fatalf("first mobile report: code=%d resp=%+v", code, resp)
	}
	if spy.callsCount() != 1 {
		t.Fatalf("expected 1 ApplyDeviceEmulation call, got %d", spy.callsCount())
	}
	if gotProf, gotLang := spy.lastCall(); gotProf != cdp.DeviceProfileMobile || gotLang != "zh-CN" {
		t.Fatalf("lastCall = (%q, %q), want (mobile, zh-CN)", gotProf, gotLang)
	}

	// 5. Duplicate mobile report -> returns 200 changed=false without re-issuing CDP commands
	code, resp = postDevice(map[string]any{
		"profile": "mobile",
		"dpr":     3,
	}, "zh-CN")
	if code != http.StatusOK || resp["changed"] != false {
		t.Fatalf("duplicate mobile report: code=%d resp=%+v", code, resp)
	}
	if spy.callsCount() != 1 {
		t.Fatalf("duplicate mobile report must not trigger extra CDP calls, got %d", spy.callsCount())
	}

	// 6. Last reporter wins: tablet -> desktop -> UA-fallback mobile
	code, resp = postDevice(map[string]any{"profile": "tablet", "dpr": 2}, "")
	if code != http.StatusOK || resp["profile"] != "tablet" || resp["changed"] != true || spy.callsCount() != 2 {
		t.Fatalf("tablet switch failed: code=%d resp=%+v calls=%d", code, resp, spy.callsCount())
	}
	if gotProf, gotLang := spy.lastCall(); gotProf != cdp.DeviceProfileTablet || gotLang != "zh-CN" {
		t.Fatalf("tablet switch should preserve workspace lang zh-CN, got (%q, %q)", gotProf, gotLang)
	}

	code, resp = postDevice(map[string]any{"profile": "desktop", "dpr": 2}, "")
	if code != http.StatusOK || resp["profile"] != "desktop" || resp["changed"] != true || spy.callsCount() != 3 {
		t.Fatalf("desktop switch failed: code=%d resp=%+v calls=%d", code, resp, spy.callsCount())
	}

	// Go-side UA fallback when profile is omitted
	code, resp = postDevice(map[string]any{
		"ua": "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 Chrome/136.0.0.0 Mobile Safari/537.36",
	}, "")
	if code != http.StatusOK || resp["profile"] != "mobile" || spy.callsCount() != 4 {
		t.Fatalf("UA fallback mobile failed: code=%d resp=%+v calls=%d", code, resp, spy.callsCount())
	}

	// 7. Per-API-Key AppPolicy override: mobileAutoAdapt=false forces effective profile to desktop!
	f := false
	if _, _, err := srv.store.UpdateAppPolicy("ange-panel", store.AppPolicy{
		MobileAutoAdapt: &f,
	}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAppPolicy(mobileAutoAdapt=false): %v", err)
	}
	code, resp = postDevice(map[string]any{"profile": "mobile", "dpr": 3}, "")
	if code != http.StatusOK || resp["profile"] != "desktop" || resp["reportedProfile"] != "mobile" || resp["mobileAutoAdapt"] != false {
		t.Fatalf("mobileAutoAdapt=false policy override failed: code=%d resp=%+v", code, resp)
	}
	if gotProf, _ := spy.lastCall(); gotProf != cdp.DeviceProfileDesktop {
		t.Fatalf("expected CDP effective profile forced to desktop when mobileAutoAdapt=false, got %q", gotProf)
	}
}

func TestSelkiesHeadSnippetAndShellHTMLMobileGuards(t *testing.T) {
	spy := newSpyDeviceProfileCDP()
	srv, _ := newDeviceProfileTestServer(t, spy)

	req := httptest.NewRequest(http.MethodGet, "/_s/", nil)
	snippet := srv.buildSelkiesHeadSnippet(req)
	for _, want := range []string{
		"/shell/api/device",
		"X-AnGe-Shell",
		"visibilitychange",
		"navigator.userAgentData",
		"MacIntel",
		"touch-action:none;overscroll-behavior:none;-webkit-user-select:none;-webkit-touch-callout:none",
	} {
		if !strings.Contains(snippet, want) {
			t.Fatalf("buildSelkiesHeadSnippet missing %q:\n%s", want, snippet)
		}
	}

	sessCookie := issueTestWorkspaceCookie(t, srv, store.StandaloneNamespace, store.StandaloneUserID)
	shellReq := httptest.NewRequest(http.MethodGet, "/@", nil)
	shellReq.AddCookie(sessCookie)
	shellRes := httptest.NewRecorder()
	srv.ServeHTTP(shellRes, shellReq)
	if shellRes.Code != http.StatusOK {
		t.Fatalf("GET /@ status = %d, want 200", shellRes.Code)
	}
	htmlBody := shellRes.Body.String()

	const wantViewport = `width=device-width, initial-scale=1, maximum-scale=1, user-scalable=no, viewport-fit=cover`
	if !strings.Contains(htmlBody, wantViewport) {
		t.Fatalf("shell.html missing updated viewport meta %q", wantViewport)
	}
	if !strings.Contains(htmlBody, "touch-action: none") || !strings.Contains(htmlBody, "overscroll-behavior: none") {
		t.Fatal("shell.html missing touch-action: none / overscroll-behavior: none rules")
	}
	for _, forbidden := range []string{"edge-hotspot", "mini-dock"} {
		if strings.Contains(htmlBody, forbidden) {
			t.Fatalf("shell.html must NOT contain %q", forbidden)
		}
	}
}
