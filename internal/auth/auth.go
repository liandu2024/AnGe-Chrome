package auth

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"ange-chrome/internal/config"
)

const (
	CookieName          = "ange_chrome_sid"
	AdminCookieName     = "ange_chrome_admin_sid"
	AdminCookiePath     = "/admin"
	AdminSessionDomain  = "ange-chrome-admin-session-v1"
	DefaultTicketTTL    = 30 * time.Second
	DefaultPBKDF2Iter   = 210000
	DefaultRateWindow   = 5 * time.Minute
	DefaultRateMaxFails = 10
	DefaultRateLockout  = 10 * time.Minute
)

var (
	ErrInvalidSession = errors.New("invalid or expired session cookie")
)

// ExtractBearerToken parses Authorization: Bearer <token> and returns the trimmed token.
func ExtractBearerToken(r *http.Request) (string, bool) {
	if r == nil {
		return "", false
	}
	hdr := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if len(hdr) <= len(prefix) || !strings.EqualFold(hdr[:len(prefix)], prefix) {
		return "", false
	}
	tok := strings.TrimSpace(hdr[len(prefix):])
	if tok == "" {
		return "", false
	}
	return tok, true
}

// VerifyAPISecret performs a constant-time check of Authorization: Bearer <secret>.
func VerifyAPISecret(r *http.Request, expectedSecret string) bool {
	if len(expectedSecret) == 0 {
		return false
	}
	token, ok := ExtractBearerToken(r)
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(expectedSecret)) == 1
}

// HashPassword generates a PBKDF2-HMAC-SHA256 hash formatted as pbkdf2_sha256$<iter>$<salt_b64>$<hash_b64>.
func HashPassword(password string) (string, error) {
	if len(password) == 0 {
		return "", errors.New("password must not be empty")
	}
	var salt [16]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return "", err
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt[:], DefaultPBKDF2Iter, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(
		"pbkdf2_sha256$%d$%s$%s",
		DefaultPBKDF2Iter,
		base64.RawStdEncoding.EncodeToString(salt[:]),
		base64.RawStdEncoding.EncodeToString(dk),
	), nil
}

// VerifyPassword verifies a plaintext password against a pbkdf2_sha256$<iter>$<salt_b64>$<hash_b64> hash in constant time.
func VerifyPassword(password, encodedHash string) bool {
	if encodedHash == "" || password == "" {
		return false
	}
	if err := config.ValidatePBKDF2HashFormat(encodedHash); err != nil {
		return false
	}
	parts := strings.Split(encodedHash, "$")
	iter, err := strconv.Atoi(parts[1])
	if err != nil {
		return false
	}
	salt, err := decodeB64Any(parts[2])
	if err != nil {
		return false
	}
	expected, err := decodeB64Any(parts[3])
	if err != nil {
		return false
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, iter, len(expected))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(dk, expected) == 1
}

func decodeB64Any(s string) ([]byte, error) {
	trimmed := strings.TrimRight(s, "=")
	if b, err := base64.RawStdEncoding.DecodeString(trimmed); err == nil {
		return b, nil
	}
	return base64.RawURLEncoding.DecodeString(trimmed)
}

// NormalizeTheme normalizes a UI theme string to "light", "dark", or "" (auto/unset).
func NormalizeTheme(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "light":
		return "light"
	case "dark":
		return "dark"
	default:
		return ""
	}
}

// Ticket represents a 30-second one-time launch ticket bound to a specific isolated workspace and UI mode.
type Ticket struct {
	IssuerKeyID   string
	Token         string
	TargetURL     string
	TabID         string // Internal CDP target retained for a probe handoff.
	OperatorID    string
	WorkspaceKey  string
	Namespace     string
	UserID        string
	UIMode        string
	Profile       string
	ReqID         string
	Lang          string
	Theme         string
	KeepAliveMin  int
	WakeTriggered bool
	IssuedAt      int64
	IssuedAtNano  int64
	ExpiresAt     time.Time
}

// TicketOptions carries full parameters for IssueTicket.
type TicketOptions struct {
	IssuerKeyID   string
	TargetURL     string
	TabID         string // Internal CDP target retained for a probe handoff.
	OperatorID    string
	WorkspaceKey  string
	Namespace     string
	UserID        string
	UIMode        string
	Profile       string
	ReqID         string
	Lang          string
	Theme         string
	KeepAliveMin  int
	WakeTriggered bool
}

