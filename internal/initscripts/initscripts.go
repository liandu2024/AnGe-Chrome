package initscripts

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	CleanChromeLocksName = "10-clean-chrome-locks.sh"
	ChromeKeepaliveName  = "20-chrome-keepalive.sh"
)

//go:embed 10-clean-chrome-locks.sh 20-chrome-keepalive.sh
var embeddedFS embed.FS

var (
	hashOnce     sync.Once
	combinedHash string
)

// ScriptNames returns the canonical ordered list of embedded container custom-init scripts.
func ScriptNames() []string {
	return []string{
		CleanChromeLocksName,
		ChromeKeepaliveName,
	}
}

// ReadEmbedded returns the raw bytes of an embedded init script by filename.
func ReadEmbedded(name string) ([]byte, error) {
	return embeddedFS.ReadFile(name)
}

// CombinedHash returns a deterministic 12-char SHA-256 hex fingerprint across all embedded init scripts.
func CombinedHash() string {
	hashOnce.Do(func() {
		h := sha256.New()
		for _, name := range ScriptNames() {
			data, _ := embeddedFS.ReadFile(name)
			_, _ = h.Write([]byte(name))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write(data)
			_, _ = h.Write([]byte{0})
		}
		sum := h.Sum(nil)
		combinedHash = hex.EncodeToString(sum)[:12]
	})
	return combinedHash
}

// SyncToDir atomically synchronizes all embedded init scripts into dir with mode 0755,
// writing only when a target file is missing, differs in SHA-256 content, or lacks 0755 mode.
func SyncToDir(dir string) (hash string, changed bool, err error) {
	cleanDir := strings.TrimSpace(dir)
	if cleanDir == "" {
		return "", false, errors.New("initscripts target directory must not be empty")
	}
	if err := os.MkdirAll(cleanDir, 0o755); err != nil {
		return "", false, fmt.Errorf("create initscripts dir %q: %w", cleanDir, err)
	}
	_ = os.Chmod(cleanDir, 0o755)

	for _, name := range ScriptNames() {
		want, rErr := embeddedFS.ReadFile(name)
		if rErr != nil {
			return "", changed, fmt.Errorf("read embedded %s: %w", name, rErr)
		}
		dstPath := filepath.Join(cleanDir, name)
		needWrite := true

		if fi, stErr := os.Lstat(dstPath); stErr == nil && fi.Mode().IsRegular() && fi.Size() == int64(len(want)) {
			if got, fErr := os.ReadFile(dstPath); fErr == nil && bytes.Equal(got, want) {
				needWrite = false
				if fi.Mode().Perm() != 0o755 {
					if cErr := os.Chmod(dstPath, 0o755); cErr != nil {
						return "", changed, fmt.Errorf("chmod %s: %w", dstPath, cErr)
					}
					changed = true
				}
			}
		}

		if !needWrite {
			continue
		}

		tmpFile, tErr := os.CreateTemp(cleanDir, "."+name+".*.tmp")
		if tErr != nil {
			return "", changed, fmt.Errorf("create temp file for %s: %w", name, tErr)
		}
		tmpPath := tmpFile.Name()
		writeOK := false
		func() {
			defer func() {
				if tmpFile != nil {
					_ = tmpFile.Close()
				}
				if !writeOK {
					_ = os.Remove(tmpPath)
				}
			}()
			if _, wErr := tmpFile.Write(want); wErr != nil {
				err = fmt.Errorf("write temp %s: %w", name, wErr)
				return
			}
			if cErr := tmpFile.Chmod(0o755); cErr != nil {
				err = fmt.Errorf("chmod temp %s: %w", name, cErr)
				return
			}
			if sErr := tmpFile.Sync(); sErr != nil {
				err = fmt.Errorf("sync temp %s: %w", name, sErr)
				return
			}
			if clErr := tmpFile.Close(); clErr != nil {
				tmpFile = nil
				err = fmt.Errorf("close temp %s: %w", name, clErr)
				return
			}
			tmpFile = nil
			if rnErr := os.Rename(tmpPath, dstPath); rnErr != nil {
				err = fmt.Errorf("rename %s into place: %w", name, rnErr)
				return
			}
			writeOK = true
		}()
		if err != nil {
			return "", changed, err
		}
		changed = true
	}

	return CombinedHash(), changed, nil
}
