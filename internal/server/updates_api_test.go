package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/initscripts"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxy"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
	"ange-chrome/internal/updater"
)

type fakeUpdatesDocker struct {
	mu          sync.Mutex
	curImage    dockerctl.ImageInfo
	pulledImage dockerctl.ImageInfo
	pullCount   int
	removedIDs  []string
}

func (f *fakeUpdatesDocker) Ping(ctx context.Context) error { return nil }

func (f *fakeUpdatesDocker) InspectContainer(ctx context.Context, name string) (dockerctl.ContainerState, error) {
	if name == "ange-chrome-gateway" {
		return dockerctl.ContainerState{
			ID:       "gw-1",
			Name:     name,
			ImageRef: "ghcr.io/liandu2024/ange-chrome:latest",
			Running:  true,
			Status:   "running",
		}, nil
	}
	f.mu.Lock()
	imgID := f.curImage.ID
	imgRef := "lscr.io/linuxserver/chrome:latest"
	f.mu.Unlock()
	return dockerctl.ContainerState{
		ID:       "c-1",
		Name:     name,
		ImageID:  imgID,
		ImageRef: imgRef,
		Running:  true,
		Status:   "running",
	}, nil
}

func (f *fakeUpdatesDocker) StartContainer(ctx context.Context, name string) error { return nil }
func (f *fakeUpdatesDocker) StopContainer(ctx context.Context, name string, timeoutSec int) error {
	return nil
}

func (f *fakeUpdatesDocker) InspectImage(ctx context.Context, imageRef string) (dockerctl.ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.curImage, nil
}

func (f *fakeUpdatesDocker) ListImages(ctx context.Context) ([]dockerctl.ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []dockerctl.ImageInfo{f.curImage}, nil
}

func (f *fakeUpdatesDocker) PullImage(ctx context.Context, imageRef string, onProgress func(dockerctl.PullProgress)) error {
	f.mu.Lock()
	f.pullCount++
	next := f.pulledImage
	f.curImage = next
	f.mu.Unlock()

	if onProgress != nil {
		onProgress(dockerctl.PullProgress{Status: "Downloading", LayerID: "l1", Current: 50, Total: 100, Percent: 50})
		onProgress(dockerctl.PullProgress{Status: "Pull complete", LayerID: "l1", Current: 100, Total: 100, Percent: 100})
	}
	return nil
}

func (f *fakeUpdatesDocker) RemoveImage(ctx context.Context, imageID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedIDs = append(f.removedIDs, imageID)
	return nil
}

type fakePoolCoordinator struct {
	mu           sync.Mutex
	imageRef     string
	targetID     string
	activeOld    int
	idleOld      int
	upToDate     int
	reconcileCnt int
}

func (p *fakePoolCoordinator) BrowserImageRef() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.imageRef
}

func (p *fakePoolCoordinator) SetTargetBrowserImageID(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.targetID = id
}

func (p *fakePoolCoordinator) TargetBrowserImageID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.targetID
}

func (p *fakePoolCoordinator) WorkspaceImageSyncSummary(ctx context.Context, targetImageID string) lifecycle.ImageSyncSummary {
	p.mu.Lock()
	defer p.mu.Unlock()
	total := p.upToDate + p.idleOld + p.activeOld
	return lifecycle.ImageSyncSummary{
		Total:          total,
		UpToDate:       p.upToDate,
		PendingSleep:   p.activeOld,
		ActiveUsingOld: p.activeOld,
	}
}

func (p *fakePoolCoordinator) ReconcileImageUpdate(ctx context.Context, targetImageID string) lifecycle.ImageSyncSummary {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reconcileCnt++
	p.targetID = targetImageID
	reconciled := p.idleOld
	p.upToDate += p.idleOld
	p.idleOld = 0
	total := p.upToDate + p.activeOld
	return lifecycle.ImageSyncSummary{
		Total:          total,
		UpToDate:       p.upToDate,
		PendingSleep:   p.activeOld,
		ActiveUsingOld: p.activeOld,
		ReconciledIdle: reconciled,
	}
}

