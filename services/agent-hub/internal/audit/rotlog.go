package audit

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"sync"
	"time"
)

// Default retention per log: rotate the current file once it would exceed
// DefaultMaxBytes, keeping DefaultMaxFiles rotated files (path.1 newest ..
// path.N oldest).
const (
	DefaultMaxBytes int64 = 16 << 20
	DefaultMaxFiles       = 4
)

// maxPending caps the in-flight attempted records carried across rotations,
// so attempted records whose outcome was never written cannot grow it without
// bound. A variable so tests can shrink it.
var maxPending = 1024

// rotateRetryDelay is how long an append waits after a failed rotation before
// trying again, so a persistent failure does not cost syscalls and an error
// log on every record. A variable so tests can shrink it.
var rotateRetryDelay = time.Minute

// maxPruneFiles bounds the scan for stale rotated files beyond maxFiles.
const maxPruneFiles = 1000

// listChunkBytes is the read size when scanning a log backwards, and
// maxListScanBytes bounds how much of one log's tail a List call reads:
// records older than that are not returned. Variables so tests can shrink
// them.
var (
	listChunkBytes         = 64 << 10
	maxListScanBytes int64 = 64 << 20
)

// logFile is one size-capped, append-only JSONL file set: the current file at
// path and rotated files path.1 (newest) .. path.N (oldest). When an append
// would push the current file past maxBytes, path.i is renamed to path.i+1
// (the rename onto path.N replaces the oldest file), the current file becomes
// path.1 and a fresh file is started.
type logFile struct {
	mu       sync.Mutex
	path     string
	f        *os.File // nil after a failed rotation; reopened on next append
	closed   bool
	size     int64
	maxBytes int64 // 0 disables rotation
	maxFiles int
	// carried is the number of bytes of pending lines at the head of the
	// current file. A file holding nothing more is not rotated again:
	// rotating it would only re-carry the same lines.
	carried int64
	// rotateRetryAt suppresses rotation attempts after a failure.
	rotateRetryAt time.Time

	// pending holds the encoded (carried-form) lines of attempted records
	// with no terminal record yet. They are re-written at the head of every
	// fresh file, so an in-flight change's attempted record is never rotated
	// away before its outcome is recorded. Bounded by maxPending entries and
	// maxBytes/4 bytes (oldest evicted first).
	pending      map[string]pendingLine
	pendingSeq   uint64
	pendingBytes int64
}

type pendingLine struct {
	seq  uint64
	line []byte
}

// openLog prepares and opens a log: existing rotated files are tightened to
// mode 0600, rotated files beyond maxFiles are removed, and the current file
// is opened for append.
func openLog(path string, maxBytes int64, maxFiles int) (*logFile, error) {
	l := &logFile{path: path, maxBytes: maxBytes, maxFiles: maxFiles, pending: map[string]pendingLine{}}
	if err := l.tightenRotated(); err != nil {
		return nil, err
	}
	l.pruneBeyondMaxFiles()
	if err := l.openCurrent(); err != nil {
		return nil, err
	}
	return l, nil
}

// rotatedPath returns the path of the i-th rotated file (1 = newest).
func (l *logFile) rotatedPath(i int) string { return fmt.Sprintf("%s.%d", l.path, i) }

// openCurrent opens the current file for append (mode 0600) and records its
// size. Caller holds mu (or has exclusive access).
func (l *logFile) openCurrent() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open audit file: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return fmt.Errorf("chmod audit file: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return fmt.Errorf("stat audit file: %w", err)
	}
	l.f, l.size, l.carried = f, fi.Size(), 0
	return nil
}

// tightenRotated sets existing rotated files to mode 0600, as openCurrent
// does for the current file. Missing files, symlinks (not followed) and other
// non-regular entries are skipped.
func (l *logFile) tightenRotated() error {
	for i := 1; i <= l.maxFiles; i++ {
		fi, err := os.Lstat(l.rotatedPath(i))
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() == 0o600 {
			continue
		}
		if err := os.Chmod(l.rotatedPath(i), 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("chmod rotated audit file: %w", err)
		}
	}
	return nil
}

