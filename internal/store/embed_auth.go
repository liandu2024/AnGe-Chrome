package store

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

const (
	MaxFrameAncestors        = 32
	EmbedHMACClockSkewMaxSec = 300
)

var (
	ErrInvalidFrameAncestor = errors.New("invalid frameAncestor origin")
	ErrInvalidEmbedPrefix   = errors.New("invalid X-AnGe-Embed-Prefix")
	ErrInvalidEmbedAuth     = errors.New("invalid or expired embed signature")
)

// ValidateFrameAncestorOrigin validates and canonicalizes a single CSP frame-ancestors origin
// (either "'self'" or a clean http/https origin with optional port),
// rejecting wildcards (*), semicolons, whitespace, credentials, paths, queries, and fragments.
func ValidateFrameAncestorOrigin(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 256 {
		return "", fmt.Errorf("%w: origin must not be empty", ErrInvalidFrameAncestor)
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c <= 0x20 || c == 0x7f || c == ';' || c == ',' || c == '*' || c == '\\' || c == '"' || c == '<' || c == '>' {
			if trimmed == "'self'" && c == '\'' {
				continue
			}
			return "", fmt.Errorf("%w: %q contains disallowed characters", ErrInvalidFrameAncestor, raw)
		}
		if c == '\'' && !strings.EqualFold(trimmed, "'self'") {
			return "", fmt.Errorf("%w: %q contains unexpected quote", ErrInvalidFrameAncestor, raw)
		}
	}
	if strings.EqualFold(trimmed, "'self'") {
		return "'self'", nil
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidFrameAncestor, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%w: scheme must be http or https in %q", ErrInvalidFrameAncestor, raw)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: embedded credentials are not allowed in %q", ErrInvalidFrameAncestor, raw)
	}
	if u.Opaque != "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || strings.Contains(trimmed, "?") || strings.Contains(trimmed, "#") {
		return "", fmt.Errorf("%w: path, query, and fragment are not allowed in %q", ErrInvalidFrameAncestor, raw)
	}

	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return "", fmt.Errorf("%w: invalid host in %q", ErrInvalidFrameAncestor, raw)
	}
	if ip := net.ParseIP(host); ip == nil {
		for i := 0; i < len(host); i++ {
			c := host[i]
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' {
				continue
			}
			return "", fmt.Errorf("%w: invalid hostname character in %q", ErrInvalidFrameAncestor, raw)
		}
	}

	portStr := u.Port()
	if portStr != "" {
		p, pErr := strconv.Atoi(portStr)
		if pErr != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("%w: invalid port in %q", ErrInvalidFrameAncestor, raw)
		}
		if strings.Contains(host, ":") {
			return scheme + "://[" + host + "]:" + strconv.Itoa(p), nil
		}
		return scheme + "://" + host + ":" + strconv.Itoa(p), nil
	}
	if strings.Contains(host, ":") {
		return scheme + "://[" + host + "]", nil
	}
	return scheme + "://" + host, nil
}

// ValidateFrameAncestorsList validates, canonicalizes, and deduplicates a frameAncestors slice.
func ValidateFrameAncestorsList(rawList []string) ([]string, error) {
	cleaned := make([]string, 0, len(rawList))
	seen := make(map[string]bool, len(rawList))
	sawSelf := false

	for _, item := range rawList {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		canon, err := ValidateFrameAncestorOrigin(trimmed)
		if err != nil {
			return nil, err
		}
		if canon == "'self'" {
			sawSelf = true
			continue
		}
		if seen[canon] {
			continue
		}
		if len(cleaned) >= MaxFrameAncestors {
			return nil, fmt.Errorf("%w: at most %d origins allowed", ErrInvalidFrameAncestor, MaxFrameAncestors)
		}
		seen[canon] = true
		cleaned = append(cleaned, canon)
	}
	if len(cleaned) == 0 && sawSelf {
		cleaned = append(cleaned, "'self'")
	}
	return cleaned, nil
}