// TicketStore manages short-lived single-use launch tickets in memory.
type TicketStore struct {
	mu      sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	tickets map[string]Ticket
}

// NewTicketStore creates a TicketStore with the given TTL (defaults to 30s if <= 0).
func NewTicketStore(ttl time.Duration) *TicketStore {
	if ttl <= 0 {
		ttl = DefaultTicketTTL
	}
	return &TicketStore{
		ttl:     ttl,
		now:     time.Now,
		tickets: make(map[string]Ticket),
	}
}

// SetClock overrides the time source (for unit tests).
func (s *TicketStore) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
}

// Issue creates and stores a new 256-bit random single-use ticket.
func (s *TicketStore) Issue(targetURL, operatorID, reqID string, keepAliveMin int, wakeTriggered ...bool) (Ticket, error) {
	return s.IssueWithOptions(targetURL, operatorID, reqID, "", "", keepAliveMin, wakeTriggered...)
}

// IssueWithLang creates and stores a new 256-bit random single-use ticket carrying an optional UI language tag.
func (s *TicketStore) IssueWithLang(targetURL, operatorID, reqID, lang string, keepAliveMin int, wakeTriggered ...bool) (Ticket, error) {
	return s.IssueWithOptions(targetURL, operatorID, reqID, lang, "", keepAliveMin, wakeTriggered...)
}

// IssueWithOptions creates and stores a new 256-bit random single-use ticket carrying optional UI language and theme tags.
func (s *TicketStore) IssueWithOptions(targetURL, operatorID, reqID, lang, theme string, keepAliveMin int, wakeTriggered ...bool) (Ticket, error) {
	woke := len(wakeTriggered) > 0 && wakeTriggered[0]
	return s.IssueTicket(TicketOptions{
		TargetURL:     targetURL,
		OperatorID:    operatorID,
		ReqID:         reqID,
		Lang:          lang,
		Theme:         theme,
		KeepAliveMin:  keepAliveMin,
		WakeTriggered: woke,
	})
}

// IssueTicket creates and stores a 256-bit random single-use ticket bound to a workspace and UI mode.
func (s *TicketStore) IssueTicket(opts TicketOptions) (Ticket, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Ticket{}, err
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])

	reqID := opts.ReqID
	if reqID == "" {
		var rid [8]byte
		if _, err := rand.Read(rid[:]); err != nil {
			return Ticket{}, err
		}
		reqID = base64.RawURLEncoding.EncodeToString(rid[:])
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	s.purgeLocked(now)

	t := Ticket{
		Token:         token,
		TargetURL:     opts.TargetURL,
		TabID:         opts.TabID,
		OperatorID:    opts.OperatorID,
		IssuerKeyID:   opts.IssuerKeyID,
		WorkspaceKey:  strings.TrimSpace(opts.WorkspaceKey),
		Namespace:     strings.TrimSpace(opts.Namespace),
		UserID:        strings.TrimSpace(opts.UserID),
		UIMode:        strings.ToLower(strings.TrimSpace(opts.UIMode)),
		Profile:       strings.ToLower(strings.TrimSpace(opts.Profile)),
		ReqID:         reqID,
		Lang:          strings.TrimSpace(opts.Lang),
		Theme:         NormalizeTheme(opts.Theme),
		KeepAliveMin:  opts.KeepAliveMin,
		WakeTriggered: opts.WakeTriggered,
		IssuedAt:      now.Unix(),
		IssuedAtNano:  now.UnixNano(),
		ExpiresAt:     now.Add(s.ttl),
	}
	s.tickets[token] = t
	return t, nil
}

// Consume atomically retrieves and deletes a ticket, returning false if unknown or expired.
func (s *TicketStore) Consume(token string) (Ticket, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return Ticket{}, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	t, ok := s.tickets[token]
	if ok {
		delete(s.tickets, token)
	}
	s.purgeLocked(now)
	if !ok || !now.Before(t.ExpiresAt) {
		return Ticket{}, false
	}
	return t, true
}

// PurgeExpired removes all expired tickets.
func (s *TicketStore) PurgeExpired() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeLocked(s.now())
}

func (s *TicketStore) purgeLocked(now time.Time) {
	for k, v := range s.tickets {
		if !now.Before(v.ExpiresAt) {
			delete(s.tickets, k)
		}
	}
}

