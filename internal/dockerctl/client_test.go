package dockerctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"ange-chrome/internal/testpipe"
)

func TestTCPClientInspectStartStop304(t *testing.T) {
	var startCalls atomic.Int32
	var stopCalls atomic.Int32
	var mu sync.Mutex
	var lastStopQuery string

	mux := http.NewServeMux()
	mux.HandleFunc("/_ping", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	})
	mux.HandleFunc("/v1.45/containers/ange-chrome-browser/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"State":{"Status":"exited","Running":false,"ExitCode":0}}`))
	})
	mux.HandleFunc("/v1.45/containers/missing/json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/v1.45/containers/ange-chrome-browser/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if startCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotModified)
	})
	mux.HandleFunc("/v1.45/containers/ange-chrome-browser/stop", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastStopQuery = r.URL.RawQuery
		mu.Unlock()
		if stopCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotModified)
	})

	srv := testpipe.NewServer(mux)
	defer srv.Close()

	var dialedNet string
	cli, err := NewClientWithDialer("socket-proxy:2375", "v1.45", func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialedNet = network
		return srv.Listener.DialContext(ctx, network, addr)
	})
	if err != nil {
		t.Fatalf("NewClientWithDialer: %v", err)
	}

	ctx := context.Background()
	if err := cli.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if dialedNet != "tcp" {
		t.Fatalf("dialedNet = %q, want tcp", dialedNet)
	}

	st, err := cli.InspectContainer(ctx, "ange-chrome-browser")
	if err != nil {
		t.Fatalf("InspectContainer: %v", err)
	}
	if st.Running || st.Status != "exited" || st.ExitCode != 0 {
		t.Fatalf("unexpected state: %+v", st)
	}

	if _, err := cli.InspectContainer(ctx, "missing"); !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("expected ErrContainerNotFound, got %v", err)
	}

	if err := cli.StartContainer(ctx, "ange-chrome-browser"); err != nil {
		t.Fatalf("StartContainer #1 (204): %v", err)
	}
	if err := cli.StartContainer(ctx, "ange-chrome-browser"); err != nil {
		t.Fatalf("StartContainer #2 (304): %v", err)
	}

	if err := cli.StopContainer(ctx, "ange-chrome-browser", 20); err != nil {
		t.Fatalf("StopContainer #1 (204): %v", err)
	}
	mu.Lock()
	gotQuery := lastStopQuery
	mu.Unlock()
	if gotQuery != "t=20" {
		t.Errorf("stop query = %q, want t=20", gotQuery)
	}
	if err := cli.StopContainer(ctx, "ange-chrome-browser", 20); err != nil {
		t.Fatalf("StopContainer #2 (304): %v", err)
	}
}

func TestUnixSocketClient(t *testing.T) {
	srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "docker" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/_ping":
			w.WriteHeader(http.StatusOK)
		case "/v1.45/containers/ange-chrome-browser/json":
			fmt.Fprint(w, `{"State":{"Status":"running","Running":true,"ExitCode":0,"StartedAt":"2026-12-18T10:32:44.196680959Z"}}`)
		case "/v1.45/containers/ange-chrome-browser/start":
			w.WriteHeader(http.StatusNotModified)
		case "/v1.45/containers/ange-chrome-browser/stop":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	const expectedSock = "/var/run/docker-proxy/docker.sock"
	var mu sync.Mutex
	var seenNet, seenAddr string

	cli, err := NewClientWithDialer("unix://"+expectedSock, "v1.45", func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		seenNet = network
		seenAddr = addr
		mu.Unlock()
		return srv.Listener.DialContext(ctx, network, addr)
	})
	if err != nil {
		t.Fatalf("NewClientWithDialer unix: %v", err)
	}

	ctx := context.Background()
	if err := cli.Ping(ctx); err != nil {
		t.Fatalf("Ping unix: %v", err)
	}
	mu.Lock()
	if seenNet != "unix" || seenAddr != expectedSock {
		t.Fatalf("expected unix dial to %q, got net=%q addr=%q", expectedSock, seenNet, seenAddr)
	}
	mu.Unlock()

	st, err := cli.InspectContainer(ctx, "ange-chrome-browser")
	if err != nil || !st.Running || st.Status != "running" || st.StartedAt.IsZero() {
		t.Fatalf("InspectContainer unix: state=%+v err=%v", st, err)
	}
	if got := st.StartedAt.UTC().Format("2006-01-02T15:04:05Z"); got != "2026-12-18T10:32:44Z" {
		t.Fatalf("StartedAt = %q, want 2026-12-18T10:32:44Z", got)
	}
	if err := cli.StartContainer(ctx, "ange-chrome-browser"); err != nil {
		t.Fatalf("StartContainer unix: %v", err)
	}
	if err := cli.StopContainer(ctx, "ange-chrome-browser", 15); err != nil {
		t.Fatalf("StopContainer unix: %v", err)
	}
}

