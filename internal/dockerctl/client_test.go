package dockerctl

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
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
