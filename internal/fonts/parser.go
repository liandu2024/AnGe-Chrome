package fonts

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode"
	"unicode/utf16"
)

const (
	sfntMagicTrueType = 0x00010000
	sfntMagicAppleTT  = 0x74727565 // "true"
	sfntMagicOTTO     = 0x4F54544F // "OTTO"
	ttcMagic          = 0x74746366 // "ttcf"

	maxTTCSubfonts    = 64
	maxSFNTTables     = 512
	maxNameTableBytes = 4 << 20 // 4 MiB upper bound per name table
	maxFamilyRunes    = 120
)

var (
	ErrInvalidFontMagic  = errors.New("unsupported or corrupted font header magic")
	ErrInvalidFontHeader = errors.New("malformed OpenType/TrueType font structure")
	ErrNoFontFamily      = errors.New("no valid font family found in name table")
)

func isValidSFNTMagic(magic uint32) bool {
	return magic == sfntMagicTrueType || magic == sfntMagicAppleTT || magic == sfntMagicOTTO
}

// FontMeta contains extracted family names and optional OS/2 script coverage hints
// parsed from an OpenType/TrueType (.ttf/.otf) or TrueType Collection (.ttc/.otc) file.
type FontMeta struct {
	Families      []string
	HasOS2        bool
	SupportsLatin bool
	SupportsCJK   bool
	IsMonospace   bool
	// A TTC can contain unrelated families. Preserve coverage per family in
	// addition to the public file-wide summary.
	coverage map[string]scriptCoverage
}

type scriptCoverage struct {
	latin, cjk, mono bool
}

func (c scriptCoverage) union(other scriptCoverage) scriptCoverage {
	return scriptCoverage{
		latin: c.latin || other.latin,
		cjk:   c.cjk || other.cjk,
		mono:  c.mono || other.mono,
	}
}

// ParseFontFamilies parses an OpenType/TrueType (.ttf/.otf) or TrueType Collection (.ttc/.otc)
// from an io.ReadSeeker without loading the full font file into memory, returning deduplicated
// family names ordered by typographic priority (nameID 16 before nameID 1, canonical ASCII/English first).
func ParseFontFamilies(r io.ReadSeeker) ([]string, error) {
	meta, err := ParseFontMeta(r)
	if err != nil {
		return nil, err
	}
	return meta.Families, nil
}