func TestDockerAPIVersionAutoNegotiateAndDowngrade(t *testing.T) {
	t.Run("ping negotiates down to daemon Api-Version header and never bumps up", func(t *testing.T) {
		var sawPath atomic.Value
		srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawPath.Store(r.URL.Path)
			switch r.URL.Path {
			case "/_ping":
				w.Header().Set("Api-Version", "1.43")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("OK"))
			case "/v1.43/containers/ange-chrome-browser/json":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"State":{"Status":"running","Running":true,"ExitCode":0}}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"client version 1.45 is too new. Maximum supported API version is 1.43"}`))
			}
		}))
		defer srv.Close()

		cli, err := NewClientWithDialer("socket-proxy:2375", "v1.45", srv.Listener.DialContext)
		if err != nil {
			t.Fatalf("NewClientWithDialer: %v", err)
		}
		if err := cli.Ping(context.Background()); err != nil {
			t.Fatalf("Ping: %v", err)
		}
		if got := cli.APIVersion(); got != "v1.43" {
			t.Fatalf("APIVersion after ping = %q, want v1.43", got)
		}
		st, err := cli.InspectContainer(context.Background(), "ange-chrome-browser")
		if err != nil || !st.Running {
			t.Fatalf("InspectContainer after negotiation failed: st=%+v err=%v", st, err)
		}
		if got, _ := sawPath.Load().(string); got != "/v1.43/containers/ange-chrome-browser/json" {
			t.Fatalf("last request path = %q, want /v1.43/...", got)
		}

		// Newer server Api-Version must not raise client apiVersion.
		newerSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Api-Version", "1.47")
			w.WriteHeader(http.StatusOK)
		}))
		defer newerSrv.Close()
		cliNewer, _ := NewClientWithDialer("socket-proxy:2375", "v1.45", newerSrv.Listener.DialContext)
		if err := cliNewer.Ping(context.Background()); err != nil {
			t.Fatalf("Ping newer: %v", err)
		}
		if got := cliNewer.APIVersion(); got != "v1.45" {
			t.Fatalf("APIVersion unexpectedly bumped to %q, want v1.45", got)
		}
	})

	t.Run("400 too new on pull and inspect auto-downgrades and retries", func(t *testing.T) {
		var pullAttempts atomic.Int32
		srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/v1.45/") {
				w.Header().Set("Api-Version", "1.43")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"client version 1.45 is too new. Maximum supported API version is 1.43"}`))
				return
			}
			if r.Method == http.MethodPost && r.URL.Path == "/v1.43/images/create" {
				pullAttempts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte("{\"status\":\"Status: Image is up to date for lscr.io/linuxserver/chrome:latest\"}\n"))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		cli, err := NewClientWithDialer("socket-proxy:2375", "v1.45", srv.Listener.DialContext)
		if err != nil {
			t.Fatalf("NewClientWithDialer: %v", err)
		}
		if err := cli.PullImage(context.Background(), "lscr.io/linuxserver/chrome:latest", nil); err != nil {
			t.Fatalf("PullImage with auto-downgrade failed: %v", err)
		}
		if got := cli.APIVersion(); got != "v1.43" {
			t.Fatalf("APIVersion after 400 downgrade = %q, want v1.43", got)
		}
		if pullAttempts.Load() != 1 {
			t.Fatalf("v1.43 pullAttempts = %d, want 1", pullAttempts.Load())
		}
	})
}

