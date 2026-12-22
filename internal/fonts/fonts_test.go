package fonts

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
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
	if inv.BuiltinReadyCount != 3 || inv.BuiltinTotalCount != 5 {
		t.Fatalf("builtin ready/total = %d/%d, want 3/5", inv.BuiltinReadyCount, inv.BuiltinTotalCount)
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
	for i := n; i < len(p); i++ {
		p[i] = 0
	}
	r.offset += int64(len(p))
	return len(p), nil
}

func TestProprietaryFontCatalogSourceLinksNoFileScheme(t *testing.T) {
	cat := ProprietaryFontCatalog()
	if len(cat) != 7 {
		t.Fatalf("ProprietaryFontCatalog len = %d, want 7", len(cat))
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
