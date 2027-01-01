package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ange-chrome/internal/cdp"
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
	_, readOnlyPlainKey, err := st.CreateAPIKey(store.CreateKeyInput{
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

	// 1. Invalid key gets 401 without per-IP 429 lockout; read-only key gets 403 insufficient_scope.
	for i := 0; i < 12; i++ {
		badResp, _ := doReq("agc_bad_revoked_key", http.MethodPut, "/api/v1/workspaces/proxy", map[string]any{
			"userId":      "openbox-diag",
			"proxyServer": socksPrefix + "obuser:obpass@127.0.0.1:" + upstreamPort,
		})
		if badResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("iter %d: expected 401 for bad key without 429 lockout, got %d", i, badResp.StatusCode)
		}
	}
	roResp, roBody := doReq(readOnlyPlainKey, http.MethodPut, "/api/v1/workspaces/proxy", map[string]any{
		"userId":      "openbox-diag",
		"proxyServer": socksPrefix + "obuser:obpass@127.0.0.1:" + upstreamPort,
	})
	if roResp.StatusCode != http.StatusForbidden || !strings.Contains(string(roBody), "insufficient_scope") {
		t.Fatalf("expected 403 insufficient_scope for read-only key, got %d: %s", roResp.StatusCode, roBody)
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

	// Renewing an existing listener must preserve streams but never claim that
	// a failed policy write succeeded. Recover on the next heartbeat.
	policyPath := filepath.Join(policyDir, store.PolicyDirName("open-box"), store.ChromeManagedPolicyFileName)
	if err := os.Remove(policyPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(policyPath, 0700); err != nil {
		t.Fatal(err)
	}
	renew := map[string]any{"proxyServer": socksPrefix + "obuser:obpass@127.0.0.1:" + upstreamPort}
	resp, body = doReq(openBoxPlainKey, http.MethodPut, "/api/v1/workspaces/proxy", renew)
	if resp.StatusCode != 500 || !strings.Contains(string(body), "proxy_policy_sync_failed") || srvHandler.activeNamespaceLocalProxy("open-box") != bindOut.LocalProxy {
		t.Errorf("renewal failed to report persistence error or dropped live proxy: %d %s", resp.StatusCode, body)
	}
	if err := os.Remove(policyPath); err != nil {
		t.Fatal(err)
	}
	resp, body = doReq(openBoxPlainKey, http.MethodPut, "/api/v1/workspaces/proxy", renew)
	if resp.StatusCode != 200 || readNSPolicy("open-box")["ProxySettings"] == nil {
		t.Fatalf("renewal did not restore policy: %d %s", resp.StatusCode, body)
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

func TestSelectPoolBridgeListenAddr(t *testing.T) {
	mustPref := netip.MustParsePrefix
	mustAddr := netip.MustParseAddr

	t.Run("non-RFC1918 single-homed 172.0.19.2/24 binds bridge IP instead of 127.0.0.1", func(t *testing.T) {
		listen, allowed := selectPoolBridgeListenAddr(
			nil,
			nil,
			nil,
			[]netip.Prefix{mustPref("172.0.19.2/24")},
		)
		if listen != "172.0.19.2:0" {
			t.Fatalf("listenAddr = %q, want 172.0.19.2:0", listen)
		}
		if len(allowed) != 0 {
			t.Fatalf("expected nil explicit allowed prefixes, got %v", allowed)
		}
	})

	t.Run("CGNAT 100.64.1.5/24 binds bridge IP instead of 127.0.0.1", func(t *testing.T) {
		listen, _ := selectPoolBridgeListenAddr(
			nil,
			nil,
			nil,
			[]netip.Prefix{mustPref("100.64.1.5/24")},
		)
		if listen != "100.64.1.5:0" {
			t.Fatalf("listenAddr = %q, want 100.64.1.5:0", listen)
		}
	})

	t.Run("multi-homed prefers Docker PoolNetwork IP and pins AllowedClientPrefixes", func(t *testing.T) {
		listen, allowed := selectPoolBridgeListenAddr(
			[]netip.Addr{mustAddr("172.0.19.2")},
			[]netip.Prefix{mustPref("172.0.19.0/24")},
			nil,
			[]netip.Prefix{mustPref("172.18.0.2/16"), mustPref("172.0.19.2/24")},
		)
		if listen != "172.0.19.2:0" {
			t.Fatalf("listenAddr = %q, want 172.0.19.2:0", listen)
		}
		if len(allowed) != 1 || allowed[0] != mustPref("172.0.19.0/24") {
			t.Fatalf("allowed = %v, want [172.0.19.0/24]", allowed)
		}
	})

	t.Run("multi-homed without Docker inspect or DNS falls back to :0 never 127.0.0.1:0", func(t *testing.T) {
		listen, _ := selectPoolBridgeListenAddr(
			nil,
			nil,
			nil,
			[]netip.Prefix{mustPref("172.18.0.2/16"), mustPref("172.0.19.2/24")},
		)
		if listen != ":0" {
			t.Fatalf("listenAddr = %q, want :0", listen)
		}
	})

	t.Run("dual-stack PoolNetwork binds :0 and pins both subnets", func(t *testing.T) {
		listen, allowed := selectPoolBridgeListenAddr(
			[]netip.Addr{mustAddr("172.0.19.2"), mustAddr("fd00:19::2")},
			[]netip.Prefix{mustPref("172.0.19.0/24"), mustPref("fd00:19::/64")},
			nil,
			[]netip.Prefix{mustPref("172.0.19.2/24"), mustPref("fd00:19::2/64")},
		)
		if listen != ":0" {
			t.Fatalf("listenAddr = %q, want :0", listen)
		}
		if len(allowed) != 2 {
			t.Fatalf("allowed = %v, want 2 dual-stack prefixes", allowed)
		}
	})

	t.Run("DNS fallback matches local interface when Docker inspect is empty", func(t *testing.T) {
		listen, allowed := selectPoolBridgeListenAddr(
			nil,
			nil,
			[]netip.Addr{mustAddr("172.0.19.2")},
			[]netip.Prefix{mustPref("172.18.0.2/16"), mustPref("172.0.19.2/24")},
		)
		if listen != "172.0.19.2:0" {
			t.Fatalf("listenAddr = %q, want 172.0.19.2:0", listen)
		}
		if len(allowed) != 1 || allowed[0] != mustPref("172.0.19.0/24") {
			t.Fatalf("allowed = %v, want [172.0.19.0/24]", allowed)
		}
	})

	t.Run("zero non-loopback interfaces falls back to :0 never 127.0.0.1:0", func(t *testing.T) {
		listen, _ := selectPoolBridgeListenAddr(nil, nil, nil, nil)
		if listen != ":0" {
			t.Fatalf("listenAddr = %q, want :0", listen)
		}
	})
}

func TestWorkspaceProxyPoolMode_LeaseExpiryRetryRaceShutdownAndOrphanReconcile(t *testing.T) {
	pn := newServerPipeNet()
	socksPrefix := "socks5" + "://"
	upstreamAddr := startMinimalSOCKS5HandshakeServer(t, pn, "obuser", "obpass")
	_, upstreamPort, _ := net.SplitHostPort(upstreamAddr)

	rootDir := t.TempDir()
	dataDir := filepath.Join(rootDir, "gateway")
	policyDir := filepath.Join(rootDir, "chrome-policy")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(policyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Plant stale ProxySettings in an orphan ns-* directory NOT present in Store.KnownPolicyNamespaces().
	orphanDir := filepath.Join(policyDir, "ns-deadbeefcafe")
	if err := os.MkdirAll(orphanDir, 0o755); err != nil {
		t.Fatal(err)
	}
	orphanPolicyPath := filepath.Join(orphanDir, store.ChromeManagedPolicyFileName)
	orphanStale := `{
  "BrowserSignin": 0,
  "ProxySettings": {
    "ProxyMode": "fixed_servers",
    "ProxyServer": "socks5://ange-chrome-gateway:49999"
  },
  "QuicAllowed": false,
  "WebRtcIPHandling": "disable_non_proxied_udp"
}
`
	if err := os.WriteFile(orphanPolicyPath, []byte(orphanStale), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Listen:              ":8080",
		Driver:              config.DriverSelkies,
		DataDir:             dataDir,
		HostDataDir:         rootDir,
		ChromePolicyDir:     policyDir,
		GatewayContainer:    "ange-chrome-gateway",
		PoolEnabled:         true,
		PoolNetwork:         "ange-chrome-net",
		MaxActiveBrowsers:   2,
		DefaultUIMode:       store.UIModeImmersive,
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     120 * time.Second,
		StopTimeout:         5 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          time.Hour,
		KeepAliveMaxMin:     360,
		AllowPrivateURLs:    false,
		ProbeMaxConcurrency: 2,
		TrustProxy:          true,
		InsecureCookie:      true,
		APISecret:           strings.Repeat("P", 32),
		SessionSecret:       strings.Repeat("Q", 32),
		UpstreamUser:        "ange",
		UpstreamPass:        "pass",
		CDPProxyPort:        config.DefaultCDPProxyPort,
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	_, openBoxKey, err := st.CreateAPIKey(store.CreateKeyInput{
		Name:      "Open-Box Pool",
		Caller:    "open-box",
		Namespace: "open-box",
		Scopes:    []string{store.ScopeBrowserRead, store.ScopeBrowserLaunch, store.ScopeBrowserControl},
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	dockerMock := newMemPoolDocker(rootDir)
	dockerMock.gatewayNetworks = map[string]dockerctl.ContainerNetwork{
		"ange-chrome-net": {
			IPAddress:   "172.0.19.2",
			IPPrefixLen: 24,
		},
	}

	var clockMu sync.Mutex
	curNow := time.Unix(1700000000, 0)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curNow = curNow.Add(d)
		clockMu.Unlock()
	}

	pool, err := lifecycle.NewPoolManager(lifecycle.PoolOptions{
		Config:        cfg,
		Docker:        dockerMock,
		Store:         st,
		ProbeInterval: 10 * time.Millisecond,
		IdleCheckTick: time.Hour,
		Now:           nowFn,
		NewDriver: func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
			return &poolTestDriver{
				docker:        dockerMock,
				containerName: containerName,
				upstreamAddr:  upstreamAddr,
				cdpAddr:       cdpAddr,
			}, nil
		},
		NewCDP: func(containerName, cdpAddr string, allowPrivate bool) cdp.Inspector {
			return &fakeCDPInspector{}
		},
	})
	if err != nil {
		t.Fatalf("NewPoolManager: %v", err)
	}
	defer pool.Close()

	if err := pool.ResolveHostMounts(context.Background()); err != nil {
		t.Fatalf("ResolveHostMounts: %v", err)
	}
	gwAddrs, gwPrefs := pool.GatewayPoolNetworkAddrs()
	if len(gwAddrs) != 1 || gwAddrs[0].String() != "172.0.19.2" || len(gwPrefs) != 1 || gwPrefs[0].String() != "172.0.19.0/24" {
		t.Fatalf("GatewayPoolNetworkAddrs = (%v, %v), want (172.0.19.2, 172.0.19.0/24)", gwAddrs, gwPrefs)
	}

	var listenAddrMu sync.Mutex
	var lastListenAddr string
	srvHandler, err := New(Dependencies{
		Config:                   cfg,
		Store:                    st,
		Pool:                     pool,
		ProxyBridgeNow:           nowFn,
		ProxyBridgeSweepInterval: 15 * time.Millisecond,
		ProxyBridgeListenFn: func(network, address string) (net.Listener, error) {
			listenAddrMu.Lock()
			lastListenAddr = address
			listenAddrMu.Unlock()
			return pn.listen(network, address)
		},
		ProxyBridgeDialFn: pn.dial,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	readJSONMap := func(path string) map[string]any {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", path, err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("Unmarshal(%s): %v", path, err)
		}
		return out
	}

	// 1. Startup must reconcile orphan ns-*/ange-chrome.json and strip stale ProxySettings while keeping BrowserSignin.
	orphanAfterStart := readJSONMap(orphanPolicyPath)
	for _, k := range []string{"ProxySettings", "QuicAllowed", "WebRtcIPHandling"} {
		if _, exists := orphanAfterStart[k]; exists {
			t.Fatalf("startup failed to strip stale %s from orphan policy: %+v", k, orphanAfterStart)
		}
	}
	if _, hasSignin := orphanAfterStart["BrowserSignin"]; !hasSignin {
		t.Fatalf("startup reconciliation unexpectedly removed BrowserSignin: %+v", orphanAfterStart)
	}

	// 2. Pool-mode proxybridge MUST NOT listen on loopback (127.0.0.1:0).
	if host, _, err := net.SplitHostPort(srvHandler.proxyBridge.ListenAddr()); err == nil && (host == "127.0.0.1" || host == "::1" || host == "localhost") {
		t.Fatalf("pool-mode proxybridge ListenAddr must not be loopback, got %q", srvHandler.proxyBridge.ListenAddr())
	}

	gw := testpipe.NewServer(srvHandler)
	defer gw.Close()
	apiClient := gw.Client()

	putProxy := func(ttlSec int) string {
		t.Helper()
		rawBody, _ := json.Marshal(map[string]any{
			"userId":      "openbox-diag",
			"proxyServer": socksPrefix + "obuser:obpass@127.0.0.1:" + upstreamPort,
			"ttlSec":      ttlSec,
		})
		req, _ := http.NewRequest(http.MethodPut, gw.BaseURL+"/api/v1/workspaces/proxy", bytes.NewReader(rawBody))
		req.Header.Set("Authorization", "Bearer "+openBoxKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := apiClient.Do(req)
		if err != nil {
			t.Fatalf("PUT proxy: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT proxy status=%d body=%s", resp.StatusCode, b)
		}
		var out struct {
			LocalProxy string `json:"localProxy"`
		}
		_ = json.Unmarshal(b, &out)
		return out.LocalProxy
	}

	nsPolicyPath := filepath.Join(policyDir, store.PolicyDirName("open-box"), store.ChromeManagedPolicyFileName)
	localProxy := putProxy(30)
	if !strings.HasPrefix(localProxy, socksPrefix+"ange-chrome-gateway:") {
		t.Fatalf("localProxy = %q, want socks5://ange-chrome-gateway:<port>", localProxy)
	}
	listenAddrMu.Lock()
	gotListen := lastListenAddr
	listenAddrMu.Unlock()
	if host, _, err := net.SplitHostPort(gotListen); err == nil && (host == "127.0.0.1" || host == "::1" || host == "localhost") {
		t.Fatalf("pool-mode proxybridge bound loopback address %q for policy %q", gotListen, localProxy)
	}

	polBound := readJSONMap(nsPolicyPath)
	if _, hasProxy := polBound["ProxySettings"]; !hasProxy {
		t.Fatalf("expected ProxySettings written on bind, got %+v", polBound)
	}

	// 3. Lease expiry: listener closes AND ns-*/ange-chrome.json has ProxySettings stripped!
	advance(35 * time.Second)
	waitUntil := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", desc)
	}

	waitUntil("lease expiry policy cleanup", func() bool {
		if srvHandler.activeNamespaceLocalProxy("open-box") != "" {
			return false
		}
		raw, err := os.ReadFile(nsPolicyPath)
		if err != nil {
			return false
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			return false
		}
		_, hasProxy := m["ProxySettings"]
		_, hasQuic := m["QuicAllowed"]
		_, hasWebRTC := m["WebRtcIPHandling"]
		return !hasProxy && !hasQuic && !hasWebRTC
	})

	// 4. Transient policy write failure during lease expiry self-heals on next OnSweep tick!
	_ = putProxy(30)
	if err := os.Remove(nsPolicyPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(nsPolicyPath, 0o700); err != nil {
		t.Fatal(err)
	}
	advance(35 * time.Second)
	waitUntil("listener expiry and failed policy write queued for retry", func() bool {
		srvHandler.pendingProxySyncMu.Lock()
		_, pending := srvHandler.pendingProxySyncNS["open-box"]
		srvHandler.pendingProxySyncMu.Unlock()
		return pending && srvHandler.activeNamespaceLocalProxy("open-box") == ""
	})
	// The sweep must observe either the blocked path or the stale file.
	// A successful sweep between Remove and WriteFile would finish the
	// retry before the test had restored its fixture.
	func() {
		srvHandler.policySyncMu.Lock()
		defer srvHandler.policySyncMu.Unlock()
		if err := os.Remove(nsPolicyPath); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(nsPolicyPath, []byte(orphanStale), 0o644); err != nil {
			t.Fatal(err)
		}
	}()
	waitUntil("sweep retry strips stale ProxySettings after transient failure", func() bool {
		srvHandler.pendingProxySyncMu.Lock()
		_, pending := srvHandler.pendingProxySyncNS["open-box"]
		srvHandler.pendingProxySyncMu.Unlock()
		if pending {
			return false
		}
		raw, err := os.ReadFile(nsPolicyPath)
		if err != nil {
			return false
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			return false
		}
		_, hasProxy := m["ProxySettings"]
		return !hasProxy
	})

	// 5. Concurrent sync vs unbind under -race never leaves stale ProxySettings once unbound!
	for i := 0; i < 8; i++ {
		_ = putProxy(60)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = srvHandler.syncNamespaceChromePolicy("open-box")
		}()
		go func() {
			defer wg.Done()
			if srvHandler.proxyBridge.Unbind("open-box") {
				_ = srvHandler.syncNamespaceChromePolicyAfterProxyChange("open-box", "race_test")
			}
		}()
		wg.Wait()
		polAfterRace := readJSONMap(nsPolicyPath)
		if _, hasProxy := polAfterRace["ProxySettings"]; hasProxy {
			t.Fatalf("iter %d: race left stale ProxySettings after unbind: %+v", i, polAfterRace)
		}
	}

	// 6. Auto-sleep (OnSleep hook) unbinds active namespace proxy and strips ProxySettings!
	_ = putProxy(180)
	wsID, err := store.DeriveWorkspaceIdentity("open-box", "openbox-diag")
	if err != nil {
		t.Fatalf("DeriveWorkspaceIdentity: %v", err)
	}
	inst, err := pool.GetOrCreate(wsID, store.UIModeImmersive)
	if err != nil {
		t.Fatalf("pool.GetOrCreate: %v", err)
	}
	if _, err := inst.Manager.SleepNow(context.Background()); err != nil {
		t.Fatalf("inst.Manager.SleepNow: %v", err)
	}
	// Make container running so SleepNow performs an actual transition to SLEEPING -> fires OnSleep hook.
	dockerMock.mu.Lock()
	dockerMock.containers[wsID.ContainerName] = &memContainer{
		spec:    dockerctl.CreateContainerSpec{Name: wsID.ContainerName},
		running: true,
	}
	dockerMock.mu.Unlock()
	if err := inst.Manager.SyncState(context.Background()); err != nil {
		t.Fatalf("SyncState: %v", err)
	}
	if _, err := inst.Manager.SleepNow(context.Background()); err != nil {
		t.Fatalf("SleepNow running->sleeping: %v", err)
	}
	if got := srvHandler.activeNamespaceLocalProxy("open-box"); got != "" {
		t.Fatalf("expected OnSleep hook to unbind proxy, still bound to %q", got)
	}
	if _, hasProxy := readJSONMap(nsPolicyPath)["ProxySettings"]; hasProxy {
		t.Fatalf("expected OnSleep hook to strip ProxySettings from %s", nsPolicyPath)
	}

	// 7. Server.Close() shuts down active bridge AND strips ProxySettings from ns-*/ange-chrome.json!
	_ = putProxy(180)
	if _, hasProxy := readJSONMap(nsPolicyPath)["ProxySettings"]; !hasProxy {
		t.Fatalf("expected ProxySettings present before Close()")
	}
	srvHandler.Close()
	polAfterClose := readJSONMap(nsPolicyPath)
	for _, k := range []string{"ProxySettings", "QuicAllowed", "WebRtcIPHandling"} {
		if _, exists := polAfterClose[k]; exists {
			t.Fatalf("Server.Close() left stale %s in %s: %+v", k, nsPolicyPath, polAfterClose)
		}
	}
}

func TestChangingPrivateURLPolicyRestrictsExistingBridge(t *testing.T) {
	for _, scope := range []string{"namespace", "global"} {
		t.Run(scope, func(t *testing.T) {
			s, _ := newWorkspaceAPITestServer(t, store.UIModeStandard)
			key, _, err := s.store.CreateAPIKey(store.CreateKeyInput{Name: "demo", Namespace: "demo"}, "")
			if err != nil {
				t.Fatal(err)
			}
			// Use only in-memory listeners and the existing bridge callbacks.
			_ = s.proxyBridge.Close()
			pn := newServerPipeNet()
			s.initProxyBridge(Dependencies{ProxyBridgeListenFn: pn.listen, ProxyBridgeDialFn: pn.dial})
			setPrivate := func(allow bool) {
				rec := httptest.NewRecorder()
				if scope == "namespace" {
					req := httptest.NewRequest(http.MethodPut, "/admin/api/keys/"+key.ID+"/policy", strings.NewReader(fmt.Sprintf(`{"allowPrivateUrls":%t}`, allow)))
					s.handleAdminKeyPolicy(rec, req, key.ID)
				} else {
					cfg := s.store.GetSettings()
					cfg.AllowPrivateURLs = allow
					body, _ := json.Marshal(cfg)
					s.handleAdminSettings(rec, httptest.NewRequest(http.MethodPut, "/admin/api/settings", bytes.NewReader(body)))
				}
				if rec.Code != 200 || s.effectivePolicy("demo").AllowPrivateURLs != allow {
					t.Fatalf("set policy failed: %d %s", rec.Code, rec.Body.String())
				}
			}
			setPrivate(true)
			upstream, _, err := cdp.ValidateWorkspaceUpstreamProxy("socks5://proxy.test:1080", nil)
			if err != nil {
				t.Fatal(err)
			}
			before, _, err := s.proxyBridge.Bind("demo", upstream, time.Minute, true)
			if err != nil {
				t.Fatal(err)
			}
			setPrivate(false)
			after, _, changed, err := s.proxyBridge.BindOrRenew("demo", upstream, time.Minute, false)
			if err != nil || changed || after != before {
				t.Errorf("active bridge still needed policy change: changed=%t err=%v", changed, err)
			}
		})
	}
}
