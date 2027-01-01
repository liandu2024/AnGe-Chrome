package driver

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"ange-chrome/internal/config"
)

// DialContextFunc matches net.Dialer.DialContext.
type DialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// BrowserDriver abstracts upstream browser container streaming & readiness details.
type BrowserDriver interface {
	Name() string
	UpstreamScheme() string
	UpstreamAddr() string
	CDPAddr() string
	InjectUpstreamAuth(req *http.Request)
	HealthCheck(ctx context.Context) error
	CDPReady(ctx context.Context) error
	IsActiveStreamPath(r *http.Request) bool
}

// New constructs the configured BrowserDriver ("selkies" or "kasmvnc").
func New(cfg *config.Config) (BrowserDriver, error) {
	return NewWithDialer(cfg, nil)
}

// NewWithDialer constructs the configured BrowserDriver with an optional custom dialer (nil uses standard net.Dialer).
func NewWithDialer(cfg *config.Config, dialFn DialContextFunc) (BrowserDriver, error) {
	return NewForEndpoint(cfg.Driver, cfg.UpstreamAddr, cfg.CDPAddr, cfg.UpstreamUser, cfg.UpstreamPass, dialFn)
}

// NewForEndpoint constructs a BrowserDriver targeting a specific container's upstream stream and CDP addresses.
func NewForEndpoint(driverName, upstreamAddr, cdpAddr, user, pass string, dialFn DialContextFunc) (BrowserDriver, error) {
	switch driverName {
	case config.DriverSelkies:
		return newSelkiesDriver(upstreamAddr, cdpAddr, user, pass, dialFn), nil
	case config.DriverKasmVNC:
		return newKasmVNCDriver(upstreamAddr, cdpAddr, user, pass, dialFn), nil
	default:
		return nil, fmt.Errorf("unsupported browser driver %q", driverName)
	}
}

type baseDriver struct {
	name         string
	scheme       string
	upstreamAddr string
	cdpAddr      string
	user         string
	pass         string
	probeClient  *http.Client
	cdpClient    *http.Client
}

func newBaseDriver(name, scheme, upstreamAddr, cdpAddr, user, pass string, skipTLS bool, dialFn DialContextFunc) *baseDriver {
	tr := &http.Transport{
		DialContext:     dialFn,
		MaxIdleConns:    4,
		IdleConnTimeout: 30 * time.Second,
	}
	if skipTLS {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	cdpTr := &http.Transport{
		DialContext:     dialFn,
		MaxIdleConns:    4,
		IdleConnTimeout: 30 * time.Second,
	}
	return &baseDriver{
		name:         name,
		scheme:       scheme,
		upstreamAddr: upstreamAddr,
		cdpAddr:      cdpAddr,
		user:         user,
		pass:         pass,
		probeClient: &http.Client{
			Transport: tr,
			Timeout:   3 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		cdpClient: &http.Client{
			Transport: cdpTr,
			Timeout:   2 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (d *baseDriver) Name() string           { return d.name }
func (d *baseDriver) UpstreamScheme() string { return d.scheme }
func (d *baseDriver) UpstreamAddr() string   { return d.upstreamAddr }
func (d *baseDriver) CDPAddr() string        { return d.cdpAddr }

func (d *baseDriver) InjectUpstreamAuth(req *http.Request) {
	if d.pass != "" {
		req.SetBasicAuth(d.user, d.pass)
	} else {
		req.Header.Del("Authorization")
	}
}

func (d *baseDriver) HealthCheck(ctx context.Context) error {
	target := d.scheme + "://" + d.upstreamAddr + "/"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	d.InjectUpstreamAuth(req)

	resp, err := d.probeClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s stream probe failed: %w", d.name, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		return nil
	}
	return fmt.Errorf("%s stream probe returned HTTP %d", d.name, resp.StatusCode)
}

func (d *baseDriver) CDPReady(ctx context.Context) error {
	target := "http://" + d.cdpAddr + "/json/version"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	// Chrome 136+ / 159 requires Host header to be an IP or localhost on /json/version.
	req.Host = "127.0.0.1:9222"

	resp, err := d.cdpClient.Do(req)
	if err != nil {
		return fmt.Errorf("cdp probe failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	if err != nil {
		return fmt.Errorf("cdp probe read failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("cdp probe returned HTTP %d", resp.StatusCode)
	}
	var payload struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("cdp probe invalid JSON: %w", err)
	}
	if strings.TrimSpace(payload.WebSocketDebuggerURL) == "" {
		return fmt.Errorf("cdp probe missing webSocketDebuggerUrl")
	}
	return nil
}

func (d *baseDriver) IsActiveStreamPath(r *http.Request) bool {
	return isWebSocketUpgrade(r)
}

func isWebSocketUpgrade(r *http.Request) bool {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for _, token := range strings.Split(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
			return true
		}
	}
	return false
}
