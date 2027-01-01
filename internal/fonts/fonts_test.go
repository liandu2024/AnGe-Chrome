package fonts

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

type syntheticNameRec struct {
	platformID uint16
	encodingID uint16
	languageID uint16
	nameID     uint16
	value      string
}

func encodeUTF16BE(s string) []byte {
	u16 := utf16.Encode([]rune(s))
	out := make([]byte, len(u16)*2)
	for i, v := range u16 {
		binary.BigEndian.PutUint16(out[i*2:], v)
	}
	return out
}

func buildNameTableBytes(records []syntheticNameRec) []byte {
	var strPool bytes.Buffer
	recBytes := make([]byte, len(records)*12)

	for i, r := range records {
		var encoded []byte
		if r.platformID == 1 {
			encoded = []byte(r.value)
		} else {
			encoded = encodeUTF16BE(r.value)
		}
		off := strPool.Len()
		strPool.Write(encoded)

		slot := recBytes[i*12 : (i+1)*12]
		binary.BigEndian.PutUint16(slot[0:2], r.platformID)
		binary.BigEndian.PutUint16(slot[2:4], r.encodingID)
		binary.BigEndian.PutUint16(slot[4:6], r.languageID)
		binary.BigEndian.PutUint16(slot[6:8], r.nameID)
		binary.BigEndian.PutUint16(slot[8:10], uint16(len(encoded)))
		binary.BigEndian.PutUint16(slot[10:12], uint16(off))
	}

	hdr := make([]byte, 6)
	binary.BigEndian.PutUint16(hdr[0:2], 0)
	binary.BigEndian.PutUint16(hdr[2:4], uint16(len(records)))
	binary.BigEndian.PutUint16(hdr[4:6], uint16(6+len(recBytes)))

	var out bytes.Buffer
	out.Write(hdr)
	out.Write(recBytes)
	out.Write(strPool.Bytes())
	return out.Bytes()
}

// buildMinimalSFNT synthesizes a valid single-font SFNT (.ttf or .otf) binary in pure memory.
func buildMinimalSFNT(magic uint32, records []syntheticNameRec) []byte {
	nameTable := buildNameTableBytes(records)
	const tableOffset = 12 + 16

	var buf bytes.Buffer
	var hdr [12]byte
	binary.BigEndian.PutUint32(hdr[0:4], magic)
	binary.BigEndian.PutUint16(hdr[4:6], 1) // numTables = 1
	binary.BigEndian.PutUint16(hdr[6:8], 16)
	binary.BigEndian.PutUint16(hdr[8:10], 0)
	binary.BigEndian.PutUint16(hdr[10:12], 0)
	buf.Write(hdr[:])

	var dir [16]byte
	copy(dir[0:4], "name")
	binary.BigEndian.PutUint32(dir[4:8], 0)
	binary.BigEndian.PutUint32(dir[8:12], tableOffset)
	binary.BigEndian.PutUint32(dir[12:16], uint32(len(nameTable)))
	buf.Write(dir[:])

	buf.Write(nameTable)
	return buf.Bytes()
}

// buildMinimalTTC synthesizes a valid multi-font TrueType Collection (.ttc/.otc) binary in pure memory.
func buildMinimalTTC(subfontRecords [][]syntheticNameRec) []byte {
	n := len(subfontRecords)
	ttcHeaderSize := 12 + n*4

	type subChunk struct {
		sfntHdr [12]byte
		dirRec  [16]byte
		nameTbl []byte
	}
	chunks := make([]subChunk, n)
	offsets := make([]uint32, n)
	cursor := uint32(ttcHeaderSize)

	for i, recs := range subfontRecords {
		offsets[i] = cursor
		nt := buildNameTableBytes(recs)
		var sh [12]byte
		binary.BigEndian.PutUint32(sh[0:4], sfntMagicTrueType)
		binary.BigEndian.PutUint16(sh[4:6], 1)
		var dr [16]byte
		copy(dr[0:4], "name")
		nameAbsOffset := cursor + 12 + 16
		binary.BigEndian.PutUint32(dr[8:12], nameAbsOffset)
		binary.BigEndian.PutUint32(dr[12:16], uint32(len(nt)))

		chunks[i] = subChunk{sfntHdr: sh, dirRec: dr, nameTbl: nt}
		cursor += uint32(12 + 16 + len(nt))
	}

	var out bytes.Buffer
	var ttcHdr [12]byte
	copy(ttcHdr[0:4], "ttcf")
	binary.BigEndian.PutUint16(ttcHdr[4:6], 2)
	binary.BigEndian.PutUint16(ttcHdr[6:8], 0)
	binary.BigEndian.PutUint32(ttcHdr[8:12], uint32(n))
	out.Write(ttcHdr[:])

	for _, off := range offsets {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], off)
		out.Write(b[:])
	}
	for _, ch := range chunks {
		out.Write(ch.sfntHdr[:])
		out.Write(ch.dirRec[:])
		out.Write(ch.nameTbl)
	}
	return out.Bytes()
}

