package store

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"ange-chrome/internal/config"
)

func buildStoreTestURL(scheme, host, path, rawQuery string) string {
	return (&url.URL{Scheme: scheme, Host: host, Path: path, RawQuery: rawQuery}).String()
}

func TestParseChromeExtensionInputAndValidation(t *testing.T) {
	cwsHost := strings.Join([]string{"chromewebstore", "google", "com"}, ".")
	legacyHost := strings.Join([]string{"chrome", "google", "com"}, ".")

	cwsModern := buildStoreTestURL("https", cwsHost, "/detail/adguard-adblocker/"+AdGuardExtensionID, "hl=zh-CN")
	cwsLegacy := buildStoreTestURL("https", legacyHost, "/webstore/detail/immersive-translate/bpoadfkcbjbfhfodiogcnhhhpibjhbnh", "")
	cwsNoSlug := buildStoreTestURL("https", cwsHost, "/detail/dhdgffkkebhmkfjojejmpbldmpobfkfo/", "")
	cwsNoScheme := cwsHost + "/detail/dark-reader/eimadpbcbfnmbkopoojfekhnkhdbieeh"

	cases := []struct {
		raw      string
		wantID   string
		wantName string
		wantOK   bool
	}{
		{AdGuardExtensionID, AdGuardExtensionID, "", true},
		{"  " + strings.ToUpper(AdGuardExtensionID) + "  ", AdGuardExtensionID, "", true},
		{cwsModern, AdGuardExtensionID, "adguard adblocker", true},
		{cwsLegacy, "bpoadfkcbjbfhfodiogcnhhhpibjhbnh", "immersive translate", true},
		{cwsNoSlug, "dhdgffkkebhmkfjojejmpbldmpobfkfo", "", true},
		{cwsNoScheme, "eimadpbcbfnmbkopoojfekhnkhdbieeh", "dark reader", true},
		// Rejections & injection attempts
		{"", "", "", false},
		{"shortid", "", "", false},
		{AdGuardExtensionID + ";evil", "", "", false},
		{"qgnkhhnnamicmpeenaelnjfhikgbkllg", "", "", false}, // 'q' is outside Chrome's a-p base16 alphabet
		{"0123456789abcdef0123456789abcdef", "", "", false}, // digits 0-9 are outside a-p
		{buildStoreTestURL("https", "evil.example", "/detail/slug/"+AdGuardExtensionID, ""), "", "", false},
		{buildStoreTestURL("https", legacyHost, "/not-webstore/detail/"+AdGuardExtensionID, ""), "", "", false},
	}

	for _, tc := range cases {
		gotID, gotName, ok := ParseChromeExtensionInput(tc.raw)
		if ok != tc.wantOK || gotID != tc.wantID || gotName != tc.wantName {
			t.Fatalf("ParseChromeExtensionInput(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.raw, gotID, gotName, ok, tc.wantID, tc.wantName, tc.wantOK)
		}
	}

	// Validate deduplication, name/note length truncation, and updateUrl policy-injection rejection.
	customUpdate := buildStoreTestURL("https", "updates.adguard.example", "/crx", "")
	clean, err := ValidateChromeExtensionsSettings(ChromeExtensionsSettings{
		Items: []ChromeExtensionItem{
			{
				ID:      strings.ToUpper(AdGuardExtensionID),
				Name:    strings.Repeat("甲", 100),
				Note:    strings.Repeat("乙", 200),
				Enabled: true,
			},
			{
				ID:      AdGuardExtensionID, // duplicate must be dropped
				Name:    "Duplicate",
				Enabled: false,
			},
			{
				ID:        "bpoadfkcbjbfhfodiogcnhhhpibjhbnh",
				Name:      "沉浸式翻译",
				Enabled:   false,
				UpdateURL: customUpdate,
			},
		},
	})
	if err != nil {
		t.Fatalf("ValidateChromeExtensionsSettings valid input failed: %v", err)
	}
	if !clean.Configured || len(clean.Items) != 2 {
		t.Fatalf("expected 2 deduplicated items with Configured=true, got %+v", clean)
	}
	if len([]rune(clean.Items[0].Name)) != 80 || len([]rune(clean.Items[0].Note)) != 160 || !clean.Items[0].Builtin {
		t.Fatalf("expected Name=80 runes, Note=160 runes, Builtin=true, got name=%d note=%d builtin=%v",
			len([]rune(clean.Items[0].Name)), len([]rune(clean.Items[0].Note)), clean.Items[0].Builtin)
	}
	if clean.Items[1].UpdateURL != customUpdate {
		t.Fatalf("expected custom https updateUrl preserved, got %q", clean.Items[1].UpdateURL)
	}

	// Reject http:// or semicolon-injected updateUrl
	for _, badUpd := range []string{
		buildStoreTestURL("http", "insecure.example", "/crx", ""),
		DefaultChromeExtensionUpdateURL + ";injected",
		DefaultChromeExtensionUpdateURL + " withspace",
	} {
		_, err := ValidateChromeExtensionsSettings(ChromeExtensionsSettings{
			Configured: true,
			Items: []ChromeExtensionItem{
				{ID: AdGuardExtensionID, Enabled: true, UpdateURL: badUpd},
			},
		})
		if !errors.Is(err, ErrInvalidChromeExtensionUpdateURL) {
			t.Fatalf("expected ErrInvalidChromeExtensionUpdateURL for %q, got %v", badUpd, err)
		}
	}
}

func TestChromeExtensionsDefaultBackfillEmptyPersistenceAndManagedPolicyJSON(t *testing.T) {
	// 1. Fresh Store via NewFromConfig defaults ImmersiveMethod to "app" and pre-installs enabled AdGuard.
	dir1 := t.TempDir()
	st1, err := NewFromConfig(&config.Config{
		DataDir:           dir1,
		IdleTimeout:       15 * time.Minute,
		DisconnectGrace:   60 * time.Second,
		KeepAliveMaxMin:   360,
		MaxActiveBrowsers: 2,
		DefaultUIMode:     UIModeImmersive,
	})
	if err != nil {
		t.Fatalf("NewFromConfig: %v", err)
	}
	got1 := st1.GetSettings()
	if got1.ImmersiveMethod != ImmersiveMethodApp {
		t.Fatalf("NewFromConfig ImmersiveMethod = %q, want %q", got1.ImmersiveMethod, ImmersiveMethodApp)
	}
	if !got1.ChromeExtensions.Configured || len(got1.ChromeExtensions.Items) != 1 ||
		got1.ChromeExtensions.Items[0].ID != AdGuardExtensionID || !got1.ChromeExtensions.Items[0].Enabled {
		t.Fatalf("expected fresh store to pre-install enabled AdGuard, got %+v", got1.ChromeExtensions)
	}
	eff1 := st1.ResolveEffectivePolicy("ange-panel")
	if len(eff1.ChromeExtensions.Items) != 1 || eff1.ChromeExtensions.Items[0].ID != AdGuardExtensionID {
		t.Fatalf("expected ResolveEffectivePolicy to propagate global ChromeExtensions, got %+v", eff1.ChromeExtensions)
	}

	// Explicitly clearing all extensions (Configured: true, Items: []) MUST persist across Store reopen without re-adding AdGuard!
	got1.ChromeExtensions = ChromeExtensionsSettings{
		Configured: true,
		Items:      []ChromeExtensionItem{},
	}
	if _, err := st1.UpdateSettings(got1, "127.0.0.1"); err != nil {
		t.Fatalf("UpdateSettings(empty extensions): %v", err)
	}
	auditEntries := st1.ListAudit(AuditCategoryControl, 10)
	if len(auditEntries) == 0 || !strings.Contains(auditEntries[0].Detail, "通用插件=0/0启用") {
		t.Fatalf("expected SETTINGS_UPDATE audit entry to contain 通用插件=0/0启用, got %+v", auditEntries)
	}
	_ = st1.Close()

	st1Reopened, err := Open(Options{DataDir: dir1, FlushInterval: time.Hour})
	if err != nil {
		t.Fatalf("reopen dir1: %v", err)
	}
	defer st1Reopened.Close()
	reopenedExt := st1Reopened.GetSettings().ChromeExtensions
	if !reopenedExt.Configured || len(reopenedExt.Items) != 0 {
		t.Fatalf("explicitly cleared ChromeExtensions must stay empty after reopen, got %+v", reopenedExt)
	}

	// 2. Legacy state.json without chromeExtensions field and with explicit immersiveMethod="crop"
	// MUST backfill default AdGuard while preserving explicit immersiveMethod="crop"!
	dirLegacy := t.TempDir()
	legacyPayload, _ := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"pwdVer":        1,
		"settings": map[string]any{
			"idleTimeoutMin":      15,
			"disconnectGraceSec":  120,
			"keepAliveMaxMin":     360,
			"probeMaxConcurrency": 2,
			"immersiveMethod":     "crop",
		},
	})
	if err := os.WriteFile(filepath.Join(dirLegacy, stateFileName), legacyPayload, 0o600); err != nil {
		t.Fatalf("write legacy state.json: %v", err)
	}
	stLegacy, err := Open(Options{DataDir: dirLegacy, FlushInterval: time.Hour})
	if err != nil {
		t.Fatalf("open legacy store: %v", err)
	}
	defer stLegacy.Close()
	legSet := stLegacy.GetSettings()
	if legSet.ImmersiveMethod != ImmersiveMethodCrop {
		t.Fatalf("legacy explicit immersiveMethod=crop must be preserved, got %q", legSet.ImmersiveMethod)
	}
	if !legSet.ChromeExtensions.Configured || len(legSet.ChromeExtensions.Items) != 1 ||
		legSet.ChromeExtensions.Items[0].ID != AdGuardExtensionID || !legSet.ChromeExtensions.Items[0].Enabled {
		t.Fatalf("legacy state.json missing chromeExtensions must backfill enabled AdGuard, got %+v", legSet.ChromeExtensions)
	}

	// 3. BuildChromeManagedPolicyWithExtensions & WriteChromeManagedPolicyFileWithExtensions
	customUpd := buildStoreTestURL("https", "mirror.example", "/crx", "")
	polMap := BuildChromeManagedPolicyWithExtensions(DefaultChromeSyncSettings(), ChromeExtensionsSettings{
		Configured: true,
		Items: []ChromeExtensionItem{
			{ID: AdGuardExtensionID, Enabled: true},
			{ID: "bpoadfkcbjbfhfodiogcnhhhpibjhbnh", Enabled: false}, // disabled -> excluded
			{ID: "dhdgffkkebhmkfjojejmpbldmpobfkfo", Enabled: true, UpdateURL: customUpd},
		},
	})
	wantForcelist := []string{
		AdGuardExtensionID + ";" + DefaultChromeExtensionUpdateURL,
		"dhdgffkkebhmkfjojejmpbldmpobfkfo;" + customUpd,
	}
	gotForcelist, ok := polMap["ExtensionInstallForcelist"].([]string)
	if !ok || !reflect.DeepEqual(gotForcelist, wantForcelist) {
		t.Fatalf("ExtensionInstallForcelist = %#v, want %#v", polMap["ExtensionInstallForcelist"], wantForcelist)
	}

	polDir := t.TempDir()
	if err := WriteChromeManagedPolicyFileWithExtensions(polDir, ChromeManagedPolicyFileName, DefaultChromeSyncSettings(), ChromeExtensionsSettings{
		Configured: true,
		Items:      []ChromeExtensionItem{{ID: AdGuardExtensionID, Enabled: false}},
	}); err != nil {
		t.Fatalf("WriteChromeManagedPolicyFileWithExtensions: %v", err)
	}
	rawPol, err := os.ReadFile(filepath.Join(polDir, ChromeManagedPolicyFileName))
	if err != nil {
		t.Fatalf("read policy file: %v", err)
	}
	if !strings.Contains(string(rawPol), `"ExtensionInstallForcelist": []`) {
		t.Fatalf("expected empty ExtensionInstallForcelist: [] when all items disabled, got:\n%s", string(rawPol))
	}
}

