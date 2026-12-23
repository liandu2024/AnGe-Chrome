package cdp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

const MaxTargetURLLength = 4096

var (
	// ErrInvalidProbeProxy indicates a syntactically invalid or unsafe proxyServer parameter.
	ErrInvalidProbeProxy = errors.New("invalid probe proxyServer")
	// ErrProbeProxyNotAllowed indicates proxyServer is disallowed by ANGE_CHROME_ALLOWED_PROBE_PROXIES.
	ErrProbeProxyNotAllowed = errors.New("probe proxyServer is not allowed by policy")
)

// HostResolver resolves a hostname into IP addresses when optional DNS checking is configured.
type HostResolver func(ctx context.Context, host string) ([]netip.Addr, error)

var (
	cloudMetaIPv4Prefix = netip.MustParsePrefix("169.254.0.0/16")
	cloudMetaIPv6Link   = netip.MustParsePrefix("fe80::/10")
	awsIMDSv6Addr       = netip.MustParseAddr("fd00:ec2::254")
	aliyunMetaAddr      = netip.MustParseAddr("100.100.100.200")
	thisNetworkV4Prefix = netip.MustParsePrefix("0.0.0.0/8")
	cgnatPrefix         = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkPrefix     = netip.MustParsePrefix("198.18.0.0/15")

	gcpMetaHost = strings.Join([]string{"metadata", "google", "internal"}, ".")
)

// ValidateTargetURL validates a target navigation URL against scheme, length, control-char,
// cloud-metadata, and private-network SSRF rules without blocking on external DNS.
func ValidateTargetURL(rawURL string, allowPrivate bool) (string, error) {
	return ValidateTargetURLWithResolver(context.Background(), rawURL, allowPrivate, nil)
}

// ValidateTargetURLWithResolver validates rawURL and optionally checks resolved IPs via resolver.
func ValidateTargetURLWithResolver(ctx context.Context, rawURL string, allowPrivate bool, resolver HostResolver) (string, error) {
	if rawURL == "" {
		return "", errors.New("target URL must not be empty")
	}
	if len(rawURL) > MaxTargetURLLength {
		return "", fmt.Errorf("target URL exceeds maximum length of %d bytes", MaxTargetURLLength)
	}
	for i := 0; i < len(rawURL); i++ {
		b := rawURL[i]
		if b <= 0x1F || b == 0x7F {
			return "", errors.New("target URL contains forbidden control characters")
		}
	}

	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", errors.New("target URL must not be blank")
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid target URL: %w", err)
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported URL scheme %q: only http and https are permitted", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("target URL must include a valid host")
	}
	if portStr := u.Port(); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("invalid port %q in target URL", portStr)
		}
	}

	rawHost := u.Hostname()
	if rawHost == "" {
		return "", errors.New("target URL host must not be empty")
	}
	if strings.Contains(rawHost, "%") {
		return "", errors.New("IPv6 zone identifiers are not permitted in target URL")
	}

	hostLower := strings.TrimSuffix(strings.ToLower(rawHost), ".")
	if hostLower == "" {
		return "", errors.New("target URL host must not be empty")
	}

	if isCloudMetadataHostname(hostLower) {
		return "", fmt.Errorf("access to cloud metadata host %q is permanently blocked", hostLower)
	}

	if addr, isIP, err := parseCanonicalOrLegacyIP(hostLower); err != nil {
		return "", err
	} else if isIP {
		if err := checkIPAllowed(addr, allowPrivate); err != nil {
			return "", err
		}
		return u.String(), nil
	}

	if !allowPrivate && isPrivateHostname(hostLower) {
		return "", fmt.Errorf("private or local hostname %q is blocked by policy", hostLower)
	}

	if resolver != nil {
		addrs, err := resolver(ctx, hostLower)
		if err != nil {
			return "", fmt.Errorf("failed to resolve host %q: %w", hostLower, err)
		}
		if len(addrs) == 0 {
			return "", fmt.Errorf("host %q resolved to zero addresses", hostLower)
		}
		for _, a := range addrs {
			if err := checkIPAllowed(a, allowPrivate); err != nil {
				return "", fmt.Errorf("host %q resolved to blocked address: %w", hostLower, err)
			}
		}
	}

	return u.String(), nil
}