func TestParseFontFamiliesTTFOTFAndTTC(t *testing.T) {
	// 1. TrueType (0x00010000) with nameID 16 preferred over weight-suffixed nameID 1
	ttf := buildMinimalSFNT(sfntMagicTrueType, []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 1, value: "HarmonyOS Sans SC Medium"},
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: "HarmonyOS Sans SC"},
	})
	gotTTF, err := ParseFontFamilies(bytes.NewReader(ttf))
	if err != nil {
		t.Fatalf("ParseFontFamilies(TTF): %v", err)
	}
	if !reflect.DeepEqual(gotTTF, []string{"HarmonyOS Sans SC"}) {
		t.Fatalf("ParseFontFamilies(TTF) = %v, want [HarmonyOS Sans SC]", gotTTF)
	}

	// 2. OpenType CFF ("OTTO") with MacRoman (Platform 1) + UTF-16BE (Platform 3) and distinct nameID 16 vs nameID 1
	otf := buildMinimalSFNT(sfntMagicOTTO, []syntheticNameRec{
		{platformID: 1, encodingID: 0, languageID: 0, nameID: 1, value: ".PingFang SC"},
		{platformID: 3, encodingID: 1, languageID: 0x0804, nameID: 16, value: "苹方-简"},
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: "PingFang SC"},
	})
	gotOTF, err := ParseFontFamilies(bytes.NewReader(otf))
	if err != nil {
		t.Fatalf("ParseFontFamilies(OTF): %v", err)
	}
	wantOTF := []string{"PingFang SC", "苹方-简", ".PingFang SC"}
	if !reflect.DeepEqual(gotOTF, wantOTF) {
		t.Fatalf("ParseFontFamilies(OTF) = %v, want %v", gotOTF, wantOTF)
	}

	// 3. Multi-subfont TTC ("ttcf") with SimSun + NSimSun
	ttc := buildMinimalTTC([][]syntheticNameRec{
		{
			{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 1, value: "SimSun"},
		},
		{
			{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 1, value: "NSimSun"},
		},
	})
	gotTTC, err := ParseFontFamilies(bytes.NewReader(ttc))
	if err != nil {
		t.Fatalf("ParseFontFamilies(TTC): %v", err)
	}
	if !reflect.DeepEqual(gotTTC, []string{"SimSun", "NSimSun"}) {
		t.Fatalf("ParseFontFamilies(TTC) = %v, want [SimSun NSimSun]", gotTTC)
	}
}

func TestParseFontFamiliesRejectsMalformedInputs(t *testing.T) {
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"short", []byte("TTF")},
		{"bad_magic_html", []byte("<html>not a font</html>")},
		{"ttc_zero_subfonts", []byte{'t', 't', 'c', 'f', 0, 2, 0, 0, 0, 0, 0, 0}},
		{"sfnt_no_name_table", func() []byte {
			var b bytes.Buffer
			var h [12]byte
			binary.BigEndian.PutUint32(h[0:4], sfntMagicTrueType)
			binary.BigEndian.PutUint16(h[4:6], 1)
			b.Write(h[:])
			var rec [16]byte
			copy(rec[0:4], "head")
			binary.BigEndian.PutUint32(rec[8:12], 28)
			binary.BigEndian.PutUint32(rec[12:16], 4)
			b.Write(rec[:])
			b.Write([]byte{0, 0, 0, 0})
			return b.Bytes()
		}()},
	}

	for _, tc := range cases {
		if _, err := ParseFontFamilies(bytes.NewReader(tc.data)); err == nil {
			t.Fatalf("case %q: expected error, got nil", tc.name)
		}
	}
}

func TestSanitizeFontFilenameSecurityBoundaries(t *testing.T) {
	valid := []string{
		"PingFang.ttc",
		"Hiragino Sans GB.ttc",
		"HarmonyOS_Sans_SC_Regular.TTF",
		"NotoSerifSC-Regular.otf",
		"SourceHanSans.otc",
	}
	for _, v := range valid {
		got, err := SanitizeFontFilename(v)
		if err != nil || got != v {
			t.Fatalf("SanitizeFontFilename(%q) = (%q, %v), want (%q, nil)", v, got, err, v)
		}
	}

	invalid := []string{
		"",
		".hidden.ttf",
		"../PingFang.ttc",
		"sub/PingFang.ttc",
		`C:\Windows\Fonts\msyh.ttc`,
		"evil..ttc",
		"script.woff2",
		"payload.sh",
		".ttf",
		"bad\x00name.ttf",
		"bad<tag>.otf",
		"bad\xffname.otf",
	}
	for _, bad := range invalid {
		if got, err := SanitizeFontFilename(bad); err == nil {
			t.Fatalf("SanitizeFontFilename(%q) unexpectedly succeeded with %q", bad, got)
		}
	}
}

