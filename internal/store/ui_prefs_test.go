package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateAndNormalizeUILangAndUIRadius(t *testing.T) {
	validCases := []struct {
		raw  string
		want string
	}{
		{"", UILangAuto},
		{"auto", UILangAuto},
		{"AUTO", UILangAuto},
		{" system ", UILangAuto},
		{"zh-CN", UILangZhCN},
		{"zh_cn", UILangZhCN},
		{"ZH-SG", UILangZhCN},
		{"zh-Hans", UILangZhCN},
		{"zh-Hans-CN", UILangZhCN},
		{"zh", UILangZhCN},
		{"zh-TW", UILangZhTW},
		{"zh_tw", UILangZhTW},
		{"ZH-HK", UILangZhTW},
		{"zh-mo", UILangZhTW},
		{"zh-Hant", UILangZhTW},
		{"zh-Hant-TW", UILangZhTW},
		{"en", UILangEN},
		{"EN", UILangEN},
		{"en-US", UILangEN},
		{"en_gb", UILangEN},
	}
	for _, tc := range validCases {
		got, err := ValidateUILang(tc.raw)
		if err != nil {
			t.Fatalf("ValidateUILang(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ValidateUILang(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if norm := NormalizeUILang(tc.raw); norm != tc.want {
			t.Fatalf("NormalizeUILang(%q) = %q, want %q", tc.raw, norm, tc.want)
		}
	}

	for _, bad := range []string{"ja", "ja-JP", "fr-FR", "de", "es-ES", "unknown"} {
		if _, err := ValidateUILang(bad); err == nil {
			t.Fatalf("ValidateUILang(%q) expected error, got nil", bad)
		}
		if norm := NormalizeUILang(bad); norm != UILangAuto {
			t.Fatalf("NormalizeUILang(%q) = %q, want fallback %q", bad, norm, UILangAuto)
		}
	}

	radiusCases := []struct {
		in   int
		want int
	}{
		{-10, MinUIRadius},
		{-1, MinUIRadius},
		{0, 0},
		{8, 8},
		{16, DefaultUIRadius},
		{24, 24},
		{28, MaxUIRadius},
		{29, MaxUIRadius},
		{999, MaxUIRadius},
	}
	for _, rc := range radiusCases {
		if got := NormalizeUIRadius(rc.in); got != rc.want {
			t.Fatalf("NormalizeUIRadius(%d) = %d, want %d", rc.in, got, rc.want)
		}
	}
}

func TestRuntimeSettingsUILangAndUIRadiusZeroPersistenceReloadAndBounds(t *testing.T) {
	def := normalizeDefaultSettings(RuntimeSettings{}, false)
	if def.UILang != UILangAuto || def.UIRadius != DefaultUIRadius {
		t.Fatalf("normalizeDefaultSettings() UI prefs = (%q, %d), want (%q, %d)", def.UILang, def.UIRadius, UILangAuto, DefaultUIRadius)
	}

	// 1. Legacy JSON omitting uiLang & uiRadius must default to ("auto", 16)
	var omitted RuntimeSettings
	if err := json.Unmarshal([]byte(`{"idleTimeoutMin":15,"disconnectGraceSec":60,"keepAliveMaxMin":120,"probeMaxConcurrency":2}`), &omitted); err != nil {
		t.Fatalf("Unmarshal omitted UI prefs: %v", err)
	}
	if omitted.UIRadius != DefaultUIRadius || omitted.uiRadiusSet {
		t.Fatalf("omitted uiRadius = (%d, set=%v), want (%d, false)", omitted.UIRadius, omitted.uiRadiusSet, DefaultUIRadius)
	}

	// 2. Explicit "uiRadius": 0 in JSON must preserve 0 (never overwritten to 16!)
	var explicitZero RuntimeSettings
	if err := json.Unmarshal([]byte(`{"idleTimeoutMin":15,"disconnectGraceSec":60,"keepAliveMaxMin":120,"probeMaxConcurrency":2,"uiLang":"zh-TW","uiRadius":0}`), &explicitZero); err != nil {
		t.Fatalf("Unmarshal explicit uiRadius=0: %v", err)
	}
	if explicitZero.UIRadius != 0 || !explicitZero.uiRadiusSet || explicitZero.UILang != UILangZhTW {
		t.Fatalf("explicit uiRadius=0 unmarshaled to (%+v, set=%v), want radius=0 set=true lang=zh-TW", explicitZero, explicitZero.uiRadiusSet)
	}

	// 3. Persist explicit uiRadius=0 to state.json, close store, reopen from disk, and verify 0 survives intact!
	dataDir := t.TempDir()
	st, err := Open(Options{
		DataDir:       dataDir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open initial store: %v", err)
	}
	if st.UILang() != UILangAuto || st.UIRadius() != DefaultUIRadius {
		t.Fatalf("initial store UI prefs = (%q, %d), want (auto, 16)", st.UILang(), st.UIRadius())
	}

	// Validation errors on out-of-range UIRadius and invalid UILang
	badLow := st.GetSettings().WithUIRadius(-1)
	if _, err := st.UpdateSettings(badLow, "127.0.0.1"); err == nil {
		t.Fatal("expected validation error for uiRadius=-1")
	}
	badHigh := st.GetSettings().WithUIRadius(29)
	if _, err := st.UpdateSettings(badHigh, "127.0.0.1"); err == nil {
		t.Fatal("expected validation error for uiRadius=29")
	}
	badLang := st.GetSettings()
	badLang.UILang = "ja-JP"
	if _, err := st.UpdateSettings(badLang, "127.0.0.1"); err == nil {
		t.Fatal("expected validation error for uiLang=ja-JP")
	}

	// Update via JSON-decoded payload with explicit uiRadius=0 and uiLang="zh_tw"
	curBytes, err := json.Marshal(st.GetSettings())
	if err != nil {
		t.Fatalf("Marshal settings: %v", err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(curBytes, &rawMap); err != nil {
		t.Fatalf("Unmarshal map: %v", err)
	}
	rawMap["uiLang"] = "zh_tw"
	rawMap["uiRadius"] = 0
	patchedBytes, _ := json.Marshal(rawMap)

	var nextZero RuntimeSettings
	if err := json.Unmarshal(patchedBytes, &nextZero); err != nil {
		t.Fatalf("Unmarshal patched settings: %v", err)
	}
	saved, err := st.UpdateSettings(nextZero, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(uiLang=zh_tw, uiRadius=0): %v", err)
	}
	if saved.UILang != UILangZhTW || saved.UIRadius != 0 || st.UILang() != UILangZhTW || st.UIRadius() != 0 {
		t.Fatalf("after UpdateSettings(0): saved=(%q,%d) store=(%q,%d), want (zh-TW, 0)", saved.UILang, saved.UIRadius, st.UILang(), st.UIRadius())
	}

	// Verify audit entry mentions language and corner radius
	audits := st.ListAudit(AuditCategoryControl, 10)
	if len(audits) == 0 || !strings.Contains(audits[0].Detail, "语言=zh-TW") || !strings.Contains(audits[0].Detail, "圆角=0px") {
		t.Fatalf("expected SETTINGS_UPDATE audit detail to include 语言=zh-TW & 圆角=0px, got %+v", audits)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	// Verify state.json on disk explicitly contains "uiRadius": 0
	diskBytes, err := os.ReadFile(filepath.Join(dataDir, "state.json"))
	if err != nil {
		t.Fatalf("ReadFile state.json: %v", err)
	}
	if !strings.Contains(string(diskBytes), `"uiRadius": 0`) && !strings.Contains(string(diskBytes), `"uiRadius":0`) {
		t.Fatalf("state.json missing explicit uiRadius:0:\n%s", string(diskBytes))
	}

	// Re-open from disk and confirm uiRadius is STILL 0 (not reset to 16!)
	stReload, err := Open(Options{
		DataDir:       dataDir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open reloaded store: %v", err)
	}
	defer stReload.Close()

	if stReload.UILang() != UILangZhTW || stReload.UIRadius() != 0 {
		t.Fatalf("reloaded store UI prefs = (%q, %d), want (%q, 0)", stReload.UILang(), stReload.UIRadius(), UILangZhTW)
	}

	// Also test legacy state.json on disk that lacks uiLang & uiRadius fields -> upgrades cleanly to ("auto", 16)
	legacyDir := t.TempDir()
	legacyJSON := `{"version":1,"initialized":false,"settings":{"idleTimeoutMin":15,"disconnectGraceSec":60,"keepAliveMaxMin":120,"probeMaxConcurrency":2}}`
	if err := os.WriteFile(filepath.Join(legacyDir, "state.json"), []byte(legacyJSON), 0o600); err != nil {
		t.Fatalf("WriteFile legacy state.json: %v", err)
	}
	stLegacy, err := Open(Options{
		DataDir:       legacyDir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open legacy store: %v", err)
	}
	defer stLegacy.Close()
	if stLegacy.UILang() != UILangAuto || stLegacy.UIRadius() != DefaultUIRadius {
		t.Fatalf("legacy upgraded store UI prefs = (%q, %d), want (auto, 16)", stLegacy.UILang(), stLegacy.UIRadius())
	}
}