// SessionClaims holds the signed payload of the independent-origin session cookie.
type SessionClaims struct {
	IssuerKeyID  string `json:"kid,omitempty"`
	SID          string `json:"sid"`
	OperatorID   string `json:"op,omitempty"`
	WorkspaceKey string `json:"wk,omitempty"`
	Namespace    string `json:"ns,omitempty"`
	UserID       string `json:"uid,omitempty"`
	UIMode       string `json:"uim,omitempty"`
	Profile      string `json:"prof,omitempty"`
	IssuedAt     int64  `json:"iat"`
	IssuedAtNano int64  `json:"iatn,omitempty"`
	ExpiresAt    int64  `json:"exp"`
}

// SessionOptions carries workspace binding attributes when issuing a session cookie.
type SessionOptions struct {
	// Ticket-based sessions inherit the original authorization time for revocation checks.
	AuthorizedAtNano int64
	IssuerKeyID      string
	OperatorID       string
	WorkspaceKey     string
	Namespace        string
	UserID           string
	UIMode           string
	Profile          string
	CrossSiteEmbed   bool
}

// SessionManager signs and verifies HMAC-SHA256 session cookies for remote desktop streaming.
type SessionManager struct {
	secret         []byte
	ttl            time.Duration
	trustProxy     bool
	insecureCookie bool
	mu             sync.RWMutex
	now            func() time.Time
}

// NewSessionManager constructs an HMAC-SHA256 session manager.
func NewSessionManager(secret string, ttl time.Duration, trustProxy, insecureCookie bool) *SessionManager {
	if ttl <= 0 {
		ttl = 12 * time.Hour
	}
	return &SessionManager{
		secret:         []byte(secret),
		ttl:            ttl,
		trustProxy:     trustProxy,
		insecureCookie: insecureCookie,
		now:            time.Now,
	}
}

// SetClock overrides the time source (for unit tests).
func (m *SessionManager) SetClock(now func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.now = now
}

func (m *SessionManager) currentTime() time.Time {
	m.mu.RLock()
	nowFn := m.now
	m.mu.RUnlock()
	return nowFn()
}

// IssueCookie generates a signed ange_chrome_sid cookie and writes Set-Cookie to w.
func (m *SessionManager) IssueCookie(w http.ResponseWriter, r *http.Request, operatorID string) (string, error) {
	return m.IssueWorkspaceCookie(w, r, SessionOptions{OperatorID: operatorID})
}

// IssueWorkspaceCookie generates a signed ange_chrome_sid cookie bound to a user workspace and UI mode, overwriting any prior cookie.
func (m *SessionManager) IssueWorkspaceCookie(w http.ResponseWriter, r *http.Request, opts SessionOptions) (string, error) {
	var sidBytes [16]byte
	if _, err := rand.Read(sidBytes[:]); err != nil {
		return "", err
	}
	now := m.currentTime()
	claims := SessionClaims{
		SID:          base64.RawURLEncoding.EncodeToString(sidBytes[:]),
		OperatorID:   opts.OperatorID,
		IssuerKeyID:  opts.IssuerKeyID,
		WorkspaceKey: strings.TrimSpace(opts.WorkspaceKey),
		Namespace:    strings.TrimSpace(opts.Namespace),
		UserID:       strings.TrimSpace(opts.UserID),
		UIMode:       strings.ToLower(strings.TrimSpace(opts.UIMode)),
		Profile:      strings.ToLower(strings.TrimSpace(opts.Profile)),
		IssuedAt:     now.Unix(),
		IssuedAtNano: now.UnixNano(),
		ExpiresAt:    now.Add(m.ttl).Unix(),
	}
	if opts.AuthorizedAtNano > 0 && opts.AuthorizedAtNano < claims.IssuedAtNano {
		claims.IssuedAtNano = opts.AuthorizedAtNano
		claims.IssuedAt = opts.AuthorizedAtNano / int64(time.Second)
	}
	rawJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(rawJSON)
	sigB64 := base64.RawURLEncoding.EncodeToString(m.sign(payloadB64))
	cookieVal := payloadB64 + "." + sigB64

	sameSite := http.SameSiteLaxMode
	secure := m.shouldSetSecure(r)
	partitioned := false
	if opts.CrossSiteEmbed && IsHTTPSRequest(r, m.trustProxy) {
		sameSite = http.SameSiteNoneMode
		secure = true
		partitioned = true
	}

	http.SetCookie(w, &http.Cookie{
		Name:        CookieName,
		Value:       cookieVal,
		Path:        "/",
		MaxAge:      int(m.ttl.Seconds()),
		HttpOnly:    true,
		Secure:      secure,
		SameSite:    sameSite,
		Partitioned: partitioned,
	})
	return cookieVal, nil
}

