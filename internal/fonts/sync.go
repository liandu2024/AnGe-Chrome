package fonts

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DefaultBundledFontsDir is the read-only path inside the official scratch container image
// where pre-bundled commercial-safe open-source fonts reside.
const DefaultBundledFontsDir = "/builtin-fonts"

// SyncResult reports file counts handled by SyncBundledBuiltinFonts on gateway startup.
type SyncResult struct {
	Copied  int
	Skipped int
	Pruned  int
}

type bundledFontCandidate struct {
	name string
	path string
	size int64
}

// SyncBundledBuiltinFonts synchronizes pre-bundled open-source font files from bundledDir
// into <fontsDir>/builtin using a fixed 32 KiB streaming buffer (safe under mem_limit: 96m).
//
// Invariants:
//   - Missing or empty bundledDir (e.g. local go run / unit tests) returns (SyncResult{}, nil).
//   - Existing regular files with identical byte size and SHA-256 are skipped with zero writes
//     (succeeding even when the destination directory is mounted read-only).
//   - Changed or missing files are streamed into a same-directory temp file, chmod 0644,
//     fsynced, and atomically renamed into <fontsDir>/builtin/.
//   - Retired font files in <fontsDir>/builtin/ that are no longer present in bundledDir are pruned.
//   - <fontsDir>/custom/ is strictly never read, modified, or touched.
func SyncBundledBuiltinFonts(bundledDir, fontsDir string) (SyncResult, error) {
	cleanBundled := strings.TrimSpace(bundledDir)
	cleanFonts := strings.TrimSpace(fontsDir)
	if cleanBundled == "" || cleanFonts == "" {
		return SyncResult{}, nil
	}

	entries, err := os.ReadDir(cleanBundled)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return SyncResult{}, nil
		}
		return SyncResult{}, fmt.Errorf("read bundled fonts dir %s: %w", cleanBundled, err)
	}

	candidates := make([]bundledFontCandidate, 0, len(entries))
	bundledSet := make(map[string]bool, len(entries))
	for _, ent := range entries {
		rawName := ent.Name()
		cleanName, sErr := SanitizeFontFilename(rawName)
		if sErr != nil || cleanName != rawName {
			continue
		}
		srcPath := filepath.Join(cleanBundled, cleanName)
		fi, lErr := os.Lstat(srcPath)
		if lErr != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > MaxFontFileBytes {
			continue
		}
		candidates = append(candidates, bundledFontCandidate{
			name: cleanName,
			path: srcPath,
			size: fi.Size(),
		})
		bundledSet[cleanName] = true
	}

	if len(candidates) == 0 {
		return SyncResult{}, nil
	}

	sort.Slice(candidates, func(i, j int) bool {
		return strings.ToLower(candidates[i].name) < strings.ToLower(candidates[j].name)
	})

	destBuiltinDir := filepath.Join(cleanFonts, BuiltinSubdir)
	if err := checkFontSubdir(destBuiltinDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return SyncResult{}, err
	}
	if filepath.Clean(cleanBundled) == filepath.Clean(destBuiltinDir) {
		return SyncResult{Skipped: len(candidates)}, nil
	}

	buf := make([]byte, 32*1024) // Fixed 32 KiB buffer (zero large heap allocations)
	var res SyncResult
	dirEnsured := false

	for _, c := range candidates {
		destPath := filepath.Join(destBuiltinDir, c.name)
		dstInfo, dstErr := os.Lstat(destPath)
		if dstErr == nil {
			if !dstInfo.Mode().IsRegular() {
				return res, fmt.Errorf("destination builtin font path %s is not a regular file", destPath)
			}
			if dstInfo.Size() == c.size {
				srcSum, srcHashErr := fileSHA256Streaming(c.path, buf)
				dstSum, dstHashErr := fileSHA256Streaming(destPath, buf)
				if srcHashErr == nil && dstHashErr == nil && srcSum == dstSum {
					res.Skipped++
					continue
				}
			}
		} else if !errors.Is(dstErr, os.ErrNotExist) {
			return res, fmt.Errorf("stat destination builtin font %s: %w", destPath, dstErr)
		}

		if !dirEnsured {
			if mkErr := ensureFontSubdir(destBuiltinDir); mkErr != nil {
				return res, fmt.Errorf("prepare builtin fonts dir %s: %w", destBuiltinDir, mkErr)
			}
			_ = os.Chmod(destBuiltinDir, 0o755)
			dirEnsured = true
		}

		if cpErr := copyBundledFontAtomically(c.path, c.size, destBuiltinDir, destPath, buf); cpErr != nil {
			return res, cpErr
		}
		res.Copied++
	}

	destEntries, err := os.ReadDir(destBuiltinDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, nil
		}
		return res, fmt.Errorf("read builtin fonts dir %s: %w", destBuiltinDir, err)
	}

	for _, ent := range destEntries {
		name := ent.Name()
		if bundledSet[name] {
			continue
		}
		if _, sErr := SanitizeFontFilename(name); sErr != nil {
			continue
		}
		stalePath := filepath.Join(destBuiltinDir, name)
		fi, lErr := os.Lstat(stalePath)
		if lErr != nil || !fi.Mode().IsRegular() {
			continue
		}
		if rmErr := os.Remove(stalePath); rmErr != nil {
			return res, fmt.Errorf("prune retired builtin font %s: %w", stalePath, rmErr)
		}
		res.Pruned++
	}

	if res.Copied > 0 || res.Pruned > 0 {
		if df, dErr := os.Open(destBuiltinDir); dErr == nil {
			_ = df.Sync()
			_ = df.Close()
		}
	}

	return res, nil
}

func fileSHA256Streaming(path string, buf []byte) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	f, err := os.Open(path)
	if err != nil {
		return zero, err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return zero, err
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

func copyBundledFontAtomically(srcPath string, expectedSize int64, destDir, destPath string, buf []byte) error {
	srcFile, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open bundled font %s: %w", srcPath, err)
	}
	defer srcFile.Close()

	tmpFile, err := os.CreateTemp(destDir, ".sync-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp builtin font in %s: %w", destDir, err)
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

	written, copyErr := io.CopyBuffer(tmpFile, io.LimitReader(srcFile, MaxFontFileBytes+1), buf)
	if copyErr != nil {
		return fmt.Errorf("stream bundled font %s: %w", srcPath, copyErr)
	}
	if written <= 0 || written > MaxFontFileBytes || (expectedSize > 0 && written != expectedSize) {
		return fmt.Errorf("unexpected bundled font byte count for %s: wrote %d, want %d", srcPath, written, expectedSize)
	}

	if err := tmpFile.Chmod(0o644); err != nil {
		return fmt.Errorf("chmod builtin font %s: %w", destPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		return fmt.Errorf("fsync builtin font %s: %w", destPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		tmpFile = nil
		return fmt.Errorf("close builtin font %s: %w", destPath, err)
	}
	tmpFile = nil

	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("commit builtin font %s: %w", destPath, err)
	}
	keepTmp = true
	return nil
}
