package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ange-chrome/internal/config"
)

func TestSealKeyCreateReloadAndNeverOverwrite(t *testing.T) {
	dir := t.TempDir()

	s1, err := LoadOrCreateSealer(dir)
	if err != nil {
		t.Fatalf("LoadOrCreateSealer #1: %v", err)
	}
	keyPath := filepath.Join(dir, sealFileName)
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat seal.key: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("seal.key perm = %04o, want 0600", perm)
	}

	ct, err := s1.SealAPIKey("agc_secret_value_1234567890", "k_1")
	if err != nil {
		t.Fatalf("SealAPIKey: %v", err)
	}

	// Reloading existing seal.key must reuse identical master key
	s2, err := LoadOrCreateSealer(dir)
	if err != nil {
		t.Fatalf("LoadOrCreateSealer #2: %v", err)
	}
	pt, err := s2.UnsealAPIKey(ct, "k_1")
	if err != nil || pt != "agc_secret_value_1234567890" {
		t.Fatalf("UnsealAPIKey after reload: pt=%q err=%v", pt, err)
	}

	// Cross-row AAD transplant (using k_1 ciphertext under k_2 ID) must be rejected!
	if _, err := s2.UnsealAPIKey(ct, "k_2"); !errors.Is(err, ErrUnsealFailed) {
		t.Fatalf("expected ErrUnsealFailed on cross-key AAD mismatch, got: %v", err)
	}

	// Corrupting existing seal.key must fail closed and NEVER overwrite the existing file
	corruptBytes := []byte("corrupt-seal-key-do-not-overwrite")
	if err := os.WriteFile(keyPath, corruptBytes, 0o600); err != nil {
		t.Fatalf("write corrupt seal.key: %v", err)
	}
	if _, err := LoadOrCreateSealer(dir); !errors.Is(err, ErrSealKeyCorrupt) {
		t.Fatalf("expected ErrSealKeyCorrupt, got: %v", err)
	}
	afterBytes, err := os.ReadFile(keyPath)
	if err != nil || string(afterBytes) != string(corruptBytes) {
		t.Fatalf("corrupt seal.key must never be overwritten, got %q", string(afterBytes))
	}
}

func TestFailFastOnUnwritableDataDir(t *testing.T) {
	base := t.TempDir()
	// Place a regular file where a directory is expected so MkdirAll fails deterministically even if run as root.
	blockerFile := filepath.Join(base, "not-a-dir")
	if err := os.WriteFile(blockerFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker file: %v", err)
	}
	badDir := filepath.Join(blockerFile, "gateway")

	_, err := Open(Options{
		DataDir:   badDir,
		Stateless: false,
	})
	if err == nil || !errors.Is(err, ErrDataDirUnwritable) {
		t.Fatalf("expected ErrDataDirUnwritable, got: %v", err)
	}
	if !strings.Contains(err.Error(), "chown 65534:65534 ./data/gateway") {
		t.Fatalf("expected actionable fix hint in error, got: %v", err)
	}
}

func TestConcurrentSetupAdminPasswordAndPwdVerIncrement(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if st.Initialized() {
		t.Fatal("fresh store should not be initialized")
	}

	var (
		wg        sync.WaitGroup
		successes atomic.Int32
		conflicts atomic.Int32
	)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := st.SetupAdminPassword("Admin-Strong-Pass-2026!", "192.168.1.50")
			if err == nil {
				successes.Add(1)
			} else if errors.Is(err, ErrAlreadyInitialized) {
				conflicts.Add(1)
			} else {
				t.Errorf("unexpected SetupAdminPassword err: %v", err)
			}
		}()
	}
	wg.Wait()

	if successes.Load() != 1 || conflicts.Load() != 5 {
		t.Fatalf("expected 1 success and 5 conflicts, got success=%d conflict=%d", successes.Load(), conflicts.Load())
	}
	if !st.Initialized() || st.PwdVer() != 1 {
		t.Fatalf("expected Initialized=true PwdVer=1, got init=%v ver=%d", st.Initialized(), st.PwdVer())
	}

	// Change password increments PwdVer and persists across reload
	newVer, err := st.ChangeAdminPassword("Admin-Strong-Pass-2026!", "Rotated-Admin-Pass-2027!", "192.168.1.50")
	if err != nil || newVer != 2 {
		t.Fatalf("ChangeAdminPassword: ver=%d err=%v", newVer, err)
	}
	if _, ok := st.VerifyAdminPassword("Admin-Strong-Pass-2026!"); ok {
		t.Fatal("old password must no longer verify")
	}

	// Reload from disk and verify persistence
	st2, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open reload: %v", err)
	}
	defer st2.Close()

	if st2.PwdVer() != 2 {
		t.Fatalf("reloaded PwdVer = %d, want 2", st2.PwdVer())
	}
	if ver, ok := st2.VerifyAdminPassword("Rotated-Admin-Pass-2027!"); !ok || ver != 2 {
		t.Fatalf("expected rotated password to verify after reload: ok=%v ver=%d", ok, ver)
	}
}