// ValidateEmbedPrefix validates X-AnGe-Embed-Prefix (e.g. "/_chrome"),
// allowing only '/' followed by clean [A-Za-z0-9_-] segments without "..", "//", or trailing "/".
func ValidateEmbedPrefix(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 2 || len(trimmed) > 64 {
		return "", fmt.Errorf("%w: must be 2..64 characters", ErrInvalidEmbedPrefix)
	}
	if !strings.HasPrefix(trimmed, "/") || strings.HasSuffix(trimmed, "/") {
		return "", fmt.Errorf("%w: must start with '/' and have no trailing '/'", ErrInvalidEmbedPrefix)
	}
	if strings.Contains(trimmed, "//") || strings.Contains(trimmed, "..") {
		return "", fmt.Errorf("%w: must not contain '//' or '..'", ErrInvalidEmbedPrefix)
	}
	segments := strings.Split(trimmed[1:], "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: invalid path segment", ErrInvalidEmbedPrefix)
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
				continue
			}
			return "", fmt.Errorf("%w: disallowed character in segment %q", ErrInvalidEmbedPrefix, seg)
		}
	}
	return trimmed, nil
}

func decodeEmbedSignature(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, ErrInvalidEmbedAuth
	}
	if len(trimmed) == 64 {
		if b, err := hex.DecodeString(trimmed); err == nil && len(b) == sha256.Size {
			return b, nil
		}
	}
	noPad := strings.TrimRight(trimmed, "=")
	if b, err := base64.RawURLEncoding.DecodeString(noPad); err == nil && len(b) == sha256.Size {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(noPad); err == nil && len(b) == sha256.Size {
		return b, nil
	}
	return nil, ErrInvalidEmbedAuth
}

func computeEmbedHMAC(secret, prefix, tsRaw, userID string) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(prefix))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(tsRaw))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(userID))
	return mac.Sum(nil)
}

