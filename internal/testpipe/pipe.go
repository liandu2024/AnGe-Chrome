package testpipe

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

var seq atomic.Int64

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

// Listener implements an in-memory net.Listener backed by net.Pipe() so HTTP, TLS, SSE,
// and hijacked WebSocket tests run deterministically even in strict no-network sandboxes.
type Listener struct {
	addr   pipeAddr
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
	dials  sync.RWMutex
}

// Listen creates a new in-memory net.Listener with a unique synthetic host:port address.
func Listen() *Listener {
	id := seq.Add(1)
	return &Listener{
		addr:   pipeAddr(fmt.Sprintf("127.0.0.1:%d", 20000+id)),
		ch:     make(chan net.Conn, 64),
		closed: make(chan struct{}),
	}
}

func (l *Listener) Accept() (net.Conn, error) {
	select {
	case c, ok := <-l.ch:
		if !ok {
			return nil, net.ErrClosed
		}
		select {
		case <-l.closed:
			_ = c.Close()
			return nil, net.ErrClosed
		default:
			return c, nil
		}
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *Listener) Close() error {
	l.once.Do(func() {
		close(l.closed)
		// Signal blocked dialers before waiting for them. No sender can enter
		// the queue once we hold the write lock and the listener is closed.
		l.dials.Lock()
		defer l.dials.Unlock()
		close(l.ch)
		for c := range l.ch {
			_ = c.Close()
		}
	})
	return nil
}

func (l *Listener) Addr() net.Addr {
	return l.addr
}

// Dial opens an in-memory full-duplex connection to the listener.
func (l *Listener) Dial() (net.Conn, error) {
	return l.DialContext(context.Background(), "tcp", string(l.addr))
}

// DialContext implements net.Dialer.DialContext semantics over net.Pipe().
func (l *Listener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	l.dials.RLock()
	defer l.dials.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-l.closed:
		return nil, errors.New("connection refused: listener closed")
	default:
	}
	clientConn, serverConn := net.Pipe()
	select {
	case l.ch <- serverConn:
		return clientConn, nil
	case <-l.closed:
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, errors.New("connection refused: listener closed")
	case <-ctx.Done():
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, ctx.Err()
	}
}

// Server wraps an http.Server running over an in-memory Listener.
type Server struct {
	Listener *Listener
	HTTPSrv  *http.Server
	HostPort string
	BaseURL  string
	isTLS    bool
}

// NewServer starts an HTTP/1.1 server on an in-memory net.Pipe listener.
func NewServer(handler http.Handler) *Server {
	ln := Listen()
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	return &Server{
		Listener: ln,
		HTTPSrv:  srv,
		HostPort: ln.Addr().String(),
		BaseURL:  "http://" + ln.Addr().String(),
	}
}

// NewTLSServer starts an HTTPS server with an ephemeral self-signed ECDSA certificate on an in-memory listener.
func NewTLSServer(handler http.Handler) (*Server, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, err
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  priv,
		}},
	}
	ln := Listen()
	tlsLn := tls.NewListener(ln, tlsCfg)
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(tlsLn) }()
	return &Server{
		Listener: ln,
		HTTPSrv:  srv,
		HostPort: ln.Addr().String(),
		BaseURL:  "https://" + ln.Addr().String(),
		isTLS:    true,
	}, nil
}

// Transport returns an *http.Transport wired to dial this Server in memory.
func (s *Server) Transport() *http.Transport {
	tr := &http.Transport{
		DialContext: s.Listener.DialContext,
	}
	if s.isTLS {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return tr
}

// Client returns an *http.Client wired to this Server. The timeout is a
// deadlock guard, not a latency assertion. Setup and password rotation use
// real password derivations, which can take seconds on busy race builders.
// Tests of latency or cancellation should set their own request deadline.
func (s *Server) Client() *http.Client {
	return &http.Client{Transport: s.Transport(), Timeout: 20 * time.Second}
}

// Close shuts down the listener and server connections immediately.
func (s *Server) Close() {
	_ = s.Listener.Close()
	_ = s.HTTPSrv.Close()
}
