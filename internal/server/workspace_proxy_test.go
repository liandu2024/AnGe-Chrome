package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxy"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
)

type serverPipeNet struct {
	mu        sync.RWMutex
	listeners map[string]*testpipe.Listener
	nextPort  atomic.Int32
}

func newServerPipeNet() *serverPipeNet {
	n := &serverPipeNet{listeners: make(map[string]*testpipe.Listener)}
	n.nextPort.Store(41000)
	return n
}

func (n *serverPipeNet) listen(_, addr string) (net.Listener, error) {
	host, pStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, _ := strconv.Atoi(pStr)
	if port == 0 {
		port = int(n.nextPort.Add(1))
	}
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	ln := testpipe.Listen()
	n.mu.Lock()
	n.listeners[strconv.Itoa(port)] = ln
	n.mu.Unlock()
	return &serverPipeListener{
		Listener: ln,
		addrStr:  net.JoinHostPort(host, strconv.Itoa(port)),
		onClose: func() {
			n.mu.Lock()
			delete(n.listeners, strconv.Itoa(port))
			n.mu.Unlock()
		},
	}, nil
}

func (n *serverPipeNet) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	_, pStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	n.mu.RLock()
	ln, ok := n.listeners[pStr]
	n.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("connection refused: %s", addr)
	}
	return ln.DialContext(ctx, "tcp", addr)
}

type serverPipeAddr string

func (a serverPipeAddr) Network() string { return "tcp" }
func (a serverPipeAddr) String() string  { return string(a) }

type serverPipeListener struct {
	*testpipe.Listener
	addrStr string
	onClose func()
	once    sync.Once
}

func (l *serverPipeListener) Addr() net.Addr { return serverPipeAddr(l.addrStr) }

func (l *serverPipeListener) Close() error {
	l.once.Do(l.onClose)
	return l.Listener.Close()
}

