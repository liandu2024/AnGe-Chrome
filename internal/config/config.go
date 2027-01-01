package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"ange-chrome/internal/cdp"
)

const (
	DriverSelkies = "selkies"
	DriverKasmVNC = "kasmvnc"

	UIModeStandard  = "standard"
	UIModeImmersive = "immersive"

	DefaultDataDir             = "/data"
	DefaultFontsDir            = "/fonts"
	DefaultBundledFontsDir     = "/builtin-fonts"
	MinSecretLength            = 32
	DefaultProbeMaxConcurrency = 2
	MaxProbeConcurrencyLimit   = 32

	DefaultMaxActiveBrowsers = 2
	MaxActiveBrowsersLimit   = 16
	DefaultCDPProxyPort      = 9223
	DefaultAppLauncherPort   = 9224
)

var containerNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// BrowserTemplateConfig holds container image, resource limits, and runtime environment defaults
// injected when dynamically creating per-user browser containers in PoolManager.
type BrowserTemplateConfig struct {
	Image                       string
	ShmSizeBytes                int64
	MemLimitBytes               int64
	NanoCPUs                    int64
	PUID                        string
	PGID                        string
	TZ                          string
	Lang                        string
	UIFontSize                  string
	ExtraChromeFlags            string
	DockerMods                  string
	InstallPackages             string
	SelkiesFramerate            string
	SelkiesUseCSSScaling        string
	SelkiesVideoFullcolor       string
	SelkiesVideoCRF             string
	SelkiesVideoPaintoverCRF    string
	SelkiesUsePaintOverQuality  string
	SelkiesVideoBitrate         string
	SelkiesAudioOnStart         string
	SelkiesAudioFrameDurationMs string
	SelkiesAudioRedundancy      string
	SelkiesJPEGQuality          string
	SelkiesPaintOverJPEGQuality string
	SelkiesCPUEncodeThreading   string
	SelkiesUITitle              string
}

// DefaultBrowserTemplateConfig returns production defaults aligned with deploy/docker-compose.yml.
func DefaultBrowserTemplateConfig() BrowserTemplateConfig {
	return BrowserTemplateConfig{
		Image:                       "lscr.io/linuxserver/chrome:latest",
		ShmSizeBytes:                1024 * 1024 * 1024,     // 1 GiB
		MemLimitBytes:               2 * 1024 * 1024 * 1024, // 2 GiB
		NanoCPUs:                    2_000_000_000,          // 2.0 CPUs
		PUID:                        "1000",
		PGID:                        "1000",
		TZ:                          "Asia/Shanghai",
		Lang:                        "zh_CN:zh",
		UIFontSize:                  "9",
		SelkiesFramerate:            "30,8-60",
		SelkiesUseCSSScaling:        "false",
		SelkiesVideoFullcolor:       "false",
		SelkiesVideoCRF:             "22,5-50",
		SelkiesVideoPaintoverCRF:    "14,5-50",
		SelkiesUsePaintOverQuality:  "true",
		SelkiesVideoBitrate:         "15000,100-1000000",
		SelkiesAudioOnStart:         "true",
		SelkiesAudioFrameDurationMs: "10",
		SelkiesAudioRedundancy:      "false",
		SelkiesJPEGQuality:          "90,1-100",
		SelkiesPaintOverJPEGQuality: "98,1-100",
		SelkiesCPUEncodeThreading:   "true",
		SelkiesUITitle:              "AnGe-Chrome",
	}
}

