package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func boolPtr(v bool) *bool    { return &v }
func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }

func TestPolicyDirNameDeterminismAndAntiTraversal(t *testing.T) {
	if got := PolicyDirName("standalone"); got != "standalone" {
		t.Fatalf("PolicyDirName(standalone) = %q, want standalone", got)
	}
	if got := PolicyDirName(""); got != "standalone" {
		t.Fatalf("PolicyDirName(\"\") = %q, want standalone", got)
	}
	if got := PolicyDirName("  STANDALONE "); got != "standalone" {
		t.Fatalf("PolicyDirName(STANDALONE) = %q, want standalone", got)
	}

	hexRe := regexp.MustCompile(`^ns-[0-9a-f]{12}$`)
	d1 := PolicyDirName("ange-panel")
	d1Upper := PolicyDirName("AnGe-Panel")
	d2 := PolicyDirName("open-box")
	if !hexRe.MatchString(d1) || !hexRe.MatchString(d2) {
		t.Fatalf("expected ^ns-[0-9a-f]{12}$, got d1=%q d2=%q", d1, d2)
	}
	if d1 != d1Upper {
		t.Fatalf("PolicyDirName must be case-insensitive deterministic: %q vs %q", d1, d1Upper)
	}
	if d1 == d2 {
		t.Fatalf("distinct namespaces collided: %q", d1)
	}

	// Malicious path-traversal inputs must still map to safe hex directory names without '/' or '..'
	for _, bad := range []string{"../etc/passwd", "a/b/c", "..", "key_k_1234/../../root"} {
		dir := PolicyDirName(bad)
		if !hexRe.MatchString(dir) || strings.Contains(dir, "/") || strings.Contains(dir, "..") {
			t.Fatalf("PolicyDirName(%q) produced unsafe directory name %q", bad, dir)
		}
	}
}

