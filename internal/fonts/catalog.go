package fonts

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	MaxFontFileBytes int64 = 128 << 20 // 128 MiB

	BuiltinSubdir = "builtin"
	CustomSubdir  = "custom"

	DefaultFallbackFamily = "HarmonyOS Sans SC"
)

var (
	ErrInvalidFontFilename = errors.New("invalid or unsupported font filename")
	ErrEmptyFontFile       = errors.New("uploaded font file is empty")
	ErrFontFileTooLarge    = errors.New("uploaded font file exceeds maximum size limit")
	ErrInvalidFontFormat   = errors.New("file is not a valid OpenType/TrueType (.ttf/.otf/.ttc/.otc) font")
	ErrFontNotFound        = errors.New("custom font file not found")
)

var allowedFontExts = map[string]bool{
	".ttf": true,
	".otf": true,
	".ttc": true,
	".otc": true,
}

var baselineFallbacks = []string{
	"HarmonyOS Sans SC",
	"MiSans",
	"Noto Sans CJK SC",
}

var baselineLatinFallbacks = []string{
	"Inter",
	"Liberation Sans",
}

var baselineMonoFallbacks = []string{
	"JetBrains Mono",
	"Liberation Mono",
	"Noto Sans Mono CJK SC",
}

// BuiltinFontSpec defines a commercial-safe open-source built-in font family group.
type BuiltinFontSpec struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Glyph           string   `json:"glyph"`
	Role            string   `json:"role"`
	License         string   `json:"license"`
	DefaultFallback bool     `json:"defaultFallback,omitempty"`
	AlwaysInstalled bool     `json:"alwaysInstalled,omitempty"`
	MatchFamilies   []string `json:"matchFamilies"`
}

// BuiltinFontStatus reports runtime installation status for a BuiltinFontSpec.
type BuiltinFontStatus struct {
	BuiltinFontSpec
	Installed    bool     `json:"installed"`
	MatchedFiles []string `json:"matchedFiles,omitempty"`
}

// FontSourceLink describes an actionable acquisition entry ("url" web page, "path" local OS font folder, or "cmd" Terminal locate command).
type FontSourceLink struct {
	Label     string `json:"label"`
	LabelZhTW string `json:"labelZhTw,omitempty"`
	LabelEn   string `json:"labelEn,omitempty"`
	Kind      string `json:"kind"`
	Target    string `json:"target"`
	OS        string `json:"os,omitempty"`
}

// ProprietaryFontRef defines a reference row for user-supplied proprietary commercial fonts.
type ProprietaryFontRef struct {
	ID             string           `json:"id"`
	Name           string           `json:"name"`
	NameZhTW       string           `json:"nameZhTw"`
	NameEn         string           `json:"nameEn"`
	SuggestedFiles string           `json:"suggestedFiles"`
	SourceHint     string           `json:"sourceHint"`
	SourceHintZhTW string           `json:"sourceHintZhTw"`
	SourceHintEn   string           `json:"sourceHintEn"`
	SourceLinks    []FontSourceLink `json:"sourceLinks,omitempty"`
	MatchFamilies  []string         `json:"matchFamilies"`
}

// ProprietaryFontStatus reports runtime match status against uploaded custom fonts.
type ProprietaryFontStatus struct {
	ProprietaryFontRef
	Uploaded     bool     `json:"uploaded"`
	MatchedFiles []string `json:"matchedFiles,omitempty"`
}

// CustomFontFile describes a validated font file inside <fontsDir>/custom/.
type CustomFontFile struct {
	Filename  string   `json:"filename"`
	SizeBytes int64    `json:"sizeBytes"`
	ModTime   int64    `json:"modTime"`
	Families  []string `json:"families"`
}

// Inventory summarizes the full font directory state for GET /admin/api/fonts.
type Inventory struct {
	FontsDir                string                  `json:"fontsDir"`
	Writable                bool                    `json:"writable"`
	Fingerprint             string                  `json:"fingerprint"`
	BuiltinReadyCount       int                     `json:"builtinReadyCount"`
	BuiltinTotalCount       int                     `json:"builtinTotalCount"`
	CustomFileCount         int                     `json:"customFileCount"`
	Builtin                 []BuiltinFontStatus     `json:"builtin"`
	ProprietaryRefs         []ProprietaryFontStatus `json:"proprietaryRefs"`
	CustomFiles             []CustomFontFile        `json:"customFiles"`
	AvailableFallbacks      []string                `json:"availableFallbacks"`
	AvailableLatinFallbacks []string                `json:"availableLatinFallbacks"`
	AvailableMonoFallbacks  []string                `json:"availableMonoFallbacks"`
}