// ParseFontMeta extracts deduplicated family names plus OS/2 Unicode/CodePage script coverage flags
// from an OpenType/TrueType (.ttf/.otf) or TrueType Collection (.ttc/.otc) stream.
func ParseFontMeta(r io.ReadSeeker) (FontMeta, error) {
	if r == nil {
		return FontMeta{}, ErrInvalidFontHeader
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return FontMeta{}, fmt.Errorf("seek font start: %w", err)
	}

	var magicBuf [4]byte
	if _, err := io.ReadFull(r, magicBuf[:]); err != nil {
		return FontMeta{}, fmt.Errorf("%w: file too short", ErrInvalidFontMagic)
	}
	magic := binary.BigEndian.Uint32(magicBuf[:])

	var offsets []int64
	if magic == ttcMagic {
		var hdr [8]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return FontMeta{}, fmt.Errorf("%w: truncated TTC header", ErrInvalidFontHeader)
		}
		numFonts := binary.BigEndian.Uint32(hdr[4:8])
		if numFonts == 0 || numFonts > 65536 {
			return FontMeta{}, fmt.Errorf("%w: invalid TTC font count %d", ErrInvalidFontHeader, numFonts)
		}
		limit := int(numFonts)
		if limit > maxTTCSubfonts {
			limit = maxTTCSubfonts
		}
		offBytes := make([]byte, limit*4)
		if _, err := io.ReadFull(r, offBytes); err != nil {
			return FontMeta{}, fmt.Errorf("%w: truncated TTC offset directory", ErrInvalidFontHeader)
		}
		offsets = make([]int64, 0, limit)
		seenOff := make(map[int64]bool, limit)
		for i := 0; i < limit; i++ {
			off := int64(binary.BigEndian.Uint32(offBytes[i*4 : (i+1)*4]))
			if off < 12 {
				return FontMeta{}, fmt.Errorf("%w: invalid TTC subfont offset %d", ErrInvalidFontHeader, off)
			}
			if !seenOff[off] {
				seenOff[off] = true
				offsets = append(offsets, off)
			}
		}
	} else if isValidSFNTMagic(magic) {
		offsets = []int64{0}
	} else {
		return FontMeta{}, ErrInvalidFontMagic
	}

	result := FontMeta{coverage: make(map[string]scriptCoverage)}

	for _, off := range offsets {
		subMeta, err := parseSingleSFNTMeta(r, off)
		if err != nil {
			if len(offsets) == 1 {
				return FontMeta{}, err
			}
			continue
		}
		if subMeta.HasOS2 {
			result.HasOS2 = true
		}
		if subMeta.SupportsLatin {
			result.SupportsLatin = true
		}
		if subMeta.SupportsCJK {
			result.SupportsCJK = true
		}
		if subMeta.IsMonospace {
			result.IsMonospace = true
		}
		for _, fam := range subMeta.Families {
			key := strings.ToLower(fam)
			prev, seen := result.coverage[key]
			if !seen {
				result.Families = append(result.Families, fam)
			}
			result.coverage[key] = prev.union(scriptCoverage{
				latin: subMeta.SupportsLatin,
				cjk:   subMeta.SupportsCJK,
				mono:  subMeta.IsMonospace,
			})
		}
	}

	if len(result.Families) == 0 {
		return FontMeta{}, ErrNoFontFamily
	}
	return result, nil
}

type nameCandidate struct {
	text     string
	nameID   uint16
	langRank int
	order    int
}

