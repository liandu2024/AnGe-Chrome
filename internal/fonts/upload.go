package fonts

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// UploadBatch stages files on the destination filesystem. The caller serializes
// Commit with other writers, but can stream and validate separate uploads concurrently.
type UploadBatch struct {
	dir   string
	stage string
	names []string
}

func NewUploadBatch(fontsDir string) (*UploadBatch, error) {
	dir := filepath.Join(fontsDir, CustomSubdir)
	if err := ensureFontSubdir(dir); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(dir, ".upload-*")
	if err != nil {
		return nil, err
	}
	return &UploadBatch{dir: dir, stage: stage}, nil
}

func (b *UploadBatch) Close() error {
	if b.stage == "" {
		return nil
	}
	return os.RemoveAll(b.stage)
}

func (b *UploadBatch) Add(name string, r io.Reader) (CustomFontFile, error) {
	f, err := SaveCustomFont(b.stage, name, r, MaxFontFileBytes)
	if err != nil {
		return CustomFontFile{}, err
	}
	for _, prev := range b.names {
		if prev == f.Filename {
			return CustomFontFile{}, fmt.Errorf("%w: duplicate file %s", ErrInvalidFontFilename, prev)
		}
	}
	b.names = append(b.names, f.Filename)
	return f, nil
}

// Commit keeps replaced files until the inventory and revision are saved.
// On failure roll back in reverse order, retaining backups if restoration fails.
func (b *UploadBatch) Commit(saveRevision func() error) (err error) {
	if err := checkFontSubdir(b.dir); err != nil {
		return err
	}
	type change struct{ dest, backup string }
	var changes []change
	defer func() {
		if err == nil {
			return
		}
		for i := len(changes) - 1; i >= 0; i-- {
			c := changes[i]
			var restoreErr error
			if c.backup != "" {
				restoreErr = os.Rename(c.backup, c.dest)
			} else {
				restoreErr = os.Remove(c.dest)
			}
			if restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore font: %w", restoreErr))
				b.stage = ""
			}
		}
	}()
	for i, name := range b.names {
		dest := filepath.Join(b.dir, name)
		staged := filepath.Join(b.stage, CustomSubdir, name)
		info, statErr := os.Lstat(dest)
		if statErr == nil {
			if !info.Mode().IsRegular() {
				return ErrInvalidFontFilename
			}
			backup := filepath.Join(b.stage, fmt.Sprintf("old-%d", i))
			if err := os.Rename(dest, backup); err != nil {
				return err
			}
			changes = append(changes, change{dest: dest, backup: backup})
		} else if !os.IsNotExist(statErr) {
			return statErr
		}
		if err := os.Rename(staged, dest); err != nil {
			return err
		}
		if info == nil {
			changes = append(changes, change{dest: dest})
		}
	}
	if dir, openErr := os.Open(b.dir); openErr == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return saveRevision()
}
