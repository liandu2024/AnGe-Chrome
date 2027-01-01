package store

import (
	"encoding/json"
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

	// 7. FontLatinFallback defaults to "" (follow CJK), validates/normalizes safely, preserves on partial JSON, clears on explicit "" JSON, and auto-resets on custom delete
	if got, err := ValidateFontLatinFallback(""); err != nil || got != DefaultFontLatinFallback {
		t.Fatalf("empty ValidateFontLatinFallback = (%q, %v), want empty", got, err)
	}
	if got, err := ValidateFontLatinFallback("  SF   Pro  "); err != nil || got != "SF Pro" {
		t.Fatalf("whitespace ValidateFontLatinFallback = (%q, %v), want SF Pro", got, err)
	}
	for _, bad := range []string{"Evil<font>", `Bad"Quote`, "Line\nBreak", strings.Repeat("Z", MaxFontFallbackRunes+1)} {
		if _, err := ValidateFontLatinFallback(bad); err == nil {
			t.Fatalf("ValidateFontLatinFallback(%q) expected error, got nil", bad)
		}
	}
	if st.GetSettings().FontLatinFallback != "" {
		t.Fatalf("default FontLatinFallback = %q, want empty (follow CJK)", st.GetSettings().FontLatinFallback)
	}

	// Set FontLatinFallback = "SF Pro" -> increments FontRevision
	cur := st.GetSettings()
	cur.FontLatinFallback = "SF Pro"
	savedLatin, err := st.UpdateSettings(cur, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(FontLatinFallback=SF Pro): %v", err)
	}
	if savedLatin.FontLatinFallback != "SF Pro" || savedLatin.FontRevision != 3 {
		t.Fatalf("savedLatin = (%q, rev=%d), want (SF Pro, 3)", savedLatin.FontLatinFallback, savedLatin.FontRevision)
	}
	if eff := st.ResolveEffectivePolicy("appb"); eff.FontLatinFallback != "SF Pro" {
		t.Fatalf("effective policy FontLatinFallback = %q, want SF Pro", eff.FontLatinFallback)
	}

	// Partial JSON payload omitting fontLatinFallback must preserve "SF Pro"
	partialJSON := `{"idleTimeoutMin":15,"keepAliveMaxMin":180,"probeMaxConcurrency":2,"fontFallback":"HarmonyOS Sans SC"}`
	var partialIn RuntimeSettings
	if err := json.Unmarshal([]byte(partialJSON), &partialIn); err != nil {
		t.Fatalf("Unmarshal(partialJSON): %v", err)
	}
	savedPartial, err := st.UpdateSettings(partialIn, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(partialJSON): %v", err)
	}
	if savedPartial.FontLatinFallback != "SF Pro" || savedPartial.FontRevision != 3 {
		t.Fatalf("partial JSON clobbered FontLatinFallback: got (%q, rev=%d), want (SF Pro, 3)", savedPartial.FontLatinFallback, savedPartial.FontRevision)
	}

	// BumpFontRevisionWithFallbacks auto-resets FontLatinFallback to "" when removed from allowedLatinFallbacks
	bumpedLatin, err := st.BumpFontRevisionWithFallbacks(
		DefaultFontFallback,
		[]string{"HarmonyOS Sans SC", "MiSans", "Noto Sans CJK SC"},
		[]string{"Inter", "Liberation Sans"},
		"font_deleted",
		"127.0.0.1",
		"删除自备字体 SF-Pro.ttf",
	)
	if err != nil {
		t.Fatalf("BumpFontRevisionWithFallbacks: %v", err)
	}
	if bumpedLatin.FontLatinFallback != "" || bumpedLatin.FontRevision != 4 {
		t.Fatalf("after BumpFontRevisionWithFallbacks = (%q, rev=%d), want (\"\", 4)", bumpedLatin.FontLatinFallback, bumpedLatin.FontRevision)
	}

	// Explicit JSON "fontLatinFallback": "Inter" then explicit "fontLatinFallback": "" resets back to follow CJK
	setInterJSON := `{"idleTimeoutMin":15,"keepAliveMaxMin":180,"probeMaxConcurrency":2,"fontFallback":"HarmonyOS Sans SC","fontLatinFallback":"Inter"}`
	var setInterIn RuntimeSettings
	if err := json.Unmarshal([]byte(setInterJSON), &setInterIn); err != nil {
		t.Fatalf("Unmarshal(setInterJSON): %v", err)
	}
	savedInter, err := st.UpdateSettings(setInterIn, "127.0.0.1")
	if err != nil || savedInter.FontLatinFallback != "Inter" || savedInter.FontRevision != 5 {
		t.Fatalf("savedInter = (%q, rev=%d, err=%v), want (Inter, 5, nil)", savedInter.FontLatinFallback, savedInter.FontRevision, err)
	}

	clearLatinJSON := `{"idleTimeoutMin":15,"keepAliveMaxMin":180,"probeMaxConcurrency":2,"fontFallback":"HarmonyOS Sans SC","fontLatinFallback":""}`
	var clearLatinIn RuntimeSettings
	if err := json.Unmarshal([]byte(clearLatinJSON), &clearLatinIn); err != nil {
		t.Fatalf("Unmarshal(clearLatinJSON): %v", err)
	}
	savedClear, err := st.UpdateSettings(clearLatinIn, "127.0.0.1")
	if err != nil || savedClear.FontLatinFallback != "" || savedClear.FontRevision != 6 {
		t.Fatalf("savedClear = (%q, rev=%d, err=%v), want (\"\", 6, nil)", savedClear.FontLatinFallback, savedClear.FontRevision, err)
	}

	// 8. FontMonoFallback defaults to "" (auto), validates/normalizes safely, preserves on partial JSON, clears on explicit "" JSON, and auto-resets on custom delete
	if got, err := ValidateFontMonoFallback(""); err != nil || got != DefaultFontMonoFallback {
		t.Fatalf("empty ValidateFontMonoFallback = (%q, %v), want empty", got, err)
	}
	if got, err := ValidateFontMonoFallback("  SF   Mono  "); err != nil || got != "SF Mono" {
		t.Fatalf("whitespace ValidateFontMonoFallback = (%q, %v), want SF Mono", got, err)
	}
	for _, bad := range []string{"Evil<mono>", `Bad"Quote`, "Line\nBreak", strings.Repeat("M", MaxFontFallbackRunes+1)} {
		if _, err := ValidateFontMonoFallback(bad); err == nil {
			t.Fatalf("ValidateFontMonoFallback(%q) expected error, got nil", bad)
		}
	}
	if st.GetSettings().FontMonoFallback != "" {
		t.Fatalf("default FontMonoFallback = %q, want empty (auto)", st.GetSettings().FontMonoFallback)
	}

	curMono := st.GetSettings()
	curMono.FontMonoFallback = "SF Mono"
	savedMono, err := st.UpdateSettings(curMono, "127.0.0.1")
	if err != nil || savedMono.FontMonoFallback != "SF Mono" || savedMono.FontRevision != 7 {
		t.Fatalf("savedMono = (%q, rev=%d, err=%v), want (SF Mono, 7, nil)", savedMono.FontMonoFallback, savedMono.FontRevision, err)
	}
	if eff := st.ResolveEffectivePolicy("appb"); eff.FontMonoFallback != "SF Mono" {
		t.Fatalf("effective policy FontMonoFallback = %q, want SF Mono", eff.FontMonoFallback)
	}

	// Partial JSON omitting fontMonoFallback must preserve "SF Mono"
	var partialMonoIn RuntimeSettings
	if err := json.Unmarshal([]byte(partialJSON), &partialMonoIn); err != nil {
		t.Fatalf("Unmarshal(partialJSON): %v", err)
	}
	savedPartialMono, err := st.UpdateSettings(partialMonoIn, "127.0.0.1")
	if err != nil || savedPartialMono.FontMonoFallback != "SF Mono" || savedPartialMono.FontRevision != 7 {
		t.Fatalf("partial JSON clobbered FontMonoFallback: (%q, rev=%d, err=%v)", savedPartialMono.FontMonoFallback, savedPartialMono.FontRevision, err)
	}

	// BumpFontRevisionWithAllFallbacks auto-resets FontMonoFallback to "" when removed from allowedMonoFallbacks
	bumpedMono, err := st.BumpFontRevisionWithAllFallbacks(
		DefaultFontFallback,
		[]string{"HarmonyOS Sans SC", "MiSans", "Noto Sans CJK SC"},
		[]string{"Inter", "Liberation Sans"},
		[]string{"JetBrains Mono", "Liberation Mono", "Noto Sans Mono CJK SC"},
		"font_deleted",
		"127.0.0.1",
		"删除自备字体 SF-Mono.otf",
	)
	if err != nil || bumpedMono.FontMonoFallback != "" || bumpedMono.FontRevision != 8 {
		t.Fatalf("after BumpFontRevisionWithAllFallbacks = (%q, rev=%d, err=%v), want (\"\", 8, nil)", bumpedMono.FontMonoFallback, bumpedMono.FontRevision, err)
	}

	// Explicit JSON set "JetBrains Mono" then clear to ""
	setJBJSON := `{"idleTimeoutMin":15,"keepAliveMaxMin":180,"probeMaxConcurrency":2,"fontFallback":"HarmonyOS Sans SC","fontMonoFallback":"JetBrains Mono"}`
	var setJBIn RuntimeSettings
	if err := json.Unmarshal([]byte(setJBJSON), &setJBIn); err != nil {
		t.Fatalf("Unmarshal(setJBJSON): %v", err)
	}
	savedJB, err := st.UpdateSettings(setJBIn, "127.0.0.1")
	if err != nil || savedJB.FontMonoFallback != "JetBrains Mono" || savedJB.FontRevision != 9 {
		t.Fatalf("savedJB = (%q, rev=%d, err=%v), want (JetBrains Mono, 9, nil)", savedJB.FontMonoFallback, savedJB.FontRevision, err)
	}
	clearMonoJSON := `{"idleTimeoutMin":15,"keepAliveMaxMin":180,"probeMaxConcurrency":2,"fontFallback":"HarmonyOS Sans SC","fontMonoFallback":""}`
	var clearMonoIn RuntimeSettings
	if err := json.Unmarshal([]byte(clearMonoJSON), &clearMonoIn); err != nil {
		t.Fatalf("Unmarshal(clearMonoJSON): %v", err)
	}
	savedClearMono, err := st.UpdateSettings(clearMonoIn, "127.0.0.1")
	if err != nil || savedClearMono.FontMonoFallback != "" || savedClearMono.FontRevision != 10 {
		t.Fatalf("savedClearMono = (%q, rev=%d, err=%v), want (\"\", 10, nil)", savedClearMono.FontMonoFallback, savedClearMono.FontRevision, err)
	}
}
