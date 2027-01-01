package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
)

func sha256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

type fakeUpdaterDocker struct {
	mu          sync.Mutex
	gwImageRef  string
	currentImg  dockerctl.ImageInfo
	previousImg dockerctl.ImageInfo
	pulledImg   dockerctl.ImageInfo
	pullGateCh  chan struct{}
	pullCalls   int
	removedImgs []string
}

func (f *fakeUpdaterDocker) Ping(_ context.Context) error { return nil }

func (f *fakeUpdaterDocker) InspectContainer(_ context.Context, name string) (dockerctl.ContainerState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name == "ange-chrome-gateway" && f.gwImageRef != "" {
		return dockerctl.ContainerState{
			ID:       "gw_1",
			Name:     name,
			ImageRef: f.gwImageRef,
			Running:  true,
		}, nil
	}
	return dockerctl.ContainerState{}, dockerctl.ErrContainerNotFound
}

func (f *fakeUpdaterDocker) StartContainer(_ context.Context, _ string) error       { return nil }
func (f *fakeUpdaterDocker) StopContainer(_ context.Context, _ string, _ int) error { return nil }

func (f *fakeUpdaterDocker) InspectImage(_ context.Context, ref string) (dockerctl.ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ref != "" && ref == f.previousImg.ID {
		return f.previousImg, nil
	}
	if f.currentImg.ID == "" {
		return dockerctl.ImageInfo{}, dockerctl.ErrImageNotFound
	}
	return f.currentImg, nil
}

func (f *fakeUpdaterDocker) ListImages(_ context.Context) ([]dockerctl.ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []dockerctl.ImageInfo{f.currentImg}, nil
}

func (f *fakeUpdaterDocker) PullImage(_ context.Context, ref string, onProgress func(dockerctl.PullProgress)) error {
	f.mu.Lock()
	f.pullCalls++
	gate := f.pullGateCh
	f.mu.Unlock()

	if onProgress != nil {
		onProgress(dockerctl.PullProgress{Status: "Downloading", LayerID: "l1", Current: 50, Total: 100, Percent: 35})
	}
	if gate != nil {
		<-gate
	}
	if onProgress != nil {
		onProgress(dockerctl.PullProgress{Status: "Status: Downloaded newer image", Percent: 100})
	}

	f.mu.Lock()
	f.previousImg = f.currentImg
	f.previousImg.RepoTags = nil
	for _, tag := range f.currentImg.RepoTags {
		if tag != ref {
			f.previousImg.RepoTags = append(f.previousImg.RepoTags, tag)
		}
	}
	f.currentImg = f.pulledImg
	f.mu.Unlock()
	return nil
}

func (f *fakeUpdaterDocker) RemoveImage(_ context.Context, imageID string) error {
	if err := dockerctl.ValidateImageDigestID(imageID); err != nil {
		return err
	}
	f.mu.Lock()
	f.removedImgs = append(f.removedImgs, imageID)
	f.mu.Unlock()
	return nil
}

type fakePoolCoord struct {
	mu             sync.Mutex
	imageRef       string
	targetID       string
	activeUsingOld int
	reconciledIdle int
	total          int
	reconcileCalls int
}

func (p *fakePoolCoord) BrowserImageRef() string { return p.imageRef }

func (p *fakePoolCoord) SetTargetBrowserImageID(id string) {
	p.mu.Lock()
	p.targetID = id
	p.mu.Unlock()
}

func (p *fakePoolCoord) TargetBrowserImageID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.targetID
}

func (p *fakePoolCoord) WorkspaceImageSyncSummary(_ context.Context, targetImageID string) lifecycle.ImageSyncSummary {
	p.mu.Lock()
	defer p.mu.Unlock()
	pending := p.activeUsingOld
	upToDate := p.total - pending
	if upToDate < 0 {
		upToDate = 0
	}
	_ = targetImageID
	return lifecycle.ImageSyncSummary{
		Total:          p.total,
		UpToDate:       upToDate,
		PendingSleep:   pending,
		ActiveUsingOld: p.activeUsingOld,
	}
}

