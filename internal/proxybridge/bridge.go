package proxybridge

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"ange-chrome/internal/cdp"
)

const (
	DefaultLeaseTTL      = 120 * time.Second
	MinLeaseTTL          = 30 * time.Second
	MaxLeaseTTL          = 3600 * time.Second
	DefaultDialTimeout   = 10 * time.Second
	DefaultVerifyTimeout = 5 * time.Second
	DefaultSweepInterval = 5 * time.Second
	copyBufferBytes      = 32 * 1024
)

var copyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, copyBufferBytes)
		return &b
	},
}

// Options configures a workspace SOCKS5 proxy bridge Manager.
type Options struct {
	GatewayHost           string
	ListenAddr            string
	SelfPorts             []int
	SelfHosts             []string
	AllowedClientPrefixes []netip.Prefix
	DialTimeout           time.Duration
	SweepInterval         time.Duration
	Now                   func() time.Time
	ListenFunc            func(network, address string) (net.Listener, error)
	DialContext           func(ctx context.Context, network, address string) (net.Conn, error)
	HasActiveWS           func(namespace string) bool
	OnExpire              func(namespace string)
	OnSweep               func()
	AllowedClientIPs      func(namespace string) []netip.Addr
}

type upstreamConfig struct {
	url          *url.URL
	allowPrivate bool
	gen          uint64
}

type namespaceBridge struct {
	namespace  string
	ln         net.Listener
	listenPort int
	localURL   string

	upstream atomic.Pointer[upstreamConfig]

	mu          sync.Mutex
	ttl         time.Duration
	expiresAt   time.Time
	gen         uint64
	closed      bool
	activeConns map[net.Conn]struct{}
}

// Manager maintains per-namespace local no-auth SOCKS5 listeners with atomic hot-swappable upstreams,
// immediate in-flight connection severing on switch/unbind, and TTL lease reclamation.
type Manager struct {
	gatewayHost      string
	listenAddr       string
	dialTimeout      time.Duration
	now              func() time.Time
	listenFn         func(network, address string) (net.Listener, error)
	dialFn           func(ctx context.Context, network, address string) (net.Conn, error)
	hasActiveWS      func(namespace string) bool
	onExpire         func(namespace string)
	onSweep          func()
	allowedClientIPs func(namespace string) []netip.Addr

	selfPorts       map[int]struct{}
	selfHosts       map[string]struct{}
	explicitAllowed bool

	netMu              sync.RWMutex
	selfIPs            map[netip.Addr]struct{}
	allowedClient      []netip.Prefix
	lastAllowedRefresh time.Time

	mu      sync.RWMutex
	bridges map[string]*namespaceBridge
	closed  bool

	stopCh    chan struct{}
	sweepDone chan struct{}
	stopOnce  sync.Once
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]")), ".")
	if h == "" {
		return false
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.Unmap().IsLoopback()
}

func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	return isLoopbackHost(host)
}

func snapshotLocalInterfaceNetInfo() (map[netip.Addr]struct{}, []netip.Prefix) {
	selfIPs := make(map[netip.Addr]struct{})
	var prefixes []netip.Prefix
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return selfIPs, prefixes
	}
	seenPrefix := make(map[netip.Prefix]struct{})
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil {
			continue
		}
		parsed, ok := netip.AddrFromSlice(ipNet.IP)
		if !ok {
			continue
		}
		unmapped := parsed.Unmap()
		selfIPs[unmapped] = struct{}{}
		ones, _ := ipNet.Mask.Size()
		if ipNet.IP.To4() != nil && len(ipNet.Mask) == 16 {
			ones -= 96
		}
		if ones >= 0 {
			if pref := netip.PrefixFrom(unmapped, ones); pref.IsValid() {
				masked := pref.Masked()
				if _, dup := seenPrefix[masked]; !dup {
					seenPrefix[masked] = struct{}{}
					prefixes = append(prefixes, masked)
				}
			}
		}
	}
	return selfIPs, prefixes
}