// Config holds all runtime configuration loaded from ANGE_CHROME_* environment variables.
type Config struct {
	Listen                 string
	TLSListen              string
	TLSCert                string
	TLSKey                 string
	TLSHosts               []string
	PublicURL              string
	DataDir                string
	FontsDir               string
	BundledFontsDir        string
	ChromePolicyDir        string
	InitScriptsDir         string
	Stateless              bool
	Driver                 string
	DockerAddr             string
	DockerAPIVersion       string
	TargetContainer        string
	GatewayContainer       string
	UpstreamAddr           string
	UpstreamUser           string
	UpstreamPass           string
	CDPAddr                string
	CDPProxyPort           int
	AppLauncherPort        int
	AppLauncherToken       string
	PoolEnabled            bool
	PoolNetwork            string
	MaxActiveBrowsers      int
	DefaultUIMode          string
	HostDataDir            string
	HostFontsDir           string
	HostInitDir            string
	HostPolicyDir          string
	BrowserTemplate        BrowserTemplateConfig
	IdleTimeout            time.Duration
	DisconnectGrace        time.Duration
	StopTimeout            time.Duration
	WakingTimeout          time.Duration
	SessionTTL             time.Duration
	KeepAliveMaxMin        int
	AllowPrivateURLs       bool
	AllowedProbeProxies    []string
	ProbeMaxConcurrency    int
	TrustProxy             bool
	InsecureCookie         bool
	APISecret              string
	SessionSecret          string
	StandalonePasswordHash string
}

// LoadFromEnv parses and validates configuration from process environment variables.
func LoadFromEnv() (*Config, error) {
	return LoadFromLookup(os.LookupEnv)
}