// BuiltinFontCatalog returns the 6 canonical built-in open-source font groups.
func BuiltinFontCatalog() []BuiltinFontSpec {
	return []BuiltinFontSpec{
		{
			ID:              "harmonyos-sans-sc",
			Name:            "HarmonyOS Sans SC",
			Glyph:           "字",
			Role:            "cjk_sans",
			License:         "free_commercial",
			DefaultFallback: true,
			MatchFamilies:   []string{"HarmonyOS Sans SC", "HarmonyOS Sans"},
		},
		{
			ID:            "misans",
			Name:          "MiSans",
			Glyph:         "米",
			Role:          "cjk_sans",
			License:       "free_commercial",
			MatchFamilies: []string{"MiSans", "MiSans VF"},
		},
		{
			ID:            "noto-serif-cjk-sc",
			Name:          "Noto Serif CJK SC",
			Glyph:         "宋",
			Role:          "cjk_serif",
			License:       "sil_ofl",
			MatchFamilies: []string{"Noto Serif CJK SC", "Noto Serif SC"},
		},
		{
			ID:            "inter",
			Name:          "Inter",
			Glyph:         "Aa",
			Role:          "latin_sans",
			License:       "sil_ofl",
			MatchFamilies: []string{"Inter", "Inter Variable"},
		},
		{
			ID:            "jetbrains-mono",
			Name:          "JetBrains Mono",
			Glyph:         "{}",
			Role:          "latin_mono",
			License:       "sil_ofl",
			MatchFamilies: []string{"JetBrains Mono", "JetBrainsMono"},
		},
		{
			ID:              "system-base",
			Name:            "Noto Sans CJK SC / Liberation / Emoji",
			Glyph:           "基",
			Role:            "image_base",
			License:         "preinstalled",
			AlwaysInstalled: true,
			MatchFamilies:   []string{"Noto Sans CJK SC", "Liberation Sans", "Liberation Mono", "Noto Sans Mono CJK SC", "Noto Color Emoji"},
		},
	}
}