func TestSaveScanMatchAndDeleteCustomFontsEndToEnd(t *testing.T) {
	fontsDir := t.TempDir()

	// Seed 2 built-in open-source fonts in builtin/
	builtinDir := filepath.Join(fontsDir, BuiltinSubdir)
	if err := os.MkdirAll(builtinDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(builtin): %v", err)
	}
	harmonyBytes := buildMinimalSFNT(sfntMagicTrueType, []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: "HarmonyOS Sans SC"},
	})
	if err := os.WriteFile(filepath.Join(builtinDir, "HarmonyOS_Sans_SC_Regular.ttf"), harmonyBytes, 0o644); err != nil {
		t.Fatalf("write builtin harmony: %v", err)
	}
	interBytes := buildMinimalSFNT(sfntMagicTrueType, []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: "Inter Variable"},
	})
	if err := os.WriteFile(filepath.Join(builtinDir, "InterVariable.ttf"), interBytes, 0o644); err != nil {
		t.Fatalf("write builtin inter: %v", err)
	}

	if MaxFontFileBytes != 128<<20 {
		t.Fatalf("MaxFontFileBytes = %d, want %d (128 MiB)", MaxFontFileBytes, 128<<20)
	}

	// 1. Oversize upload (> maxBytes and > 128 MiB virtual streaming reader) rejected & leaves zero leftover .tmp files
	oversizeFont := buildMinimalSFNT(sfntMagicTrueType, []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 1, value: "TooBigFont"},
	})
	_, err := SaveCustomFont(fontsDir, "TooBig.ttf", bytes.NewReader(oversizeFont), int64(len(oversizeFont)-1))
	if !errors.Is(err, ErrFontFileTooLarge) {
		t.Fatalf("oversize SaveCustomFont err = %v, want ErrFontFileTooLarge", err)
	}
	_, err = SaveCustomFont(fontsDir, "Huge129MB.ttc", &virtualZeroTailReader{prefix: oversizeFont, total: MaxFontFileBytes + 4096}, MaxFontFileBytes)
	if !errors.Is(err, ErrFontFileTooLarge) {
		t.Fatalf(">128 MiB streaming SaveCustomFont err = %v, want ErrFontFileTooLarge", err)
	}

	// 2. Corrupted magic rejected & leaves zero leftover .tmp files
	_, err = SaveCustomFont(fontsDir, "FakeFont.otf", strings.NewReader("not-an-opentype-font"), 1024)
	if !errors.Is(err, ErrInvalidFontFormat) {
		t.Fatalf("corrupted SaveCustomFont err = %v, want ErrInvalidFontFormat", err)
	}

	// 3. Valid TTC upload succeeds with mode 0644
	pingFangTTC := buildMinimalTTC([][]syntheticNameRec{
		{
			{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: "PingFang SC"},
			{platformID: 1, encodingID: 0, languageID: 0, nameID: 1, value: ".PingFang SC"},
		},
	})
	saved, err := SaveCustomFont(fontsDir, "PingFang.ttc", bytes.NewReader(pingFangTTC), MaxFontFileBytes)
	if err != nil {
		t.Fatalf("SaveCustomFont(PingFang.ttc): %v", err)
	}
	if saved.Filename != "PingFang.ttc" || len(saved.Families) == 0 || saved.Families[0] != "PingFang SC" {
		t.Fatalf("unexpected saved custom font metadata: %+v", saved)
	}
	fi, err := os.Stat(filepath.Join(fontsDir, CustomSubdir, "PingFang.ttc"))
	if err != nil {
		t.Fatalf("stat saved PingFang.ttc: %v", err)
	}
	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("PingFang.ttc mode = %o, want 0644", fi.Mode().Perm())
	}

	// Ensure no .upload-*.tmp leaked in custom/
	entries, _ := os.ReadDir(filepath.Join(fontsDir, CustomSubdir))
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".upload-") {
			t.Fatalf("leaked temporary upload file: %s", ent.Name())
		}
	}

	// 4. ScanInventory reflects builtin (harmony + inter + system-base = 3 ready), proprietary (pingfang-sc uploaded), and availableFallbacks
	inv := ScanInventory(fontsDir)
	if !inv.Writable {
		t.Fatal("expected Writable=true on temp fontsDir")
	}
	if inv.BuiltinReadyCount != 3 || inv.BuiltinTotalCount != 6 {
		t.Fatalf("builtin ready/total = %d/%d, want 3/6", inv.BuiltinReadyCount, inv.BuiltinTotalCount)
	}
	if inv.CustomFileCount != 1 || len(inv.CustomFiles) != 1 {
		t.Fatalf("custom files = %d, want 1", inv.CustomFileCount)
	}
	var pingFangMatched bool
	for _, pr := range inv.ProprietaryRefs {
		if pr.ID == "pingfang-sc" {
			pingFangMatched = pr.Uploaded && len(pr.MatchedFiles) == 1 && pr.MatchedFiles[0] == "PingFang.ttc"
		} else if pr.Uploaded {
			t.Fatalf("unexpected proprietary match on %s", pr.ID)
		}
	}
	if !pingFangMatched {
		t.Fatalf("expected pingfang-sc ProprietaryRef to match PingFang.ttc; refs=%+v", inv.ProprietaryRefs)
	}
	// Dot-prefixed ".PingFang SC" must not pollute availableFallbacks, while "PingFang SC" must be included
	var hasPingFangFallback bool
	for _, fb := range inv.AvailableFallbacks {
		if strings.HasPrefix(fb, ".") {
			t.Fatalf("dot-prefixed internal alias %q leaked into AvailableFallbacks", fb)
		}
		if fb == "PingFang SC" {
			hasPingFangFallback = true
		}
	}
	if !hasPingFangFallback {
		t.Fatalf("AvailableFallbacks %v missing PingFang SC", inv.AvailableFallbacks)
	}

	// 4b. Kaiti.ttc with Kaiti SC / Kaiti TC matches songti-kaiti ProprietaryRef
	kaitiTTC := buildMinimalTTC([][]syntheticNameRec{
		{
			{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: "Kaiti SC"},
		},
		{
			{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: "Kaiti TC"},
		},
	})
	savedKaiti, err := SaveCustomFont(fontsDir, "Kaiti.ttc", bytes.NewReader(kaitiTTC), MaxFontFileBytes)
	if err != nil {
		t.Fatalf("SaveCustomFont(Kaiti.ttc): %v", err)
	}
	if len(savedKaiti.Families) < 2 || savedKaiti.Families[0] != "Kaiti SC" {
		t.Fatalf("unexpected Kaiti.ttc families: %+v", savedKaiti)
	}
	invWithKaiti := ScanInventory(fontsDir)
	var songtiKaitiMatched bool
	for _, pr := range invWithKaiti.ProprietaryRefs {
		if pr.ID == "songti-kaiti" {
			songtiKaitiMatched = pr.Uploaded && len(pr.MatchedFiles) == 1 && pr.MatchedFiles[0] == "Kaiti.ttc"
		}
	}
	if !songtiKaitiMatched {
		t.Fatalf("expected Kaiti.ttc (Kaiti SC/TC) to match songti-kaiti; refs=%+v", invWithKaiti.ProprietaryRefs)
	}
	if err := DeleteCustomFont(fontsDir, "Kaiti.ttc"); err != nil {
		t.Fatalf("DeleteCustomFont(Kaiti.ttc): %v", err)
	}

	// 5. DeleteCustomFont rejects path traversal / touching builtin, deletes custom file cleanly
	if err := DeleteCustomFont(fontsDir, "../builtin/InterVariable.ttf"); !errors.Is(err, ErrInvalidFontFilename) {
		t.Fatalf("expected traversal delete rejection, got %v", err)
	}
	if err := DeleteCustomFont(fontsDir, "InterVariable.ttf"); !errors.Is(err, ErrFontNotFound) {
		t.Fatalf("expected ErrFontNotFound for non-existent custom file, got %v", err)
	}
	if err := DeleteCustomFont(fontsDir, "PingFang.ttc"); err != nil {
		t.Fatalf("DeleteCustomFont(PingFang.ttc): %v", err)
	}
	invAfter := ScanInventory(fontsDir)
	if invAfter.CustomFileCount != 0 || invAfter.Fingerprint == inv.Fingerprint {
		t.Fatalf("expected custom count 0 and updated fingerprint after delete; got count=%d fp=%s", invAfter.CustomFileCount, invAfter.Fingerprint)
	}
}

