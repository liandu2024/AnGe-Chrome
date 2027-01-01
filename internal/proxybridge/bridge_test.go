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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ange-chrome/internal/testpipe"
)

type pipeNetwork struct {
	mu        sync.RWMutex
	listeners map[string]*testpipe.Listener
	nextPort  atomic.Int32
}

func newPipeNetwork() *pipeNetwork {
	pn := &pipeNetwork{
		listeners: make(map[string]*testpipe.Listener),
	}
	pn.nextPort.Store(31000)
	return pn
}

func (pn *pipeNetwork) listen(_, address string) (net.Listener, error) {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, _ := strconv.Atoi(portStr)
	if port == 0 {
		port = int(pn.nextPort.Add(1))
	}
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	ln := testpipe.Listen()
	wrapped := &addrOverrideListener{
		Listener: ln,
		addr:     customAddr(net.JoinHostPort(host, strconv.Itoa(port))),
		onClose: func(p int) {
			pn.mu.Lock()
			delete(pn.listeners, strconv.Itoa(p))
			pn.mu.Unlock()
		},
		port: port,
	}
	pn.mu.Lock()
	pn.listeners[strconv.Itoa(port)] = ln
	pn.mu.Unlock()
	return wrapped, nil
}

func (pn *pipeNetwork) dialContext(ctx context.Context, _, address string) (net.Conn, error) {
	_, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	pn.mu.RLock()
	ln, ok := pn.listeners[portStr]
	pn.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("connection refused to %s", address)
	}
	return ln.DialContext(ctx, "tcp", address)
}

type customAddr string

func (a customAddr) Network() string { return "tcp" }
func (a customAddr) String() string  { return string(a) }

type addrOverrideListener struct {
	*testpipe.Listener
	addr    net.Addr
	port    int
	onClose func(int)
	once    sync.Once
}

func (l *addrOverrideListener) Addr() net.Addr { return l.addr }

func (l *addrOverrideListener) Close() error {
	l.once.Do(func() {
		if l.onClose != nil {
			l.onClose(l.port)
		}
	})
	return l.Listener.Close()
}

type mockUpstreamRecord struct {
	atyp byte
	host string
	port uint16
}

type mockSOCKS5Upstream struct {
	addr     string
	wantUser string
	wantPass string
	tag      string
	ln       net.Listener

	mu      sync.Mutex
	records []mockUpstreamRecord
}

func startMockSOCKS5Upstream(t *testing.T, pn *pipeNetwork, wantUser, wantPass, tag string, holdOpen bool) *mockSOCKS5Upstream {
	t.Helper()
	ln, err := pn.listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock socks5: %v", err)
	}
	m := &mockSOCKS5Upstream{
		addr:     ln.Addr().String(),
		wantUser: wantUser,
		wantPass: wantPass,
		tag:      tag,
		ln:       ln,
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go m.handle(c, holdOpen)
		}
	}()
	return m
}

func (m *mockSOCKS5Upstream) lastRecord() (mockUpstreamRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.records) == 0 {
		return mockUpstreamRecord{}, false
	}
	return m.records[len(m.records)-1], true
}