func TestAppPolicyEnabledExtensionIDsMergeSummaryAndValidation(t *testing.T) {
	const (
		extDarkReader = "eimadpbcbfnmbkopoojfekhnkhdbieeh"
		extImmersive  = "bpoadfkcbjbfhfodiogcnhhhpibjhbnh"
	)

	// 1. ValidateAppPolicy: rejects invalid IDs, normalizes uppercase/duplicates, preserves non-nil empty slice.
	for _, bad := range []string{"", "not-32-chars", "0123456789abcdef0123456789abcdef", AdGuardExtensionID + ";evil"} {
		badSlice := []string{bad}
		if _, err := ValidateAppPolicy(AppPolicy{EnabledExtensionIDs: &badSlice}); !errors.Is(err, ErrInvalidChromeExtensionID) {
			t.Fatalf("ValidateAppPolicy(%q) err = %v, want ErrInvalidChromeExtensionID", bad, err)
		}
	}

	emptySlice := []string{}
	cleanEmpty, err := ValidateAppPolicy(AppPolicy{EnabledExtensionIDs: &emptySlice})
	if err != nil {
		t.Fatalf("ValidateAppPolicy(empty slice) failed: %v", err)
	}
	if cleanEmpty.IsEmpty() || cleanEmpty.EnabledExtensionIDs == nil || len(*cleanEmpty.EnabledExtensionIDs) != 0 {
		t.Fatalf("expected non-nil empty slice preserved, got %+v", cleanEmpty)
	}
	if gotSum := SummarizeAppPolicy(cleanEmpty); !reflect.DeepEqual(gotSum, []string{"插件:已停用"}) {
		t.Fatalf("SummarizeAppPolicy(empty allowlist) = %v, want [插件:已停用]", gotSum)
	}

	dupSlice := []string{"  " + strings.ToUpper(AdGuardExtensionID) + " ", extDarkReader, AdGuardExtensionID}
	cleanDup, err := ValidateAppPolicy(AppPolicy{EnabledExtensionIDs: &dupSlice})
	if err != nil {
		t.Fatalf("ValidateAppPolicy(dupSlice) failed: %v", err)
	}
	if cleanDup.EnabledExtensionIDs == nil || !reflect.DeepEqual(*cleanDup.EnabledExtensionIDs, []string{AdGuardExtensionID, extDarkReader}) {
		t.Fatalf("expected deduplicated lowercase IDs, got %#v", cleanDup.EnabledExtensionIDs)
	}
	if gotSum := SummarizeAppPolicy(cleanDup); !reflect.DeepEqual(gotSum, []string{"插件:2项"}) {
		t.Fatalf("SummarizeAppPolicy(2 items) = %v, want [插件:2项]", gotSum)
	}

	// Verify Clone deep-copies *EnabledExtensionIDs without sharing backing array.
	cloned := cleanDup.Clone()
	(*cloned.EnabledExtensionIDs)[0] = extImmersive
	if (*cleanDup.EnabledExtensionIDs)[0] != AdGuardExtensionID {
		t.Fatalf("AppPolicy.Clone must deep-copy EnabledExtensionIDs slice")
	}

	// 2. Store persistence & ResolveEffectivePolicy intersection semantics (global enabled × namespace allowlist).
	dir := t.TempDir()
	st, err := NewFromConfig(&config.Config{
		DataDir:           dir,
		IdleTimeout:       15 * time.Minute,
		DisconnectGrace:   60 * time.Second,
		KeepAliveMaxMin:   360,
		MaxActiveBrowsers: 2,
		DefaultUIMode:     UIModeImmersive,
	})
	if err != nil {
		t.Fatalf("NewFromConfig: %v", err)
	}
	defer st.Close()

	// Configure global extensions: AdGuard (enabled) + Dark Reader (enabled).
	baseSet := st.GetSettings()
	baseSet.ChromeExtensions = ChromeExtensionsSettings{
		Configured: true,
		Items: []ChromeExtensionItem{
			{ID: AdGuardExtensionID, Name: "AdGuard 广告拦截器", Enabled: true, Builtin: true},
			{ID: extDarkReader, Name: "Dark Reader", Enabled: true},
		},
	}
	if _, err := st.UpdateSettings(baseSet, "127.0.0.1"); err != nil {
		t.Fatalf("UpdateSettings(2 global extensions): %v", err)
	}

	enabledIDsOf := func(cfg ChromeExtensionsSettings) []string {
		out := []string{}
		for _, item := range cfg.Items {
			if item.Enabled {
				out = append(out, item.ID)
			}
		}
		return out
	}

	// Inheriting namespace ("ange-panel", EnabledExtensionIDs == nil) receives both globally enabled extensions.
	effInh := st.ResolveEffectivePolicy("ange-panel")
	if got := enabledIDsOf(effInh.ChromeExtensions); !reflect.DeepEqual(got, []string{AdGuardExtensionID, extDarkReader}) {
		t.Fatalf("inheriting namespace enabled IDs = %v, want [AdGuard DarkReader]", got)
	}

	// Subset override on "custom-c": only AdGuard enabled.
	onlyAdGuard := []string{AdGuardExtensionID}
	if _, effSub, err := st.UpdateAppPolicy("custom-c", AppPolicy{EnabledExtensionIDs: &onlyAdGuard}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAppPolicy(onlyAdGuard): %v", err)
	} else {
		if got := enabledIDsOf(effSub.ChromeExtensions); !reflect.DeepEqual(got, []string{AdGuardExtensionID}) {
			t.Fatalf("subset namespace enabled IDs = %v, want [AdGuard]", got)
		}
		if ChromeExtensionsEqual(effInh.ChromeExtensions, effSub.ChromeExtensions) {
			t.Fatalf("ChromeExtensionsEqual must detect effective Enabled difference")
		}
	}

	// Empty allowlist on "open-box": all extensions disabled & ExtensionInstallForcelist == [].
	noneSlice := []string{}
	if savedOv, effNone, err := st.UpdateAppPolicy("open-box", AppPolicy{EnabledExtensionIDs: &noneSlice}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAppPolicy(noneSlice): %v", err)
	} else {
		if savedOv.EnabledExtensionIDs == nil || len(*savedOv.EnabledExtensionIDs) != 0 {
			t.Fatalf("expected non-nil empty EnabledExtensionIDs override, got %+v", savedOv)
		}
		if got := enabledIDsOf(effNone.ChromeExtensions); len(got) != 0 {
			t.Fatalf("empty allowlist namespace enabled IDs = %v, want []", got)
		}
		polMap := BuildChromeManagedPolicyWithExtensions(effNone.ChromeSync, effNone.ChromeExtensions)
		if fl, ok := polMap["ExtensionInstallForcelist"].([]string); !ok || len(fl) != 0 {
			t.Fatalf("expected ExtensionInstallForcelist == [], got %#v", polMap["ExtensionInstallForcelist"])
		}
	}
	audits := st.ListAudit(AuditCategoryControl, 5)
	if len(audits) == 0 || !strings.Contains(audits[0].Detail, "插件:已停用") {
		t.Fatalf("expected APP_POLICY_UPDATE audit detail to include 插件:已停用, got %+v", audits)
	}

	// Global adds a 3rd extension (Immersive Translate) AND disables AdGuard globally:
	// - inheriting "ange-panel" automatically gets [DarkReader, Immersive]
	// - "custom-c" (allowlist=[AdGuard]) gets [] because AdGuard was disabled globally!
	// - "open-box" (allowlist=[]) stays []
	nextSet := st.GetSettings()
	nextSet.ChromeExtensions = ChromeExtensionsSettings{
		Configured: true,
		Items: []ChromeExtensionItem{
			{ID: AdGuardExtensionID, Name: "AdGuard 广告拦截器", Enabled: false, Builtin: true},
			{ID: extDarkReader, Name: "Dark Reader", Enabled: true},
			{ID: extImmersive, Name: "沉浸式翻译", Enabled: true},
		},
	}
	if _, err := st.UpdateSettings(nextSet, "127.0.0.1"); err != nil {
		t.Fatalf("UpdateSettings(disable AdGuard + add Immersive): %v", err)
	}

	if got := enabledIDsOf(st.ResolveEffectivePolicy("ange-panel").ChromeExtensions); !reflect.DeepEqual(got, []string{extDarkReader, extImmersive}) {
		t.Fatalf("inheriting namespace after global add+disable = %v, want [DarkReader Immersive]", got)
	}
	if got := enabledIDsOf(st.ResolveEffectivePolicy("custom-c").ChromeExtensions); len(got) != 0 {
		t.Fatalf("globally disabled AdGuard must NOT remain enabled in custom-c allowlist, got %v", got)
	}
	if got := enabledIDsOf(st.ResolveEffectivePolicy("open-box").ChromeExtensions); len(got) != 0 {
		t.Fatalf("empty allowlist open-box must stay [], got %v", got)
	}
}