// ValidateProbeProxyAllowlist verifies that every entry in ANGE_CHROME_ALLOWED_PROBE_PROXIES is well-formed.
// Supported entry formats: "*", CIDR (e.g. "192.168.1.0/24"), IP (e.g. "127.0.0.1"),
// host:port (e.g. "127.0.0.1:7890" or "openbox.lan:7890"), or hostname / "*.domain".
func ValidateProbeProxyAllowlist(entries []string) error {
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if _, err := parseProxyAllowRule(entry); err != nil {
			return fmt.Errorf("invalid probe proxy allowlist entry %q: %w", raw, err)
		}
	}
	return nil
}

// ValidateProbeProxyServer validates an optional single-hop proxyServer URL (http, https, socks5, socks4)
// and enforces matching against allowlist (empty allowlist denies all dynamic proxyServer values).
func ValidateProbeProxyServer(rawProxy string, allowlist []string) (string, error) {
	if rawProxy == "" {
		return "", nil
	}
	if len(rawProxy) > 512 {
		return "", fmt.Errorf("%w: exceeds maximum length", ErrInvalidProbeProxy)
	}
	for i := 0; i < len(rawProxy); i++ {
		b := rawProxy[i]
		if b <= 0x1F || b == 0x7F {
			return "", fmt.Errorf("%w: contains forbidden control characters", ErrInvalidProbeProxy)
		}
	}
	trimmed := strings.TrimSpace(rawProxy)
	if trimmed == "" {
		return "", nil
	}
	// Block Chromium multi-proxy list separators or whitespace injection.
	if strings.ContainsAny(trimmed, " \t;,") {
		return "", fmt.Errorf("%w: multiple proxy rules or whitespace are not permitted", ErrInvalidProbeProxy)
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidProbeProxy, err)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "socks5", "socks4":
	default:
		return "", fmt.Errorf("%w: unsupported scheme %q (allowed: http, https, socks5, socks4)", ErrInvalidProbeProxy, u.Scheme)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: embedded credentials are not permitted in proxyServer", ErrInvalidProbeProxy)
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%w: path, query, and fragment are not permitted in proxyServer", ErrInvalidProbeProxy)
	}

	rawHost := u.Hostname()
	portStr := u.Port()
	if rawHost == "" || portStr == "" {
		return "", fmt.Errorf("%w: proxyServer must specify explicit host:port", ErrInvalidProbeProxy)
	}
	if strings.Contains(rawHost, "%") {
		return "", fmt.Errorf("%w: IPv6 zone identifiers are not permitted", ErrInvalidProbeProxy)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("%w: invalid port %q", ErrInvalidProbeProxy, portStr)
	}

	hostLower := strings.TrimSuffix(strings.ToLower(rawHost), ".")
	if hostLower == "" {
		return "", fmt.Errorf("%w: empty proxy host", ErrInvalidProbeProxy)
	}
	if isCloudMetadataHostname(hostLower) {
		return "", fmt.Errorf("%w: cloud metadata host %q is permanently blocked", ErrInvalidProbeProxy, hostLower)
	}

	addr, isIP, err := parseCanonicalOrLegacyIP(hostLower)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidProbeProxy, err)
	}
	if isIP {
		// Always block cloud metadata, link-local, unspecified, and multicast IPs even if allowlist is "*".
		if err := checkIPAllowed(addr, true); err != nil {
			return "", fmt.Errorf("%w: %v", ErrInvalidProbeProxy, err)
		}
		hostLower = addr.String()
	}

	if len(allowlist) == 0 {
		return "", fmt.Errorf("%w: dynamic proxyServer is disabled (configure ANGE_CHROME_ALLOWED_PROBE_PROXIES to enable)", ErrProbeProxyNotAllowed)
	}

	matched := false
	for _, rawEntry := range allowlist {
		entry := strings.TrimSpace(rawEntry)
		if entry == "" {
			continue
		}
		rule, err := parseProxyAllowRule(entry)
		if err != nil {
			continue
		}
		if rule.matches(hostLower, addr, isIP, port) {
			matched = true
			break
		}
	}
	if !matched {
		return "", fmt.Errorf("%w: proxy target %s is not in ANGE_CHROME_ALLOWED_PROBE_PROXIES", ErrProbeProxyNotAllowed, net.JoinHostPort(hostLower, strconv.Itoa(port)))
	}

	return scheme + "://" + net.JoinHostPort(hostLower, strconv.Itoa(port)), nil
}

