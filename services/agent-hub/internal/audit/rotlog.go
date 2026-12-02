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

// hardCapFactor bounds a log that sheds records (the denied log) to this many
// times maxBytes while rotation is failing: past that, its records are
// dropped and counted instead of growing the file without bound.
const hardCapFactor = 2

// dropReportEvery is how often (in dropped records) an ongoing drop is
// logged again.
const dropReportEvery = 1000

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
	// shed marks a log whose records are not gating (the denied log): they
	// are written without a per-record fsync, so a flood of them does not
	// queue fsyncs or hold the lock for one, and while rotation is failing
	// they are dropped (and counted in dropped) once the current file
	// reaches hardCapFactor x maxBytes.
	shed    bool
	dropped int64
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
// is opened for append. shed is set for the denied log (see logFile.shed).
func openLog(path string, maxBytes int64, maxFiles int, shed bool) (*logFile, error) {
	l := &logFile{path: path, maxBytes: maxBytes, maxFiles: maxFiles, shed: shed, pending: map[string]pendingLine{}}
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
// size. A symlink is refused, not followed. A torn last line (a crash
// mid-write) is terminated with a newline, so the next record does not land
// on it and become unreadable too. Caller holds mu (or has exclusive access).
func (l *logFile) openCurrent() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_RDWR|oSafeOpen, 0o600)
	if err != nil {
		return fmt.Errorf("open audit file: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return fmt.Errorf("stat audit file: %w", err)
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return fmt.Errorf("audit file %s is not a regular file", l.path)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return fmt.Errorf("chmod audit file: %w", err)
	}
	size := fi.Size()
	if size > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], size-1); err != nil {
			f.Close()
			return fmt.Errorf("read audit file: %w", err)
		}
		if last[0] != '\n' {
			if _, err := f.Write([]byte{'\n'}); err != nil {
				f.Close()
				return fmt.Errorf("terminate torn audit line: %w", err)
			}
			size++
		}
	}
	l.f, l.size, l.carried = f, size, 0
	return nil
}

// tightenRotated sets existing rotated files to mode 0600, as openCurrent
// does for the current file. The chmod goes through a handle opened without
// following a symlink, so a symlink swapped in cannot redirect it. Missing
// files, symlinks and other non-regular entries are skipped.
func (l *logFile) tightenRotated() error {
	for i := 1; i <= l.maxFiles; i++ {
		f, err := os.OpenFile(l.rotatedPath(i), os.O_RDONLY|oSafeOpen, 0)
		if err != nil {
			continue
		}
		fi, err := f.Stat()
		if err == nil && fi.Mode().IsRegular() && fi.Mode().Perm() != 0o600 {
			err = f.Chmod(0o600)
		}
		f.Close()
		if err != nil {
			return fmt.Errorf("chmod rotated audit file: %w", err)
		}
	}
	return nil
}

