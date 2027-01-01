package dockerctl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"ange-chrome/internal/testpipe"
)

func TestImageControllerInspectListPullProgressRemoveGuardAndContainerImageID(t *testing.T) {
	const (
		validImgID = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		oldImgID   = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	)

	var lastDeletePath string
	var lastDeleteQuery string
	var lastPullFromImage string
	var lastPullTag string

	mux := http.NewServeMux()
	mux.HandleFunc("/v1.45/containers/ange-chrome-u-test-123456/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"Id":"cid123",
			"Name":"/ange-chrome-u-test-123456",
			"Image":%q,
			"State":{"Status":"running","Running":true,"StartedAt":"2026-12-20T12:00:00Z"},
			"Config":{"Image":"lscr.io/linuxserver/chrome:latest","Env":["TZ=Asia/Shanghai"],"Labels":{"ange.chrome.managed":"true"}}
		}`, validImgID)
	})
	mux.HandleFunc("/v1.45/containers/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `[{
			"Id":"cid123",
			"Names":["/ange-chrome-u-test-123456"],
			"Image":"lscr.io/linuxserver/chrome:latest",
			"ImageID":%q,
			"State":"running",
			"Status":"Up 2 minutes",
			"Labels":{"ange.chrome.managed":"true"}
		}]`, validImgID)
	})
	mux.HandleFunc("/v1.45/images/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `[
			{"Id":%q,"RepoTags":["lscr.io/linuxserver/chrome:latest"],"RepoDigests":["lscr.io/linuxserver/chrome@sha256:aaaa"],"Created":1766200000,"Size":2800000000,"Labels":{"org.opencontainers.image.version":"160.0.8200.12"}},
			{"Id":%q,"RepoTags":["<none>:<none>"],"RepoDigests":["lscr.io/linuxserver/chrome@sha256:bbbb"],"Created":1765000000,"Size":2750000000}
		]`, validImgID, oldImgID)
	})
	mux.HandleFunc("/v1.45/images/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if strings.Contains(r.URL.EscapedPath(), "missing") {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"No such image"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{
				"Id":%q,
				"RepoTags":["lscr.io/linuxserver/chrome:latest"],
				"RepoDigests":["lscr.io/linuxserver/chrome@sha256:aaaa"],
				"Created":"2026-12-20T06:00:00Z",
				"Size":2800000000,
				"Architecture":"amd64",
				"Os":"linux",
				"Config":{"Labels":{"org.opencontainers.image.version":"160.0.8200.12","build_version":"Linuxserver.io version:- 160.0.8200.12-ls12"}}
			}`, validImgID)
		case http.MethodPost:
			if strings.HasSuffix(r.URL.Path, "/images/create") {
				lastPullFromImage = r.URL.Query().Get("fromImage")
				lastPullTag = r.URL.Query().Get("tag")
				if lastPullFromImage == "broken/repo" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"status":"Pulling from broken/repo"}` + "\n" + `{"errorDetail":{"message":"unauthorized: authentication required"},"error":"unauthorized"}` + "\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				lines := []string{
					`{"status":"Pulling from linuxserver/chrome","id":"latest"}`,
					`{"status":"Pulling fs layer","id":"a1b2c3d4"}`,
					`{"status":"Pulling fs layer","id":"e5f6a7b8"}`,
					`{"status":"Downloading","id":"a1b2c3d4","progressDetail":{"current":500,"total":1000}}`,
					`{"status":"Downloading","id":"e5f6a7b8","progressDetail":{"current":1000,"total":2000}}`,
					`{"status":"Download complete","id":"a1b2c3d4"}`,
					`{"status":"Extracting","id":"a1b2c3d4","progressDetail":{"current":1000,"total":1000}}`,
					`{"status":"Pull complete","id":"a1b2c3d4"}`,
					`{"status":"Pull complete","id":"e5f6a7b8"}`,
					`{"status":"Digest: sha256:aaaa"}`,
					`{"status":"Status: Downloaded newer image for lscr.io/linuxserver/chrome:latest"}`,
				}
				_, _ = w.Write([]byte(strings.Join(lines, "\n") + "\n"))
				return
			}
			http.NotFound(w, r)
		case http.MethodDelete:
			lastDeletePath = r.URL.Path
			lastDeleteQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"Deleted":"` + oldImgID + `"}]`))
		default:
			http.NotFound(w, r)
		}
	})

	srv := testpipe.NewServer(mux)
	defer srv.Close()

	cli, err := NewClientWithDialer(srv.BaseURL, "v1.45", srv.Listener.DialContext)
	if err != nil {
		t.Fatalf("NewClientWithDialer: %v", err)
	}
	var _ ImageController = cli

	ctx := context.Background()

	// 1. ContainerState.ImageID & ManagedContainer.ImageID
	st, err := cli.InspectContainer(ctx, "ange-chrome-u-test-123456")
	if err != nil {
		t.Fatalf("InspectContainer: %v", err)
	}
	if st.ImageID != validImgID || st.ImageRef != "lscr.io/linuxserver/chrome:latest" {
		t.Fatalf("InspectContainer ImageID/ImageRef = (%q, %q), want (%q, lscr.io/linuxserver/chrome:latest)", st.ImageID, st.ImageRef, validImgID)
	}
	mcs, err := cli.ListManagedContainers(ctx)
	if err != nil || len(mcs) != 1 || mcs[0].ImageID != validImgID {
		t.Fatalf("ListManagedContainers = (%+v, %v), want ImageID=%q", mcs, err, validImgID)
	}

	// 2. InspectImage (found + 404 ErrImageNotFound) & ListImages
	imgInfo, err := cli.InspectImage(ctx, "lscr.io/linuxserver/chrome:latest")
	if err != nil {
		t.Fatalf("InspectImage: %v", err)
	}
	if imgInfo.ID != validImgID || imgInfo.Architecture != "amd64" || imgInfo.Labels["org.opencontainers.image.version"] != "160.0.8200.12" {
		t.Fatalf("unexpected ImageInfo: %+v", imgInfo)
	}
	if _, err := cli.InspectImage(ctx, "lscr.io/linuxserver/missing:latest"); !errors.Is(err, ErrImageNotFound) {
		t.Fatalf("InspectImage(missing) err = %v, want ErrImageNotFound", err)
	}
	imgs, err := cli.ListImages(ctx)
	if err != nil || len(imgs) != 2 || imgs[0].ID != validImgID || imgs[1].ID != oldImgID {
		t.Fatalf("ListImages = (%+v, %v)", imgs, err)
	}

	// 3. PullImage streaming progress (monotonic 0..100) + stream error handling
	var progresses []PullProgress
	if err := cli.PullImage(ctx, "lscr.io/linuxserver/chrome:latest", func(p PullProgress) {
		progresses = append(progresses, p)
	}); err != nil {
		t.Fatalf("PullImage: %v", err)
	}
	if lastPullFromImage != "lscr.io/linuxserver/chrome" || lastPullTag != "latest" {
		t.Fatalf("pull query = (%q, %q), want (lscr.io/linuxserver/chrome, latest)", lastPullFromImage, lastPullTag)
	}
	if len(progresses) < 5 {
		t.Fatalf("expected >= 5 progress callbacks, got %d", len(progresses))
	}
	prevPct := 0
	sawMidPct := false
	for _, p := range progresses {
		if p.Percent < prevPct || p.Percent < 0 || p.Percent > 100 {
			t.Fatalf("non-monotonic or out-of-range progress %d after %d: %+v", p.Percent, prevPct, p)
		}
		if p.Percent > 0 && p.Percent < 100 {
			sawMidPct = true
		}
		prevPct = p.Percent
	}
	if !sawMidPct || progresses[len(progresses)-1].Percent != 100 {
		t.Fatalf("expected intermediate progress and final 100%%, got %+v", progresses)
	}
	if err := cli.PullImage(ctx, "broken/repo:v1", nil); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("expected stream error on broken/repo, got %v", err)
	}

	// 4. RemoveImage strict ^sha256:[a-f0-9]{64}$ guard & force=false enforcement
	for _, badID := range []string{
		"",
		"lscr.io/linuxserver/chrome:latest",
		"sha256:short",
		"sha256:0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef", // uppercase rejected
		"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef?force=true",
		"../containers/ange-chrome-gateway",
	} {
		if err := cli.RemoveImage(ctx, badID); !errors.Is(err, ErrInvalidImageDigest) {
			t.Fatalf("RemoveImage(%q) err = %v, want ErrInvalidImageDigest", badID, err)
		}
	}
	if lastDeletePath != "" {
		t.Fatalf("invalid RemoveImage IDs must never hit HTTP endpoint, got %q", lastDeletePath)
	}
	if err := cli.RemoveImage(ctx, oldImgID); err != nil {
		t.Fatalf("RemoveImage(valid): %v", err)
	}
	if lastDeletePath != "/v1.45/images/"+oldImgID || lastDeleteQuery != "force=false" {
		t.Fatalf("RemoveImage HTTP call = (%q, %q), want (/v1.45/images/%s, force=false)", lastDeletePath, lastDeleteQuery, oldImgID)
	}
}

func TestPullImageRejectsTruncatedOrInvalidStreams(t *testing.T) {
	for _, body := range []string{
		"",
		"not-json",
		`{"status":"Downloading","id":"1"}`,
		`{"status":"Status: Image is up to date for repo:latest"}` + "\n" + `{"errorDetail":`,
		`{"status":"Status: Image is up to date for repo:latest"}` + "\n" + `{"error":"failed"}`,
	} {
		srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		cli, err := NewClientWithDialer(srv.BaseURL, "v1.45", srv.Listener.DialContext)
		if err != nil {
			t.Fatal(err)
		}
		var complete bool
		err = cli.PullImage(context.Background(), "repo:latest", func(p PullProgress) {
			complete = complete || p.Percent == 100
		})
		srv.Close()
		if err == nil || complete {
			t.Errorf("stream %q produced err=%v complete=%v", body, err, complete)
		}
	}
}