// ValidateWorkspaceUpstreamProxy validates an upstream workspace proxy URL (socks5 or http, with optional user:pass),
// enforces cloud-metadata and allowlist policies, and returns the parsed canonical *url.URL (preserving credentials)
// alongside a credential-redacted canonical "scheme://host:port" string safe for logs and API responses.
func ValidateWorkspaceUpstreamProxy(rawProxy string, allowlist []string) (*url.URL, string, error) {
	if rawProxy == "" {
		return nil, "", fmt.Errorf("%w: proxyServer must not be empty", ErrInvalidProbeProxy)
	}
	if len(rawProxy) > 512 {
		return nil, "", fmt.Errorf("%w: exceeds maximum length", ErrInvalidProbeProxy)
	}
	for i := 0; i < len(rawProxy); i++ {
		b := rawProxy[i]
		if b <= 0x1F || b == 0x7F {
			return nil, "", fmt.Errorf("%w: contains forbidden control characters", ErrInvalidProbeProxy)
		}
	}
	trimmed := strings.TrimSpace(rawProxy)
	if trimmed == "" {
		return nil, "", fmt.Errorf("%w: proxyServer must not be blank", ErrInvalidProbeProxy)
	}
	if strings.ContainsAny(trimmed, " \t;,") {
		return nil, "", fmt.Errorf("%w: multiple proxy rules or whitespace are not permitted", ErrInvalidProbeProxy)
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrInvalidProbeProxy, err)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "socks5", "http":
	default:
		return nil, "", fmt.Errorf("%w: unsupported workspace proxy scheme %q (allowed: socks5, http)", ErrInvalidProbeProxy, u.Scheme)
	}
	if u.User != nil {
		username := u.User.Username()
		password, _ := u.User.Password()
		if username == "" {
			return nil, "", fmt.Errorf("%w: proxyServer username must not be empty when credentials are provided", ErrInvalidProbeProxy)
		}
		if scheme == "socks5" && (len(username) > 255 || len(password) > 255) {
			return nil, "", fmt.Errorf("%w: SOCKS5 RFC 1929 credentials must not exceed 255 bytes", ErrInvalidProbeProxy)
		}
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, "", fmt.Errorf("%w: path, query, and fragment are not permitted in proxyServer", ErrInvalidProbeProxy)
	}

	rawHost := u.Hostname()
	portStr := u.Port()
	if rawHost == "" || portStr == "" {
		return nil, "", fmt.Errorf("%w: proxyServer must specify explicit host:port", ErrInvalidProbeProxy)
	}
	if strings.Contains(rawHost, "%") {
		return nil, "", fmt.Errorf("%w: IPv6 zone identifiers are not permitted", ErrInvalidProbeProxy)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return nil, "", fmt.Errorf("%w: invalid port %q", ErrInvalidProbeProxy, portStr)
	}

	hostLower := strings.TrimSuffix(strings.ToLower(rawHost), ".")
	if hostLower == "" {
		return nil, "", fmt.Errorf("%w: empty proxy host", ErrInvalidProbeProxy)
	}
	if isCloudMetadataHostname(hostLower) {
		return nil, "", fmt.Errorf("%w: cloud metadata host %q is permanently blocked", ErrInvalidProbeProxy, hostLower)
	}

	addr, isIP, err := parseCanonicalOrLegacyIP(hostLower)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrInvalidProbeProxy, err)
	}
	if isIP {
		if err := checkIPAllowed(addr, true); err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrInvalidProbeProxy, err)
		}
		hostLower = addr.String()
	}

	if len(allowlist) == 0 {
		return nil, "", fmt.Errorf("%w: dynamic proxyServer is disabled (configure ANGE_CHROME_ALLOWED_PROBE_PROXIES to enable)", ErrProbeProxyNotAllowed)
	}

	matched := false
	for _, rawEntry := range allowlist {
		entry := strings.TrimSpace(rawEntry)
		if entry == "" {
			continue
		}
		rule, err := parseProxyAllowRule(entry)
		if err != nil {
			continue
		}
		if rule.matches(hostLower, addr, isIP, port) {
			matched = true
			break
		}
	}
	if !matched {
		return nil, "", fmt.Errorf("%w: proxy target %s is not in ANGE_CHROME_ALLOWED_PROBE_PROXIES", ErrProbeProxyNotAllowed, net.JoinHostPort(hostLower, strconv.Itoa(port)))
	}

	canonicalHostPort := net.JoinHostPort(hostLower, strconv.Itoa(port))
	redacted := scheme + "://" + canonicalHostPort
	parsed := &url.URL{
		Scheme: scheme,
		Host:   canonicalHostPort,
		User:   u.User,
	}
	return parsed, redacted, nil
}

