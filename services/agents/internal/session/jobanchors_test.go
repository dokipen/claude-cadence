//go:build unix

package session

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

// Tests in this file swap package globals through orphanMgr, so they must
// not call t.Parallel.

// inSession returns a fakeProc in the leader's session (sid L) but its own
// process group, carrying no environment marker: anchors must not need one.
func inSession(pid int, start string) *fakeProc {
	return &fakeProc{pgid: pid, sid: orphanLeader, ident: ProcIdentity{StartToken: start}}
}

// anchorMgr returns an orphanMgr wired for job anchors (the macOS path).
// Set *leaderAlive to false to simulate the leader's death.
func anchorMgr(t *testing.T, sess *Session, procs map[int]*fakeProc, passes ...[]int) (*Manager, *[]int, *bool) {
	t.Helper()
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, procs, passes...)
	alive := true
	m.processAlive = func(pid int) bool {
		if pid == orphanLeader {
			return alive
		}
		_, ok := procs[pid]
		return ok
	}
	m.procIdentity = func(pid int) (ProcIdentity, error) {
		if pid == orphanLeader {
			if !alive {
				return ProcIdentity{}, errors.New("no such process")
			}
			return ProcIdentity{StartToken: orphanToken}, nil
		}
		if p, ok := procs[pid]; ok {
			return p.ident, nil
		}
		return ProcIdentity{}, errors.New("no such process")
	}
	m.jobAnchors = make(map[string]*jobAnchorSet)
	m.sessionMarker = m.anchoredSessionJob
	m.store.Add(sess)
	return m, killed, &alive
}

func anchorPIDs(m *Manager, id string) []int {
	m.anchorMu.Lock()
	defer m.anchorMu.Unlock()
	var out []int
	if set := m.jobAnchors[id]; set != nil {
		for p := range set.members {
			out = append(out, p)
		}
	}
	return sorted(out)
}

func TestJobAnchors_DeadLeaderJobsReaped(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{
		5001: inGroup("200", ""),
		5002: inSession(5002, "200"), // job-controlled job
	}
	m, killed, alive := anchorMgr(t, sess, procs, []int{5001, 5002})
	m.recordJobAnchors(sess)
	if got, want := anchorPIDs(m, sess.ID), []int{5001, 5002}; !reflect.DeepEqual(got, want) {
		t.Fatalf("anchors %v, want %v", got, want)
	}

	*alive = false
	// Forked after the snapshot, while the original session still exists.
	procs[5003] = inGroup("300", "")
	m.listSessionMembers = listFrom(procs, []int{5001, 5002, 5003})

	m.reapAgentGroup(sess, "test")
	if want := []int{5001, 5002, 5003}; !reflect.DeepEqual(sorted(*killed), want) {
		t.Errorf("killed %v, want %v", *killed, want)
	}
}

func TestJobAnchors_NoSnapshotSignalsNothing(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, killed, alive := anchorMgr(t, sess, procs, []int{5001})
	*alive = false
	m.reapAgentGroup(sess, "test")
	if len(*killed) != 0 {
		t.Errorf("killed %v, want nothing", *killed)
	}
}

func TestJobAnchors_NotRecordedWhileLeaderDead(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, _, alive := anchorMgr(t, sess, procs, []int{5001})
	*alive = false
	m.recordJobAnchors(sess)
	if got := anchorPIDs(m, sess.ID); len(got) != 0 {
		t.Errorf("anchors %v recorded with a dead leader", got)
	}
}

func TestJobAnchors_LeaderTokenMismatchRecordsNothing(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, _, _ := anchorMgr(t, sess, procs, []int{5001})
	// The leader PID is held by a different process (PID reuse).
	m.procIdentity = func(pid int) (ProcIdentity, error) {
		if pid == orphanLeader {
			return ProcIdentity{StartToken: "999"}, nil
		}
		return procs[pid].ident, nil
	}
	m.recordJobAnchors(sess)
	if got := anchorPIDs(m, sess.ID); len(got) != 0 {
		t.Errorf("anchors %v recorded for a reused leader PID", got)
	}
}