func (p *fakePoolCoord) ReconcileImageUpdate(_ context.Context, targetImageID string) lifecycle.ImageSyncSummary {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.targetID = targetImageID
	p.reconcileCalls++
	pending := p.activeUsingOld
	upToDate := p.total - pending
	return lifecycle.ImageSyncSummary{
		Total:          p.total,
		UpToDate:       upToDate,
		PendingSleep:   pending,
		ActiveUsingOld: p.activeUsingOld,
		ReconciledIdle: p.reconciledIdle,
	}
}

func TestOCIBearerIndexConfigAndCompareLocalRemoteOffline(t *testing.T) {
	cfgJSON := []byte(`{
		"created": "2026-12-20T05:00:00Z",
		"architecture": "amd64",
		"os": "linux",
		"config": {
			"Labels": {
				"org.opencontainers.image.version": "160.0.8200.12-ls150",
				"org.opencontainers.image.created": "2026-12-20T05:30:00Z",
				"build_version": "Linuxserver.io version:- 160.0.8200.12-ls150"
			}
		}
	}`)
	cfgDigest := sha256Digest(cfgJSON)

	platManifest := []byte(fmt.Sprintf(`{
		"schemaVersion": 2,
		"mediaType": %q,
		"config": {"mediaType": "application/vnd.oci.image.config.v1+json", "digest": %q, "size": %d}
	}`, mediaTypeOCIManifest, cfgDigest, len(cfgJSON)))
	platDigest := sha256Digest(platManifest)

	indexManifest := []byte(fmt.Sprintf(`{
		"schemaVersion": 2,
		"mediaType": %q,
		"manifests": [
			{"mediaType": %q, "digest": "sha256:1111111111111111111111111111111111111111111111111111111111111111", "platform": {"os": "linux", "architecture": "arm64"}},
			{"mediaType": %q, "digest": %q, "platform": {"os": "linux", "architecture": "amd64"}}
		]
	}`, mediaTypeOCIIndex, mediaTypeOCIManifest, mediaTypeOCIManifest, platDigest))
	indexDigest := sha256Digest(indexManifest)

	var regSrv *testpipe.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("service") != "lscr.io" || r.URL.Query().Get("scope") != "repository:linuxserver/chrome:pull" {
			http.Error(w, "bad token query", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"offline-bearer-tok"}`))
	})
	mux.HandleFunc("/v2/linuxserver/chrome/manifests/latest", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer offline-bearer-tok" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="lscr.io",scope="repository:linuxserver/chrome:pull"`, regSrv.BaseURL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Docker-Content-Digest", indexDigest)
		w.Header().Set("Content-Type", mediaTypeOCIIndex)
		_, _ = w.Write(indexManifest)
	})
	mux.HandleFunc("/v2/linuxserver/chrome/manifests/"+platDigest, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer offline-bearer-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Docker-Content-Digest", platDigest)
		w.Header().Set("Content-Type", mediaTypeOCIManifest)
		_, _ = w.Write(platManifest)
	})
	mux.HandleFunc("/v2/linuxserver/chrome/blobs/"+cfgDigest, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer offline-bearer-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(cfgJSON)
	})

	regSrv = testpipe.NewServer(mux)
	defer regSrv.Close()

	regHost := strings.TrimPrefix(regSrv.BaseURL, "http:"+"//")
	imageRef := regHost + "/linuxserver/chrome:latest"

	meta, err := FetchRemoteImageMeta(context.Background(), regSrv.Client(), imageRef, "linux", "amd64")
	if err != nil {
		t.Fatalf("FetchRemoteImageMeta: %v", err)
	}
	if meta.Version != "160.0.8200.12-ls150" || meta.IndexDigest != indexDigest || meta.PlatformDigest != platDigest || meta.ConfigDigest != cfgDigest {
		t.Fatalf("unexpected RemoteImageMeta: %+v", meta)
	}

	// Verify ExtractImageVersion preserves full -ls... suffixes from both OCI version and build_version labels
	if got := ExtractImageVersion(map[string]string{"org.opencontainers.image.version": "159.0.8154.112-1-ls146"}); got != "159.0.8154.112-1-ls146" {
		t.Fatalf("ExtractImageVersion(oci label) = %q, want 159.0.8154.112-1-ls146", got)
	}
	if got := ExtractImageVersion(map[string]string{"build_version": "Linuxserver.io version:- 159.0.8154.112-1-ls147 Build-date:- 2026-12-20T01:02:03+00:00"}); got != "159.0.8154.112-1-ls147" {
		t.Fatalf("ExtractImageVersion(build_version) = %q, want 159.0.8154.112-1-ls147", got)
	}

	if !CompareLocalAndRemote(dockerctl.ImageInfo{ID: cfgDigest}, meta) {
		t.Fatal("expected match when local.ID == remote.ConfigDigest")
	}
	if !CompareLocalAndRemote(dockerctl.ImageInfo{ID: "sha256:other", RepoDigests: []string{regHost + "/linuxserver/chrome@" + indexDigest}}, meta) {
		t.Fatal("expected match when local.RepoDigests contains IndexDigest")
	}
	if !CompareLocalAndRemote(dockerctl.ImageInfo{ID: "sha256:other", RepoDigests: []string{regHost + "/linuxserver/chrome@" + platDigest}}, meta) {
		t.Fatal("expected match when local.RepoDigests contains PlatformDigest")
	}
	if CompareLocalAndRemote(dockerctl.ImageInfo{ID: "sha256:9999999999999999999999999999999999999999999999999999999999999999"}, meta) {
		t.Fatal("expected mismatch on outdated local image digest")
	}
}