func TestCreateContainerFallsBackWhenNanoCPUsUnsupported(t *testing.T) {
	var mu sync.Mutex
	type seenCreate struct {
		path        string
		hasNanoCPUs bool
	}
	var seen []seenCreate

	srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1.45/") {
			w.Header().Set("Api-Version", "1.43")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"client version 1.45 is too new. Maximum supported API version is 1.43"}`))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1.43/containers/create" {
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				HostConfig map[string]any `json:"HostConfig"`
			}
			_ = json.Unmarshal(raw, &payload)
			_, hasNano := payload.HostConfig["NanoCPUs"]
			mu.Lock()
			seen = append(seen, seenCreate{path: r.URL.Path, hasNanoCPUs: hasNano})
			mu.Unlock()
			if hasNano {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"NanoCPUs can not be set, as your kernel does not support CPU CFS scheduler or the cgroup is not mounted"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"cid-synology-ok"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	cli, err := NewClientWithDialer("socket-proxy:2375", "v1.45", srv.Listener.DialContext)
	if err != nil {
		t.Fatalf("NewClientWithDialer: %v", err)
	}

	// First create hits v1.45->v1.43 downgrade AND NanoCPUs CFS fallback in a single CreateContainer call.
	id1, err := cli.CreateContainer(context.Background(), CreateContainerSpec{
		Name:     "ange-chrome-u-standalone",
		Image:    "lscr.io/linuxserver/chrome:latest",
		NanoCPUs: 2_000_000_000,
	})
	if err != nil || id1 != "cid-synology-ok" {
		t.Fatalf("first CreateContainer failed: id=%q err=%v", id1, err)
	}

	// Second create skips NanoCPUs directly without an extra 400 round trip.
	id2, err := cli.CreateContainer(context.Background(), CreateContainerSpec{
		Name:     "ange-chrome-u-second",
		Image:    "lscr.io/linuxserver/chrome:latest",
		NanoCPUs: 2_000_000_000,
	})
	if err != nil || id2 != "cid-synology-ok" {
		t.Fatalf("second CreateContainer failed: id=%q err=%v", id2, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 3 {
		t.Fatalf("expected 3 v1.43 create calls (1 with NanoCPUs + 1 retry + 1 cached skip), got %d: %+v", len(seen), seen)
	}
	if !seen[0].hasNanoCPUs || seen[1].hasNanoCPUs || seen[2].hasNanoCPUs {
		t.Fatalf("unexpected NanoCPUs sequence: %+v", seen)
	}
}

func TestCreateContainerFallsBackWhenMemoryAndSeccompUnsupported(t *testing.T) {
	t.Run("chains API downgrade + NanoCPUs + Memory + seccomp fallbacks and caches all flags", func(t *testing.T) {
		var mu sync.Mutex
		var v141Calls int

		srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/v1.45/") {
				w.Header().Set("Api-Version", "1.41")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"client version 1.45 is too new. Maximum supported API version is 1.41"}`))
				return
			}
			if r.Method == http.MethodPost && r.URL.Path == "/v1.41/containers/create" {
				raw, _ := io.ReadAll(r.Body)
				var payload struct {
					HostConfig struct {
						NanoCPUs    int64    `json:"NanoCPUs"`
						Memory      int64    `json:"Memory"`
						SecurityOpt []string `json:"SecurityOpt"`
					} `json:"HostConfig"`
				}
				_ = json.Unmarshal(raw, &payload)
				mu.Lock()
				v141Calls++
				mu.Unlock()

				if payload.HostConfig.NanoCPUs > 0 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"message":"NanoCPUs can not be set, as your kernel does not support CPU CFS scheduler or the cgroup is not mounted"}`))
					return
				}
				if payload.HostConfig.Memory > 0 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"message":"Memory limit can not be set, as your kernel does not support memory limit capabilities or the cgroup is not mounted"}`))
					return
				}
				for _, opt := range payload.HostConfig.SecurityOpt {
					if strings.HasPrefix(strings.ToLower(opt), "seccomp") {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"message":"seccomp is not enabled in your kernel"}`))
						return
					}
				}
				// Ensure non-seccomp SecurityOpt entries are preserved.
				if len(payload.HostConfig.SecurityOpt) != 1 || payload.HostConfig.SecurityOpt[0] != "apparmor:unconfined" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"message":"expected non-seccomp SecurityOpt preserved"}`))
					return
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"Id":"cid-legacy-ok"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		cli, err := NewClientWithDialer("socket-proxy:2375", "v1.45", srv.Listener.DialContext)
		if err != nil {
			t.Fatalf("NewClientWithDialer: %v", err)
		}
		spec := CreateContainerSpec{
			Name:        "ange-chrome-u-legacy1",
			Image:       "lscr.io/linuxserver/chrome:latest",
			NanoCPUs:    2_000_000_000,
			Memory:      2 * 1024 * 1024 * 1024,
			SecurityOpt: []string{"seccomp:unconfined", "apparmor:unconfined"},
		}
		id1, err := cli.CreateContainer(context.Background(), spec)
		if err != nil || id1 != "cid-legacy-ok" {
			t.Fatalf("first CreateContainer failed: id=%q err=%v", id1, err)
		}

		spec.Name = "ange-chrome-u-legacy2"
		id2, err := cli.CreateContainer(context.Background(), spec)
		if err != nil || id2 != "cid-legacy-ok" {
			t.Fatalf("second CreateContainer failed: id=%q err=%v", id2, err)
		}

		mu.Lock()
		defer mu.Unlock()
		// 1st call: 4 attempts on v1.41 (NanoCPUs -> Memory -> seccomp -> ok); 2nd call: 1 direct attempt.
		if v141Calls != 5 {
			t.Fatalf("v141Calls = %d, want 5", v141Calls)
		}
	})

	t.Run("does not mask invalid small memory parameter error", func(t *testing.T) {
		var calls atomic.Int32
		srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"Minimum memory limit allowed is 6MB"}`))
		}))
		defer srv.Close()

		cli, _ := NewClientWithDialer("socket-proxy:2375", "v1.45", srv.Listener.DialContext)
		_, err := cli.CreateContainer(context.Background(), CreateContainerSpec{
			Name:   "ange-chrome-u-smallmem",
			Image:  "lscr.io/linuxserver/chrome:latest",
			Memory: 1024 * 1024,
		})
		if err == nil || !strings.Contains(err.Error(), "Minimum memory limit") {
			t.Fatalf("expected minimum memory limit error to be returned verbatim, got %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected no retry on parameter error, got %d calls", calls.Load())
		}
	})
}

func TestInspectContainerDecodesNetworks(t *testing.T) {
	srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.45/containers/ange-chrome-gateway/json" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"Id":"gw1",
			"Name":"/ange-chrome-gateway",
			"State":{"Status":"running","Running":true,"ExitCode":0},
			"NetworkSettings":{
				"Networks":{
					"ange-chrome-net":{
						"IPAddress":"172.0.19.2",
						"IPPrefixLen":24,
						"GlobalIPv6Address":"fd00:19::2",
						"GlobalIPv6PrefixLen":64
					}
				}
			}
		}`))
	}))
	defer srv.Close()

	cli, err := NewClientWithDialer("socket-proxy:2375", "v1.45", srv.Listener.DialContext)
	if err != nil {
		t.Fatalf("NewClientWithDialer: %v", err)
	}
	st, err := cli.InspectContainer(context.Background(), "ange-chrome-gateway")
	if err != nil {
		t.Fatalf("InspectContainer: %v", err)
	}
	ep, ok := st.Networks["ange-chrome-net"]
	if !ok {
		t.Fatalf("expected ange-chrome-net network in %+v", st.Networks)
	}
	if ep.IPAddress != "172.0.19.2" || ep.IPPrefixLen != 24 || ep.GlobalIPv6Address != "fd00:19::2" || ep.GlobalIPv6PrefixLen != 64 {
		t.Fatalf("unexpected network endpoint: %+v", ep)
	}
}

