package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func joinTestURL(scheme, host, path string) string {
	return scheme + "://" + host + path
}

func TestVerifyAPISecret(t *testing.T) {
	secret := strings.Repeat("s", 32)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	if VerifyAPISecret(req, secret) {
		t.Fatal("expected missing Authorization header to fail")
	}

	req.Header.Set("Authorization", "Bearer wrong")
	if VerifyAPISecret(req, secret) {
		t.Fatal("expected wrong Bearer secret to fail")
	}

	req.Header.Set("Authorization", "bearer "+secret)
	if !VerifyAPISecret(req, secret) {
		t.Fatal("expected valid Bearer secret to succeed")
	}
}

func TestTicketSingleUseAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	store := NewTicketStore(30 * time.Second)
	store.SetClock(func() time.Time { return now })

	targetA := joinTestURL("https", "panel.internal", "/app")
	tk, err := store.Issue(targetA, "u_admin", "req_1", 60)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if len(tk.Token) < 40 {
		t.Fatalf("unexpected short ticket token: %q", tk.Token)
	}

	got, ok := store.Consume(tk.Token)
	if !ok || got.TargetURL != targetA || got.OperatorID != "u_admin" || got.KeepAliveMin != 60 {
		t.Fatalf("first Consume failed: ok=%v got=%+v", ok, got)
	}

	// Replay must immediately fail
	if _, ok := store.Consume(tk.Token); ok {
		t.Fatal("expected replay Consume to fail")
	}

	// Expiry at >= 30s
	tk2, err := store.Issue(joinTestURL("https", "node.internal", "/"), "u_admin", "", 0)
	if err != nil {
		t.Fatalf("Issue #2: %v", err)
	}
	now = now.Add(30 * time.Second)
	if _, ok := store.Consume(tk2.Token); ok {
		t.Fatal("expected expired ticket at 30s to fail")
	}
}

func TestSessionCookieSignTamperExpireAndSecureAttr(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	mgr := NewSessionManager(strings.Repeat("k", 32), time.Hour, true, false)
	mgr.SetClock(func() time.Time { return now })

	req := httptest.NewRequest(http.MethodGet, "/launch", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()

	val, err := mgr.IssueCookie(rec, req, "u_1")
	if err != nil {
		t.Fatalf("IssueCookie: %v", err)
	}
	res := rec.Result()
	cookies := res.Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected 1 cookie, got %d", len(cookies))
	}
	c := cookies[0]
	if c.Name != CookieName || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" {
		t.Fatalf("unexpected cookie attributes: %+v", c)
	}

	verifyReq := httptest.NewRequest(http.MethodGet, "/", nil)
	verifyReq.AddCookie(&http.Cookie{Name: CookieName, Value: val})
	claims, err := mgr.VerifyRequest(verifyReq)
	if err != nil || claims.OperatorID != "u_1" {
		t.Fatalf("VerifyRequest failed: claims=%+v err=%v", claims, err)
	}

	// Tamper signature
	tampered := val[:len(val)-2] + "AA"
	if _, err := mgr.VerifyToken(tampered); err == nil {
		t.Fatal("expected tampered token to fail")
	}

	// Expired session
	now = now.Add(61 * time.Minute)
	if _, err := mgr.VerifyRequest(verifyReq); err == nil {
		t.Fatal("expected expired cookie to fail")
	}
}

