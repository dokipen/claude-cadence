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
// reapSessionJobs tell this session's jobs apart from unrelated processes.
const sessionMarkerEnv = "AGENTD_SESSION_ID"

// orphanReapPasses bounds how many scan-and-kill passes reapSessionJobs
// makes, so a job forking during one pass is caught by the next.
const orphanReapPasses = 3

// errGroupScanUnsupported is returned by listSessionMembersDefault on
// platforms where session members cannot be verified.
var errGroupScanUnsupported = errors.New("session member scan not supported on this platform")

// errNotVerified is returned by a killVerified implementation when verify
// rejects the target; nothing was signalled.
var errNotVerified = errors.New("process not verified as a session job")

// sessionMember is a process whose process group or session ID equals the
// scanned leader PID.
type sessionMember struct {
	PID   int
	Ident ProcIdentity
}

// reapSessionJobs kills the background jobs a session leaves behind. It
// covers two cases the leader-keyed group kill misses:
//   - The leader is already gone (exited, reaped, or a zombie), so its
//     identity cannot be confirmed and kill(-pgid) is not safe.
//   - Jobs started under job control (an interactive shell with `set -m`)
//     run in their own process groups. They are outside the leader's group
//     but still in its session.
//
// reapAgentGroup calls it after the confirmed group kill (leaderConfirmed)
// and on its own when the leader cannot be confirmed.
//
// Agents start with setsid, so the leader's PID is both its pgid and its
// session ID, and every job inherits one or both. After the leader exits,
// its jobs lose their controlling terminal, so the tty cannot identify them.
// POSIX forbids reusing a PID while a process group or session with that ID
// still exists. If the group and session have emptied, though, the ID may be
// reused. A process is therefore killed only if all of these hold:
//   - its pgid or sid equals sess.AgentPID
//   - it is not a zombie, not agentd or its parent, and not pid 1
//   - it started no earlier than the recorded leader (when a numeric start
//     token was recorded)
//   - its environment carries AGENTD_SESSION_ID=<sess.ID>, a UUID that only
//     this session's processes inherit
//   - its start token still matches the scanned one
//
// On Linux the kill goes through a pidfd opened before those checks, so a
// PID recycled between the checks and the signal cannot be hit (see
// killVerifiedDefault).
//
// Without leaderConfirmed, nothing is signalled if the leader PID is held by
// a live, non-zombie process, or by a zombie that is not the recorded leader.
// That process is either our unconfirmed leader or one that reused the PID.
// Kills are by PID, never by group. Unsupported platforms (see
// listSessionMembersDefault) signal nothing.
func (m *Manager) reapSessionJobs(sess *Session, reason string, leaderConfirmed bool) {
	leader := sess.AgentPID
	if leader <= 1 || sess.ID == "" || m.listSessionMembers == nil || m.sessionMarker == nil || m.killVerified == nil {
		return
	}
	if leader == os.Getpid() || leader == os.Getppid() || leader == getpgrp() {
		return
	}
	if !leaderConfirmed && m.leaderPIDHeld(sess) {
		return
	}
	// killed holds PIDs already signalled: a SIGKILLed job can still be
	// listed until it exits, and must not be counted (or logged) twice.
	killed := make(map[int]bool)
	kill := func(mem sessionMember) bool {
		err := m.killVerified(mem.PID, func() bool { return m.verifySessionJob(sess, mem) })
		if errors.Is(err, errNotVerified) {
			return false
		}
		if err != nil {
			slog.Warn("failed to kill session job",
				"id", sess.ID, "pid", mem.PID, "leader", leader, "reason", reason, "error", err)
			return false
		}
		killed[mem.PID] = true
		slog.Info("killed session job",
			"id", sess.ID, "pid", mem.PID, "leader", leader, "reason", reason)
		return true
	}
	// Where jobs are proven through job anchors (macOS), a proof needs a
	// live anchor. Every candidate is proven (and so becomes an anchor)
	// before any is killed, and one proven job, the witness, is kept alive
	// until a pass finds nothing new. Jobs forked by the ones being killed
	// can then still be proven in the next pass. See jobanchors_unix.go.
	anchored := m.jobAnchors != nil
	if anchored {
		m.sealJobAnchors(sess.ID)
	}
	var witness *sessionMember
	defer func() {
		if witness != nil {
			kill(*witness)
		}
	}()
	for pass := 0; pass < orphanReapPasses; pass++ {
		members, err := m.listSessionMembers(leader)
		if err != nil {
			if !errors.Is(err, errGroupScanUnsupported) {
				slog.Warn("failed to scan for session jobs",
					"id", sess.ID, "leader", leader, "reason", reason, "error", err)
			}
			return
		}
		candidates := members[:0:0]
		for _, mem := range members {
			if killed[mem.PID] || mem.PID == leader || !m.prefilterSessionJob(sess, mem) {
				continue
			}
			if witness != nil && mem.PID == witness.PID {
				continue
			}
			candidates = append(candidates, mem)
		}
		if anchored {
			for _, mem := range candidates {
				_, _ = m.sessionMarker(mem.PID, sess.ID)
			}
		}
		newKills := 0
		for _, mem := range candidates {
			if anchored && witness == nil && m.verifySessionJob(sess, mem) {
				w := mem
				witness = &w
				newKills++ // a newly found job: scan again
				continue
			}
			if kill(mem) {
				newKills++
			}
		}
		if newKills == 0 {
			return
		}
	}
	slog.Warn("session jobs still appearing after final scan pass; some may survive",
		"id", sess.ID, "leader", leader, "reason", reason, "passes", orphanReapPasses)
}