type virtualZeroTailReader struct {
	prefix []byte
	total  int64
	offset int64
}

func (r *virtualZeroTailReader) Read(p []byte) (int, error) {
	if r.offset >= r.total {
		return 0, io.EOF
	}
	rem := r.total - r.offset
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n := 0
	if r.offset < int64(len(r.prefix)) {
		n = copy(p, r.prefix[r.offset:])
	}
	clear(p[n:])
	r.offset += int64(len(p))
	return len(p), nil
}

func TestProprietaryFontCatalogSourceLinksNoFileScheme(t *testing.T) {
	cat := ProprietaryFontCatalog()
	if len(cat) != 8 {
		t.Fatalf("ProprietaryFontCatalog len = %d, want 8", len(cat))
	}
	wantAppleURL := "https://" + "developer.apple.com/fonts/"
	wantPingFangCmd := `open -R "$(find /System/Library/AssetsV2 /System/Library/Fonts -name PingFang.ttc 2>/dev/null | head -n 1)"`
	wantKaitiCmd := `open -R "$(find /System/Library/AssetsV2 /System/Library/Fonts -name Kaiti.ttc 2>/dev/null | head -n 1)"`
	byID := make(map[string]ProprietaryFontRef, len(cat))
	for _, ref := range cat {
		byID[ref.ID] = ref
		if strings.TrimSpace(ref.SourceHint) == "" {
			t.Fatalf("ref %s missing backward-compatible SourceHint", ref.ID)
		}
		if len(ref.SourceLinks) == 0 {
			t.Fatalf("ref %s missing SourceLinks", ref.ID)
		}
		for _, lnk := range ref.SourceLinks {
			if strings.HasPrefix(strings.ToLower(lnk.Target), "file:") {
				t.Fatalf("ref %s must never use blocked file:// scheme: %+v", ref.ID, lnk)
			}
			switch lnk.Kind {
			case "url":
				if !strings.HasPrefix(lnk.Target, "https://") {
					t.Fatalf("ref %s url link must use https: %+v", ref.ID, lnk)
				}
			case "path":
				if lnk.OS != "macos" && lnk.OS != "windows" {
					t.Fatalf("ref %s path link must declare os (macos|windows): %+v", ref.ID, lnk)
				}
			case "cmd":
				if lnk.OS != "macos" || !strings.HasPrefix(lnk.Target, "open -R ") || lnk.LabelZhTW == "" || lnk.LabelEn == "" {
					t.Fatalf("ref %s cmd link invalid: %+v", ref.ID, lnk)
				}
			default:
				t.Fatalf("ref %s unknown link kind %q", ref.ID, lnk.Kind)
			}
		}
	}
	pf := byID["pingfang-sc"]
	if pf.SourceHint != "macOS 字体册 / 终端定位" || pf.SourceHintZhTW != "macOS 字體簿 / 終端機定位" || pf.SourceHintEn != "macOS Font Book / Terminal locate" {
		t.Fatalf("unexpected pingfang-sc SourceHint: %+v", pf)
	}
	if len(pf.SourceLinks) != 1 || pf.SourceLinks[0].Kind != "cmd" || pf.SourceLinks[0].OS != "macos" || pf.SourceLinks[0].Target != wantPingFangCmd {
		t.Fatalf("unexpected pingfang-sc SourceLinks: %+v", pf.SourceLinks)
	}
	if sf := byID["sf-pro"]; len(sf.SourceLinks) != 1 || sf.SourceLinks[0].Kind != "url" || sf.SourceLinks[0].Target != wantAppleURL {
		t.Fatalf("unexpected sf-pro SourceLinks: %+v", sf.SourceLinks)
	}
	if sfm := byID["sf-mono"]; len(sfm.SourceLinks) != 2 || sfm.SourceLinks[0].Kind != "url" || sfm.SourceLinks[0].Target != wantAppleURL || sfm.SourceLinks[1].Kind != "path" || sfm.SourceLinks[1].OS != "macos" {
		t.Fatalf("unexpected sf-mono SourceLinks: %+v", sfm.SourceLinks)
	}
	sk := byID["songti-kaiti"]
	if sk.SuggestedFiles != "Songti.ttc / Kaiti.ttc / simkai.ttf" {
		t.Fatalf("unexpected songti-kaiti SuggestedFiles: %q", sk.SuggestedFiles)
	}
	if len(sk.SourceLinks) != 3 ||
		sk.SourceLinks[0].Kind != "path" || sk.SourceLinks[0].Target != "/System/Library/Fonts/Supplemental/" || sk.SourceLinks[0].OS != "macos" ||
		sk.SourceLinks[1].Kind != "cmd" || sk.SourceLinks[1].Target != wantKaitiCmd || sk.SourceLinks[1].OS != "macos" ||
		sk.SourceLinks[2].Kind != "path" || sk.SourceLinks[2].OS != "windows" {
		t.Fatalf("unexpected songti-kaiti SourceLinks: %+v", sk.SourceLinks)
	}
	matchSet := make(map[string]bool, len(sk.MatchFamilies))
	for _, fam := range sk.MatchFamilies {
		matchSet[fam] = true
	}
	for _, wantFam := range []string{"Songti SC", "Songti TC", "STSong", "KaiTi", "Kaiti SC", "Kaiti TC", "STKaiti"} {
		if !matchSet[wantFam] {
			t.Fatalf("songti-kaiti MatchFamilies %v missing %q", sk.MatchFamilies, wantFam)
		}
	}

	inv := ScanInventory(t.TempDir())
	for _, st := range inv.ProprietaryRefs {
		if len(st.SourceLinks) == 0 {
			t.Fatalf("ScanInventory dropped SourceLinks for %s", st.ID)
		}
	}
}