// pruneBeyondMaxFiles removes rotated files numbered above maxFiles, left
// behind when max_files was lowered: they would otherwise never be read or
// removed. Only regular files are removed (a symlink is not followed). The
// scan stops at the first missing number.
func (l *logFile) pruneBeyondMaxFiles() {
	if l.maxBytes == 0 {
		return // rotation disabled: path.N files are not ours to manage
	}
	for i := l.maxFiles + 1; i <= l.maxFiles+maxPruneFiles; i++ {
		p := l.rotatedPath(i)
		fi, err := os.Lstat(p)
		if err != nil {
			return
		}
		if !fi.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(p); err != nil {
			slog.Warn("failed to remove audit file beyond max_files", "path", p, "error", err)
			continue
		}
		slog.Info("removed audit file beyond max_files", "path", p, "max_files", l.maxFiles)
	}
}

// rotate shifts path.i to path.i+1, renames the current file to path.1, opens
// a fresh current file and re-writes the pending attempted records into it.
// No file is removed separately: each rename atomically replaces its target,
// so only the rename onto path.N drops data (the oldest file), and a failed
// rename never loses a file that should have been kept. Caller holds mu. On
// error l.f may be nil; the next append retries opening the current file.
func (l *logFile) rotate() error {
	// Every record was synced after its write, so a Close error loses
	// nothing; the handle is unusable either way.
	if err := l.f.Close(); err != nil {
		slog.Warn("closing audit file for rotation", "path", l.path, "error", err)
	}
	l.f = nil
	for i := l.maxFiles - 1; i >= 1; i-- {
		if err := os.Rename(l.rotatedPath(i), l.rotatedPath(i+1)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("shift audit file: %w", err)
		}
	}
	if err := os.Rename(l.path, l.rotatedPath(1)); err != nil {
		return fmt.Errorf("rotate audit file: %w", err)
	}
	if err := l.openCurrent(); err != nil {
		return err
	}
	if len(l.pending) == 0 {
		return nil
	}
	lines := make([]pendingLine, 0, len(l.pending))
	for _, p := range l.pending {
		lines = append(lines, p)
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].seq < lines[j].seq })
	var buf []byte
	for _, p := range lines {
		buf = append(buf, p.line...)
	}
	if _, err := l.f.Write(buf); err != nil {
		// Drop a partial write so the next record does not land on a torn
		// line. The carried records are still in path.1.
		if terr := l.f.Truncate(0); terr != nil {
			l.f.Close()
			l.f = nil
		}
		l.size = 0
		return fmt.Errorf("carry in-flight audit records: %w", err)
	}
	l.size += int64(len(buf))
	l.carried = l.size
	return nil
}

func (l *logFile) close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// append writes line and syncs it, rotating first if it would push the
// current file past the cap. For an attempted record, carriedLine (its
// carried form) is pinned once the write is durable; any other outcome
// releases the pinned attempted record with the same id.
func (l *logFile) append(line []byte, id, outcome string, carriedLine []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return errors.New("audit store is closed")
	}
	if l.f == nil {
		if err := l.openCurrent(); err != nil {
			return err
		}
	}
	// A file holding only carried lines is not rotated: that would just
	// re-carry them and push real history out.
	if l.maxBytes > 0 && l.size > l.carried && l.size+int64(len(line)) > l.maxBytes && !time.Now().Before(l.rotateRetryAt) {
		if err := l.rotate(); err != nil {
			// Keep auditing even if rotation failed: losing a record is
			// worse than overshooting the cap.
			slog.Error("failed to rotate audit file", "path", l.path, "error", err, "retry_in", rotateRetryDelay)
			l.rotateRetryAt = time.Now().Add(rotateRetryDelay)
			if l.f == nil {
				if err := l.openCurrent(); err != nil {
					return err
				}
			}
		}
	}
	if _, err := l.f.Write(line); err != nil {
		return fmt.Errorf("write audit record: %w", err)
	}
	l.size += int64(len(line))
	if err := l.f.Sync(); err != nil {
		return fmt.Errorf("sync audit record: %w", err)
	}
	// Only once the record is durable: an attempted record becomes pinned,
	// and an outcome releases its attempted record (which is now in the
	// same file or an older one, next to or before the outcome).
	if outcome == OutcomeAttempted {
		l.addPending(id, carriedLine)
	} else {
		l.removePending(id)
	}
	return nil
}