// LoadFromLookup parses and validates configuration using the supplied lookup function.
func LoadFromLookup(lookup func(string) (string, bool)) (*Config, error) {
	getStr := func(key, def string) string {
		if v, ok := lookup("ANGE_CHROME_" + key); ok {
			trimmed := strings.TrimSpace(v)
			if trimmed != "" {
				return trimmed
			}
		}
		return def
	}
	getRawEnv := func(key, def string) string {
		if v, ok := lookup(key); ok {
			trimmed := strings.TrimSpace(v)
			if trimmed != "" {
				return trimmed
			}
		}
		return def
	}

	driver := strings.ToLower(getStr("DRIVER", DriverSelkies))
	if driver != DriverSelkies && driver != DriverKasmVNC {
		return nil, fmt.Errorf("invalid ANGE_CHROME_DRIVER %q: must be %q or %q", driver, DriverSelkies, DriverKasmVNC)
	}

	defaultUpstream := "127.0.0.1:3000"
	if driver == DriverKasmVNC {
		defaultUpstream = "127.0.0.1:6901"
	}

	tpl := DefaultBrowserTemplateConfig()
	tpl.Image = getRawEnv("BROWSER_IMAGE", tpl.Image)
	tpl.PUID = getRawEnv("PUID", tpl.PUID)
	tpl.PGID = getRawEnv("PGID", tpl.PGID)
	tpl.TZ = getRawEnv("TZ", tpl.TZ)
	tpl.Lang = getRawEnv("BROWSER_LANG", tpl.Lang)
	tpl.UIFontSize = getRawEnv("BROWSER_UI_FONT_SIZE", tpl.UIFontSize)
	if v, ok := lookup("EXTRA_CHROME_FLAGS"); ok {
		tpl.ExtraChromeFlags = strings.TrimSpace(v)
	}
	if v, ok := lookup("BROWSER_DOCKER_MODS"); ok {
		tpl.DockerMods = strings.TrimSpace(v)
	}
	if v, ok := lookup("BROWSER_INSTALL_PACKAGES"); ok {
		tpl.InstallPackages = strings.TrimSpace(v)
	}
	tpl.SelkiesFramerate = getRawEnv("SELKIES_FRAMERATE", tpl.SelkiesFramerate)
	tpl.SelkiesUseCSSScaling = getRawEnv("SELKIES_USE_CSS_SCALING", tpl.SelkiesUseCSSScaling)
	tpl.SelkiesVideoFullcolor = getRawEnv("SELKIES_VIDEO_FULLCOLOR", tpl.SelkiesVideoFullcolor)
	tpl.SelkiesVideoCRF = getRawEnv("SELKIES_VIDEO_CRF", tpl.SelkiesVideoCRF)
	tpl.SelkiesVideoPaintoverCRF = getRawEnv("SELKIES_VIDEO_PAINTOVER_CRF", tpl.SelkiesVideoPaintoverCRF)
	tpl.SelkiesUsePaintOverQuality = getRawEnv("SELKIES_USE_PAINT_OVER_QUALITY", tpl.SelkiesUsePaintOverQuality)
	tpl.SelkiesVideoBitrate = getRawEnv("SELKIES_VIDEO_BITRATE", tpl.SelkiesVideoBitrate)
	tpl.SelkiesAudioOnStart = getRawEnv("SELKIES_AUDIO_ON_START", tpl.SelkiesAudioOnStart)
	tpl.SelkiesAudioFrameDurationMs = getRawEnv("SELKIES_AUDIO_FRAME_DURATION_MS", tpl.SelkiesAudioFrameDurationMs)
	tpl.SelkiesAudioRedundancy = getRawEnv("SELKIES_AUDIO_REDUNDANCY", tpl.SelkiesAudioRedundancy)
	tpl.SelkiesJPEGQuality = getRawEnv("SELKIES_JPEG_QUALITY", tpl.SelkiesJPEGQuality)
	tpl.SelkiesPaintOverJPEGQuality = getRawEnv("SELKIES_PAINT_OVER_JPEG_QUALITY", tpl.SelkiesPaintOverJPEGQuality)
	tpl.SelkiesCPUEncodeThreading = getRawEnv("SELKIES_CPU_ENCODE_THREADING", tpl.SelkiesCPUEncodeThreading)
	tpl.SelkiesUITitle = getRawEnv("SELKIES_UI_TITLE", tpl.SelkiesUITitle)

	if rawShm := getRawEnv("BROWSER_SHM_SIZE", ""); rawShm != "" {
		shmBytes, err := ParseByteSize(rawShm)
		if err != nil {
			return nil, fmt.Errorf("invalid BROWSER_SHM_SIZE %q: %w", rawShm, err)
		}
		tpl.ShmSizeBytes = shmBytes
	}
	if rawMem := getRawEnv("BROWSER_MEM_LIMIT", ""); rawMem != "" {
		memBytes, err := ParseOptionalByteSize(rawMem)
		if err != nil {
			return nil, fmt.Errorf("invalid BROWSER_MEM_LIMIT %q: %w", rawMem, err)
		}
		tpl.MemLimitBytes = memBytes
	}
	if rawCPUs := getRawEnv("BROWSER_CPUS", ""); rawCPUs != "" {
		nanoCPUs, err := ParseNanoCPUs(rawCPUs)
		if err != nil {
			return nil, fmt.Errorf("invalid BROWSER_CPUS %q: %w", rawCPUs, err)
		}
		tpl.NanoCPUs = nanoCPUs
	}

	// An explicit empty value opts a native gateway out of Docker mount
	// discovery. An unset value keeps the normal Compose gateway name.
	gatewayContainer, set := lookup("ANGE_CHROME_GATEWAY_CONTAINER")
	if !set {
		gatewayContainer = "ange-chrome-gateway"
	}
	cfg := &Config{
		Listen:              getStr("LISTEN", ":8080"),
		TLSListen:           getStr("TLS_LISTEN", ""),
		TLSCert:             getStr("TLS_CERT", ""),
		TLSKey:              getStr("TLS_KEY", ""),
		TLSHosts:            parseCSV(getStr("TLS_HOSTS", "")),
		PublicURL:           strings.TrimRight(getStr("PUBLIC_URL", ""), "/"),
		DataDir:             getStr("DATA_DIR", DefaultDataDir),
		FontsDir:            getStr("FONTS_DIR", DefaultFontsDir),
		BundledFontsDir:     getStr("BUNDLED_FONTS_DIR", DefaultBundledFontsDir),
		ChromePolicyDir:     getStr("POLICY_DIR", ""),
		InitScriptsDir:      getStr("INIT_DIR", "/init-scripts"),
		Stateless:           false,
		Driver:              driver,
		DockerAddr:          getStr("DOCKER_ADDR", "socket-proxy:2375"),
		DockerAPIVersion:    getStr("DOCKER_API_VERSION", "v1.45"),
		TargetContainer:     getStr("TARGET_CONTAINER", "ange-chrome-browser"),
		GatewayContainer:    strings.TrimSpace(gatewayContainer),
		UpstreamAddr:        getStr("UPSTREAM_ADDR", defaultUpstream),
		UpstreamUser:        getStr("UPSTREAM_USER", "ange"),
		CDPAddr:             getStr("CDP_ADDR", "127.0.0.1:9222"),
		CDPProxyPort:        DefaultCDPProxyPort,
		AppLauncherPort:     DefaultAppLauncherPort,
		PoolEnabled:         true,
		PoolNetwork:         getStr("POOL_NETWORK", "ange-chrome-net"),
		MaxActiveBrowsers:   DefaultMaxActiveBrowsers,
		DefaultUIMode:       strings.ToLower(getStr("DEFAULT_UI_MODE", UIModeImmersive)),
		HostDataDir:         getStr("HOST_DATA_DIR", ""),
		HostFontsDir:        getStr("HOST_FONTS_DIR", ""),
		HostInitDir:         getStr("HOST_INIT_DIR", ""),
		HostPolicyDir:       getStr("HOST_POLICY_DIR", ""),
		BrowserTemplate:     tpl,
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     120 * time.Second,
		StopTimeout:         20 * time.Second,
		WakingTimeout:       45 * time.Second,
		SessionTTL:          12 * time.Hour,
		KeepAliveMaxMin:     360,
		AllowPrivateURLs:    true,
		AllowedProbeProxies: parseCSV(getStr("ALLOWED_PROBE_PROXIES", "")),
		ProbeMaxConcurrency: DefaultProbeMaxConcurrency,
		TrustProxy:          true,
		InsecureCookie:      false,
	}

	if v, ok := lookup("ANGE_CHROME_UPSTREAM_PASS"); ok {
		cfg.UpstreamPass = v
	}
	if v, ok := lookup("ANGE_CHROME_APP_LAUNCHER_TOKEN"); ok {
		cfg.AppLauncherToken = strings.TrimSpace(v)
	}
	if v, ok := lookup("ANGE_CHROME_API_SECRET"); ok {
		cfg.APISecret = strings.TrimSpace(v)
	}
	if v, ok := lookup("ANGE_CHROME_SESSION_SECRET"); ok {
		cfg.SessionSecret = strings.TrimSpace(v)
	}
	if v, ok := lookup("ANGE_CHROME_STANDALONE_PASSWORD_HASH"); ok {
		cfg.StandalonePasswordHash = strings.TrimSpace(v)
	}

	var err error
	if cfg.Stateless, err = parseBool(lookup, "STATELESS", cfg.Stateless); err != nil {
		return nil, err
	}
	if cfg.PoolEnabled, err = parseBool(lookup, "POOL_ENABLED", cfg.PoolEnabled); err != nil {
		return nil, err
	}
	if cfg.MaxActiveBrowsers, err = parsePositiveInt(lookup, "MAX_ACTIVE_BROWSERS", cfg.MaxActiveBrowsers); err != nil {
		return nil, err
	}
	if cfg.CDPProxyPort, err = parsePositiveInt(lookup, "CDP_PROXY_PORT", cfg.CDPProxyPort); err != nil {
		return nil, err
	}
	if cfg.AppLauncherPort, err = parsePositiveInt(lookup, "APP_LAUNCHER_PORT", cfg.AppLauncherPort); err != nil {
		return nil, err
	}
	if cfg.IdleTimeout, err = parseDuration(lookup, "IDLE_TIMEOUT", cfg.IdleTimeout, true); err != nil {
		return nil, err
	}
	if cfg.DisconnectGrace, err = parseDuration(lookup, "DISCONNECT_GRACE", cfg.DisconnectGrace, true); err != nil {
		return nil, err
	}
	if cfg.StopTimeout, err = parseDuration(lookup, "STOP_TIMEOUT", cfg.StopTimeout, false); err != nil {
		return nil, err
	}
	if cfg.WakingTimeout, err = parseDuration(lookup, "WAKING_TIMEOUT", cfg.WakingTimeout, false); err != nil {
		return nil, err
	}
	if cfg.SessionTTL, err = parseDuration(lookup, "SESSION_TTL", cfg.SessionTTL, false); err != nil {
		return nil, err
	}
	if cfg.KeepAliveMaxMin, err = parsePositiveInt(lookup, "KEEPALIVE_MAX_MIN", cfg.KeepAliveMaxMin); err != nil {
		return nil, err
	}
	if cfg.AllowPrivateURLs, err = parseBool(lookup, "ALLOW_PRIVATE_URLS", cfg.AllowPrivateURLs); err != nil {
		return nil, err
	}
	if cfg.ProbeMaxConcurrency, err = parsePositiveInt(lookup, "PROBE_MAX_CONCURRENCY", cfg.ProbeMaxConcurrency); err != nil {
		return nil, err
	}
	if cfg.TrustProxy, err = parseBool(lookup, "TRUST_PROXY", cfg.TrustProxy); err != nil {
		return nil, err
	}
	if cfg.InsecureCookie, err = parseBool(lookup, "INSECURE_COOKIE", cfg.InsecureCookie); err != nil {
		return nil, err
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate checks mandatory security and structural invariants.
func (c *Config) Validate() error {
	if c.Stateless {
		if len(c.APISecret) < MinSecretLength {
			return fmt.Errorf("ANGE_CHROME_API_SECRET is required in stateless mode and must be at least %d bytes (got %d)", MinSecretLength, len(c.APISecret))
		}
		if len(c.SessionSecret) < MinSecretLength {
			return fmt.Errorf("ANGE_CHROME_SESSION_SECRET is required in stateless mode and must be at least %d bytes (got %d)", MinSecretLength, len(c.SessionSecret))
		}
	} else {
		if strings.TrimSpace(c.DataDir) == "" {
			return errors.New("ANGE_CHROME_DATA_DIR must not be empty when ANGE_CHROME_STATELESS is false")
		}
		if c.APISecret != "" && len(c.APISecret) < MinSecretLength {
			return fmt.Errorf("ANGE_CHROME_API_SECRET must be empty or at least %d bytes (got %d)", MinSecretLength, len(c.APISecret))
		}
		if c.SessionSecret != "" && len(c.SessionSecret) < MinSecretLength {
			return fmt.Errorf("ANGE_CHROME_SESSION_SECRET must be empty or at least %d bytes (got %d)", MinSecretLength, len(c.SessionSecret))
		}
	}
	if c.Listen == "" {
		return errors.New("ANGE_CHROME_LISTEN must not be empty")
	}
	if (c.TLSCert != "") != (c.TLSKey != "") {
		return errors.New("ANGE_CHROME_TLS_CERT and ANGE_CHROME_TLS_KEY must be both set or both empty")
	}
	if c.Driver != DriverSelkies && c.Driver != DriverKasmVNC {
		return fmt.Errorf("invalid ANGE_CHROME_DRIVER %q", c.Driver)
	}
	if !containerNamePattern.MatchString(c.TargetContainer) {
		return fmt.Errorf("invalid ANGE_CHROME_TARGET_CONTAINER %q", c.TargetContainer)
	}
	if c.GatewayContainer != "" && !containerNamePattern.MatchString(c.GatewayContainer) {
		return fmt.Errorf("invalid ANGE_CHROME_GATEWAY_CONTAINER %q", c.GatewayContainer)
	}
	if c.PoolEnabled && strings.TrimSpace(c.PoolNetwork) == "" {
		return errors.New("ANGE_CHROME_POOL_NETWORK must not be empty when ANGE_CHROME_POOL_ENABLED is true")
	}
	if c.MaxActiveBrowsers != 0 && (c.MaxActiveBrowsers < 1 || c.MaxActiveBrowsers > MaxActiveBrowsersLimit) {
		return fmt.Errorf("ANGE_CHROME_MAX_ACTIVE_BROWSERS must be between 1 and %d", MaxActiveBrowsersLimit)
	}
	if c.DefaultUIMode != "" && c.DefaultUIMode != UIModeStandard && c.DefaultUIMode != UIModeImmersive {
		return fmt.Errorf("invalid ANGE_CHROME_DEFAULT_UI_MODE %q: must be %q or %q", c.DefaultUIMode, UIModeStandard, UIModeImmersive)
	}
	if c.DockerAddr == "" {
		return errors.New("ANGE_CHROME_DOCKER_ADDR must not be empty")
	}
	if c.UpstreamAddr == "" {
		return errors.New("ANGE_CHROME_UPSTREAM_ADDR must not be empty")
	}
	if c.CDPAddr == "" {
		return errors.New("ANGE_CHROME_CDP_ADDR must not be empty")
	}
	if c.PublicURL != "" {
		u, err := url.Parse(c.PublicURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("invalid ANGE_CHROME_PUBLIC_URL %q: must be http(s)://host", c.PublicURL)
		}
	}
	if c.IdleTimeout < 0 {
		return errors.New("ANGE_CHROME_IDLE_TIMEOUT must be >= 0")
	}
	if c.DisconnectGrace < 0 {
		return errors.New("ANGE_CHROME_DISCONNECT_GRACE must be >= 0")
	}
	if c.StopTimeout <= 0 {
		return errors.New("ANGE_CHROME_STOP_TIMEOUT must be > 0")
	}
	if c.WakingTimeout <= 0 {
		return errors.New("ANGE_CHROME_WAKING_TIMEOUT must be > 0")
	}
	if c.SessionTTL < time.Second {
		return errors.New("ANGE_CHROME_SESSION_TTL must be at least 1s")
	}
	if c.KeepAliveMaxMin <= 0 {
		return errors.New("ANGE_CHROME_KEEPALIVE_MAX_MIN must be > 0")
	}
	if c.ProbeMaxConcurrency <= 0 || c.ProbeMaxConcurrency > MaxProbeConcurrencyLimit {
		return fmt.Errorf("ANGE_CHROME_PROBE_MAX_CONCURRENCY must be between 1 and %d", MaxProbeConcurrencyLimit)
	}
	if err := cdp.ValidateProbeProxyAllowlist(c.AllowedProbeProxies); err != nil {
		return fmt.Errorf("invalid ANGE_CHROME_ALLOWED_PROBE_PROXIES: %w", err)
	}
	if c.StandalonePasswordHash != "" {
		if err := ValidatePBKDF2HashFormat(c.StandalonePasswordHash); err != nil {
			return fmt.Errorf("invalid ANGE_CHROME_STANDALONE_PASSWORD_HASH: %w", err)
		}
	}
	return nil
}

// ParseByteSize parses human-readable Docker byte sizes such as "1gb", "2g", "512m", "64k", or plain integer bytes.
func ParseByteSize(raw string) (int64, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return 0, errors.New("empty size")
	}
	var mult int64 = 1
	for _, unit := range []struct {
		suffix string
		scale  int64
	}{
		{"gib", 1 << 30}, {"gb", 1 << 30}, {"g", 1 << 30},
		{"mib", 1 << 20}, {"mb", 1 << 20}, {"m", 1 << 20},
		{"kib", 1 << 10}, {"kb", 1 << 10}, {"k", 1 << 10}, {"b", 1},
	} {
		if n, ok := strings.CutSuffix(s, unit.suffix); ok {
			s, mult = strings.TrimSpace(n), unit.scale
			break
		}
	}
	// Preserve exact integer limits, including values larger than 2^53.
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n <= 0 || n > math.MaxInt64/mult {
			return 0, fmt.Errorf("invalid byte size %q", raw)
		}
		return n * mult, nil
	}
	val, err := strconv.ParseFloat(s, 64)
	size := math.Round(val * float64(mult))
	if err != nil || math.IsNaN(size) || size < 1 || size >= 1<<63 {
		return 0, fmt.Errorf("invalid byte size %q", raw)
	}
	return int64(size), nil
}