func TestUploadBatchRollsBackReplacementsAndInserts(t *testing.T) {
	dir := t.TempDir()
	makeFont := func(name string) []byte {
		return buildMinimalSFNT(sfntMagicTrueType, []syntheticNameRec{
			{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 1, value: name},
		})
	}
	original := makeFont("Original")
	if _, err := SaveCustomFont(dir, "a.ttf", bytes.NewReader(original), MaxFontFileBytes); err != nil {
		t.Fatal(err)
	}
	next := makeFont("Changed")
	batch, err := NewUploadBatch(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer batch.Close()
	for _, name := range []string{"a.ttf", "b.ttf"} {
		if _, err := batch.Add(name, bytes.NewReader(next)); err != nil {
			t.Fatal(err)
		}
	}
	saveErr := errors.New("simulated revision write failure")
	err = batch.Commit(func() error {
		if n := len(ScanInventory(dir).CustomFiles); n != 2 {
			t.Errorf("expected both files during commit, got %d", n)
		}
		return saveErr
	})
	if !errors.Is(err, saveErr) {
		t.Fatalf("expected persistence failure, got %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, CustomSubdir, "a.ttf")); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("original file was not restored: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, CustomSubdir, "b.ttf")); !os.IsNotExist(err) {
		t.Fatalf("new file was not rolled back: %v", err)
	}
}

func buildSFNTWithOS2(magic uint32, records []syntheticNameRec, ur1, ur2, cp1 uint32) []byte {
	nameTable := buildNameTableBytes(records)
	var os2Table [86]byte
	binary.BigEndian.PutUint16(os2Table[0:2], 4) // OS/2 version 4
	binary.BigEndian.PutUint32(os2Table[42:46], ur1)
	binary.BigEndian.PutUint32(os2Table[46:50], ur2)
	binary.BigEndian.PutUint32(os2Table[78:82], cp1)

	const headerSize = 12 + 2*16
	os2Offset := uint32(headerSize)
	nameOffset := os2Offset + uint32(len(os2Table))

	var buf bytes.Buffer
	var hdr [12]byte
	binary.BigEndian.PutUint32(hdr[0:4], magic)
	binary.BigEndian.PutUint16(hdr[4:6], 2) // numTables = 2
	binary.BigEndian.PutUint16(hdr[6:8], 32)
	buf.Write(hdr[:])

	var dirOS2 [16]byte
	copy(dirOS2[0:4], "OS/2")
	binary.BigEndian.PutUint32(dirOS2[8:12], os2Offset)
	binary.BigEndian.PutUint32(dirOS2[12:16], uint32(len(os2Table)))
	buf.Write(dirOS2[:])

	var dirName [16]byte
	copy(dirName[0:4], "name")
	binary.BigEndian.PutUint32(dirName[8:12], nameOffset)
	binary.BigEndian.PutUint32(dirName[12:16], uint32(len(nameTable)))
	buf.Write(dirName[:])

	buf.Write(os2Table[:])
	buf.Write(nameTable)
	return buf.Bytes()
}

func TestParseFontMetaAndInventorySeparatesCJKAndLatinFallbacks(t *testing.T) {
	fontsDir := t.TempDir()
	builtinDir := filepath.Join(fontsDir, BuiltinSubdir)
	if err := os.MkdirAll(builtinDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(builtin): %v", err)
	}

	// Built-in InterVariable.ttf declares "Inter Variable" with Latin-only OS/2 flags
	interVar := buildSFNTWithOS2(sfntMagicTrueType, []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: "Inter Variable"},
	}, 1<<0, 0, 1<<0)
	if err := os.WriteFile(filepath.Join(builtinDir, "InterVariable.ttf"), interVar, 0o644); err != nil {
		t.Fatalf("write InterVariable.ttf: %v", err)
	}

	// Custom Latin-only font detected via OS/2 (Roboto)
	robotoBytes := buildSFNTWithOS2(sfntMagicTrueType, []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: "Roboto"},
	}, 1<<0, 0, 1<<0)
	robotoMeta, err := ParseFontMeta(bytes.NewReader(robotoBytes))
	if err != nil {
		t.Fatalf("ParseFontMeta(Roboto): %v", err)
	}
	if !robotoMeta.HasOS2 || !robotoMeta.SupportsLatin || robotoMeta.SupportsCJK {
		t.Fatalf("unexpected Roboto meta: %+v", robotoMeta)
	}
	if _, err := SaveCustomFont(fontsDir, "Roboto.ttf", bytes.NewReader(robotoBytes), MaxFontFileBytes); err != nil {
		t.Fatalf("SaveCustomFont(Roboto.ttf): %v", err)
	}

	// Custom CJK font detected via OS/2 CJK Unified Ideographs bit (LXGW WenKai)
	lxgwBytes := buildSFNTWithOS2(sfntMagicTrueType, []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: "LXGW WenKai"},
	}, 1<<0, 1<<27, (1<<0)|(1<<18))
	lxgwMeta, err := ParseFontMeta(bytes.NewReader(lxgwBytes))
	if err != nil {
		t.Fatalf("ParseFontMeta(LXGW WenKai): %v", err)
	}
	if !lxgwMeta.HasOS2 || !lxgwMeta.SupportsLatin || !lxgwMeta.SupportsCJK {
		t.Fatalf("unexpected LXGW WenKai meta: %+v", lxgwMeta)
	}
	if _, err := SaveCustomFont(fontsDir, "LXGWWenKai.ttf", bytes.NewReader(lxgwBytes), MaxFontFileBytes); err != nil {
		t.Fatalf("SaveCustomFont(LXGWWenKai.ttf): %v", err)
	}

	// Custom known proprietary Latin font without OS/2 table (SF Pro)
	sfProBytes := buildMinimalSFNT(sfntMagicTrueType, []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: "SF Pro"},
	})
	if _, err := SaveCustomFont(fontsDir, "SF-Pro.ttf", bytes.NewReader(sfProBytes), MaxFontFileBytes); err != nil {
		t.Fatalf("SaveCustomFont(SF-Pro.ttf): %v", err)
	}

	inv := ScanInventory(fontsDir)

	cjkSet := make(map[string]bool, len(inv.AvailableFallbacks))
	for _, f := range inv.AvailableFallbacks {
		cjkSet[f] = true
	}
	latinSet := make(map[string]bool, len(inv.AvailableLatinFallbacks))
	for _, f := range inv.AvailableLatinFallbacks {
		latinSet[f] = true
	}

	// CJK fallback list must contain baseline + LXGW WenKai, and exclude pure-Latin fonts
	for _, wantCJK := range []string{"HarmonyOS Sans SC", "MiSans", "Noto Sans CJK SC", "LXGW WenKai"} {
		if !cjkSet[wantCJK] {
			t.Fatalf("AvailableFallbacks %v missing %q", inv.AvailableFallbacks, wantCJK)
		}
	}
	for _, forbidCJK := range []string{"Inter", "Inter Variable", "Liberation Sans", "Roboto", "SF Pro"} {
		if cjkSet[forbidCJK] {
			t.Fatalf("pure-Latin font %q must not pollute AvailableFallbacks: %v", forbidCJK, inv.AvailableFallbacks)
		}
	}

	// Latin fallback list must contain Inter (deduped vs Inter Variable), Liberation Sans, Roboto, SF Pro, and exclude CJK fonts
	for _, wantLatin := range []string{"Inter", "Liberation Sans", "Roboto", "SF Pro"} {
		if !latinSet[wantLatin] {
			t.Fatalf("AvailableLatinFallbacks %v missing %q", inv.AvailableLatinFallbacks, wantLatin)
		}
	}
	if latinSet["Inter Variable"] {
		t.Fatalf("Inter Variable must be deduplicated under Inter in AvailableLatinFallbacks: %v", inv.AvailableLatinFallbacks)
	}
	for _, forbidLatin := range []string{"HarmonyOS Sans SC", "MiSans", "Noto Sans CJK SC", "LXGW WenKai"} {
		if latinSet[forbidLatin] {
			t.Fatalf("CJK font %q must not pollute AvailableLatinFallbacks: %v", forbidLatin, inv.AvailableLatinFallbacks)
		}
	}
}