func TestGitHubLatestRelease404AndSemverOffline(t *testing.T) {
	if CompareSemver("v0.3.0", "v0.4.0") >= 0 || CompareSemver("0.3.0", "v0.3.0") != 0 || CompareSemver("v0.4.0", "v0.4.0-rc.1") <= 0 {
		t.Fatal("unexpected CompareSemver ordering")
	}

	releaseHTMLURL := "https://" + "example.invalid/releases/v0.4.0"
	var return404 bool
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/liandu2024/AnGe-Chrome/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		if return404 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":     "v0.4.0",
			"html_url":     releaseHTMLURL,
			"published_at": "2026-12-20T08:00:00Z",
		})
	})
	ghSrv := testpipe.NewServer(mux)
	defer ghSrv.Close()

	return404 = true
	noRel, err := FetchLatestRelease(context.Background(), ghSrv.Client(), ghSrv.BaseURL, DefaultGitHubRepo, "0.3.0")
	if err != nil || noRel.HasRelease || noRel.UpdateAvailable {
		t.Fatalf("expected graceful HasRelease=false on 404, got (%+v, %v)", noRel, err)
	}

	return404 = false
	rel, err := FetchLatestRelease(context.Background(), ghSrv.Client(), ghSrv.BaseURL, DefaultGitHubRepo, "0.3.0")
	if err != nil || !rel.HasRelease || !rel.UpdateAvailable || rel.LatestVersion != "v0.4.0" || rel.HTMLURL != releaseHTMLURL {
		t.Fatalf("expected updateAvailable=true for v0.3.0 -> v0.4.0, got (%+v, %v)", rel, err)
	}
}

