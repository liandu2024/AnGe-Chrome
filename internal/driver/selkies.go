package driver

import "ange-chrome/internal/config"

// SelkiesDriver adapts LinuxServer Selkies-based Chrome & Chromium containers (HTTP/WS on 127.0.0.1:3000).
type SelkiesDriver struct {
	*baseDriver
}

func newSelkiesDriver(upstreamAddr, cdpAddr, user, pass string, dialFn DialContextFunc) *SelkiesDriver {
	if user == "" {
		user = "ange"
	}
	return &SelkiesDriver{
		baseDriver: newBaseDriver(config.DriverSelkies, "http", upstreamAddr, cdpAddr, user, pass, false, dialFn),
	}
}