// ProprietaryFontCatalog returns the 8 commercial font reference rows.
func ProprietaryFontCatalog() []ProprietaryFontRef {
	appleFontsURL := "https://" + "developer.apple.com/fonts/"
	return []ProprietaryFontRef{
		{
			ID:             "pingfang-sc",
			Name:           "苹果苹方 · PingFang SC",
			NameZhTW:       "蘋果蘋方 · PingFang SC",
			NameEn:         "Apple PingFang · PingFang SC",
			SuggestedFiles: "PingFang.ttc / PingFangSC-*.otf",
			SourceHint:     "macOS 字体册 / 终端定位",
			SourceHintZhTW: "macOS 字體簿 / 終端機定位",
			SourceHintEn:   "macOS Font Book / Terminal locate",
			SourceLinks: []FontSourceLink{
				{
					Label:     "macOS 终端定位 PingFang.ttc",
					LabelZhTW: "macOS 終端機定位 PingFang.ttc",
					LabelEn:   "macOS Terminal: reveal PingFang.ttc",
					Kind:      "cmd",
					Target:    `open -R "$(find /System/Library/AssetsV2 /System/Library/Fonts -name PingFang.ttc 2>/dev/null | head -n 1)"`,
					OS:        "macos",
				},
			},
			MatchFamilies: []string{"PingFang SC", "PingFangSC", ".PingFang SC"},
		},
		{
			ID:             "hiragino-sans-gb",
			Name:           "冬青黑体 · Hiragino Sans GB",
			NameZhTW:       "冬青黑體 · Hiragino Sans GB",
			NameEn:         "Hiragino Sans GB",
			SuggestedFiles: "Hiragino Sans GB.ttc",
			SourceHint:     "macOS /System/Library/Fonts/",
			SourceHintZhTW: "macOS /System/Library/Fonts/",
			SourceHintEn:   "macOS /System/Library/Fonts/",
			SourceLinks: []FontSourceLink{
				{Label: "macOS /System/Library/Fonts/", Kind: "path", Target: "/System/Library/Fonts/", OS: "macos"},
			},
			MatchFamilies: []string{"Hiragino Sans GB"},
		},
		{
			ID:             "sf-pro",
			Name:           "苹果西文 · SF Pro",
			NameZhTW:       "蘋果西文 · SF Pro",
			NameEn:         "Apple Western · SF Pro",
			SuggestedFiles: "SF-Pro.ttf / SF-Pro-Text-*.otf",
			SourceHint:     "Apple Developer Fonts",
			SourceHintZhTW: "Apple Developer Fonts",
			SourceHintEn:   "Apple Developer Fonts",
			SourceLinks: []FontSourceLink{
				{Label: "Apple Developer Fonts", Kind: "url", Target: appleFontsURL},
			},
			MatchFamilies: []string{"SF Pro", "SF Pro Text", "SF Pro Display", "SF Pro Rounded"},
		},
		{
			ID:             "sf-mono",
			Name:           "苹果等宽 · SF Mono / Menlo",
			NameZhTW:       "蘋果等寬 · SF Mono / Menlo",
			NameEn:         "Apple Monospace · SF Mono / Menlo",
			SuggestedFiles: "SF-Mono-*.otf / SFNSMono.ttf / Menlo.ttc",
			SourceHint:     "Apple Developer Fonts / macOS 系统字体",
			SourceHintZhTW: "Apple Developer Fonts / macOS 系統字體",
			SourceHintEn:   "Apple Developer Fonts / macOS System Fonts",
			SourceLinks: []FontSourceLink{
				{Label: "Apple Developer Fonts", Kind: "url", Target: appleFontsURL},
				{Label: "macOS /System/Library/Fonts/", Kind: "path", Target: "/System/Library/Fonts/", OS: "macos"},
			},
			MatchFamilies: []string{"SF Mono", "SFMono-Regular", ".SF NS Mono", "Menlo", "Monaco", "Consolas"},
		},
		{
			ID:             "microsoft-yahei",
			Name:           "微软雅黑 · Microsoft YaHei",
			NameZhTW:       "微軟雅黑 · Microsoft YaHei",
			NameEn:         "Microsoft YaHei",
			SuggestedFiles: "msyh.ttc / msyhbd.ttc / msyhl.ttc",
			SourceHint:     `Windows C:\Windows\Fonts\`,
			SourceHintZhTW: `Windows C:\Windows\Fonts\`,
			SourceHintEn:   `Windows C:\Windows\Fonts\`,
			SourceLinks: []FontSourceLink{
				{Label: `Windows C:\Windows\Fonts\`, Kind: "path", Target: `C:\Windows\Fonts\`, OS: "windows"},
			},
			MatchFamilies: []string{"Microsoft YaHei", "Microsoft YaHei UI"},
		},
		{
			ID:             "simsun-simhei",
			Name:           "中易宋体 / 黑体 · SimSun / SimHei",
			NameZhTW:       "中易宋體 / 黑體 · SimSun / SimHei",
			NameEn:         "SimSun / SimHei",
			SuggestedFiles: "simsun.ttc / simhei.ttf",
			SourceHint:     `Windows C:\Windows\Fonts\`,
			SourceHintZhTW: `Windows C:\Windows\Fonts\`,
			SourceHintEn:   `Windows C:\Windows\Fonts\`,
			SourceLinks: []FontSourceLink{
				{Label: `Windows C:\Windows\Fonts\`, Kind: "path", Target: `C:\Windows\Fonts\`, OS: "windows"},
			},
			MatchFamilies: []string{"SimSun", "NSimSun", "SimHei"},
		},
		{
			ID:             "songti-kaiti",
			Name:           "华文宋体 / 楷体 · Songti SC / KaiTi",
			NameZhTW:       "華文宋體 / 楷體 · Songti SC / KaiTi",
			NameEn:         "Songti SC / KaiTi",
			SuggestedFiles: "Songti.ttc / Kaiti.ttc / simkai.ttf",
			SourceHint:     "macOS / Windows 系统字体",
			SourceHintZhTW: "macOS / Windows 系統字體",
			SourceHintEn:   "macOS / Windows System Fonts",
			SourceLinks: []FontSourceLink{
				{Label: "macOS /System/Library/Fonts/Supplemental/", Kind: "path", Target: "/System/Library/Fonts/Supplemental/", OS: "macos"},
				{
					Label:     "macOS 终端定位 Kaiti.ttc",
					LabelZhTW: "macOS 終端機定位 Kaiti.ttc",
					LabelEn:   "macOS Terminal: reveal Kaiti.ttc",
					Kind:      "cmd",
					Target:    `open -R "$(find /System/Library/AssetsV2 /System/Library/Fonts -name Kaiti.ttc 2>/dev/null | head -n 1)"`,
					OS:        "macos",
				},
				{Label: `Windows C:\Windows\Fonts\`, Kind: "path", Target: `C:\Windows\Fonts\`, OS: "windows"},
			},
			MatchFamilies: []string{"Songti SC", "Songti TC", "STSong", "KaiTi", "Kaiti SC", "Kaiti TC", "STKaiti"},
		},
		{
			ID:             "segoe-arial",
			Name:           "Windows 常用西文 · Segoe UI / Arial",
			NameZhTW:       "Windows 常用西文 · Segoe UI / Arial",
			NameEn:         "Windows Western · Segoe UI / Arial",
			SuggestedFiles: "segoeui.ttf / arial.ttf",
			SourceHint:     `Windows C:\Windows\Fonts\`,
			SourceHintZhTW: `Windows C:\Windows\Fonts\`,
			SourceHintEn:   `Windows C:\Windows\Fonts\`,
			SourceLinks: []FontSourceLink{
				{Label: `Windows C:\Windows\Fonts\`, Kind: "path", Target: `C:\Windows\Fonts\`, OS: "windows"},
			},
			MatchFamilies: []string{"Segoe UI", "Arial", "Helvetica Neue"},
		},
	}
}

// SanitizeFontFilename strictly validates a single base filename with .ttf/.otf/.ttc/.otc extension,
// rejecting path separators, "..", leading dots, control characters, and XML/shell metacharacters.
func SanitizeFontFilename(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 180 || !utf8.ValidString(s) {
		return "", ErrInvalidFontFilename
	}
	if strings.ContainsAny(s, "/\\") || strings.Contains(s, "..") {
		return "", ErrInvalidFontFilename
	}
	base := filepath.Base(s)
	if base != s || base == "." || base == ".." || strings.HasPrefix(base, ".") {
		return "", ErrInvalidFontFilename
	}
	for _, r := range base {
		if r == 0 || unicode.IsControl(r) || strings.ContainsRune(`<>:"|?*`, r) {
			return "", ErrInvalidFontFilename
		}
	}
	ext := strings.ToLower(filepath.Ext(base))
	if !allowedFontExts[ext] {
		return "", ErrInvalidFontFilename
	}
	stem := strings.TrimSpace(strings.TrimSuffix(base, filepath.Ext(base)))
	if stem == "" {
		return "", ErrInvalidFontFilename
	}
	return base, nil
}

