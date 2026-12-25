package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ange-chrome/internal/config"
)

func TestSingleTabModeSettingsLegacyCompatPartialPutAndAppPolicyOverride(t *testing.T) {
	// 1. DefaultRuntimeSettings & NewFromConfig default SingleTabMode == false
	defRT := DefaultRuntimeSettings()
	if defRT.SingleTabMode {
		t.Fatalf("DefaultRuntimeSettings().SingleTabMode = true, want false")
	}

	dir := t.TempDir()
	cfg, err := config.LoadFromLookup(func(k string) (string, bool) {
		if k == "ANGE_CHROME_DATA_DIR" {
			return dir, true
		}
		if k == "ANGE_CHROME_API_SECRET" {
			return "agc_env_master_secret_single_tab_test_012345", true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("config.LoadFromLookup: %v", err)
	}

	st, err := NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("NewFromConfig: %v", err)
	}

	if st.GetSettings().SingleTabMode {
		t.Fatal("fresh Store SingleTabMode must default to false")
	}
	if st.ResolveEffectivePolicy(StandaloneNamespace).SingleTabMode {
		t.Fatal("fresh standalone EffectiveAppPolicy.SingleTabMode must default to false")
	}
	if st.ResolveEffectivePolicy("ange-panel").SingleTabMode {
		t.Fatal("fresh inheriting EffectiveAppPolicy.SingleTabMode must default to false")
	}

	// 2. Enable global SingleTabMode via JSON unmarshal + UpdateSettings, verify persistence & partial PUT safety
	cur := st.GetSettings()
	cur.SingleTabMode = true
	fullPayload, err := json.Marshal(cur)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if !strings.Contains(string(fullPayload), `"singleTabMode":true`) {
		t.Fatalf("expected singleTabMode:true in JSON, got %s", string(fullPayload))
	}
	var decodedOn RuntimeSettings
	if err := json.Unmarshal(fullPayload, &decodedOn); err != nil {
		t.Fatalf("json.Unmarshal(decodedOn): %v", err)
	}
	savedOn, err := st.UpdateSettings(decodedOn, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(SingleTabMode=true): %v", err)
	}
	if !savedOn.SingleTabMode {
		t.Fatal("savedOn.SingleTabMode = false, want true")
	}
	audits := st.ListAudit(AuditCategoryControl, 5)
	if len(audits) == 0 || !strings.Contains(audits[0].Detail, "单页签=开") {
		t.Fatalf("expected audit detail to include 单页签=开, got %+v", audits)
	}

	// Partial JSON PUT omitting "singleTabMode" must NOT accidentally clear SingleTabMode back to false!
	var partialIn RuntimeSettings
	if err := json.Unmarshal([]byte(`{"idleTimeoutMin":25,"disconnectGraceSec":120,"keepAliveMaxMin":360,"probeMaxConcurrency":2}`), &partialIn); err != nil {
		t.Fatalf("json.Unmarshal(partial): %v", err)
	}
	savedAfterPartial, err := st.UpdateSettings(partialIn, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(partial): %v", err)
	}
	if !savedAfterPartial.SingleTabMode || savedAfterPartial.IdleTimeoutMin != 25 {
		t.Fatalf("partial PUT cleared SingleTabMode: got %+v", savedAfterPartial)
	}

	// Close & reopen -> persisted SingleTabMode=true must survive disk reload
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}
	st2, err := NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("NewFromConfig reopen: %v", err)
	}
	if !st2.GetSettings().SingleTabMode {
		t.Fatal("reopened Store lost SingleTabMode=true")
	}
	if !st2.ResolveEffectivePolicy(StandaloneNamespace).SingleTabMode {
		t.Fatal("reopened standalone EffectiveAppPolicy lost SingleTabMode=true")
	}

	// 3. Per-Key & .env Master Key AppPolicy three-state override (nil inherit / *true / *false), Clone, IsEmpty, SummarizeAppPolicy & inheriting namespaces
	polTrue, err := ValidateAppPolicy(AppPolicy{SingleTabMode: boolPtr(true)})
	if err != nil || polTrue.IsEmpty() || polTrue.SingleTabMode == nil || !*polTrue.SingleTabMode {
		t.Fatalf("ValidateAppPolicy(SingleTabMode=true) = %+v, err=%v", polTrue, err)
	}
	polFalse, err := ValidateAppPolicy(AppPolicy{SingleTabMode: boolPtr(false)})
	if err != nil || polFalse.IsEmpty() || polFalse.SingleTabMode == nil || *polFalse.SingleTabMode {
		t.Fatalf("ValidateAppPolicy(SingleTabMode=false) = %+v, err=%v", polFalse, err)
	}
	cloned := polTrue.Clone()
	*cloned.SingleTabMode = false
	if !*polTrue.SingleTabMode {
		t.Fatal("AppPolicy.Clone must deep-copy SingleTabMode pointer")
	}
	if got := strings.Join(SummarizeAppPolicy(polTrue), ","); got != "单页签:开" {
		t.Fatalf("SummarizeAppPolicy(true) = %q, want %q", got, "单页签:开")
	}
	if got := strings.Join(SummarizeAppPolicy(polFalse), ","); got != "单页签:关" {
		t.Fatalf("SummarizeAppPolicy(false) = %q, want %q", got, "单页签:关")
	}

	keyInherit, _, err := st2.CreateAPIKey(CreateKeyInput{Name: "InheritKey", Namespace: "ns-inherit", Scopes: AllScopes}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey(ns-inherit): %v", err)
	}
	keyForceOff, _, err := st2.CreateAPIKey(CreateKeyInput{Name: "ForceOffKey", Scopes: AllScopes}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey(ForceOffKey): %v", err)
	}
	envNS := EffectiveKeyNamespace(EnvMasterKeyID, "")

	// While global SingleTabMode == true:
	// - keyInherit inherits true
	// - keyForceOff overrides to false ("单页签:关")
	// - __env__ overrides to true ("单页签:开")
	if _, effOff, err := st2.UpdateAppPolicy(keyForceOff.EffectiveNamespace, AppPolicy{SingleTabMode: boolPtr(false)}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAppPolicy(ForceOffKey=false): %v", err)
	} else if effOff.SingleTabMode {
		t.Fatal("expected ForceOffKey EffectiveAppPolicy.SingleTabMode=false")
	}
	if _, effEnv, err := st2.UpdateAppPolicy(envNS, AppPolicy{SingleTabMode: boolPtr(true)}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAppPolicy(__env__=true): %v", err)
	} else if !effEnv.SingleTabMode {
		t.Fatal("expected __env__ EffectiveAppPolicy.SingleTabMode=true")
	}
	if !st2.ResolveEffectivePolicy(keyInherit.EffectiveNamespace).SingleTabMode {
		t.Fatal("expected inheriting key to resolve SingleTabMode=true")
	}

	// Verify APIKeyView & EnvKeyStatus expose SingleTabMode badge in PolicySummary
	_, envStatus := st2.ListAPIKeys()
	if !envStatus.HasCustomPolicy || strings.Join(envStatus.PolicySummary, ",") != "单页签:开" {
		t.Fatalf("expected envStatus PolicySummary=单页签:开, got %+v", envStatus)
	}
	if forceOffView, ok := st2.GetAPIKeyByID(keyForceOff.ID); !ok || !forceOffView.HasCustomPolicy || strings.Join(forceOffView.PolicySummary, ",") != "单页签:关" {
		t.Fatalf("expected forceOffView PolicySummary=单页签:关, got %+v", forceOffView)
	}

	// Verify NamespacesInheritingSingleTabMode includes standalone & ns-inherit, and excludes overridden namespaces
	inheriting := st2.NamespacesInheritingSingleTabMode()
	inhSet := make(map[string]bool, len(inheriting))
	for _, ns := range inheriting {
		inhSet[ns] = true
	}
	if !inhSet[StandaloneNamespace] || !inhSet["ns-inherit"] {
		t.Fatalf("NamespacesInheritingSingleTabMode missing standalone or ns-inherit: %v", inheriting)
	}
	if inhSet[keyForceOff.EffectiveNamespace] || inhSet[envNS] {
		t.Fatalf("NamespacesInheritingSingleTabMode must exclude overridden namespaces: %v", inheriting)
	}

	// 4. Explicitly turn global SingleTabMode back to false via JSON ("singleTabMode": false)
	curOff := st2.GetSettings()
	curOff.SingleTabMode = false
	offBytes, err := json.Marshal(curOff)
	if err != nil {
		t.Fatalf("json.Marshal(offBytes): %v", err)
	}
	if !strings.Contains(string(offBytes), `"singleTabMode":false`) {
		t.Fatalf("expected explicit singleTabMode:false in JSON, got %s", string(offBytes))
	}
	var decodedOff RuntimeSettings
	if err := json.Unmarshal(offBytes, &decodedOff); err != nil {
		t.Fatalf("json.Unmarshal(decodedOff): %v", err)
	}
	savedOff, err := st2.UpdateSettings(decodedOff, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(SingleTabMode=false): %v", err)
	}
	if savedOff.SingleTabMode {
		t.Fatal("expected global SingleTabMode=false after explicit false save")
	}
	if st2.ResolveEffectivePolicy(StandaloneNamespace).SingleTabMode {
		t.Fatal("expected standalone SingleTabMode=false")
	}
	if st2.ResolveEffectivePolicy("ns-inherit").SingleTabMode {
		t.Fatal("expected inheriting ns-inherit SingleTabMode=false")
	}
	if !st2.ResolveEffectivePolicy(envNS).SingleTabMode {
		t.Fatal("expected overridden __env__ to stay SingleTabMode=true when global turns off")
	}

	// PATCH ForceOffKey namespace -> "ns-migrated" must migrate custom SingleTabMode policy
	migratedNS := "ns-migrated"
	if patched, err := st2.UpdateAPIKey(keyForceOff.ID, UpdateKeyInput{Namespace: &migratedNS}, "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAPIKey(migrate ns): %v", err)
	} else if !patched.HasCustomPolicy || strings.Join(patched.PolicySummary, ",") != "单页签:关" {
		t.Fatalf("expected SingleTabMode policy to migrate onto ns-migrated, got %+v", patched)
	}

	if err := st2.Close(); err != nil {
		t.Fatalf("st2.Close: %v", err)
	}

	// 5. Legacy state.json without "singleTabMode" field defaults cleanly to false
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
		delete(settingsMap, "singleTabMode")
	}
	cleanedLegacy, _ := json.MarshalIndent(legacyDoc, "", "  ")
	if err := os.WriteFile(statePath, cleanedLegacy, 0o600); err != nil {
		t.Fatalf("write legacy state.json: %v", err)
	}

	stLegacy, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
		Now:           time.Now,
	})
	if err != nil {
		t.Fatalf("Open legacy state.json: %v", err)
	}
	defer stLegacy.Close()
	if stLegacy.GetSettings().SingleTabMode {
		t.Fatal("legacy state.json without singleTabMode must default to false")
	}
}
