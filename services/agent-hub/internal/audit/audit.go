// Package audit persists an append-only record of agentd config changes made
// through the hub. Records hold only redacted values: raw config and secrets
// never reach the audit file.
//
// Retention is bounded by size, not time: the current file plus maxFiles
// rotated files. Denied records (which any read-token holder can cause) share
// that budget, so a sustained flood of refused requests shortens how long
// completed changes are retained. The attempted record of a change still in
// flight is never rotated out before its outcome is written.
package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/redact"
)

// Actions.
const (
	ActionWrite  = "write"
	ActionRevert = "revert"
)

// Outcomes. Every change produces an "attempted" record before agentd is
// called, then a "succeeded" or "failed" record with the same ID.
const (
	OutcomeAttempted = "attempted"
	OutcomeSucceeded = "succeeded"
	OutcomeFailed    = "failed"
	// OutcomeUnknown means agentd may or may not have applied the change
	// (RPC timeout, transport failure, or an unreadable response).
	OutcomeUnknown = "unknown"
	// OutcomeDenied records a change the hub refused before contacting
	// agentd (403 not authorized / not enabled, 409 refused precondition).
	// A denied record stands alone: no attempted record precedes it.
	OutcomeDenied = "denied"
)

// Denial reasons (Record.Reason for OutcomeDenied).
const (
	ReasonNotAllowed       = "not_on_write_allow_list"
	ReasonWritesNotEnabled = "hub_writes_not_enabled"
	ReasonConfigUnreported = "agent_config_unreported"
	ReasonAgentWritesOff   = "agent_writes_disabled"
	ReasonLiveSessions     = "live_sessions"
)

// PrincipalReadToken is the principal recorded when a caller authenticated
// with the shared read token (not a write principal), and
// PrincipalUnauthenticated when the hub runs with auth mode "none".
const (
	PrincipalReadToken       = "read-token"
	PrincipalUnauthenticated = "unauthenticated"
)

// Change ops.
const (
	OpAdded   = "added"
	OpRemoved = "removed"
	OpChanged = "changed"
)

// Change is one entry of a redacted config diff. Old and New are taken from
// redacted views. Secret is true when the submitted change carried new secret
// material whose redacted form may look unchanged (e.g. a rotated token).
type Change struct {
	Path   []string `json:"path"`
	Op     string   `json:"op"`
	Old    any      `json:"old,omitempty"`
	New    any      `json:"new,omitempty"`
	Secret bool     `json:"secret,omitempty"`
}

// Record is one audit log line.
type Record struct {
	ID           string    `json:"id"`
	Time         time.Time `json:"time"`
	Principal    string    `json:"principal"`
	Agent        string    `json:"agent"`
	Action       string    `json:"action"`
	Outcome      string    `json:"outcome"`
	Forced       bool      `json:"forced"`
	LiveSessions int       `json:"live_sessions"`
	// LiveSessionsUnverified is set when the live-session probe failed and
	// the change proceeded only because it was forced.
	LiveSessionsUnverified bool `json:"live_sessions_unverified,omitempty"`
	// BaselineStale is set when an earlier change to this agent had an
	// unknown outcome, so the "old" side of Diff may not match the file.
	BaselineStale bool `json:"baseline_stale,omitempty"`
	BackupCreated bool `json:"backup_created,omitempty"`
	// Reason and RemoteAddr are set on denied records.
	Reason     string   `json:"reason,omitempty"`
	RemoteAddr string   `json:"remote_addr,omitempty"`
	Error      string   `json:"error,omitempty"`
	Diff       []Change `json:"redacted_diff,omitempty"`
	// Carried marks a copy of an in-flight attempted record re-written at
	// the head of a fresh file by rotation. List prefers the original.
	Carried bool `json:"carried,omitempty"`
}

// maxLineBytes bounds a single record when reading the log back. A variable
// so tests can shrink it.
var maxLineBytes = 4 << 20

// Default retention: rotate the current file once it would exceed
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

