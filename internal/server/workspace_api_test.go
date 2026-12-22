package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/store"
)

type handoffTestCDP struct {
	fakeTabController
	duringProbe func()
}

func (c *handoffTestCDP) Probe(ctx context.Context, opts cdp.ProbeOptions) (*cdp.ProbeResult, error) {
	if c.duringProbe != nil {
		c.duringProbe()
	}
	if opts.KeepTab {
		// Navigation redirected. A URL-only handoff would reopen the original page.
		c.injectPopup("probe_tab", "https://example.com/redirected", "Working page")
		if opts.OnKeepTab != nil {
			opts.OnKeepTab("probe_tab")
		}
	}
	return &cdp.ProbeResult{OK: true, URL: opts.URL, FinalURL: opts.URL}, nil
}

func newWorkspaceAPITestServer(t *testing.T, mode string) (*Server, *handoffTestCDP) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		DataDir: dir, HostDataDir: dir, Driver: config.DriverSelkies, GatewayContainer: "ange-chrome-gateway",
		PoolEnabled: true, WakingTimeout: 2 * time.Second, IdleTimeout: time.Minute, SessionTTL: time.Hour,
		InsecureCookie: true, DefaultUIMode: mode, BrowserTemplate: config.DefaultBrowserTemplateConfig(),
	}
	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	dk := newMemPoolDocker(dir)
	ctrl := &handoffTestCDP{}
	pool, err := lifecycle.NewPoolManager(lifecycle.PoolOptions{
		Config: cfg, Store: st, Docker: dk, IdleCheckTick: time.Hour,
		NewDriver: func(name, addr, cdpAddr string) (driver.BrowserDriver, error) {
			return &poolTestDriver{docker: dk, containerName: name, upstreamAddr: addr, cdpAddr: cdpAddr}, nil
		},
		NewCDP: func(_, _ string, _ bool) cdp.Inspector { return ctrl },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	srv, err := New(Dependencies{Config: cfg, Store: st, Pool: pool})
	if err != nil {
		t.Fatal(err)
	}
	return srv, ctrl
}

func TestStatusPreservesLiveUIMode(t *testing.T) {
	s, _ := newWorkspaceAPITestServer(t, store.UIModeStandard)
	caller := &store.VerifiedKey{Namespace: "demo"}
	id, _ := store.DeriveWorkspaceIdentity("demo", "reader")
	rt, err := s.ensureWorkspaceAwake(context.Background(), id, store.UIModeImmersive, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !rt.tabs.isImmersive() {
		t.Fatal("initial mode was not immersive")
	}
	after, _, err := s.primaryStatusForCaller(caller, id.UserID)
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := s.store.GetWorkspace(id.WorkspaceKey)
	if !after.tabs.isImmersive() {
		t.Errorf("status changed live mode to %s while persisted mode remains %s", after.uiMode, rec.UIMode)
	}
}

func TestUnknownUserStatusDoesNotAllocateWorkspaces(t *testing.T) {
	s, _ := newWorkspaceAPITestServer(t, store.UIModeStandard)
	caller := &store.VerifiedKey{Namespace: "demo"}
	for i := 0; i < 10; i++ {
		_, snap, err := s.primaryStatusForCaller(caller, fmt.Sprintf("user%d", i))
		if err != nil || snap.State != lifecycle.StateSleeping || snap.IdleTimeoutSec != 60 {
			t.Fatalf("unknown workspace status: %+v, err=%v", snap, err)
		}
	}
	sum, _ := s.pool.Snapshots()
	if sum.TotalWorkspaces != 0 || len(s.wsTabs) != 0 || len(s.store.ListWorkspaces()) != 0 {
		t.Errorf("after only status queries: %d in-memory workspaces vs %d recorded", sum.TotalWorkspaces, len(s.store.ListWorkspaces()))
	}
}

func TestControlAPIsRejectMalformedWorkspaceSelection(t *testing.T) {
	s, _ := newWorkspaceAPITestServer(t, store.UIModeStandard)
	caller := &store.VerifiedKey{Namespace: "demo"}
	id, _ := store.DeriveWorkspaceIdentity("demo", store.SharedUserID)
	rt, err := s.ensureWorkspaceAwake(context.Background(), id, store.UIModeStandard, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), ctxKeyVerifiedCaller{}, caller)
	for _, input := range []string{`{"userId":42}`, `{"userId":null}`, `{"userId":`, `null`, `{} {}`, strings.Repeat(" ", 65537)} {
		for _, path := range []string{"sleep", "wake"} {
			req := httptest.NewRequestWithContext(ctx, "POST", "/api/v1/"+path, strings.NewReader(input))
			rec := httptest.NewRecorder()
			if path == "sleep" {
				s.handleAPISleep(rec, req)
			} else {
				s.handleAPIWake(rec, req)
			}
			if rec.Code != 400 || rt.mgr.State() != lifecycle.StateReady {
				t.Errorf("%s invalid request: HTTP %d %s, shared workspace %s", path, rec.Code, rec.Body.String(), rt.mgr.State())
			}
		}
	}
	rec := httptest.NewRecorder()
	s.handleAPISleep(rec, httptest.NewRequestWithContext(ctx, "POST", "/api/v1/sleep", nil))
	if rec.Code != 200 || rt.mgr.State() != lifecycle.StateSleeping {
		t.Fatalf("empty body no longer selects shared workspace: %d", rec.Code)
	}
}

func TestKeepTabHandoffPreservesExactImmersiveTarget(t *testing.T) {
	s, ctrl := newWorkspaceAPITestServer(t, store.UIModeImmersive)
	id, _ := store.DeriveWorkspaceIdentity("demo", "reader")
	rec := httptest.NewRecorder()
	s.executeProbeRequest(rec, httptest.NewRequest("POST", "/api/v1/probe", nil), id, probeRequestPayload{URL: "https://example.com/working-page", KeepTab: true}, "test", "")
	var out cdp.ProbeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.LaunchPath == "" {
		t.Fatal(rec.Code, rec.Body.String())
	}
	redirect := httptest.NewRecorder()
	s.ServeHTTP(redirect, httptest.NewRequest("GET", out.LaunchPath, nil))
	loc := redirect.Header().Get("Location")
	dst, err := url.Parse(loc)
	if err != nil || !strings.HasPrefix(dst.Path, "/@") || redirect.Code/100 != 3 {
		t.Fatalf("bad shell redirect %d %q", redirect.Code, loc)
	}
	frag, _ := url.ParseQuery(dst.Fragment)
	if frag.Get("__t") != "probe_tab" || dst.Path != "/@" {
		t.Fatalf("lost target in %q", loc)
	}
	// A cleanup between ticket issue and shell boot must leave the target intact.
	reg := s.wsTabs[id.WorkspaceKey]
	reg.sweepOrphanTabs(context.Background(), nil)
	other, err := reg.OpenOrAttach(context.Background(), "", "https://example.com/redirected")
	if err != nil || other.ID == "probe_tab" {
		t.Fatalf("unrelated open claimed the reserved tab: %+v %v", other, err)
	}
	payload, _ := json.Marshal(map[string]string{"tabId": frag.Get("__t"), "url": strings.TrimPrefix(dst.Path, "/@")})
	post := httptest.NewRequest("POST", "/shell/api/tabs/open", bytes.NewReader(payload))
	post.Header.Set(ShellCSRFHeader, "1")
	post.Header.Set("Content-Type", "application/json")
	for _, cookie := range redirect.Result().Cookies() {
		post.AddCookie(cookie)
	}
	opened := httptest.NewRecorder()
	s.ServeHTTP(opened, post)
	if opened.Code != 200 {
		t.Fatal(opened.Code, opened.Body.String())
	}
	var body struct {
		TabID string `json:"tabId"`
	}
	if err := json.Unmarshal(opened.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.TabID != "probe_tab" {
		t.Errorf("launch to %q opened %q, expected probe_tab", loc, body.TabID)
	}
	ctrl.mu.Lock()
	defer ctrl.mu.Unlock()
	for _, closed := range ctrl.closed {
		if closed == "probe_tab" {
			t.Errorf("launch to %s closed the kept page, opened %s", loc, opened.Body.String())
		}
	}
}

func TestInFlightProbePreventsEviction(t *testing.T) {
	s, ctrl := newWorkspaceAPITestServer(t, store.UIModeStandard)
	settings := s.store.GetSettings()
	settings.MaxActiveBrowsers = 1
	s.pool.UpdateRuntimeSettings(settings)
	a, _ := store.DeriveWorkspaceIdentity("demo", "probing")
	b, _ := store.DeriveWorkspaceIdentity("demo", "visitor")
	called := false
	ctrl.duringProbe = func() {
		called = true
		inst, ok := s.pool.Get(a.WorkspaceKey)
		if !ok || inst.Manager.State() != lifecycle.StateReady {
			t.Fatalf("probe workspace not ready")
		}
		_, err := s.ensureWorkspaceAwake(context.Background(), b, store.UIModeStandard, "", "")
		var capacity *lifecycle.CapacityReachedError
		if !errors.As(err, &capacity) || inst.Manager.State() != lifecycle.StateReady || inst.Manager.ActiveWS() != 0 {
			t.Errorf("expected busy workspace with zero streams, got state=%s err=%v", inst.Manager.State(), err)
		}
	}
	rec := httptest.NewRecorder()
	s.executeProbeRequest(rec, httptest.NewRequest("POST", "/api/v1/probe", nil), a, probeRequestPayload{URL: "https://example.com/task"}, "test", "")
	if !called || rec.Code != 200 {
		t.Fatalf("probe failed: HTTP %d %s", rec.Code, rec.Body.String())
	}
	if _, err := s.ensureWorkspaceAwake(context.Background(), b, store.UIModeStandard, "", ""); err != nil {
		t.Fatalf("probe did not release its slot: %v", err)
	}
}