func startMinimalSOCKS5HandshakeServer(t *testing.T, pn *serverPipeNet, wantUser, wantPass string) string {
	t.Helper()
	ln, err := pn.listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock socks5: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var hdr [2]byte
				if _, err := io.ReadFull(conn, hdr[:]); err != nil || hdr[0] != 0x05 {
					return
				}
				methods := make([]byte, int(hdr[1]))
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}
				if wantUser != "" {
					_, _ = conn.Write([]byte{0x05, 0x02})
					var aHdr [2]byte
					if _, err := io.ReadFull(conn, aHdr[:]); err != nil || aHdr[0] != 0x01 {
						return
					}
					u := make([]byte, int(aHdr[1]))
					_, _ = io.ReadFull(conn, u)
					var pl [1]byte
					_, _ = io.ReadFull(conn, pl[:])
					p := make([]byte, int(pl[0]))
					_, _ = io.ReadFull(conn, p)
					if string(u) != wantUser || string(p) != wantPass {
						_, _ = conn.Write([]byte{0x01, 0x01})
						return
					}
					_, _ = conn.Write([]byte{0x01, 0x00})
				} else {
					_, _ = conn.Write([]byte{0x05, 0x00})
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

func TestWorkspaceProxyAPI_VerifyBindManagedPolicyAndSleepCleanup(t *testing.T) {
	pn := newServerPipeNet()
	socksPrefix := "socks5" + "://"

	upstreamAddr := startMinimalSOCKS5HandshakeServer(t, pn, "obuser", "obpass")
	_, upstreamPort, _ := net.SplitHostPort(upstreamAddr)
	deadUpstreamAddr := "127.0.0.1:49999"

	var containerRunning atomic.Bool
	dockerSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_ping":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1.45/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
			running := containerRunning.Load()
			status := "exited"
			if running {
				status = "running"
			}
			_, _ = fmt.Fprintf(w, `{"State":{"Status":%q,"Running":%v,"ExitCode":0}}`, status, running)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			containerRunning.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop"):
			containerRunning.Store(false)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer dockerSrv.Close()

	selkiesSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !containerRunning.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer selkiesSrv.Close()

	var cdpHealthSrv *testpipe.Server
	cdpHealthSrv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !containerRunning.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"Browser":"Chrome/136.0","webSocketDebuggerUrl":"%s%s/devtools/browser/1"}`, "ws"+"://", cdpHealthSrv.HostPort)
	}))
	defer cdpHealthSrv.Close()

	routerDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case selkiesSrv.HostPort:
			return selkiesSrv.Listener.DialContext(ctx, network, addr)
		case cdpHealthSrv.HostPort:
			return cdpHealthSrv.Listener.DialContext(ctx, network, addr)
		case "/var/run/docker-proxy/docker.sock":
			return dockerSrv.Listener.DialContext(ctx, network, addr)
		default:
			return pn.dial(ctx, network, addr)
		}
	}

	policyDir := t.TempDir()
	dataDir := t.TempDir()
	apiSecret := strings.Repeat("Z", 32)
	cfg := &config.Config{
		Listen:              ":8080",
		Driver:              config.DriverSelkies,
		DockerAddr:          "unix:///var/run/docker-proxy/docker.sock",
		DockerAPIVersion:    "v1.45",
		TargetContainer:     "ange-chrome-browser",
		UpstreamAddr:        selkiesSrv.HostPort,
		UpstreamUser:        "ange",
		UpstreamPass:        "pass",
		CDPAddr:             cdpHealthSrv.HostPort,
		DataDir:             dataDir,
		ChromePolicyDir:     policyDir,
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     120 * time.Second,
		StopTimeout:         10 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          time.Hour,
		KeepAliveMaxMin:     360,
		AllowPrivateURLs:    false,
		AllowedProbeProxies: []string{"127.0.0.1"},
		ProbeMaxConcurrency: 2,
		TrustProxy:          true,
		InsecureCookie:      true,
		APISecret:           apiSecret,
		SessionSecret:       strings.Repeat("S", 32),
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	// Create a scoped Open-Box API key in namespace "open-box".
	_, openBoxPlainKey, err := st.CreateAPIKey(store.CreateKeyInput{
		Name:      "Open-Box Diag",
		Caller:    "open-box",
		Namespace: "open-box",
		Scopes:    []string{store.ScopeBrowserRead, store.ScopeBrowserLaunch, store.ScopeBrowserControl},
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	_, _, err = st.CreateAPIKey(store.CreateKeyInput{
		Name:      "ReadOnly",
		Caller:    "ro",
		Namespace: "open-box",
		Scopes:    []string{store.ScopeBrowserRead},
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey ro: %v", err)
	}

	dockerCli, _ := dockerctl.NewClientWithDialer(cfg.DockerAddr, cfg.DockerAPIVersion, routerDial)
	drv, _ := driver.NewWithDialer(cfg, routerDial)
	fakeCDP := &fakeCDPInspector{}
	mgr := lifecycle.NewManager(dockerCli, drv, fakeCDP, lifecycle.Options{
		TargetContainer: cfg.TargetContainer,
		IdleTimeout:     cfg.IdleTimeout,
		DisconnectGrace: cfg.DisconnectGrace,
		StopTimeout:     cfg.StopTimeout,
		WakingTimeout:   cfg.WakingTimeout,
		KeepAliveMaxMin: cfg.KeepAliveMaxMin,
		ProbeInterval:   10 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()

	px, _ := proxy.New(drv, proxy.Hooks{Dial: routerDial})
	srvHandler, err := New(Dependencies{
		Config:              cfg,
		Store:               st,
		Driver:              drv,
		Lifecycle:           mgr,
		Proxy:               px,
		CDP:                 fakeCDP,
		ProxyBridgeListenFn: pn.listen,
		ProxyBridgeDialFn:   pn.dial,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer srvHandler.Close()

	gw := testpipe.NewServer(srvHandler)
	defer gw.Close()
	apiClient := gw.Client()

	doReq := func(token, method, path string, payload any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if payload != nil {
			raw, _ := json.Marshal(payload)
			rdr = bytes.NewReader(raw)
		}
		req, _ := http.NewRequest(method, gw.BaseURL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+token)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := apiClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, b
	}

	readNSPolicy := func(ns string) map[string]any {
		t.Helper()
		p := filepath.Join(policyDir, store.PolicyDirName(ns), store.ChromeManagedPolicyFileName)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", p, err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("Unmarshal(%s): %v", p, err)
		}
		return out
	}

	// 1. Invalid key gets 401 without per-IP 429 lockout; any valid key carries full permissions.
	for i := 0; i < 12; i++ {
		badResp, _ := doReq("agc_bad_revoked_key", http.MethodPut, "/api/v1/workspaces/proxy", map[string]any{
			"userId":      "openbox-diag",
			"proxyServer": socksPrefix + "obuser:obpass@127.0.0.1:" + upstreamPort,
		})
		if badResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("iter %d: expected 401 for bad key without 429 lockout, got %d", i, badResp.StatusCode)
		}
	}

	// 2. Cloud metadata proxy host is still rejected with 400 invalid_proxy_server.
	resp, body := doReq(openBoxPlainKey, http.MethodPut, "/api/v1/workspaces/proxy", map[string]any{
		"userId":      "openbox-diag",
		"proxyServer": socksPrefix + "obuser:obpass@169.254.169.254:1080",
	})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "invalid_proxy_server") {
		t.Fatalf("expected 400 invalid_proxy_server for metadata proxy, got %d: %s", resp.StatusCode, body)
	}

	// 3. Unreachable upstream -> 502 upstream_proxy_unreachable.
	resp, body = doReq(openBoxPlainKey, http.MethodPut, "/api/v1/workspaces/proxy", map[string]any{
		"userId":      "openbox-diag",
		"proxyServer": socksPrefix + "obuser:obpass@" + deadUpstreamAddr,
	})
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "upstream_proxy_unreachable") {
		t.Fatalf("expected 502 upstream_proxy_unreachable, got %d: %s", resp.StatusCode, body)
	}

	// 4. verifyOnly=true -> 200 OK, credentials redacted, ManagedPolicy file NOT mutated with ProxySettings!
	resp, body = doReq(openBoxPlainKey, http.MethodPut, "/api/v1/workspaces/proxy", map[string]any{
		"userId":      "openbox-diag",
		"proxyServer": socksPrefix + "obuser:obpass@127.0.0.1:" + upstreamPort,
		"verifyOnly":  true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("verifyOnly expected 200, got %d: %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "obpass") {
		t.Fatalf("response leaked proxy password: %s", body)
	}
	var verifyOut struct {
		OK         bool   `json:"ok"`
		Verified   bool   `json:"verified"`
		Upstream   string `json:"upstream"`
		LocalProxy string `json:"localProxy"`
	}
	_ = json.Unmarshal(body, &verifyOut)
	if !verifyOut.OK || !verifyOut.Verified || verifyOut.Upstream != socksPrefix+"127.0.0.1:"+upstreamPort || verifyOut.LocalProxy != "" {
		t.Fatalf("unexpected verifyOnly output: %+v", verifyOut)
	}
	polBefore := readNSPolicy("open-box")
	if _, hasProxy := polBefore["ProxySettings"]; hasProxy {
		t.Fatalf("verifyOnly must not write ProxySettings into Managed Policy: %+v", polBefore)
	}

	// 5. verifyOnly=false -> binds local SOCKS5 proxy and writes ProxySettings + QuicAllowed=false + WebRtcIPHandling!
	resp, body = doReq(openBoxPlainKey, http.MethodPut, "/api/v1/workspaces/proxy", map[string]any{
		"userId":       "openbox-diag",
		"proxyServer":  socksPrefix + "obuser:obpass@127.0.0.1:" + upstreamPort,
		"ttlSec":       180,
		"allowPrivate": false,
		"verifyOnly":   false,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bind proxy expected 200, got %d: %s", resp.StatusCode, body)
	}
	var bindOut struct {
		OK           bool   `json:"ok"`
		Verified     bool   `json:"verified"`
		Upstream     string `json:"upstream"`
		LocalProxy   string `json:"localProxy"`
		ExpiresInSec int    `json:"expiresInSec"`
	}
	_ = json.Unmarshal(body, &bindOut)
	if !bindOut.OK || !bindOut.Verified || !strings.HasPrefix(bindOut.LocalProxy, socksPrefix+"127.0.0.1:") || bindOut.ExpiresInSec != 180 {
		t.Fatalf("unexpected bind output: %+v", bindOut)
	}

	polBound := readNSPolicy("open-box")
	ps, ok := polBound["ProxySettings"].(map[string]any)
	if !ok || ps["ProxyMode"] != "fixed_servers" || ps["ProxyServer"] != bindOut.LocalProxy {
		t.Fatalf("ManagedPolicy ProxySettings mismatch: %+v", polBound["ProxySettings"])
	}
	if quic, ok := polBound["QuicAllowed"].(bool); !ok || quic {
		t.Fatalf("ManagedPolicy QuicAllowed = %v, want false", polBound["QuicAllowed"])
	}
	if webrtc, _ := polBound["WebRtcIPHandling"].(string); webrtc != "disable_non_proxied_udp" {
		t.Fatalf("ManagedPolicy WebRtcIPHandling = %q, want disable_non_proxied_udp", webrtc)
	}

	// Verify isolation: standalone namespace policy must NOT have ProxySettings!
	polStandalone := readNSPolicy(store.StandaloneNamespace)
	if _, hasProxy := polStandalone["ProxySettings"]; hasProxy {
		t.Fatalf("standalone namespace policy was polluted by open-box proxy: %+v", polStandalone)
	}

	// 6. DELETE /api/v1/workspaces/proxy -> unbinds and removes ProxySettings/QuicAllowed/WebRtcIPHandling from ManagedPolicy!
	delResp, delBody := doReq(openBoxPlainKey, http.MethodDelete, "/api/v1/workspaces/proxy", nil)
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE proxy expected 200, got %d: %s", delResp.StatusCode, delBody)
	}
	polUnbound := readNSPolicy("open-box")
	for _, k := range []string{"ProxySettings", "QuicAllowed", "WebRtcIPHandling"} {
		if _, exists := polUnbound[k]; exists {
			t.Fatalf("expected %s removed after DELETE proxy, still present: %+v", k, polUnbound)
		}
	}

	// 7. Re-bind proxy, wake workspace, then POST /api/v1/sleep -> must auto-unbind proxy & clean ManagedPolicy!
	resp, _ = doReq(openBoxPlainKey, http.MethodPut, "/api/v1/workspaces/proxy", map[string]any{
		"userId":      "openbox-diag",
		"proxyServer": socksPrefix + "obuser:obpass@127.0.0.1:" + upstreamPort,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-bind failed: %d", resp.StatusCode)
	}
	containerRunning.Store(true)
	_ = mgr.SyncState(context.Background())

	sleepResp, sleepBody := doReq(openBoxPlainKey, http.MethodPost, "/api/v1/sleep", map[string]any{
		"userId": "openbox-diag",
	})
	if sleepResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/sleep failed: %d %s", sleepResp.StatusCode, sleepBody)
	}
	polAfterSleep := readNSPolicy("open-box")
	if _, exists := polAfterSleep["ProxySettings"]; exists {
		t.Fatalf("expected ProxySettings cleared after workspace sleep, got %+v", polAfterSleep)
	}

	// Simulate an unwritable policy location without relying on host UID or file permissions.
	broken := filepath.Join(policyDir, store.PolicyDirName("open-box"), store.ChromeManagedPolicyFileName)
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(broken, 0700); err != nil {
		t.Fatal(err)
	}
	resp, body = doReq(openBoxPlainKey, http.MethodPut, "/api/v1/workspaces/proxy", map[string]any{
		"proxyServer": socksPrefix + "obuser:obpass@127.0.0.1:" + upstreamPort,
	})
	if resp.StatusCode != 500 || !strings.Contains(string(body), "proxy_policy_sync_failed") || srvHandler.activeNamespaceLocalProxy("open-box") != "" {
		t.Fatalf("policy failure left live proxy or false success: %d %s", resp.StatusCode, body)
	}
}