func TestAppPolicyInheritanceOverridesValidationMigrationAndPersistence(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 19, 11, 35, 0, 0, time.UTC)

	st, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
		Now:           func() time.Time { return now },
		DefaultSettings: RuntimeSettings{
			IdleTimeoutMin:      15,
			DisconnectGraceSec:  120,
			KeepAliveMaxMin:     360,
			AllowPrivateURLs:    true,
			AllowedProbeProxies: []string{"127.0.0.1:7890"},
			HideSelkiesSidebar:  false,
			DefaultUIMode:       UIModeStandard,
			MaxActiveBrowsers:   3,
			ChromeSync:          DefaultChromeSyncSettings(),
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// 1. Standalone & unconfigured namespaces strictly inherit global baseline
	baseEff := st.ResolveEffectivePolicy("standalone")
	if baseEff.HasCustomPolicy || baseEff.Namespace != "standalone" ||
		!baseEff.ChromeSync.AllowSignin || !baseEff.ChromeSync.SyncEnabled ||
		baseEff.DefaultUIMode != UIModeStandard || !baseEff.AllowClientUIModeOverride ||
		baseEff.HideSelkiesSidebar || !baseEff.AllowPrivateURLs ||
		len(baseEff.AllowedProbeProxies) != 1 || baseEff.AllowedProbeProxies[0] != "127.0.0.1:7890" ||
		baseEff.IdleTimeoutMin != 15 || baseEff.KeepAliveMaxMin != 360 {
		t.Fatalf("unexpected standalone baseline effective policy: %+v", baseEff)
	}

	// Forbidden "standalone" or invalid namespace on UpdateAppPolicy
	if _, _, err := st.UpdateAppPolicy("standalone", AppPolicy{HideSelkiesSidebar: boolPtr(true)}, "admin", "127.0.0.1"); !errors.Is(err, ErrInvalidNamespace) {
		t.Fatalf("expected ErrInvalidNamespace when updating standalone policy, got %v", err)
	}
	if _, _, err := st.UpdateAppPolicy("../evil", AppPolicy{HideSelkiesSidebar: boolPtr(true)}, "admin", "127.0.0.1"); !errors.Is(err, ErrInvalidNamespace) {
		t.Fatalf("expected ErrInvalidNamespace for ../evil, got %v", err)
	}

	// 2. Validation of all 6 policy fields
	if _, _, err := st.UpdateAppPolicy("ange-panel", AppPolicy{DefaultUIMode: strPtr("invalid")}, "admin", "127.0.0.1"); !errors.Is(err, ErrInvalidUIMode) {
		t.Fatalf("expected ErrInvalidUIMode, got %v", err)
	}
	if _, _, err := st.UpdateAppPolicy("ange-panel", AppPolicy{IdleTimeoutMin: intPtr(-1)}, "admin", "127.0.0.1"); err == nil {
		t.Fatal("expected error for idleTimeoutMin=-1")
	}
	if _, _, err := st.UpdateAppPolicy("ange-panel", AppPolicy{IdleTimeoutMin: intPtr(1441)}, "admin", "127.0.0.1"); err == nil {
		t.Fatal("expected error for idleTimeoutMin=1441")
	}
	if _, _, err := st.UpdateAppPolicy("ange-panel", AppPolicy{KeepAliveMaxMin: intPtr(0)}, "admin", "127.0.0.1"); err == nil {
		t.Fatal("expected error for keepAliveMaxMin=0")
	}
	badProxies := []string{"http://bad/proxy"}
	if _, _, err := st.UpdateAppPolicy("ange-panel", AppPolicy{AllowedProbeProxies: &badProxies}, "admin", "127.0.0.1"); err == nil {
		t.Fatal("expected error for invalid allowedProbeProxies entry")
	}

	// 3. Create an unnamed-namespace API key (effectiveNamespace = "key_<id>"), configure custom policy on it,
	//    then PATCH its namespace to "ange-panel" -> policy must automatically migrate to "ange-panel"!
	keyA, _, err := st.CreateAPIKey(CreateKeyInput{
		Name:   "AnGe-Panel Primary",
		Scopes: AllScopes,
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey keyA: %v", err)
	}
	oldEffNS := keyA.EffectiveNamespace
	if !strings.HasPrefix(oldEffNS, "key_k_") {
		t.Fatalf("expected key_k_* effective namespace, got %q", oldEffNS)
	}

	emptyProxies := []string{}
	customSyncOff := ChromeSyncSettings{
		Configured:  true,
		AllowSignin: false,
		SyncEnabled: false,
	}
	ovA, effA, err := st.UpdateAppPolicy(oldEffNS, AppPolicy{
		ChromeSync:                &customSyncOff,
		DefaultUIMode:             strPtr(UIModeImmersive),
		AllowClientUIModeOverride: boolPtr(false),
		HideSelkiesSidebar:        boolPtr(true),
		AllowPrivateURLs:          boolPtr(false),
		AllowedProbeProxies:       &emptyProxies,
		IdleTimeoutMin:            intPtr(5),
		KeepAliveMaxMin:           intPtr(60),
	}, "admin", "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateAppPolicy(%s): %v", oldEffNS, err)
	}
	if ovA.IsEmpty() || !effA.HasCustomPolicy {
		t.Fatalf("expected custom policy active on %s", oldEffNS)
	}
	if effA.ChromeSync.AllowSignin || effA.ChromeSync.SyncEnabled ||
		effA.DefaultUIMode != UIModeImmersive || effA.AllowClientUIModeOverride ||
		!effA.HideSelkiesSidebar || effA.AllowPrivateURLs ||
		len(effA.AllowedProbeProxies) != 0 || effA.IdleTimeoutMin != 5 || effA.KeepAliveMaxMin != 60 {
		t.Fatalf("unexpected effective policy for %s: %+v", oldEffNS, effA)
	}

	// ResolveUIModeForNamespace must lock to "immersive" even if client passes "standard"!
	if mode, err := st.ResolveUIModeForNamespace(oldEffNS, UIModeStandard); err != nil || mode != UIModeImmersive {
		t.Fatalf("expected locked UIModeImmersive ignoring client standard override, got mode=%q err=%v", mode, err)
	}

	// Verify APIKeyView exposes HasCustomPolicy=true and PolicySummary
	gotViewBefore, ok := st.GetAPIKeyByID(keyA.ID)
	if !ok || !gotViewBefore.HasCustomPolicy || len(gotViewBefore.PolicySummary) < 6 {
		t.Fatalf("expected key view to expose custom policy summary, got %+v", gotViewBefore)
	}

	// Now PATCH keyA's namespace -> "ange-panel": policy must smoothly migrate from key_<id> -> "ange-panel"!
	targetNS := "ange-panel"
	patchedA, err := st.UpdateAPIKey(keyA.ID, UpdateKeyInput{Namespace: &targetNS}, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateAPIKey(namespace=ange-panel): %v", err)
	}
	if patchedA.EffectiveNamespace != "ange-panel" || !patchedA.HasCustomPolicy || len(patchedA.PolicySummary) < 6 {
		t.Fatalf("expected custom policy to migrate onto ange-panel, got view=%+v", patchedA)
	}
	if _, stillHasOld := st.GetAppPolicy(oldEffNS); stillHasOld {
		t.Fatalf("old key-scoped policy %s should have been migrated and cleaned up", oldEffNS)
	}
	migratedEff := st.ResolveEffectivePolicy("ange-panel")
	if !migratedEff.HasCustomPolicy || migratedEff.IdleTimeoutMin != 5 || !migratedEff.HideSelkiesSidebar || migratedEff.AllowPrivateURLs {
		t.Fatalf("migrated effective policy mismatch: %+v", migratedEff)
	}

	// Sibling namespace "open-box" must remain 100% unaffected (inheriting global defaults)!
	openBoxEff := st.ResolveEffectivePolicy("open-box")
	if openBoxEff.HasCustomPolicy || openBoxEff.IdleTimeoutMin != 15 || openBoxEff.HideSelkiesSidebar || !openBoxEff.AllowPrivateURLs || len(openBoxEff.AllowedProbeProxies) != 1 {
		t.Fatalf("open-box effective policy polluted by ange-panel override: %+v", openBoxEff)
	}

	// NamespacesInheritingChromeSync must include "standalone" (and "open-box" once created) but NOT "ange-panel"
	_, _, _ = st.CreateAPIKey(CreateKeyInput{Name: "Open-Box Key", Namespace: "open-box", Scopes: AllScopes}, "127.0.0.1")
	inheriting := st.NamespacesInheritingChromeSync()
	hasStandalone, hasOpenBox, hasPanel := false, false, false
	for _, ns := range inheriting {
		switch ns {
		case "standalone":
			hasStandalone = true
		case "open-box":
			hasOpenBox = true
		case "ange-panel":
			hasPanel = true
		}
	}
	if !hasStandalone || !hasOpenBox || hasPanel {
		t.Fatalf("unexpected NamespacesInheritingChromeSync: %v", inheriting)
	}

	// 4. Close and reload Store from state.json -> verify full persistence of AppPolicies & PolicyRevisions
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	st2, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Open reload: %v", err)
	}
	defer st2.Close()

	reloadedEff := st2.ResolveEffectivePolicy("ange-panel")
	if !reloadedEff.HasCustomPolicy || reloadedEff.IdleTimeoutMin != 5 || reloadedEff.KeepAliveMaxMin != 60 ||
		reloadedEff.DefaultUIMode != UIModeImmersive || reloadedEff.AllowClientUIModeOverride ||
		!reloadedEff.HideSelkiesSidebar || reloadedEff.AllowPrivateURLs || len(reloadedEff.AllowedProbeProxies) != 0 {
		t.Fatalf("reloaded effective policy lost fields: %+v", reloadedEff)
	}

	// 5. Clearing policy with empty AppPolicy{} removes the map entry and restores full global inheritance!
	clearedOv, clearedEff, err := st2.UpdateAppPolicy("ange-panel", AppPolicy{}, "admin", "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateAppPolicy(clear): %v", err)
	}
	if !clearedOv.IsEmpty() || clearedEff.HasCustomPolicy || clearedEff.IdleTimeoutMin != 15 || clearedEff.HideSelkiesSidebar {
		t.Fatalf("expected full global inheritance after clearing policy, got ov=%+v eff=%+v", clearedOv, clearedEff)
	}
	if _, exists := st2.GetAppPolicy("ange-panel"); exists {
		t.Fatal("expected AppPolicies[ange-panel] key deleted when empty")
	}

	// 6. Verify WriteChromeManagedPolicyFile writes 0644 JSON inside 0755 dir
	polSubDir := filepath.Join(t.TempDir(), PolicyDirName("ange-panel"))
	if err := WriteChromeManagedPolicyFile(polSubDir, ChromeManagedPolicyFileName, customSyncOff); err != nil {
		t.Fatalf("WriteChromeManagedPolicyFile: %v", err)
	}
	fi, err := os.Stat(filepath.Join(polSubDir, ChromeManagedPolicyFileName))
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("policy file stat err=%v perm=%04o", err, fi.Mode().Perm())
	}
}