func sha256Digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestAdminUpdatesAPIAuthCSRFAndEndToEndFlow(t *testing.T) {
	const (
		adminPass = "updates-admin-pass-2026-Strong!"
		apiSecret = "agc_env_updates_test_secret_2026"
	)

	oldConfigJSON := []byte(`{"architecture":"` + runtime.GOARCH + `","os":"linux","created":"2026-12-01T00:00:00Z","config":{"Labels":{"org.opencontainers.image.version":"159.0.8154.112-1-ls146"}}}`)
	oldConfigDigest := sha256Digest(oldConfigJSON)

	newConfigJSON := []byte(`{"architecture":"` + runtime.GOARCH + `","os":"linux","created":"2026-12-20T00:00:00Z","config":{"Labels":{"org.opencontainers.image.version":"159.0.8154.112-1-ls147"}}}`)
	newConfigDigest := sha256Digest(newConfigJSON)

	platManifestJSON := []byte(fmt.Sprintf(`{
		"schemaVersion": 2,
		"mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config": {"mediaType": "application/vnd.oci.image.config.v1+json", "size": %d, "digest": %q}
	}`, len(newConfigJSON), newConfigDigest))
	platManifestDigest := sha256Digest(platManifestJSON)

	indexJSON := []byte(fmt.Sprintf(`{
		"schemaVersion": 2,
		"mediaType": "application/vnd.oci.image.index.v1+json",
		"manifests": [
			{
				"mediaType": "application/vnd.oci.image.manifest.v1+json",
				"size": %d,
				"digest": %q,
				"platform": {"architecture": %q, "os": "linux"}
			}
		]
	}`, len(platManifestJSON), platManifestDigest, runtime.GOARCH))
	indexDigest := sha256Digest(indexJSON)

	var ghMu sync.Mutex
	ghLatestTag := "v0.4.0"

	var mockSrv *testpipe.Server
	mockSrv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"token":"test-oci-token"}`)
		case r.URL.Path == "/v2/linuxserver/chrome/manifests/latest":
			if r.Header.Get("Authorization") != "Bearer test-oci-token" {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="mock-oci",scope="repository:linuxserver/chrome:pull"`, mockSrv.BaseURL))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
			w.Header().Set("Docker-Content-Digest", indexDigest)
			_, _ = w.Write(indexJSON)
		case r.URL.Path == "/v2/linuxserver/chrome/manifests/"+platManifestDigest:
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", platManifestDigest)
			_, _ = w.Write(platManifestJSON)
		case r.URL.Path == "/v2/linuxserver/chrome/blobs/"+newConfigDigest:
			w.Header().Set("Content-Type", "application/vnd.oci.image.config.v1+json")
			_, _ = w.Write(newConfigJSON)
		case r.URL.Path == "/repos/liandu2024/AnGe-Chrome/releases/latest":
			ghMu.Lock()
			tag := ghLatestTag
			ghMu.Unlock()
			relURL := makeTestAddr("https", "github.com", "/liandu2024/AnGe-Chrome/releases/tag/"+tag)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"tag_name":%q,"html_url":%q,"published_at":"2026-12-20T12:00:00Z"}`, tag, relURL)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockSrv.Close()

	registryHost := mockSrv.HostPort
	imageRef := registryHost + "/linuxserver/chrome:latest"

	dataDir := t.TempDir()
	if _, _, err := initscripts.SyncToDir(filepath.Join(dataDir, "init")); err != nil {
		t.Fatalf("initscripts.SyncToDir: %v", err)
	}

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

	ctrl := &fakeAppWindowTabController{
		fakeMediaGateTabController: fakeMediaGateTabController{
			fakeMediaTabController: fakeMediaTabController{
				fakeTabController: fakeTabController{
					tabs: []cdp.TabInfo{{ID: "tab_0", URL: "about:blank"}},
				},
			},
		},
		launcherReady: true,
	}

	tmpl := config.DefaultBrowserTemplateConfig()
	tmpl.Image = imageRef
	cfg := &config.Config{
		Listen:           "127.0.0.1:0",
		DataDir:          dataDir,
		FontsDir:         filepath.Join(t.TempDir(), "fonts"),
		Driver:           config.DriverSelkies,
		UpstreamAddr:     upstream.HostPort,
		TargetContainer:  "ange-chrome-browser",
		GatewayContainer: "ange-chrome-gateway",
		PoolEnabled:      true,
		APISecret:        apiSecret,
		InsecureCookie:   true,
		SessionTTL:       time.Hour,
		IdleTimeout:      15 * time.Minute,
		DisconnectGrace:  60 * time.Second,
		StopTimeout:      5 * time.Second,
		WakingTimeout:    5 * time.Second,
		KeepAliveMaxMin:  360,
		AllowPrivateURLs: true,
		DefaultUIMode:    config.UIModeStandard,
		ChromePolicyDir:  t.TempDir(),
		BrowserTemplate:  tmpl,
	}

	pwdHash, err := auth.HashPassword(adminPass)
	if err != nil {
		t.Fatalf("auth.HashPassword: %v", err)
	}
	st, err := store.Open(store.Options{
		DataDir:              dataDir,
		EnvAPISecret:         cfg.APISecret,
		EnvStandalonePwdHash: pwdHash,
		FlushInterval:        time.Hour,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	fakeDoc := &fakeUpdatesDocker{
		curImage: dockerctl.ImageInfo{
			ID:      oldConfigDigest,
			Created: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			Labels: map[string]string{
				"org.opencontainers.image.version": "159.0.8154.112-1-ls146",
			},
		},
		pulledImage: dockerctl.ImageInfo{
			ID:          newConfigDigest,
			RepoDigests: []string{registryHost + "/linuxserver/chrome@" + indexDigest},
			Created:     time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC),
			Labels: map[string]string{
				"org.opencontainers.image.version": "159.0.8154.112-1-ls147",
			},
		},
	}
	fakePool := &fakePoolCoordinator{
		imageRef:  imageRef,
		targetID:  oldConfigDigest,
		upToDate:  1,
		idleOld:   1,
		activeOld: 1,
	}

	updMgr := updater.NewManager(updater.Options{
		Config:            cfg,
		Store:             st,
		Docker:            fakeDoc,
		Pool:              fakePool,
		GatewayVersion:    "0.3.0",
		GitHubAPIBase:     mockSrv.BaseURL,
		GitHubRepo:        "liandu2024/AnGe-Chrome",
		TargetOS:          "linux",
		TargetArch:        runtime.GOARCH,
		HTTPClient:        mockSrv.Client(),
		DisableBackground: true,
	})
	defer updMgr.Close()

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
		Updater:   updMgr,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	var h http.Handler = srv

	// 1. Unauthenticated access rejected with 401
	unauthReq := httptest.NewRequest(http.MethodGet, "/admin/api/updates", nil)
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET /admin/api/updates status = %d, want 401", unauthRec.Code)
	}

	// 2. Bearer API key rejected on /admin/api/updates
	bearerReq := httptest.NewRequest(http.MethodGet, "/admin/api/updates", nil)
	bearerReq.Header.Set("Authorization", "Bearer "+apiSecret)
	bearerRec := httptest.NewRecorder()
	h.ServeHTTP(bearerRec, bearerReq)
	if bearerRec.Code != http.StatusUnauthorized {
		t.Fatalf("bearer GET /admin/api/updates status = %d, want 401", bearerRec.Code)
	}

	// 3. Login as admin
	loginReq := httptest.NewRequest(http.MethodPost, "/admin/api/login", strings.NewReader(`{"password":"`+adminPass+`"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set(AdminCSRFHeader, "1")
	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("admin login status = %d, body = %s", loginRec.Code, loginRec.Body.String())
	}
	adminCookies := loginRec.Result().Cookies()

	addAdminAuth := func(req *http.Request, withCSRF bool) {
		for _, c := range adminCookies {
			req.AddCookie(c)
		}
		if withCSRF {
			req.Header.Set(AdminCSRFHeader, "1")
		}
	}

	// 4. POST without CSRF header rejected with 403
	noCSRFReq := httptest.NewRequest(http.MethodPost, "/admin/api/updates/check", strings.NewReader(`{"target":"all"}`))
	addAdminAuth(noCSRFReq, false)
	noCSRFRec := httptest.NewRecorder()
	h.ServeHTTP(noCSRFRec, noCSRFReq)
	if noCSRFRec.Code != http.StatusForbidden {
		t.Fatalf("POST without CSRF status = %d, want 403", noCSRFRec.Code)
	}

	// 5. Initial bootstrap hasUpdate == false
	bootReq1 := httptest.NewRequest(http.MethodGet, "/admin/api/bootstrap", nil)
	addAdminAuth(bootReq1, true)
	bootRec1 := httptest.NewRecorder()
	h.ServeHTTP(bootRec1, bootReq1)
	var boot1 map[string]any
	if err := json.Unmarshal(bootRec1.Body.Bytes(), &boot1); err != nil {
		t.Fatalf("decode bootstrap 1: %v", err)
	}
	if boot1["hasUpdate"] != false {
		t.Fatalf("initial bootstrap hasUpdate = %v, want false", boot1["hasUpdate"])
	}

	// 6. Trigger POST /admin/api/updates/check (all) -> discovers Chrome 160.0.8200.12 & Gateway v0.4.0
	checkReq := httptest.NewRequest(http.MethodPost, "/admin/api/updates/check", strings.NewReader(`{"target":"all"}`))
	checkReq.Header.Set("Content-Type", "application/json")
	addAdminAuth(checkReq, true)
	checkRec := httptest.NewRecorder()
	h.ServeHTTP(checkRec, checkReq)
	if checkRec.Code != http.StatusOK {
		t.Fatalf("POST /admin/api/updates/check status = %d, body = %s", checkRec.Code, checkRec.Body.String())
	}
	var snapAfterCheck updater.Snapshot
	if err := json.Unmarshal(checkRec.Body.Bytes(), &snapAfterCheck); err != nil {
		t.Fatalf("decode check snapshot: %v", err)
	}
	if !snapAfterCheck.HasUpdate || !snapAfterCheck.Chrome.UpdateAvailable || !snapAfterCheck.Gateway.UpdateAvailable {
		t.Fatalf("expected both Chrome & Gateway updateAvailable=true, got %+v", snapAfterCheck)
	}
	if snapAfterCheck.Chrome.CurrentVersion != "159.0.8154.112-1-ls146" || snapAfterCheck.Chrome.LatestVersion != "159.0.8154.112-1-ls147" {
		t.Fatalf("unexpected Chrome versions: cur=%q latest=%q", snapAfterCheck.Chrome.CurrentVersion, snapAfterCheck.Chrome.LatestVersion)
	}
	if snapAfterCheck.Gateway.LatestVersion != "v0.4.0" || !snapAfterCheck.Gateway.InitEmbeddedSync {
		t.Fatalf("unexpected Gateway status: %+v", snapAfterCheck.Gateway)
	}

	// Bootstrap now reflects hasUpdate == true
	bootReq2 := httptest.NewRequest(http.MethodGet, "/admin/api/bootstrap", nil)
	addAdminAuth(bootReq2, true)
	bootRec2 := httptest.NewRecorder()
	h.ServeHTTP(bootRec2, bootReq2)
	var boot2 map[string]any
	_ = json.Unmarshal(bootRec2.Body.Bytes(), &boot2)
	if boot2["hasUpdate"] != true {
		t.Fatalf("bootstrap after check hasUpdate = %v, want true", boot2["hasUpdate"])
	}

	// 7. Trigger POST /admin/api/updates/chrome/apply while 1 active session is running:
	//    idle workspace reconciled, active workspace untouched, old image NOT deleted while activeUsingOld > 0
	applyReq := httptest.NewRequest(http.MethodPost, "/admin/api/updates/chrome/apply", strings.NewReader(`{}`))
	applyReq.Header.Set("Content-Type", "application/json")
	addAdminAuth(applyReq, true)
	applyRec := httptest.NewRecorder()
	h.ServeHTTP(applyRec, applyReq)
	if applyRec.Code != http.StatusOK {
		t.Fatalf("POST /admin/api/updates/chrome/apply status = %d, body = %s", applyRec.Code, applyRec.Body.String())
	}

	var finalSnap updater.Snapshot
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		getReq := httptest.NewRequest(http.MethodGet, "/admin/api/updates", nil)
		addAdminAuth(getReq, true)
		getRec := httptest.NewRecorder()
		h.ServeHTTP(getRec, getReq)
		if getRec.Code != http.StatusOK {
			t.Fatalf("GET /admin/api/updates status = %d", getRec.Code)
		}
		_ = json.Unmarshal(getRec.Body.Bytes(), &finalSnap)
		if !finalSnap.Chrome.Updating && finalSnap.Chrome.CurrentVersion == "159.0.8154.112-1-ls147" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if finalSnap.Chrome.Updating || finalSnap.Chrome.UpdateAvailable {
		t.Fatalf("Chrome update did not complete cleanly: %+v", finalSnap.Chrome)
	}
	if finalSnap.Chrome.Workspaces.ActiveUsingOld != 1 {
		t.Fatalf("expected 1 active workspace protected from interruption, got %+v", finalSnap.Chrome.Workspaces)
	}
	fakeDoc.mu.Lock()
	removedWhileActive := len(fakeDoc.removedIDs)
	pullsAfterFirstUpdate := fakeDoc.pullCount
	fakeDoc.mu.Unlock()
	if removedWhileActive != 0 {
		t.Fatalf("expected old image NOT to be pruned while activeUsingOld=1, removed=%v", fakeDoc.removedIDs)
	}

	// 7b. Triggering POST /admin/api/updates/chrome/apply again when already up-to-date MUST return 409 Conflict (already_up_to_date) with ZERO PullImage calls
	applyAgainReq := httptest.NewRequest(http.MethodPost, "/admin/api/updates/chrome/apply", strings.NewReader(`{}`))
	applyAgainReq.Header.Set("Content-Type", "application/json")
	addAdminAuth(applyAgainReq, true)
	applyAgainRec := httptest.NewRecorder()
	h.ServeHTTP(applyAgainRec, applyAgainReq)
	if applyAgainRec.Code != http.StatusConflict {
		t.Fatalf("POST /admin/api/updates/chrome/apply when up-to-date status = %d, want 409; body = %s", applyAgainRec.Code, applyAgainRec.Body.String())
	}
	var conflictPayload map[string]any
	if err := json.Unmarshal(applyAgainRec.Body.Bytes(), &conflictPayload); err != nil {
		t.Fatalf("decode 409 payload: %v", err)
	}
	if conflictPayload["ok"] != false || conflictPayload["error"] != "already_up_to_date" || conflictPayload["message"] != "当前已是最新版本，无需更新" {
		t.Fatalf("unexpected 409 already_up_to_date payload: %+v", conflictPayload)
	}
	fakeDoc.mu.Lock()
	pullsAfterBlockedApply := fakeDoc.pullCount
	fakeDoc.mu.Unlock()
	if pullsAfterBlockedApply != pullsAfterFirstUpdate {
		t.Fatalf("expected zero extra PullImage calls on 409 already_up_to_date, before=%d after=%d", pullsAfterFirstUpdate, pullsAfterBlockedApply)
	}

	// Simulate gateway matching v0.3.0 -> hasUpdate becomes false
	ghMu.Lock()
	ghLatestTag = "v0.3.0"
	ghMu.Unlock()
	gwCheckReq := httptest.NewRequest(http.MethodPost, "/admin/api/updates/check", strings.NewReader(`{"target":"gateway"}`))
	gwCheckReq.Header.Set("Content-Type", "application/json")
	addAdminAuth(gwCheckReq, true)
	gwCheckRec := httptest.NewRecorder()
	h.ServeHTTP(gwCheckRec, gwCheckReq)
	if gwCheckRec.Code != http.StatusOK {
		t.Fatalf("gateway re-check status = %d", gwCheckRec.Code)
	}
	bootReq3 := httptest.NewRequest(http.MethodGet, "/admin/api/bootstrap", nil)
	addAdminAuth(bootReq3, true)
	bootRec3 := httptest.NewRecorder()
	h.ServeHTTP(bootRec3, bootReq3)
	var boot3 map[string]any
	_ = json.Unmarshal(bootRec3.Body.Bytes(), &boot3)
	if boot3["hasUpdate"] != false {
		t.Fatalf("bootstrap after updates resolved hasUpdate = %v, want false", boot3["hasUpdate"])
	}

	// 8. Dedicated /admin/api/updates/settings endpoint: auth, CSRF, validation, NotifySettingsChanged, and non-overwrite by PUT /admin/api/settings
	unauthUpdSetReq := httptest.NewRequest(http.MethodGet, "/admin/api/updates/settings", nil)
	unauthUpdSetRec := httptest.NewRecorder()
	h.ServeHTTP(unauthUpdSetRec, unauthUpdSetReq)
	if unauthUpdSetRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET /admin/api/updates/settings status = %d, want 401", unauthUpdSetRec.Code)
	}

	noCSRFUpdSetReq := httptest.NewRequest(http.MethodPut, "/admin/api/updates/settings", strings.NewReader(`{"chromeAutoUpdate":true,"chromeScheduleFreq":"daily","chromeScheduleWeekday":0,"chromeScheduleHour":4,"chromePruneOldImages":true}`))
	addAdminAuth(noCSRFUpdSetReq, false)
	noCSRFUpdSetRec := httptest.NewRecorder()
	h.ServeHTTP(noCSRFUpdSetRec, noCSRFUpdSetReq)
	if noCSRFUpdSetRec.Code != http.StatusForbidden {
		t.Fatalf("PUT /admin/api/updates/settings without CSRF status = %d, want 403", noCSRFUpdSetRec.Code)
	}

	getUpdSetReq1 := httptest.NewRequest(http.MethodGet, "/admin/api/updates/settings", nil)
	addAdminAuth(getUpdSetReq1, true)
	getUpdSetRec1 := httptest.NewRecorder()
	h.ServeHTTP(getUpdSetRec1, getUpdSetReq1)
	if getUpdSetRec1.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/updates/settings status = %d, body = %s", getUpdSetRec1.Code, getUpdSetRec1.Body.String())
	}
	var updSetGet1 struct {
		OK       bool                 `json:"ok"`
		Settings store.UpdateSettings `json:"settings"`
	}
	if err := json.Unmarshal(getUpdSetRec1.Body.Bytes(), &updSetGet1); err != nil {
		t.Fatalf("decode GET /admin/api/updates/settings: %v", err)
	}
	if !updSetGet1.OK || updSetGet1.Settings.ChromeScheduleFreq != "weekly" {
		t.Fatalf("unexpected initial GET /admin/api/updates/settings: %+v", updSetGet1)
	}

	// Toggling only auto-update must preserve the configured hour and pruning.
	toggleReq := httptest.NewRequest(http.MethodPut, "/admin/api/updates/settings", strings.NewReader(`{"chromeAutoUpdate":false}`))
	toggleReq.Header.Set("Content-Type", "application/json")
	addAdminAuth(toggleReq, true)
	toggleRec := httptest.NewRecorder()
	h.ServeHTTP(toggleRec, toggleReq)
	wantToggle := updSetGet1.Settings
	wantToggle.ChromeAutoUpdate = false
	if toggleRec.Code != http.StatusOK || st.GetSettings().Updates != wantToggle {
		t.Errorf("partial update discarded unrelated settings: %s", toggleRec.Body.String())
	}

	badUpdSetReq := httptest.NewRequest(http.MethodPut, "/admin/api/updates/settings", strings.NewReader(`{"chromeAutoUpdate":true,"chromeScheduleFreq":"monthly","chromeScheduleWeekday":0,"chromeScheduleHour":4,"chromePruneOldImages":true}`))
	badUpdSetReq.Header.Set("Content-Type", "application/json")
	addAdminAuth(badUpdSetReq, true)
	badUpdSetRec := httptest.NewRecorder()
	h.ServeHTTP(badUpdSetRec, badUpdSetReq)
	if badUpdSetRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid PUT /admin/api/updates/settings status = %d, want 400; body = %s", badUpdSetRec.Code, badUpdSetRec.Body.String())
	}

	validUpdBody := `{"chromeAutoUpdate":true,"chromeScheduleFreq":"daily","chromeScheduleWeekday":3,"chromeScheduleHour":5,"chromePruneOldImages":false}`
	putUpdSetReq := httptest.NewRequest(http.MethodPut, "/admin/api/updates/settings", strings.NewReader(validUpdBody))
	putUpdSetReq.Header.Set("Content-Type", "application/json")
	addAdminAuth(putUpdSetReq, true)
	putUpdSetRec := httptest.NewRecorder()
	h.ServeHTTP(putUpdSetRec, putUpdSetReq)
	if putUpdSetRec.Code != http.StatusOK {
		t.Fatalf("PUT /admin/api/updates/settings status = %d, body = %s", putUpdSetRec.Code, putUpdSetRec.Body.String())
	}
	var updSetPutResp struct {
		OK       bool                 `json:"ok"`
		Settings store.UpdateSettings `json:"settings"`
	}
	if err := json.Unmarshal(putUpdSetRec.Body.Bytes(), &updSetPutResp); err != nil {
		t.Fatalf("decode PUT /admin/api/updates/settings: %v", err)
	}
	if !updSetPutResp.OK || !updSetPutResp.Settings.Configured || updSetPutResp.Settings.ChromeScheduleFreq != "daily" || updSetPutResp.Settings.ChromeScheduleHour != 5 || updSetPutResp.Settings.ChromePruneOldImages != false {
		t.Fatalf("unexpected saved /admin/api/updates/settings: %+v", updSetPutResp)
	}

	// Verify PUT /admin/api/settings omitting `updates` key (as sent by slimmed settings.js) AND zero-struct Updates both preserve UpdateSettings
	getStReq := httptest.NewRequest(http.MethodGet, "/admin/api/settings", nil)
	addAdminAuth(getStReq, true)
	getStRec := httptest.NewRecorder()
	h.ServeHTTP(getStRec, getStReq)
	var stPayload struct {
		Settings store.RuntimeSettings `json:"settings"`
	}
	if err := json.Unmarshal(getStRec.Body.Bytes(), &stPayload); err != nil {
		t.Fatalf("decode GET /admin/api/settings: %v", err)
	}
	stPayload.Settings.Updates = store.UpdateSettings{}
	stPayload.Settings.KeepAliveMaxMin = 240
	putStructBody, _ := json.Marshal(stPayload.Settings)
	var omittedMap map[string]any
	_ = json.Unmarshal(putStructBody, &omittedMap)
	delete(omittedMap, "updates")
	omittedBody, _ := json.Marshal(omittedMap)

	for _, bodyStr := range []string{string(omittedBody), string(putStructBody)} {
		putReq := httptest.NewRequest(http.MethodPut, "/admin/api/settings", strings.NewReader(bodyStr))
		putReq.Header.Set("Content-Type", "application/json")
		addAdminAuth(putReq, true)
		putRec := httptest.NewRecorder()
		h.ServeHTTP(putRec, putReq)
		if putRec.Code != http.StatusOK {
			t.Fatalf("PUT /admin/api/settings status = %d, body = %s", putRec.Code, putRec.Body.String())
		}
	}

	verifyUpdReq := httptest.NewRequest(http.MethodGet, "/admin/api/updates", nil)
	addAdminAuth(verifyUpdReq, true)
	verifyUpdRec := httptest.NewRecorder()
	h.ServeHTTP(verifyUpdRec, verifyUpdReq)
	var snapWithSettings updater.Snapshot
	_ = json.Unmarshal(verifyUpdRec.Body.Bytes(), &snapWithSettings)
	if snapWithSettings.Settings.ChromeScheduleFreq != "daily" ||
		snapWithSettings.Settings.ChromeScheduleWeekday != 3 ||
		snapWithSettings.Settings.ChromeScheduleHour != 5 ||
		snapWithSettings.Settings.ChromePruneOldImages != false {
		t.Fatalf("updater or PUT /admin/api/settings lost saved UpdateSettings: %+v", snapWithSettings.Settings)
	}

	// 9. Stateless store rejects PUT /admin/api/updates/settings with 409 Conflict
	statelessSt, err := store.Open(store.Options{
		Stateless:            true,
		EnvAPISecret:         cfg.APISecret,
		EnvStandalonePwdHash: pwdHash,
	})
	if err != nil {
		t.Fatalf("store.Open(Stateless): %v", err)
	}
	defer func() { _ = statelessSt.Close() }()

	statelessSrv, err := New(Dependencies{
		Config:    cfg,
		Store:     statelessSt,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
	})
	if err != nil {
		t.Fatalf("server.New(stateless): %v", err)
	}
	slLoginReq := httptest.NewRequest(http.MethodPost, "/admin/api/login", strings.NewReader(`{"password":"`+adminPass+`"}`))
	slLoginReq.Header.Set("Content-Type", "application/json")
	slLoginReq.Header.Set(AdminCSRFHeader, "1")
	slLoginRec := httptest.NewRecorder()
	statelessSrv.ServeHTTP(slLoginRec, slLoginReq)
	if slLoginRec.Code != http.StatusOK {
		t.Fatalf("stateless login status = %d", slLoginRec.Code)
	}
	slPutReq := httptest.NewRequest(http.MethodPut, "/admin/api/updates/settings", strings.NewReader(validUpdBody))
	slPutReq.Header.Set("Content-Type", "application/json")
	slPutReq.Header.Set(AdminCSRFHeader, "1")
	for _, c := range slLoginRec.Result().Cookies() {
		slPutReq.AddCookie(c)
	}
	slPutRec := httptest.NewRecorder()
	statelessSrv.ServeHTTP(slPutRec, slPutReq)
	if slPutRec.Code != http.StatusConflict {
		t.Fatalf("stateless PUT /admin/api/updates/settings status = %d, want 409; body = %s", slPutRec.Code, slPutRec.Body.String())
	}
}

