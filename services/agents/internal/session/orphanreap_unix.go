//go:build unix

package session

import (
	"errors"
	"log/slog"
	"os"
	"strconv"
	"syscall"
)

// sessionMarkerEnv is the environment variable agentd sets on every agent
// process (see Manager.Create). Background jobs inherit it, which is what lets
// reapOrphanedGroup tell this session's jobs apart from unrelated processes.
const sessionMarkerEnv = "AGENTD_SESSION_ID"

// orphanReapPasses bounds how many scan-and-kill passes reapOrphanedGroup
// makes, so a job forking during one pass is caught by the next.
const orphanReapPasses = 3

// errGroupScanUnsupported is returned by listGroupMembersDefault on platforms
// where group members cannot be verified.
var errGroupScanUnsupported = errors.New("process group member scan not supported on this platform")

// groupMember is a process found in a given process group.
type groupMember struct {
	PID   int
	Ident ProcIdentity
}

// killPIDDefault SIGKILLs a single process.
func killPIDDefault(pid int) error {
	return sysKill(pid, syscall.SIGKILL)
}

// reapOrphanedGroup kills the background jobs a session leaves behind once
// its leader is gone. reapAgentGroup calls it when the leader's identity
// cannot be confirmed, so a group kill keyed on the leader's PID is not safe.
//
// The group ID equals the leader's PID (agents start with setsid). After the
// leader has exited and been reaped, its jobs keep that group ID, but they
// have also lost their controlling terminal, so the tty cannot identify them.
// If the group has emptied, its ID may be reused by an unrelated process.
// A process is killed only if all of these hold:
//   - its pgid equals sess.AgentPID
//   - it is not a zombie, not agentd, not pid 1, and not in agentd's own
//     group
//   - it started no earlier than the recorded leader (when a numeric start
//     token was recorded)
//   - its environment carries AGENTD_SESSION_ID=<sess.ID>, a UUID that only
//     this session's processes inherit
//   - its start token still matches when it is re-read just before the kill
//
// If the leader PID is held by a live, non-zombie process, or by a zombie
// that is not the recorded leader, nothing is signalled: that is either our
// unconfirmed leader or a process that reused the PID. Kills are by PID, never
// by group. Unsupported platforms (see listGroupMembersDefault) signal
// nothing.
func (m *Manager) reapOrphanedGroup(sess *Session, reason string) {
	pgid := sess.AgentPID
	if pgid <= 1 || sess.ID == "" || m.listGroupMembers == nil || m.sessionMarker == nil || m.killPID == nil {
		return
	}
	if pgid == os.Getpid() || pgid == os.Getppid() || pgid == getpgrp() {
		return
	}
	if m.leaderPIDHeld(sess) {
		return
	}
	// killed holds PIDs already signalled: a SIGKILLed job can still be
	// listed until it exits, and must not be counted (or logged) twice.
	killed := make(map[int]bool)
	for pass := 0; pass < orphanReapPasses; pass++ {
		// Common case: the group is already empty (e.g. a normal Destroy
		// whose leader agentd just reaped), so skip the /proc walk.
		if m.groupExists != nil && !m.groupExists(pgid) {
			return
		}
		members, err := m.listGroupMembers(pgid)
		if err != nil {
			if !errors.Is(err, errGroupScanUnsupported) {
				slog.Warn("failed to scan for orphaned session jobs",
					"id", sess.ID, "pgid", pgid, "reason", reason, "error", err)
			}
			return
		}
		newKills := 0
		for _, mem := range members {
			if killed[mem.PID] || !m.isSessionOrphan(sess, mem) {
				continue
			}
			if err := m.killPID(mem.PID); err != nil {
				slog.Warn("failed to kill orphaned session job",
					"id", sess.ID, "pid", mem.PID, "pgid", pgid, "reason", reason, "error", err)
				continue
			}
			killed[mem.PID] = true
			newKills++
			slog.Info("killed orphaned session job left by exited leader",
				"id", sess.ID, "pid", mem.PID, "pgid", pgid, "reason", reason)
		}
		if newKills == 0 {
			return
		}
	}
	if m.groupExists != nil && !m.groupExists(pgid) {
		return // the last pass emptied the group
	}
	slog.Warn("orphaned session jobs still appearing after final scan pass; some may survive",
		"id", sess.ID, "pgid", pgid, "reason", reason, "passes", orphanReapPasses)
}

// groupExistsDefault reports whether any process has process group ID pgid.
// Signal 0 performs only the existence and permission checks; EPERM means
// the group exists but belongs to another user.
func groupExistsDefault(pgid int) bool {
	return !errors.Is(sysKill(-pgid, 0), syscall.ESRCH)
}

// leaderPIDHeld reports whether sess.AgentPID is still held by a process
// that rules out the orphan scan. That is a live, non-zombie process, which
// is either our unconfirmed leader or a process that reused the PID. It is
// also a zombie whose start token differs from the recorded one, which is
// not our leader. An identity lookup failure counts as held, and so does a
// PID that exists but belongs to another user (kill(pid, 0) returns EPERM,
// which processAlive reports as dead).
func (m *Manager) leaderPIDHeld(sess *Session) bool {
	if errors.Is(sysKill(sess.AgentPID, 0), syscall.EPERM) {
		return true
	}
	if m.processAlive == nil || !m.processAlive(sess.AgentPID) {
		return false
	}
	if m.procIdentity == nil {
		return true
	}
	id, err := m.procIdentity(sess.AgentPID)
	if err != nil || !id.Zombie {
		return true
	}
	return isNumericToken(sess.AgentStartToken) && id.StartToken != sess.AgentStartToken
}

// isSessionOrphan applies reapOrphanedGroup's checks to one group member,
// re-reading its identity last so the kill follows the check as closely as
// possible.
func (m *Manager) isSessionOrphan(sess *Session, mem groupMember) bool {
	if mem.PID <= 1 || mem.PID == os.Getpid() || mem.Ident.Zombie || !isNumericToken(mem.Ident.StartToken) {
		return false
	}
	if isNumericToken(sess.AgentStartToken) && !tokenNotBefore(mem.Ident.StartToken, sess.AgentStartToken) {
		return false
	}
	if pg, err := getpgid(mem.PID); err != nil || pg != sess.AgentPID {
		return false
	}
	ok, err := m.sessionMarker(mem.PID, sess.ID)
	if err != nil || !ok {
		return false
	}
	if m.procIdentity == nil {
		return false
	}
	id, err := m.procIdentity(mem.PID)
	return err == nil && !id.Zombie && id.StartToken == mem.Ident.StartToken
}

// tokenNotBefore reports whether numeric start token a is >= b.
func tokenNotBefore(a, b string) bool {
	x, err1 := strconv.ParseUint(a, 10, 64)
	y, err2 := strconv.ParseUint(b, 10, 64)
	return err1 == nil && err2 == nil && x >= y
}