func TestImmersiveMethodDefaultLegacyCompatOverrideValidationAndSummary(t *testing.T) {
	// 1. NormalizeImmersiveMethod semantics: "fullscreen" -> "fullscreen", "kiosk" -> "kiosk", "crop" -> "crop", empty/"app"/unknown -> "app"
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"", ImmersiveMethodApp},
		{"   ", ImmersiveMethodApp},
		{"fullscreen", ImmersiveMethodFullscreen},
		{" FULLSCREEN ", ImmersiveMethodFullscreen},
		{"unknown-legacy", ImmersiveMethodApp},
		{"kiosk", ImmersiveMethodKiosk},
		{" KIOSK ", ImmersiveMethodKiosk},
		{"crop", ImmersiveMethodCrop},
		{" CROP ", ImmersiveMethodCrop},
		{"app", ImmersiveMethodApp},
		{" APP ", ImmersiveMethodApp},
	} {
		if got := NormalizeImmersiveMethod(tc.raw); got != tc.want {
			t.Fatalf("NormalizeImmersiveMethod(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	for _, valid := range []string{"fullscreen", " FULLSCREEN ", "kiosk", " KIOSK ", "crop", " CROP ", "app", " APP "} {
		if got, err := ValidateImmersiveMethod(valid); err != nil || got != NormalizeImmersiveMethod(valid) {
			t.Fatalf("ValidateImmersiveMethod(%q) = (%q, %v), want (%q, nil)", valid, got, err, NormalizeImmersiveMethod(valid))
		}
	}
	for _, invalid := range []string{"", "windowed", "floating", "strict"} {
		if _, err := ValidateImmersiveMethod(invalid); !errors.Is(err, ErrInvalidImmersiveMethod) {
			t.Fatalf("ValidateImmersiveMethod(%q) = %v, want ErrInvalidImmersiveMethod", invalid, err)
		}
	}

	dir := t.TempDir()
	st, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// 2. Fresh store defaults to "app" for both RuntimeSettings and standalone/inheriting EffectiveAppPolicy
	if got := st.GetSettings().ImmersiveMethod; got != ImmersiveMethodApp {
		t.Fatalf("fresh RuntimeSettings.ImmersiveMethod = %q, want %q", got, ImmersiveMethodApp)
	}
	if eff := st.ResolveEffectivePolicy(StandaloneNamespace); eff.ImmersiveMethod != ImmersiveMethodApp {
		t.Fatalf("fresh standalone EffectiveAppPolicy.ImmersiveMethod = %q, want %q", eff.ImmersiveMethod, ImmersiveMethodApp)
	}
	if eff := st.ResolveEffectivePolicy("ange-panel"); eff.ImmersiveMethod != ImmersiveMethodApp {
		t.Fatalf("fresh inheriting EffectiveAppPolicy.ImmersiveMethod = %q, want %q", eff.ImmersiveMethod, ImmersiveMethodApp)
	}

	// 3. Invalid value validation on both RuntimeSettings and AppPolicy
	badSettings := st.GetSettings()
	badSettings.ImmersiveMethod = "windowed"
	if _, err := st.UpdateSettings(badSettings, "127.0.0.1"); !errors.Is(err, ErrInvalidImmersiveMethod) {
		t.Fatalf("expected ErrInvalidImmersiveMethod on UpdateSettings, got %v", err)
	}
	if _, _, err := st.UpdateAppPolicy("ange-panel", AppPolicy{ImmersiveMethod: strPtr("floating")}, "admin", "127.0.0.1"); !errors.Is(err, ErrInvalidImmersiveMethod) {
		t.Fatalf("expected ErrInvalidImmersiveMethod on UpdateAppPolicy, got %v", err)
	}

	// 4. Per-namespace override supports crop, kiosk, and fullscreen, while global baseline propagates to inheriting namespaces
	_, _, err = st.CreateAPIKey(CreateKeyInput{Name: "Panel", Namespace: "ange-panel", Scopes: AllScopes}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey(ange-panel): %v", err)
	}
	_, _, err = st.CreateAPIKey(CreateKeyInput{Name: "OpenBox", Namespace: "open-box", Scopes: AllScopes}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey(open-box): %v", err)
	}

	// Override ange-panel to explicit "crop", then check summary "隐栏:裁切"
	ovCrop, effCrop, err := st.UpdateAppPolicy("ange-panel", AppPolicy{
		DefaultUIMode:   strPtr(UIModeImmersive),
		ImmersiveMethod: strPtr(" CROP "),
	}, "admin", "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateAppPolicy(crop): %v", err)
	}
	if ovCrop.ImmersiveMethod == nil || *ovCrop.ImmersiveMethod != ImmersiveMethodCrop || effCrop.ImmersiveMethod != ImmersiveMethodCrop {
		t.Fatalf("expected ange-panel immersiveMethod=crop, got ov=%+v eff=%+v", ovCrop, effCrop)
	}
	sumCrop := strings.Join(SummarizeAppPolicy(ovCrop), ",")
	if !strings.Contains(sumCrop, "隐栏:裁切") {
		t.Fatalf("expected SummarizeAppPolicy to include 隐栏:裁切, got %q", sumCrop)
	}

	// Override ange-panel to explicit "kiosk", check summary "隐栏:Kiosk"
	ovKiosk, effKiosk, err := st.UpdateAppPolicy("ange-panel", AppPolicy{
		DefaultUIMode:   strPtr(UIModeImmersive),
		ImmersiveMethod: strPtr(" KIOSK "),
	}, "admin", "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateAppPolicy(kiosk): %v", err)
	}
	if ovKiosk.ImmersiveMethod == nil || *ovKiosk.ImmersiveMethod != ImmersiveMethodKiosk || effKiosk.ImmersiveMethod != ImmersiveMethodKiosk {
		t.Fatalf("expected ange-panel immersiveMethod=kiosk, got ov=%+v eff=%+v", ovKiosk, effKiosk)
	}
	sumKiosk := strings.Join(SummarizeAppPolicy(ovKiosk), ",")
	if !strings.Contains(sumKiosk, "隐栏:Kiosk") {
		t.Fatalf("expected SummarizeAppPolicy to include 隐栏:Kiosk, got %q", sumKiosk)
	}

	// Override ange-panel to explicit "app", check summary "隐栏:应用窗口"
	ovApp, effApp, err := st.UpdateAppPolicy("ange-panel", AppPolicy{
		DefaultUIMode:   strPtr(UIModeImmersive),
		ImmersiveMethod: strPtr(" APP "),
	}, "admin", "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateAppPolicy(app): %v", err)
	}
	if ovApp.ImmersiveMethod == nil || *ovApp.ImmersiveMethod != ImmersiveMethodApp || effApp.ImmersiveMethod != ImmersiveMethodApp {
		t.Fatalf("expected ange-panel immersiveMethod=app, got ov=%+v eff=%+v", ovApp, effApp)
	}
	sumApp := strings.Join(SummarizeAppPolicy(ovApp), ",")
	if !strings.Contains(sumApp, "隐栏:应用窗口") {
		t.Fatalf("expected SummarizeAppPolicy to include 隐栏:应用窗口, got %q", sumApp)
	}

	// Override ange-panel to explicit "fullscreen", check summary "隐栏:全屏"
	ovFS, effFS, err := st.UpdateAppPolicy("ange-panel", AppPolicy{
		DefaultUIMode:   strPtr(UIModeImmersive),
		ImmersiveMethod: strPtr("fullscreen"),
	}, "admin", "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateAppPolicy(fullscreen): %v", err)
	}
	if effFS.ImmersiveMethod != ImmersiveMethodFullscreen {
		t.Fatalf("expected ange-panel immersiveMethod=fullscreen, got %+v", effFS)
	}
	sumFS := strings.Join(SummarizeAppPolicy(ovFS), ",")
	if !strings.Contains(sumFS, "隐栏:全屏") {
		t.Fatalf("expected SummarizeAppPolicy to include 隐栏:全屏, got %q", sumFS)
	}

	// Flip global baseline to "kiosk": bumps Stream.Revision, standalone & open-box inherit "kiosk", while ange-panel stays pinned to "fullscreen"
	curKiosk := st.GetSettings()
	revBeforeKiosk := curKiosk.Stream.Revision
	curKiosk.ImmersiveMethod = ImmersiveMethodKiosk
	savedKiosk, err := st.UpdateSettings(curKiosk, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(kiosk): %v", err)
	}
	if savedKiosk.ImmersiveMethod != ImmersiveMethodKiosk || savedKiosk.Stream.Revision != revBeforeKiosk+1 {
		t.Fatalf("expected ImmersiveMethod=kiosk & Stream.Revision=%d, got %+v", revBeforeKiosk+1, savedKiosk)
	}
	if got := st.ResolveEffectivePolicy(StandaloneNamespace).ImmersiveMethod; got != ImmersiveMethodKiosk {
		t.Fatalf("standalone effective immersiveMethod = %q, want kiosk", got)
	}
	if got := st.ResolveEffectivePolicy("open-box").ImmersiveMethod; got != ImmersiveMethodKiosk {
		t.Fatalf("inheriting open-box effective immersiveMethod = %q, want kiosk", got)
	}
	if got := st.ResolveEffectivePolicy("ange-panel").ImmersiveMethod; got != ImmersiveMethodFullscreen {
		t.Fatalf("overridden ange-panel effective immersiveMethod = %q, want fullscreen", got)
	}

	// Flip global baseline to "app": standalone & open-box inherit "app", while ange-panel stays pinned to "fullscreen"
	curApp := st.GetSettings()
	revBeforeApp := curApp.Stream.Revision
	curApp.ImmersiveMethod = ImmersiveMethodApp
	savedApp, err := st.UpdateSettings(curApp, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(app): %v", err)
	}
	if savedApp.ImmersiveMethod != ImmersiveMethodApp || savedApp.Stream.Revision != revBeforeApp+1 {
		t.Fatalf("expected ImmersiveMethod=app & Stream.Revision=%d, got %+v", revBeforeApp+1, savedApp)
	}
	if got := st.ResolveEffectivePolicy(StandaloneNamespace).ImmersiveMethod; got != ImmersiveMethodApp {
		t.Fatalf("standalone effective immersiveMethod = %q, want app", got)
	}
	if got := st.ResolveEffectivePolicy("open-box").ImmersiveMethod; got != ImmersiveMethodApp {
		t.Fatalf("inheriting open-box effective immersiveMethod = %q, want app", got)
	}
	if got := st.ResolveEffectivePolicy("ange-panel").ImmersiveMethod; got != ImmersiveMethodFullscreen {
		t.Fatalf("overridden ange-panel effective immersiveMethod = %q, want fullscreen", got)
	}

	// Now flip global baseline to "crop": standalone & open-box become "crop", while ange-panel stays pinned to "fullscreen"
	cur := st.GetSettings()
	rev0 := cur.Stream.Revision
	cur.ImmersiveMethod = ImmersiveMethodCrop
	saved, err := st.UpdateSettings(cur, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(crop): %v", err)
	}
	if saved.ImmersiveMethod != ImmersiveMethodCrop || saved.Stream.Revision != rev0+1 {
		t.Fatalf("expected ImmersiveMethod=crop & Stream.Revision=%d, got %+v", rev0+1, saved)
	}
	if got := st.ResolveEffectivePolicy(StandaloneNamespace).ImmersiveMethod; got != ImmersiveMethodCrop {
		t.Fatalf("standalone effective immersiveMethod = %q, want crop", got)
	}
	if got := st.ResolveEffectivePolicy("open-box").ImmersiveMethod; got != ImmersiveMethodCrop {
		t.Fatalf("inheriting open-box effective immersiveMethod = %q, want crop", got)
	}
	if got := st.ResolveEffectivePolicy("ange-panel").ImmersiveMethod; got != ImmersiveMethodFullscreen {
		t.Fatalf("overridden ange-panel effective immersiveMethod = %q, want fullscreen", got)
	}

	inheriting := strings.Join(st.NamespacesInheritingImmersiveMethod(), ",")
	if !strings.Contains(inheriting, "standalone") || !strings.Contains(inheriting, "open-box") || strings.Contains(inheriting, "ange-panel") {
		t.Fatalf("unexpected NamespacesInheritingImmersiveMethod: %s", inheriting)
	}

	// 5. Legacy state.json without "immersiveMethod" field smoothly backfills to "fullscreen"
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}
	statePath := filepath.Join(dir, stateFileName)
	rawBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	var legacyDoc map[string]any
	if err := json.Unmarshal(rawBytes, &legacyDoc); err != nil {
		t.Fatalf("unmarshal state.json: %v", err)
	}
	if settingsMap, ok := legacyDoc["settings"].(map[string]any); ok {
		delete(settingsMap, "immersiveMethod")
	}
	if appPols, ok := legacyDoc["appPolicies"].(map[string]any); ok {
		for _, v := range appPols {
			if pm, ok := v.(map[string]any); ok {
				delete(pm, "immersiveMethod")
			}
		}
	}
	cleanedLegacy, _ := json.MarshalIndent(legacyDoc, "", "  ")
	if err := os.WriteFile(statePath, cleanedLegacy, 0o600); err != nil {
		t.Fatalf("write legacy state.json: %v", err)
	}

	stLegacy, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open legacy state.json: %v", err)
	}
	defer stLegacy.Close()

	if got := stLegacy.GetSettings().ImmersiveMethod; got != ImmersiveMethodApp {
		t.Fatalf("legacy state.json without immersiveMethod should default to app, got %q", got)
	}
	if got := stLegacy.ResolveEffectivePolicy("open-box").ImmersiveMethod; got != ImmersiveMethodApp {
		t.Fatalf("legacy inheriting open-box should default to app, got %q", got)
	}
}