// rotateRetryDelay is how long Append waits after a failed rotation before
// trying again, so a persistent failure does not cost syscalls and an error
// log on every record. A variable so tests can shrink it.
var rotateRetryDelay = time.Minute

// Store is a size-capped, append-only JSONL audit file. When an append would
// push the current file past maxBytes, the file is rotated to path.1 (older
// files shift up, the oldest beyond maxFiles is removed) and a fresh file is
// started.
type Store struct {
	mu       sync.Mutex
	path     string
	f        *os.File // nil after a failed rotation; reopened on next Append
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

	// pending holds the encoded lines of attempted records with no terminal
	// record yet. They are re-written at the head of every fresh file, so an
	// in-flight change's attempted record is never rotated away before its
	// outcome is recorded. Bounded by maxPending entries and maxBytes/4
	// bytes (oldest evicted first).
	pending      map[string]pendingLine
	pendingSeq   uint64
	pendingBytes int64
}

type pendingLine struct {
	seq  uint64
	line []byte
}

// Option configures a Store.
type Option func(*Store)

// WithMaxBytes sets the size at which the current file is rotated. 0
// disables rotation.
func WithMaxBytes(n int64) Option { return func(s *Store) { s.maxBytes = n } }

// WithMaxFiles sets how many rotated files are kept.
func WithMaxFiles(n int) Option { return func(s *Store) { s.maxFiles = n } }

// Open opens (creating if needed) the audit file with mode 0600 and its
// directory with mode 0700. An existing file's mode is tightened to 0600.
// Without options the file is rotated at DefaultMaxBytes, keeping
// DefaultMaxFiles rotated files.
func Open(path string, opts ...Option) (*Store, error) {
	if path == "" {
		return nil, errors.New("audit path is empty")
	}
	s := &Store{path: path, maxBytes: DefaultMaxBytes, maxFiles: DefaultMaxFiles, pending: map[string]pendingLine{}}
	for _, o := range opts {
		o(s)
	}
	if s.maxBytes < 0 {
		return nil, errors.New("audit max bytes must not be negative")
	}
	if s.maxBytes > 0 && s.maxFiles < 1 {
		return nil, errors.New("audit max files must be at least 1 when rotation is enabled")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create audit dir: %w", err)
	}
	if err := s.tightenRotated(); err != nil {
		return nil, err
	}
	if err := s.openCurrent(); err != nil {
		return nil, err
	}
	return s, nil
}

// openCurrent opens the current file for append (mode 0600) and records its
// size. Caller holds mu (or has exclusive access).
func (s *Store) openCurrent() error {
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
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
	s.f, s.size, s.carried = f, fi.Size(), 0
	return nil
}

// tightenRotated sets existing rotated files to mode 0600, as Open does for
// the current file. Missing files, symlinks (not followed) and other
// non-regular entries are skipped.
func (s *Store) tightenRotated() error {
	for i := 1; i <= s.maxFiles; i++ {
		fi, err := os.Lstat(s.rotatedPath(i))
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() == 0o600 {
			continue
		}
		if err := os.Chmod(s.rotatedPath(i), 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("chmod rotated audit file: %w", err)
		}
	}
	return nil
}

// rotatedPath returns the path of the i-th rotated file (1 = newest).
func (s *Store) rotatedPath(i int) string { return fmt.Sprintf("%s.%d", s.path, i) }