// pruneBeyondMaxFiles removes rotated files numbered above maxFiles, left
// behind when max_files was lowered: they would otherwise never be read or
// removed. Only the names the hub can have written, path.N for maxFiles < N
// <= MaxMaxFiles, are checked (gaps in the numbering included), and only
// regular files among them are removed; a symlink is not followed. Other
// names, such as date-suffixed copies, are left alone.
func (l *logFile) pruneBeyondMaxFiles() {
	if l.maxBytes == 0 {
		return // rotation disabled: path.N files are not ours to manage
	}
	for i := l.maxFiles + 1; i <= MaxMaxFiles; i++ {
		p := l.rotatedPath(i)
		if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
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
// rename never loses a file that should have been kept. Only the files below
// the lowest free slot are shifted, so a retry after a partly done shift
// fills the gap it left instead of shifting again over kept files. Caller
// holds mu. On error l.f may be nil; the next append retries opening the
// current file.
func (l *logFile) rotate() error {
	// Records were synced after their write (or are shed records, where a
	// lost tail is accepted), so a Close error loses nothing that matters;
	// the handle is unusable either way.
	if err := l.f.Close(); err != nil {
		slog.Warn("closing audit file for rotation", "path", l.path, "error", err)
	}
	l.f = nil
	top := l.maxFiles
	for i := 1; i < l.maxFiles; i++ {
		if _, err := os.Lstat(l.rotatedPath(i)); errors.Is(err, os.ErrNotExist) {
			top = i
			break
		}
	}
	for i := top - 1; i >= 1; i-- {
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
	if l.dropped > 0 {
		slog.Warn("audit log rotated again; records were dropped while it was over its cap", "path", l.path, "dropped", l.dropped)
		l.dropped = 0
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

// append writes line and syncs it (unless the log is shed), rotating first
// if it would push the current file past the cap. For an attempted record,
// carriedLine (its carried form) is pinned once the write is durable; any
// other outcome releases the pinned attempted record with the same id.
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
	if l.shed && l.maxBytes > 0 && time.Now().Before(l.rotateRetryAt) && l.size+int64(len(line)) > hardCapFactor*l.maxBytes {
		// Rotation is failing: a flood must not grow this log without bound.
		if l.dropped == 0 {
			slog.Error("audit log is over its cap and cannot rotate; dropping its records until it does", "path", l.path)
		}
		l.dropped++
		if l.dropped%dropReportEvery == 0 {
			slog.Error("audit log still cannot rotate; records dropped so far", "path", l.path, "dropped", l.dropped)
		}
		return nil
	}
	if _, err := l.f.Write(line); err != nil {
		// Drop a partial write so the next record does not land on a torn
		// line. If that fails, reopening terminates the torn line instead.
		if terr := l.f.Truncate(l.size); terr != nil {
			l.f.Close()
			l.f = nil
		}
		return fmt.Errorf("write audit record: %w", err)
	}
	l.size += int64(len(line))
	if !l.shed {
		if err := l.f.Sync(); err != nil {
			return fmt.Errorf("sync audit record: %w", err)
		}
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

// scan feeds the complete lines of this log to handle, newest first: the
// current file, then path.1 .. path.N, reading at most maxListScanBytes in
// all and stopping early once done reports true. It does not take mu: every
// file is opened up front and read backwards from the size observed then, so
// concurrent appends and rotations are never blocked, and a file that a
// concurrent rotation made visible under two names is read once.
func (l *logFile) scan(handle func([]byte), done func() bool) error {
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
		f, err := os.OpenFile(p, os.O_RDONLY|oSafeOpen, 0)
		if err != nil {
			// The current file is briefly missing mid-rotation; rotated
			// files may not exist yet. A symlink or a FIFO without a
			// writer in a slot is not an audit file: skip it.
			if errors.Is(err, os.ErrNotExist) || skipOpenErr(err) {
				continue
			}
			return fmt.Errorf("open audit file: %w", err)
		}
		fi, err := f.Stat()
		if err != nil {
			f.Close()
			return fmt.Errorf("stat audit file: %w", err)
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
	budget := maxListScanBytes
	for _, of := range files {
		if budget <= 0 || done() {
			break
		}
		scanned, err := scanBackward(of.f, of.fi.Size(), budget, handle, done)
		if err != nil {
			return err
		}
		budget -= scanned
	}
	return nil
}

// unresolvedAttempted returns the attempted records of this log that have no
// outcome, oldest first. Scanning newest first, an outcome is always met
// before its attempted record, so only the ID and outcome of each line are
// decoded, and only unresolved attempted records are kept in memory. Like
// list, it reads at most maxListScanBytes: an older attempted record is not
// found.
func (l *logFile) unresolvedAttempted() ([]Record, error) {
	seen := map[string]bool{} // IDs with an outcome, or already collected
	var open []Record         // newest first
	handle := func(line []byte) {
		if len(line) == 0 || len(line) > maxLineBytes {
			return
		}
		var h struct {
			ID      string `json:"id"`
			Outcome string `json:"outcome"`
		}
		if json.Unmarshal(line, &h) != nil || seen[h.ID] {
			return
		}
		seen[h.ID] = true
		if h.Outcome != OutcomeAttempted {
			return
		}
		var rec Record
		if json.Unmarshal(line, &rec) == nil {
			open = append(open, rec)
		}
	}
	if err := l.scan(handle, func() bool { return false }); err != nil {
		return nil, err
	}
	for i, j := 0, len(open)-1; i < j; i, j = i+1, j-1 {
		open[i], open[j] = open[j], open[i]
	}
	return open, nil
}

// list returns up to limit most recent records of this log, oldest first,
// optionally filtered by agent name. See Store.List for the semantics; it
// does not take mu.
func (l *logFile) list(agent string, limit int) ([]Record, error) {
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

	if err := l.scan(handle, done); err != nil {
		return nil, err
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
