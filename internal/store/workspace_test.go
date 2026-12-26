package store

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTwoLevelWorkspaceIsolationAndPathSafety(t *testing.T) {
	// 1. Different explicit namespaces with identical userId must derive strictly isolated workspaces.
	wsPanel, err := DeriveWorkspaceIdentity("ange-panel", "user_42")
	if err != nil {
		t.Fatalf("DeriveWorkspaceIdentity(ange-panel, user_42): %v", err)
	}
	wsOpenBox, err := DeriveWorkspaceIdentity("open-box", "user_42")
	if err != nil {
		t.Fatalf("DeriveWorkspaceIdentity(open-box, user_42): %v", err)
	}
	if wsPanel.WorkspaceKey != "ange-panel/user_42" || wsOpenBox.WorkspaceKey != "open-box/user_42" {
		t.Fatalf("unexpected workspace keys: panel=%q openbox=%q", wsPanel.WorkspaceKey, wsOpenBox.WorkspaceKey)
	}
	if wsPanel.Slug == wsOpenBox.Slug || wsPanel.ContainerName == wsOpenBox.ContainerName {
		t.Fatalf("cross-namespace collision: panel=%+v openbox=%+v", wsPanel, wsOpenBox)
	}
	if !IsValidManagedContainerName(wsPanel.ContainerName) || !IsValidManagedContainerName(wsOpenBox.ContainerName) {
		t.Fatalf("derived container names failed managed pattern: %q / %q", wsPanel.ContainerName, wsOpenBox.ContainerName)
	}

	// 2. Empty namespace on different API keys must derive per-key isolated namespaces ("key_<id>"), never merging.
	nsKey1 := EffectiveKeyNamespace("k_1111aaaa", "")
	nsKey2 := EffectiveKeyNamespace("k_2222bbbb", "")
	if nsKey1 != "key_k_1111aaaa" || nsKey2 != "key_k_2222bbbb" || nsKey1 == nsKey2 {
		t.Fatalf("empty namespace keys must isolate per key ID: ns1=%q ns2=%q", nsKey1, nsKey2)
	}
	wsKey1, err := DeriveWorkspaceIdentity(nsKey1, "u1")
	if err != nil {
		t.Fatalf("DeriveWorkspaceIdentity key1: %v", err)
	}
	wsKey2, err := DeriveWorkspaceIdentity(nsKey2, "u1")
	if err != nil {
		t.Fatalf("DeriveWorkspaceIdentity key2: %v", err)
	}
	if wsKey1.Slug == wsKey2.Slug || wsKey1.ContainerName == wsKey2.ContainerName {
		t.Fatalf("per-key default namespaces collided: %+v vs %+v", wsKey1, wsKey2)
	}

	// 3. Standalone workspace is strictly isolated and maps to <data>/browser-config while user workspaces map to <data>/users/<slug>/config.
	sw := StandaloneWorkspace()
	if sw.WorkspaceKey != StandaloneWorkspaceKey || sw.ContainerName != StandaloneContainerName || !sw.IsStandalone {
		t.Fatalf("unexpected StandaloneWorkspace: %+v", sw)
	}
	if !IsValidManagedContainerName(sw.ContainerName) {
		t.Fatalf("StandaloneContainerName %q must match managed pattern", sw.ContainerName)
	}
	if got := HostConfigDir("/srv/ange-chrome/data", sw); got != filepath.Join("/srv/ange-chrome/data", "browser-config") {
		t.Fatalf("standalone HostConfigDir = %q", got)
	}
	if got := HostConfigDir("/srv/ange-chrome/data", wsPanel); got != filepath.Join("/srv/ange-chrome/data", "users", wsPanel.Slug, "config") {
		t.Fatalf("user HostConfigDir = %q", got)
	}
	if _, err := DeriveWorkspaceIdentity(StandaloneNamespace, "other"); !errors.Is(err, ErrInvalidNamespace) {
		t.Fatalf("expected ErrInvalidNamespace for standalone/other, got %v", err)
	}

	// 4. Path traversal and reserved namespace rejections.
	if _, err := ValidateNamespace("standalone"); !errors.Is(err, ErrInvalidNamespace) {
		t.Fatalf("expected standalone namespace to be rejected on API keys, got %v", err)
	}
	if _, err := ValidateNamespace("bad/ns"); !errors.Is(err, ErrInvalidNamespace) {
		t.Fatalf("expected slash in namespace to be rejected, got %v", err)
	}
	for _, badUID := range []string{"", "   ", "../admin", "a..b", "team/alice", strings.Repeat("x", MaxUserIDRunes+1)} {
		if _, err := SanitizeUserID(badUID); !errors.Is(err, ErrInvalidUserID) {
			t.Fatalf("SanitizeUserID(%q) expected ErrInvalidUserID, got %v", badUID, err)
		}
	}
	// ResolveUserID fallback priority and fail-closed behavior on malicious userId.
	if uid, err := ResolveUserID("", "op_7", true); err != nil || uid != "op_7" {
		t.Fatalf("ResolveUserID operator fallback: uid=%q err=%v", uid, err)
	}
	if uid, err := ResolveUserID("", "", true); err != nil || uid != SharedUserID {
		t.Fatalf("ResolveUserID shared fallback: uid=%q err=%v", uid, err)
	}
	if _, err := ResolveUserID("", "", false); !errors.Is(err, ErrInvalidUserID) {
		t.Fatalf("ResolveUserID(allowSharedFallback=false) expected ErrInvalidUserID, got %v", err)
	}
	if _, err := ResolveUserID("../admin", "op_7", true); !errors.Is(err, ErrInvalidUserID) {
		t.Fatalf("ResolveUserID must fail closed on invalid explicit userId, got %v", err)
	}
}