// PID-reuse test: every anchor has died and the session ID was reused by a
// new, unrelated session. Its members must not be signalled.
func TestJobAnchors_ReusedSessionIDSignalsNothing(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, killed, alive := anchorMgr(t, sess, procs, []int{5001})
	m.recordJobAnchors(sess)

	*alive = false
	delete(procs, 5001)
	// A process that reused anchor 5001's PID (new start token) and one more
	// process, both in a new session that reused ID L.
	procs[5001] = inGroup("400", "")
	procs[5009] = inGroup("400", "")
	m.listSessionMembers = listFrom(procs, []int{5001, 5009})

	m.reapAgentGroup(sess, "test")
	if len(*killed) != 0 {
		t.Errorf("killed %v in a reused session", *killed)
	}
	if got := anchorPIDs(m, sess.ID); len(got) != 0 {
		t.Errorf("stale anchors %v not pruned", got)
	}
}

func TestJobAnchors_AnchorThatLeftSessionProvesNothing(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, killed, alive := anchorMgr(t, sess, procs, []int{5001})
	m.recordJobAnchors(sess)

	*alive = false
	// The anchor called setsid: same process, but no longer in session L.
	procs[5001] = &fakeProc{pgid: 5001, sid: 5001, ident: ProcIdentity{StartToken: "200"}}
	procs[5009] = inGroup("400", "")
	m.listSessionMembers = listFrom(procs, []int{5009})

	m.reapAgentGroup(sess, "test")
	if len(*killed) != 0 {
		t.Errorf("killed %v without a live anchor in the session", *killed)
	}
}

func TestJobAnchors_ZombieAnchorProvesNothing(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, killed, alive := anchorMgr(t, sess, procs, []int{5001})
	m.recordJobAnchors(sess)

	*alive = false
	procs[5001].ident.Zombie = true
	procs[5009] = inGroup("400", "")
	m.listSessionMembers = listFrom(procs, []int{5001, 5009})

	m.reapAgentGroup(sess, "test")
	if len(*killed) != 0 {
		t.Errorf("killed %v with only a zombie anchor", *killed)
	}
}

func TestJobAnchors_OtherSessionsAnchorsDoNotApply(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, killed, alive := anchorMgr(t, sess, procs, []int{5001})
	m.recordJobAnchors(sess)

	other := &Session{ID: "sess-b", AgentPID: orphanLeader, AgentStartToken: orphanToken}
	*alive = false
	m.reapAgentGroup(other, "test")
	if len(*killed) != 0 {
		t.Errorf("killed %v using another session's anchors", *killed)
	}
}

// A job forked by a job being killed is caught in the next pass because the
// witness keeps an anchor alive until a pass finds nothing new.
func TestJobAnchors_WitnessCoversLateForks(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{
		5001: inGroup("200", ""),
		5002: inGroup("200", ""),
	}
	m, killed, alive := anchorMgr(t, sess, procs, []int{5001, 5002})
	m.recordJobAnchors(sess)
	*alive = false

	// Second pass: 5002 had forked 5010 just before it died. Every original
	// anchor except the witness is gone by then.
	pass := 0
	m.listSessionMembers = func(int) ([]sessionMember, error) {
		pass++
		if pass == 2 {
			procs[5010] = inGroup("300", "")
		}
		var ids []int
		for pid := range procs {
			ids = append(ids, pid)
		}
		return listFrom(procs, sorted(ids))(orphanLeader)
	}

	m.reapAgentGroup(sess, "test")
	if want := []int{5001, 5002, 5010}; !reflect.DeepEqual(sorted(*killed), want) {
		t.Errorf("killed %v, want %v", *killed, want)
	}
	if (*killed)[len(*killed)-1] != 5001 {
		t.Errorf("witness 5001 not killed last: %v", *killed)
	}
}

func TestJobAnchors_RefreshIsRateLimitedAndRunningOnly(t *testing.T) {
	sess := orphanSession()
	sess.State = StateRunning
	stopped := &Session{ID: "sess-s", State: StateStopped, AgentPID: orphanLeader, AgentStartToken: orphanToken}
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, _, _ := anchorMgr(t, sess, procs, []int{5001})
	scans := 0
	inner := m.listSessionMembers
	m.listSessionMembers = func(l int) ([]sessionMember, error) { scans++; return inner(l) }

	m.refreshJobAnchors([]*Session{sess, stopped})
	m.refreshJobAnchors([]*Session{sess, stopped})
	if scans != 1 {
		t.Errorf("scans = %d, want 1 (rate limit, running sessions only)", scans)
	}
	m.anchorMu.Lock()
	m.anchorsRefreshed = time.Now().Add(-jobAnchorRefresh)
	m.anchorMu.Unlock()
	m.refreshJobAnchors([]*Session{sess})
	if scans != 2 {
		t.Errorf("scans = %d after interval, want 2", scans)
	}
}

