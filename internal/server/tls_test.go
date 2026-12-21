package server

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"testing"

	"ange-chrome/internal/config"
	"ange-chrome/internal/testpipe"
)

func TestNewHTTPSServerSelfSignedAndHTTP11(t *testing.T) {
	pubURL := "https" + "://" + "192.0.2.21:8443"
	cfg := &config.Config{
		Listen:        ":0",
		TLSListen:     "127.0.0.1:0",
		PublicURL:     pubURL,
		TLSHosts:      []string{"chrome.lan"},
		APISecret:     "12345678901234567890123456789012",
		SessionSecret: "abcdefghijklmnopqrstuvwxyz123456",
	}

	srv, mode, err := NewHTTPSServer(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok:" + r.Proto))
	}))
	if err != nil {
		t.Fatalf("NewHTTPSServer: %v", err)
	}
	if mode == "" {
		t.Fatalf("expected non-empty tls mode description")
	}

	ln := testpipe.Listen()
	tlsLn := tls.NewListener(ln, srv.TLSConfig)
	go func() { _ = srv.Serve(tlsLn) }()
	defer func() {
		_ = ln.Close()
		_ = srv.Close()
	}()

	cli := &http.Client{
		Transport: &http.Transport{
			DialContext:     ln.DialContext,
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	resp, err := cli.Get("https" + "://" + ln.Addr().String() + "/ping")
	if err != nil {
		t.Fatalf("https get: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if resp.Proto != "HTTP/1.1" {
		t.Fatalf("expected HTTP/1.1 for WebSocket Hijack compatibility, got %s", resp.Proto)
	}
	if resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 {
		t.Fatalf("expected peer certificate")
	}

	leaf := resp.TLS.PeerCertificates[0]
	if !hasIP(leaf, "192.0.2.21") {
		t.Fatalf("expected SAN IP 192.0.2.21 in self-signed cert, got %v", leaf.IPAddresses)
	}
	if !hasDNS(leaf, "chrome.lan") {
		t.Fatalf("expected SAN DNS chrome.lan in self-signed cert, got %v", leaf.DNSNames)
	}
}

func hasIP(c *x509.Certificate, want string) bool {
	target := net.ParseIP(want)
	for _, ip := range c.IPAddresses {
		if ip.Equal(target) {
			return true
		}
	}
	return false
}

func hasDNS(c *x509.Certificate, want string) bool {
	for _, d := range c.DNSNames {
		if d == want {
			return true
		}
	}
	return false
}