// NewManager creates and starts a WorkspaceProxyBridge Manager.
func NewManager(opts Options) *Manager {
	gwHost := strings.TrimSpace(opts.GatewayHost)
	if gwHost == "" {
		gwHost = "127.0.0.1"
	}
	listenAddr := strings.TrimSpace(opts.ListenAddr)
	if listenAddr == "" {
		listenAddr = ":0"
	}
	// Never pair a remote container GatewayHost (e.g. "ange-chrome-gateway") with a loopback-only
	// listen address; browser containers on the bridge network would always get ECONNREFUSED.
	if !isLoopbackHost(gwHost) && isLoopbackListenAddr(listenAddr) {
		listenAddr = ":0"
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = DefaultDialTimeout
	}
	sweepInterval := opts.SweepInterval
	if sweepInterval <= 0 {
		sweepInterval = DefaultSweepInterval
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	listenFn := opts.ListenFunc
	if listenFn == nil {
		listenFn = net.Listen
	}
	selfPorts := make(map[int]struct{}, len(opts.SelfPorts))
	for _, p := range opts.SelfPorts {
		if p >= 1 && p <= 65535 {
			selfPorts[p] = struct{}{}
		}
	}

	selfHosts := map[string]struct{}{
		"localhost": trueHashVal(),
	}
	selfHosts[strings.ToLower(gwHost)] = struct{}{}
	if hn, err := os.Hostname(); err == nil {
		if clean := strings.ToLower(strings.TrimSpace(hn)); clean != "" {
			selfHosts[clean] = struct{}{}
		}
	}
	for _, h := range opts.SelfHosts {
		if clean := strings.ToLower(strings.TrimSpace(h)); clean != "" {
			selfHosts[clean] = struct{}{}
		}
	}

	selfIPs, ifacePrefixes := snapshotLocalInterfaceNetInfo()
	var allowedClient []netip.Prefix
	explicitAllowed := false
	if len(opts.AllowedClientPrefixes) > 0 {
		seen := make(map[netip.Prefix]struct{}, len(opts.AllowedClientPrefixes))
		for _, p := range opts.AllowedClientPrefixes {
			if !p.IsValid() {
				continue
			}
			masked := netip.PrefixFrom(p.Addr().Unmap(), p.Bits()).Masked()
			if !masked.IsValid() {
				continue
			}
			if _, dup := seen[masked]; !dup {
				seen[masked] = struct{}{}
				allowedClient = append(allowedClient, masked)
			}
		}
		if len(allowedClient) > 0 {
			explicitAllowed = true
		}
	}
	if !explicitAllowed {
		allowedClient = ifacePrefixes
	}

	m := &Manager{
		gatewayHost:      gwHost,
		listenAddr:       listenAddr,
		dialTimeout:      dialTimeout,
		now:              nowFn,
		listenFn:         listenFn,
		dialFn:           opts.DialContext,
		hasActiveWS:      opts.HasActiveWS,
		onExpire:         opts.OnExpire,
		onSweep:          opts.OnSweep,
		allowedClientIPs: opts.AllowedClientIPs,
		selfPorts:        selfPorts,
		selfHosts:        selfHosts,
		explicitAllowed:  explicitAllowed,
		selfIPs:          selfIPs,
		allowedClient:    allowedClient,
		bridges:          make(map[string]*namespaceBridge),
		stopCh:           make(chan struct{}),
		sweepDone:        make(chan struct{}),
	}

	if m.dialFn == nil {
		d := &net.Dialer{
			Timeout: dialTimeout,
			Control: func(_, address string, _ syscall.RawConn) error {
				h, portStr, err := net.SplitHostPort(address)
				if err != nil {
					return err
				}
				ip, err := netip.ParseAddr(strings.Trim(strings.TrimSpace(h), "[]"))
				if err != nil {
					return err
				}
				ip = ip.Unmap()
				if ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
					netip.MustParsePrefix("0.0.0.0/8").Contains(ip) ||
					ip == netip.MustParseAddr("100.100.100.200") || ip == netip.MustParseAddr("fd00:ec2::254") {
					return errors.New("resolved upstream proxy IP is blocked (metadata/link-local)")
				}
				if p, pErr := strconv.Atoi(portStr); pErr == nil {
					if m.isSelfOrBridgePort(p) {
						if ip.IsLoopback() || m.isSelfIP(ip) {
							return errors.New("resolved upstream proxy targets gateway self or bridge port")
						}
					}
				}
				return nil
			},
		}
		m.dialFn = d.DialContext
	}

	go m.sweepLoop(sweepInterval)
	return m
}

// ListenAddr returns the configured TCP listen address template used when opening bridge listeners.
func (m *Manager) ListenAddr() string {
	if m == nil {
		return ""
	}
	return m.listenAddr
}

func (m *Manager) isSelfIP(ip netip.Addr) bool {
	m.netMu.RLock()
	_, ok := m.selfIPs[ip.Unmap()]
	m.netMu.RUnlock()
	return ok
}

func trueHashVal() struct{} { return struct{}{} }

// NormalizeLeaseTTL normalizes ttl into [30s, 3600s], defaulting 0/negative to 120s.
func NormalizeLeaseTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return DefaultLeaseTTL
	}
	if ttl < MinLeaseTTL {
		return MinLeaseTTL
	}
	if ttl > MaxLeaseTTL {
		return MaxLeaseTTL
	}
	return ttl
}

func normalizeNamespaceKey(namespace string) string {
	ns := strings.ToLower(strings.TrimSpace(namespace))
	if ns == "" {
		return "standalone"
	}
	return ns
}

