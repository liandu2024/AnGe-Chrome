package fonts

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf16"
)

func buildMockValidSFNTFont(magic, family string, padBytes int) []byte {
	u16 := utf16.Encode([]rune(family))
	rawStr := make([]byte, len(u16)*2)
	for i, v := range u16 {
		binary.BigEndian.PutUint16(rawStr[i*2:], v)
	}

	nameHeaderLen := 6 + 12
	nameTable := make([]byte, nameHeaderLen+len(rawStr))
	binary.BigEndian.PutUint16(nameTable[0:2], 0)
	binary.BigEndian.PutUint16(nameTable[2:4], 1)
	binary.BigEndian.PutUint16(nameTable[4:6], uint16(nameHeaderLen))
	binary.BigEndian.PutUint16(nameTable[6:8], 3)       // Windows platform
	binary.BigEndian.PutUint16(nameTable[8:10], 1)      // Unicode BMP
	binary.BigEndian.PutUint16(nameTable[10:12], 0x409) // en-US
	binary.BigEndian.PutUint16(nameTable[12:14], 1)     // Family name
	binary.BigEndian.PutUint16(nameTable[14:16], uint16(len(rawStr)))
	binary.BigEndian.PutUint16(nameTable[16:18], 0)
	copy(nameTable[nameHeaderLen:], rawStr)

	headBytes := make([]byte, 16+padBytes)
	for i := range headBytes {
		headBytes[i] = byte((i*31 + len(family)) & 0xff)
	}

	offHead := uint32(12 + 2*16)
	offName := offHead + uint32(len(headBytes))
	out := make([]byte, int(offName)+len(nameTable))
	copy(out[0:4], []byte(magic))
	binary.BigEndian.PutUint16(out[4:6], 2)
	copy(out[12:16], []byte("head"))
	binary.BigEndian.PutUint32(out[20:24], offHead)
	binary.BigEndian.PutUint32(out[24:28], uint32(len(headBytes)))
	copy(out[28:32], []byte("name"))
	binary.BigEndian.PutUint32(out[36:40], offName)
	binary.BigEndian.PutUint32(out[40:44], uint32(len(nameTable)))
	copy(out[offHead:offName], headBytes)
	copy(out[offName:], nameTable)
	return out
}

