package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func openPersistenceStore(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(Options{
		DataDir: dir, EnvAPISecret: strings.Repeat("x", 32), FlushInterval: time.Hour,
		Now: func() time.Time { return time.Unix(1_800_000_000, 0) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestRequiredRevealAuditFailure(t *testing.T) {
	dir := t.TempDir()
	s := openPersistenceStore(t, dir)
	key, _, err := s.CreateAPIKey(CreateKeyInput{Name: "test"}, "")
	if err != nil {
		t.Fatal(err)
	}
	// An absent directory forces save failure even when tests run as root.
	s.opts.DataDir = filepath.Join(dir, "missing")
	defer func() { s.opts.DataDir = dir }()
	for _, id := range []string{EnvMasterKeyID, key.ID} {
		plain, err := s.RevealAPIKey(id, "view", "")
		if plain != "" || !errors.Is(err, ErrAuditSaveFailed) {
			t.Errorf("reveal %s returned plaintext=%v, err=%v", id, plain != "", err)
		}
	}
	if len(s.ListAudit(AuditCategoryReveal, 10)) != 0 {
		t.Error("failed reveal recorded as success")
	}
}

func TestFailedWritePreservesFullAuditRing(t *testing.T) {
	dir := t.TempDir()
	s := openPersistenceStore(t, dir)
	key, _, err := s.CreateAPIKey(CreateKeyInput{Name: "test"}, "")
	if err != nil {
		t.Fatal(err)
	}
	for range MaxAuditEntries {
		s.RecordAudit("before", "", "", "", "", false)
	}
	before := s.ListAudit("", 0)
	s.opts.DataDir = filepath.Join(dir, "missing")
	defer func() { s.opts.DataDir = dir }()
	mutations := map[string]func() error{
		"create key": func() error { _, _, err := s.CreateAPIKey(CreateKeyInput{Name: "new"}, ""); return err },
		"update key": func() error {
			_, err := s.UpdateAPIKey(key.ID, UpdateKeyInput{Enabled: boolPtr(false)}, "")
			return err
		},
		"delete key":       func() error { return s.DeleteAPIKey(key.ID, "") },
		"ignore env":       func() error { return s.SetIgnoreEnvAPISecret(true, "") },
		"runtime settings": func() error { _, err := s.UpdateSettings(s.GetSettings().WithSingleTabMode(true), ""); return err },
		"updates": func() error {
			_, err := s.UpdateUpdateSettings(UpdateSettings{ChromeAutoUpdate: false}, "")
			return err
		},
		"policy": func() error {
			_, _, err := s.UpdateAppPolicy("app", AppPolicy{AllowPrivateURLs: boolPtr(true)}, "", "")
			return err
		},
		"font revision": func() error { _, err := s.BumpFontRevision("", nil, "font_deleted", "", ""); return err },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			prior, seq := s.ListAudit("", 0), s.auditSeq
			if err := mutate(); err == nil {
				t.Fatal("mutation hid write failure")
			}
			if !reflect.DeepEqual(prior, s.ListAudit("", 0)) || seq != s.auditSeq {
				t.Error("failed mutation changed audit ring or sequence")
			}
		})
	}
	s.opts.DataDir = dir
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := openPersistenceStore(t, dir).ListAudit("", 0); !reflect.DeepEqual(before, got) {
		t.Fatal("later flush persisted a failed operation")
	}
}

func TestImmediateAuditFailureRetriedOnFlush(t *testing.T) {
	dir := t.TempDir()
	s := openPersistenceStore(t, dir)
	s.opts.DataDir = filepath.Join(dir, "missing")
	s.RecordAudit("login", AuditCategoryAuth, "", "", "", true)
	s.opts.DataDir = dir
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := openPersistenceStore(t, dir).ListAudit("", 0); len(got) != 1 || got[0].Action != "login" {
		t.Errorf("retry lost audit: %+v", got)
	}
}

func TestAuditIDsRemainUniqueAfterRestart(t *testing.T) {
	dir := t.TempDir()
	s := openPersistenceStore(t, dir)
	s.RecordAudit("one", "", "", "", "", true)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openPersistenceStore(t, dir)
	s.RecordAudit("two", "", "", "", "", true)
	got := s.ListAudit("", 2)
	if len(got) != 2 || got[0].ID == got[1].ID {
		t.Fatalf("duplicate audit IDs: %+v", got)
	}
}

func TestRejectUnsupportedStateWithoutRewriting(t *testing.T) {
	for _, raw := range []string{"null", `{"schemaVersion":2,"settings":{"futureSetting":123}}`} {
		dir := t.TempDir()
		path := filepath.Join(dir, stateFileName)
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if s, err := Open(Options{DataDir: dir}); err == nil {
			_ = s.Close()
			t.Errorf("unexpectedly accepted %s", raw)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != raw {
			t.Errorf("state changed: %v", err)
		}
	}
}

func TestConcurrentSealKeyFirstBoot(t *testing.T) {
	dir := t.TempDir()
	const n = 16
	start := make(chan struct{})
	results := make(chan *Sealer, n)
	for range n {
		go func() {
			<-start
			sealer, err := LoadOrCreateSealer(dir)
			if err != nil {
				t.Errorf("concurrent startup: %v", err)
			}
			results <- sealer
		}()
	}
	close(start)
	var first *Sealer
	for range n {
		s := <-results
		if s == nil {
			continue
		}
		if first != nil && first.masterKey != s.masterKey {
			t.Error("concurrent startups received different keys")
		}
		first = s
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || files[0].Name() != sealFileName {
		t.Errorf("unexpected files after startup: %v %v", files, err)
	}
}

func TestPolicyFileCorrectsPermissionsWithoutContentChange(t *testing.T) {
	dir := t.TempDir()
	policy := BuildChromeManagedPolicy(DefaultChromeSyncSettings())
	path := filepath.Join(dir, ChromeManagedPolicyFileName)
	if err := WriteChromeManagedPolicyMapAtomic(dir, "", policy); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteChromeManagedPolicyMapAtomic(dir, "", policy); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("unreadable managed policy retained permissions %o", info.Mode().Perm())
	}
}

func TestPartialUpdateDoesNotResetSiblingScheduleFields(t *testing.T) {
	s := openPersistenceStore(t, t.TempDir())
	expected, err := s.UpdateUpdateSettings(UpdateSettings{ChromeAutoUpdate: true, ChromeScheduleFreq: UpdateFreqDaily, ChromeScheduleHour: 18, ChromePruneOldImages: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	expected.ChromeAutoUpdate = false
	var in RuntimeSettings
	if err := json.Unmarshal([]byte(`{"keepAliveMaxMin":180,"probeMaxConcurrency":2,"updates":{"chromeAutoUpdate":false}}`), &in); err != nil {
		t.Fatal(err)
	}
	got, err := s.UpdateSettings(in, "")
	if err != nil || got.Updates != expected {
		t.Errorf("unexpected partial update: %+v err=%v", got.Updates, err)
	}
}

func TestConcurrentProxyAdditionsAreAtomic(t *testing.T) {
	s := openPersistenceStore(t, t.TempDir())
	const n = 8
	start := make(chan struct{})
	done := make(chan error, n)
	for i := range n {
		go func() {
			<-start
			_, err := s.AddAllowedProbeProxy(fmt.Sprintf("127.0.0.%d", i+1), "")
			done <- err
		}()
	}
	close(start)
	for range n {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if got := s.GetSettings().AllowedProbeProxies; len(got) != n {
		t.Errorf("lost concurrent updates: %v", got)
	}
}

func TestConcurrentInitialStateUsesExistingWinner(t *testing.T) {
	dir := t.TempDir()
	// Simulate another process finishing setup after this process saw a missing
	// state.json, but before it could publish its own initial state.
	var key APIKeyView
	var err error
	now := func() time.Time {
		if key.ID == "" {
			winner := openPersistenceStore(t, dir)
			key, _, err = winner.CreateAPIKey(CreateKeyInput{Name: "other instance"}, "")
			if err != nil {
				t.Fatal(err)
			}
		}
		return time.Unix(1800000000, 0)
	}
	s, err := Open(Options{DataDir: dir, Now: now, FlushInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, current := range []*Store{s, openPersistenceStore(t, dir)} {
		if got, ok := current.GetAPIKeyByID(key.ID); !ok || got.SealState != "ok" {
			t.Errorf("startup lost key created by winning process or used a different seal")
		}
	}
}

func TestStartupWithoutHardLinks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "initial")
	noLink := func(string, string) error { return errors.ErrUnsupported }
	if err := publishInitialFile("", path, []byte("first"), noLink); err != nil {
		t.Fatal(err)
	}
	if err := publishInitialFile("", path, []byte("second"), noLink); !errors.Is(err, os.ErrExist) {
		t.Errorf("overwrite allowed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "first" {
		t.Fatalf("existing file overwritten: %q err=%v", data, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("unexpected file permissions: %v err=%v", info, err)
	}
	// Complete a partial write between the reader's first and second attempts.
	data, err = readStartupFile(path, func(data []byte) bool {
		if string(data) == "first" {
			if err := os.WriteFile(path, []byte("complete"), 0o600); err != nil {
				t.Fatal(err)
			}
			return false
		}
		return true
	})
	if err != nil || string(data) != "complete" {
		t.Fatalf("short read not retried: %q err=%v", data, err)
	}
}