// ClearCookie expires the ange_chrome_sid cookie on the client.
func (m *SessionManager) ClearCookie(w http.ResponseWriter, r *http.Request) {
	expired := &http.Cookie{
		Name:     CookieName,
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
		HttpOnly: true,
		Secure:   m.shouldSetSecure(r),
		SameSite: http.SameSiteLaxMode,
	}
	http.SetCookie(w, expired)
	// CHIPS stores the embedded session separately from the regular cookie.
	if IsHTTPSRequest(r, m.trustProxy) {
		expired.Secure = true
		expired.SameSite = http.SameSiteNoneMode
		expired.Partitioned = true
		http.SetCookie(w, expired)
	}
}

// VerifyRequest validates the ange_chrome_sid cookie on r.
func (m *SessionManager) VerifyRequest(r *http.Request) (*SessionClaims, error) {
	c, err := r.Cookie(CookieName)
	if err != nil || c == nil || c.Value == "" {
		return nil, ErrInvalidSession
	}
	return m.VerifyToken(c.Value)
}

// VerifyToken validates a raw signed cookie value.
func (m *SessionManager) VerifyToken(val string) (*SessionClaims, error) {
	dot := strings.IndexByte(val, '.')
	if dot <= 0 || dot >= len(val)-1 {
		return nil, ErrInvalidSession
	}
	payloadB64 := val[:dot]
	sigB64 := val[dot+1:]

	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return nil, ErrInvalidSession
	}
	expectedSig := m.sign(payloadB64)
	if !hmac.Equal(gotSig, expectedSig) {
		return nil, ErrInvalidSession
	}

	rawJSON, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return nil, ErrInvalidSession
	}
	var claims SessionClaims
	if err := json.Unmarshal(rawJSON, &claims); err != nil {
		return nil, ErrInvalidSession
	}
	if claims.SID == "" || m.currentTime().Unix() >= claims.ExpiresAt {
		return nil, ErrInvalidSession
	}
	return &claims, nil
}

func (m *SessionManager) sign(payloadB64 string) []byte {
	mac := hmac.New(sha256.New, m.secret)
	_, _ = mac.Write([]byte(payloadB64))
	return mac.Sum(nil)
}

func (m *SessionManager) shouldSetSecure(r *http.Request) bool {
	if m.insecureCookie {
		return false
	}
	return IsHTTPSRequest(r, m.trustProxy)
}