func parseSingleSFNTMeta(r io.ReadSeeker, baseOffset int64) (FontMeta, error) {
	if _, err := r.Seek(baseOffset, io.SeekStart); err != nil {
		return FontMeta{}, fmt.Errorf("%w: seek subfont %d: %v", ErrInvalidFontHeader, baseOffset, err)
	}
	var sfntHdr [12]byte
	if _, err := io.ReadFull(r, sfntHdr[:]); err != nil {
		return FontMeta{}, fmt.Errorf("%w: truncated SFNT header", ErrInvalidFontHeader)
	}
	version := binary.BigEndian.Uint32(sfntHdr[0:4])
	if !isValidSFNTMagic(version) {
		return FontMeta{}, ErrInvalidFontMagic
	}
	numTables := int(binary.BigEndian.Uint16(sfntHdr[4:6]))
	if numTables <= 0 || numTables > maxSFNTTables {
		return FontMeta{}, fmt.Errorf("%w: invalid SFNT table count %d", ErrInvalidFontHeader, numTables)
	}

	dirBytes := make([]byte, numTables*16)
	if _, err := io.ReadFull(r, dirBytes); err != nil {
		return FontMeta{}, fmt.Errorf("%w: truncated SFNT table directory", ErrInvalidFontHeader)
	}

	var foundName, foundOS2, foundPost bool
	var nameOffset, nameLength uint32
	var os2Offset, os2Length uint32
	var postOffset, postLength uint32
	for i := 0; i < numTables; i++ {
		rec := dirBytes[i*16 : (i+1)*16]
		tag := string(rec[0:4])
		switch tag {
		case "name":
			nameOffset = binary.BigEndian.Uint32(rec[8:12])
			nameLength = binary.BigEndian.Uint32(rec[12:16])
			foundName = true
		case "OS/2":
			os2Offset = binary.BigEndian.Uint32(rec[8:12])
			os2Length = binary.BigEndian.Uint32(rec[12:16])
			foundOS2 = true
		case "post":
			postOffset = binary.BigEndian.Uint32(rec[8:12])
			postLength = binary.BigEndian.Uint32(rec[12:16])
			foundPost = true
		}
	}
	if !foundName || nameLength < 6 {
		return FontMeta{}, fmt.Errorf("%w: missing or empty name table", ErrInvalidFontHeader)
	}
	if nameLength > maxNameTableBytes {
		return FontMeta{}, fmt.Errorf("%w: name table exceeds %d bytes", ErrInvalidFontHeader, maxNameTableBytes)
	}

	if _, err := r.Seek(int64(nameOffset), io.SeekStart); err != nil {
		return FontMeta{}, fmt.Errorf("%w: seek name table: %v", ErrInvalidFontHeader, err)
	}
	table := make([]byte, int(nameLength))
	if _, err := io.ReadFull(r, table); err != nil {
		return FontMeta{}, fmt.Errorf("%w: truncated name table payload", ErrInvalidFontHeader)
	}

	families, err := extractFamiliesFromNameTable(table)
	if err != nil {
		return FontMeta{}, err
	}
	meta := FontMeta{Families: families}

	if foundOS2 && os2Length >= 50 {
		var os2Buf [86]byte
		readLen := int(min(os2Length, uint32(len(os2Buf))))
		if _, seekErr := r.Seek(int64(os2Offset), io.SeekStart); seekErr == nil {
			if _, readErr := io.ReadFull(r, os2Buf[:readLen]); readErr == nil {
				os2Ver := binary.BigEndian.Uint16(os2Buf[0:2])
				ulUnicodeRange1 := binary.BigEndian.Uint32(os2Buf[42:46])
				ulUnicodeRange2 := binary.BigEndian.Uint32(os2Buf[46:50])
				meta.HasOS2 = true
				meta.SupportsLatin = (ulUnicodeRange1 & (1 << 0)) != 0
				meta.SupportsCJK = (ulUnicodeRange2 & (1 << 27)) != 0 // bit 59: CJK Unified Ideographs
				if os2Buf[35] == 9 {                                  // PANOSE bProportion == 9 (Monospaced)
					meta.IsMonospace = true
				}
				if os2Ver >= 1 && readLen >= 82 {
					ulCodePageRange1 := binary.BigEndian.Uint32(os2Buf[78:82])
					if (ulCodePageRange1 & ((1 << 18) | (1 << 20))) != 0 { // CP936 Simplified / CP950 Traditional
						meta.SupportsCJK = true
					}
				}
			}
		}
	}

	if foundPost && postLength >= 16 {
		var postFixedBuf [4]byte
		if _, seekErr := r.Seek(int64(postOffset)+12, io.SeekStart); seekErr == nil {
			if _, readErr := io.ReadFull(r, postFixedBuf[:]); readErr == nil {
				if binary.BigEndian.Uint32(postFixedBuf[:]) != 0 {
					meta.IsMonospace = true
				}
			}
		}
	}

	return meta, nil
}