// Managed subdirectories must be real directories. Following a builtin or
// custom symlink could make the two inventories overwrite or prune each other.
func checkFontSubdir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a font directory: %w", path, ErrInvalidFontFilename)
	}
	return nil
}

func ensureFontSubdir(path string) error {
	if err := os.MkdirAll(path, 0o755); err != nil {
		return err
	}
	return checkFontSubdir(path)
}

// SaveCustomFont streams up to maxBytes from r into a temporary file under <fontsDir>/custom/
// using a fixed 32 KiB buffer (preventing gateway memory spikes), validates SFNT/TTC headers and
// extracts real family names via io.ReadSeeker, sets mode 0644, and atomically renames into place.
func SaveCustomFont(fontsDir, rawFilename string, r io.Reader, maxBytes int64) (CustomFontFile, error) {
	if strings.TrimSpace(fontsDir) == "" {
		return CustomFontFile{}, errors.New("fonts directory is not configured")
	}
	if r == nil {
		return CustomFontFile{}, ErrEmptyFontFile
	}
	cleanName, err := SanitizeFontFilename(rawFilename)
	if err != nil {
		return CustomFontFile{}, err
	}
	if maxBytes <= 0 || maxBytes > MaxFontFileBytes {
		maxBytes = MaxFontFileBytes
	}

	customDir := filepath.Join(fontsDir, CustomSubdir)
	if err := ensureFontSubdir(customDir); err != nil {
		return CustomFontFile{}, fmt.Errorf("prepare custom fonts dir: %w", err)
	}
	_ = os.Chmod(customDir, 0o755)

	destPath := filepath.Join(customDir, cleanName)
	if fi, lErr := os.Lstat(destPath); lErr == nil {
		if !fi.Mode().IsRegular() {
			return CustomFontFile{}, ErrInvalidFontFilename
		}
	}

	tmpFile, err := os.CreateTemp(customDir, ".upload-*.tmp")
	if err != nil {
		return CustomFontFile{}, fmt.Errorf("create temp upload file: %w", err)
	}
	tmpPath := tmpFile.Name()
	keepTmp := false
	defer func() {
		if tmpFile != nil {
			_ = tmpFile.Close()
		}
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	buf := make([]byte, 32*1024) // Fixed 32 KiB streaming buffer (mem_limit: 96m safe)
	written, copyErr := io.CopyBuffer(tmpFile, io.LimitReader(r, maxBytes+1), buf)
	if copyErr != nil {
		return CustomFontFile{}, fmt.Errorf("stream font upload: %w", copyErr)
	}
	if written == 0 {
		return CustomFontFile{}, ErrEmptyFontFile
	}
	if written > maxBytes {
		return CustomFontFile{}, ErrFontFileTooLarge
	}

	families, parseErr := ParseFontFamilies(tmpFile)
	if parseErr != nil || len(families) == 0 {
		return CustomFontFile{}, fmt.Errorf("%w: %v", ErrInvalidFontFormat, parseErr)
	}

	if err := tmpFile.Chmod(0o644); err != nil {
		return CustomFontFile{}, fmt.Errorf("chmod font file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		return CustomFontFile{}, fmt.Errorf("fsync font file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		tmpFile = nil
		return CustomFontFile{}, fmt.Errorf("close font file: %w", err)
	}
	tmpFile = nil

	if err := os.Rename(tmpPath, destPath); err != nil {
		return CustomFontFile{}, fmt.Errorf("commit custom font file: %w", err)
	}
	keepTmp = true

	if df, dErr := os.Open(customDir); dErr == nil {
		_ = df.Sync()
		_ = df.Close()
	}

	var modTime int64
	if fi, stErr := os.Stat(destPath); stErr == nil {
		modTime = fi.ModTime().Unix()
	}
	return CustomFontFile{
		Filename:  cleanName,
		SizeBytes: written,
		ModTime:   modTime,
		Families:  families,
	}, nil
}

// DeleteCustomFont safely deletes a regular font file strictly within <fontsDir>/custom/.
func DeleteCustomFont(fontsDir, rawFilename string) error {
	return DeleteCustomFontWithRevision(fontsDir, rawFilename, nil)
}

// DeleteCustomFontWithRevision keeps a recoverable copy on the same filesystem
// until saveRevision succeeds. Serialize with other writers as for UploadBatch.
func DeleteCustomFontWithRevision(fontsDir, rawFilename string, saveRevision func() error) error {
	if strings.TrimSpace(fontsDir) == "" {
		return errors.New("fonts directory is not configured")
	}
	cleanName, err := SanitizeFontFilename(rawFilename)
	if err != nil {
		return err
	}
	customDir := filepath.Clean(filepath.Join(fontsDir, CustomSubdir))
	targetPath := filepath.Join(customDir, cleanName)
	if filepath.Dir(targetPath) != customDir {
		return ErrInvalidFontFilename
	}

	if err := checkFontSubdir(customDir); err != nil {
		if os.IsNotExist(err) {
			return ErrFontNotFound
		}
		return err
	}
	fi, err := os.Lstat(targetPath)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrFontNotFound
		}
		return err
	}
	if !fi.Mode().IsRegular() {
		return ErrInvalidFontFilename
	}
	if saveRevision == nil {
		return os.Remove(targetPath)
	}
	stage, err := os.MkdirTemp(customDir, ".delete-*")
	if err != nil {
		return err
	}
	backup := filepath.Join(stage, "original")
	if err := os.Rename(targetPath, backup); err != nil {
		_ = os.Remove(stage)
		return err
	}
	if err := saveRevision(); err != nil {
		if restoreErr := os.Rename(backup, targetPath); restoreErr != nil {
			// Leave the original available for manual recovery.
			return errors.Join(err, fmt.Errorf("restore font from %s: %w", backup, restoreErr))
		}
		_ = os.Remove(stage)
		return err
	}
	_ = os.Remove(backup)
	_ = os.Remove(stage)
	return nil
}

