package session

import (
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ProcIdentity describes a running process well enough to tell it apart from a
// later process that reuses the same PID, and to detect zombies.
type ProcIdentity struct {
	// StartToken is a platform-specific decimal string that is stable for the
	// lifetime of the process and differs between processes that share a PID
	// (Linux: /proc/PID/stat starttime in clock ticks since boot; macOS: ps
	// lstart normalised to Unix-epoch seconds).
	StartToken string
	// Zombie is true when the process has exited but has not been reaped
	// (state Z). A zombie still answers kill(pid, 0).
	Zombie bool
}

// errProcIdentUnsupported is returned by readProcIdentity on platforms with no
// identity implementation. Callers degrade to the legacy kill(pid, 0) check.
var errProcIdentUnsupported = errors.New("process identity not supported on this platform")

var warnUnsupportedOnce sync.Once

// defaultIdentCacheTTL is how long NewManager caches a procIdentity result per
// PID, so the cleaner/monitor/API paths do not fork ps(1) repeatedly within a
// single reconcile burst.
const defaultIdentCacheTTL = 2 * time.Second

// identCacheMaxEntries bounds the cache before expired entries are pruned.
const identCacheMaxEntries = 256

type identCacheEntry struct {
	id  ProcIdentity
	err error
	at  time.Time
}

// readBootIDFn is readBootID, replaceable in tests.
var readBootIDFn = readBootID

// currentBootID returns readBootID's result, or "" (logged at Warn) when the
// boot id cannot be read. Without a boot id, a start token recorded before a
// reboot cannot be told apart from one recorded in this boot.
func currentBootID() string {
	id, err := readBootIDFn()
	if err != nil {
		if !errors.Is(err, errProcIdentUnsupported) {
			slog.Warn("failed to read boot id; PID reuse across reboots will not be detected", "error", err)
		}
		return ""
	}
	return id
}

// bootIDsDiffer reports whether a and b are both known, come from the same
// source, and are different, i.e. they definitely name different boots. A
// boot id may carry a "<source>:" prefix (macOS: "uuid:" or "boottime:");
// ids from different sources cannot be compared and count as unknown.
func bootIDsDiffer(a, b string) bool {
	return a != "" && b != "" && bootIDSource(a) == bootIDSource(b) && a != b
}

// parseBootTime extracts the seconds from macOS `sysctl -n kern.boottime`
// output, e.g. "{ sec = 1785157983, usec = 636013 } Mon Jul 27 09:13:03 2026",
// and returns them as "boottime:<sec>". It is pure parsing, kept untagged so
// every platform's tests cover it.
func parseBootTime(out string) (string, error) {
	_, rest, ok := strings.Cut(out, "sec = ")
	if !ok {
		return "", fmt.Errorf("unexpected kern.boottime %q", strings.TrimSpace(out))
	}
	sec, _, _ := strings.Cut(rest, ",")
	sec = strings.TrimSpace(sec)
	if !isNumericToken(sec) {
		return "", fmt.Errorf("unexpected kern.boottime %q", strings.TrimSpace(out))
	}
	return "boottime:" + sec, nil
}

// maxBootIDLen bounds a boot id loaded from a session file.
const maxBootIDLen = 64

// sanitizeBootID returns id when it looks like a boot id this package
// produces (at most maxBootIDLen bytes of [0-9A-Za-z:-]), else "" (unknown).
func sanitizeBootID(id string) string {
	if len(id) > maxBootIDLen {
		return ""
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == ':' || c == '-') {
			return ""
		}
	}
	return id
}

// bootIDSource returns the "<source>:" prefix of a boot id, or "" when it has
// none (Linux boot_id UUIDs contain no colon).
func bootIDSource(id string) string {
	if i := strings.IndexByte(id, ':'); i >= 0 {
		return id[:i]
	}
	return ""
}

// isNumericToken reports whether tok is a non-empty string of ASCII digits.
// Current tokens are always numeric; anything else is a legacy (pre-epoch
// macOS lstart text) token that cannot be compared with a fresh reading.
func isNumericToken(tok string) bool {
	if tok == "" {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return false
		}
	}
	return true
}

// lookupIdentity returns procIdentity(pid), reusing a cached result younger
// than identCacheTTL. identCacheTTL <= 0 disables caching.
func (m *Manager) lookupIdentity(pid int) (ProcIdentity, error) {
	if m.identCacheTTL <= 0 {
		return m.procIdentity(pid)
	}
	now := time.Now()
	m.identMu.Lock()
	if e, ok := m.identCache[pid]; ok && now.Sub(e.at) < m.identCacheTTL {
		m.identMu.Unlock()
		return e.id, e.err
	}
	m.identMu.Unlock()

	id, err := m.procIdentity(pid)

	m.identMu.Lock()
	if m.identCache == nil {
		m.identCache = make(map[int]identCacheEntry)
	}
	if len(m.identCache) >= identCacheMaxEntries {
		for k, e := range m.identCache {
			if now.Sub(e.at) >= m.identCacheTTL {
				delete(m.identCache, k)
			}
		}
	}
	m.identCache[pid] = identCacheEntry{id: id, err: err, at: now}
	m.identMu.Unlock()
	return id, err
}

// Reasons for per-session/PID rate-limited liveness warnings.
const (
	warnReasonLookup = "lookup"
	warnReasonZombie = "zombie"
	warnReasonReused = "reused"
)

var warnReasons = [...]string{warnReasonLookup, warnReasonZombie, warnReasonReused}

func identWarnKey(reason string, sess *Session) string {
	return reason + ":" + sess.ID + ":" + strconv.Itoa(sess.AgentPID)
}

