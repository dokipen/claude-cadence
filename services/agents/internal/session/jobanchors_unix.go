//go:build unix

package session

import (
	"log/slog"
	"time"
)

// Job anchors identify a session's background jobs on platforms where a
// process's environment cannot be read, so the AGENTD_SESSION_ID marker is
// not available (macOS). See #787.
//
// Agents start with setsid, so the leader's PID L is also its session ID, and
// every job it spawns stays in session L unless it calls setsid itself, which
// moves it to a session named after its own PID. That gives two facts:
//
//  1. While the leader is alive, PID L cannot be reused, so every process
//     with sid == L is in the original session.
//  2. The kernel does not reuse PID L while any session or process group
//     with ID L still exists. POSIX states this for process groups. For
//     sessions it was verified on macOS for #787: with the leader reaped,
//     process group L empty and only a job-controlled job (own group,
//     sid L) left, 180,782 forks (two full PID wraps) never returned L. A
//     control run with nothing in session L got L back after one wrap. So
//     no second session L can exist while the original one has members.
//
// Start tokens have one-second resolution (ps lstart). A (pid, token) pair
// still names one process, because macOS hands out PIDs sequentially up to
// 99999 and cannot cycle back to the same PID within a second.
//
// recordJobAnchors uses fact 1: while the leader is confirmed alive, it
// records every process in session L as an anchor, keyed by PID and start
// token. Later, if an anchor is still the same process (same start token)
// and still has sid == L, it has been in the original session L the whole
// time, because a process's sid never changes back to L. So by fact 2 the
// session called L right now is the original one, and every process
// currently in it is this session's job. That includes jobs forked after the
// snapshot. anchoredSessionJob applies this check to one process at a time
// and adds each process it proves as a new anchor, so killing an anchor does
// not strand the members after it.
//
// No clock comparisons are involved. With no live anchor, nothing is proven
// and nothing is signalled. Anchors live in memory only: if a leader dies
// while agentd is down, the restore path has no anchors for it and its jobs
// are left alone.

// jobAnchorRefresh is the minimum interval between periodic anchor
// snapshots (refreshJobAnchors). A job that starts and loses every anchored
// ancestor within one interval, before the leader dies, is not reaped.
const jobAnchorRefresh = 10 * time.Second

// jobAnchorSet is the anchor snapshot for one session.
type jobAnchorSet struct {
	leader      int
	leaderToken string         // the leader's recorded start token
	members     map[int]string // pid -> start token
	// sealed is set when a reap of the session starts. A snapshot whose scan
	// began earlier must not then replace the anchors the reap has chained.
	sealed bool
}

// recordJobAnchors snapshots the members of sess's session as anchors. See
// recordJobAnchorsFor.
func (m *Manager) recordJobAnchors(sess *Session) {
	m.recordJobAnchorsFor([]*Session{sess})
}

// recordJobAnchorsFor snapshots the members of each session as anchors, from
// one process listing where the platform supports it (listMembersOf). For
// each session it records nothing unless the leader is confirmed alive after
// the scan, which proves every member seen in session L during the scan was
// in the original session. It is a no-op where anchors are not used.
func (m *Manager) recordJobAnchorsFor(sessions []*Session) {
	if m.jobAnchors == nil || m.procIdentity == nil {
		return
	}
	var eligible []*Session
	var leaders []int
	for _, sess := range sessions {
		if sess.AgentPID > 1 && sess.ID != "" && isNumericToken(sess.AgentStartToken) {
			eligible = append(eligible, sess)
			leaders = append(leaders, sess.AgentPID)
		}
	}
	if len(eligible) == 0 {
		return
	}
	byLeader, err := m.membersOf(leaders)
	if err != nil {
		slog.Debug("job anchor scan failed", "leaders", leaders, "error", err)
		return
	}
	for _, sess := range eligible {
		leader := sess.AgentPID
		found := make(map[int]string)
		for _, mem := range byLeader[leader] {
			if mem.PID == leader || mem.PID <= 1 || mem.Ident.Zombie || !isNumericToken(mem.Ident.StartToken) {
				continue
			}
			// A pgid match alone is not enough: anchors must be in session
			// L. This getsid runs before the leader check below, so a
			// member seen in session L then was in the original session.
			if sid, err := getsid(mem.PID); err != nil || sid != leader {
				continue
			}
			found[mem.PID] = mem.Ident.StartToken
		}
		if !m.leaderAliveNow(sess) {
			continue
		}
		m.commitJobAnchors(sess, found)
	}
}

