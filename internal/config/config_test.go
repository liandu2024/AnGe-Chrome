package config

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func mapLookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func validBaseEnv() map[string]string {
	return map[string]string{
		"ANGE_CHROME_API_SECRET":     strings.Repeat("a", 32),
		"ANGE_CHROME_SESSION_SECRET": strings.Repeat("b", 32),
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := LoadFromLookup(mapLookup(validBaseEnv()))
	if err != nil {
		t.Fatalf("expected valid default config, got error: %v", err)
	}
	if cfg.Listen != ":8080" {
		t.Errorf("Listen = %q, want :8080", cfg.Listen)
	}
	if cfg.DataDir != "/data" || cfg.Stateless {
		t.Errorf("DataDir=%q Stateless=%v, want /data and false", cfg.DataDir, cfg.Stateless)
	}
	if cfg.FontsDir != "/fonts" || cfg.BundledFontsDir != "/builtin-fonts" || cfg.HostFontsDir != "" {
		t.Errorf("FontsDir=%q BundledFontsDir=%q HostFontsDir=%q, want /fonts, /builtin-fonts, and empty", cfg.FontsDir, cfg.BundledFontsDir, cfg.HostFontsDir)
	}
	if cfg.Driver != DriverSelkies {
		t.Errorf("Driver = %q, want %q", cfg.Driver, DriverSelkies)
	}
	if cfg.DockerAddr != "socket-proxy:2375" {
		t.Errorf("DockerAddr = %q, want socket-proxy:2375", cfg.DockerAddr)
	}
	if cfg.TargetContainer != "ange-chrome-browser" {
		t.Errorf("TargetContainer = %q, want ange-chrome-browser", cfg.TargetContainer)
	}
	if cfg.UpstreamAddr != "127.0.0.1:3000" {
		t.Errorf("UpstreamAddr = %q, want 127.0.0.1:3000", cfg.UpstreamAddr)
	}
	if cfg.UpstreamUser != "ange" {
		t.Errorf("UpstreamUser = %q, want ange", cfg.UpstreamUser)
	}
	if cfg.CDPAddr != "127.0.0.1:9222" {
		t.Errorf("CDPAddr = %q, want 127.0.0.1:9222", cfg.CDPAddr)
	}
	if cfg.IdleTimeout != 15*time.Minute {
		t.Errorf("IdleTimeout = %v, want 15m", cfg.IdleTimeout)
	}
	if cfg.DisconnectGrace != 120*time.Second {
		t.Errorf("DisconnectGrace = %v, want 120s", cfg.DisconnectGrace)
	}
	if cfg.StopTimeout != 20*time.Second {
		t.Errorf("StopTimeout = %v, want 20s", cfg.StopTimeout)
	}
	if cfg.WakingTimeout != 45*time.Second {
		t.Errorf("WakingTimeout = %v, want 45s", cfg.WakingTimeout)
	}
	if cfg.SessionTTL != 12*time.Hour {
		t.Errorf("SessionTTL = %v, want 12h", cfg.SessionTTL)
	}
	if cfg.KeepAliveMaxMin != 360 {
		t.Errorf("KeepAliveMaxMin = %d, want 360", cfg.KeepAliveMaxMin)
	}
	if len(cfg.AllowedProbeProxies) != 0 {
		t.Errorf("AllowedProbeProxies = %v, want empty by default", cfg.AllowedProbeProxies)
	}
	if cfg.ProbeMaxConcurrency != 2 {
		t.Errorf("ProbeMaxConcurrency = %d, want 2", cfg.ProbeMaxConcurrency)
	}
	if cfg.DefaultUIMode != UIModeImmersive {
		t.Errorf("DefaultUIMode = %q, want %q", cfg.DefaultUIMode, UIModeImmersive)
	}
	if !cfg.AllowPrivateURLs || !cfg.TrustProxy || cfg.InsecureCookie {
		t.Errorf("unexpected boolean defaults: AllowPrivateURLs=%v TrustProxy=%v InsecureCookie=%v",
			cfg.AllowPrivateURLs, cfg.TrustProxy, cfg.InsecureCookie)
	}
}

func TestZeroConfigPersistentSecretsAllowed(t *testing.T) {
	cfg, err := LoadFromLookup(mapLookup(map[string]string{}))
	if err != nil {
		t.Fatalf("expected empty secrets to be allowed when Stateless=false, got: %v", err)
	}
	if cfg.APISecret != "" || cfg.SessionSecret != "" || cfg.DataDir != "/data" {
		t.Fatalf("unexpected zero-config values: %+v", cfg)
	}
}

func TestKasmVNCDefaultUpstream(t *testing.T) {
	env := validBaseEnv()
	env["ANGE_CHROME_DRIVER"] = "kasmvnc"
	cfg, err := LoadFromLookup(mapLookup(env))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.UpstreamAddr != "127.0.0.1:6901" {
		t.Errorf("UpstreamAddr = %q, want 127.0.0.1:6901", cfg.UpstreamAddr)
	}
}

func TestSecretValidation(t *testing.T) {
	cases := []struct {
		name string
		mod  func(map[string]string)
	}{
		{
			name: "missing api secret in stateless mode",
			mod: func(m map[string]string) {
				m["ANGE_CHROME_STATELESS"] = "true"
				delete(m, "ANGE_CHROME_API_SECRET")
			},
		},
		{
			name: "missing session secret in stateless mode",
			mod: func(m map[string]string) {
				m["ANGE_CHROME_STATELESS"] = "true"
				delete(m, "ANGE_CHROME_SESSION_SECRET")
			},
		},
		{
			name: "short api secret",
			mod:  func(m map[string]string) { m["ANGE_CHROME_API_SECRET"] = strings.Repeat("x", 31) },
		},
		{
			name: "short session secret",
			mod:  func(m map[string]string) { m["ANGE_CHROME_SESSION_SECRET"] = "too-short" },
		},
		{
			name: "invalid driver",
			mod:  func(m map[string]string) { m["ANGE_CHROME_DRIVER"] = "novnc" },
		},
		{
			name: "invalid container name",
			mod:  func(m map[string]string) { m["ANGE_CHROME_TARGET_CONTAINER"] = "../escape" },
		},
		{
			name: "invalid standalone password hash",
			mod:  func(m map[string]string) { m["ANGE_CHROME_STANDALONE_PASSWORD_HASH"] = "bcrypt$invalid" },
		},
		{
			name: "invalid public url",
			mod:  func(m map[string]string) { m["ANGE_CHROME_PUBLIC_URL"] = "ftp://localhost:8080" },
		},
		{
			name: "invalid probe proxy cidr",
			mod:  func(m map[string]string) { m["ANGE_CHROME_ALLOWED_PROBE_PROXIES"] = "192.168.1.0/99" },
		},
		{
			name: "excessive probe concurrency",
			mod:  func(m map[string]string) { m["ANGE_CHROME_PROBE_MAX_CONCURRENCY"] = "99" },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := validBaseEnv()
			tc.mod(env)
			if _, err := LoadFromLookup(mapLookup(env)); err == nil {
				t.Fatalf("expected validation failure for %s", tc.name)
			}
		})
	}
}