type scannedFontEntry struct {
	subdir    string
	filename  string
	sizeBytes int64
	modTimeNs int64
	modTime   int64
	families  []string
	coverage  map[string]scriptCoverage
}

func scanFontSubdir(dirPath, subdir string) []scannedFontEntry {
	if err := checkFontSubdir(dirPath); err != nil {
		return nil
	}
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return nil
	}
	var out []scannedFontEntry
	for _, ent := range entries {
		name := ent.Name()
		if clean, sErr := SanitizeFontFilename(name); sErr != nil || clean != name {
			continue
		}
		fullPath := filepath.Join(dirPath, name)
		fi, lErr := os.Lstat(fullPath)
		if lErr != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > MaxFontFileBytes {
			continue
		}
		f, oErr := os.Open(fullPath)
		if oErr != nil {
			continue
		}
		meta, pErr := ParseFontMeta(f)
		_ = f.Close()
		if pErr != nil || len(meta.Families) == 0 {
			continue
		}
		out = append(out, scannedFontEntry{
			subdir:    subdir,
			filename:  name,
			sizeBytes: fi.Size(),
			modTimeNs: fi.ModTime().UnixNano(),
			modTime:   fi.ModTime().Unix(),
			families:  meta.Families,
			coverage:  meta.coverage,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].filename) < strings.ToLower(out[j].filename)
	})
	return out
}