// ValidateProxyConnectTarget validates a SOCKS5 CONNECT target (host, port) without triggering local DNS resolution.
func ValidateProxyConnectTarget(rawHost string, port int, allowPrivate bool) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("invalid target port %d", port)
	}
	trimmed := strings.TrimSpace(rawHost)
	if trimmed == "" || len(trimmed) > 255 {
		return errors.New("invalid target host")
	}
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if b <= 0x20 || b == 0x7F {
			return errors.New("target host contains whitespace or control characters")
		}
	}
	if strings.Contains(trimmed, "%") {
		return errors.New("IPv6 zone identifiers are not permitted")
	}
	hostLower := strings.TrimSuffix(strings.ToLower(trimmed), ".")
	if hostLower == "" {
		return errors.New("empty target host")
	}
	if isCloudMetadataHostname(hostLower) {
		return fmt.Errorf("cloud metadata host %q is permanently blocked", hostLower)
	}
	addr, isIP, err := parseCanonicalOrLegacyIP(hostLower)
	if err != nil {
		return err
	}
	if isIP {
		return checkIPAllowed(addr, allowPrivate)
	}
	if !allowPrivate && isPrivateHostname(hostLower) {
		return fmt.Errorf("private or local hostname %q is blocked by policy", hostLower)
	}
	return nil
}

type proxyAllowRule struct {
	wildcardAll bool
	hasPrefix   bool
	prefix      netip.Prefix
	hasIP       bool
	ip          netip.Addr
	host        string // exact lowercase hostname or "*.suffix"
	port        int    // 0 means any port
}

func parseProxyAllowRule(entry string) (proxyAllowRule, error) {
	if entry == "*" {
		return proxyAllowRule{wildcardAll: true}, nil
	}
	if strings.Contains(entry, "/") {
		p, err := netip.ParsePrefix(entry)
		if err != nil {
			return proxyAllowRule{}, err
		}
		return proxyAllowRule{hasPrefix: true, prefix: netip.PrefixFrom(p.Addr().Unmap(), p.Bits())}, nil
	}
	if ip, err := netip.ParseAddr(entry); err == nil {
		return proxyAllowRule{hasIP: true, ip: ip.Unmap()}, nil
	}

	// Check optional host:port (including [ipv6]:port)
	hostPart := entry
	portNum := 0
	if h, pStr, splitErr := net.SplitHostPort(entry); splitErr == nil {
		p, err := strconv.Atoi(pStr)
		if err != nil || p < 1 || p > 65535 {
			return proxyAllowRule{}, fmt.Errorf("invalid port %q", pStr)
		}
		hostPart = h
		portNum = p
		if ip, ipErr := netip.ParseAddr(hostPart); ipErr == nil {
			return proxyAllowRule{hasIP: true, ip: ip.Unmap(), port: portNum}, nil
		}
	} else if strings.Contains(entry, ":") {
		return proxyAllowRule{}, errors.New("malformed IPv6 or host:port rule")
	}

	hostLower := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(hostPart)), ".")
	if hostLower == "" || strings.ContainsAny(hostLower, " \t/\\?#@%") {
		return proxyAllowRule{}, errors.New("invalid hostname pattern")
	}
	if strings.HasPrefix(hostLower, "*.") && len(hostLower) <= 2 {
		return proxyAllowRule{}, errors.New("invalid wildcard domain pattern")
	}
	return proxyAllowRule{host: hostLower, port: portNum}, nil
}

