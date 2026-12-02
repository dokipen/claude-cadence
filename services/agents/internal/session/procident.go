package session

import (
	"errors"
	"log/slog"
	"sync"
)

// ProcIdentity describes a running process well enough to tell it apart from a
// later process that reuses the same PID, and to detect zombies.
type ProcIdentity struct {
	// StartToken is an opaque, platform-specific string that is stable for the
	// lifetime of the process and differs between processes that share a PID
	// (Linux: /proc/PID/stat starttime in clock ticks; macOS: ps lstart).
	StartToken string
	// Zombie is true when the process has exited but has not been reaped
	// (state Z). A zombie still answers kill(pid, 0).
	Zombie bool
}

// errProcIdentUnsupported is returned by readProcIdentity on platforms with no
// identity implementation. Callers degrade to the legacy kill(pid, 0) check.
var errProcIdentUnsupported = errors.New("process identity not supported on this platform")

var warnUnsupportedOnce sync.Once

// agentAlive reports whether the agent process recorded on sess is genuinely
// alive: the PID answers kill(pid, 0), is not a zombie, and (when a start token
// was recorded at spawn) is the same process that was spawned rather than a
// recycled PID. Sessions without a recorded token, and platforms without
// identity support, fall back to kill(pid, 0) plus the zombie check where
// available.
func (m *Manager) agentAlive(sess *Session) bool {
	if sess.AgentPID <= 0 || !m.processAlive(sess.AgentPID) {
		return false
	}
	if m.procIdentity == nil {
		return true
	}
	id, err := m.procIdentity(sess.AgentPID)
	if err != nil {
		if errors.Is(err, errProcIdentUnsupported) {
			warnUnsupportedOnce.Do(func() {
				slog.Warn("process identity verification unsupported on this platform; falling back to kill(pid, 0)")
			})
		} else {
			slog.Debug("process identity lookup failed; treating process as alive",
				"id", sess.ID, "pid", sess.AgentPID, "error", err)
		}
		return true
	}
	if id.Zombie {
		slog.Warn("agent process is a zombie; treating as dead", "id", sess.ID, "pid", sess.AgentPID)
		return false
	}
	if sess.AgentStartToken != "" && id.StartToken != sess.AgentStartToken {
		slog.Warn("agent PID reused by a different process; treating as dead",
			"id", sess.ID, "pid", sess.AgentPID,
			"recorded_start", sess.AgentStartToken, "current_start", id.StartToken)
		return false
	}
	return true
}

// captureStartToken returns the identity token for pid, or "" if unavailable.
func (m *Manager) captureStartToken(pid int) string {
	if m.procIdentity == nil || pid <= 0 {
		return ""
	}
	id, err := m.procIdentity(pid)
	if err != nil {
		return ""
	}
	return id.StartToken
}