func TestKeyNamespacePatchSessionRevocationAndPoolSettingsPersistence(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 19, 10, 0, 0, 500_000_000, time.UTC)

	st, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// 1. Default pool settings: maxActiveBrowsers=2, defaultUiMode="immersive"
	if gotMax := st.MaxActiveBrowsers(); gotMax != DefaultMaxActiveBrowsers {
		t.Fatalf("default MaxActiveBrowsers = %d, want %d", gotMax, DefaultMaxActiveBrowsers)
	}
	if gotMode := st.DefaultUIMode(); gotMode != UIModeImmersive {
		t.Fatalf("default DefaultUIMode = %q, want %q", gotMode, UIModeImmersive)
	}

	// 2. Create key without namespace -> effectiveNamespace is "key_" + ID; forbidding "standalone"
	if _, _, err := st.CreateAPIKey(CreateKeyInput{
		Name:      "Illegal Standalone Key",
		Namespace: "standalone",
		Scopes:    AllScopes,
	}, "127.0.0.1"); !errors.Is(err, ErrInvalidNamespace) {
		t.Fatalf("expected ErrInvalidNamespace when creating key with namespace=standalone, got %v", err)
	}

	view, plain, err := st.CreateAPIKey(CreateKeyInput{
		Name:   "Multi-App Key",
		Scopes: AllScopes,
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if view.Namespace != "" || view.EffectiveNamespace != "key_"+view.ID {
		t.Fatalf("unexpected initial key namespace view: %+v", view)
	}

	// PATCH namespace -> "ange-panel"
	nsPanel := "AnGe-Panel"
	patched, err := st.UpdateAPIKey(view.ID, UpdateKeyInput{Namespace: &nsPanel}, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateAPIKey(ange-panel): %v", err)
	}
	if patched.Namespace != "ange-panel" || patched.EffectiveNamespace != "ange-panel" {
		t.Fatalf("unexpected patched namespace: %+v", patched)
	}
	vk, err := st.VerifyBearerKey(plain, "127.0.0.1", ScopeBrowserLaunch)
	if err != nil || vk.EffectiveNamespace() != "ange-panel" {
		t.Fatalf("VerifyBearerKey after namespace PATCH: vk=%+v err=%v", vk, err)
	}

	// PATCH namespace="standalone" must fail
	nsReserved := "standalone"
	if _, err := st.UpdateAPIKey(view.ID, UpdateKeyInput{Namespace: &nsReserved}, "127.0.0.1"); !errors.Is(err, ErrInvalidNamespace) {
		t.Fatalf("expected ErrInvalidNamespace on PATCH standalone, got %v", err)
	}

	// PATCH namespace="" clears back to per-key isolation
	nsEmpty := ""
	cleared, err := st.UpdateAPIKey(view.ID, UpdateKeyInput{Namespace: &nsEmpty}, "127.0.0.1")
	if err != nil || cleared.Namespace != "" || cleared.EffectiveNamespace != "key_"+view.ID {
		t.Fatalf("expected cleared namespace to revert to key_<id>, got view=%+v err=%v", cleared, err)
	}
	// Restore "ange-panel" for persistence verification
	_, _ = st.UpdateAPIKey(view.ID, UpdateKeyInput{Namespace: &nsPanel}, "127.0.0.1")

	// 3. EnsureWorkspace, GetWorkspaceBySlug, and RevokeWorkspaceSessions (including same-second revocation precision)
	wsA, _ := DeriveWorkspaceIdentity("ange-panel", "alice")
	wsB, _ := DeriveWorkspaceIdentity("open-box", "alice")
	if _, err := st.EnsureWorkspace(wsA, UIModeImmersive); err != nil {
		t.Fatalf("EnsureWorkspace wsA: %v", err)
	}
	if _, err := st.EnsureWorkspace(wsB, UIModeStandard); err != nil {
		t.Fatalf("EnsureWorkspace wsB: %v", err)
	}

	gotBySlug, ok := st.GetWorkspaceBySlug(wsA.Slug)
	if !ok || gotBySlug.WorkspaceKey != wsA.WorkspaceKey || gotBySlug.UIMode != UIModeImmersive {
		t.Fatalf("GetWorkspaceBySlug(%s) = %+v, ok=%v", wsA.Slug, gotBySlug, ok)
	}
	gotStandalone, ok := st.GetWorkspaceBySlug(StandaloneSlug)
	if !ok || gotStandalone.WorkspaceKey != StandaloneWorkspaceKey {
		t.Fatalf("GetWorkspaceBySlug(standalone) = %+v, ok=%v", gotStandalone, ok)
	}

	issuedBeforeSec := now.Unix()
	issuedBeforeNano := now.UnixNano()
	if st.IsWorkspaceSessionRevoked(wsA.WorkspaceKey, issuedBeforeSec, issuedBeforeNano) {
		t.Fatal("session should not be revoked before RevokeWorkspaceSessions")
	}

	// Revoke at the exact same clock tick: cookie issued right before revoke must be invalidated immediately!
	if _, err := st.RevokeWorkspaceSessions(wsA); err != nil {
		t.Fatalf("RevokeWorkspaceSessions: %v", err)
	}
	if !st.IsWorkspaceSessionRevoked(wsA.WorkspaceKey, issuedBeforeSec, issuedBeforeNano) {
		t.Fatal("session issued before RevokeWorkspaceSessions at same second must be revoked")
	}
	// Sibling namespace open-box/alice must NOT be affected!
	if st.IsWorkspaceSessionRevoked(wsB.WorkspaceKey, issuedBeforeSec, issuedBeforeNano) {
		t.Fatal("revoking ange-panel/alice must not revoke open-box/alice")
	}

	// Cookie issued 10ms after revoke must pass!
	afterTime := now.Add(10 * time.Millisecond)
	if st.IsWorkspaceSessionRevoked(wsA.WorkspaceKey, afterTime.Unix(), afterTime.UnixNano()) {
		t.Fatal("session issued after RevokeWorkspaceSessions must remain valid")
	}

	// 4. Update & validate MaxActiveBrowsers (1..16) and DefaultUIMode ("standard" | "immersive")
	badMax := st.GetSettings()
	badMax.MaxActiveBrowsers = 17
	if _, err := st.UpdateSettings(badMax, "127.0.0.1"); err == nil {
		t.Fatal("expected error for maxActiveBrowsers=17")
	}
	badMode := st.GetSettings()
	badMode.DefaultUIMode = "kiosk-unknown"
	if _, err := st.UpdateSettings(badMode, "127.0.0.1"); !errors.Is(err, ErrInvalidUIMode) {
		t.Fatalf("expected ErrInvalidUIMode, got %v", err)
	}

	validCfg := st.GetSettings()
	validCfg.MaxActiveBrowsers = 6
	validCfg.DefaultUIMode = UIModeStandard
	savedCfg, err := st.UpdateSettings(validCfg, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(max=6, standard): %v", err)
	}
	if savedCfg.MaxActiveBrowsers != 6 || savedCfg.DefaultUIMode != UIModeStandard {
		t.Fatalf("unexpected savedCfg: %+v", savedCfg)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	// 5. Reload Store from disk and verify namespace, workspace records, revocation timestamp, and pool settings persist!
	st2, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Open reload: %v", err)
	}
	defer st2.Close()

	if st2.MaxActiveBrowsers() != 6 || st2.DefaultUIMode() != UIModeStandard {
		t.Fatalf("reloaded pool settings lost: max=%d mode=%q", st2.MaxActiveBrowsers(), st2.DefaultUIMode())
	}
	vk2, err := st2.VerifyBearerKey(plain, "127.0.0.1", ScopeBrowserRead)
	if err != nil || vk2.EffectiveNamespace() != "ange-panel" {
		t.Fatalf("reloaded key namespace lost: vk=%+v err=%v", vk2, err)
	}
	if !st2.IsWorkspaceSessionRevoked(wsA.WorkspaceKey, issuedBeforeSec, issuedBeforeNano) {
		t.Fatal("reloaded store lost workspace RevokedBeforeNano state")
	}
}

func TestWorkspaceDisplayMetadataPersistenceRenameInvarianceAndResolution(t *testing.T) {
	// 1. SanitizeWorkspaceDisplayLabel strips control chars, trims spaces, and truncates to <= 64 runes safely.
	dirty := "  \x00\x1fAdmin\tUser\n\x7f  "
	if got := SanitizeWorkspaceDisplayLabel(dirty); got != "AdminUser" {
		t.Fatalf("SanitizeWorkspaceDisplayLabel(%q) = %q, want %q", dirty, got, "AdminUser")
	}
	if got := SanitizeWorkspaceDisplayLabel("   \n\t\x00  "); got != "" {
		t.Fatalf("whitespace/control-only label must sanitize to empty, got %q", got)
	}
	longCJK := strings.Repeat("安格", 40) // 80 runes
	gotTrunc := SanitizeWorkspaceDisplayLabel(longCJK)
	if len([]rune(gotTrunc)) != MaxDisplayLabelRunes {
		t.Fatalf("truncated rune length = %d, want %d", len([]rune(gotTrunc)), MaxDisplayLabelRunes)
	}

	// 2. EnsureWorkspaceWithMeta persists sourceName & userName without ever altering workspaceKey / slug / containerName.
	dir := t.TempDir()
	now := time.Unix(1760000000, 0)
	st, err := Open(Options{
		DataDir:       dir,
		FlushInterval: time.Hour,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := st.SetupAdminPassword("StrongAdmin#2026!", "127.0.0.1"); err != nil {
		t.Fatalf("SetupAdminPassword: %v", err)
	}

	keyPanel, _, err := st.CreateAPIKey(CreateKeyInput{
		Name:   "AnGe-Panel",
		Caller: "panel",
		Scopes: []string{ScopeBrowserRead, ScopeBrowserLaunch},
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey(AnGe-Panel): %v", err)
	}
	nsPanel := EffectiveKeyNamespace(keyPanel.ID, keyPanel.Namespace)

	ws1, err := DeriveWorkspaceIdentity(nsPanel, "user:1")
	if err != nil {
		t.Fatalf("DeriveWorkspaceIdentity: %v", err)
	}
	origSlug := ws1.Slug
	origContainer := ws1.ContainerName

	rec1, err := st.EnsureWorkspaceWithMeta(ws1, UIModeImmersive, "AnGe-Panel", "Admin")
	if err != nil {
		t.Fatalf("EnsureWorkspaceWithMeta: %v", err)
	}
	if rec1.SourceName != "AnGe-Panel" || rec1.UserName != "Admin" {
		t.Fatalf("unexpected persisted display meta: %+v", rec1)
	}

	// Subsequent EnsureWorkspace (empty meta) MUST preserve existing SourceName & UserName.
	recPreserved, err := st.EnsureWorkspace(ws1, UIModeImmersive)
	if err != nil {
		t.Fatalf("EnsureWorkspace: %v", err)
	}
	if recPreserved.SourceName != "AnGe-Panel" || recPreserved.UserName != "Admin" {
		t.Fatalf("EnsureWorkspace overwrote display metadata: %+v", recPreserved)
	}

	// Renaming userName ("Admin" -> "Super Admin") updates display label while keeping WorkspaceKey/Slug/ContainerName 100% identical.
	recRenamed, err := st.EnsureWorkspaceWithMeta(ws1, UIModeImmersive, "", "Super Admin")
	if err != nil {
		t.Fatalf("EnsureWorkspaceWithMeta(rename): %v", err)
	}
	if recRenamed.UserName != "Super Admin" || recRenamed.SourceName != "AnGe-Panel" {
		t.Fatalf("rename failed to update userName or preserve sourceName: %+v", recRenamed)
	}
	if recRenamed.Slug != origSlug || recRenamed.ContainerName != origContainer || recRenamed.WorkspaceKey != ws1.WorkspaceKey {
		t.Fatalf("renaming userName MUST NOT alter workspace isolation identifiers: got %+v", recRenamed)
	}

	// Shared custom namespace with 2 keys ("Key B" and "Key A") -> sorted sourceKeyNames ["Key A", "Key B"]
	for _, kName := range []string{"Key B", "Key A"} {
		if _, _, err := st.CreateAPIKey(CreateKeyInput{
			Name:      kName,
			Namespace: "team-shared",
			Scopes:    []string{ScopeBrowserRead},
		}, "127.0.0.1"); err != nil {
			t.Fatalf("CreateAPIKey(%s): %v", kName, err)
		}
	}

	dispSingle := st.ResolveWorkspaceDisplay(nsPanel, "user:1", recRenamed.SourceName, recRenamed.UserName)
	if dispSingle.SourceType != "key" || dispSingle.SourceLabel != "AnGe-Panel" || dispSingle.UserLabel != "Super Admin" {
		t.Fatalf("unexpected single-key display: %+v", dispSingle)
	}

	dispFallbackUser := st.ResolveWorkspaceDisplay(nsPanel, "user:99", "AnGe-Panel", "")
	if dispFallbackUser.UserLabel != "user:99" || dispFallbackUser.UserName != "" {
		t.Fatalf("empty userName must fall back to userId, got %+v", dispFallbackUser)
	}

	dispStandalone := st.ResolveWorkspaceDisplay(StandaloneNamespace, StandaloneUserID, "", "")
	if dispStandalone.SourceType != "standalone" || dispStandalone.SourceLabel != "" || dispStandalone.UserLabel != "admin" {
		t.Fatalf("unexpected standalone display: %+v", dispStandalone)
	}

	dispShared := st.ResolveWorkspaceDisplay("team-shared", "u_alice", "", "Alice")
	if dispShared.SourceType != "namespace" || dispShared.SourceLabel != "Key A" || len(dispShared.SourceKeyNames) != 2 || dispShared.SourceKeyNames[0] != "Key A" || dispShared.SourceKeyNames[1] != "Key B" || dispShared.UserLabel != "Alice" {
		t.Fatalf("unexpected shared-namespace display: %+v", dispShared)
	}

	dispEnv := st.ResolveWorkspaceDisplay("env_legacy", "ops", "Env Master", "")
	if dispEnv.SourceType != "env_key" || dispEnv.SourceLabel != "Env Master" || dispEnv.UserLabel != "ops" {
		t.Fatalf("unexpected env_key display: %+v", dispEnv)
	}

	// Delete AnGe-Panel key -> historical workspace still resolves "AnGe-Panel" via persisted SourceName snapshot!
	if err := st.DeleteAPIKey(keyPanel.ID, "127.0.0.1"); err != nil {
		t.Fatalf("DeleteAPIKey: %v", err)
	}
	dispDeleted := st.ResolveWorkspaceDisplay(nsPanel, "user:1", recRenamed.SourceName, recRenamed.UserName)
	if dispDeleted.SourceType != "deleted_key" || dispDeleted.SourceLabel != "AnGe-Panel" || dispDeleted.UserLabel != "Super Admin" {
		t.Fatalf("deleted key must preserve SourceName snapshot, got %+v", dispDeleted)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	// Reload from disk and confirm UserName & SourceName persisted cleanly.
	stReload, err := Open(Options{DataDir: dir, FlushInterval: time.Hour})
	if err != nil {
		t.Fatalf("Open reload: %v", err)
	}
	defer stReload.Close()

	reloadedWS, ok := stReload.GetWorkspace(ws1.WorkspaceKey)
	if !ok || reloadedWS.UserName != "Super Admin" || reloadedWS.SourceName != "AnGe-Panel" {
		t.Fatalf("reloaded workspace lost UserName/SourceName: ok=%v rec=%+v", ok, reloadedWS)
	}
}

func TestDeletedWorkspaceRevocationsSurviveRestartAndReuse(t *testing.T) {
	now := time.Unix(1800000000, 100)
	opts := Options{DataDir: t.TempDir(), Now: func() time.Time { return now }}
	id, _ := DeriveWorkspaceIdentity("panel", "alice")
	st, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.EnsureWorkspace(id, UIModeStandard); err != nil {
		t.Fatal(err)
	}
	before := now
	if _, err := st.DeleteWorkspace(id.WorkspaceKey, "", ""); err != nil {
		t.Fatal(err)
	}
	check := func(s *Store) {
		t.Helper()
		for _, ns := range []int64{0, before.UnixNano()} {
			if !s.IsWorkspaceSessionRevoked(id.WorkspaceKey, before.Unix(), ns) {
				t.Errorf("old session accepted (iatn=%d)", ns)
			}
		}
	}
	check(st)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	check(reopened)
	now = now.Add(time.Second)
	if _, err := reopened.EnsureWorkspace(id, UIModeImmersive); err != nil {
		t.Fatal(err)
	}
	check(reopened)
	if reopened.IsWorkspaceSessionRevoked(id.WorkspaceKey, now.Unix(), now.UnixNano()) {
		t.Fatal("fresh session rejected")
	}
}

func TestFailedWorkspaceWritesRollback(t *testing.T) {
	st, err := Open(Options{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	id, _ := DeriveWorkspaceIdentity("panel", "alice")
	rec, err := st.EnsureWorkspace(id, UIModeStandard)
	if err != nil {
		t.Fatal(err)
	}
	originalDir := st.opts.DataDir
	st.opts.DataDir = filepath.Join(originalDir, "missing")
	defer func() { st.opts.DataDir = originalDir }()
	if _, err := st.EnsureWorkspace(id, UIModeImmersive); err == nil {
		t.Error("workspace update hid write failure")
	}
	if _, err := st.RevokeWorkspaceSessions(id); err == nil {
		t.Error("revoke hid write failure")
	}
	if _, err := st.DeleteWorkspace(id.WorkspaceKey, "", ""); err == nil {
		t.Error("delete hid write failure")
	}
	if got, ok := st.GetWorkspace(id.WorkspaceKey); !ok || got != rec {
		t.Errorf("workspace lost after failed save: %+v", got)
	}
	if len(st.ListAudit("all", 10)) > 0 {
		t.Error("failed deletion logged as successful")
	}
}

func TestRejectUnusableNamespace(t *testing.T) {
	if _, err := ValidateNamespace("a..b"); !errors.Is(err, ErrInvalidNamespace) {
		t.Error("accepted namespace rejected by runtime")
	}
}
