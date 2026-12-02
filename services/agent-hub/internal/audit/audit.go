// Package audit persists an append-only record of agentd config changes made
// through the hub. Records hold only redacted values: raw config and secrets
// never reach the audit file.
//
// Change records and denied records are kept in separate logs (path and
// path+DeniedSuffix), each bounded by size, not time: the current file plus
// maxFiles rotated files. A flood of refused requests (which any read-token
// holder can cause) therefore rotates only the denied log and cannot evict
// change history. The attempted record of a change still in flight is never
// rotated out before its outcome is written, and an attempted record left
// without an outcome by a hub restart gets an unknown outcome at Open (it is
// found in the newest maxListScanBytes of the change log).
//
// Denied records are not gating, so the denied log is written without a
// per-record fsync (a crash may lose its last few records), and while its
// rotation is failing it stops growing at twice its cap, dropping and
// counting further denied records. Change records are always synced, and
// rotation failures never drop them.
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
	"strings"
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

// DeniedSuffix is appended to the audit path to name the denied-records log.
const DeniedSuffix = ".denied"

// MaxMaxFiles is the largest max files setting. Rotated files are named
// <log>.1 .. <log>.MaxMaxFiles: those names belong to the hub, and the ones
// beyond the configured max files are removed at Open. Other names, such as
// date-suffixed copies, are never touched.
const MaxMaxFiles = 100

// maxDeniedFieldBytes caps the caller-controlled strings of a denied record,
// whatever the caller already did, so one refused request cannot write a
// large line.
const maxDeniedFieldBytes = 128

// interruptedError is recorded on the unknown outcome Open writes for a
// change whose attempted record has no outcome.
const interruptedError = "hub restarted before the outcome was recorded"

// Store is the config-write audit trail: two size-capped, rotated JSONL logs.
// Change records (attempted, succeeded, failed, unknown) go to path; denied
// records go to path+DeniedSuffix, so refused requests, which any read-token
// holder can cause, cannot evict change history. Each log has its own lock,
// size cap and rotated files.
type Store struct {
	changes *logFile
	denied  *logFile
}

type options struct {
	maxBytes int64
	maxFiles int
}

// Option configures a Store.
type Option func(*options)

// WithMaxBytes sets the size at which each log's current file is rotated. 0
// disables rotation.
func WithMaxBytes(n int64) Option { return func(o *options) { o.maxBytes = n } }

// WithMaxFiles sets how many rotated files each log keeps.
func WithMaxFiles(n int) Option { return func(o *options) { o.maxFiles = n } }