// Close stops the background lease sweeper, tears down all active namespace bridges,
// and returns the list of namespaces whose listeners were closed.
func (m *Manager) Close() []string {
	m.stopOnce.Do(func() {
		close(m.stopCh)
	})

	m.mu.Lock()
	m.closed = true
	list := make([]*namespaceBridge, 0, len(m.bridges))
	closedNS := make([]string, 0, len(m.bridges))
	for ns, br := range m.bridges {
		list = append(list, br)
		closedNS = append(closedNS, ns)
		delete(m.bridges, ns)
	}
	m.mu.Unlock()

	for _, br := range list {
		br.shutdown()
	}
	<-m.sweepDone
	return closedNS
}

// Bind creates or atomically updates the local SOCKS5 proxy bridge for namespace.
// When the upstream URL and allowPrivate flag are unchanged, it renews the TTL in place without
// dropping active TCP/WebSocket connections.
func (m *Manager) Bind(namespace string, upstream *url.URL, ttl time.Duration, allowPrivate bool) (localProxyURL string, expiresInSec int, err error) {
	localProxyURL, expiresInSec, _, err = m.BindOrRenew(namespace, upstream, ttl, allowPrivate)
	return localProxyURL, expiresInSec, err
}

// BindOrRenew behaves like Bind and additionally reports changed=true only when a new bridge was created
// or the upstream target/policy actually changed (false on idempotent TTL lease renewals).
func (m *Manager) BindOrRenew(namespace string, upstream *url.URL, ttl time.Duration, allowPrivate bool) (localProxyURL string, expiresInSec int, changed bool, err error) {
	if upstream == nil || upstream.Host == "" {
		return "", 0, false, errors.New("upstream proxy URL must not be nil")
	}
	scheme := strings.ToLower(upstream.Scheme)
	if scheme != "socks5" && scheme != "http" {
		return "", 0, false, fmt.Errorf("unsupported upstream proxy scheme %q", upstream.Scheme)
	}

	ns := normalizeNamespaceKey(namespace)
	cleanTTL := NormalizeLeaseTTL(ttl)
	expSec := int(cleanTTL / time.Second)
	now := m.now()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return "", 0, false, errors.New("proxy bridge manager is closed")
	}

	if existing, ok := m.bridges[ns]; ok {
		swapped, didChange, staleConns := existing.hotSwapOrRenewLocked(cloneURL(upstream), cleanTTL, now.Add(cleanTTL), allowPrivate)
		if swapped {
			m.mu.Unlock()
			for _, c := range staleConns {
				_ = c.Close()
			}
			return existing.localURL, expSec, didChange, nil
		}
		delete(m.bridges, ns)
	}

	ln, err := m.listenFn("tcp", m.listenAddr)
	if err != nil && errors.Is(err, syscall.EADDRNOTAVAIL) && m.listenAddr != ":0" && !isLoopbackHost(m.gatewayHost) {
		ln, err = m.listenFn("tcp", ":0")
	}
	if err != nil {
		m.mu.Unlock()
		return "", 0, false, fmt.Errorf("listen local workspace proxy bridge: %w", err)
	}
	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		m.mu.Unlock()
		return "", 0, false, fmt.Errorf("parse local proxy bridge port: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 {
		_ = ln.Close()
		m.mu.Unlock()
		return "", 0, false, fmt.Errorf("invalid local proxy bridge port %q", portStr)
	}

	localURL := "socks5" + "://" + net.JoinHostPort(m.gatewayHost, strconv.Itoa(port))
	br := &namespaceBridge{
		namespace:   ns,
		ln:          ln,
		listenPort:  port,
		localURL:    localURL,
		ttl:         cleanTTL,
		expiresAt:   now.Add(cleanTTL),
		gen:         1,
		activeConns: make(map[net.Conn]struct{}),
	}
	br.upstream.Store(&upstreamConfig{
		url:          cloneURL(upstream),
		allowPrivate: allowPrivate,
		gen:          1,
	})
	m.bridges[ns] = br
	m.mu.Unlock()

	go m.acceptLoop(br)
	return localURL, expSec, true, nil
}

// Unbind tears down the proxy bridge for namespace (if any) and severs all active connections immediately.
// It returns true if an active binding existed and was removed.
func (m *Manager) Unbind(namespace string) bool {
	ns := normalizeNamespaceKey(namespace)
	m.mu.Lock()
	br, ok := m.bridges[ns]
	if ok {
		delete(m.bridges, ns)
	}
	m.mu.Unlock()
	if !ok {
		return false
	}
	br.shutdown()
	return true
}