func TestMobileAutoAdaptDefaultLegacyCompatOverrideAndSummary(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// 1. Fresh store defaults MobileAutoAdapt to true globally and across inheriting namespaces
	if !st.GetSettings().MobileAutoAdapt {
		t.Fatal("fresh RuntimeSettings.MobileAutoAdapt must default to true")
	}
	if !st.ResolveEffectivePolicy(StandaloneNamespace).MobileAutoAdapt {
		t.Fatal("fresh standalone EffectiveAppPolicy.MobileAutoAdapt must default to true")
	}
	if !st.ResolveEffectivePolicy("ange-panel").MobileAutoAdapt {
		t.Fatal("fresh inheriting EffectiveAppPolicy.MobileAutoAdapt must default to true")
	}

	_, _, err = st.CreateAPIKey(CreateKeyInput{Name: "Panel", Namespace: "ange-panel", Scopes: AllScopes}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey(ange-panel): %v", err)
	}
	_, _, err = st.CreateAPIKey(CreateKeyInput{Name: "OpenBox", Namespace: "open-box", Scopes: AllScopes}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey(open-box): %v", err)
	}

	// 2. Per-API-Key override to false shows summary "移动适配:关", while override to true omits "移动适配:关"
	ovOff, effOff, err := st.UpdateAppPolicy("ange-panel", AppPolicy{
		MobileAutoAdapt: boolPtr(false),
	}, "admin", "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateAppPolicy(mobileAutoAdapt=false): %v", err)
	}
	if effOff.MobileAutoAdapt {
		t.Fatalf("expected ange-panel effective MobileAutoAdapt=false, got %+v", effOff)
	}
	if sum := strings.Join(SummarizeAppPolicy(ovOff), ","); sum != "移动适配:关" {
		t.Fatalf("expected SummarizeAppPolicy=%q, got %q", "移动适配:关", sum)
	}
	if !st.ResolveEffectivePolicy("open-box").MobileAutoAdapt {
		t.Fatal("sibling open-box must remain MobileAutoAdapt=true")
	}

	inheriting := strings.Join(st.NamespacesInheritingMobileAutoAdapt(), ",")
	if !strings.Contains(inheriting, "standalone") || !strings.Contains(inheriting, "open-box") || strings.Contains(inheriting, "ange-panel") {
		t.Fatalf("unexpected NamespacesInheritingMobileAutoAdapt: %s", inheriting)
	}

	ovOn, effOn, err := st.UpdateAppPolicy("ange-panel", AppPolicy{
		MobileAutoAdapt: boolPtr(true),
	}, "admin", "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateAppPolicy(mobileAutoAdapt=true): %v", err)
	}
	if !effOn.MobileAutoAdapt {
		t.Fatalf("expected ange-panel effective MobileAutoAdapt=true, got %+v", effOn)
	}
	if sum := strings.Join(SummarizeAppPolicy(ovOn), ","); strings.Contains(sum, "移动适配:关") {
		t.Fatalf("expected SummarizeAppPolicy to omit 移动适配:关 when custom=true, got %q", sum)
	}

	// 3. Disabling global MobileAutoAdapt persists across JSON / reload, while overridden namespace stays true
	cur := st.GetSettings()
	cur.MobileAutoAdapt = false
	saved, err := st.UpdateSettings(cur, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(mobileAutoAdapt=false): %v", err)
	}
	if saved.MobileAutoAdapt {
		t.Fatalf("expected saved MobileAutoAdapt=false, got %+v", saved)
	}
	if st.ResolveEffectivePolicy(StandaloneNamespace).MobileAutoAdapt {
		t.Fatal("expected standalone MobileAutoAdapt=false")
	}
	if st.ResolveEffectivePolicy("open-box").MobileAutoAdapt {
		t.Fatal("expected inheriting open-box MobileAutoAdapt=false")
	}
	if !st.ResolveEffectivePolicy("ange-panel").MobileAutoAdapt {
		t.Fatal("expected overridden ange-panel MobileAutoAdapt=true")
	}

	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	// Reload with explicit mobileAutoAdapt: false persisted in state.json
	stReload, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open reload: %v", err)
	}
	if stReload.GetSettings().MobileAutoAdapt {
		t.Fatal("reloaded state.json with mobileAutoAdapt=false must stay false")
	}
	if err := stReload.Close(); err != nil {
		t.Fatalf("stReload.Close: %v", err)
	}

	// 4. Legacy state.json without "mobileAutoAdapt" key smoothly defaults to true
	statePath := filepath.Join(dir, stateFileName)
	rawBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	var legacyDoc map[string]any
	if err := json.Unmarshal(rawBytes, &legacyDoc); err != nil {
		t.Fatalf("unmarshal state.json: %v", err)
	}
	if settingsMap, ok := legacyDoc["settings"].(map[string]any); ok {
		delete(settingsMap, "mobileAutoAdapt")
	}
	cleanedLegacy, _ := json.MarshalIndent(legacyDoc, "", "  ")
	if err := os.WriteFile(statePath, cleanedLegacy, 0o600); err != nil {
		t.Fatalf("write legacy state.json: %v", err)
	}

	stLegacy, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open legacy state.json: %v", err)
	}
	defer stLegacy.Close()

	if !stLegacy.GetSettings().MobileAutoAdapt {
		t.Fatal("legacy state.json without mobileAutoAdapt must default to true")
	}
	if !stLegacy.ResolveEffectivePolicy("open-box").MobileAutoAdapt {
		t.Fatal("legacy inheriting open-box must default MobileAutoAdapt to true")
	}
}