// ParseOptionalByteSize parses a Docker byte size like ParseByteSize while also allowing explicit zero
// ("0", "0m", "0g", "none", "off", "unlimited") to disable an optional memory quota.
func ParseOptionalByteSize(raw string) (int64, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "0", "0b", "0k", "0kb", "0kib", "0m", "0mb", "0mib", "0g", "0gb", "0gib", "none", "off", "unlimited":
		return 0, nil
	}
	return ParseByteSize(raw)
}

// ParseNanoCPUs parses fractional CPU strings (e.g. "2.0", "3.5") into Docker NanoCPUs (1e9 per core).
// Explicit zero ("0", "none", "off", "unlimited") disables the CPU quota so hosts without kernel CFS bandwidth support can opt out.
func ParseNanoCPUs(raw string) (int64, error) {
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "0", "0.0", "none", "off", "unlimited":
		return 0, nil
	}
	val, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || val < 0 || val > 256 || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, fmt.Errorf("invalid CPU limit %q", raw)
	}
	if val == 0 {
		return 0, nil
	}
	nano := int64(math.Round(val * 1e9))
	if nano == 0 {
		return 0, fmt.Errorf("CPU limit %q rounds to zero", raw)
	}
	return nano, nil
}

// ValidatePBKDF2HashFormat verifies pbkdf2_sha256$<iter>$<salt_b64>$<hash_b64>.
func ValidatePBKDF2HashFormat(encoded string) error {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2_sha256" {
		return errors.New("expected format pbkdf2_sha256$<iterations>$<salt_b64>$<hash_b64>")
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 10000 || iter > 10_000_000 {
		return errors.New("iterations must be an integer between 10000 and 10000000")
	}
	salt, err := decodeBase64Flexible(parts[2])
	if err != nil || len(salt) < 8 {
		return errors.New("salt must be valid base64 of at least 8 bytes")
	}
	sum, err := decodeBase64Flexible(parts[3])
	if err != nil || len(sum) < 16 {
		return errors.New("hash must be valid base64 of at least 16 bytes")
	}
	return nil
}

