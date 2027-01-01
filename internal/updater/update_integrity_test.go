package updater

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
)

func TestRemoteMetaRejectsInconsistentResponses(t *testing.T) {
	blob := []byte(`{"architecture":"amd64","os":"linux"}`)
	other := sha256Digest([]byte("different"))
	for _, tc := range []struct {
		name, header, config, arch, pin string
	}{
		{"manifest header mismatch", other, sha256Digest(blob), "amd64", ""},
		{"pinned digest mismatch", "", sha256Digest(blob), "amd64", "@" + other},
		{"config digest mismatch", "", other, "amd64", ""},
		{"wrong architecture", "", sha256Digest(blob), "arm64", ""},
		{"invalid descriptor", "", "sha256:bad", "amd64", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/manifests/") {
					w.Header().Set("Docker-Content-Digest", tc.header)
					fmt.Fprintf(w, `{"schemaVersion":2,"config":{"digest":%q}}`, tc.config)
					return
				}
				_, _ = w.Write(blob)
			}))
			defer reg.Close()
			if _, err := FetchRemoteImageMeta(context.Background(), reg.Client(), reg.HostPort+"/test"+tc.pin, "linux", tc.arch); err == nil {
				t.Fatalf("accepted %s", tc.name)
			}
		})
	}
}

func TestUpdateStatusBeforeAndAfterCheckFailure(t *testing.T) {
	var fail atomic.Bool
	reg := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "/manifests/"):
			fmt.Fprintf(w, `{"config":{"digest":%q}}`, sha256Digest([]byte("{}")))
		case strings.Contains(r.URL.Path, "/blobs/"):
			fmt.Fprint(w, "{}")
		default:
			fmt.Fprint(w, `{"tag_name":"v1.0.0"}`)
		}
	}))
	defer reg.Close()
	m := NewManager(Options{Docker: &fakeUpdaterDocker{currentImg: dockerctl.ImageInfo{ID: sha256Digest([]byte("{}"))}},
		Pool: &fakePoolCoord{imageRef: reg.HostPort + "/test"}, HTTPClient: reg.Client(), GitHubAPIBase: reg.BaseURL,
		GatewayVersion: "1.0.0", GatewayImageHint: "example.com/gateway:latest", DisableBackground: true})
	defer m.Close()
	ctx := context.Background()
	if s := m.Snapshot(ctx); s.Gateway.State != StatePending {
		t.Errorf("unprobed gateway reported as %s", s.Gateway.State)
	}
	if s, err := m.CheckNow(ctx, TargetAll); err != nil || s.Gateway.State != StateUpToDate || s.Chrome.State != StateUpToDate {
		t.Fatalf("initial check %v %+v", err, s)
	}
	fail.Store(true)
	if s, err := m.CheckNow(ctx, TargetAll); err == nil || s.Gateway.State != StateError || s.Chrome.State != StateError {
		t.Errorf("check failure masked by cached status: %v %s %s", err, s.Gateway.State, s.Chrome.State)
	}
}

func TestDisableScheduleDuringCheckStopsPendingPull(t *testing.T) {
	started := make(chan struct{})
	proceed := make(chan struct{})
	reg := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/manifests/") {
			close(started)
			<-proceed
			fmt.Fprintf(w, `{"config":{"digest":%q}}`, sha256Digest([]byte("{}")))
			return
		}
		fmt.Fprint(w, "{}")
	}))
	defer reg.Close()
	dk := &fakeUpdaterDocker{currentImg: dockerctl.ImageInfo{ID: sha256Digest([]byte("old"))}}
	m := NewManager(Options{Docker: dk, Pool: &fakePoolCoord{imageRef: reg.HostPort + "/test"}, HTTPClient: reg.Client(), DisableBackground: true})
	defer m.Close()
	done := make(chan bool, 1)
	go func() {
		done <- m.EvaluateScheduleAt(context.Background(), time.Date(2026, 12, 20, 4, 5, 0, 0, time.UTC))
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(proceed)
		t.Fatal("scheduled check didn't begin")
	}
	cfg := store.DefaultUpdateSettings()
	cfg.ChromeAutoUpdate = false
	m.NotifySettingsChanged(cfg)
	close(proceed)
	if <-done {
		t.Error("scheduled pull started after admin disabled automatic updates")
	}
}

func TestManagerRejectsWorkAfterClose(t *testing.T) {
	dk := &fakeUpdaterDocker{currentImg: dockerctl.ImageInfo{ID: sha256Digest([]byte("old"))}}
	m := NewManager(Options{Docker: dk, DisableBackground: true})
	m.Close()
	if err := m.StartChromeUpdate(TriggerManual); err == nil {
		m.wg.Wait()
		t.Error("manager accepted a new image pull after shutdown")
	}
}