func TestValidStandaloneHashAndUnixDockerAddr(t *testing.T) {
	env := validBaseEnv()
	env["ANGE_CHROME_DOCKER_ADDR"] = "unix:///var/run/docker-proxy/docker.sock"
	env["ANGE_CHROME_ALLOWED_PROBE_PROXIES"] = "127.0.0.1, 192.168.1.0/24, openbox.lan:7890"
	env["ANGE_CHROME_PROBE_MAX_CONCURRENCY"] = "3"
	salt := base64.RawStdEncoding.EncodeToString([]byte("0123456789abcdef"))
	sum := base64.RawStdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	env["ANGE_CHROME_STANDALONE_PASSWORD_HASH"] = "pbkdf2_sha256$210000$" + salt + "$" + sum

	cfg, err := LoadFromLookup(mapLookup(env))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.DockerAddr != "unix:///var/run/docker-proxy/docker.sock" {
		t.Errorf("DockerAddr = %q", cfg.DockerAddr)
	}
	if len(cfg.AllowedProbeProxies) != 3 || cfg.ProbeMaxConcurrency != 3 {
		t.Errorf("AllowedProbeProxies=%v ProbeMaxConcurrency=%d", cfg.AllowedProbeProxies, cfg.ProbeMaxConcurrency)
	}
}