func TestAPIRetriesWhenAnotherRequestAlreadyNegotiated(t *testing.T) {
	// Keep the first request in flight while a successful ping downgrades the shared version.
	first := make(chan struct{})
	resume := make(chan struct{})
	srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_ping":
			w.Header().Set("Api-Version", "1.43")
		case "/v1.45/containers/browser/json":
			close(first)
			<-resume
			http.Error(w, "client version 1.45 is too new. Maximum supported API version is 1.43", http.StatusBadRequest)
		case "/v1.43/containers/browser/json":
			_, _ = io.WriteString(w, `{"State":{"Running":true}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cli, err := NewClientWithDialer(srv.BaseURL, "v1.45", srv.Listener.DialContext)
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		_, err := cli.InspectContainer(context.Background(), "browser")
		finished <- err
	}()
	<-first
	err = cli.Ping(context.Background())
	close(resume)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

func TestCreateContainerRejectsInvalidSuccessBody(t *testing.T) {
	for _, body := range []string{"", "{}", `{"Id":" "}`, `{"Id":"test"`} {
		srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, body)
		}))
		cli, err := NewClientWithDialer(srv.BaseURL, "v1.45", srv.Listener.DialContext)
		if err != nil {
			t.Fatal(err)
		}
		_, err = cli.CreateContainer(context.Background(), CreateContainerSpec{Name: "ange-chrome-u-test", Image: "example:latest"})
		srv.Close()
		if err == nil {
			t.Errorf("accepted create response %q without a valid container ID", body)
		}
	}
}