// Touch renews the TTL lease for namespace if an active bridge exists.
func (m *Manager) Touch(namespace string) bool {
	ns := normalizeNamespaceKey(namespace)
	m.mu.RLock()
	br, ok := m.bridges[ns]
	m.mu.RUnlock()
	if !ok {
		return false
	}
	now := m.now()
	br.mu.Lock()
	if !br.closed {
		br.expiresAt = now.Add(br.ttl)
	}
	br.mu.Unlock()
	return true
}

// ActiveLocalProxy returns the local no-auth SOCKS5 URL ("socks5://<gatewayHost>:<port>") bound for namespace, or "" if unbound.
func (m *Manager) ActiveLocalProxy(namespace string) string {
	ns := normalizeNamespaceKey(namespace)
	m.mu.RLock()
	br, ok := m.bridges[ns]
	m.mu.RUnlock()
	if !ok {
		return ""
	}
	return br.localURL
}

// ActiveLocalProxies returns a snapshot map of all currently active namespace -> local SOCKS5 URL bindings.
func (m *Manager) ActiveLocalProxies() map[string]string {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]string, len(m.bridges))
	for ns, br := range m.bridges {
		if br != nil && br.localURL != "" {
			out[ns] = br.localURL
		}
	}
	return out
}

// VerifyUpstream verifies TCP reachability and protocol/authentication handshake against upstream
// without binding or mutating any workspace state.
func (m *Manager) VerifyUpstream(ctx context.Context, upstream *url.URL) error {
	if upstream == nil || upstream.Host == "" {
		return errors.New("upstream proxy URL must not be empty")
	}
	scheme := strings.ToLower(upstream.Scheme)
	if scheme != "socks5" && scheme != "http" {
		return fmt.Errorf("unsupported upstream proxy scheme %q", upstream.Scheme)
	}

	verifyCtx, cancel := context.WithTimeout(ctx, DefaultVerifyTimeout)
	defer cancel()

	conn, err := m.dialFn(verifyCtx, "tcp", upstream.Host)
	if err != nil {
		return fmt.Errorf("connect upstream proxy %s: %w", upstream.Host, err)
	}
	defer conn.Close()

	if dl, ok := verifyCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(DefaultVerifyTimeout))
	}

	switch scheme {
	case "socks5":
		return negotiateUpstreamSOCKS5Auth(conn, upstream.User)
	case "http":
		var hdr strings.Builder
		hdr.WriteString("OPTIONS * HTTP/1.1\r\nHost: ")
		hdr.WriteString(upstream.Host)
		hdr.WriteString("\r\n")
		if authLine := buildBasicProxyAuthHeader(upstream.User); authLine != "" {
			hdr.WriteString(authLine)
		}
		hdr.WriteString("Connection: close\r\n\r\n")
		if _, err := io.WriteString(conn, hdr.String()); err != nil {
			return fmt.Errorf("write HTTP proxy probe: %w", err)
		}
		br := bufio.NewReader(io.LimitReader(conn, 16*1024))
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodOptions})
		if err != nil {
			return errors.New("invalid or incomplete HTTP proxy response")
		}
		// Only the response headers are needed. Do not wait for a probe body.
		_ = conn.Close()
		_ = resp.Body.Close()
		if resp.ProtoMajor != 1 || resp.StatusCode < 200 || resp.StatusCode > 599 {
			return errors.New("invalid HTTP/1.x proxy response")
		}
		if resp.StatusCode == http.StatusProxyAuthRequired || resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("upstream HTTP proxy rejected credentials (%d %s)", resp.StatusCode, http.StatusText(resp.StatusCode))
		}
		return nil
	default:
		return fmt.Errorf("unsupported scheme %q", scheme)
	}
}

func (m *Manager) sweepLoop(interval time.Duration) {
	defer close(m.sweepDone)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.sweepExpired()
			if m.onSweep != nil {
				m.onSweep()
			}
		}
	}
}

func (m *Manager) sweepExpired() {
	now := m.now()

	m.mu.RLock()
	candidates := make([]*namespaceBridge, 0, len(m.bridges))
	for _, br := range m.bridges {
		candidates = append(candidates, br)
	}
	m.mu.RUnlock()

	var expiredNamespaces []string
	for _, br := range candidates {
		if m.hasActiveWS != nil && m.hasActiveWS(br.namespace) {
			br.mu.Lock()
			if !br.closed && !now.Before(br.expiresAt) {
				br.expiresAt = now.Add(br.ttl)
			}
			br.mu.Unlock()
			continue
		}

		br.mu.Lock()
		isExpired := !br.closed && !now.Before(br.expiresAt)
		br.mu.Unlock()
		if !isExpired {
			continue
		}

		m.mu.Lock()
		cur, stillThere := m.bridges[br.namespace]
		if stillThere && cur == br {
			br.mu.Lock()
			if !br.closed && !now.Before(br.expiresAt) {
				delete(m.bridges, br.namespace)
				expiredNamespaces = append(expiredNamespaces, br.namespace)
			} else {
				cur = nil
			}
			br.mu.Unlock()
		} else {
			cur = nil
		}
		m.mu.Unlock()

		if cur != nil {
			cur.shutdown()
		}
	}

	if m.onExpire != nil {
		for _, ns := range expiredNamespaces {
			m.onExpire(ns)
		}
	}
}