func TestAdminSessionDomainSeparationAndPwdVerRevocation(t *testing.T) {
	master := strings.Repeat("m", 32)
	desktopMgr := NewSessionManager(master, time.Hour, true, false)
	adminMgr := NewAdminSessionManager(master, time.Hour, true, false)

	req := httptest.NewRequest(http.MethodPost, "/admin/api/login", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()

	adminToken, err := adminMgr.IssueCookie(rec, req, 2)
	if err != nil {
		t.Fatalf("admin IssueCookie: %v", err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != AdminCookieName || cookies[0].Path != "/admin" || !cookies[0].HttpOnly || !cookies[0].Secure {
		t.Fatalf("unexpected admin cookie: %+v", cookies)
	}

	// Admin cookie validates at pwdVer=2, fails at pwdVer=3 (password changed)
	if _, err := adminMgr.VerifyToken(adminToken, 2); err != nil {
		t.Fatalf("expected valid admin token at pwdVer=2: %v", err)
	}
	if _, err := adminMgr.VerifyToken(adminToken, 3); err == nil {
		t.Fatal("expected admin token to be revoked when pwdVer increments to 3")
	}

	// Cross-domain rejection: desktop cookie value must never validate as admin token, even with same master secret
	recDesktop := httptest.NewRecorder()
	desktopToken, err := desktopMgr.IssueCookie(recDesktop, req, "u_user")
	if err != nil {
		t.Fatalf("desktop IssueCookie: %v", err)
	}
	if _, err := adminMgr.VerifyToken(desktopToken, 1); err == nil {
		t.Fatal("desktop session cookie must be rejected by AdminSessionManager")
	}
	if _, err := desktopMgr.VerifyToken(adminToken); err == nil {
		t.Fatal("admin session cookie must be rejected by desktop SessionManager")
	}
}

func TestRateLimiterSlidingWindow(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	rl := NewRateLimiter(5*time.Minute, 3, 10*time.Minute)
	rl.SetClock(func() time.Time { return now })

	ip := "203.0.113.9"
	if blocked, _ := rl.IsBlocked(ip); blocked {
		t.Fatal("should not start blocked")
	}
	if rl.RecordFailure(ip) {
		t.Fatal("1st failure should not lock")
	}
	now = now.Add(time.Minute)
	if rl.RecordFailure(ip) {
		t.Fatal("2nd failure should not lock")
	}
	// Advance past 5m window from 1st failure so 1st failure expires
	now = now.Add(4*time.Minute + 10*time.Second)
	if rl.RecordFailure(ip) {
		t.Fatal("should have slid past 1st failure (only 2 active in window)")
	}
	// One more failure within window triggers 10m lockout
	if !rl.RecordFailure(ip) {
		t.Fatal("3rd failure in window should trigger lockout")
	}
	if blocked, rem := rl.IsBlocked(ip); !blocked || rem != 10*time.Minute {
		t.Fatalf("expected blocked for 10m, got blocked=%v rem=%v", blocked, rem)
	}

	// Unblocked after 10m
	now = now.Add(10*time.Minute + time.Second)
	if blocked, _ := rl.IsBlocked(ip); blocked {
		t.Fatal("expected lockout to expire after 10m")
	}
}

func TestQuotaLimiter(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	ql := NewQuotaLimiter(time.Minute, 2)
	ql.SetClock(func() time.Time { return now })

	if ok, _ := ql.Allow("192.168.1.10"); !ok {
		t.Fatal("1st request should pass")
	}
	if ok, _ := ql.Allow("192.168.1.10"); !ok {
		t.Fatal("2nd request should pass")
	}
	if ok, retry := ql.Allow("192.168.1.10"); ok || retry <= 0 {
		t.Fatalf("3rd request should be rate limited, ok=%v retry=%v", ok, retry)
	}
	now = now.Add(61 * time.Second)
	if ok, _ := ql.Allow("192.168.1.10"); !ok {
		t.Fatal("expected quota to replenish after window")
	}
}

func TestPBKDF2PasswordHashAndVerify(t *testing.T) {
	hash, err := HashPassword("Correct-Horse-Battery-Staple-2026!")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(hash, "pbkdf2_sha256$210000$") {
		t.Fatalf("unexpected hash format: %q", hash)
	}
	if !VerifyPassword("Correct-Horse-Battery-Staple-2026!", hash) {
		t.Fatal("expected correct password to verify")
	}
	if VerifyPassword("wrong-password", hash) {
		t.Fatal("expected wrong password to fail")
	}
}

func TestClearSessionCookieIncludesPartitionedScopeOnHTTPS(t *testing.T) {
	for _, test := range []struct {
		name                        string
		tls, trust, wantPartitioned bool
	}{
		{"TLS", true, false, true},
		{"trusted proxy", false, true, true},
		{"HTTP", false, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			scheme := "http"
			if test.tls {
				scheme = "https"
			}
			req := httptest.NewRequest(http.MethodPost, joinTestURL(scheme, "gateway.test", "/logout"), nil)
			req.Header.Set("X-Forwarded-Proto", "https")
			w := httptest.NewRecorder()
			NewSessionManager("test", time.Hour, test.trust, true).ClearCookie(w, req)
			var plain, partitioned int
			for _, c := range w.Result().Cookies() {
				if c.Name != CookieName || c.MaxAge >= 0 || c.Path != "/" || !c.HttpOnly || c.Value != "" || !c.Expires.Before(time.Now()) {
					t.Fatalf("unexpected expiry attributes: %+v", c)
				}
				if c.Partitioned {
					partitioned++
					if !c.Secure || c.SameSite != http.SameSiteNoneMode {
						t.Fatal("missing CHIPS attributes")
					}
				} else {
					plain++
				}
			}
			if plain != 1 || (partitioned == 1) != test.wantPartitioned {
				t.Fatalf("cleared plain=%d partitioned=%d", plain, partitioned)
			}
		})
	}
}