func TestMultiKeyLifecycleScopesEnvPolicyAndCrossRowAADTamper(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	envSecret := "agc_env_master_secret_0123456789abcdef"

	st, err := Open(Options{
		DataDir:       dir,
		EnvAPISecret:  envSecret,
		FlushInterval: time.Hour,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Create Open-Box probe-only key and AnGe-Panel full key
	probeView, probePlain, err := st.CreateAPIKey(CreateKeyInput{
		Name:          "Open-Box 节点排错",
		Caller:        "open-box",
		Scopes:        []string{ScopeBrowserRead, ScopeBrowserProbe},
		ExpiresInDays: 7,
	}, "192.0.2.10")
	if err != nil {
		t.Fatalf("CreateAPIKey probe: %v", err)
	}
	panelView, panelPlain, err := st.CreateAPIKey(CreateKeyInput{
		Name:   "AnGe-Panel 主面板",
		Caller: "ange-panel",
		Scopes: AllScopes,
	}, "192.0.2.10")
	if err != nil {
		t.Fatalf("CreateAPIKey panel: %v", err)
	}
	if probeView.SecretLength != len(probePlain) || probeView.SecretLength != DefaultAPIKeySecretLength {
		t.Fatalf("probeView.SecretLength = %d, want %d", probeView.SecretLength, len(probePlain))
	}
	if panelView.SecretLength != len(panelPlain) || panelView.SecretLength != DefaultAPIKeySecretLength {
		t.Fatalf("panelView.SecretLength = %d, want %d", panelView.SecretLength, len(panelPlain))
	}
	_, envStatus := st.ListAPIKeys()
	if envStatus.SecretLength != len(envSecret) || envStatus.Prefix == "" || envStatus.Suffix == "" {
		t.Fatalf("envStatus = %+v, want SecretLength=%d and non-empty Prefix/Suffix", envStatus, len(envSecret))
	}
	if envView, ok := st.GetAPIKeyByID(EnvMasterKeyID); !ok || envView.SecretLength != len(envSecret) {
		t.Fatalf("GetAPIKeyByID(__env__) = %+v ok=%v, want SecretLength=%d", envView, ok, len(envSecret))
	}

	if len(probeView.Scopes) != 2 || probeView.Scopes[0] != ScopeBrowserRead || probeView.Scopes[1] != ScopeBrowserProbe {
		t.Fatalf("probeView.Scopes = %v, want [%s %s]", probeView.Scopes, ScopeBrowserRead, ScopeBrowserProbe)
	}

	// Scope verification: probe key succeeds on read & probe, fails with InsufficientScopeError on control/launch
	if vk, err := st.VerifyBearerKey(probePlain, "192.0.2.21", ScopeBrowserProbe); err != nil || vk.ID != probeView.ID || len(vk.Scopes) != 2 {
		t.Fatalf("expected probe key to pass browser:probe with exact scopes: vk=%+v err=%v", vk, err)
	}
	var scopeErr *InsufficientScopeError
	if _, err := st.VerifyBearerKey(probePlain, "192.0.2.21", ScopeBrowserControl); !errors.As(err, &scopeErr) || scopeErr.RequiredScope != ScopeBrowserControl {
		t.Fatalf("expected InsufficientScopeError(browser:control), got: %v", err)
	}
	// Combined scope check (e.g. probe with keepTab=true requires probe + launch)
	if _, err := st.VerifyBearerKey(probePlain, "192.0.2.21", ScopeBrowserProbe, ScopeBrowserLaunch); !errors.As(err, &scopeErr) || scopeErr.RequiredScope != ScopeBrowserLaunch {
		t.Fatalf("expected InsufficientScopeError(browser:launch), got: %v", err)
	}

	// UpdateAPIKey scopes takes effect immediately for both view and bearer verification
	updatedProbe, err := st.UpdateAPIKey(probeView.ID, UpdateKeyInput{
		Scopes: []string{ScopeBrowserRead, ScopeBrowserProbe, ScopeBrowserLaunch},
	}, "192.0.2.10")
	if err != nil {
		t.Fatalf("UpdateAPIKey scopes add launch: %v", err)
	}
	if len(updatedProbe.Scopes) != 3 {
		t.Fatalf("updatedProbe.Scopes = %v, want 3 scopes", updatedProbe.Scopes)
	}
	if _, err := st.VerifyBearerKey(probePlain, "192.0.2.21", ScopeBrowserProbe, ScopeBrowserLaunch); err != nil {
		t.Fatalf("expected updated probe key to pass probe+launch, got: %v", err)
	}
	if _, err := st.UpdateAPIKey(probeView.ID, UpdateKeyInput{
		Scopes: []string{ScopeBrowserRead, ScopeBrowserProbe},
	}, "192.0.2.10"); err != nil {
		t.Fatalf("UpdateAPIKey restore probe scopes: %v", err)
	}

	// Omitted (nil) scopes default to AllScopes for backward compatibility; explicit empty slice is rejected
	defaultView, defaultPlain, err := st.CreateAPIKey(CreateKeyInput{Name: "Default Full"}, "192.0.2.10")
	if err != nil {
		t.Fatalf("CreateAPIKey nil scopes: %v", err)
	}
	if len(defaultView.Scopes) != len(AllScopes) {
		t.Fatalf("nil-scope key got %v, want AllScopes", defaultView.Scopes)
	}
	if _, err := st.VerifyBearerKey(defaultPlain, "192.0.2.21", ScopeBrowserControl); err != nil {
		t.Fatalf("expected nil-scope default key to pass control, got: %v", err)
	}
	if _, _, err := st.CreateAPIKey(CreateKeyInput{Name: "Empty Scopes", Scopes: []string{}}, "192.0.2.10"); err == nil {
		t.Fatal("expected explicit empty scopes slice to fail validation")
	}
	if err := st.DeleteAPIKey(defaultView.ID, "192.0.2.10"); err != nil {
		t.Fatalf("DeleteAPIKey defaultView: %v", err)
	}

	// Env master key works initially for all scopes, then is rejected when IgnoreEnvAPISecret=true
	if vk, err := st.VerifyBearerKey(envSecret, "127.0.0.1", ScopeBrowserControl); err != nil || !vk.IsEnv {
		t.Fatalf("expected env master key to pass: vk=%+v err=%v", vk, err)
	}
	if err := st.SetIgnoreEnvAPISecret(true, "192.0.2.10"); err != nil {
		t.Fatalf("SetIgnoreEnvAPISecret: %v", err)
	}
	if _, err := st.VerifyBearerKey(envSecret, "127.0.0.1", ScopeBrowserRead); !errors.Is(err, ErrInvalidBearer) {
		t.Fatalf("expected ignored env master key to fail with ErrInvalidBearer, got: %v", err)
	}

	// Reveal writes mandatory KEY_REVEAL audit entry and returns exact plaintext
	revealed, err := st.RevealAPIKey(probeView.ID, "view", "192.0.2.10")
	if err != nil || revealed != probePlain {
		t.Fatalf("RevealAPIKey: got=%q want=%q err=%v", revealed, probePlain, err)
	}
	revealAudits := st.ListAudit(AuditCategoryReveal, 10)
	if len(revealAudits) != 1 || revealAudits[0].Action != "KEY_REVEAL" {
		t.Fatalf("expected 1 KEY_REVEAL audit entry, got: %+v", revealAudits)
	}

	// Disable key -> must reject with ErrInvalidBearer
	disabled := false
	if _, err := st.UpdateAPIKey(probeView.ID, UpdateKeyInput{Enabled: &disabled}, "192.0.2.10"); err != nil {
		t.Fatalf("UpdateAPIKey disable: %v", err)
	}
	if _, err := st.VerifyBearerKey(probePlain, "192.0.2.21", ScopeBrowserRead); !errors.Is(err, ErrInvalidBearer) {
		t.Fatalf("expected disabled key to fail with ErrInvalidBearer, got: %v", err)
	}

	// Re-enable, then advance clock past 7-day expiry -> must reject with ErrInvalidBearer
	enabled := true
	if _, err := st.UpdateAPIKey(probeView.ID, UpdateKeyInput{Enabled: &enabled}, "192.0.2.10"); err != nil {
		t.Fatalf("UpdateAPIKey enable: %v", err)
	}
	now = now.Add(8 * 24 * time.Hour)
	if _, err := st.VerifyBearerKey(probePlain, "192.0.2.21", ScopeBrowserRead); !errors.Is(err, ErrInvalidBearer) {
		t.Fatalf("expected expired key to fail with ErrInvalidBearer, got: %v", err)
	}

	// Panel key still works and Close() flushes usage counter to state.json
	if _, err := st.VerifyBearerKey(panelPlain, "192.0.2.5", ScopeBrowserLaunch); err != nil {
		t.Fatalf("expected panel key to pass: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close flush: %v", err)
	}

	// Tamper state.json on disk: transplant panel key's sealedSecret onto probe key row -> reveal must fail!
	statePath := filepath.Join(dir, stateFileName)
	var disk persistedState
	rawBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	if err := json.Unmarshal(rawBytes, &disk); err != nil {
		t.Fatalf("unmarshal state.json: %v", err)
	}
	var panelCipher string
	for _, k := range disk.Keys {
		if k.ID == panelView.ID {
			panelCipher = k.SealedSecret
		}
	}
	for i := range disk.Keys {
		if disk.Keys[i].ID == probeView.ID {
			disk.Keys[i].SealedSecret = panelCipher
		}
	}
	tamperedBytes, _ := json.MarshalIndent(disk, "", "  ")
	if err := os.WriteFile(statePath, tamperedBytes, 0o600); err != nil {
		t.Fatalf("write tampered state.json: %v", err)
	}

	stReload, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open tampered state: %v", err)
	}
	defer stReload.Close()

	if _, err := stReload.RevealAPIKey(probeView.ID, "view", "192.0.2.10"); !errors.Is(err, ErrUnsealFailed) {
		t.Fatalf("expected cross-row transplanted ciphertext to fail with ErrUnsealFailed, got: %v", err)
	}

	keys, _ := stReload.ListAPIKeys()
	for _, kv := range keys {
		if kv.ID == panelView.ID {
			if kv.UseCount != 1 {
				t.Fatalf("expected flushed UseCount=1 for panel key, got %d", kv.UseCount)
			}
			if kv.SecretLength != len(panelPlain) {
				t.Fatalf("expected panel key SecretLength=%d after reload, got %d", len(panelPlain), kv.SecretLength)
			}
		}
		if kv.ID == probeView.ID {
			if kv.SealState != "unreadable" {
				t.Fatalf("expected tampered key SealState=unreadable, got %q", kv.SealState)
			}
			if kv.SecretLength != DefaultAPIKeySecretLength {
				t.Fatalf("expected unreadable key fallback SecretLength=%d, got %d", DefaultAPIKeySecretLength, kv.SecretLength)
			}
		}
	}
}

func TestAuditRingBufferTruncationAt500(t *testing.T) {
	st, err := Open(Options{
		Stateless:     true,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open stateless: %v", err)
	}
	defer st.Close()

	for i := 1; i <= 560; i++ {
		st.RecordAudit("PROBE", AuditCategoryControl, "tester", "127.0.0.1", "run", false)
	}
	all := st.ListAudit(AuditCategoryAll, 600)
	if len(all) != MaxAuditEntries {
		t.Fatalf("len(audit) = %d, want %d", len(all), MaxAuditEntries)
	}
	// Newest entry should end with sequence _560, oldest kept should end with _61
	if !strings.HasSuffix(all[0].ID, "_560") {
		t.Fatalf("newest audit ID = %q, want suffix _560", all[0].ID)
	}
	if !strings.HasSuffix(all[len(all)-1].ID, "_61") {
		t.Fatalf("oldest kept audit ID = %q, want suffix _61", all[len(all)-1].ID)
	}
}

func TestSettingsDisableAutoSleepPersistsAcrossReload(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Default zero-value Options still resolves to 15m auto-sleep
	if got := st.GetSettings(); got.IdleTimeoutMin != 15 || got.AutoSleepDisabled {
		t.Fatalf("default settings = %+v, want idleTimeoutMin=15 autoSleepDisabled=false", got)
	}

	// Disable auto-sleep via UpdateSettings(idleTimeoutMin=0)
	cur := st.GetSettings()
	cur.IdleTimeoutMin = 0
	saved, err := st.UpdateSettings(cur, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(0): %v", err)
	}
	if saved.IdleTimeoutMin != 0 || !saved.AutoSleepDisabled {
		t.Fatalf("saved settings = %+v, want idleTimeoutMin=0 autoSleepDisabled=true", saved)
	}
	audits := st.ListAudit(AuditCategoryControl, 5)
	if len(audits) == 0 || !strings.Contains(audits[0].Detail, "已关闭(常驻)") {
		t.Fatalf("expected audit detail to mention 已关闭(常驻), got %+v", audits)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen from disk -> must stay 0 (never silently revert to 15!)
	st2, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer st2.Close()

	reloaded := st2.GetSettings()
	if reloaded.IdleTimeoutMin != 0 || !reloaded.AutoSleepDisabled {
		t.Fatalf("reloaded settings = %+v, want idleTimeoutMin=0 autoSleepDisabled=true", reloaded)
	}

	// Re-enabling auto-sleep by setting only idleTimeoutMin=25 clears AutoSleepDisabled even if caller echoed true
	reloaded.IdleTimeoutMin = 25
	updated, err := st2.UpdateSettings(reloaded, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(25): %v", err)
	}
	if updated.IdleTimeoutMin != 25 || updated.AutoSleepDisabled {
		t.Fatalf("updated settings = %+v, want idleTimeoutMin=25 autoSleepDisabled=false", updated)
	}
}

func TestStreamSettingsPresetsValidationRevisionAndPersistence(t *testing.T) {
	dir := t.TempDir()

	// 1. Preset matrix & DetectStreamPreset
	for _, tc := range []struct {
		name          string
		preset        string
		fps           int
		crf           int
		poCRF         int
		useCSSScaling bool
	}{
		{"low", StreamPresetLow, 24, 28, 20, true},
		{"medium", StreamPresetMedium, 30, 22, 14, false},
		{"high", StreamPresetHigh, 60, 14, 8, false},
	} {
		cfg := StreamPresetSettings(tc.preset)
		if cfg.Framerate != tc.fps || cfg.VideoCRF != tc.crf || cfg.PaintOverCRF != tc.poCRF || cfg.UseCSSScaling != tc.useCSSScaling {
			t.Fatalf("preset %s: got fps=%d crf=%d poCrf=%d cssScaling=%v, want %d/%d/%d/%v", tc.name, cfg.Framerate, cfg.VideoCRF, cfg.PaintOverCRF, cfg.UseCSSScaling, tc.fps, tc.crf, tc.poCRF, tc.useCSSScaling)
		}
		if got := DetectStreamPreset(cfg); got != tc.preset {
			t.Fatalf("DetectStreamPreset(%s) = %q, want %q", tc.name, got, tc.preset)
		}
	}

	// Custom detection when any parameter diverges
	custom := StreamPresetSettings(StreamPresetMedium)
	custom.Framerate = 45
	if got := DetectStreamPreset(custom); got != StreamPresetCustom {
		t.Fatalf("DetectStreamPreset(custom) = %q, want %q", got, StreamPresetCustom)
	}

	// 2. Validation boundaries
	badCases := []StreamSettings{
		func() StreamSettings { c := DefaultStreamSettings(); c.Framerate = 7; return c }(),
		func() StreamSettings { c := DefaultStreamSettings(); c.Framerate = 61; return c }(),
		func() StreamSettings { c := DefaultStreamSettings(); c.VideoCRF = 4; return c }(),
		func() StreamSettings { c := DefaultStreamSettings(); c.PaintOverCRF = 51; return c }(),
		func() StreamSettings { c := DefaultStreamSettings(); c.VideoBitrateMbps = 0; return c }(),
		func() StreamSettings { c := DefaultStreamSettings(); c.AudioBitrateKbps = 16; return c }(),
	}
	for i, bc := range badCases {
		if _, err := ValidateStreamSettings(bc); err == nil {
			t.Fatalf("badCase[%d] %+v: expected validation error, got nil", i, bc)
		}
	}

	// 3. Legacy state.json without "stream" field auto-backfills medium defaults
	st, err := Open(Options{DataDir: dir, FlushInterval: time.Hour})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	statePath := filepath.Join(dir, stateFileName)
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		t.Fatalf("unmarshal state.json: %v", err)
	}
	if settingsMap, ok := rawMap["settings"].(map[string]any); ok {
		delete(settingsMap, "stream")
	}
	legacyBytes, _ := json.MarshalIndent(rawMap, "", "  ")
	if err := os.WriteFile(statePath, legacyBytes, 0o600); err != nil {
		t.Fatalf("write legacy state.json: %v", err)
	}

	st2, err := Open(Options{DataDir: dir, FlushInterval: time.Hour})
	if err != nil {
		t.Fatalf("Open legacy state: %v", err)
	}
	gotDefault := st2.GetSettings().Stream
	if gotDefault.Preset != StreamPresetMedium || gotDefault.Framerate != 30 || gotDefault.VideoCRF != 22 || gotDefault.PaintOverCRF != 14 || gotDefault.UseCSSScaling {
		t.Fatalf("legacy backfill stream = %+v, want medium(30fps/CRF22/poCRF14/nativeHiDPI)", gotDefault)
	}
	rev0 := gotDefault.Revision

	// 4. Updating non-stream settings keeps Revision unchanged
	cur := st2.GetSettings()
	cur.DisconnectGraceSec = 90
	saved1, err := st2.UpdateSettings(cur, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings non-stream: %v", err)
	}
	if saved1.Stream.Revision != rev0 {
		t.Fatalf("non-stream update changed Revision from %d to %d", rev0, saved1.Stream.Revision)
	}

	// 5. Updating stream settings increments Revision & auto-detects preset
	cur = st2.GetSettings()
	cur.Stream = StreamPresetSettings(StreamPresetHigh)
	cur.Stream.Framerate = 48 // diverges from high -> custom
	saved2, err := st2.UpdateSettings(cur, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings stream: %v", err)
	}
	if saved2.Stream.Revision != rev0+1 || saved2.Stream.Preset != StreamPresetCustom {
		t.Fatalf("saved2.Stream = %+v, want revision=%d preset=custom", saved2.Stream, rev0+1)
	}
	audits := st2.ListAudit(AuditCategoryControl, 5)
	if len(audits) == 0 || !strings.Contains(audits[0].Detail, "画质=自定义(48fps/CRF14)") {
		t.Fatalf("expected audit detail to include 画质=自定义(48fps/CRF14), got %+v", audits)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close st2: %v", err)
	}

	// 6. Reload from disk preserves StreamSettings & Revision
	st3, err := Open(Options{DataDir: dir, FlushInterval: time.Hour})
	if err != nil {
		t.Fatalf("Open reload: %v", err)
	}
	defer st3.Close()
	reloaded := st3.GetSettings().Stream
	if reloaded.Revision != rev0+1 || reloaded.Framerate != 48 || reloaded.Preset != StreamPresetCustom || !reloaded.VideoFullcolor {
		t.Fatalf("reloaded Stream = %+v, want rev=%d fps=48 preset=custom fullcolor=true", reloaded, rev0+1)
	}
}

func TestHideSelkiesSidebarPersistenceAndRevisionIncrement(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(Options{DataDir: dir, FlushInterval: time.Hour})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Default on fresh initialization is true (sidebar hidden by default)
	cur := st.GetSettings()
	if !cur.HideSelkiesSidebar {
		t.Fatalf("default HideSelkiesSidebar = false, want true")
	}
	rev0 := cur.Stream.Revision

	// 1. Toggling HideSelkiesSidebar=false increments Stream.Revision and records 侧边栏=显示 in audit log
	cur.HideSelkiesSidebar = false
	saved1, err := st.UpdateSettings(cur, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(HideSelkiesSidebar=false): %v", err)
	}
	if saved1.HideSelkiesSidebar || saved1.Stream.Revision != rev0+1 {
		t.Fatalf("saved1 = %+v, want HideSelkiesSidebar=false Revision=%d", saved1, rev0+1)
	}
	audits := st.ListAudit(AuditCategoryControl, 5)
	if len(audits) == 0 || !strings.Contains(audits[0].Detail, "侧边栏=显示") {
		t.Fatalf("expected audit detail to include 侧边栏=显示, got %+v", audits)
	}

	// 2. Saving again with HideSelkiesSidebar unchanged does NOT bump Stream.Revision
	savedSame, err := st.UpdateSettings(saved1, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(unchanged): %v", err)
	}
	if savedSame.Stream.Revision != rev0+1 {
		t.Fatalf("unchanged HideSelkiesSidebar bumped Revision from %d to %d", rev0+1, savedSame.Stream.Revision)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 3. Reload from disk preserves explicit HideSelkiesSidebar=false (zero bounce-back!) and Revision
	st2, err := Open(Options{DataDir: dir, FlushInterval: time.Hour})
	if err != nil {
		t.Fatalf("Open reload: %v", err)
	}
	defer st2.Close()

	reloaded := st2.GetSettings()
	if reloaded.HideSelkiesSidebar || reloaded.Stream.Revision != rev0+1 {
		t.Fatalf("reloaded = %+v, want HideSelkiesSidebar=false Revision=%d", reloaded, rev0+1)
	}

	// 4. Toggling back to true increments Stream.Revision again and records 侧边栏=隐藏
	reloaded.HideSelkiesSidebar = true
	saved2, err := st2.UpdateSettings(reloaded, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(HideSelkiesSidebar=true): %v", err)
	}
	if !saved2.HideSelkiesSidebar || saved2.Stream.Revision != rev0+2 {
		t.Fatalf("saved2 = %+v, want HideSelkiesSidebar=true Revision=%d", saved2, rev0+2)
	}
	audits2 := st2.ListAudit(AuditCategoryControl, 5)
	if len(audits2) == 0 || !strings.Contains(audits2[0].Detail, "侧边栏=隐藏") {
		t.Fatalf("expected audit detail to include 侧边栏=隐藏, got %+v", audits2)
	}
}

func TestChromeSyncSettingsBackfillPersistenceAndManagedPolicyMapping(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(Options{DataDir: dir, FlushInterval: time.Hour})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// 1. Fresh store defaults to DefaultChromeSyncSettings() (only AllowSignin, SyncEnabled, SyncPasswords, SyncAutofill = true)
	def := st.GetSettings().ChromeSync
	if def != DefaultChromeSyncSettings() {
		t.Fatalf("fresh ChromeSync = %+v, want %+v", def, DefaultChromeSyncSettings())
	}
	if !def.Configured || !def.AllowSignin || !def.SyncEnabled || !def.SyncPasswords || !def.SyncAutofill ||
		def.SyncExtensions || def.SyncBookmarks || def.SyncHistory || def.SyncTabs || def.SyncPreferences {
		t.Fatalf("unexpected DefaultChromeSyncSettings fields: %+v", def)
	}

	// BuildChromeManagedPolicy on DefaultChromeSyncSettings() -> disables the 5 non-password/autofill categories
	polDef := BuildChromeManagedPolicy(def)
	if polDef["BrowserSignin"] != 1 || polDef["SyncDisabled"] != false {
		t.Fatalf("polDef = %+v", polDef)
	}
	wantDefDisabled := []string{
		"extensions", "apps",
		"bookmarks", "readingList",
		"typedUrls",
		"tabs",
		"preferences", "themes",
	}
	gotDefDisabled, ok := polDef["SyncTypesListDisabled"].([]string)
	if !ok || strings.Join(gotDefDisabled, ",") != strings.Join(wantDefDisabled, ",") {
		t.Fatalf("default SyncTypesListDisabled = %v, want %v", polDef["SyncTypesListDisabled"], wantDefDisabled)
	}

	// BuildChromeManagedPolicy when all 7 categories are enabled -> SyncTypesListDisabled=[]
	polAll := BuildChromeManagedPolicy(ChromeSyncSettings{
		Configured:      true,
		AllowSignin:     true,
		SyncEnabled:     true,
		SyncExtensions:  true,
		SyncBookmarks:   true,
		SyncPasswords:   true,
		SyncHistory:     true,
		SyncTabs:        true,
		SyncAutofill:    true,
		SyncPreferences: true,
	})
	if list, ok := polAll["SyncTypesListDisabled"].([]string); !ok || len(list) != 0 {
		t.Fatalf("expected empty []string for all-enabled SyncTypesListDisabled, got %#v", polAll["SyncTypesListDisabled"])
	}

	// 2. Simulate legacy state.json without chromeSync field -> reload auto-backfills DefaultChromeSyncSettings()
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	statePath := filepath.Join(dir, stateFileName)
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		t.Fatalf("unmarshal state.json: %v", err)
	}
	if sm, ok := rawMap["settings"].(map[string]any); ok {
		delete(sm, "chromeSync")
	}
	legacyRaw, _ := json.MarshalIndent(rawMap, "", "  ")
	if err := os.WriteFile(statePath, legacyRaw, 0o600); err != nil {
		t.Fatalf("write legacy state.json: %v", err)
	}

	st2, err := Open(Options{DataDir: dir, FlushInterval: time.Hour})
	if err != nil {
		t.Fatalf("Open legacy: %v", err)
	}
	if got := st2.GetSettings().ChromeSync; got != DefaultChromeSyncSettings() {
		t.Fatalf("legacy backfilled ChromeSync = %+v, want %+v", got, DefaultChromeSyncSettings())
	}

	// 3. Per-category mapping check across all 7 categories + audit log summary
	cur := st2.GetSettings()
	cur.ChromeSync = ChromeSyncSettings{
		Configured:      true,
		AllowSignin:     true,
		SyncEnabled:     true,
		SyncExtensions:  false,
		SyncBookmarks:   false,
		SyncPasswords:   true,
		SyncHistory:     true,
		SyncTabs:        true,
		SyncAutofill:    true,
		SyncPreferences: true,
	}
	savedPartial, err := st2.UpdateSettings(cur, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings partial sync: %v", err)
	}
	if savedPartial.ChromeSync.SyncExtensions || savedPartial.ChromeSync.SyncBookmarks || !savedPartial.ChromeSync.SyncPasswords {
		t.Fatalf("savedPartial.ChromeSync = %+v", savedPartial.ChromeSync)
	}
	audits := st2.ListAudit(AuditCategoryControl, 5)
	if len(audits) == 0 || !strings.Contains(audits[0].Detail, "Google同步=已启用(关闭: extensions,bookmarks)") {
		t.Fatalf("expected audit detail to include Google同步=已启用(关闭: extensions,bookmarks), got %+v", audits)
	}

	polAllDisabled := BuildChromeManagedPolicy(ChromeSyncSettings{
		Configured:      true,
		AllowSignin:     false,
		SyncEnabled:     false,
		SyncExtensions:  false,
		SyncBookmarks:   false,
		SyncPasswords:   false,
		SyncHistory:     false,
		SyncTabs:        false,
		SyncAutofill:    false,
		SyncPreferences: false,
	})
	if polAllDisabled["BrowserSignin"] != 0 || polAllDisabled["SyncDisabled"] != true {
		t.Fatalf("polAllDisabled header = %+v", polAllDisabled)
	}
	wantDisabled := []string{
		"extensions", "apps",
		"bookmarks", "readingList",
		"passwords",
		"typedUrls",
		"tabs",
		"autofill", "payments",
		"preferences", "themes",
	}
	gotDisabled, _ := polAllDisabled["SyncTypesListDisabled"].([]string)
	if strings.Join(gotDisabled, ",") != strings.Join(wantDisabled, ",") {
		t.Fatalf("SyncTypesListDisabled = %v, want %v", gotDisabled, wantDisabled)
	}

	// 4. Persist all-false ChromeSync across reload (Configured=true prevents accidental default overwrite)
	cur2 := st2.GetSettings()
	cur2.ChromeSync = ChromeSyncSettings{Configured: true, AllowSignin: true, SyncEnabled: false}
	if _, err := st2.UpdateSettings(cur2, "127.0.0.1"); err != nil {
		t.Fatalf("UpdateSettings sync disabled: %v", err)
	}
	audits2 := st2.ListAudit(AuditCategoryControl, 5)
	if len(audits2) == 0 || !strings.Contains(audits2[0].Detail, "Google同步=已关闭") {
		t.Fatalf("expected audit detail to include Google同步=已关闭, got %+v", audits2)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close st2: %v", err)
	}

	st3, err := Open(Options{DataDir: dir, FlushInterval: time.Hour})
	if err != nil {
		t.Fatalf("Open reload st3: %v", err)
	}
	defer st3.Close()
	reloaded := st3.GetSettings().ChromeSync
	if !reloaded.Configured || !reloaded.AllowSignin || reloaded.SyncEnabled || reloaded.SyncPasswords {
		t.Fatalf("reloaded ChromeSync = %+v, want AllowSignin=true SyncEnabled=false SyncPasswords=false", reloaded)
	}
}

func TestThreeGlobalDefaultsAndZeroBounceBackPersistence(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.LoadFromLookup(func(k string) (string, bool) {
		if k == "ANGE_CHROME_DATA_DIR" {
			return dir, true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("config.LoadFromLookup: %v", err)
	}
	if cfg.DefaultUIMode != UIModeImmersive {
		t.Fatalf("cfg.DefaultUIMode = %q, want %q", cfg.DefaultUIMode, UIModeImmersive)
	}

	st, err := NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("NewFromConfig: %v", err)
	}

	// 1. Verify all three global defaults on fresh NewFromConfig
	if gotMode := st.DefaultUIMode(); gotMode != UIModeImmersive {
		t.Fatalf("fresh st.DefaultUIMode() = %q, want %q", gotMode, UIModeImmersive)
	}
	initSettings := st.GetSettings()
	if initSettings.DefaultUIMode != UIModeImmersive || initSettings.ImmersiveMethod != ImmersiveMethodApp || initSettings.ImmersiveShellDisabled {
		t.Fatalf("fresh UI settings = %+v, want DefaultUIMode=immersive ImmersiveMethod=app ImmersiveShellDisabled=false", initSettings)
	}
	if !initSettings.HideSelkiesSidebar {
		t.Fatalf("fresh HideSelkiesSidebar = false, want true (hidden by default)")
	}
	syncCfg := initSettings.ChromeSync
	if !syncCfg.Configured || !syncCfg.AllowSignin || !syncCfg.SyncEnabled ||
		!syncCfg.SyncPasswords || !syncCfg.SyncAutofill ||
		syncCfg.SyncExtensions || syncCfg.SyncBookmarks || syncCfg.SyncHistory || syncCfg.SyncTabs || syncCfg.SyncPreferences {
		t.Fatalf("fresh ChromeSync = %+v, want only AllowSignin/SyncEnabled/SyncPasswords/SyncAutofill=true", syncCfg)
	}
	pol := BuildChromeManagedPolicy(syncCfg)
	wantDisabled := []string{
		"extensions", "apps",
		"bookmarks", "readingList",
		"typedUrls",
		"tabs",
		"preferences", "themes",
	}
	gotDisabled, _ := pol["SyncTypesListDisabled"].([]string)
	if strings.Join(gotDisabled, ",") != strings.Join(wantDisabled, ",") {
		t.Fatalf("BuildChromeManagedPolicy SyncTypesListDisabled = %v, want %v", gotDisabled, wantDisabled)
	}

	// 2. Simulate admin saving DefaultUIMode="standard" and HideSelkiesSidebar=false via JSON payload (same path as PUT /admin/api/settings)
	payload := initSettings
	payload.DefaultUIMode = UIModeStandard
	payload.ImmersiveShellDisabled = true
	payload.HideSelkiesSidebar = false
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("json.Marshal(payload): %v", err)
	}
	if !strings.Contains(string(bodyBytes), `"hideSelkiesSidebar":false`) {
		t.Fatalf("marshaled RuntimeSettings must explicitly include hideSelkiesSidebar:false (no omitempty), got: %s", string(bodyBytes))
	}
	var decoded RuntimeSettings
	if err := json.Unmarshal(bodyBytes, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(RuntimeSettings): %v", err)
	}
	saved, err := st.UpdateSettings(decoded, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(standard + showSidebar): %v", err)
	}
	if saved.DefaultUIMode != UIModeStandard || saved.HideSelkiesSidebar {
		t.Fatalf("saved settings = %+v, want DefaultUIMode=standard HideSelkiesSidebar=false", saved)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Verify raw state.json on disk explicitly persisted "hideSelkiesSidebar": false
	stateBytes, err := os.ReadFile(filepath.Join(dir, stateFileName))
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	if !strings.Contains(string(stateBytes), `"hideSelkiesSidebar": false`) {
		t.Fatalf("state.json missing explicit hideSelkiesSidebar: false:\n%s", string(stateBytes))
	}

	// 3. Reopen the same DataDir via NewFromConfig(cfg) (where cfg.DefaultUIMode is still "immersive" and default HideSelkiesSidebar is true)
	stReopen, err := NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("NewFromConfig reopen: %v", err)
	}
	defer stReopen.Close()

	if gotMode := stReopen.DefaultUIMode(); gotMode != UIModeStandard {
		t.Fatalf("reopened st.DefaultUIMode() = %q, want %q (zero bounce-back)", gotMode, UIModeStandard)
	}
	reopened := stReopen.GetSettings()
	if reopened.DefaultUIMode != UIModeStandard || reopened.HideSelkiesSidebar {
		t.Fatalf("reopened settings = %+v, want DefaultUIMode=standard HideSelkiesSidebar=false", reopened)
	}
	eff := stReopen.ResolveEffectivePolicy(StandaloneNamespace)
	if eff.DefaultUIMode != UIModeStandard || eff.HideSelkiesSidebar {
		t.Fatalf("ResolveEffectivePolicy(standalone) = %+v, want DefaultUIMode=standard HideSelkiesSidebar=false", eff)
	}
	ws, err := stReopen.EnsureWorkspace(StandaloneWorkspace(), "")
	if err != nil {
		t.Fatalf("EnsureWorkspace(standalone): %v", err)
	}
	if ws.UIMode != UIModeStandard {
		t.Fatalf("EnsureWorkspace(standalone).UIMode = %q, want %q", ws.UIMode, UIModeStandard)
	}
}

func TestKeyViewExpiryCannotMutateStore(t *testing.T) {
	s := openPersistenceStore(t, t.TempDir())
	key, _, err := s.CreateAPIKey(CreateKeyInput{Name: "test", ExpiresInDays: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	*key.ExpiresAt = 1
	if !s.ActiveIssuer(key.ID, key.EffectiveNamespace) {
		t.Error("changing a returned view revoked a key")
	}
	got, _ := s.GetAPIKeyByID(key.ID)
	if got.Expired {
		t.Error("key expiry mutated through shared pointer")
	}
}

func TestKeyLifetimeBounds(t *testing.T) {
	s := openPersistenceStore(t, t.TempDir())
	key, _, err := s.CreateAPIKey(CreateKeyInput{Name: "test", ExpiresInDays: 30}, "")
	if err != nil {
		t.Fatal(err)
	}
	days := int((1<<63-1)/(24*time.Hour)) + 1
	if _, _, err := s.CreateAPIKey(CreateKeyInput{Name: "invalid", ExpiresInDays: days}, ""); !errors.Is(err, ErrInvalidKeyInput) {
		t.Errorf("create accepted duration overflow: %v", err)
	}
	if _, err := s.UpdateAPIKey(key.ID, UpdateKeyInput{ExpiresInDays: &days}, ""); !errors.Is(err, ErrInvalidKeyInput) {
		t.Errorf("update accepted duration overflow: %v", err)
	}
	if !s.ActiveIssuer(key.ID, key.EffectiveNamespace) {
		t.Error("invalid duration disabled an existing key")
	}
}

func TestMovingKeyKeepsSharedSourcePolicy(t *testing.T) {
	dir := t.TempDir()
	s := openPersistenceStore(t, dir)
	first, _, err := s.CreateAPIKey(CreateKeyInput{Name: "first"}, "")
	if err != nil {
		t.Fatal(err)
	}
	ns := first.EffectiveNamespace
	if _, _, err := s.CreateAPIKey(CreateKeyInput{Name: "second", Namespace: ns}, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.UpdateAppPolicy(ns, AppPolicy{IdleTimeoutMin: intPtr(42)}, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateAPIKey(first.ID, UpdateKeyInput{Namespace: strPtr("new-app")}, ""); err != nil {
		t.Fatal(err)
	}
	reloaded := openPersistenceStore(t, dir)
	if got := reloaded.ResolveEffectivePolicy(ns); !got.HasCustomPolicy || got.IdleTimeoutMin != 42 {
		t.Error("moving a key stripped policy from remaining key")
	}
	if got := reloaded.ResolveEffectivePolicy("new-app"); !got.HasCustomPolicy || got.IdleTimeoutMin != 42 {
		t.Error("destination did not inherit moving key's policy")
	}
}

func TestPasswordStrengthCountsUnicodeCharacters(t *testing.T) {
	for _, tc := range []struct {
		password string
		valid    bool
	}{
		{strings.Repeat("字", 3), false},
		{strings.Repeat("🔒", MinPasswordLen-1), false},
		{strings.Repeat("字", MinPasswordLen), true},
		{strings.Repeat("🔒", MaxPasswordLen), true},
		{strings.Repeat("字", MaxPasswordLen+1), false},
		{strings.Repeat("a", MaxPasswordLen+1), false},
	} {
		if valid := validatePasswordStrength(tc.password) == nil; valid != tc.valid {
			t.Errorf("%d characters (%d bytes) accepted=%v, want %v", len([]rune(tc.password)), len(tc.password), valid, tc.valid)
		}
	}
}

func TestConcurrentPasswordRotationCommitsOnce(t *testing.T) {
	st, err := Open(Options{DataDir: t.TempDir(), FlushInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const initial = "initial-password"
	if _, err := st.SetupAdminPassword(initial, ""); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, next := range []string{"next-password-one", "next-password-two"} {
		go func() {
			<-start
			_, err := st.ChangeAdminPassword(initial, next, "")
			results <- err
		}()
	}
	close(start)
	var success, stale int
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			success++
		case errors.Is(err, ErrInvalidPassword):
			stale++
		default:
			t.Fatal(err)
		}
	}
	if success != 1 || stale != 1 || st.PwdVer() != 2 {
		t.Fatalf("commits=%d stale=%d version=%d", success, stale, st.PwdVer())
	}
}