// warnOncePerPID logs msg at Warn the first time it is seen for a given
// reason and session/PID pair; repeats are logged at Debug. This keeps
// periodic liveness re-checks (e.g. the cleaner's recoverIfAlive tick) from
// flooding the log.
func (m *Manager) warnOncePerPID(sess *Session, reason, msg string, args ...any) {
	key := identWarnKey(reason, sess)
	m.identMu.Lock()
	if m.identWarned == nil {
		m.identWarned = make(map[string]struct{})
	}
	_, seen := m.identWarned[key]
	m.identWarned[key] = struct{}{}
	m.identMu.Unlock()
	if seen {
		slog.Debug(msg, args...)
		return
	}
	slog.Warn(msg, args...)
}

// warnLookupFailure logs an identity lookup failure at Warn once per
// session/PID pair; repeats are logged at Debug.
func (m *Manager) warnLookupFailure(sess *Session, err error) {
	m.warnOncePerPID(sess, warnReasonLookup, "process identity lookup failed; treating process as alive",
		"id", sess.ID, "pid", sess.AgentPID, "error", err)
}

// forgetSession drops per-session in-memory liveness state (no-PTY hold
// timer and rate-limited warning markers) once a session is removed.
func (m *Manager) forgetSession(sess *Session) {
	m.clearNoPTY(sess.ID)
	m.forgetJobAnchors(sess.ID)
	m.forgetSessionToken(sess.ID)
	m.reconnectMu.Lock()
	delete(m.reconnectTried, sess.ID)
	m.reconnectMu.Unlock()
	m.identMu.Lock()
	for _, r := range warnReasons {
		delete(m.identWarned, identWarnKey(r, sess))
	}
	m.identMu.Unlock()
}

// agentAlive reports whether the agent process recorded on sess is genuinely
// alive: the PID answers kill(pid, 0), is not a zombie, and (when a numeric
// start token was recorded at spawn) is the same process that was spawned
// rather than a recycled PID. Sessions without a token or with a legacy
// (non-numeric) token, and platforms without identity support, fall back to
// kill(pid, 0) plus the zombie check where available. A failed identity lookup
// fails open (alive); use agentIdentityConfirmed for destructive decisions.
func (m *Manager) agentAlive(sess *Session) bool {
	if sess.AgentPID <= 0 || !m.processAlive(sess.AgentPID) {
		return false
	}
	if bootIDsDiffer(sess.AgentBootID, m.bootID) {
		// The recorded process belongs to a previous boot, so it cannot be
		// running now; whatever holds the PID is a different process.
		m.warnOncePerPID(sess, warnReasonReused, "agent was spawned before a reboot; treating as dead",
			"id", sess.ID, "pid", sess.AgentPID,
			"recorded_boot", sess.AgentBootID, "current_boot", m.bootID)
		return false
	}
	if m.procIdentity == nil {
		return true
	}
	id, err := m.lookupIdentity(sess.AgentPID)
	if err != nil {
		if errors.Is(err, errProcIdentUnsupported) {
			warnUnsupportedOnce.Do(func() {
				slog.Warn("process identity verification unsupported on this platform; falling back to kill(pid, 0)")
			})
		} else {
			m.warnLookupFailure(sess, err)
		}
		return true
	}
	if id.Zombie {
		m.warnOncePerPID(sess, warnReasonZombie, "agent process is a zombie; treating as dead",
			"id", sess.ID, "pid", sess.AgentPID)
		return false
	}
	if isNumericToken(sess.AgentStartToken) && id.StartToken != sess.AgentStartToken {
		m.warnOncePerPID(sess, warnReasonReused, "agent PID reused by a different process; treating as dead",
			"id", sess.ID, "pid", sess.AgentPID,
			"recorded_start", sess.AgentStartToken, "current_start", id.StartToken)
		return false
	}
	return true
}

// agentIdentityConfirmed is the strict check used before killing a process.
// It returns true only when sess has a recorded numeric start token, a fresh
// (uncached) identity lookup succeeds, the process is not a zombie, and the
// current start token matches the recorded one. When a boot id was recorded,
// it must also match the current boot (an unreadable current boot id counts
// as a mismatch); legacy records without one skip that check. Any
// uncertainty returns false.
func (m *Manager) agentIdentityConfirmed(sess *Session) bool {
	if sess.AgentPID <= 0 || !isNumericToken(sess.AgentStartToken) || m.procIdentity == nil {
		return false
	}
	if sess.AgentBootID != "" && sess.AgentBootID != m.bootID {
		return false
	}
	if m.processAlive != nil && !m.processAlive(sess.AgentPID) {
		return false
	}
	id, err := m.procIdentity(sess.AgentPID)
	if err != nil {
		return false
	}
	return !id.Zombie && id.StartToken == sess.AgentStartToken
}

// captureStartToken returns the identity token for pid, or "" if unavailable.
// A lookup failure on a supported platform is logged at Warn, since the
// session then falls back to the weaker kill(pid, 0) liveness check.
func (m *Manager) captureStartToken(sessionID string, pid int) string {
	if m.procIdentity == nil || pid <= 0 {
		return ""
	}
	id, err := m.procIdentity(pid)
	if err != nil {
		if !errors.Is(err, errProcIdentUnsupported) {
			slog.Warn("failed to capture agent process start token; PID reuse will not be detected",
				"id", sessionID, "pid", pid, "error", err)
		}
		return ""
	}
	if !isNumericToken(id.StartToken) {
		slog.Warn("agent process start token is not numeric; ignoring",
			"id", sessionID, "pid", pid, "token", id.StartToken)
		return ""
	}
	return id.StartToken
}
