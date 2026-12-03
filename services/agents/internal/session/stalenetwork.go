package session

import "runtime"

// StaleNetworkPlatform reports whether this platform loses Local Network
// access for sessions that outlive an agentd restart. Only macOS does: its
// Local Network privacy grant is tied to the responsible process, so node in
// a session reattached through a pty-holder after agentd restarts gets
// EHOSTUNREACH for LAN hosts (curl is exempt). Replaceable in tests.
var StaleNetworkPlatform = func() bool { return runtime.GOOS == "darwin" }

// StaleNetwork reports whether s is a live session created before this agentd
// process started, on a platform where such sessions have lost Local Network
// access (issue #835). It is derived, never persisted; the only fix is to
// recreate the session.
func (m *Manager) StaleNetwork(s *Session) bool {
	if s == nil || !StaleNetworkPlatform() {
		return false
	}
	return s.State == StateRunning && s.CreatedAt.Before(m.startedAt)
}

// StaleNetworkSessions returns the sessions for which StaleNetwork is true.
// It reads the store without reconciling, so it is cheap to call at startup.
func (m *Manager) StaleNetworkSessions() []*Session {
	if !StaleNetworkPlatform() {
		return nil
	}
	var stale []*Session
	for _, s := range m.store.List() {
		if m.StaleNetwork(s) {
			stale = append(stale, s)
		}
	}
	return stale
}