func (b *namespaceBridge) hotSwapOrRenewLocked(nextURL *url.URL, ttl time.Duration, expiresAt time.Time, allowPrivate bool) (ok bool, changed bool, staleConns []net.Conn) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false, false, nil
	}
	cur := b.upstream.Load()
	if cur != nil && cur.url != nil && cur.url.String() == nextURL.String() && cur.allowPrivate == allowPrivate {
		// Idempotent heartbeat lease renewal: refresh TTL without interrupting active TCP/WS streams.
		b.ttl = ttl
		b.expiresAt = expiresAt
		return true, false, nil
	}
	b.ttl = ttl
	b.expiresAt = expiresAt
	return true, true, b.replaceUpstreamLocked(nextURL, allowPrivate)
}

// DisallowPrivate tightens an existing binding without renewing it. A later
// policy relaxation must not enable private access without an explicit bind.
func (m *Manager) DisallowPrivate(namespace string) {
	m.mu.RLock()
	br := m.bridges[normalizeNamespaceKey(namespace)]
	if br == nil {
		m.mu.RUnlock()
		return
	}
	br.mu.Lock()
	var stale []net.Conn
	if cfg := br.upstream.Load(); !br.closed && cfg != nil && cfg.allowPrivate {
		stale = br.replaceUpstreamLocked(cfg.url, false)
	}
	br.mu.Unlock()
	m.mu.RUnlock()
	for _, c := range stale {
		_ = c.Close()
	}
}

func (b *namespaceBridge) replaceUpstreamLocked(nextURL *url.URL, allowPrivate bool) []net.Conn {
	b.gen++
	b.upstream.Store(&upstreamConfig{
		url:          nextURL,
		allowPrivate: allowPrivate,
		gen:          b.gen,
	})
	conns := make([]net.Conn, 0, len(b.activeConns))
	for c := range b.activeConns {
		conns = append(conns, c)
	}
	b.activeConns = make(map[net.Conn]struct{})
	return conns
}

func (b *namespaceBridge) shutdown() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	b.gen++
	conns := make([]net.Conn, 0, len(b.activeConns))
	for c := range b.activeConns {
		conns = append(conns, c)
	}
	b.activeConns = nil
	ln := b.ln
	b.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	for _, c := range conns {
		_ = c.Close()
	}
}

func (b *namespaceBridge) trackConn(c net.Conn, expectedGen uint64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.gen != expectedGen || b.activeConns == nil {
		return false
	}
	b.activeConns[c] = struct{}{}
	return true
}

func (b *namespaceBridge) untrackConn(c net.Conn) {
	b.mu.Lock()
	if b.activeConns != nil {
		delete(b.activeConns, c)
	}
	b.mu.Unlock()
}

func (m *Manager) acceptLoop(br *namespaceBridge) {
	for {
		c, err := br.ln.Accept()
		if err != nil {
			return
		}
		go m.handleClientConn(br, c)
	}
}