// Open opens (creating if needed) both audit logs with mode 0600 in a
// directory created with mode 0700. Existing files are tightened to 0600 and
// rotated files beyond max files are removed. Without options each log is
// rotated at DefaultMaxBytes, keeping DefaultMaxFiles rotated files.
//
// Open then resolves interrupted changes: an attempted record in the change
// log with no outcome can only belong to a hub that stopped mid-change (the
// outcome is written by the same request), so Open appends an unknown
// outcome for it. agentd may or may not have applied such a change.
func Open(path string, opts ...Option) (*Store, error) {
	if path == "" {
		return nil, errors.New("audit path is empty")
	}
	o := options{maxBytes: DefaultMaxBytes, maxFiles: DefaultMaxFiles}
	for _, opt := range opts {
		opt(&o)
	}
	if o.maxBytes < 0 {
		return nil, errors.New("audit max bytes must not be negative")
	}
	if o.maxBytes > 0 && o.maxFiles < 1 {
		return nil, errors.New("audit max files must be at least 1 when rotation is enabled")
	}
	if o.maxBytes > 0 && o.maxFiles > MaxMaxFiles {
		return nil, fmt.Errorf("audit max files must be at most %d", MaxMaxFiles)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create audit dir: %w", err)
	}
	// An existing directory is not chmodded (it may be shared), but one that
	// others can write to lets them replace or plant audit files.
	if fi, err := os.Stat(dir); err == nil && fi.Mode().Perm()&0o022 != 0 {
		slog.Warn("audit dir is writable by other users; 0700 is recommended", "dir", dir, "mode", fi.Mode().Perm().String())
	}
	changes, err := openLog(path, o.maxBytes, o.maxFiles, false)
	if err != nil {
		return nil, err
	}
	denied, err := openLog(path+DeniedSuffix, o.maxBytes, o.maxFiles, true)
	if err != nil {
		changes.close()
		return nil, err
	}
	s := &Store{changes: changes, denied: denied}
	if err := s.resolveInterrupted(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// resolveInterrupted appends an unknown outcome for every attempted record
// in the change log that has no outcome, oldest first.
func (s *Store) resolveInterrupted() error {
	recs, err := s.changes.unresolvedAttempted()
	if err != nil {
		return fmt.Errorf("scan audit log for interrupted changes: %w", err)
	}
	for _, r := range recs {
		slog.Warn("recording unknown outcome for interrupted config change", "id", r.ID, "agent", r.Agent, "action", r.Action)
		if err := s.Append(Record{ID: r.ID, Time: time.Now().UTC(), Principal: r.Principal, Agent: r.Agent,
			Action: r.Action, Outcome: OutcomeUnknown, Forced: r.Forced, LiveSessions: r.LiveSessions,
			Error: interruptedError}); err != nil {
			return fmt.Errorf("record interrupted change: %w", err)
		}
	}
	return nil
}

// capString truncates s to at most n bytes without splitting a UTF-8
// sequence.
func capString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

// Close closes both audit logs.
func (s *Store) Close() error {
	return errors.Join(s.changes.close(), s.denied.close())
}

// Append writes rec as one JSON line and syncs it to disk, rotating first if
// the line would push the current file past the size cap. Error strings are
// scrubbed and diff values re-redacted before writing, as defense in depth.
func (s *Store) Append(rec Record) error {
	rec.Error = redact.String(rec.Error)
	if rec.Outcome == OutcomeDenied {
		// On a refusal these come from the caller unvalidated.
		// Redact before capping: a cap could cut a secret short of what
		// the redaction patterns recognise.
		rec.Agent = capString(redact.String(rec.Agent), maxDeniedFieldBytes)
		rec.RemoteAddr = capString(redact.String(rec.RemoteAddr), maxDeniedFieldBytes)
		rec.Reason = capString(rec.Reason, maxDeniedFieldBytes)
	}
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
	if rec.Outcome == OutcomeDenied {
		return s.denied.append(line, rec.ID, rec.Outcome, nil)
	}
	return s.changes.append(line, rec.ID, rec.Outcome, carriedLine)
}

// List returns up to limit most recent records from both logs, oldest first,
// optionally filtered by agent name (empty = all). Each log is read from its
// current file back through its rotated files. limit <= 0 means no limit
// (still bounded by maxListScanBytes per log). Lines that fail to parse or
// exceed maxLineBytes are skipped. A record repeated in a fresh file after
// rotation (a carried in-flight attempted record) is returned once,
// preferring the original. Records with equal times keep a stable order:
// change records before denied records, and within one log in file order.
//
// List takes neither log's append mutex: it opens every file up front and
// reads through its own handles, backwards from the sizes observed then, so
// concurrent Appends and rotations are never blocked. A file that a
// concurrent rotation made visible under two names is read once. A trailing
// line without its newline (an append in progress) is ignored.
func (s *Store) List(agent string, limit int) ([]Record, error) {
	changes, err := s.changes.list(agent, limit)
	if err != nil {
		return nil, err
	}
	denied, err := s.denied.list(agent, limit)
	if err != nil {
		return nil, err
	}
	return newestInOrder(append(changes, denied...), limit), nil
}

// scanBackward feeds the complete lines of f[0:size] to handle, newest first,
// reading at most budget bytes from the end and stopping early once done
// reports true. It returns the number of bytes read.
func scanBackward(f *os.File, size, budget int64, handle func([]byte), done func() bool) (int64, error) {
	// parts holds the bytes after pos that end at a line boundary (terminator
	// stripped) but whose line start has not been read yet, as chunks in
	// reverse file order. They are joined only once the line start is found,
	// so a line spanning many chunks is copied once, not once per chunk.
	// aligned is false while skipping the bytes of a line that cannot be
	// used: the partial line at EOF, or one longer than maxLineBytes.
	var parts [][]byte
	partsLen := 0
	aligned := false
	join := func(head []byte) []byte {
		if len(parts) == 0 {
			return head
		}
		out := make([]byte, 0, len(head)+partsLen)
		out = append(out, head...)
		for i := len(parts) - 1; i >= 0; i-- {
			out = append(out, parts[i]...)
		}
		return out
	}
	keep := func(b []byte) {
		parts, partsLen = append(parts, b), partsLen+len(b)
		if partsLen > maxLineBytes {
			parts, partsLen, aligned = nil, 0, false // skip the rest of this oversized line
		}
	}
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
		data := make([]byte, n)
		if _, err := f.ReadAt(data, pos); err != nil {
			return size - pos, fmt.Errorf("read audit file: %w", err)
		}
		if !aligned {
			i := bytes.LastIndexByte(data, '\n')
			if i < 0 {
				continue // still inside an unusable line
			}
			data, aligned = data[:i], true
		}
		i := bytes.LastIndexByte(data, '\n')
		if i < 0 {
			keep(data) // the pending line starts in an earlier chunk
			continue
		}
		if len(data)-i-1+partsLen <= maxLineBytes {
			handle(join(data[i+1:]))
		}
		parts, partsLen = nil, 0
		data = data[:i]
		for !done() {
			i := bytes.LastIndexByte(data, '\n')
			if i < 0 {
				break
			}
			handle(data[i+1:])
			data = data[:i]
		}
		keep(data)
	}
	// At the start of the file, the remaining bytes are the first line. At
	// the scan floor they may be a line fragment, so they are dropped.
	if pos == 0 && aligned && !done() {
		handle(join(nil))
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