func extractFamiliesFromNameTable(table []byte) ([]string, error) {
	if len(table) < 6 {
		return nil, ErrInvalidFontHeader
	}
	count := int(binary.BigEndian.Uint16(table[2:4]))
	stringOffset := int(binary.BigEndian.Uint16(table[4:6]))
	if count <= 0 || stringOffset < 6 || stringOffset > len(table) {
		return nil, fmt.Errorf("%w: invalid name table header", ErrInvalidFontHeader)
	}

	maxRecords := (len(table) - 6) / 12
	if count > maxRecords {
		count = maxRecords
	}

	var cands []nameCandidate
	for i := 0; i < count; i++ {
		rec := table[6+i*12 : 6+(i+1)*12]
		platformID := binary.BigEndian.Uint16(rec[0:2])
		encodingID := binary.BigEndian.Uint16(rec[2:4])
		languageID := binary.BigEndian.Uint16(rec[4:6])
		nameID := binary.BigEndian.Uint16(rec[6:8])
		length := int(binary.BigEndian.Uint16(rec[8:10]))
		offset := int(binary.BigEndian.Uint16(rec[10:12]))

		if nameID != 16 && nameID != 1 {
			continue
		}
		if length <= 0 {
			continue
		}
		start := stringOffset + offset
		end := start + length
		if start < stringOffset || end > len(table) || start >= end {
			continue
		}
		decoded, ok := decodeNameRecordBytes(platformID, encodingID, table[start:end])
		if !ok {
			continue
		}
		cleaned := sanitizeFamilyString(decoded)
		if cleaned == "" {
			continue
		}
		cands = append(cands, nameCandidate{
			text:     cleaned,
			nameID:   nameID,
			langRank: languagePriority(platformID, languageID, cleaned),
			order:    i,
		})
	}

	if len(cands) == 0 {
		return nil, ErrNoFontFamily
	}

	sort.SliceStable(cands, func(i, j int) bool {
		// nameID 16 (Typographic Family) strictly outranks nameID 1 (Legacy Family)
		if cands[i].nameID != cands[j].nameID {
			return cands[i].nameID == 16
		}
		if cands[i].langRank != cands[j].langRank {
			return cands[i].langRank < cands[j].langRank
		}
		return cands[i].order < cands[j].order
	})

	var name16List []string
	for _, c := range cands {
		if c.nameID == 16 {
			name16List = append(name16List, c.text)
		}
	}

	out := make([]string, 0, len(cands))
	seen := make(map[string]bool, len(cands))
	for _, c := range cands {
		if c.nameID == 1 && len(name16List) > 0 && isStyleSuffixedVariant(c.text, name16List) {
			continue
		}
		key := strings.ToLower(c.text)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, c.text)
	}
	if len(out) == 0 {
		return nil, ErrNoFontFamily
	}
	return out, nil
}

func languagePriority(platformID, languageID uint16, text string) int {
	isASCII := true
	for _, r := range text {
		if r > 0x7F {
			isASCII = false
			break
		}
	}
	switch {
	case platformID == 3 && languageID == 0x0409: // Windows English (US)
		return 0
	case platformID == 0 && isASCII: // Unicode ASCII
		return 1
	case platformID == 1 && languageID == 0 && isASCII: // Mac English ASCII
		return 2
	case isASCII:
		return 3
	default:
		return 4
	}
}

var styleTokens = map[string]bool{
	"thin": true, "hairline": true, "extralight": true, "ultralight": true, "light": true,
	"demilight": true, "semilight": true, "book": true, "normal": true, "regular": true,
	"medium": true, "demibold": true, "semibold": true, "bold": true, "extrabold": true,
	"ultrabold": true, "black": true, "heavy": true, "extrablack": true, "ultrablack": true,
	"italic": true, "oblique": true, "condensed": true, "narrow": true, "lightitalic": true,
	"mediumitalic": true, "semibolditalic": true, "bolditalic": true, "w1": true, "w2": true,
	"w3": true, "w4": true, "w5": true, "w6": true, "w7": true, "w8": true, "w9": true,
}

func isStyleSuffixedVariant(candidate string, baseFamilies []string) bool {
	candLower := strings.ToLower(candidate)
	for _, base := range baseFamilies {
		prefix := strings.ToLower(base) + " "
		if !strings.HasPrefix(candLower, prefix) {
			continue
		}
		rest := strings.TrimSpace(candLower[len(prefix):])
		if rest == "" {
			return true
		}
		allStyle := true
		for _, part := range strings.Fields(strings.ReplaceAll(rest, "-", " ")) {
			if !styleTokens[part] {
				allStyle = false
				break
			}
		}
		if allStyle {
			return true
		}
	}
	return false
}