func TestJobAnchors_ForgetDropsAnchors(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, _, _ := anchorMgr(t, sess, procs, []int{5001})
	m.recordJobAnchors(sess)
	m.forgetSession(sess)
	if got := anchorPIDs(m, sess.ID); len(got) != 0 {
		t.Errorf("anchors %v survive forgetSession", got)
	}
}

func TestJobAnchors_DisabledIsNoOp(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, _, _ := anchorMgr(t, sess, procs, []int{5001})
	m.jobAnchors = nil
	m.recordJobAnchors(sess)
	m.refreshJobAnchors([]*Session{sess})
	m.forgetJobAnchors(sess.ID)
	if ok, _ := m.anchoredSessionJob(5001, sess.ID); ok {
		t.Error("anchoredSessionJob proved a job with anchors disabled")
	}
}

// A process listed only because its pgid equals L, but whose sid differs,
// is never killed even while a live anchor proves session L.
func TestJobAnchors_PgidOnlyMatchRejectedWithLiveAnchor(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, killed, alive := anchorMgr(t, sess, procs, []int{5001})
	m.recordJobAnchors(sess)
	*alive = false
	procs[5009] = &fakeProc{pgid: orphanLeader, sid: 9999, ident: ProcIdentity{StartToken: "300"}}
	m.listSessionMembers = listFrom(procs, []int{5009, 5001})

	m.reapAgentGroup(sess, "test")
	for _, pid := range *killed {
		if pid == 5009 {
			t.Fatalf("killed %d, whose sid is not L", pid)
		}
	}
	if want := []int{5001}; !reflect.DeepEqual(*killed, want) {
		t.Errorf("killed %v, want %v", *killed, want)
	}
}

// A pid whose start token changes between the reads around the anchor check
// was recycled mid-proof: it is neither proven nor added as an anchor.
func TestJobAnchors_UnstablePIDNotProven(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, _, alive := anchorMgr(t, sess, procs, []int{5001})
	m.recordJobAnchors(sess)
	*alive = false
	procs[5009] = inGroup("300", "")
	inner := m.procIdentity
	calls := 0
	m.procIdentity = func(pid int) (ProcIdentity, error) {
		if pid == 5009 {
			calls++
			if calls > 1 {
				return ProcIdentity{StartToken: "301"}, nil
			}
		}
		return inner(pid)
	}
	if ok, _ := m.anchoredSessionJob(5009, sess.ID); ok {
		t.Error("proved a pid whose start token changed mid-check")
	}
	for _, p := range anchorPIDs(m, sess.ID) {
		if p == 5009 {
			t.Error("unstable pid added as an anchor")
		}
	}
}

// PID L held by a process other than the recorded leader (a possible
// session-ID reuse) blocks every proof, even with a live anchor.
func TestJobAnchors_LeaderPIDReusedProvesNothing(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, _, _ := anchorMgr(t, sess, procs, []int{5001})
	m.recordJobAnchors(sess)
	inner := m.procIdentity
	m.procIdentity = func(pid int) (ProcIdentity, error) {
		if pid == orphanLeader {
			return ProcIdentity{StartToken: "999"}, nil
		}
		return inner(pid)
	}
	if ok, _ := m.anchoredSessionJob(5001, sess.ID); ok {
		t.Error("proved a job while PID L belongs to another process")
	}
}