// leaderPIDHeld reports whether sess.AgentPID is still held by a process
// that rules out the orphan scan:
//   - a live, non-zombie process, which is either our unconfirmed leader or
//     a process that reused the PID
//   - a zombie whose start token differs from the recorded one, which is
//     not our leader
//
// An identity lookup failure counts as held. So does a PID that exists but
// belongs to another user: kill(pid, 0) returns EPERM, which processAlive
// reports as dead.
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

// prefilterSessionJob applies the cheap checks that need no syscalls to a
// scanned member.
func (m *Manager) prefilterSessionJob(sess *Session, mem sessionMember) bool {
	if mem.PID <= 1 || mem.PID == os.Getpid() || mem.PID == os.Getppid() ||
		mem.Ident.Zombie || !isNumericToken(mem.Ident.StartToken) {
		return false
	}
	return !isNumericToken(sess.AgentStartToken) || tokenNotBefore(mem.Ident.StartToken, sess.AgentStartToken)
}

// verifySessionJob re-checks a member against the live process: it must
// still be in the leader's group or session, carry the session marker, and
// have the same start token as when scanned. killVerified calls it after
// pinning the process (pidfd on Linux), right before the signal.
//
// The reads go by PID, not through the pidfd, and that is still safe. If the
// PID was recycled before the pin, these reads see the new process and the
// start-token check rejects it. If it is recycled after the pin, the reads
// may see the new process, but the signal goes to the pinned (exited) one
// and fails with ESRCH.
func (m *Manager) verifySessionJob(sess *Session, mem sessionMember) bool {
	if !m.inLeaderGroupOrSession(mem.PID, sess.AgentPID) {
		return false
	}
	ok, err := m.sessionMarker(mem.PID, sess.ID)
	if err != nil || !ok || m.procIdentity == nil {
		return false
	}
	id, err := m.procIdentity(mem.PID)
	return err == nil && !id.Zombie && id.StartToken == mem.Ident.StartToken
}

func (m *Manager) inLeaderGroupOrSession(pid, leader int) bool {
	if pg, err := getpgid(pid); err == nil && pg == leader {
		return true
	}
	sid, err := getsid(pid)
	return err == nil && sid == leader
}

// tokenNotBefore reports whether numeric start token a is >= b.
func tokenNotBefore(a, b string) bool {
	x, err1 := strconv.ParseUint(a, 10, 64)
	y, err2 := strconv.ParseUint(b, 10, 64)
	return err1 == nil && err2 == nil && x >= y
}