// rotate shifts path.i to path.i+1 (removing the oldest), renames the current
// file to path.1, opens a fresh current file and re-writes the pending
// attempted records into it. Caller holds mu. On error s.f may be nil; the
// next Append retries opening the current file.
func (s *Store) rotate() error {
	// Every record was synced after its write, so a Close error loses
	// nothing; the handle is unusable either way.
	if err := s.f.Close(); err != nil {
		slog.Warn("closing audit file for rotation", "path", s.path, "error", err)
	}
	s.f = nil
	if err := os.Remove(s.rotatedPath(s.maxFiles)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove oldest audit file: %w", err)
	}
	for i := s.maxFiles - 1; i >= 1; i-- {
		if err := os.Rename(s.rotatedPath(i), s.rotatedPath(i+1)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("shift audit file: %w", err)
		}
	}
	if err := os.Rename(s.path, s.rotatedPath(1)); err != nil {
		return fmt.Errorf("rotate audit file: %w", err)
	}
	if err := s.openCurrent(); err != nil {
		return err
	}
	if len(s.pending) == 0 {
		return nil
	}
	lines := make([]pendingLine, 0, len(s.pending))
	for _, p := range s.pending {
		lines = append(lines, p)
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].seq < lines[j].seq })
	var buf []byte
	for _, p := range lines {
		buf = append(buf, p.line...)
	}
	if _, err := s.f.Write(buf); err != nil {
		// Drop a partial write so the next record does not land on a torn
		// line. The carried records are still in path.1.
		if terr := s.f.Truncate(0); terr != nil {
			s.f.Close()
			s.f = nil
		}
		s.size = 0
		return fmt.Errorf("carry in-flight audit records: %w", err)
	}
	s.size += int64(len(buf))
	s.carried = s.size
	return nil
}

// Close closes the audit file.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.f == nil {
		return nil
	}
	err := s.f.Close()
	s.f = nil
	return err
}

// Append writes rec as one JSON line and syncs it to disk, rotating first if
// the line would push the current file past the size cap. Error strings are
// scrubbed and diff values re-redacted before writing, as defense in depth.
func (s *Store) Append(rec Record) error {
	rec.Error = redact.String(rec.Error)
	diff := make([]Change, len(rec.Diff))
	for i, c := range rec.Diff {
		c.Old = redact.Tree(c.Old)
		c.New = redact.Tree(c.New)
		diff[i] = c
	}
	rec.Diff = diff
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal audit record: %w", err)
	}
	line = append(line, '\n')
	var carriedLine []byte
	if rec.Outcome == OutcomeAttempted {
		rec.Carried = true
		if carriedLine, err = json.Marshal(rec); err != nil {
			return fmt.Errorf("marshal audit record: %w", err)
		}
		carriedLine = append(carriedLine, '\n')
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("audit store is closed")
	}
	if s.f == nil {
		if err := s.openCurrent(); err != nil {
			return err
		}
	}
	// A file holding only carried lines is not rotated: that would just
	// re-carry them and push real history out.
	if s.maxBytes > 0 && s.size > s.carried && s.size+int64(len(line)) > s.maxBytes && !time.Now().Before(s.rotateRetryAt) {
		if err := s.rotate(); err != nil {
			// Keep auditing even if rotation failed: losing a record is
			// worse than overshooting the cap.
			slog.Error("failed to rotate audit file", "path", s.path, "error", err, "retry_in", rotateRetryDelay)
			s.rotateRetryAt = time.Now().Add(rotateRetryDelay)
			if s.f == nil {
				if err := s.openCurrent(); err != nil {
					return err
				}
			}
		}
	}
	if _, err := s.f.Write(line); err != nil {
		return fmt.Errorf("write audit record: %w", err)
	}
	s.size += int64(len(line))
	if err := s.f.Sync(); err != nil {
		return fmt.Errorf("sync audit record: %w", err)
	}
	// Only once the record is durable: an attempted record becomes pinned,
	// and an outcome releases its attempted record (which is now in the
	// same file or an older one, next to or before the outcome).
	if rec.Outcome == OutcomeAttempted {
		s.addPending(rec.ID, carriedLine)
	} else {
		s.removePending(rec.ID)
	}
	return nil
}

func (s *Store) removePending(id string) {
	if p, ok := s.pending[id]; ok {
		s.pendingBytes -= int64(len(p.line))
		delete(s.pending, id)
	}
}