func TestJobAnchors_RecordFilters(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{
		5001:         inGroup("200", ""),
		5002:         {pgid: orphanLeader, sid: orphanLeader, ident: ProcIdentity{StartToken: "200", Zombie: true}},
		5003:         inGroup("legacy", ""),
		5004:         {pgid: orphanLeader, sid: 9999, ident: ProcIdentity{StartToken: "200"}}, // pgid only
		1:            inGroup("200", ""),
		orphanLeader: inGroup(orphanToken, ""),
		5005:         inSession(5005, "200"),
	}
	m, _, _ := anchorMgr(t, sess, procs, []int{5001, 5002, 5003, 5004, 1, orphanLeader, 5005})
	m.recordJobAnchors(sess)
	if got, want := anchorPIDs(m, sess.ID), []int{5001, 5005}; !reflect.DeepEqual(got, want) {
		t.Errorf("anchors %v, want %v", got, want)
	}

	// A scan error keeps the previous snapshot.
	m.listSessionMembers = func(int) ([]sessionMember, error) { return nil, errors.New("ps failed") }
	m.recordJobAnchors(sess)
	if got, want := anchorPIDs(m, sess.ID), []int{5001, 5005}; !reflect.DeepEqual(got, want) {
		t.Errorf("after scan error: anchors %v, want %v", got, want)
	}

	// A later scan replaces the set: exited anchors drop out.
	delete(procs, 5001)
	m.listSessionMembers = listFrom(procs, []int{5005})
	m.recordJobAnchors(sess)
	if got, want := anchorPIDs(m, sess.ID), []int{5005}; !reflect.DeepEqual(got, want) {
		t.Errorf("after rescan: anchors %v, want %v", got, want)
	}

	// A new leader PID for the same session ID starts a fresh set.
	m.anchorMu.Lock()
	m.jobAnchors[sess.ID].leader = 1234
	m.anchorMu.Unlock()
	m.recordJobAnchors(sess)
	m.anchorMu.Lock()
	if l := m.jobAnchors[sess.ID].leader; l != orphanLeader {
		t.Errorf("leader %d, want %d", l, orphanLeader)
	}
	m.anchorMu.Unlock()
}

// Once a reap starts, a snapshot (e.g. a slow Monitor scan that passed its
// leader check before the leader died) must not replace chained anchors.
func TestJobAnchors_SealedSetNotReplaced(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", ""), 5002: inGroup("200", "")}
	m, _, _ := anchorMgr(t, sess, procs, []int{5001, 5002})
	m.recordJobAnchors(sess)
	m.sealJobAnchors(sess.ID)
	m.listSessionMembers = listFrom(procs, []int{5002})
	m.recordJobAnchors(sess)
	if got, want := anchorPIDs(m, sess.ID), []int{5001, 5002}; !reflect.DeepEqual(got, want) {
		t.Errorf("sealed anchors %v, want %v", got, want)
	}
}

// A snapshot finishing after Destroy removed the record must not re-create
// anchors that forgetSession already dropped.
func TestJobAnchors_NoCommitAfterRecordRemoved(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, _, _ := anchorMgr(t, sess, procs, []int{5001})
	m.store.Delete(sess.ID)
	m.forgetSession(sess)
	m.recordJobAnchors(sess)
	if got := anchorPIDs(m, sess.ID); len(got) != 0 {
		t.Errorf("anchors %v re-created for a removed session", got)
	}
}

func TestJobAnchors_RefreshAsyncSkipsWhileInFlight(t *testing.T) {
	sess := orphanSession()
	sess.State = StateRunning
	procs := map[int]*fakeProc{5001: inGroup("200", "")}
	m, _, _ := anchorMgr(t, sess, procs, []int{5001})
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	inner := m.listSessionMembers
	m.listSessionMembers = func(l int) ([]sessionMember, error) {
		started <- struct{}{}
		<-release
		return inner(l)
	}
	m.refreshJobAnchorsAsync([]*Session{sess})
	<-started
	m.anchorMu.Lock()
	m.anchorsRefreshed = time.Time{} // due again
	m.anchorMu.Unlock()
	m.refreshJobAnchorsAsync([]*Session{sess}) // in flight: no-op
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for m.anchorRefreshing.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(started) != 0 {
		t.Errorf("a second refresh ran while one was in flight")
	}
	if got := anchorPIDs(m, sess.ID); !reflect.DeepEqual(got, []int{5001}) {
		t.Errorf("anchors %v after async refresh", got)
	}
}

// listFrom returns a listSessionMembers that reports the given pids that are
// still in procs.
func listFrom(procs map[int]*fakeProc, pids []int) func(int) ([]sessionMember, error) {
	return func(int) ([]sessionMember, error) {
		var out []sessionMember
		for _, pid := range pids {
			if p, ok := procs[pid]; ok {
				out = append(out, sessionMember{PID: pid, Ident: p.ident})
			}
		}
		return out, nil
	}
}