func TestPullUnchangedImageDoesNotReportSuccessfulUpdate(t *testing.T) {
	old := dockerctl.ImageInfo{ID: sha256Digest([]byte("old"))}
	dk := &fakeUpdaterDocker{currentImg: old, pulledImg: old}
	pool := &fakePoolCoord{}
	m := NewManager(Options{Docker: dk, Pool: pool, DisableBackground: true})
	defer m.Close()
	m.hasRemoteChrome, m.chromeUpdateAvail = true, true
	m.remoteChrome.ConfigDigest = sha256Digest([]byte("expected"))
	if err := m.StartChromeUpdate(TriggerManual); err != nil {
		t.Fatal(err)
	}
	m.wg.Wait()
	s := m.Snapshot(context.Background())
	if s.Chrome.State != StateError || s.Chrome.LastError == "" || s.Chrome.LastUpdatedAt != 0 || pool.reconcileCalls != 0 {
		t.Errorf("unchanged image treated as successful update: %+v", s.Chrome)
	}
}

// Simulate a slow InspectImage returning a snapshot captured before the pull.
type delayedInspectDocker struct {
	*fakeUpdaterDocker
	delay   atomic.Bool
	started chan struct{}
	release chan struct{}
}

func (d *delayedInspectDocker) InspectImage(ctx context.Context, ref string) (dockerctl.ImageInfo, error) {
	img, err := d.fakeUpdaterDocker.InspectImage(ctx, ref)
	if d.delay.CompareAndSwap(true, false) {
		close(d.started)
		select {
		case <-ctx.Done():
			return dockerctl.ImageInfo{}, ctx.Err()
		case <-d.release:
		}
	}
	return img, err
}

func TestStaleDockerInspectionCannotResetUpdatedPool(t *testing.T) {
	next := dockerctl.ImageInfo{ID: sha256Digest([]byte("new"))}
	dk := &delayedInspectDocker{
		fakeUpdaterDocker: &fakeUpdaterDocker{currentImg: dockerctl.ImageInfo{ID: sha256Digest([]byte("old"))}, pulledImg: next},
		started:           make(chan struct{}), release: make(chan struct{}),
	}
	pool := &fakePoolCoord{}
	m := NewManager(Options{Docker: dk, Pool: pool, DisableBackground: true})
	defer m.Close()
	m.hasRemoteChrome, m.chromeUpdateAvail = true, true
	m.remoteChrome.ConfigDigest = next.ID
	dk.delay.Store(true)
	done := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() { m.refreshLocalDockerState(ctx); close(done) }()
	select {
	case <-dk.started:
	case <-ctx.Done():
		t.Fatal("Docker inspection did not start")
	}
	if err := m.StartChromeUpdate(TriggerManual); err != nil {
		t.Fatal(err)
	}
	m.wg.Wait()
	close(dk.release)
	<-done
	snap := m.Snapshot(ctx)
	if snap.Chrome.CurrentImageID != next.ID || pool.TargetBrowserImageID() != next.ID || snap.HasUpdate {
		t.Fatalf("stale image restored after pull: %+v", snap.Chrome)
	}
}

func TestCompareSemverPrereleaseIdentifiers(t *testing.T) {
	ordered := []string{"1.2.3-rc", "1.2.3-rc.2", "1.2.3-rc.10", "1.2.3-rc.99", "1.2.3-rc.100000000000000000000", "1.2.3-rc.1a", "1.2.3"}
	for i := 1; i < len(ordered); i++ {
		a, b := ordered[i-1], ordered[i]
		if CompareSemver(a, b) >= 0 || CompareSemver(b, a) <= 0 {
			t.Errorf("expected %q < %q", a, b)
		}
	}
}

func TestCancelledUpdateCheckDoesNotWaitForAnotherProbe(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	reg := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		fmt.Fprint(w, `{"tag_name":"v1.0.0"}`)
	}))
	defer reg.Close()
	m := NewManager(Options{GitHubAPIBase: reg.BaseURL, HTTPClient: reg.Client(), DisableBackground: true})
	defer m.Close()
	done := make(chan struct{})
	go func() { _, _ = m.CheckNow(context.Background(), TargetGateway); close(done) }()
	defer func() { close(release); <-done }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first check never reached registry")
	}
	ctx, cancel := context.WithCancel(context.Background())
	second := make(chan error, 1)
	go func() { _, err := m.CheckNow(ctx, TargetGateway); second <- err }()
	cancel()
	select {
	case err := <-second:
		if err == nil {
			t.Error("cancelled check succeeded")
		}
	case <-time.After(time.Second):
		t.Error("cancelled check is blocked behind another request")
	}
}

func TestAutomaticPrunePreservesTaggedRollbackImage(t *testing.T) {
	const ref = "example.com/browser:latest"
	next := dockerctl.ImageInfo{ID: sha256Digest([]byte("new"))}
	dk := &fakeUpdaterDocker{
		currentImg: dockerctl.ImageInfo{ID: sha256Digest([]byte("old")), RepoTags: []string{ref, "example.com/browser:rollback"}},
		pulledImg:  next,
	}
	m := NewManager(Options{Docker: dk, Pool: &fakePoolCoord{imageRef: ref}, DisableBackground: true})
	defer m.Close()
	m.hasRemoteChrome, m.chromeUpdateAvail = true, true
	m.remoteChrome.ConfigDigest = next.ID
	if err := m.StartChromeUpdate(TriggerManual); err != nil {
		t.Fatal(err)
	}
	m.wg.Wait()
	if len(dk.removedImgs) != 0 {
		t.Fatal("automatic cleanup attempted to delete an image with a separate rollback tag")
	}
}