func (r proxyAllowRule) matches(hostLower string, ip netip.Addr, isIP bool, port int) bool {
	if r.port != 0 && r.port != port {
		return false
	}
	if r.wildcardAll {
		return true
	}
	if r.hasPrefix {
		return isIP && r.prefix.Contains(ip.Unmap())
	}
	if r.hasIP {
		return isIP && ip.Unmap() == r.ip
	}
	if strings.HasPrefix(r.host, "*.") {
		suffix := r.host[1:] // ".domain"
		return !isIP && strings.HasSuffix(hostLower, suffix) && len(hostLower) > len(suffix)
	}
	return !isIP && hostLower == r.host
}

func isCloudMetadataHostname(host string) bool {
	if host == gcpMetaHost || strings.HasSuffix(host, "."+gcpMetaHost) {
		return true
	}
	if host == "metadata.goog" || strings.HasSuffix(host, ".metadata.goog") {
		return true
	}
	if host == "instance-data" || host == "instance-data.ec2.internal" {
		return true
	}
	if host == "metadata" || host == "metadata.azure.com" {
		return true
	}
	return false
}

func isPrivateHostname(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if host == "local" || strings.HasSuffix(host, ".local") {
		return true
	}
	if strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".home.arpa") || !strings.Contains(host, ".") {
		// Reject unqualified single-label intranet names and .internal/.home.arpa when allowPrivate is false.
		return true
	}
	return false
}

// parseCanonicalOrLegacyIP parses standard IPv4/IPv6 addresses and catches non-canonical
// decimal/hex/octal IPv4 encodings (e.g. 0xa9fea9fe, 2852039166, 169.254.042376) that Chromium accepts.
func parseCanonicalOrLegacyIP(host string) (netip.Addr, bool, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap(), true, nil
	}
	if strings.Contains(host, ":") {
		return netip.Addr{}, false, errors.New("malformed IPv6 literal in target URL")
	}
	// Check if every dot-separated label looks purely numeric or hex (0x...) — reject non-standard IPv4 forms.
	parts := strings.Split(host, ".")
	allNumericLike := len(parts) > 0 && len(parts) <= 4
	for _, p := range parts {
		if p == "" {
			allNumericLike = false
			break
		}
		if strings.HasPrefix(p, "0x") {
			if _, err := strconv.ParseUint(p[2:], 16, 32); err != nil {
				allNumericLike = false
				break
			}
			continue
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				allNumericLike = false
				break
			}
		}
		if !allNumericLike {
			break
		}
	}
	if allNumericLike {
		return netip.Addr{}, false, fmt.Errorf("non-canonical numeric IP literal %q is rejected", host)
	}
	return netip.Addr{}, false, nil
}

func checkIPAllowed(raw netip.Addr, allowPrivate bool) error {
	ip := raw.Unmap()

	// Permanently block cloud metadata, link-local, and 0.0.0.0/8 ranges regardless of allowPrivate.
	if cloudMetaIPv4Prefix.Contains(ip) || cloudMetaIPv6Link.Contains(ip) || ip == awsIMDSv6Addr || ip == aliyunMetaAddr || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return fmt.Errorf("cloud metadata / link-local address %s is permanently blocked", ip)
	}
	if ip.IsUnspecified() || ip.IsMulticast() || thisNetworkV4Prefix.Contains(ip) {
		return fmt.Errorf("unspecified or multicast address %s is blocked", ip)
	}

	if !allowPrivate {
		if ip.IsLoopback() || ip.IsPrivate() || cgnatPrefix.Contains(ip) || benchmarkPrefix.Contains(ip) {
			return fmt.Errorf("private, loopback, or CGNAT address %s is blocked when ALLOW_PRIVATE_URLS=false", ip)
		}
	}
	return nil
}