// AdminSessionClaims holds the signed payload of the /admin management cookie, including PwdVer for instant revocation.
type AdminSessionClaims struct {
	SID       string `json:"sid"`
	PwdVer    int64  `json:"pv"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
}

// AdminSessionManager signs and verifies ange_chrome_admin_sid cookies (Path=/admin) using a domain-separated HMAC subkey.
type AdminSessionManager struct {
	subkey         []byte
	ttl            time.Duration
	trustProxy     bool
	insecureCookie bool
	mu             sync.RWMutex
	now            func() time.Time
}

// NewAdminSessionManager derives an isolated signing subkey under domain "ange-chrome-admin-session-v1".
func NewAdminSessionManager(masterSecret string, ttl time.Duration, trustProxy, insecureCookie bool) *AdminSessionManager {
	if ttl <= 0 {
		ttl = 12 * time.Hour
	}
	mac := hmac.New(sha256.New, []byte(masterSecret))
	_, _ = mac.Write([]byte(AdminSessionDomain))
	subkey := mac.Sum(nil)

	return &AdminSessionManager{
		subkey:         subkey,
		ttl:            ttl,
		trustProxy:     trustProxy,
		insecureCookie: insecureCookie,
		now:            time.Now,
	}
}

// SetClock overrides the time source (for unit tests).
func (m *AdminSessionManager) SetClock(now func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.now = now
}

func (m *AdminSessionManager) currentTime() time.Time {
	m.mu.RLock()
	nowFn := m.now
	m.mu.RUnlock()
	return nowFn()
}

// IssueCookie generates a signed ange_chrome_admin_sid cookie (Path=/admin) bound to pwdVer.
func (m *AdminSessionManager) IssueCookie(w http.ResponseWriter, r *http.Request, pwdVer int64) (string, error) {
	if pwdVer <= 0 {
		pwdVer = 1
	}
	var sidBytes [16]byte
	if _, err := rand.Read(sidBytes[:]); err != nil {
		return "", err
	}
	now := m.currentTime()
	claims := AdminSessionClaims{
		SID:       base64.RawURLEncoding.EncodeToString(sidBytes[:]),
		PwdVer:    pwdVer,
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(m.ttl).Unix(),
	}
	rawJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(rawJSON)
	sigB64 := base64.RawURLEncoding.EncodeToString(m.sign(payloadB64))
	cookieVal := payloadB64 + "." + sigB64

	http.SetCookie(w, &http.Cookie{
		Name:     AdminCookieName,
		Value:    cookieVal,
		Path:     AdminCookiePath,
		MaxAge:   int(m.ttl.Seconds()),
		HttpOnly: true,
		Secure:   m.shouldSetSecure(r),
		SameSite: http.SameSiteLaxMode,
	})
	return cookieVal, nil
}

// ClearCookie expires the ange_chrome_admin_sid cookie on Path=/admin.
func (m *AdminSessionManager) ClearCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     AdminCookieName,
		Value:    "",
		Path:     AdminCookiePath,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
		HttpOnly: true,
		Secure:   m.shouldSetSecure(r),
		SameSite: http.SameSiteLaxMode,
	})
}

// VerifyRequest validates ange_chrome_admin_sid on r and ensures claims.PwdVer matches expectedPwdVer.
func (m *AdminSessionManager) VerifyRequest(r *http.Request, expectedPwdVer int64) (*AdminSessionClaims, error) {
	c, err := r.Cookie(AdminCookieName)
	if err != nil || c == nil || c.Value == "" {
		return nil, ErrInvalidSession
	}
	return m.VerifyToken(c.Value, expectedPwdVer)
}

// VerifyToken validates a raw signed admin cookie value against expectedPwdVer.
func (m *AdminSessionManager) VerifyToken(val string, expectedPwdVer int64) (*AdminSessionClaims, error) {
	if expectedPwdVer <= 0 {
		return nil, ErrInvalidSession
	}
	dot := strings.IndexByte(val, '.')
	if dot <= 0 || dot >= len(val)-1 {
		return nil, ErrInvalidSession
	}
	payloadB64 := val[:dot]
	sigB64 := val[dot+1:]

	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return nil, ErrInvalidSession
	}
	if !hmac.Equal(gotSig, m.sign(payloadB64)) {
		return nil, ErrInvalidSession
	}

	rawJSON, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return nil, ErrInvalidSession
	}
	var claims AdminSessionClaims
	if err := json.Unmarshal(rawJSON, &claims); err != nil {
		return nil, ErrInvalidSession
	}
	if claims.SID == "" || claims.PwdVer != expectedPwdVer || m.currentTime().Unix() >= claims.ExpiresAt {
		return nil, ErrInvalidSession
	}
	return &claims, nil
}

func (m *AdminSessionManager) sign(payloadB64 string) []byte {
	mac := hmac.New(sha256.New, m.subkey)
	_, _ = mac.Write([]byte(payloadB64))
	return mac.Sum(nil)
}

func (m *AdminSessionManager) shouldSetSecure(r *http.Request) bool {
	if m.insecureCookie {
		return false
	}
	return IsHTTPSRequest(r, m.trustProxy)
}

// IsHTTPSRequest detects whether the incoming request arrived over TLS directly or via trusted reverse proxy.
func IsHTTPSRequest(r *http.Request, trustProxy bool) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	if trustProxy {
		proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
		if strings.EqualFold(proto, "https") {
			return true
		}
	}
	return false
}

// ClientIP extracts the client IP address respecting trustProxy settings.
func ClientIP(r *http.Request, trustProxy bool) string {
	if r == nil {
		return "unknown"
	}
	if trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first := strings.TrimSpace(strings.Split(xff, ",")[0])
			if first != "" {
				return first
			}
		}
		if xrip := strings.TrimSpace(r.Header.Get("X-Real-IP")); xrip != "" {
			return xrip
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return "unknown"
}

type ipBucket struct {
	failures    []time.Time
	lockedUntil time.Time
	lastSeen    time.Time
}

// RateLimiter implements a per-IP sliding-window authentication failure limiter.
type RateLimiter struct {
	mu          sync.Mutex
	window      time.Duration
	maxFailures int
	lockout     time.Duration
	now         func() time.Time
	buckets     map[string]*ipBucket
	ops         int
}

// NewRateLimiter creates an IP rate limiter (defaults: 10 failures in 5m -> 10m lockout).
func NewRateLimiter(window time.Duration, maxFailures int, lockout time.Duration) *RateLimiter {
	if window <= 0 {
		window = DefaultRateWindow
	}
	if maxFailures <= 0 {
		maxFailures = DefaultRateMaxFails
	}
	if lockout <= 0 {
		lockout = DefaultRateLockout
	}
	return &RateLimiter{
		window:      window,
		maxFailures: maxFailures,
		lockout:     lockout,
		now:         time.Now,
		buckets:     make(map[string]*ipBucket),
	}
}

// SetClock overrides the time source (for unit tests).
func (l *RateLimiter) SetClock(now func() time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.now = now
}

// IsBlocked returns true and remaining lockout duration if ip is currently locked out.
func (l *RateLimiter) IsBlocked(ip string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	l.maybeCleanupLocked(now)

	b, ok := l.buckets[ip]
	if !ok {
		return false, 0
	}
	b.lastSeen = now
	if now.Before(b.lockedUntil) {
		return true, b.lockedUntil.Sub(now)
	}
	return false, 0
}

// RecordFailure records a failed attempt for ip and returns true if the IP is now locked out.
func (l *RateLimiter) RecordFailure(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	l.maybeCleanupLocked(now)

	b, ok := l.buckets[ip]
	if !ok {
		b = &ipBucket{}
		l.buckets[ip] = b
	}
	b.lastSeen = now
	if now.Before(b.lockedUntil) {
		return true
	}

	cutoff := now.Add(-l.window)
	kept := b.failures[:0]
	for _, ts := range b.failures {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	b.failures = append(kept, now)

	if len(b.failures) >= l.maxFailures {
		b.lockedUntil = now.Add(l.lockout)
		b.failures = nil
		return true
	}
	return false
}

// Reset clears failure records for ip after successful authentication.
func (l *RateLimiter) Reset(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.buckets, ip)
}

func (l *RateLimiter) maybeCleanupLocked(now time.Time) {
	l.ops++
	if l.ops%64 != 0 && len(l.buckets) < 512 {
		return
	}
	staleCutoff := now.Add(-l.window - l.lockout)
	for ip, b := range l.buckets {
		if !now.Before(b.lockedUntil) && b.lastSeen.Before(staleCutoff) {
			delete(l.buckets, ip)
		}
	}
}

// QuotaLimiter enforces a sliding-window per-key request cap (e.g. 20 key reveals per minute per IP).
type QuotaLimiter struct {
	mu     sync.Mutex
	window time.Duration
	maxReq int
	now    func() time.Time
	hits   map[string][]time.Time
	ops    int
}

// NewQuotaLimiter constructs a sliding-window request limiter.
func NewQuotaLimiter(window time.Duration, maxReq int) *QuotaLimiter {
	if window <= 0 {
		window = time.Minute
	}
	if maxReq <= 0 {
		maxReq = 20
	}
	return &QuotaLimiter{
		window: window,
		maxReq: maxReq,
		now:    time.Now,
		hits:   make(map[string][]time.Time),
	}
}

// SetClock overrides the time source (for unit tests).
func (q *QuotaLimiter) SetClock(now func() time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.now = now
}

// Allow consumes one token in the sliding window for key, returning (false, retryAfter) if quota is exhausted.
func (q *QuotaLimiter) Allow(key string) (bool, time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()

	now := q.now()
	q.ops++
	cutoff := now.Add(-q.window)
	if q.ops%64 == 0 || len(q.hits) > 512 {
		for k, list := range q.hits {
			kept := list[:0]
			for _, ts := range list {
				if ts.After(cutoff) {
					kept = append(kept, ts)
				}
			}
			if len(kept) == 0 {
				delete(q.hits, k)
			} else {
				q.hits[k] = kept
			}
		}
	}

	list := q.hits[key]
	kept := list[:0]
	for _, ts := range list {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= q.maxReq {
		q.hits[key] = kept
		wait := kept[0].Add(q.window).Sub(now)
		if wait < time.Second {
			wait = time.Second
		}
		return false, wait
	}
	q.hits[key] = append(kept, now)
	return true, 0
}