func decodeBase64Flexible(s string) ([]byte, error) {
	if b, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "=")); err == nil {
		return b, nil
	}
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

func parseDuration(lookup func(string) (string, bool), key string, def time.Duration, allowZero bool) (time.Duration, error) {
	raw, ok := lookup("ANGE_CHROME_" + key)
	if !ok || strings.TrimSpace(raw) == "" {
		return def, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("invalid ANGE_CHROME_%s %q: %w", key, raw, err)
	}
	if allowZero {
		if d < 0 {
			return 0, fmt.Errorf("ANGE_CHROME_%s must be >= 0", key)
		}
	} else if d <= 0 {
		return 0, fmt.Errorf("ANGE_CHROME_%s must be > 0", key)
	}
	return d, nil
}

func parsePositiveInt(lookup func(string) (string, bool), key string, def int) (int, error) {
	raw, ok := lookup("ANGE_CHROME_" + key)
	if !ok || strings.TrimSpace(raw) == "" {
		return def, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("ANGE_CHROME_%s must be a positive integer (got %q)", key, raw)
	}
	return n, nil
}

func parseBool(lookup func(string) (string, bool), key string, def bool) (bool, error) {
	raw, ok := lookup("ANGE_CHROME_" + key)
	if !ok || strings.TrimSpace(raw) == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, fmt.Errorf("invalid boolean ANGE_CHROME_%s %q: %w", key, raw, err)
	}
	return b, nil
}

func parseCSV(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// EffectiveFontsDir returns the same mount or fallback directory for both
// startup synchronization and admin font operations.
func (cfg *Config) EffectiveFontsDir() string {
	if cfg == nil {
		return ""
	}
	raw := strings.TrimSpace(cfg.FontsDir)
	if raw != "" && raw != DefaultFontsDir {
		return raw
	}
	if raw == DefaultFontsDir {
		if fi, err := os.Stat(raw); err == nil && fi.IsDir() {
			return raw
		}
	}
	if dataDir := strings.TrimSpace(cfg.DataDir); dataDir != "" {
		return filepath.Join(dataDir, "fonts")
	}
	return raw
}