// membersOf lists session members for each leader: in one scan through
// listMembersOf when set, otherwise one listSessionMembers call per leader.
func (m *Manager) membersOf(leaders []int) (map[int][]sessionMember, error) {
	if m.listMembersOf != nil {
		return m.listMembersOf(leaders)
	}
	if m.listSessionMembers == nil {
		return nil, errGroupScanUnsupported
	}
	out := make(map[int][]sessionMember, len(leaders))
	for _, l := range leaders {
		mems, err := m.listSessionMembers(l)
		if err != nil {
			return nil, err
		}
		out[l] = mems
	}
	return out, nil
}

// commitJobAnchors stores found as sess's anchors. Nothing is stored for a
// session that has left the store (so a snapshot racing Destroy cannot
// re-create anchors after forgetJobAnchors), and a sealed set is kept as is.
func (m *Manager) commitJobAnchors(sess *Session, found map[int]string) {
	m.anchorMu.Lock()
	defer m.anchorMu.Unlock()
	// Destroy deletes the record before forgetSession takes anchorMu, so
	// checking the store under the lock closes that race.
	if m.store != nil {
		if _, ok := m.store.Get(sess.ID); !ok {
			return
		}
	}
	set := m.jobAnchors[sess.ID]
	if set != nil && set.sealed {
		return
	}
	if set == nil || set.leader != sess.AgentPID {
		set = &jobAnchorSet{leader: sess.AgentPID}
		m.jobAnchors[sess.ID] = set
	}
	set.leaderToken = sess.AgentStartToken
	// Replace rather than merge: an anchor missing from this scan has exited
	// or left the session.
	set.members = found
}

// sealJobAnchors freezes sess's anchor set when a reap starts; see
// jobAnchorSet.sealed.
func (m *Manager) sealJobAnchors(id string) {
	if m.jobAnchors == nil {
		return
	}
	m.anchorMu.Lock()
	if set := m.jobAnchors[id]; set != nil {
		set.sealed = true
	}
	m.anchorMu.Unlock()
}

// leaderAliveNow reports whether sess's leader is, at this moment, the
// process agentd spawned. It reads the identity directly (no cache) and
// requires a numeric start token, because anchors depend on it.
func (m *Manager) leaderAliveNow(sess *Session) bool {
	if m.processAlive == nil || !m.processAlive(sess.AgentPID) {
		return false
	}
	if bootIDsDiffer(sess.AgentBootID, m.bootID) {
		return false
	}
	id, err := m.procIdentity(sess.AgentPID)
	return err == nil && !id.Zombie && id.StartToken == sess.AgentStartToken
}

// refreshJobAnchors snapshots anchors for the running sessions, at most once
// per jobAnchorRefresh. The Monitor calls it on every tick.
func (m *Manager) refreshJobAnchors(sessions []*Session) {
	if m.jobAnchors == nil {
		return
	}
	now := time.Now()
	m.anchorMu.Lock()
	due := now.Sub(m.anchorsRefreshed) >= jobAnchorRefresh
	if due {
		m.anchorsRefreshed = now
	}
	m.anchorMu.Unlock()
	if !due {
		return
	}
	var running []*Session
	for _, sess := range sessions {
		if sess.State == StateRunning {
			running = append(running, sess)
		}
	}
	m.recordJobAnchorsFor(running)
}

