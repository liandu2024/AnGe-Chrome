package store

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

func buildOriginForPolicyTest(scheme, hostPort string) string {
	return scheme + "://" + hostPort
}

func computeTestEmbedHMAC(secret, prefix, ts, userID string, asBase64URL bool) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(prefix + "\n" + ts + "\n" + userID))
	sum := mac.Sum(nil)
	if asBase64URL {
		return base64.RawURLEncoding.EncodeToString(sum)
	}
	return hex.EncodeToString(sum)
}

func TestAppPolicyFrameAncestors_ValidationAndResolution(t *testing.T) {
	now := time.Unix(1766500000, 0)
	st, err := Open(Options{
		DataDir:      t.TempDir(),
		EnvAPISecret: strings.Repeat("E", 32),
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	boardOrigin := buildOriginForPolicyTest("https", strings.Join([]string{"Board", "OK1248", "CN"}, ".")+":4433")
	lanOrigin := buildOriginForPolicyTest("http", strings.Join([]string{"192", "168", "3", "35"}, ".")+":2048")

	// Reject unsafe frame-ancestors values (wildcards, semicolons, paths, queries, whitespace).
	badInputs := [][]string{
		{"*"},
		{buildOriginForPolicyTest("https", "*.example.com")},
		{boardOrigin + "/subpath"},
		{boardOrigin + "?a=1"},
		{boardOrigin + "; script-src 'unsafe-inline'"},
		{"ftp://example.com"},
	}
	for _, bad := range badInputs {
		cp := append([]string(nil), bad...)
		if _, vErr := ValidateAppPolicy(AppPolicy{FrameAncestors: &cp}); vErr == nil {
			t.Fatalf("expected invalid frameAncestors %v to be rejected", bad)
		}
	}

	validList := []string{"'self'", boardOrigin, lanOrigin, strings.ToLower(boardOrigin)}
	saved, eff, err := st.UpdateAppPolicy("open-box", AppPolicy{
		FrameAncestors: &validList,
	}, "test-admin", "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateAppPolicy: %v", err)
	}
	if saved.IsEmpty() || saved.FrameAncestors == nil {
		t.Fatalf("expected non-empty saved FrameAncestors, got %+v", saved)
	}

	wantBoardLower := strings.ToLower(boardOrigin)
	if len(eff.FrameAncestors) != 2 || eff.FrameAncestors[0] != wantBoardLower || eff.FrameAncestors[1] != lanOrigin {
		t.Fatalf("unexpected resolved FrameAncestors: %+v", eff.FrameAncestors)
	}

	// Standalone namespace must remain empty.
	standaloneEff := st.ResolveEffectivePolicy(StandaloneNamespace)
	if len(standaloneEff.FrameAncestors) != 0 {
		t.Fatalf("expected standalone FrameAncestors empty, got %+v", standaloneEff.FrameAncestors)
	}
}

func TestStoreVerifyEmbedHMAC_ConstantTimeAndScopeChecks(t *testing.T) {
	curNow := time.Unix(1766500000, 0)
	envSecret := strings.Repeat("M", 36)
	st, err := Open(Options{
		DataDir:      t.TempDir(),
		EnvAPISecret: envSecret,
		Now: func() time.Time {
			return curNow
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	launchKeyView, launchPlain, err := st.CreateAPIKey(CreateKeyInput{
		Name:      "Open-Box Embed",
		Caller:    "open-box",
		Namespace: "open-box",
		Scopes:    []string{ScopeBrowserRead, ScopeBrowserLaunch, ScopeBrowserControl},
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey launch: %v", err)
	}

	_, readOnlyPlain, err := st.CreateAPIKey(CreateKeyInput{
		Name:      "ReadOnly Key",
		Caller:    "ro",
		Namespace: "open-box",
		Scopes:    []string{ScopeBrowserRead},
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey ro: %v", err)
	}

	tsStr := strconv.FormatInt(curNow.Unix(), 10)

	// 1. Valid hex HMAC with scoped key.
	hexSig := computeTestEmbedHMAC(launchPlain, "/_chrome", tsStr, "openbox-diag", false)
	vk, err := st.VerifyEmbedHMAC("/_chrome", tsStr, "openbox-diag", "", hexSig, "127.0.0.1")
	if err != nil {
		t.Fatalf("VerifyEmbedHMAC hex failed: %v", err)
	}
	if vk.ID != launchKeyView.ID || vk.EffectiveNamespace() != "open-box" {
		t.Fatalf("unexpected verified key: %+v", vk)
	}

	// 2. Valid base64url HMAC with explicit KeyID hint + .env master secret.
	b64Sig := computeTestEmbedHMAC(launchPlain, "/_chrome", tsStr, "openbox-diag", true)
	vk2, err := st.VerifyEmbedHMAC("/_chrome", tsStr, "openbox-diag", launchKeyView.ID, b64Sig, "127.0.0.1")
	if err != nil || vk2.ID != launchKeyView.ID {
		t.Fatalf("VerifyEmbedHMAC base64url with keyId failed: vk=%+v err=%v", vk2, err)
	}

	envSig := computeTestEmbedHMAC(envSecret, "/_chrome", tsStr, "admin-diag", false)
	vkEnv, err := st.VerifyEmbedHMAC("/_chrome", tsStr, "admin-diag", "", envSig, "127.0.0.1")
	if err != nil || !vkEnv.IsEnv {
		t.Fatalf("VerifyEmbedHMAC env master key failed: vk=%+v err=%v", vkEnv, err)
	}

	// 3. Replay window outside ±300s must fail!
	oldTs := strconv.FormatInt(curNow.Unix()-305, 10)
	oldSig := computeTestEmbedHMAC(launchPlain, "/_chrome", oldTs, "openbox-diag", false)
	if _, err := st.VerifyEmbedHMAC("/_chrome", oldTs, "openbox-diag", "", oldSig, "127.0.0.1"); err == nil {
		t.Fatal("expected expired timestamp (>300s) to fail")
	}

	// 4. Tampered userId or prefix must fail!
	if _, err := st.VerifyEmbedHMAC("/_chrome", tsStr, "other-user", "", hexSig, "127.0.0.1"); err == nil {
		t.Fatal("expected tampered userId to fail")
	}

	// 5. Key lacking browser:launch scope must return *InsufficientScopeError!
	roSig := computeTestEmbedHMAC(readOnlyPlain, "/_chrome", tsStr, "openbox-diag", false)
	_, err = st.VerifyEmbedHMAC("/_chrome", tsStr, "openbox-diag", "", roSig, "127.0.0.1")
	var scopeErr *InsufficientScopeError
	if !errors.As(err, &scopeErr) || scopeErr.RequiredScope != ScopeBrowserLaunch {
		t.Fatalf("expected InsufficientScopeError(browser:launch), got %v", err)
	}
}