func decodeNameRecordBytes(platformID, encodingID uint16, raw []byte) (string, bool) {
	switch platformID {
	case 0, 3:
		// Platform 0 (Unicode) and Platform 3 (Windows: UTF-16BE for encoding 0, 1, 10)
		if encodingID != 0 && encodingID != 1 && encodingID != 10 && platformID == 3 {
			return "", false
		}
		if len(raw) < 2 {
			return "", false
		}
		n := len(raw) / 2
		u16 := make([]uint16, n)
		for i := 0; i < n; i++ {
			u16[i] = binary.BigEndian.Uint16(raw[i*2 : i*2+2])
		}
		return string(utf16.Decode(u16)), true
	case 1:
		// Platform 1 (Macintosh): encoding 0 is MacRoman / ASCII. Only accept encoding 0 to avoid misdecoding CJK Mac encodings as Latin.
		if encodingID != 0 {
			return "", false
		}
		return decodeMacRoman(raw), true
	default:
		return "", false
	}
}

var macRomanHighTable = [128]rune{
	0x00C4, 0x00C5, 0x00C7, 0x00C9, 0x00D1, 0x00D6, 0x00DC, 0x00E1,
	0x00E0, 0x00E2, 0x00E4, 0x00E3, 0x00E5, 0x00E7, 0x00E9, 0x00E8,
	0x00EA, 0x00EB, 0x00ED, 0x00EC, 0x00EE, 0x00EF, 0x00F1, 0x00F3,
	0x00F2, 0x00F4, 0x00F6, 0x00F5, 0x00FA, 0x00F9, 0x00FB, 0x00FC,
	0x2020, 0x00B0, 0x00A2, 0x00A3, 0x00A7, 0x2022, 0x00B6, 0x00DF,
	0x00AE, 0x00A9, 0x2122, 0x00B4, 0x00A8, 0x2260, 0x00C6, 0x00D8,
	0x221E, 0x00B1, 0x2264, 0x2265, 0x00A5, 0x00B5, 0x2202, 0x2211,
	0x220F, 0x03C0, 0x222B, 0x00AA, 0x00BA, 0x03A9, 0x00E6, 0x00F8,
	0x00BF, 0x00A1, 0x00AC, 0x221A, 0x0192, 0x2248, 0x2206, 0x00AB,
	0x00BB, 0x2026, 0x00A0, 0x00C0, 0x00C3, 0x00D5, 0x0152, 0x0153,
	0x2013, 0x2014, 0x201C, 0x201D, 0x2018, 0x2019, 0x00F7, 0x25CA,
	0x00FF, 0x0178, 0x2044, 0x20AC, 0x2039, 0x203A, 0xFB01, 0xFB02,
	0x2021, 0x00B7, 0x201A, 0x201E, 0x2030, 0x00C2, 0x00CA, 0x00C1,
	0x00CB, 0x00C8, 0x00CD, 0x00CE, 0x00CF, 0x00CC, 0x00D3, 0x00D4,
	0xF8FF, 0x00D2, 0x00DA, 0x00DB, 0x00D9, 0x0131, 0x02C6, 0x02DC,
	0x00AF, 0x02D8, 0x02D9, 0x02DA, 0x00B8, 0x02DD, 0x02DB, 0x02C7,
}

func decodeMacRoman(raw []byte) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, c := range raw {
		if c < 0x80 {
			b.WriteByte(c)
		} else {
			b.WriteRune(macRomanHighTable[c-0x80])
		}
	}
	return b.String()
}

func sanitizeFamilyString(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	lastSpace := true
	runeCount := 0
	for _, r := range raw {
		if r == 0 || r == unicode.ReplacementChar || unicode.IsControl(r) {
			continue
		}
		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
				runeCount++
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
		runeCount++
		if runeCount > maxFamilyRunes {
			return ""
		}
	}
	return strings.TrimSpace(b.String())
}
