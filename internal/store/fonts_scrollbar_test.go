package store

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestScrollbarStyleAndFontFallbackDefaultsValidationAndLegacyState(t *testing.T) {
	// 1. ValidateScrollbarStyle & NormalizeScrollbarStyle
	for _, tc := range []struct {
		raw  string
		want string
		ok   bool
	}{
		{"overlay", ScrollbarStyleOverlay, true},
		{"OVERLAY", ScrollbarStyleOverlay, true},
		{" classic ", ScrollbarStyleClassic, true},
		{"", "", false},
		{"macos", "", false},
	} {
		got, err := ValidateScrollbarStyle(tc.raw)
		if (err == nil) != tc.ok || got != tc.want {
			t.Fatalf("ValidateScrollbarStyle(%q) = (%q, %v), want (%q, ok=%v)", tc.raw, got, err, tc.want, tc.ok)
		}
	}
	if NormalizeScrollbarStyle("") != ScrollbarStyleOverlay || NormalizeScrollbarStyle("classic") != ScrollbarStyleClassic {
		t.Fatal("NormalizeScrollbarStyle unexpected output")
	}

	// 2. ValidateFontFallback & NormalizeFontFallback
	if got, err := ValidateFontFallback(""); err != nil || got != DefaultFontFallback {
		t.Fatalf("empty ValidateFontFallback = (%q, %v), want %q", got, err, DefaultFontFallback)
	}
	if got, err := ValidateFontFallback("  PingFang   SC  "); err != nil || got != "PingFang SC" {
		t.Fatalf("whitespace ValidateFontFallback = (%q, %v), want PingFang SC", got, err)
	}
	for _, bad := range []string{
		"Evil<family>",
		`Bad"Quote`,
		"Bad&Amp",
		"Line\nBreak",
		strings.Repeat("A", MaxFontFallbackRunes+1),
	} {
		if _, err := ValidateFontFallback(bad); err == nil {
			t.Fatalf("ValidateFontFallback(%q) expected error, got nil", bad)
		}
	}

	// 3. Legacy state.json missing scrollbarStyle & fontFallback loads with defaults ("overlay", "HarmonyOS Sans SC")
	dir := t.TempDir()
	legacyJSON := `{"schemaVersion":1,"pwdVer":1,"settings":{"idleTimeoutMin":15,"keepAliveMaxMin":180,"probeMaxConcurrency":2}}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(legacyJSON), 0o600); err != nil {
		t.Fatalf("WriteFile(legacy state.json): %v", err)
	}
	st, err := Open(Options{DataDir: dir, DefaultSettings: DefaultRuntimeSettings()})
	if err != nil {
		t.Fatalf("store.Open on legacy state.json: %v", err)
	}
	_ = st

	rt := st.GetSettings()
	if rt.ScrollbarStyle != ScrollbarStyleOverlay || rt.FontFallback != DefaultFontFallback || rt.FontRevision != 0 {
		t.Fatalf("legacy loaded settings = (%q, %q, rev=%d), want (overlay, %q, 0)", rt.ScrollbarStyle, rt.FontFallback, rt.FontRevision, DefaultFontFallback)
	}

	// 4. UpdateSettings increments FontRevision when FontFallback changes, and preserves when unchanged
	rt.ScrollbarStyle = ScrollbarStyleClassic
	rt.FontFallback = "PingFang SC"
	saved1, err := st.UpdateSettings(rt, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings #1: %v", err)
	}
	if saved1.ScrollbarStyle != ScrollbarStyleClassic || saved1.FontFallback != "PingFang SC" || saved1.FontRevision != 1 {
		t.Fatalf("saved1 = (%q, %q, rev=%d), want (classic, PingFang SC, 1)", saved1.ScrollbarStyle, saved1.FontFallback, saved1.FontRevision)
	}

	// Saving again without changing FontFallback keeps FontRevision=1
	saved2, err := st.UpdateSettings(saved1, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings #2: %v", err)
	}
	if saved2.FontRevision != 1 {
		t.Fatalf("saved2.FontRevision = %d, want 1", saved2.FontRevision)
	}

	// 5. BumpFontRevision increments FontRevision and auto-resets FontFallback if removed custom font is no longer in allowedFallbacks
	bumped, err := st.BumpFontRevision(DefaultFontFallback, []string{"HarmonyOS Sans SC", "MiSans", "Noto Sans CJK SC"}, "font_deleted", "127.0.0.1", "删除自备字体 PingFang.ttc")
	if err != nil {
		t.Fatalf("BumpFontRevision: %v", err)
	}
	if bumped.FontRevision != 2 || bumped.FontFallback != DefaultFontFallback {
		t.Fatalf("after BumpFontRevision = (%q, rev=%d), want (%q, 2)", bumped.FontFallback, bumped.FontRevision, DefaultFontFallback)
	}

	// 6. Per-namespace AppPolicy.ScrollbarStyle override + NamespacesInheritingScrollbarStyle
	_, _, _ = st.CreateAPIKey(CreateKeyInput{Name: "AppA", Namespace: "appa", Scopes: AllScopes}, "127.0.0.1")
	_, _, _ = st.CreateAPIKey(CreateKeyInput{Name: "AppB", Namespace: "appb", Scopes: AllScopes}, "127.0.0.1")

	overlayVal := ScrollbarStyleOverlay
	_, effA, err := st.UpdateAppPolicy("appa", AppPolicy{ScrollbarStyle: &overlayVal}, "管理员", "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateAppPolicy(appa): %v", err)
	}
	if effA.ScrollbarStyle != ScrollbarStyleOverlay {
		t.Fatalf("effA.ScrollbarStyle = %q, want overlay", effA.ScrollbarStyle)
	}
	effB := st.ResolveEffectivePolicy("appb")
	if effB.ScrollbarStyle != ScrollbarStyleClassic {
		t.Fatalf("effB.ScrollbarStyle (inheriting global classic) = %q, want classic", effB.ScrollbarStyle)
	}

	inheriting := st.NamespacesInheritingScrollbarStyle()
	wantInheriting := []string{"appb", StandaloneNamespace}
	if !reflect.DeepEqual(inheriting, wantInheriting) {
		t.Fatalf("NamespacesInheritingScrollbarStyle = %v, want %v", inheriting, wantInheriting)
	}
}