func TestInventoryClassifiesMixedCollectionByFamily(t *testing.T) {
	// A collection can package unrelated Latin and CJK faces. All table offsets
	// in the individual SFNT directories are relative to the start of the TTC.
	collection := make([]byte, 20)
	copy(collection, "ttcf")
	binary.BigEndian.PutUint16(collection[4:], 1)
	binary.BigEndian.PutUint32(collection[8:], 2)
	for i, face := range []struct {
		name string
		ur2  uint32
	}{{"Book Latin", 0}, {"Book Han", 1 << 27}} {
		font := buildSFNTWithOS2(sfntMagicTrueType, []syntheticNameRec{
			{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: face.name},
		}, 1, face.ur2, 0)
		base := uint32(len(collection))
		binary.BigEndian.PutUint32(collection[12+4*i:], base)
		for _, at := range []int{20, 36} {
			binary.BigEndian.PutUint32(font[at:], base+binary.BigEndian.Uint32(font[at:]))
		}
		collection = append(collection, font...)
	}
	dir := t.TempDir()
	if _, err := SaveCustomFont(dir, "mixed.ttc", bytes.NewReader(collection), MaxFontFileBytes); err != nil {
		t.Fatal(err)
	}
	inv := ScanInventory(dir)
	if !slices.Contains(inv.AvailableLatinFallbacks, "Book Latin") || slices.Contains(inv.AvailableFallbacks, "Book Latin") ||
		!slices.Contains(inv.AvailableFallbacks, "Book Han") || slices.Contains(inv.AvailableLatinFallbacks, "Book Han") {
		t.Fatalf("mixed TTC: Latin %q, CJK %q", inv.AvailableLatinFallbacks, inv.AvailableFallbacks)
	}
}