func TestAllowNotificationsSettingsAppPolicyMergeAndManagedPolicyJSON(t *testing.T) {
	// 1. DefaultRuntimeSettings & Store default AllowNotifications == false, plus true/false disk round-trip & audit
	defRT := DefaultRuntimeSettings()
	if defRT.AllowNotifications {
		t.Fatalf("DefaultRuntimeSettings().AllowNotifications = true, want false")
	}

	dataDir := t.TempDir()
	st, err := Open(Options{
		DataDir:         dataDir,
		DefaultSettings: defRT,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if st.GetSettings().AllowNotifications {
		t.Fatalf("fresh Store AllowNotifications = true, want false")
	}
	if st.ResolveEffectivePolicy(StandaloneNamespace).AllowNotifications {
		t.Fatalf("standalone EffectiveAppPolicy.AllowNotifications = true, want false")
	}

	cur := st.GetSettings()
	cur.AllowNotifications = true
	savedTrue, err := st.UpdateSettings(cur, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(AllowNotifications=true): %v", err)
	}
	if !savedTrue.AllowNotifications {
		t.Fatalf("savedTrue.AllowNotifications = false, want true")
	}
	audits := st.ListAudit(AuditCategoryControl, 3)
	if len(audits) == 0 || !strings.Contains(audits[0].Detail, "通知=允许") {
		t.Fatalf("expected SETTINGS_UPDATE audit to record 通知=允许, got %+v", audits)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close(1): %v", err)
	}

	st2, err := Open(Options{
		DataDir:         dataDir,
		DefaultSettings: DefaultRuntimeSettings(),
	})
	if err != nil {
		t.Fatalf("Reopen(true): %v", err)
	}
	if !st2.GetSettings().AllowNotifications {
		t.Fatalf("reopened Store AllowNotifications = false, want persisted true")
	}

	curOff := st2.GetSettings()
	curOff.AllowNotifications = false
	savedFalse, err := st2.UpdateSettings(curOff, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(AllowNotifications=false): %v", err)
	}
	if savedFalse.AllowNotifications {
		t.Fatalf("savedFalse.AllowNotifications = true, want false")
	}
	audits2 := st2.ListAudit(AuditCategoryControl, 3)
	if len(audits2) == 0 || !strings.Contains(audits2[0].Detail, "通知=关闭") {
		t.Fatalf("expected SETTINGS_UPDATE audit to record 通知=关闭, got %+v", audits2)
	}

	// 2. AppPolicy.AllowNotifications (nil inherit / true / false) merge, Clone, IsEmpty, SummarizeAppPolicy & inheriting list
	allowTrue := true
	allowFalse := false
	polOn, err := ValidateAppPolicy(AppPolicy{AllowNotifications: &allowTrue})
	if err != nil || polOn.IsEmpty() || polOn.AllowNotifications == nil || !*polOn.AllowNotifications {
		t.Fatalf("ValidateAppPolicy(true) = %+v, err=%v", polOn, err)
	}
	polOff, err := ValidateAppPolicy(AppPolicy{AllowNotifications: &allowFalse})
	if err != nil || polOff.IsEmpty() || polOff.AllowNotifications == nil || *polOff.AllowNotifications {
		t.Fatalf("ValidateAppPolicy(false) = %+v, err=%v", polOff, err)
	}
	clonedOn := polOn.Clone()
	*clonedOn.AllowNotifications = false
	if !*polOn.AllowNotifications {
		t.Fatal("AppPolicy.Clone must deep-copy AllowNotifications pointer")
	}
	if sumOn := SummarizeAppPolicy(polOn); !reflect.DeepEqual(sumOn, []string{"通知:允许"}) {
		t.Fatalf("SummarizeAppPolicy(true) = %v, want [通知:允许]", sumOn)
	}
	if sumOff := SummarizeAppPolicy(polOff); !reflect.DeepEqual(sumOff, []string{"通知:禁用"}) {
		t.Fatalf("SummarizeAppPolicy(false) = %v, want [通知:禁用]", sumOff)
	}

	if _, effB, err := st2.UpdateAppPolicy("open-box", AppPolicy{AllowNotifications: &allowTrue}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAppPolicy(open-box=true): %v", err)
	} else if !effB.AllowNotifications {
		t.Fatalf("effB.AllowNotifications = false, want true")
	}
	if st2.ResolveEffectivePolicy("ange-panel").AllowNotifications {
		t.Fatalf("inheriting ange-panel AllowNotifications = true while global is false")
	}

	// Flip global to true while setting explicit false on custom-c
	if _, _, err := st2.UpdateAppPolicy("custom-c", AppPolicy{AllowNotifications: &allowFalse}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAppPolicy(custom-c=false): %v", err)
	}
	gOn := st2.GetSettings()
	gOn.AllowNotifications = true
	if _, err := st2.UpdateSettings(gOn, "127.0.0.1"); err != nil {
		t.Fatalf("UpdateSettings(global=true): %v", err)
	}
	if !st2.ResolveEffectivePolicy("ange-panel").AllowNotifications {
		t.Fatal("inheriting ange-panel must follow global=true")
	}
	if st2.ResolveEffectivePolicy("custom-c").AllowNotifications {
		t.Fatal("explicit false override on custom-c must stay false when global=true")
	}
	inhNS := st2.NamespacesInheritingAllowNotifications()
	for _, ns := range inhNS {
		if ns == "open-box" || ns == "custom-c" {
			t.Fatalf("NamespacesInheritingAllowNotifications() unexpectedly included overridden namespace %q: %v", ns, inhNS)
		}
	}
	_ = st2.Close()

	// 3. Managed policy JSON output for allowNotifications == false vs true
	polDirOff := t.TempDir()
	if err := WriteChromeManagedPolicyFileWithOptions(polDirOff, ChromeManagedPolicyFileName, DefaultChromeSyncSettings(), DefaultChromeExtensionsSettings(), false); err != nil {
		t.Fatalf("WriteChromeManagedPolicyFileWithOptions(false): %v", err)
	}
	rawOff, err := os.ReadFile(filepath.Join(polDirOff, ChromeManagedPolicyFileName))
	if err != nil {
		t.Fatalf("ReadFile(off): %v", err)
	}
	var mapOff map[string]any
	if err := json.Unmarshal(rawOff, &mapOff); err != nil {
		t.Fatalf("Unmarshal(off): %v", err)
	}
	if got, _ := mapOff["DefaultNotificationsSetting"].(float64); got != 2 {
		t.Fatalf("DefaultNotificationsSetting(off) = %#v, want 2", mapOff["DefaultNotificationsSetting"])
	}
	if blocked, ok := mapOff["NotificationsBlockedForUrls"].([]any); !ok || len(blocked) != 1 || blocked[0] != "*" {
		t.Fatalf("NotificationsBlockedForUrls(off) = %#v, want [\"*\"]", mapOff["NotificationsBlockedForUrls"])
	}

	polDirOn := t.TempDir()
	if err := WriteChromeManagedPolicyFileWithOptions(polDirOn, ChromeManagedPolicyFileName, DefaultChromeSyncSettings(), DefaultChromeExtensionsSettings(), true); err != nil {
		t.Fatalf("WriteChromeManagedPolicyFileWithOptions(true): %v", err)
	}
	rawOn, err := os.ReadFile(filepath.Join(polDirOn, ChromeManagedPolicyFileName))
	if err != nil {
		t.Fatalf("ReadFile(on): %v", err)
	}
	var mapOn map[string]any
	if err := json.Unmarshal(rawOn, &mapOn); err != nil {
		t.Fatalf("Unmarshal(on): %v", err)
	}
	if got, _ := mapOn["DefaultNotificationsSetting"].(float64); got != 3 {
		t.Fatalf("DefaultNotificationsSetting(on) = %#v, want 3", mapOn["DefaultNotificationsSetting"])
	}
	if blocked, ok := mapOn["NotificationsBlockedForUrls"].([]any); !ok || len(blocked) != 0 {
		t.Fatalf("NotificationsBlockedForUrls(on) = %#v, want []", mapOn["NotificationsBlockedForUrls"])
	}
}