// addPending records an in-flight attempted line, evicting the oldest
// entries while the set exceeds maxPending entries or a quarter of maxBytes.
// Caller holds mu.
func (s *Store) addPending(id string, line []byte) {
	s.removePending(id)
	s.pendingSeq++
	s.pending[id] = pendingLine{seq: s.pendingSeq, line: line}
	s.pendingBytes += int64(len(line))
	for len(s.pending) > maxPending || (s.maxBytes > 0 && s.pendingBytes > s.maxBytes/4 && len(s.pending) > 1) {
		oldest, oldestSeq := "", uint64(0)
		for k, p := range s.pending {
			if oldest == "" || p.seq < oldestSeq {
				oldest, oldestSeq = k, p.seq
			}
		}
		s.removePending(oldest)
	}
}

// listChunkBytes is the read size when scanning the log backwards, and
// maxListScanBytes bounds how much of the log tail one List call reads:
// records older than that are not returned. Variables so tests can shrink
// them.
var (
	listChunkBytes         = 64 << 10
	maxListScanBytes int64 = 64 << 20
)

// List returns up to limit most recent records, oldest first, optionally
// filtered by agent name (empty = all), reading the current file and then
// the rotated files newest to oldest. limit <= 0 means no limit (still
// bounded by maxListScanBytes across all files). Lines that fail to parse or
// exceed maxLineBytes are skipped. A record repeated in a fresh file after
// rotation (an in-flight attempted record) is returned once.
//
// List does not take the append mutex: it opens every file up front and
// reads through its own handles, backwards from the sizes observed then, so
// concurrent Appends and rotations are never blocked. A file that a
// concurrent rotation made visible under two names is read once. A trailing
// line without its newline (an append in progress) is ignored.
func (s *Store) List(agent string, limit int) ([]Record, error) {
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
	paths := []string{s.path}
	for i := 1; i <= s.maxFiles; i++ {
		paths = append(paths, s.rotatedPath(i))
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
	// A carried copy sits after later records in the file; restore
	// chronological order, then keep the newest limit records.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// scanBackward feeds the complete lines of f[0:size] to handle, newest first,
// reading at most budget bytes from the end and stopping early once done
// reports true. It returns the number of bytes read.
func scanBackward(f *os.File, size, budget int64, buf []byte, handle func([]byte), done func() bool) (int64, error) {
	// tail holds bytes after pos that end at a line boundary (terminator
	// stripped) but whose line start has not been read yet. aligned is false
	// while skipping the bytes of a line that cannot be used: the partial
	// line at EOF, or one longer than maxLineBytes.
	var tail []byte
	aligned := false
	pos := size
	floor := pos - budget
	if floor < 0 {
		floor = 0
	}
	for pos > floor && !done() {
		n := int64(listChunkBytes)
		if n > pos-floor {
			n = pos - floor
		}
		pos -= n
		if _, err := f.ReadAt(buf[:n], pos); err != nil {
			return size - pos, fmt.Errorf("read audit file: %w", err)
		}
		data := make([]byte, 0, int(n)+len(tail))
		data = append(append(data, buf[:n]...), tail...)
		tail = nil
		if !aligned {
			i := bytes.LastIndexByte(data, '\n')
			if i < 0 {
				continue // still inside an unusable line
			}
			data, aligned = data[:i], true
		}
		for !done() {
			i := bytes.LastIndexByte(data, '\n')
			if i < 0 {
				break
			}
			handle(data[i+1:])
			data = data[:i]
		}
		if len(data) > maxLineBytes {
			aligned = false // skip the rest of this oversized line
			continue
		}
		tail = data
	}
	// At the start of the file, the remaining bytes are the first line. At
	// the scan floor they may be a line fragment, so they are dropped.
	if pos == 0 && aligned && !done() {
		handle(tail)
	}
	return size - pos, nil
}

// Diff compares two redacted config trees. Maps are compared key by key;
// lists and scalars are compared as whole values. Output is sorted by path.
func Diff(oldCfg, newCfg map[string]any) []Change {
	var out []Change
	diffMaps(nil, oldCfg, newCfg, &out)
	sortChanges(out)
	return out
}

func diffMaps(path []string, a, b map[string]any, out *[]Change) {
	for k, av := range a {
		p := appendPath(path, k)
		bv, ok := b[k]
		if !ok {
			*out = append(*out, Change{Path: p, Op: OpRemoved, Old: av})
			continue
		}
		am, aIsMap := av.(map[string]any)
		bm, bIsMap := bv.(map[string]any)
		if aIsMap && bIsMap {
			diffMaps(p, am, bm, out)
			continue
		}
		if !reflect.DeepEqual(av, bv) {
			*out = append(*out, Change{Path: p, Op: OpChanged, Old: av, New: bv})
		}
	}
	for k, bv := range b {
		if _, ok := a[k]; !ok {
			*out = append(*out, Change{Path: appendPath(path, k), Op: OpAdded, New: bv})
		}
	}
}

// SecretPaths returns the paths in a submitted config tree whose value
// redaction would alter: these carry new secret material. Values that are
// already the placeholder, or strings with their secrets already replaced by
// the placeholder, are unchanged by redaction and so are not reported.
func SecretPaths(submitted map[string]any) [][]string {
	red, _ := redact.Tree(submitted).(map[string]any)
	var out [][]string
	secretPaths(nil, submitted, red, &out)
	sort.Slice(out, func(i, j int) bool { return pathLess(out[i], out[j]) })
	return out
}

func secretPaths(path []string, raw, red map[string]any, out *[][]string) {
	for k, rv := range raw {
		p := appendPath(path, k)
		dv := red[k]
		rm, rIsMap := rv.(map[string]any)
		dm, dIsMap := dv.(map[string]any)
		if rIsMap && dIsMap {
			secretPaths(p, rm, dm, out)
			continue
		}
		if !reflect.DeepEqual(rv, dv) {
			*out = append(*out, p)
		}
	}
}

// MergeSecretChanges marks diff entries at secret paths and adds a Secret
// change for every secret path not already covered, so a rotated secret
// (whose redacted view is unchanged) is still audited. Values come from the
// redacted old and new views.
func MergeSecretChanges(diff []Change, secret [][]string, oldCfg, newCfg map[string]any) []Change {
	have := make(map[string]int, len(diff))
	for i, c := range diff {
		have[pathKey(c.Path)] = i
	}
	for _, p := range secret {
		if i, ok := have[pathKey(p)]; ok {
			diff[i].Secret = true
			continue
		}
		// A secret under a path that was added/removed/replaced as a whole is
		// already covered by the parent's change.
		if coveredByParent(p, have) {
			continue
		}
		ov, oOK := lookup(oldCfg, p)
		nv, nOK := lookup(newCfg, p)
		c := Change{Path: p, Op: OpChanged, Old: ov, New: nv, Secret: true}
		switch {
		case !oOK && nOK:
			c.Op = OpAdded
		case oOK && !nOK:
			c.Op = OpRemoved
		}
		diff = append(diff, c)
	}
	sortChanges(diff)
	return diff
}

func coveredByParent(p []string, have map[string]int) bool {
	for i := 1; i < len(p); i++ {
		if _, ok := have[pathKey(p[:i])]; ok {
			return true
		}
	}
	return false
}

func lookup(m map[string]any, p []string) (any, bool) {
	var cur any = m
	for _, k := range p {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = mm[k]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func appendPath(path []string, k string) []string {
	p := make([]string, len(path)+1)
	copy(p, path)
	p[len(path)] = k
	return p
}

// pathKey encodes a path unambiguously (keys may contain any character).
func pathKey(p []string) string {
	b, _ := json.Marshal(p)
	return string(b)
}

func pathLess(a, b []string) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

func sortChanges(c []Change) {
	sort.Slice(c, func(i, j int) bool { return pathLess(c[i].Path, c[j].Path) })
}