func TestInventoryOmitsUnselectableFontFamilies(t *testing.T) {
	dir := t.TempDir()
	longCJK := strings.Repeat("字", 81)
	longLatin := strings.Repeat("A", 81)
	for name, family := range map[string]string{"latin.ttf": longLatin, "han.ttf": longCJK} {
		data := buildSFNTWithOS2(sfntMagicTrueType, []syntheticNameRec{
			{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: family},
		}, 1, 0, 0)
		if _, err := SaveCustomFont(dir, name, bytes.NewReader(data), MaxFontFileBytes); err != nil {
			t.Fatal(err)
		}
	}
	inv := ScanInventory(dir)
	if inv.CustomFileCount != 2 || slices.Contains(inv.AvailableFallbacks, longCJK) || slices.Contains(inv.AvailableLatinFallbacks, longLatin) {
		t.Fatalf("unselectable family in fallback options: %q / %q", inv.AvailableFallbacks, inv.AvailableLatinFallbacks)
	}
}

func TestCustomFontDirectoryCannotAliasBuiltin(t *testing.T) {
	dir := t.TempDir()
	builtin := filepath.Join(dir, BuiltinSubdir)
	if err := os.Mkdir(builtin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(builtin, filepath.Join(dir, CustomSubdir)); err != nil {
		t.Fatal(err)
	}
	font := buildMockValidSFNTFont("OTTO", "Existing", 16)
	path := filepath.Join(builtin, "original.otf")
	if err := os.WriteFile(path, font, 0o644); err != nil {
		t.Fatal(err)
	}
	if inv := ScanInventory(dir); inv.Writable || len(inv.CustomFiles) != 0 {
		t.Errorf("builtin directory treated as writable custom directory: %v", inv.CustomFiles)
	}
	if b, err := NewUploadBatch(dir); err == nil {
		_ = b.Close()
		t.Error("batch upload allowed through custom directory symlink")
	}
	if _, err := SaveCustomFont(dir, "new.otf", bytes.NewReader(font), MaxFontFileBytes); err == nil {
		t.Error("direct upload allowed through custom directory symlink")
	}
	if err := DeleteCustomFont(dir, "original.otf"); err == nil {
		t.Error("deletion allowed through custom directory symlink")
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, font) {
		t.Errorf("builtin font changed: %v", err)
	}
}

func TestInventoryCombinesCoverageForWeightsAndKeepsExactFileNames(t *testing.T) {
	dir := t.TempDir()
	const family = "Mixed Coverage"
	for name, coverage := range map[string]uint32{"Regular.otf": 0, "Bold.otf": 1 << 27} {
		data := buildSFNTWithOS2(sfntMagicOTTO, []syntheticNameRec{
			{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: family},
		}, 1, coverage, 0)
		if _, err := SaveCustomFont(dir, name, bytes.NewReader(data), MaxFontFileBytes); err != nil {
			t.Fatal(err)
		}
	}
	// Deletion normalizes surrounding spaces. Never offer a different file
	// under a name that would delete the real Regular.otf instead.
	if err := os.WriteFile(filepath.Join(dir, CustomSubdir, " Regular.otf"), buildMockValidSFNTFont("OTTO", "Space", 16), 0o644); err != nil {
		t.Fatal(err)
	}
	inv := ScanInventory(dir)
	if inv.CustomFileCount != 2 {
		t.Errorf("inventory included ambiguous filename: %v", inv.CustomFiles)
	}
	if !slices.Contains(inv.AvailableFallbacks, family) || slices.Contains(inv.AvailableLatinFallbacks, family) {
		t.Errorf("same family in conflicting lists: %q, %q", inv.AvailableFallbacks, inv.AvailableLatinFallbacks)
	}
}

func buildSFNTWithOS2AndPost(magic uint32, records []syntheticNameRec, ur1, ur2, cp1 uint32, panoseProp byte, fixedPitch uint32) []byte {
	nameTable := buildNameTableBytes(records)
	var os2Table [86]byte
	binary.BigEndian.PutUint16(os2Table[0:2], 4)
	os2Table[35] = panoseProp
	binary.BigEndian.PutUint32(os2Table[42:46], ur1)
	binary.BigEndian.PutUint32(os2Table[46:50], ur2)
	binary.BigEndian.PutUint32(os2Table[78:82], cp1)

	var postTable [32]byte
	binary.BigEndian.PutUint32(postTable[0:4], 0x00020000)
	binary.BigEndian.PutUint32(postTable[12:16], fixedPitch)

	const headerSize = 12 + 3*16
	os2Offset := uint32(headerSize)
	postOffset := os2Offset + uint32(len(os2Table))
	nameOffset := postOffset + uint32(len(postTable))

	var buf bytes.Buffer
	var hdr [12]byte
	binary.BigEndian.PutUint32(hdr[0:4], magic)
	binary.BigEndian.PutUint16(hdr[4:6], 3)
	binary.BigEndian.PutUint16(hdr[6:8], 32)
	buf.Write(hdr[:])

	var dirOS2 [16]byte
	copy(dirOS2[0:4], "OS/2")
	binary.BigEndian.PutUint32(dirOS2[8:12], os2Offset)
	binary.BigEndian.PutUint32(dirOS2[12:16], uint32(len(os2Table)))
	buf.Write(dirOS2[:])

	var dirPost [16]byte
	copy(dirPost[0:4], "post")
	binary.BigEndian.PutUint32(dirPost[8:12], postOffset)
	binary.BigEndian.PutUint32(dirPost[12:16], uint32(len(postTable)))
	buf.Write(dirPost[:])

	var dirName [16]byte
	copy(dirName[0:4], "name")
	binary.BigEndian.PutUint32(dirName[8:12], nameOffset)
	binary.BigEndian.PutUint32(dirName[12:16], uint32(len(nameTable)))
	buf.Write(dirName[:])

	buf.Write(os2Table[:])
	buf.Write(postTable[:])
	buf.Write(nameTable)
	return buf.Bytes()
}

func TestParseFontMetaAndInventoryDetectsMonospaceFallbacks(t *testing.T) {
	fontsDir := t.TempDir()

	// Monospace detection via OS/2 panose[3]==9 (Geist Mono), post.isFixedPitch=1 (Fira Code), and known catalog (SF Mono)
	geistMonoBytes := buildSFNTWithOS2AndPost(sfntMagicTrueType, []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: "Geist Mono"},
	}, 1<<0, 0, 1<<0, 9, 0)
	geistMeta, err := ParseFontMeta(bytes.NewReader(geistMonoBytes))
	if err != nil || !geistMeta.IsMonospace {
		t.Fatalf("ParseFontMeta(Geist Mono) = (%+v, %v), want IsMonospace=true", geistMeta, err)
	}
	if _, err := SaveCustomFont(fontsDir, "GeistMono.ttf", bytes.NewReader(geistMonoBytes), MaxFontFileBytes); err != nil {
		t.Fatalf("SaveCustomFont(GeistMono.ttf): %v", err)
	}

	firaCodeBytes := buildSFNTWithOS2AndPost(sfntMagicTrueType, []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: "Fira Code"},
	}, 1<<0, 0, 1<<0, 0, 1)
	firaMeta, err := ParseFontMeta(bytes.NewReader(firaCodeBytes))
	if err != nil || !firaMeta.IsMonospace {
		t.Fatalf("ParseFontMeta(Fira Code) = (%+v, %v), want IsMonospace=true", firaMeta, err)
	}
	if _, err := SaveCustomFont(fontsDir, "FiraCode.ttf", bytes.NewReader(firaCodeBytes), MaxFontFileBytes); err != nil {
		t.Fatalf("SaveCustomFont(FiraCode.ttf): %v", err)
	}

	sfMonoBytes := buildMinimalSFNT(sfntMagicOTTO, []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, value: "SF Mono"},
	})
	if _, err := SaveCustomFont(fontsDir, "SF-Mono.otf", bytes.NewReader(sfMonoBytes), MaxFontFileBytes); err != nil {
		t.Fatalf("SaveCustomFont(SF-Mono.otf): %v", err)
	}

	invMono := ScanInventory(fontsDir)
	for _, wantMono := range []string{"JetBrains Mono", "Liberation Mono", "Noto Sans Mono CJK SC", "Geist Mono", "Fira Code", "SF Mono"} {
		if !slices.Contains(invMono.AvailableMonoFallbacks, wantMono) {
			t.Fatalf("AvailableMonoFallbacks %v missing %q", invMono.AvailableMonoFallbacks, wantMono)
		}
	}
	for _, f := range []string{"Geist Mono", "Fira Code", "SF Mono"} {
		if slices.Contains(invMono.AvailableFallbacks, f) || slices.Contains(invMono.AvailableLatinFallbacks, f) {
			t.Fatalf("monospace font %q polluted CJK/Latin lists: %v / %v", f, invMono.AvailableFallbacks, invMono.AvailableLatinFallbacks)
		}
	}
	var sfMonoMatched bool
	for _, pr := range invMono.ProprietaryRefs {
		if pr.ID == "sf-mono" {
			sfMonoMatched = pr.Uploaded && len(pr.MatchedFiles) == 1 && pr.MatchedFiles[0] == "SF-Mono.otf"
		}
	}
	if !sfMonoMatched {
		t.Fatalf("expected sf-mono ProprietaryRef matched by SF-Mono.otf: %+v", invMono.ProprietaryRefs)
	}
}