// refreshJobAnchorsAsync runs refreshJobAnchors on its own goroutine, so a
// slow ps(1) never holds up the Monitor's tick. A refresh still in flight
// makes this call a no-op.
func (m *Manager) refreshJobAnchorsAsync(sessions []*Session) {
	if m.jobAnchors == nil || !m.anchorRefreshing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer m.anchorRefreshing.Store(false)
		m.refreshJobAnchors(sessions)
	}()
}

// forgetJobAnchors drops sess's anchors once the session is removed.
func (m *Manager) forgetJobAnchors(id string) {
	if m.jobAnchors == nil {
		return
	}
	m.anchorMu.Lock()
	delete(m.jobAnchors, id)
	m.anchorMu.Unlock()
}

// anchoredSessionJob is the sessionMarker used where environments cannot be
// read. It reports whether pid is proven to be in the original session of
// sessionID's leader: pid has sid == L, and some anchor is still the same
// process and still in session L. Reads happen in this order:
//
//  1. pid's start token, then getsid(pid) == L
//  2. for an anchor: getsid(anchor) == L, then its identity, which must not
//     be a zombie and must have the recorded start token. The anchor was
//     therefore in the original
//     session from the snapshot until after step 1.
//  3. pid's start token again, unchanged, so step 1 saw this same process.
//
// pid is then added as an anchor.
func (m *Manager) anchoredSessionJob(pid int, sessionID string) (bool, error) {
	if m.procIdentity == nil {
		return false, nil
	}
	m.anchorMu.Lock()
	set := m.jobAnchors[sessionID]
	var leader int
	var leaderToken string
	anchors := make(map[int]string)
	if set != nil {
		leader, leaderToken = set.leader, set.leaderToken
		for p, tok := range set.members {
			anchors[p] = tok
		}
	}
	m.anchorMu.Unlock()
	if leader <= 1 || len(anchors) == 0 {
		return false, nil
	}
	// Defence in depth: if PID L is held by anything other than the
	// recorded leader (alive or its zombie), the session ID may have been
	// reused, so prove nothing. reapSessionJobs checks this too
	// (leaderPIDHeld), but only when the leader is unconfirmed.
	if m.processAlive != nil && m.processAlive(leader) {
		id, err := m.procIdentity(leader)
		if err != nil || id.StartToken != leaderToken {
			return false, err
		}
	}

	before, err := m.procIdentity(pid)
	if err != nil || !isNumericToken(before.StartToken) {
		return false, err
	}
	if sid, err := getsid(pid); err != nil || sid != leader {
		return false, err
	}
	// Try pid itself first: once proven it is its own anchor, which saves a
	// ps call per other anchor on the re-check right before its kill.
	order := make([]int, 0, len(anchors))
	if _, ok := anchors[pid]; ok {
		order = append(order, pid)
	}
	for a := range anchors {
		if a != pid {
			order = append(order, a)
		}
	}
	proven := false
	var gone []int
	for _, a := range order {
		tok := anchors[a]
		if sid, err := getsid(a); err != nil || sid != leader {
			gone = append(gone, a)
			continue
		}
		id, err := m.procIdentity(a)
		// A zombie anchor proves nothing: whether it still pins the session
		// is a kernel detail this does not rely on.
		if err != nil || id.Zombie || id.StartToken != tok {
			gone = append(gone, a)
			continue
		}
		proven = true
		break
	}
	after, err := m.procIdentity(pid)
	stable := err == nil && after.StartToken == before.StartToken

	m.anchorMu.Lock()
	defer m.anchorMu.Unlock()
	if set = m.jobAnchors[sessionID]; set == nil || set.leader != leader {
		return false, nil
	}
	for _, a := range gone {
		if set.members[a] == anchors[a] {
			delete(set.members, a)
		}
	}
	if !proven || !stable {
		return false, nil
	}
	set.members[pid] = before.StartToken
	return true, nil
}