func (l *logFile) removePending(id string) {
	if p, ok := l.pending[id]; ok {
		l.pendingBytes -= int64(len(p.line))
		delete(l.pending, id)
	}
}

// addPending records an in-flight attempted line, evicting the oldest
// entries while the set exceeds maxPending entries or a quarter of maxBytes.
// Caller holds mu.
func (l *logFile) addPending(id string, line []byte) {
	l.removePending(id)
	l.pendingSeq++
	l.pending[id] = pendingLine{seq: l.pendingSeq, line: line}
	l.pendingBytes += int64(len(line))
	for len(l.pending) > maxPending || (l.maxBytes > 0 && l.pendingBytes > l.maxBytes/4 && len(l.pending) > 1) {
		oldest, oldestSeq := "", uint64(0)
		for k, p := range l.pending {
			if oldest == "" || p.seq < oldestSeq {
				oldest, oldestSeq = k, p.seq
			}
		}
		l.removePending(oldest)
	}
}

// list returns up to limit most recent records of this log, oldest first,
// optionally filtered by agent name. See Store.List for the semantics; it
// does not take mu.
func (l *logFile) list(agent string, limit int) ([]Record, error) {
	type openFile struct {
		f  *os.File
		fi os.FileInfo
	}
	var files []openFile
	defer func() {
		for _, of := range files {
			of.f.Close()
		}
	}()
	paths := []string{l.path}
	for i := 1; i <= l.maxFiles; i++ {
		paths = append(paths, l.rotatedPath(i))
	}
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			// The current file is briefly missing mid-rotation; rotated
			// files may not exist yet.
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("open audit file: %w", err)
		}
		fi, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("stat audit file: %w", err)
		}
		dup := !fi.Mode().IsRegular() // e.g. a directory squatting on path.N
		for _, of := range files {
			if os.SameFile(of.fi, fi) {
				dup = true
				break
			}
		}
		if dup {
			f.Close()
			continue
		}
		files = append(files, openFile{f: f, fi: fi})
	}

	var newest []Record      // newest first
	seen := map[string]int{} // ID+outcome -> index in newest
	originals := 0           // records in newest that are not carried copies
	// Carried copies do not count toward limit: they sit at the head of a
	// newer file than their time says, and would displace newer records.
	done := func() bool { return limit > 0 && originals >= limit }
	handle := func(line []byte) {
		if len(line) == 0 || len(line) > maxLineBytes {
			return
		}
		if agent != "" {
			// Cheap first pass: decode only the agent name.
			var a struct {
				Agent string `json:"agent"`
			}
			if json.Unmarshal(line, &a) != nil || a.Agent != agent {
				return
			}
		}
		var rec Record
		if json.Unmarshal(line, &rec) != nil {
			return
		}
		key := rec.ID + "\x00" + rec.Outcome
		if i, ok := seen[key]; ok {
			if newest[i].Carried && !rec.Carried {
				newest[i] = rec // prefer the original over its carried copy
				originals++
			}
			return
		}
		seen[key] = len(newest)
		newest = append(newest, rec)
		if !rec.Carried {
			originals++
		}
	}

	budget := maxListScanBytes
	buf := make([]byte, listChunkBytes)
	for _, of := range files {
		if budget <= 0 || done() {
			break
		}
		scanned, err := scanBackward(of.f, of.fi.Size(), budget, buf, handle, done)
		if err != nil {
			return nil, err
		}
		budget -= scanned
	}

	out := make([]Record, len(newest))
	for i, rec := range newest {
		out[len(newest)-1-i] = rec
	}
	return newestInOrder(out, limit), nil
}

// newestInOrder sorts records by time (stable, so file order breaks ties)
// and keeps the newest limit of them (limit <= 0 keeps all).
func newestInOrder(recs []Record, limit int) []Record {
	sort.SliceStable(recs, func(i, j int) bool { return recs[i].Time.Before(recs[j].Time) })
	if limit > 0 && len(recs) > limit {
		recs = recs[len(recs)-limit:]
	}
	return recs
}