func TestSyncBundledBuiltinFontsMissingOrEmptyDirSilentNoOp(t *testing.T) {
	fontsDir := filepath.Join(t.TempDir(), "fonts")
	if err := os.MkdirAll(filepath.Join(fontsDir, BuiltinSubdir), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	// Pre-existing file in builtin/ must NOT be pruned when bundledDir does not exist or has zero valid font files
	existingBuiltin := filepath.Join(fontsDir, BuiltinSubdir, "HarmonyOS_Sans_SC_Regular.ttf")
	if err := os.WriteFile(existingBuiltin, buildMockValidSFNTFont("\x00\x01\x00\x00", "HarmonyOS Sans SC", 64), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// 1. Blank arguments
	if res, err := SyncBundledBuiltinFonts("", fontsDir); err != nil || res != (SyncResult{}) {
		t.Fatalf("empty bundledDir = (%+v, %v), want zero and nil", res, err)
	}
	if res, err := SyncBundledBuiltinFonts("/nonexistent-bundled-fonts-dir", ""); err != nil || res != (SyncResult{}) {
		t.Fatalf("empty fontsDir = (%+v, %v), want zero and nil", res, err)
	}

	// 2. Non-existent bundledDir
	missingBundled := filepath.Join(t.TempDir(), "does-not-exist")
	if res, err := SyncBundledBuiltinFonts(missingBundled, fontsDir); err != nil || res != (SyncResult{}) {
		t.Fatalf("missing bundledDir = (%+v, %v), want zero and nil", res, err)
	}

	// 3. Existing bundledDir with only non-font / dotfile entries
	emptyBundled := t.TempDir()
	_ = os.WriteFile(filepath.Join(emptyBundled, ".keep"), []byte("ok"), 0o644)
	_ = os.WriteFile(filepath.Join(emptyBundled, "README.txt"), []byte("note"), 0o644)
	if res, err := SyncBundledBuiltinFonts(emptyBundled, fontsDir); err != nil || res != (SyncResult{}) {
		t.Fatalf("empty valid fonts bundledDir = (%+v, %v), want zero and nil", res, err)
	}

	if _, err := os.Stat(existingBuiltin); err != nil {
		t.Fatalf("existing builtin font must remain untouched when bundledDir is absent/empty: %v", err)
	}
}

func TestSyncBundledBuiltinFontsColdStartIdempotentRepairAndPruneWithoutTouchingCustom(t *testing.T) {
	bundledDir := filepath.Join(t.TempDir(), "builtin-fonts")
	if err := os.MkdirAll(bundledDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(bundledDir): %v", err)
	}

	// Use > 32 KiB payloads on at least one font to exercise multi-chunk 32 KiB streaming copy & SHA-256
	bundledFixtures := map[string][]byte{
		"HarmonyOS_Sans_SC_Regular.ttf": buildMockValidSFNTFont("\x00\x01\x00\x00", "HarmonyOS Sans SC", 40*1024),
		"MiSans-Regular.ttf":            buildMockValidSFNTFont("\x00\x01\x00\x00", "MiSans", 12*1024),
		"NotoSerifSC-Regular.otf":       buildMockValidSFNTFont("OTTO", "Noto Serif CJK SC", 8*1024),
		"InterVariable.ttf":             buildMockValidSFNTFont("\x00\x01\x00\x00", "Inter", 6*1024),
		"JetBrainsMono-Regular.ttf":     buildMockValidSFNTFont("\x00\x01\x00\x00", "JetBrains Mono", 6*1024),
	}
	for name, blob := range bundledFixtures {
		if err := os.WriteFile(filepath.Join(bundledDir, name), blob, 0o644); err != nil {
			t.Fatalf("seed bundled %s: %v", name, err)
		}
	}
	// Non-font file in bundledDir should be ignored
	if err := os.WriteFile(filepath.Join(bundledDir, ".DS_Store"), []byte("junk"), 0o644); err != nil {
		t.Fatalf("seed .DS_Store: %v", err)
	}

	fontsDir := filepath.Join(t.TempDir(), "data-fonts")

	// 1. Cold start into empty destination directory
	res1, err := SyncBundledBuiltinFonts(bundledDir, fontsDir)
	if err != nil {
		t.Fatalf("cold-start SyncBundledBuiltinFonts: %v", err)
	}
	if res1 != (SyncResult{Copied: 5, Skipped: 0, Pruned: 0}) {
		t.Fatalf("cold-start result = %+v, want {Copied:5 Skipped:0 Pruned:0}", res1)
	}

	destBuiltin := filepath.Join(fontsDir, BuiltinSubdir)
	for name, wantBlob := range bundledFixtures {
		p := filepath.Join(destBuiltin, name)
		fi, stErr := os.Stat(p)
		if stErr != nil {
			t.Fatalf("Stat(%s): %v", name, stErr)
		}
		if fi.Mode().Perm() != 0o644 {
			t.Fatalf("%s perm = %04o, want 0644", name, fi.Mode().Perm())
		}
		gotBlob, rdErr := os.ReadFile(p)
		if rdErr != nil || !bytes.Equal(gotBlob, wantBlob) {
			t.Fatalf("%s content mismatch (err=%v, len=%d vs %d)", name, rdErr, len(gotBlob), len(wantBlob))
		}
	}
	if _, stErr := os.Stat(filepath.Join(destBuiltin, ".DS_Store")); !os.IsNotExist(stErr) {
		t.Fatalf("expected non-font .DS_Store to be ignored, stat err=%v", stErr)
	}

	// Verify ScanInventory sees all 6 built-in font groups ready (5 bundled + 1 preinstalled base)
	inv := ScanInventory(fontsDir)
	if inv.BuiltinReadyCount != 6 || inv.BuiltinTotalCount != 6 {
		t.Fatalf("ScanInventory BuiltinReadyCount = %d/%d, want 6/6", inv.BuiltinReadyCount, inv.BuiltinTotalCount)
	}

	// 2. Second run is 100% idempotent (Copied==0, Skipped==5, Pruned==0)
	res2, err := SyncBundledBuiltinFonts(bundledDir, fontsDir)
	if err != nil {
		t.Fatalf("idempotent SyncBundledBuiltinFonts: %v", err)
	}
	if res2 != (SyncResult{Copied: 0, Skipped: 5, Pruned: 0}) {
		t.Fatalf("idempotent result = %+v, want {Copied:0 Skipped:5 Pruned:0}", res2)
	}

	// Even if destBuiltin is read-only (0555), already-synced files require zero writes and succeed cleanly
	if os.Geteuid() != 0 {
		if chErr := os.Chmod(destBuiltin, 0o555); chErr == nil {
			roRes, roErr := SyncBundledBuiltinFonts(bundledDir, fontsDir)
			_ = os.Chmod(destBuiltin, 0o755)
			if roErr != nil || roRes != (SyncResult{Copied: 0, Skipped: 5, Pruned: 0}) {
				t.Fatalf("read-only already-synced dir returned (%+v, %v), want ({Copied:0 Skipped:5 Pruned:0}, nil)", roRes, roErr)
			}
		}
	}

	// 3. Corrupt 1 file with same size (flip byte) + 1 file with truncated size, add 2 retired files in builtin/,
	// and place user-uploaded fonts in custom/ (which MUST remain 100% untouched).
	sameSizeCorruptPath := filepath.Join(destBuiltin, "MiSans-Regular.ttf")
	corruptSameSize := append([]byte(nil), bundledFixtures["MiSans-Regular.ttf"]...)
	corruptSameSize[len(corruptSameSize)-1] ^= 0xff
	if err := os.WriteFile(sameSizeCorruptPath, corruptSameSize, 0o600); err != nil {
		t.Fatalf("corrupt MiSans-Regular.ttf: %v", err)
	}
	truncCorruptPath := filepath.Join(destBuiltin, "InterVariable.ttf")
	if err := os.WriteFile(truncCorruptPath, []byte("truncated"), 0o644); err != nil {
		t.Fatalf("truncate InterVariable.ttf: %v", err)
	}

	retiredNames := []string{"HarmonyOS_Sans_SC_Medium.ttf", "MiSans-Medium.ttf"}
	for _, stale := range retiredNames {
		if err := os.WriteFile(filepath.Join(destBuiltin, stale), []byte("retired-weight"), 0o644); err != nil {
			t.Fatalf("seed retired %s: %v", stale, err)
		}
	}

	customDir := filepath.Join(fontsDir, CustomSubdir)
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(customDir): %v", err)
	}
	customFontPath := filepath.Join(customDir, "PingFang.ttc")
	customPayload := buildMockValidSFNTFont("OTTO", "PingFang SC", 512)
	if err := os.WriteFile(customFontPath, customPayload, 0o644); err != nil {
		t.Fatalf("seed custom PingFang.ttc: %v", err)
	}

	res3, err := SyncBundledBuiltinFonts(bundledDir, fontsDir)
	if err != nil {
		t.Fatalf("repair+prune SyncBundledBuiltinFonts: %v", err)
	}
	if res3 != (SyncResult{Copied: 2, Skipped: 3, Pruned: 2}) {
		t.Fatalf("repair+prune result = %+v, want {Copied:2 Skipped:3 Pruned:2}", res3)
	}

	// Verify repaired files match exact bytes & 0644 permissions
	for _, repaired := range []string{"MiSans-Regular.ttf", "InterVariable.ttf"} {
		p := filepath.Join(destBuiltin, repaired)
		fi, stErr := os.Stat(p)
		if stErr != nil || fi.Mode().Perm() != 0o644 {
			t.Fatalf("repaired %s stat/perm = (%v, %v), want 0644", repaired, fi, stErr)
		}
		got, _ := os.ReadFile(p)
		if !bytes.Equal(got, bundledFixtures[repaired]) {
			t.Fatalf("repaired %s content mismatch", repaired)
		}
	}
	// Verify retired builtin files were pruned
	for _, stale := range retiredNames {
		if _, stErr := os.Stat(filepath.Join(destBuiltin, stale)); !os.IsNotExist(stErr) {
			t.Fatalf("expected retired %s to be pruned, stat err=%v", stale, stErr)
		}
	}
	// Verify custom/ user font was strictly untouched
	gotCustom, err := os.ReadFile(customFontPath)
	if err != nil || !bytes.Equal(gotCustom, customPayload) {
		t.Fatalf("custom/PingFang.ttc was modified or deleted! err=%v", err)
	}
}

func TestSyncBundledBuiltinFontsRejectsAliasOfCustom(t *testing.T) {
	src, dir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "new.otf"), buildMockValidSFNTFont("OTTO", "Bundle", 16), 0o644); err != nil {
		t.Fatal(err)
	}
	custom := filepath.Join(dir, CustomSubdir)
	if err := os.Mkdir(custom, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(custom, filepath.Join(dir, BuiltinSubdir)); err != nil {
		t.Fatal(err)
	}
	userFont := buildMockValidSFNTFont("OTTO", "User", 16)
	path := filepath.Join(custom, "user.otf")
	if err := os.WriteFile(path, userFont, 0o644); err != nil {
		t.Fatal(err)
	}
	if result, err := SyncBundledBuiltinFonts(src, dir); err == nil || result != (SyncResult{}) {
		t.Errorf("sync through alias returned %+v, %v", result, err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, userFont) {
		t.Errorf("custom font changed: %v", err)
	}
}