func (m *Manager) isSelfOrBridgePort(port int) bool {
	if _, ok := m.selfPorts[port]; ok {
		return true
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, br := range m.bridges {
		if br != nil && br.listenPort == port {
			return true
		}
	}
	return false
}

// FirstActiveLocalProxy returns any currently active namespace's local proxy URL (used in legacy single-container mode).
func (m *Manager) FirstActiveLocalProxy() string {
	if m == nil {
		return ""
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, br := range m.bridges {
		if br != nil && br.upstream.Load() != nil && br.localURL != "" {
			return br.localURL
		}
	}
	return ""
}

func (m *Manager) isAllowedClientConn(namespace string, c net.Conn) bool {
	if c == nil || c.RemoteAddr() == nil {
		return true
	}
	tcpAddr, ok := c.RemoteAddr().(*net.TCPAddr)
	if !ok || tcpAddr == nil || tcpAddr.IP == nil {
		return true
	}
	ip, ok := netip.AddrFromSlice(tcpAddr.IP)
	if !ok {
		return false
	}
	ip = ip.Unmap()
	if ip.IsLoopback() {
		return true
	}
	if m.allowedClientIPs != nil {
		if nsIPs := m.allowedClientIPs(namespace); len(nsIPs) > 0 {
			for _, allowed := range nsIPs {
				if allowed.Unmap() == ip {
					return true
				}
			}
			return false
		}
	}
	m.netMu.RLock()
	for _, pref := range m.allowedClient {
		if pref.Contains(ip) {
			m.netMu.RUnlock()
			return true
		}
	}
	needRefresh := !m.explicitAllowed && (len(m.allowedClient) == 0 || m.now().Sub(m.lastAllowedRefresh) >= 30*time.Second)
	m.netMu.RUnlock()

	if needRefresh {
		selfIPs, ifacePrefixes := snapshotLocalInterfaceNetInfo()
		m.netMu.Lock()
		m.selfIPs = selfIPs
		if !m.explicitAllowed {
			m.allowedClient = ifacePrefixes
		}
		m.lastAllowedRefresh = m.now()
		allowed := m.allowedClient
		m.netMu.Unlock()
		for _, pref := range allowed {
			if pref.Contains(ip) {
				return true
			}
		}
	}
	return false
}

func (m *Manager) handleClientConn(br *namespaceBridge, clientConn net.Conn) {
	defer clientConn.Close()

	if !m.isAllowedClientConn(br.namespace, clientConn) {
		return
	}

	cfg := br.upstream.Load()
	if cfg == nil || cfg.url == nil {
		return
	}
	if !br.trackConn(clientConn, cfg.gen) {
		return
	}
	defer br.untrackConn(clientConn)

	_ = clientConn.SetDeadline(time.Now().Add(m.dialTimeout))

	// 1. Local inbound SOCKS5 greeting (no-auth 0x00).
	var greetHdr [2]byte
	if _, err := io.ReadFull(clientConn, greetHdr[:]); err != nil {
		return
	}
	if greetHdr[0] != 0x05 || greetHdr[1] == 0 {
		return
	}
	methods := make([]byte, int(greetHdr[1]))
	if _, err := io.ReadFull(clientConn, methods); err != nil {
		return
	}
	hasNoAuth := false
	for _, meth := range methods {
		if meth == 0x00 {
			hasNoAuth = true
			break
		}
	}
	if !hasNoAuth {
		_, _ = clientConn.Write([]byte{0x05, 0xFF})
		return
	}
	if _, err := clientConn.Write([]byte{0x05, 0x00}); err != nil {
		return
	}

	// 2. Local inbound SOCKS5 request header (CMD=0x01 CONNECT).
	var reqHdr [4]byte
	if _, err := io.ReadFull(clientConn, reqHdr[:]); err != nil {
		return
	}
	if reqHdr[0] != 0x05 {
		return
	}
	if reqHdr[1] != 0x01 {
		writeSOCKS5Reply(clientConn, 0x07) // Command not supported
		return
	}

	var (
		atyp       = reqHdr[3]
		targetHost string
		rawAddr    []byte
	)
	switch atyp {
	case 0x01:
		rawAddr = make([]byte, 4)
		if _, err := io.ReadFull(clientConn, rawAddr); err != nil {
			return
		}
		var b4 [4]byte
		copy(b4[:], rawAddr)
		targetHost = netip.AddrFrom4(b4).String()
	case 0x03:
		var dlen [1]byte
		if _, err := io.ReadFull(clientConn, dlen[:]); err != nil {
			return
		}
		if dlen[0] == 0 {
			writeSOCKS5Reply(clientConn, 0x02)
			return
		}
		rawAddr = make([]byte, int(dlen[0]))
		if _, err := io.ReadFull(clientConn, rawAddr); err != nil {
			return
		}
		targetHost = string(rawAddr)
	case 0x04:
		rawAddr = make([]byte, 16)
		if _, err := io.ReadFull(clientConn, rawAddr); err != nil {
			return
		}
		var b16 [16]byte
		copy(b16[:], rawAddr)
		targetHost = netip.AddrFrom16(b16).String()
	default:
		writeSOCKS5Reply(clientConn, 0x08) // Address type not supported
		return
	}

	var portBuf [2]byte
	if _, err := io.ReadFull(clientConn, portBuf[:]); err != nil {
		return
	}
	targetPort := int(binary.BigEndian.Uint16(portBuf[:]))

	// Reload latest atomic upstream config right before target validation & upstream dial.
	cfg = br.upstream.Load()
	if cfg == nil || cfg.url == nil {
		writeSOCKS5Reply(clientConn, 0x01)
		return
	}

	// 3. Anti-loop & SSRF target guard (zero local DNS resolution).
	if err := m.validateTarget(targetHost, targetPort, cfg.allowPrivate); err != nil {
		writeSOCKS5Reply(clientConn, 0x02) // Connection not allowed by ruleset
		return
	}

	// 4. Dial upstream proxy and perform upstream protocol handshake.
	dialCtx, cancel := context.WithTimeout(context.Background(), m.dialTimeout)
	upConn, earlyBytes, repCode, err := m.dialAndConnectUpstream(dialCtx, cfg.url, atyp, targetHost, rawAddr, uint16(targetPort))
	cancel()
	if err != nil {
		if repCode == 0 {
			repCode = 0x04 // Host unreachable / upstream failure
		}
		writeSOCKS5Reply(clientConn, repCode)
		return
	}
	defer upConn.Close()

	if !br.trackConn(upConn, cfg.gen) {
		writeSOCKS5Reply(clientConn, 0x01)
		return
	}
	defer br.untrackConn(upConn)

	// 5. Clear handshake deadlines and send SOCKS5 success to Chrome.
	_ = clientConn.SetDeadline(time.Time{})
	_ = upConn.SetDeadline(time.Time{})
	if _, err := clientConn.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	if len(earlyBytes) > 0 {
		if _, err := clientConn.Write(earlyBytes); err != nil {
			return
		}
	}

	// 6. Zero-allocation 32 KiB pooled bidirectional relay.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		relayHalfClose(upConn, clientConn)
	}()
	go func() {
		defer wg.Done()
		relayHalfClose(clientConn, upConn)
	}()
	wg.Wait()
}

func (m *Manager) validateTarget(targetHost string, targetPort int, allowPrivate bool) error {
	if err := cdp.ValidateProxyConnectTarget(targetHost, targetPort, allowPrivate); err != nil {
		return err
	}
	if m.isGatewaySelfEndpoint(targetHost, targetPort) {
		return fmt.Errorf("loopback to gateway own port %d is permanently blocked", targetPort)
	}
	return nil
}

func (m *Manager) isGatewaySelfEndpoint(rawHost string, port int) bool {
	_, isSelfPort := m.selfPorts[port]
	isActiveBridgePort := false
	if !isSelfPort {
		m.mu.RLock()
		for _, br := range m.bridges {
			if br.listenPort == port {
				isActiveBridgePort = true
				break
			}
		}
		m.mu.RUnlock()
	}
	if !isSelfPort && !isActiveBridgePort {
		return false
	}

	hostLower := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(rawHost)), ".")
	if ip, err := netip.ParseAddr(hostLower); err == nil {
		unmapped := ip.Unmap()
		if unmapped.IsLoopback() || unmapped.IsUnspecified() {
			return true
		}
		return m.isSelfIP(unmapped)
	}
	if _, ok := m.selfHosts[hostLower]; ok {
		return true
	}
	return strings.HasSuffix(hostLower, ".localhost")
}

