package driver

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"

	"ange-chrome/internal/config"
	"ange-chrome/internal/testpipe"
)

func TestSelkiesAndKasmDrivers(t *testing.T) {
	streamSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "ange" || p != "s3cret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer streamSrv.Close()

	cdpSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			_, _ = w.Write([]byte(`{"webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/123"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer cdpSrv.Close()

	tlsSrv, err := testpipe.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "kasm_user" || p != "vncpass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	if err != nil {
		t.Fatalf("NewTLSServer: %v", err)
	}
	defer tlsSrv.Close()

	routerDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case streamSrv.HostPort:
			return streamSrv.Listener.DialContext(ctx, network, addr)
		case cdpSrv.HostPort:
			return cdpSrv.Listener.DialContext(ctx, network, addr)
		case tlsSrv.HostPort:
			return tlsSrv.Listener.DialContext(ctx, network, addr)
		default:
			return nil, errors.New("unknown test host: " + addr)
		}
	}

	cfg := &config.Config{
		Driver:       config.DriverSelkies,
		UpstreamAddr: streamSrv.HostPort,
		CDPAddr:      cdpSrv.HostPort,
		UpstreamUser: "ange",
		UpstreamPass: "s3cret",
	}
	drv, err := NewWithDialer(cfg, routerDial)
	if err != nil {
		t.Fatalf("NewWithDialer: %v", err)
	}
	if err := drv.HealthCheck(context.Background()); err != nil {
		t.Fatalf("HealthCheck: %v", err)
	}
	if err := drv.CDPReady(context.Background()); err != nil {
		t.Fatalf("CDPReady: %v", err)
	}

	kasmCfg := &config.Config{
		Driver:       config.DriverKasmVNC,
		UpstreamAddr: tlsSrv.HostPort,
		CDPAddr:      cdpSrv.HostPort,
		UpstreamUser: "kasm_user",
		UpstreamPass: "vncpass",
	}
	kasmDrv, err := NewWithDialer(kasmCfg, routerDial)
	if err != nil {
		t.Fatalf("NewWithDialer kasm: %v", err)
	}
	if err := kasmDrv.HealthCheck(context.Background()); err != nil {
		t.Fatalf("Kasm HealthCheck (self-signed TLS): %v", err)
	}
}

func TestCDPReadyRejectsRedirect(t *testing.T) {
	srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			http.Redirect(w, r, "/fallback", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(`{"webSocketDebuggerUrl":"ws://localhost:9222/devtools/browser/1"}`))
	}))
	defer srv.Close()
	drv, err := NewForEndpoint(config.DriverSelkies, srv.HostPort, srv.HostPort, "", "", srv.Listener.DialContext)
	if err != nil {
		t.Fatal(err)
	}
	if err := drv.CDPReady(context.Background()); err == nil {
		t.Fatal("a redirected version endpoint reported readiness")
	}
}
