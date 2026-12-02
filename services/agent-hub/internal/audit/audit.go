// Package audit persists an append-only record of agentd config changes made
// through the hub. Records hold only redacted values: raw config and secrets
// never reach the audit file.
package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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
}

// maxLineBytes bounds a single record when reading the log back. A variable
// so tests can shrink it.
var maxLineBytes = 4 << 20

// Store is an append-only JSONL audit file.
type Store struct {
	mu   sync.Mutex
	path string
	f    *os.File
}

// Open opens (creating if needed) the audit file with mode 0600 and its
// directory with mode 0700. An existing file's mode is tightened to 0600.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("audit path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create audit dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open audit file: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, fmt.Errorf("chmod audit file: %w", err)
	}
	return &Store{path: path, f: f}, nil
}

// Close closes the audit file.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.f.Close()
}

// Append writes rec as one JSON line and syncs it to disk. Error strings are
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
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.f.Write(line); err != nil {
		return fmt.Errorf("write audit record: %w", err)
	}
	if err := s.f.Sync(); err != nil {
		return fmt.Errorf("sync audit record: %w", err)
	}
	return nil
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
// filtered by agent name (empty = all). limit <= 0 means no limit (still
// bounded by maxListScanBytes). Lines that fail to parse or exceed
// maxLineBytes are skipped.
//
// List does not take the append mutex: it reads through its own handle,
// backwards from the file size observed at the start, so concurrent Appends
// are never blocked. A trailing line without its newline (an append in
// progress) is ignored.
func (s *Store) List(agent string, limit int) ([]Record, error) {
	f, err := os.Open(s.path)
	if err != nil {
		return nil, fmt.Errorf("open audit file: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat audit file: %w", err)
	}

	var newest []Record // newest first
	done := func() bool { return limit > 0 && len(newest) >= limit }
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
		if json.Unmarshal(line, &rec) == nil {
			newest = append(newest, rec)
		}
	}

	// tail holds bytes after pos that end at a line boundary (terminator
	// stripped) but whose line start has not been read yet. aligned is false
	// while skipping the bytes of a line that cannot be used: the partial
	// line at EOF, or one longer than maxLineBytes.
	var tail []byte
	aligned := false
	pos := fi.Size()
	floor := pos - maxListScanBytes
	if floor < 0 {
		floor = 0
	}
	buf := make([]byte, listChunkBytes)
	for pos > floor && !done() {
		n := int64(listChunkBytes)
		if n > pos-floor {
			n = pos - floor
		}
		pos -= n
		if _, err := f.ReadAt(buf[:n], pos); err != nil {
			return nil, fmt.Errorf("read audit file: %w", err)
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

	out := make([]Record, len(newest))
	for i, rec := range newest {
		out[len(newest)-1-i] = rec
	}
	return out, nil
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