func TestNewTabMediaPolicyDefaultValidationOverrideInheritanceAndLegacyCompat(t *testing.T) {
	// 1. NormalizeNewTabMediaPolicy & ValidateNewTabMediaPolicy
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"", NewTabMediaPolicyPause},
		{"   ", NewTabMediaPolicyPause},
		{"pause", NewTabMediaPolicyPause},
		{" PAUSE ", NewTabMediaPolicyPause},
		{"unknown-legacy", NewTabMediaPolicyPause},
		{"autoplay", NewTabMediaPolicyAutoplay},
		{" AUTOPLAY ", NewTabMediaPolicyAutoplay},
	} {
		if got := NormalizeNewTabMediaPolicy(tc.raw); got != tc.want {
			t.Fatalf("NormalizeNewTabMediaPolicy(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	for _, valid := range []string{"pause", " PAUSE ", "autoplay", " AUTOPLAY "} {
		if got, err := ValidateNewTabMediaPolicy(valid); err != nil || got != NormalizeNewTabMediaPolicy(valid) {
			t.Fatalf("ValidateNewTabMediaPolicy(%q) = (%q, %v), want (%q, nil)", valid, got, err, NormalizeNewTabMediaPolicy(valid))
		}
	}
	for _, invalid := range []string{"", "mute", "block", "prompt"} {
		if _, err := ValidateNewTabMediaPolicy(invalid); !errors.Is(err, ErrInvalidNewTabMediaPolicy) {
			t.Fatalf("ValidateNewTabMediaPolicy(%q) = %v, want ErrInvalidNewTabMediaPolicy", invalid, err)
		}
	}

	dir := t.TempDir()
	st, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// 2. Fresh store defaults to "pause" globally and across standalone & unconfigured API Key namespaces
	if got := st.GetSettings().NewTabMediaPolicy; got != NewTabMediaPolicyPause {
		t.Fatalf("fresh RuntimeSettings.NewTabMediaPolicy = %q, want %q", got, NewTabMediaPolicyPause)
	}
	if got := st.ResolveEffectivePolicy(StandaloneNamespace).NewTabMediaPolicy; got != NewTabMediaPolicyPause {
		t.Fatalf("fresh standalone EffectiveAppPolicy.NewTabMediaPolicy = %q, want %q", got, NewTabMediaPolicyPause)
	}
	if got := st.ResolveEffectivePolicy("ange-panel").NewTabMediaPolicy; got != NewTabMediaPolicyPause {
		t.Fatalf("fresh inheriting ange-panel EffectiveAppPolicy.NewTabMediaPolicy = %q, want %q", got, NewTabMediaPolicyPause)
	}

	// 3. Invalid value rejection on UpdateSettings and UpdateAppPolicy
	badSettings := st.GetSettings()
	badSettings.NewTabMediaPolicy = "mute-only"
	if _, err := st.UpdateSettings(badSettings, "127.0.0.1"); !errors.Is(err, ErrInvalidNewTabMediaPolicy) {
		t.Fatalf("expected ErrInvalidNewTabMediaPolicy on UpdateSettings, got %v", err)
	}
	if _, _, err := st.UpdateAppPolicy("ange-panel", AppPolicy{NewTabMediaPolicy: strPtr("mute-only")}, "admin", "127.0.0.1"); !errors.Is(err, ErrInvalidNewTabMediaPolicy) {
		t.Fatalf("expected ErrInvalidNewTabMediaPolicy on UpdateAppPolicy, got %v", err)
	}

	// 4. Per-API-Key / namespace override & inheritance synthesis
	_, _, err = st.CreateAPIKey(CreateKeyInput{Name: "Panel", Namespace: "ange-panel", Scopes: AllScopes}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey(ange-panel): %v", err)
	}
	_, _, err = st.CreateAPIKey(CreateKeyInput{Name: "OpenBox", Namespace: "open-box", Scopes: AllScopes}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey(open-box): %v", err)
	}

	// Override open-box to "autoplay" -> summary "媒体:自动播", ange-panel still inherits "pause"
	ovAuto, effAuto, err := st.UpdateAppPolicy("open-box", AppPolicy{
		NewTabMediaPolicy: strPtr(" AUTOPLAY "),
	}, "admin", "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateAppPolicy(open-box=autoplay): %v", err)
	}
	if ovAuto.NewTabMediaPolicy == nil || *ovAuto.NewTabMediaPolicy != NewTabMediaPolicyAutoplay || effAuto.NewTabMediaPolicy != NewTabMediaPolicyAutoplay {
		t.Fatalf("expected open-box newTabMediaPolicy=autoplay, got ov=%+v eff=%+v", ovAuto, effAuto)
	}
	if sum := strings.Join(SummarizeAppPolicy(ovAuto), ","); !strings.Contains(sum, "媒体:自动播") {
		t.Fatalf("expected SummarizeAppPolicy to contain 媒体:自动播, got %q", sum)
	}
	if got := st.ResolveEffectivePolicy("ange-panel").NewTabMediaPolicy; got != NewTabMediaPolicyPause {
		t.Fatalf("sibling ange-panel must stay pause, got %q", got)
	}

	// Pin ange-panel explicitly to "pause", then flip global baseline to "autoplay":
	// standalone inherits "autoplay", while pinned ange-panel stays "pause"!
	ovPause, effPause, err := st.UpdateAppPolicy("ange-panel", AppPolicy{
		NewTabMediaPolicy: strPtr("pause"),
	}, "admin", "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateAppPolicy(ange-panel=pause): %v", err)
	}
	if effPause.NewTabMediaPolicy != NewTabMediaPolicyPause {
		t.Fatalf("expected ange-panel newTabMediaPolicy=pause, got %+v", effPause)
	}
	if sum := strings.Join(SummarizeAppPolicy(ovPause), ","); !strings.Contains(sum, "媒体:先暂停") {
		t.Fatalf("expected SummarizeAppPolicy to contain 媒体:先暂停, got %q", sum)
	}

	// Clear open-box override so open-box inherits global baseline
	if _, _, err := st.UpdateAppPolicy("open-box", AppPolicy{}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("clear open-box override: %v", err)
	}

	cur := st.GetSettings()
	cur.NewTabMediaPolicy = NewTabMediaPolicyAutoplay
	saved, err := st.UpdateSettings(cur, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(autoplay): %v", err)
	}
	if saved.NewTabMediaPolicy != NewTabMediaPolicyAutoplay {
		t.Fatalf("expected saved NewTabMediaPolicy=autoplay, got %q", saved.NewTabMediaPolicy)
	}
	if got := st.ResolveEffectivePolicy(StandaloneNamespace).NewTabMediaPolicy; got != NewTabMediaPolicyAutoplay {
		t.Fatalf("expected standalone to inherit autoplay, got %q", got)
	}
	if got := st.ResolveEffectivePolicy("open-box").NewTabMediaPolicy; got != NewTabMediaPolicyAutoplay {
		t.Fatalf("expected inheriting open-box to become autoplay, got %q", got)
	}
	if got := st.ResolveEffectivePolicy("ange-panel").NewTabMediaPolicy; got != NewTabMediaPolicyPause {
		t.Fatalf("expected overridden ange-panel to stay pause, got %q", got)
	}

	inheriting := strings.Join(st.NamespacesInheritingNewTabMediaPolicy(), ",")
	if !strings.Contains(inheriting, "standalone") || !strings.Contains(inheriting, "open-box") || strings.Contains(inheriting, "ange-panel") {
		t.Fatalf("unexpected NamespacesInheritingNewTabMediaPolicy: %s", inheriting)
	}

	// 5. Legacy state.json without "newTabMediaPolicy" backfills cleanly to "pause"
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}
	statePath := filepath.Join(dir, stateFileName)
	rawBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	var legacyDoc map[string]any
	if err := json.Unmarshal(rawBytes, &legacyDoc); err != nil {
		t.Fatalf("unmarshal state.json: %v", err)
	}
	if settingsMap, ok := legacyDoc["settings"].(map[string]any); ok {
		delete(settingsMap, "newTabMediaPolicy")
	}
	cleanedLegacy, _ := json.MarshalIndent(legacyDoc, "", "  ")
	if err := os.WriteFile(statePath, cleanedLegacy, 0o600); err != nil {
		t.Fatalf("write legacy state.json: %v", err)
	}

	stLegacy, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open legacy state.json: %v", err)
	}
	defer stLegacy.Close()

	if got := stLegacy.GetSettings().NewTabMediaPolicy; got != NewTabMediaPolicyPause {
		t.Fatalf("legacy state.json without newTabMediaPolicy must default to pause, got %q", got)
	}
	if got := stLegacy.ResolveEffectivePolicy("open-box").NewTabMediaPolicy; got != NewTabMediaPolicyPause {
		t.Fatalf("legacy inheriting open-box must default to pause, got %q", got)
	}
}
