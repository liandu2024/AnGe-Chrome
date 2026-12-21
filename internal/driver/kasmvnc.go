package driver

import "ange-chrome/internal/config"

// KasmVNCDriver adapts KasmWeb Chrome & Chromium standalone containers (self-signed HTTPS/WS on 127.0.0.1:6901).
type KasmVNCDriver struct {
	*baseDriver
}

func newKasmVNCDriver(upstreamAddr, cdpAddr, user, pass string, dialFn DialContextFunc) *KasmVNCDriver {
	if user == "" {
		user = "kasm_user"
	}
	return &KasmVNCDriver{
		baseDriver: newBaseDriver(config.DriverKasmVNC, "https", upstreamAddr, cdpAddr, user, pass, true, dialFn),
	}
}