func TestSocketProxyComposeImageAllowlistSecurityAndStitchMetadata(t *testing.T) {
	composePath := filepath.Join("..", "..", "deploy", "docker-compose.yml")
	rawCompose, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatalf("read deploy/docker-compose.yml: %v", err)
	}
	text := string(rawCompose)

	extractFlag := func(prefix string) *regexp.Regexp {
		for _, line := range strings.Split(text, "\n") {
			trimmed := strings.TrimSpace(line)
			trimmed = strings.TrimPrefix(trimmed, "- ")
			trimmed = strings.Trim(trimmed, `"`)
			if strings.HasPrefix(trimmed, prefix) {
				pat := strings.TrimPrefix(trimmed, prefix)
				pat = strings.ReplaceAll(pat, `\\`, `\`)
				re, err := regexp.Compile("^" + pat + "$")
				if err != nil {
					t.Fatalf("compile %s regex %q: %v", prefix, pat, err)
				}
				return re
			}
		}
		t.Fatalf("flag %s not found in deploy/docker-compose.yml", prefix)
		return nil
	}

	allowGET := extractFlag("-allowGET=")
	allowPOST := extractFlag("-allowPOST=")
	allowDELETE := extractFlag("-allowDELETE=")

	validDigest := "sha256:" + strings.Repeat("a1b2c3d4", 8)

	// Allowed narrow image endpoints
	mustMatch := []struct {
		name string
		re   *regexp.Regexp
		path string
	}{
		{"GET images list", allowGET, "/v1.45/images/json"},
		{"GET image inspect", allowGET, "/v1.45/images/lscr.io%2Flinuxserver%2Fchrome%3Alatest/json"},
		{"POST images create", allowPOST, "/v1.45/images/create?fromImage=lscr.io%2Flinuxserver%2Fchrome&tag=latest"},
		{"DELETE image sha256 force=false", allowDELETE, "/v1.45/images/" + validDigest + "?force=false"},
	}
	for _, tc := range mustMatch {
		if !tc.re.MatchString(tc.path) {
			t.Errorf("%s should be ALLOWED for %q", tc.name, tc.path)
		}
	}

	// Strictly forbidden high-risk endpoints
	mustBlock := []struct {
		name string
		re   *regexp.Regexp
		path string
	}{
		{"DELETE image force=true", allowDELETE, "/v1.45/images/" + validDigest + "?force=true"},
		{"DELETE image force=1", allowDELETE, "/v1.45/images/" + validDigest + "?force=1"},
		{"DELETE image by tag", allowDELETE, "/v1.45/images/lscr.io%2Flinuxserver%2Fchrome%3Alatest?force=false"},
		{"DELETE unmanaged container", allowDELETE, "/v1.45/containers/other-service?force=true"},
		{"POST container exec", allowPOST, "/v1.45/containers/ange-chrome-u-admin/exec"},
		{"GET volumes", allowGET, "/v1.45/volumes"},
		{"POST volumes create", allowPOST, "/v1.45/volumes/create"},
		{"GET networks", allowGET, "/v1.45/networks"},
	}
	for _, tc := range mustBlock {
		if tc.re.MatchString(tc.path) {
			t.Errorf("%s MUST BE BLOCKED for %q", tc.name, tc.path)
		}
	}

	// Verify .stitch/metadata.json registers settings-updates-v2 when local .stitch/ exists
	metaPath := filepath.Join("..", "..", ".stitch", "metadata.json")
	rawMeta, err := os.ReadFile(metaPath)
	if err != nil {
		if !os.IsNotExist(err) {
			t.Fatalf("read .stitch/metadata.json: %v", err)
		}
		return
	}
	var meta struct {
		Screens []struct {
			Slug string `json:"slug"`
			ID   string `json:"id"`
		} `json:"screens"`
	}
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		t.Fatalf("parse .stitch/metadata.json: %v", err)
	}
	foundStitch := false
	for _, s := range meta.Screens {
		if s.Slug == "settings-updates-v2" && s.ID == "166922b4fae2431cb0bb5adb9a4f2e9f" {
			foundStitch = true
			break
		}
	}
	if !foundStitch {
		t.Fatalf("settings-updates-v2 (166922b4fae2431cb0bb5adb9a4f2e9f) not properly registered in .stitch/metadata.json")
	}
}