func containsHanRune(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func buildKnownScriptSets(builtinSpecs []BuiltinFontSpec, propSpecs []ProprietaryFontRef) (knownCJK, knownLatin, knownMono map[string]bool) {
	knownCJK = make(map[string]bool)
	knownLatin = make(map[string]bool)
	knownMono = make(map[string]bool)
	for _, fam := range baselineFallbacks {
		knownCJK[strings.ToLower(strings.TrimSpace(fam))] = true
	}
	for _, fam := range baselineLatinFallbacks {
		knownLatin[strings.ToLower(strings.TrimSpace(fam))] = true
	}
	for _, fam := range baselineMonoFallbacks {
		knownMono[strings.ToLower(strings.TrimSpace(fam))] = true
	}
	for _, spec := range builtinSpecs {
		switch spec.Role {
		case "cjk_sans", "cjk_serif":
			for _, mf := range spec.MatchFamilies {
				knownCJK[strings.ToLower(strings.TrimSpace(mf))] = true
			}
		case "latin_sans":
			for _, mf := range spec.MatchFamilies {
				knownLatin[strings.ToLower(strings.TrimSpace(mf))] = true
			}
		case "latin_mono":
			for _, mf := range spec.MatchFamilies {
				knownMono[strings.ToLower(strings.TrimSpace(mf))] = true
			}
		}
	}
	for _, spec := range propSpecs {
		for _, mf := range spec.MatchFamilies {
			key := strings.ToLower(strings.TrimSpace(mf))
			switch spec.ID {
			case "sf-mono":
				knownMono[key] = true
			case "sf-pro", "segoe-arial":
				knownLatin[key] = true
			default:
				knownCJK[key] = true
			}
		}
	}
	return knownCJK, knownLatin, knownMono
}

func isMonoFontFamily(fam string, coverage scriptCoverage, knownCJK, knownLatin, knownMono map[string]bool) bool {
	lower := strings.ToLower(strings.TrimSpace(fam))
	if lower == "" {
		return false
	}
	if knownMono[lower] {
		return true
	}
	if knownCJK[lower] || knownLatin[lower] {
		return false
	}
	return coverage.mono
}

func isPureLatinFontFamily(fam string, coverage scriptCoverage, knownCJK, knownLatin map[string]bool) bool {
	lower := strings.ToLower(strings.TrimSpace(fam))
	if lower == "" {
		return false
	}
	if knownCJK[lower] || containsHanRune(fam) {
		return false
	}
	if knownLatin[lower] {
		return true
	}
	return coverage.latin && !coverage.cjk
}

// Match the runtime settings limit without truncating a real family name.
// Longer names still belong in CustomFiles for inspection and deletion.
func selectableFallback(name string) bool {
	return name != "" && !strings.HasPrefix(name, ".") && utf8.RuneCountInString(name) <= 80 && !strings.ContainsAny(name, `<>&"'`)
}

func probeCustomDirWritable(fontsDir string) bool {
	if strings.TrimSpace(fontsDir) == "" {
		return false
	}
	customDir := filepath.Join(fontsDir, CustomSubdir)
	if err := ensureFontSubdir(customDir); err != nil {
		return false
	}
	f, err := os.CreateTemp(customDir, ".probe-*.tmp")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

// ScanInventory inspects <fontsDir>/builtin and <fontsDir>/custom, parsing OpenType/TTC headers
// and assembling built-in statuses, proprietary match statuses, custom files, and fallback options.
func ScanInventory(fontsDir string) Inventory {
	cleanDir := strings.TrimSpace(fontsDir)
	builtinSpecs := BuiltinFontCatalog()
	propSpecs := ProprietaryFontCatalog()

	var builtinEntries, customEntries []scannedFontEntry
	writable := false
	if cleanDir != "" {
		writable = probeCustomDirWritable(cleanDir)
		_ = os.MkdirAll(filepath.Join(cleanDir, BuiltinSubdir), 0o755)
		builtinEntries = scanFontSubdir(filepath.Join(cleanDir, BuiltinSubdir), BuiltinSubdir)
		customEntries = scanFontSubdir(filepath.Join(cleanDir, CustomSubdir), CustomSubdir)
	}

	builtinFamilyFiles := make(map[string][]string)
	for _, e := range builtinEntries {
		for _, fam := range e.families {
			k := strings.ToLower(fam)
			builtinFamilyFiles[k] = appendUniqueStr(builtinFamilyFiles[k], e.filename)
		}
	}

	customFamilyFiles := make(map[string][]string)
	for _, e := range customEntries {
		for _, fam := range e.families {
			k := strings.ToLower(fam)
			customFamilyFiles[k] = appendUniqueStr(customFamilyFiles[k], e.filename)
		}
	}

	builtinStatuses := make([]BuiltinFontStatus, 0, len(builtinSpecs))
	readyCount := 0
	for _, spec := range builtinSpecs {
		st := BuiltinFontStatus{BuiltinFontSpec: spec}
		if spec.AlwaysInstalled {
			st.Installed = true
		} else {
			for _, mf := range spec.MatchFamilies {
				for _, fn := range builtinFamilyFiles[strings.ToLower(mf)] {
					st.MatchedFiles = appendUniqueStr(st.MatchedFiles, fn)
				}
			}
			st.Installed = len(st.MatchedFiles) > 0
		}
		if st.Installed {
			readyCount++
		}
		builtinStatuses = append(builtinStatuses, st)
	}

	propStatuses := make([]ProprietaryFontStatus, 0, len(propSpecs))
	for _, spec := range propSpecs {
		st := ProprietaryFontStatus{ProprietaryFontRef: spec}
		for _, mf := range spec.MatchFamilies {
			for _, fn := range customFamilyFiles[strings.ToLower(mf)] {
				st.MatchedFiles = appendUniqueStr(st.MatchedFiles, fn)
			}
		}
		st.Uploaded = len(st.MatchedFiles) > 0
		propStatuses = append(propStatuses, st)
	}

	customFiles := make([]CustomFontFile, 0, len(customEntries))
	for _, e := range customEntries {
		customFiles = append(customFiles, CustomFontFile{
			Filename:  e.filename,
			SizeBytes: e.sizeBytes,
			ModTime:   e.modTime,
			Families:  append([]string(nil), e.families...),
		})
	}

	knownCJK, knownLatin, knownMono := buildKnownScriptSets(builtinSpecs, propSpecs)
	// Different weights or subsets of the same family can live in separate
	// files. Use their combined coverage so a family appears in only one list.
	coverage := make(map[string]scriptCoverage)
	for _, list := range [][]scannedFontEntry{builtinEntries, customEntries} {
		for _, e := range list {
			for key, scripts := range e.coverage {
				coverage[key] = coverage[key].union(scripts)
			}
		}
	}

	fallbacks := make([]string, 0, len(baselineFallbacks)+len(customEntries)*2)
	seenFallback := make(map[string]bool)
	addFallback := func(fam string) {
		trimmed := strings.TrimSpace(fam)
		if !selectableFallback(trimmed) {
			return
		}
		k := strings.ToLower(trimmed)
		if !seenFallback[k] {
			seenFallback[k] = true
			fallbacks = append(fallbacks, trimmed)
		}
	}

	latinFallbacks := make([]string, 0, len(baselineLatinFallbacks)+len(customEntries)*2)
	seenLatinFallback := make(map[string]bool)
	addLatinFallback := func(fam string) {
		trimmed := strings.TrimSpace(fam)
		if !selectableFallback(trimmed) {
			return
		}
		k := strings.ToLower(trimmed)
		// Built-in InterVariable.ttf declares "Inter Variable"; deduplicate under canonical "Inter".
		if k == "inter variable" && seenLatinFallback["inter"] {
			return
		}
		if !seenLatinFallback[k] {
			seenLatinFallback[k] = true
			latinFallbacks = append(latinFallbacks, trimmed)
		}
	}

	monoFallbacks := make([]string, 0, len(baselineMonoFallbacks)+len(customEntries)*2)
	seenMonoFallback := make(map[string]bool)
	addMonoFallback := func(fam string) {
		trimmed := strings.TrimSpace(fam)
		if !selectableFallback(trimmed) {
			return
		}
		k := strings.ToLower(trimmed)
		if k == "jetbrainsmono" && seenMonoFallback["jetbrains mono"] {
			return
		}
		if !seenMonoFallback[k] {
			seenMonoFallback[k] = true
			monoFallbacks = append(monoFallbacks, trimmed)
		}
	}

	for _, base := range baselineFallbacks {
		addFallback(base)
	}
	for _, base := range baselineLatinFallbacks {
		addLatinFallback(base)
	}
	for _, base := range baselineMonoFallbacks {
		addMonoFallback(base)
	}
	for _, list := range [][]scannedFontEntry{builtinEntries, customEntries} {
		for _, e := range list {
			for _, fam := range e.families {
				cov := coverage[strings.ToLower(fam)]
				if isMonoFontFamily(fam, cov, knownCJK, knownLatin, knownMono) {
					addMonoFallback(fam)
				} else if isPureLatinFontFamily(fam, cov, knownCJK, knownLatin) {
					addLatinFallback(fam)
				} else {
					addFallback(fam)
				}
			}
		}
	}

	h := sha256.New()
	for _, list := range [][]scannedFontEntry{builtinEntries, customEntries} {
		for _, e := range list {
			h.Write([]byte(e.subdir))
			h.Write([]byte{0})
			h.Write([]byte(e.filename))
			h.Write([]byte{0})
			h.Write([]byte(strconv.FormatInt(e.sizeBytes, 10)))
			h.Write([]byte{0})
			h.Write([]byte(strconv.FormatInt(e.modTimeNs, 10)))
			h.Write([]byte{'\n'})
		}
	}
	fp := hex.EncodeToString(h.Sum(nil))[:16]

	return Inventory{
		FontsDir:                cleanDir,
		Writable:                writable,
		Fingerprint:             fp,
		BuiltinReadyCount:       readyCount,
		BuiltinTotalCount:       len(builtinStatuses),
		CustomFileCount:         len(customFiles),
		Builtin:                 builtinStatuses,
		ProprietaryRefs:         propStatuses,
		CustomFiles:             customFiles,
		AvailableFallbacks:      fallbacks,
		AvailableLatinFallbacks: latinFallbacks,
		AvailableMonoFallbacks:  monoFallbacks,
	}
}

func appendUniqueStr(slice []string, item string) []string {
	for _, existing := range slice {
		if existing == item {
			return slice
		}
	}
	return append(slice, item)
}