// VerifyEmbedHMAC authenticates an X-AnGe-Embed-* request in constant time over active API keys
// (and the .env master secret when enabled) using HMAC-SHA256(plainKey, prefix + "\n" + ts + "\n" + userId).
// By default it requires ScopeBrowserLaunch when requiredScopes is empty.
func (s *Store) VerifyEmbedHMAC(
	prefix, tsRaw, userID, keyIDHint, sigRaw, clientIP string,
	requiredScopes ...string,
) (*VerifiedKey, error) {
	cleanPrefix, err := ValidateEmbedPrefix(prefix)
	if err != nil {
		return nil, err
	}
	tsTrim := strings.TrimSpace(tsRaw)
	if tsTrim == "" || len(tsTrim) > 20 {
		return nil, ErrInvalidEmbedAuth
	}
	for i := 0; i < len(tsTrim); i++ {
		if tsTrim[i] < '0' || tsTrim[i] > '9' {
			return nil, ErrInvalidEmbedAuth
		}
	}
	tsUnix, err := strconv.ParseInt(tsTrim, 10, 64)
	if err != nil {
		return nil, ErrInvalidEmbedAuth
	}

	cleanUser := strings.TrimSpace(userID)
	if cleanUser == "" || strings.ContainsAny(cleanUser, "\r\n\x00") {
		return nil, ErrInvalidEmbedAuth
	}
	if _, err := DeriveWorkspaceIdentity("embed-check", cleanUser); err != nil {
		return nil, ErrInvalidEmbedAuth
	}

	gotSig, err := decodeEmbedSignature(sigRaw)
	if err != nil {
		return nil, ErrInvalidEmbedAuth
	}

	if len(requiredScopes) == 0 {
		requiredScopes = []string{ScopeBrowserLaunch}
	}
	hint := strings.TrimSpace(keyIDHint)

	type keyCandidate struct {
		id           string
		namespace    string
		sealedSecret string
	}

	s.mu.RLock()
	nowUnix := s.opts.Now().Unix()
	diff := nowUnix - tsUnix
	if diff < -EmbedHMACClockSkewMaxSec || diff > EmbedHMACClockSkewMaxSec {
		s.mu.RUnlock()
		return nil, ErrInvalidEmbedAuth
	}
	checkEnv := !s.state.IgnoreEnvAPISecret && s.opts.EnvAPISecret != "" && (hint == "" || hint == EnvMasterKeyID)
	envSecret := ""
	if checkEnv {
		envSecret = s.opts.EnvAPISecret
	}
	candidates := make([]keyCandidate, 0, len(s.state.Keys))
	for i := range s.state.Keys {
		rec := &s.state.Keys[i]
		if !rec.Enabled {
			continue
		}
		if rec.ExpiresAt != nil && nowUnix >= *rec.ExpiresAt {
			continue
		}
		if hint != "" && rec.ID != hint {
			continue
		}
		candidates = append(candidates, keyCandidate{
			id:           rec.ID,
			namespace:    rec.Namespace,
			sealedSecret: rec.SealedSecret,
		})
	}
	s.mu.RUnlock()

	// Perform AES-GCM unseal and HMAC comparison outside Store write lock to prevent lock contention on asset bursts.
	envMatched := false
	if checkEnv {
		expectedEnv := computeEmbedHMAC(envSecret, cleanPrefix, tsTrim, cleanUser)
		if hmac.Equal(gotSig, expectedEnv) {
			envMatched = true
		}
	}

	var matched *keyCandidate
	for i := range candidates {
		cand := &candidates[i]
		plain, uErr := s.sealer.UnsealAPIKey(cand.sealedSecret, cand.id)
		if uErr != nil || plain == "" {
			continue
		}
		expected := computeEmbedHMAC(plain, cleanPrefix, tsTrim, cleanUser)
		if hmac.Equal(gotSig, expected) && matched == nil {
			cp := *cand
			matched = &cp
		}
	}

	if envMatched {
		s.mu.Lock()
		if s.state.IgnoreEnvAPISecret || s.opts.EnvAPISecret != envSecret {
			s.mu.Unlock()
			return nil, ErrInvalidEmbedAuth
		}
		s.envUseCount++
		s.envLastUsed = nowUnix
		s.envLastIP = clientIP
		s.mu.Unlock()
		return &VerifiedKey{
			ID:        EnvMasterKeyID,
			Name:      "环境变量内置主密钥",
			Caller:    "env",
			Namespace: "",
			IsEnv:     true,
			Scopes:    append([]string(nil), AllScopes...),
		}, nil
	}

	if matched == nil {
		return nil, ErrInvalidEmbedAuth
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// A concurrent key change can invalidate the snapshot during verification.
	idx := s.findKeyIndexLocked(matched.id)
	if idx < 0 {
		return nil, ErrInvalidEmbedAuth
	}
	rec := &s.state.Keys[idx]
	nowUnix = s.opts.Now().Unix()
	if !rec.Enabled || rec.Namespace != matched.namespace || (rec.ExpiresAt != nil && nowUnix >= *rec.ExpiresAt) {
		return nil, ErrInvalidEmbedAuth
	}
	recScopes := effectiveKeyScopes(rec.Scopes)
	for _, reqScope := range requiredScopes {
		if reqScope == "" {
			continue
		}
		if !containsScope(recScopes, reqScope) {
			return nil, &InsufficientScopeError{RequiredScope: reqScope}
		}
	}
	rec.UseCount++
	if nowUnix-rec.LastUsedAt >= 30 || rec.LastUsedIP != clientIP {
		rec.LastUsedAt = nowUnix
		rec.LastUsedIP = clientIP
	}
	s.dirty = true

	return &VerifiedKey{
		ID:        matched.id,
		Name:      rec.Name,
		Caller:    rec.Caller,
		Namespace: matched.namespace,
		IsEnv:     false,
		Scopes:    recScopes,
	}, nil
}