func TestManagerSingleFlightActiveProtectionOldImagePruneLocalBuildAndSchedule(t *testing.T) {
	oldCfgBytes := []byte(`{"architecture":"amd64","os":"linux","config":{"Labels":{"org.opencontainers.image.version":"159.0.8154.112"}}}`)
	oldDigest := sha256Digest(oldCfgBytes)
	newCfgBytes := []byte(`{"architecture":"amd64","os":"linux","config":{"Labels":{"org.opencontainers.image.version":"160.0.8200.12"}}}`)
	newDigest := sha256Digest(newCfgBytes)
	manifestBytes := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"digest":%q}}`, mediaTypeOCIManifest, newDigest))
	manifestDigest := sha256Digest(manifestBytes)

	releaseHTMLURL := "https://" + "example.invalid/releases/v0.9.0"
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/linuxserver/chrome/manifests/latest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", manifestDigest)
		w.Header().Set("Content-Type", mediaTypeOCIManifest)
		_, _ = w.Write(manifestBytes)
	})
	mux.HandleFunc("/v2/linuxserver/chrome/blobs/"+newDigest, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(newCfgBytes)
	})
	mux.HandleFunc("/repos/liandu2024/AnGe-Chrome/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v0.9.0",
			"html_url": releaseHTMLURL,
		})
	})
	upSrv := testpipe.NewServer(mux)
	defer upSrv.Close()
	regHost := strings.TrimPrefix(upSrv.BaseURL, "http://")
	browserRef := regHost + "/linuxserver/chrome:latest"

	st, err := store.Open(store.Options{
		DataDir:         t.TempDir(),
		DefaultSettings: store.DefaultRuntimeSettings(),
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	gateCh := make(chan struct{})
	fkDocker := &fakeUpdaterDocker{
		gwImageRef: "ange-chrome:local",
		currentImg: dockerctl.ImageInfo{
			ID:       oldDigest,
			RepoTags: []string{browserRef},
			Labels:   map[string]string{"org.opencontainers.image.version": "159.0.8154.112"},
		},
		pulledImg: dockerctl.ImageInfo{
			ID:          newDigest,
			RepoTags:    []string{browserRef},
			RepoDigests: []string{regHost + "/linuxserver/chrome@" + manifestDigest},
			Labels:      map[string]string{"org.opencontainers.image.version": "160.0.8200.12"},
		},
		pullGateCh: gateCh,
	}
	fkPool := &fakePoolCoord{
		imageRef:       browserRef,
		total:          2,
		reconciledIdle: 2,
		activeUsingOld: 0,
	}

	curTime := time.Date(2026, 12, 20, 4, 5, 0, 0, time.UTC) // Sunday 04:05
	mgr := NewManager(Options{
		Config:            &config.Config{GatewayContainer: "ange-chrome-gateway"},
		Store:             st,
		Docker:            fkDocker,
		Pool:              fkPool,
		GatewayVersion:    "0.3.0",
		GitHubAPIBase:     upSrv.BaseURL,
		GitHubRepo:        DefaultGitHubRepo,
		TargetOS:          "linux",
		TargetArch:        "amd64",
		HTTPClient:        upSrv.Client(),
		Now:               func() time.Time { return curTime },
		DisableBackground: true,
	})
	defer mgr.Close()

	// 1. CheckNow detects Chrome update (159 -> 160), while Gateway local build ("ange-chrome:local") suppresses false update nag
	snap1, err := mgr.CheckNow(context.Background(), TargetAll)
	if err != nil {
		t.Fatalf("CheckNow: %v", err)
	}
	if !snap1.Chrome.UpdateAvailable || snap1.Chrome.CurrentVersion != "159.0.8154.112" || snap1.Chrome.LatestVersion != "160.0.8200.12" {
		t.Fatalf("unexpected Chrome status after CheckNow: %+v", snap1.Chrome)
	}
	if !snap1.Gateway.LocalBuild || snap1.Gateway.State != StateLocalBuild || snap1.Gateway.UpdateAvailable {
		t.Fatalf("expected local build gateway to suppress updateAvailable, got %+v", snap1.Gateway)
	}
	if !mgr.HasAvailableUpdate() {
		t.Fatal("expected HasAvailableUpdate() == true when Chrome update is available")
	}

	// 2. Single-flight guard: second StartChromeUpdate while first pull is gated returns ErrUpdateInProgress
	if err := mgr.StartChromeUpdate(TriggerManual); err != nil {
		t.Fatalf("StartChromeUpdate #1: %v", err)
	}
	if err := mgr.StartChromeUpdate(TriggerManual); !errors.Is(err, ErrUpdateInProgress) {
		t.Fatalf("StartChromeUpdate #2 err = %v, want ErrUpdateInProgress", err)
	}
	snapMid := mgr.Snapshot(context.Background())
	if !snapMid.Chrome.Updating || snapMid.Chrome.State != StateUpdating {
		t.Fatalf("expected Chrome state=updating mid-pull, got %+v", snapMid.Chrome)
	}

	close(gateCh)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !mgr.Snapshot(context.Background()).Chrome.Updating {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	snapDone := mgr.Snapshot(context.Background())
	if snapDone.Chrome.Updating || snapDone.Chrome.UpdateAvailable || snapDone.Chrome.CurrentVersion != "160.0.8200.12" {
		t.Fatalf("expected Chrome updated to 160.0.8200.12 and up_to_date, got %+v", snapDone.Chrome)
	}
	fkDocker.mu.Lock()
	removed := append([]string(nil), fkDocker.removedImgs...)
	fkDocker.mu.Unlock()
	if len(removed) != 1 || removed[0] != oldDigest {
		t.Fatalf("expected old image %s pruned once, got %v", oldDigest, removed)
	}
	if mgr.HasAvailableUpdate() {
		t.Fatal("expected HasAvailableUpdate() == false after Chrome update completes and gateway is localBuild")
	}

	// 2b. Already up-to-date guard: calling StartChromeUpdate when local matches upstream MUST return ErrAlreadyUpToDate with ZERO extra PullImage calls
	fkDocker.mu.Lock()
	pullsBeforeGuard := fkDocker.pullCalls
	fkDocker.mu.Unlock()
	if err := mgr.StartChromeUpdate(TriggerManual); !errors.Is(err, ErrAlreadyUpToDate) {
		t.Fatalf("StartChromeUpdate when already up-to-date err = %v, want ErrAlreadyUpToDate", err)
	}
	fkDocker.mu.Lock()
	pullsAfterGuard := fkDocker.pullCalls
	fkDocker.mu.Unlock()
	if pullsAfterGuard != pullsBeforeGuard {
		t.Fatalf("expected zero PullImage calls when already up-to-date, before=%d after=%d", pullsBeforeGuard, pullsAfterGuard)
	}

	// Cold-start (unprobed !hasRemoteChrome) guard: fresh Manager whose local image already matches upstream probes once and returns ErrAlreadyUpToDate without pulling
	coldMgr := NewManager(Options{
		Config:            &config.Config{GatewayContainer: "ange-chrome-gateway"},
		Store:             st,
		Docker:            fkDocker,
		Pool:              fkPool,
		GatewayVersion:    "0.3.0",
		GitHubAPIBase:     upSrv.BaseURL,
		GitHubRepo:        DefaultGitHubRepo,
		TargetOS:          "linux",
		TargetArch:        "amd64",
		HTTPClient:        upSrv.Client(),
		Now:               func() time.Time { return curTime },
		DisableBackground: true,
	})
	defer coldMgr.Close()
	if err := coldMgr.StartChromeUpdate(TriggerManual); !errors.Is(err, ErrAlreadyUpToDate) {
		t.Fatalf("cold StartChromeUpdate when already up-to-date err = %v, want ErrAlreadyUpToDate", err)
	}
	fkDocker.mu.Lock()
	pullsAfterColdGuard := fkDocker.pullCalls
	fkDocker.mu.Unlock()
	if pullsAfterColdGuard != pullsBeforeGuard {
		t.Fatalf("expected zero PullImage calls on cold StartChromeUpdate when already up-to-date, before=%d after=%d", pullsBeforeGuard, pullsAfterColdGuard)
	}

	// 3. Schedule window trigger test (Sunday 04:05 matches default weekly Sunday 04:00, deduplicated in same window, and ActiveUsingOld > 0 skips pruning)
	fkDocker.mu.Lock()
	fkDocker.pullGateCh = nil
	fkDocker.currentImg = dockerctl.ImageInfo{
		ID:       oldDigest,
		RepoTags: []string{browserRef},
		Labels:   map[string]string{"org.opencontainers.image.version": "159.0.8154.112"},
	}
	fkDocker.removedImgs = nil
	fkDocker.mu.Unlock()
	fkPool.mu.Lock()
	fkPool.activeUsingOld = 1
	fkPool.reconciledIdle = 1
	fkPool.mu.Unlock()

	if !mgr.EvaluateScheduleAt(context.Background(), curTime) {
		t.Fatal("expected EvaluateScheduleAt to trigger on Sunday 04:05")
	}
	if mgr.EvaluateScheduleAt(context.Background(), curTime.Add(10*time.Minute)) {
		t.Fatal("expected EvaluateScheduleAt to deduplicate within same Sunday 04:xx window")
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !mgr.Snapshot(context.Background()).Chrome.Updating {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if mgr.Snapshot(context.Background()).Chrome.Updating {
		t.Fatal("scheduled update did not finish")
	}
	fkDocker.mu.Lock()
	removedWhenActive := len(fkDocker.removedImgs)
	fkDocker.mu.Unlock()
	if removedWhenActive != 0 {
		t.Fatalf("must NOT prune old image while ActiveUsingOld > 0, got %d removals", removedWhenActive)
	}
}

// A tag may be pruned after the last successful check.
func TestUpdateAvailableAfterLocalTagRemoved(t *testing.T) {
	cfg := []byte(`{"architecture":"amd64","os":"linux","config":{"Labels":{"org.opencontainers.image.version":"160.0.8200.12"}}}`)
	dig := sha256Digest(cfg)
	manifest := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"digest":%q}}`, mediaTypeOCIManifest, dig))
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/linuxserver/chrome/manifests/latest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", sha256Digest(manifest))
		w.Header().Set("Content-Type", mediaTypeOCIManifest)
		_, _ = w.Write(manifest)
	})
	mux.HandleFunc("/v2/linuxserver/chrome/blobs/"+dig, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(cfg)
	})
	srv := testpipe.NewServer(mux)
	defer srv.Close()
	ref := strings.TrimPrefix(srv.BaseURL, "http://") + "/linuxserver/chrome:latest"
	image := dockerctl.ImageInfo{ID: dig, RepoTags: []string{ref}}
	dk := &fakeUpdaterDocker{currentImg: image, pulledImg: image}
	pool := &fakePoolCoord{imageRef: ref}
	mgr := NewManager(Options{Docker: dk, Pool: pool, TargetArch: "amd64", HTTPClient: srv.Client(), DisableBackground: true})
	defer mgr.Close()
	before, err := mgr.CheckNow(context.Background(), TargetChrome)
	if err != nil || before.Chrome.UpdateAvailable {
		t.Fatalf("precondition: %v %+v", err, before.Chrome)
	}
	dk.mu.Lock()
	dk.currentImg = dockerctl.ImageInfo{}
	dk.mu.Unlock()
	after, err := mgr.CheckNow(context.Background(), TargetChrome)
	if err != nil {
		t.Fatal(err)
	}
	if !after.Chrome.UpdateAvailable || pool.TargetBrowserImageID() != "" {
		t.Fatalf("local image cache was not cleared: %+v", after.Chrome)
	}
	if err := mgr.StartChromeUpdate(TriggerManual); err != nil {
		t.Fatalf("restore missing tag: %v", err)
	}
}