func (m *Manager) dialAndConnectUpstream(
	ctx context.Context,
	upstream *url.URL,
	atyp byte,
	targetHost string,
	rawAddr []byte,
	targetPort uint16,
) (net.Conn, []byte, byte, error) {
	upConn, err := m.dialFn(ctx, "tcp", upstream.Host)
	if err != nil {
		return nil, nil, 0x04, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = upConn.SetDeadline(dl)
	} else {
		_ = upConn.SetDeadline(time.Now().Add(m.dialTimeout))
	}

	switch strings.ToLower(upstream.Scheme) {
	case "socks5":
		if err := negotiateUpstreamSOCKS5Auth(upConn, upstream.User); err != nil {
			_ = upConn.Close()
			return nil, nil, 0x01, err
		}
		req := make([]byte, 0, 7+len(rawAddr))
		req = append(req, 0x05, 0x01, 0x00, atyp)
		if atyp == 0x03 {
			req = append(req, byte(len(rawAddr)))
		}
		req = append(req, rawAddr...)
		var pBuf [2]byte
		binary.BigEndian.PutUint16(pBuf[:], targetPort)
		req = append(req, pBuf[:]...)

		if _, err := upConn.Write(req); err != nil {
			_ = upConn.Close()
			return nil, nil, 0x01, err
		}

		var repHdr [4]byte
		if _, err := io.ReadFull(upConn, repHdr[:]); err != nil {
			_ = upConn.Close()
			return nil, nil, 0x01, err
		}
		if repHdr[0] != 0x05 {
			_ = upConn.Close()
			return nil, nil, 0x01, errors.New("invalid upstream SOCKS5 reply version")
		}
		if err := discardSOCKS5BoundAddr(upConn, repHdr[3]); err != nil {
			_ = upConn.Close()
			return nil, nil, 0x01, err
		}
		if repHdr[1] != 0x00 {
			_ = upConn.Close()
			return nil, nil, repHdr[1], fmt.Errorf("upstream SOCKS5 CONNECT failed with rep=0x%02x", repHdr[1])
		}
		return upConn, nil, 0x00, nil

	case "http":
		authority := net.JoinHostPort(targetHost, strconv.Itoa(int(targetPort)))
		var hdr strings.Builder
		hdr.WriteString("CONNECT ")
		hdr.WriteString(authority)
		hdr.WriteString(" HTTP/1.1\r\nHost: ")
		hdr.WriteString(authority)
		hdr.WriteString("\r\n")
		if authLine := buildBasicProxyAuthHeader(upstream.User); authLine != "" {
			hdr.WriteString(authLine)
		}
		hdr.WriteString("\r\n")

		if _, err := io.WriteString(upConn, hdr.String()); err != nil {
			_ = upConn.Close()
			return nil, nil, 0x01, err
		}

		br := bufio.NewReader(upConn)
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil {
			_ = upConn.Close()
			return nil, nil, 0x01, err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			_ = upConn.Close()
			return nil, nil, 0x01, fmt.Errorf("upstream HTTP CONNECT returned status %d", resp.StatusCode)
		}
		var early []byte
		if n := br.Buffered(); n > 0 {
			early = make([]byte, n)
			_, _ = io.ReadFull(br, early)
		}
		return upConn, early, 0x00, nil

	default:
		_ = upConn.Close()
		return nil, nil, 0x01, fmt.Errorf("unsupported upstream scheme %q", upstream.Scheme)
	}
}

