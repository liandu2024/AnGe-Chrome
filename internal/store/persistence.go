package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// readStartupFile tolerates a brief partial write on a filesystem without
// hard links. Corrupt files still go through the normal parser after 155 ms.
func readStartupFile(path string, complete func([]byte) bool) ([]byte, error) {
	for delay := 5 * time.Millisecond; ; delay *= 2 {
		data, err := os.ReadFile(path)
		if err != nil || complete(data) || delay > 80*time.Millisecond {
			return data, err
		}
		time.Sleep(delay)
	}
}

func writeSyncClose(f *os.File, data []byte) error {
	_, err := f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// publishInitialFile never overwrites a winner from another gateway process.
// Some shared filesystems lack hard links. O_EXCL preserves exclusive creation
// on those mounts, and readStartupFile handles any concurrent short reads.
func publishInitialFile(temp, path string, data []byte, link func(string, string) error) error {
	if err := link(temp, path); err == nil || errors.Is(err, os.ErrExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	original, _ := f.Stat()
	if err := writeSyncClose(f, data); err != nil {
		if current, statErr := os.Lstat(path); statErr == nil && original != nil && os.SameFile(current, original) {
			_ = os.Remove(path)
		}
		return err
	}
	return nil
}

// writeStoreFile stages both seal.key and state.json privately in their target
// directory. Only an ordinary state update may replace an existing file.
func writeStoreFile(path string, data []byte, initial bool) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp.*")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", path, err)
	}
	defer os.Remove(f.Name())
	if err := writeSyncClose(f, data); err != nil {
		return fmt.Errorf("write temp file for %s: %w", path, err)
	}
	if initial {
		err = publishInitialFile(f.Name(), path, data, os.Link)
	} else {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		return fmt.Errorf("publish %s: %w", path, err)
	}
	syncDirBestEffort(dir)
	return nil
}
