package pty

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// maxHolderDirRecords bounds the dirs kept in a holder dir record.
const maxHolderDirRecords = 32

// RecordHolderDir notes dir in the record file at path, so a later agentd
// whose holder dir setting changed still finds holders started here. It
// returns the other recorded dirs that still exist: pass them as
// PTYConfig.PreviousHolderDirs. Dirs that no longer exist are dropped from
// the record. An unreadable record is replaced; the error is returned with
// whatever dirs could be recovered (none).
func RecordHolderDir(path, dir string) ([]string, error) {
	dir = filepath.Clean(dir)
	var recorded []string
	var readErr error
	if f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0); err == nil {
		readErr = json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&recorded)
		_ = f.Close()
		if readErr != nil {
			recorded = nil
			readErr = fmt.Errorf("pty holder: read %s: %w", path, readErr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		readErr = fmt.Errorf("pty holder: open %s: %w", path, err)
	}

	var previous []string
	seen := map[string]bool{dir: true}
	for _, d := range recorded {
		if d == "" || !filepath.IsAbs(d) {
			continue
		}
		d = filepath.Clean(d)
		if seen[d] {
			continue
		}
		seen[d] = true
		if fi, err := os.Lstat(d); err == nil && fi.IsDir() {
			previous = append(previous, d)
		}
	}
	if len(previous) > maxHolderDirRecords-1 {
		previous = previous[len(previous)-(maxHolderDirRecords-1):]
	}

	data, err := json.Marshal(append(append([]string(nil), previous...), dir))
	if err != nil {
		return previous, err
	}
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return previous, errors.Join(readErr, fmt.Errorf("pty holder: write %s: %w", tmp, err))
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return previous, errors.Join(readErr, fmt.Errorf("pty holder: write %s: %w", path, err))
	}
	return previous, readErr
}