func (m *mockSOCKS5Upstream) handle(c net.Conn, holdOpen bool) {
	defer c.Close()
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c, hdr); err != nil || hdr[0] != 0x05 {
		return
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	if m.wantUser != "" {
		hasUserPass := false
		for _, meth := range methods {
			if meth == 0x02 {
				hasUserPass = true
				break
			}
		}
		if !hasUserPass {
			_, _ = c.Write([]byte{0x05, 0xFF})
			return
		}
		_, _ = c.Write([]byte{0x05, 0x02})
		authHdr := make([]byte, 2)
		if _, err := io.ReadFull(c, authHdr); err != nil || authHdr[0] != 0x01 {
			return
		}
		uBytes := make([]byte, int(authHdr[1]))
		if _, err := io.ReadFull(c, uBytes); err != nil {
			return
		}
		var pLen [1]byte
		if _, err := io.ReadFull(c, pLen[:]); err != nil {
			return
		}
		pBytes := make([]byte, int(pLen[0]))
		if _, err := io.ReadFull(c, pBytes); err != nil {
			return
		}
		if string(uBytes) != m.wantUser || string(pBytes) != m.wantPass {
			_, _ = c.Write([]byte{0x01, 0x01})
			return
		}
		_, _ = c.Write([]byte{0x01, 0x00})
	} else {
		_, _ = c.Write([]byte{0x05, 0x00})
	}

	reqHdr := make([]byte, 4)
	if _, err := io.ReadFull(c, reqHdr); err != nil {
		return
	}
	if reqHdr[0] != 0x05 || reqHdr[1] != 0x01 {
		_, _ = c.Write([]byte{0x05, 0x07, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	var host string
	switch reqHdr[3] {
	case 0x01:
		ip := make([]byte, 4)
		if _, err := io.ReadFull(c, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	case 0x03:
		var dlen [1]byte
		if _, err := io.ReadFull(c, dlen[:]); err != nil {
			return
		}
		dom := make([]byte, int(dlen[0]))
		if _, err := io.ReadFull(c, dom); err != nil {
			return
		}
		host = string(dom)
	case 0x04:
		ip := make([]byte, 16)
		if _, err := io.ReadFull(c, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	default:
		return
	}
	var portBuf [2]byte
	if _, err := io.ReadFull(c, portBuf[:]); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(portBuf[:])

	m.mu.Lock()
	m.records = append(m.records, mockUpstreamRecord{atyp: reqHdr[3], host: host, port: port})
	m.mu.Unlock()

	_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0})

	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil {
		return
	}
	_, _ = fmt.Fprintf(c, "%s:%s:%d:%s", m.tag, host, port, string(buf))
	if holdOpen {
		var sink [16]byte
		for {
			if _, err := c.Read(sink[:]); err != nil {
				return
			}
		}
	}
}

func startMockHTTPUpstream(t *testing.T, pn *pipeNetwork, wantUser, wantPass, tag string) (string, *atomic.Value) {
	t.Helper()
	ln, err := pn.listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock http proxy: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var lastHost atomic.Value
	wantAuth := ""
	if wantUser != "" {
		wantAuth = "Basic " + base64.StdEncoding.EncodeToString([]byte(wantUser+":"+wantPass))
	}

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				if wantAuth != "" && req.Header.Get("Proxy-Authorization") != wantAuth {
					_, _ = io.WriteString(conn, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
					return
				}
				if req.Method != http.MethodConnect {
					_, _ = io.WriteString(conn, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\n\r\n")
					return
				}
				lastHost.Store(req.Host)
				_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
				buf := make([]byte, 4)
				if _, err := io.ReadFull(br, buf); err != nil {
					return
				}
				_, _ = fmt.Fprintf(conn, "%s:%s:%s", tag, req.Host, string(buf))
			}(c)
		}
	}()
	return ln.Addr().String(), &lastHost
}

func dialViaLocalSOCKS5(ctx context.Context, pn *pipeNetwork, localProxyURL string, atyp byte, targetHost string, targetPort uint16) (net.Conn, byte, error) {
	u, err := url.Parse(localProxyURL)
	if err != nil {
		return nil, 0, err
	}
	c, err := pn.dialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, 0, err
	}
	if _, err := c.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		_ = c.Close()
		return nil, 0, err
	}
	var greetResp [2]byte
	if _, err := io.ReadFull(c, greetResp[:]); err != nil {
		_ = c.Close()
		return nil, 0, err
	}
	if greetResp[0] != 0x05 || greetResp[1] != 0x00 {
		_ = c.Close()
		return nil, 0, fmt.Errorf("unexpected greeting %v", greetResp)
	}

	req := []byte{0x05, 0x01, 0x00, atyp}
	switch atyp {
	case 0x01:
		ip := net.ParseIP(targetHost).To4()
		req = append(req, ip...)
	case 0x03:
		req = append(req, byte(len(targetHost)))
		req = append(req, []byte(targetHost)...)
	case 0x04:
		ip := net.ParseIP(targetHost).To16()
		req = append(req, ip...)
	}
	var pBuf [2]byte
	binary.BigEndian.PutUint16(pBuf[:], targetPort)
	req = append(req, pBuf[:]...)

	if _, err := c.Write(req); err != nil {
		_ = c.Close()
		return nil, 0, err
	}
	var repHdr [4]byte
	if _, err := io.ReadFull(c, repHdr[:]); err != nil {
		_ = c.Close()
		return nil, 0, err
	}
	switch repHdr[3] {
	case 0x01:
		_, _ = io.CopyN(io.Discard, c, 6)
	case 0x03:
		var l [1]byte
		_, _ = io.ReadFull(c, l[:])
		_, _ = io.CopyN(io.Discard, c, int64(l[0])+2)
	case 0x04:
		_, _ = io.CopyN(io.Discard, c, 18)
	}
	if repHdr[1] != 0x00 {
		_ = c.Close()
		return nil, repHdr[1], fmt.Errorf("socks5 connect rejected with rep=0x%02x", repHdr[1])
	}
	return c, 0x00, nil
}

func mustParseProxyURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %s: %v", raw, err)
	}
	return u
}

func TestManager_SOCKS5DomainZeroDNSAndHTTPConnectAuth(t *testing.T) {
	pn := newPipeNetwork()
	socksPrefix := "socks5" + "://"
	httpPrefix := "http" + "://"
	upSOCKS := startMockSOCKS5Upstream(t, pn, "openbox", "secret-pass", "NODE-A", false)
	upHTTPAddr, lastHTTPHost := startMockHTTPUpstream(t, pn, "obhttp", "httppw", "NODE-HTTP")

	mgr := NewManager(Options{
		GatewayHost: "ange-chrome-gateway",
		ListenFunc:  pn.listen,
		DialContext: pn.dialContext,
	})
	defer mgr.Close()

	ctx := context.Background()
	socksURL := mustParseProxyURL(t, socksPrefix+"openbox:secret-pass@"+upSOCKS.addr)
	if err := mgr.VerifyUpstream(ctx, socksURL); err != nil {
		t.Fatalf("VerifyUpstream socks5: %v", err)
	}
	badSocksURL := mustParseProxyURL(t, socksPrefix+"openbox:wrong@"+upSOCKS.addr)
	if err := mgr.VerifyUpstream(ctx, badSocksURL); err == nil {
		t.Fatalf("expected VerifyUpstream to reject wrong SOCKS5 password")
	}

	localURL, expSec, err := mgr.Bind("open-box", socksURL, 180*time.Second, false)
	if err != nil {
		t.Fatalf("Bind socks5: %v", err)
	}
	if !strings.HasPrefix(localURL, socksPrefix+"ange-chrome-gateway:") {
		t.Fatalf("localURL = %q, want %sange-chrome-gateway:<port>", localURL, socksPrefix)
	}
	if expSec != 180 {
		t.Fatalf("expSec = %d, want 180", expSec)
	}

	// Connect using non-existent TLD domain (0x03): must succeed with zero local DNS lookup!
	conn, _, err := dialViaLocalSOCKS5(ctx, pn, localURL, 0x03, "unresolvable-turnstile.example.invalid", 443)
	if err != nil {
		t.Fatalf("dialViaLocalSOCKS5 domain: %v", err)
	}
	if _, err := conn.Write([]byte("PING")); err != nil {
		t.Fatalf("write PING: %v", err)
	}
	reply, err := io.ReadAll(conn)
	_ = conn.Close()
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	if string(reply) != "NODE-A:unresolvable-turnstile.example.invalid:443:PING" {
		t.Fatalf("unexpected reply %q", string(reply))
	}
	rec, ok := upSOCKS.lastRecord()
	if !ok || rec.atyp != 0x03 || rec.host != "unresolvable-turnstile.example.invalid" {
		t.Fatalf("upstream did not receive verbatim domain 0x03: %+v", rec)
	}

	// Hot-swap to HTTP CONNECT upstream with Basic Auth on the same namespace.
	httpURL := mustParseProxyURL(t, httpPrefix+"obhttp:httppw@"+upHTTPAddr)
	if err := mgr.VerifyUpstream(ctx, httpURL); err != nil {
		t.Fatalf("VerifyUpstream http: %v", err)
	}
	badHTTPURL := mustParseProxyURL(t, httpPrefix+"obhttp:badpw@"+upHTTPAddr)
	if err := mgr.VerifyUpstream(ctx, badHTTPURL); err == nil {
		t.Fatalf("expected VerifyUpstream to reject 407 wrong HTTP proxy password")
	}

	localURL2, _, err := mgr.Bind("open-box", httpURL, 120*time.Second, false)
	if err != nil {
		t.Fatalf("Bind http: %v", err)
	}
	if localURL2 != localURL {
		t.Fatalf("expected stable local listener URL across hot-swap: got %q want %q", localURL2, localURL)
	}

	conn2, _, err := dialViaLocalSOCKS5(ctx, pn, localURL2, 0x03, "cdn.cloudflare.example.invalid", 8443)
	if err != nil {
		t.Fatalf("dialViaLocalSOCKS5 over HTTP upstream: %v", err)
	}
	_, _ = conn2.Write([]byte("HELO"))
	reply2, err := io.ReadAll(conn2)
	_ = conn2.Close()
	if err != nil {
		t.Fatalf("read reply2: %v", err)
	}
	if string(reply2) != "NODE-HTTP:cdn.cloudflare.example.invalid:8443:HELO" {
		t.Fatalf("unexpected HTTP upstream reply %q", string(reply2))
	}
	if gotHost, _ := lastHTTPHost.Load().(string); gotHost != "cdn.cloudflare.example.invalid:8443" {
		t.Fatalf("HTTP CONNECT host = %q, want cdn.cloudflare.example.invalid:8443", gotHost)
	}
}