func negotiateUpstreamSOCKS5Auth(conn net.Conn, user *url.Userinfo) error {
	hasCreds := user != nil && user.Username() != ""
	var greet []byte
	if hasCreds {
		greet = []byte{0x05, 0x02, 0x00, 0x02}
	} else {
		greet = []byte{0x05, 0x01, 0x00}
	}
	if _, err := conn.Write(greet); err != nil {
		return fmt.Errorf("write SOCKS5 greeting: %w", err)
	}
	var resp [2]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		return fmt.Errorf("read SOCKS5 greeting response: %w", err)
	}
	if resp[0] != 0x05 {
		return fmt.Errorf("unexpected SOCKS5 version 0x%02x", resp[0])
	}
	switch resp[1] {
	case 0x00:
		return nil
	case 0x02:
		if !hasCreds {
			return errors.New("upstream SOCKS5 requires username/password authentication")
		}
		uname := user.Username()
		passwd, _ := user.Password()
		if len(uname) > 255 || len(passwd) > 255 {
			return errors.New("SOCKS5 credentials exceed 255 bytes")
		}
		pkt := make([]byte, 0, 3+len(uname)+len(passwd))
		pkt = append(pkt, 0x01, byte(len(uname)))
		pkt = append(pkt, []byte(uname)...)
		pkt = append(pkt, byte(len(passwd)))
		pkt = append(pkt, []byte(passwd)...)
		if _, err := conn.Write(pkt); err != nil {
			return fmt.Errorf("write SOCKS5 RFC 1929 auth: %w", err)
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil {
			return fmt.Errorf("read SOCKS5 RFC 1929 auth response: %w", err)
		}
		if authResp[0] != 0x01 || authResp[1] != 0x00 {
			return errors.New("upstream SOCKS5 rejected username/password credentials")
		}
		return nil
	case 0xFF:
		return errors.New("upstream SOCKS5 rejected offered authentication methods")
	default:
		return fmt.Errorf("unsupported upstream SOCKS5 auth method 0x%02x", resp[1])
	}
}

func discardSOCKS5BoundAddr(conn net.Conn, atyp byte) error {
	switch atyp {
	case 0x01:
		_, err := io.CopyN(io.Discard, conn, 4+2)
		return err
	case 0x03:
		var l [1]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			return err
		}
		_, err := io.CopyN(io.Discard, conn, int64(l[0])+2)
		return err
	case 0x04:
		_, err := io.CopyN(io.Discard, conn, 16+2)
		return err
	default:
		return fmt.Errorf("unsupported upstream SOCKS5 bound atyp 0x%02x", atyp)
	}
}

func buildBasicProxyAuthHeader(user *url.Userinfo) string {
	if user == nil || user.Username() == "" {
		return ""
	}
	pw, _ := user.Password()
	token := base64.StdEncoding.EncodeToString([]byte(user.Username() + ":" + pw))
	return "Proxy-Authorization: Basic " + token + "\r\n"
}

func writeSOCKS5Reply(conn net.Conn, rep byte) {
	_, _ = conn.Write([]byte{0x05, rep, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
}

func relayHalfClose(dst, src net.Conn) {
	bufPtr := copyBufPool.Get().(*[]byte)
	_, _ = io.CopyBuffer(dst, src, *bufPtr)
	copyBufPool.Put(bufPtr)
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	} else {
		_ = dst.Close()
	}
}

func cloneURL(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}
	cp := *u
	if u.User != nil {
		if pw, hasPW := u.User.Password(); hasPW {
			cp.User = url.UserPassword(u.User.Username(), pw)
		} else {
			cp.User = url.User(u.User.Username())
		}
	}
	return &cp
}