func TestIdleTimeoutZeroDisablesAutoSleep(t *testing.T) {
	for _, raw := range []string{"0", "0s", "0m"} {
		env := validBaseEnv()
		env["ANGE_CHROME_IDLE_TIMEOUT"] = raw
		cfg, err := LoadFromLookup(mapLookup(env))
		if err != nil {
			t.Fatalf("ANGE_CHROME_IDLE_TIMEOUT=%q expected valid, got error: %v", raw, err)
		}
		if cfg.IdleTimeout != 0 {
			t.Fatalf("ANGE_CHROME_IDLE_TIMEOUT=%q got %v, want 0", raw, cfg.IdleTimeout)
		}
	}

	env := validBaseEnv()
	env["ANGE_CHROME_IDLE_TIMEOUT"] = "-5m"
	if _, err := LoadFromLookup(mapLookup(env)); err == nil {
		t.Fatalf("expected negative ANGE_CHROME_IDLE_TIMEOUT to fail validation")
	}
}

func TestBrowserCPUsZeroDisablesLimit(t *testing.T) {
	for _, raw := range []string{"0", "0.0", "none", "OFF", "unlimited"} {
		env := validBaseEnv()
		env["BROWSER_CPUS"] = raw
		cfg, err := LoadFromLookup(mapLookup(env))
		if err != nil {
			t.Fatalf("BROWSER_CPUS=%q expected valid, got error: %v", raw, err)
		}
		if cfg.BrowserTemplate.NanoCPUs != 0 {
			t.Fatalf("BROWSER_CPUS=%q got NanoCPUs=%d, want 0", raw, cfg.BrowserTemplate.NanoCPUs)
		}
	}

	for _, bad := range []string{"-1", "-0.5", "300", "abc"} {
		env := validBaseEnv()
		env["BROWSER_CPUS"] = bad
		if _, err := LoadFromLookup(mapLookup(env)); err == nil {
			t.Fatalf("expected BROWSER_CPUS=%q to fail validation", bad)
		}
	}
}

func TestBrowserMemLimitZeroDisablesLimit(t *testing.T) {
	for _, raw := range []string{"0", "0m", "0g", "none", "OFF", "unlimited"} {
		env := validBaseEnv()
		env["BROWSER_MEM_LIMIT"] = raw
		cfg, err := LoadFromLookup(mapLookup(env))
		if err != nil {
			t.Fatalf("BROWSER_MEM_LIMIT=%q expected valid, got error: %v", raw, err)
		}
		if cfg.BrowserTemplate.MemLimitBytes != 0 {
			t.Fatalf("BROWSER_MEM_LIMIT=%q got MemLimitBytes=%d, want 0", raw, cfg.BrowserTemplate.MemLimitBytes)
		}
	}

	// Negative memory limit and zero SHM size must still fail validation.
	for _, tc := range []struct{ key, val string }{
		{"BROWSER_MEM_LIMIT", "-1g"},
		{"BROWSER_MEM_LIMIT", "not-a-size"},
		{"BROWSER_SHM_SIZE", "0"},
	} {
		env := validBaseEnv()
		env[tc.key] = tc.val
		if _, err := LoadFromLookup(mapLookup(env)); err == nil {
			t.Fatalf("expected %s=%q to fail validation", tc.key, tc.val)
		}
	}
}