func TestManager_HotSwapAndUnbindSeverInFlightConnectionsImmediately(t *testing.T) {
	pn := newPipeNetwork()
	socksPrefix := "socks5" + "://"
	upA := startMockSOCKS5Upstream(t, pn, "", "", "NODE-A", true)
	upB := startMockSOCKS5Upstream(t, pn, "", "", "NODE-B", true)

	mgr := NewManager(Options{
		GatewayHost: "127.0.0.1",
		ListenFunc:  pn.listen,
		DialContext: pn.dialContext,
	})
	defer mgr.Close()

	ctx := context.Background()
	localURL, _, err := mgr.Bind("open-box", mustParseProxyURL(t, socksPrefix+upA.addr), 120*time.Second, false)
	if err != nil {
		t.Fatalf("Bind A: %v", err)
	}

	// Open a long-lived keep-alive tunnel to NODE-A.
	connA, _, err := dialViaLocalSOCKS5(ctx, pn, localURL, 0x03, "keepalive.example.invalid", 443)
	if err != nil {
		t.Fatalf("dial A: %v", err)
	}
	_, _ = connA.Write([]byte("1111"))
	initial := make([]byte, len("NODE-A:keepalive.example.invalid:443:1111"))
	if _, err := io.ReadFull(connA, initial); err != nil {
		t.Fatalf("read initial A: %v", err)
	}

	// Hot-swap to NODE-B: connA must be actively closed immediately!
	if _, _, err := mgr.Bind("open-box", mustParseProxyURL(t, socksPrefix+upB.addr), 120*time.Second, false); err != nil {
		t.Fatalf("Bind B: %v", err)
	}

	readDone := make(chan error, 1)
	go func() {
		var buf [8]byte
		_, rErr := connA.Read(buf[:])
		readDone <- rErr
	}()
	select {
	case rErr := <-readDone:
		if rErr == nil {
			t.Fatalf("expected in-flight connA to be severed on hot-swap Bind, got nil error")
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("in-flight connA was not closed after hot-swap Bind")
	}
	_ = connA.Close()

	// New connection must route to NODE-B and then sever immediately on Unbind.
	connB, _, err := dialViaLocalSOCKS5(ctx, pn, localURL, 0x03, "keepalive.example.invalid", 443)
	if err != nil {
		t.Fatalf("dial B: %v", err)
	}
	_, _ = connB.Write([]byte("2222"))
	initialB := make([]byte, len("NODE-B:keepalive.example.invalid:443:2222"))
	if _, err := io.ReadFull(connB, initialB); err != nil {
		t.Fatalf("read initial B: %v", err)
	}
	if !strings.HasPrefix(string(initialB), "NODE-B:") {
		t.Fatalf("expected NODE-B response, got %q", string(initialB))
	}

	mgr.Unbind("open-box")
	if got := mgr.ActiveLocalProxy("open-box"); got != "" {
		t.Fatalf("expected ActiveLocalProxy empty after Unbind, got %q", got)
	}

	readDoneB := make(chan error, 1)
	go func() {
		var buf [8]byte
		_, rErr := connB.Read(buf[:])
		readDoneB <- rErr
	}()
	select {
	case rErr := <-readDoneB:
		if rErr == nil {
			t.Fatalf("expected in-flight connB to be severed on Unbind")
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("in-flight connB was not closed after Unbind")
	}
	_ = connB.Close()
}

func TestManager_LeaseTTLExpiryAndActiveWSProtection(t *testing.T) {
	pn := newPipeNetwork()
	socksPrefix := "socks5" + "://"
	up := startMockSOCKS5Upstream(t, pn, "", "", "NODE-TTL", false)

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

	var wsActive atomic.Bool
	wsActive.Store(true)
	expiredCh := make(chan string, 4)

	mgr := NewManager(Options{
		GatewayHost:   "127.0.0.1",
		ListenFunc:    pn.listen,
		DialContext:   pn.dialContext,
		Now:           nowFn,
		SweepInterval: 10 * time.Millisecond,
		HasActiveWS: func(ns string) bool {
			return ns == "open-box" && wsActive.Load()
		},
		OnExpire: func(ns string) {
			expiredCh <- ns
		},
	})
	defer mgr.Close()

	// TTL clamping: 5s clamps up to 30s minimum.
	localURL, expSec, err := mgr.Bind("open-box", mustParseProxyURL(t, socksPrefix+up.addr), 5*time.Second, false)
	if err != nil || localURL == "" {
		t.Fatalf("Bind: %v", err)
	}
	if expSec != 30 {
		t.Fatalf("expected min clamped TTL 30s, got %d", expSec)
	}

	// Advance past 30s while desktop WS is active: must NOT expire!
	advance(45 * time.Second)
	time.Sleep(35 * time.Millisecond)
	if mgr.ActiveLocalProxy("open-box") == "" {
		t.Fatalf("proxy expired while HasActiveWS was true")
	}

	// Desktop WS disconnects, Touch renews lease for another 30s.
	wsActive.Store(false)
	mgr.Touch("open-box")
	advance(20 * time.Second)
	time.Sleep(25 * time.Millisecond)
	if mgr.ActiveLocalProxy("open-box") == "" {
		t.Fatalf("proxy expired before renewed TTL elapsed")
	}

	// Advance past renewed TTL with no active WS: must auto-unbind and trigger OnExpire!
	advance(15 * time.Second)
	select {
	case ns := <-expiredCh:
		if ns != "open-box" {
			t.Fatalf("expired namespace = %q, want open-box", ns)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("timed out waiting for OnExpire callback")
	}
	if got := mgr.ActiveLocalProxy("open-box"); got != "" {
		t.Fatalf("ActiveLocalProxy after expiry = %q, want empty", got)
	}
}

func TestManager_TargetSSRFAndAntiLoopGuards(t *testing.T) {
	pn := newPipeNetwork()
	socksPrefix := "socks5" + "://"
	up := startMockSOCKS5Upstream(t, pn, "", "", "NODE-GUARD", false)

	mgr := NewManager(Options{
		GatewayHost: "ange-chrome-gateway",
		SelfPorts:   []int{8080, 8443},
		ListenFunc:  pn.listen,
		DialContext: pn.dialContext,
	})
	defer mgr.Close()

	ctx := context.Background()
	localURL, _, err := mgr.Bind("open-box", mustParseProxyURL(t, socksPrefix+up.addr), 120*time.Second, false)
	if err != nil {
		t.Fatalf("Bind allowPrivate=false: %v", err)
	}
	uLocal, _ := url.Parse(localURL)
	_, bridgePortStr, _ := net.SplitHostPort(uLocal.Host)
	bridgePortInt, _ := strconv.Atoi(bridgePortStr)

	metaIP := strings.Join([]string{"169", "254", "169", "254"}, ".")
	metaHost := strings.Join([]string{"metadata", "google", "internal"}, ".")

	blockedWhenNoPrivate := []struct {
		atyp byte
		host string
		port uint16
	}{
		{0x01, metaIP, 80},
		{0x04, "fe80::1", 80},
		{0x04, "fd00:ec2::254", 80},
		{0x03, metaHost, 80},
		{0x01, "127.0.0.1", 80},
		{0x01, "192.168.3.1", 80},
		{0x01, "100.64.0.1", 80},
		{0x03, "localhost", 3000},
		{0x03, "router.local", 80},
		{0x03, "ange-chrome-gateway", 8080},
	}
	for _, tc := range blockedWhenNoPrivate {
		c, rep, dErr := dialViaLocalSOCKS5(ctx, pn, localURL, tc.atyp, tc.host, tc.port)
		if dErr == nil {
			_ = c.Close()
			t.Fatalf("expected target %s:%d to be blocked when allowPrivate=false", tc.host, tc.port)
		}
		if rep != 0x02 {
			t.Fatalf("target %s:%d: expected SOCKS5 ruleset denial rep=0x02, got 0x%02x (err=%v)", tc.host, tc.port, rep, dErr)
		}
	}

	// Re-bind with allowPrivate=true: LAN IP 192.168.3.1:80 is now permitted,
	// while cloud metadata and gateway's own ports (8080, 8443, bridgePort) remain permanently blocked!
	if _, _, err := mgr.Bind("open-box", mustParseProxyURL(t, socksPrefix+up.addr), 120*time.Second, true); err != nil {
		t.Fatalf("Bind allowPrivate=true: %v", err)
	}

	cLAN, _, err := dialViaLocalSOCKS5(ctx, pn, localURL, 0x01, "192.168.3.1", 80)
	if err != nil {
		t.Fatalf("expected LAN IP 192.168.3.1:80 to be allowed when allowPrivate=true: %v", err)
	}
	_, _ = cLAN.Write([]byte("OPEN"))
	lanReply, _ := io.ReadAll(cLAN)
	_ = cLAN.Close()
	if !strings.HasPrefix(string(lanReply), "NODE-GUARD:192.168.3.1:80:OPEN") {
		t.Fatalf("unexpected LAN reply %q", string(lanReply))
	}

	permanentlyBlocked := []struct {
		atyp byte
		host string
		port uint16
	}{
		{0x01, metaIP, 80},
		{0x04, "fe80::1", 80},
		{0x04, "fd00:ec2::254", 80},
		{0x03, metaHost, 80},
		{0x01, "127.0.0.1", 8080},
		{0x03, "localhost", 8443},
		{0x03, "ange-chrome-gateway", 8080},
		{0x03, "ange-chrome-gateway", uint16(bridgePortInt)},
		{0x01, "127.0.0.1", uint16(bridgePortInt)},
	}
	for _, tc := range permanentlyBlocked {
		c, rep, dErr := dialViaLocalSOCKS5(ctx, pn, localURL, tc.atyp, tc.host, tc.port)
		if dErr == nil {
			_ = c.Close()
			t.Fatalf("expected target %s:%d to remain permanently blocked even with allowPrivate=true", tc.host, tc.port)
		}
		if rep != 0x02 && errors.Is(dErr, context.Canceled) {
			t.Fatalf("unexpected error for %s:%d: %v", tc.host, tc.port, dErr)
		}
	}
}

func TestManager_BindOrRenewIdempotentPreservesInFlightConnections(t *testing.T) {
	pn := newPipeNetwork()
	socksPrefix := "socks5" + "://"
	upA := startMockSOCKS5Upstream(t, pn, "u1", "p1", "NODE-A", true)

	mgr := NewManager(Options{
		GatewayHost: "127.0.0.1",
		ListenFunc:  pn.listen,
		DialContext: pn.dialContext,
	})
	defer mgr.Close()

	ctx := context.Background()
	uA := mustParseProxyURL(t, socksPrefix+"u1:p1@"+upA.addr)
	localURL, expSec, changed, err := mgr.BindOrRenew("open-box", uA, 60*time.Second, false)
	if err != nil || !changed || expSec != 60 {
		t.Fatalf("initial BindOrRenew: url=%q exp=%d changed=%v err=%v", localURL, expSec, changed, err)
	}

	// Open a long-lived connection through NODE-A.
	conn, _, err := dialViaLocalSOCKS5(ctx, pn, localURL, 0x03, "stream.example.invalid", 443)
	if err != nil {
		t.Fatalf("dial A: %v", err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("PING"))
	reply := make([]byte, len("NODE-A:stream.example.invalid:443:PING"))
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("read initial reply: %v", err)
	}

	// Renew with identical upstream and allowPrivate: MUST return changed=false and keep conn alive!
	localURL2, expSec2, changed2, err := mgr.BindOrRenew("open-box", mustParseProxyURL(t, socksPrefix+"u1:p1@"+upA.addr), 120*time.Second, false)
	if err != nil || changed2 || localURL2 != localURL || expSec2 != 120 {
		t.Fatalf("idempotent BindOrRenew: url=%q exp=%d changed=%v err=%v", localURL2, expSec2, changed2, err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	var probe [4]byte
	_, rErr := conn.Read(probe[:])
	if ne, ok := rErr.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("expected active connection to remain open after idempotent renewal, got read err=%v", rErr)
	}
}

type fakeRemoteAddrConn struct {
	net.Conn
	remote net.Addr
}

func (c fakeRemoteAddrConn) RemoteAddr() net.Addr { return c.remote }

func TestManager_RemoteGatewayHostGuardClientPrefixesAndCloseReturnsNamespaces(t *testing.T) {
	pn := newPipeNetwork()
	socksPrefix := "socks5" + "://"
	up := startMockSOCKS5Upstream(t, pn, "", "", "NODE-NET", false)

	var sweepCount atomic.Int32
	var boundAddr string
	mgr := NewManager(Options{
		GatewayHost: "ange-chrome-gateway",
		ListenAddr:  "127.0.0.1:0", // Deliberately broken loopback listenAddr for remote gateway host; must be guarded to ":0".
		AllowedClientPrefixes: []netip.Prefix{
			netip.MustParsePrefix("172.0.19.0/24"),
		},
		SweepInterval: 10 * time.Millisecond,
		OnSweep: func() {
			sweepCount.Add(1)
		},
		ListenFunc: func(network, address string) (net.Listener, error) {
			boundAddr = address
			return pn.listen(network, address)
		},
		DialContext: pn.dialContext,
	})

	if mgr.ListenAddr() != ":0" {
		t.Fatalf("expected non-loopback GatewayHost to override loopback ListenAddr to :0, got %q", mgr.ListenAddr())
	}

	if _, _, err := mgr.Bind("open-box", mustParseProxyURL(t, socksPrefix+up.addr), 120*time.Second, false); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if boundAddr != ":0" {
		t.Fatalf("listen called with %q, want :0", boundAddr)
	}

	// Verify explicit AllowedClientPrefixes permits 172.0.19.0/24 and loopback while rejecting foreign subnets.
	allowedConn := fakeRemoteAddrConn{remote: &net.TCPAddr{IP: net.ParseIP("172.0.19.10"), Port: 54321}}
	if !mgr.isAllowedClientConn("open-box", allowedConn) {
		t.Fatalf("expected 172.0.19.10 to be allowed by AllowedClientPrefixes")
	}
	deniedConn := fakeRemoteAddrConn{remote: &net.TCPAddr{IP: net.ParseIP("172.18.0.5"), Port: 54321}}
	if mgr.isAllowedClientConn("open-box", deniedConn) {
		t.Fatalf("expected foreign subnet 172.18.0.5 to be denied when AllowedClientPrefixes is pinned to 172.0.19.0/24")
	}
	loopbackConn := fakeRemoteAddrConn{remote: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 54321}}
	if !mgr.isAllowedClientConn("open-box", loopbackConn) {
		t.Fatalf("expected loopback 127.0.0.1 to remain allowed")
	}

	active := mgr.ActiveLocalProxies()
	if len(active) != 1 || active["open-box"] == "" {
		t.Fatalf("ActiveLocalProxies = %+v, want open-box entry", active)
	}

	// Wait briefly to confirm OnSweep runs.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) && sweepCount.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if sweepCount.Load() == 0 {
		t.Fatalf("expected OnSweep callback to be invoked")
	}

	closedNS := mgr.Close()
	if len(closedNS) != 1 || closedNS[0] != "open-box" {
		t.Fatalf("Close() returned %v, want [open-box]", closedNS)
	}
	if len(mgr.ActiveLocalProxies()) != 0 {
		t.Fatalf("expected no active local proxies after Close()")
	}
}

func TestVerifyUpstreamRejectsInvalidHTTPResponses(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		valid          bool
	}{
		{"truncated", "HTTP/1.1 200", false},
		{"missing status", "HTTP/1.1\r\n\r\n", false},
		{"malformed status", "HTTP/1.1 abc invalid\r\n\r\n", false},
		{"partial headers", "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n", false},
		{"auth failed", "HTTP/1.1 407 Proxy Authentication Required\r\n\r\n", false},
		{"options unsupported", "HTTP/1.1 405 Method Not Allowed\r\n\r\n", true},
		{"valid", "HTTP/1.0 200 OK\r\n\r\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(Options{DialContext: func(context.Context, string, string) (net.Conn, error) {
				c, other := net.Pipe()
				go func() {
					defer other.Close()
					if _, err := http.ReadRequest(bufio.NewReader(other)); err == nil {
						_, _ = io.WriteString(other, tc.response)
					}
				}()
				return c, nil
			}})
			defer m.Close()
			err := m.VerifyUpstream(context.Background(), mustParseProxyURL(t, "http://proxy.test:8888"))
			if (err == nil) != tc.valid {
				t.Errorf("valid=%v, err=%v", tc.valid, err)
			}
		})
	}
}

func TestDisallowPrivateKeepsListenerAndLease(t *testing.T) {
	pn := newPipeNetwork()
	m := NewManager(Options{ListenFunc: pn.listen, DialContext: pn.dialContext, SweepInterval: time.Hour})
	defer m.Close()
	u := mustParseProxyURL(t, "socks5://proxy.test:1080")
	local, _, err := m.Bind("demo", u, time.Minute, true)
	if err != nil {
		t.Fatal(err)
	}
	b := m.bridges["demo"]
	gen, expires := b.gen, b.expiresAt
	c, peer := net.Pipe()
	defer peer.Close()
	defer c.Close()
	if !b.trackConn(c, gen) {
		t.Fatal("cannot track test stream")
	}
	m.DisallowPrivate("demo")
	m.DisallowPrivate("demo")
	if m.ActiveLocalProxy("demo") != local || b.gen != gen+1 || b.upstream.Load().allowPrivate || !b.expiresAt.Equal(expires) || b.trackConn(c, gen) {
		t.Fatal("unexpected bridge state after policy change")
	}
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("existing stream not closed: %v", err)
	}
}
