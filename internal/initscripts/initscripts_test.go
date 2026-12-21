package initscripts

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestEmbeddedInitScriptsParityAndIdempotentSync(t *testing.T) {
	hash := CombinedHash()
	if !regexp.MustCompile(`^[a-f0-9]{12}$`).MatchString(hash) {
		t.Fatalf("CombinedHash() = %q, want 12-char lowercase hex", hash)
	}

	// 1. Guard: embedded scripts MUST be 100% byte-identical to deploy/init/*.sh
	deployInitDir := filepath.Join("..", "..", "deploy", "init")
	for _, name := range ScriptNames() {
		emb, err := ReadEmbedded(name)
		if err != nil {
			t.Fatalf("ReadEmbedded(%s): %v", name, err)
		}
		if len(emb) == 0 {
			t.Fatalf("embedded %s is empty", name)
		}
		diskPath := filepath.Join(deployInitDir, name)
		disk, err := os.ReadFile(diskPath)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", diskPath, err)
		}
		if !bytes.Equal(emb, disk) {
			t.Fatalf("embedded %s drifted from deploy/init/%s (%d vs %d bytes); keep both copies identical", name, name, len(emb), len(disk))
		}
	}

	// 2. First SyncToDir writes files with 0755 permissions and changed=true
	targetDir := filepath.Join(t.TempDir(), "init")
	gotHash1, changed1, err := SyncToDir(targetDir)
	if err != nil {
		t.Fatalf("SyncToDir #1: %v", err)
	}
	if !changed1 || gotHash1 != hash {
		t.Fatalf("SyncToDir #1 = (hash=%q, changed=%v), want (%q, true)", gotHash1, changed1, hash)
	}
	for _, name := range ScriptNames() {
		p := filepath.Join(targetDir, name)
		fi, stErr := os.Stat(p)
		if stErr != nil {
			t.Fatalf("Stat(%s): %v", p, stErr)
		}
		if fi.Mode().Perm() != 0o755 {
			t.Fatalf("%s mode = %04o, want 0755", name, fi.Mode().Perm())
		}
	}

	// 3. Second SyncToDir is an idempotent no-op (changed=false)
	gotHash2, changed2, err := SyncToDir(targetDir)
	if err != nil {
		t.Fatalf("SyncToDir #2: %v", err)
	}
	if changed2 || gotHash2 != hash {
		t.Fatalf("SyncToDir #2 = (hash=%q, changed=%v), want (%q, false)", gotHash2, changed2, hash)
	}

	// 4. Stale / modified file in targetDir is atomically overwritten and restored to 0755
	staleTarget := filepath.Join(targetDir, ChromeKeepaliveName)
	if err := os.WriteFile(staleTarget, []byte("#!/bin/sh\necho stale\n"), 0o644); err != nil {
		t.Fatalf("tamper %s: %v", staleTarget, err)
	}
	gotHash3, changed3, err := SyncToDir(targetDir)
	if err != nil {
		t.Fatalf("SyncToDir #3: %v", err)
	}
	if !changed3 || gotHash3 != hash {
		t.Fatalf("SyncToDir #3 = (hash=%q, changed=%v), want (%q, true)", gotHash3, changed3, hash)
	}
	restored, _ := os.ReadFile(staleTarget)
	wantKeepalive, _ := ReadEmbedded(ChromeKeepaliveName)
	if !bytes.Equal(restored, wantKeepalive) {
		t.Fatal("SyncToDir failed to overwrite stale 20-chrome-keepalive.sh")
	}
	fiRestored, _ := os.Stat(staleTarget)
	if fiRestored.Mode().Perm() != 0o755 {
		t.Fatalf("restored %s mode = %04o, want 0755", ChromeKeepaliveName, fiRestored.Mode().Perm())
	}
}
