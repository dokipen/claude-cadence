//go:build unix

package session

import (
	"errors"
	"reflect"
	"sort"
	"syscall"
	"testing"
)

// Tests in this file swap the getpgid, getsid and sysKill package globals,
// so they must not call t.Parallel.

const (
	orphanLeader = 4242
	orphanToken  = "100"
)

type fakeProc struct {
	pgid, sid int
	ident     ProcIdentity
	marker    string // AGENTD_SESSION_ID value, "" for none
}

// inGroup returns a fakeProc in the leader's process group and session.
func inGroup(start, marker string) *fakeProc {
	return &fakeProc{pgid: orphanLeader, sid: orphanLeader, ident: ProcIdentity{StartToken: start}, marker: marker}
}

// orphanMgr returns a Manager whose process table is procs. Each scan pass
// returns the next entry of passes (pids looked up in procs), repeating the
// last one. Verified kills are recorded instead of sent; a killed pid
// disappears.
func orphanMgr(t *testing.T, sess *Session, leaderAlive bool, leaderIdent ProcIdentity,
	procs map[int]*fakeProc, passes ...[]int) (*Manager, *[]int) {
	t.Helper()
	m := newTestManager(map[string]bool{}, map[int]bool{orphanLeader: leaderAlive})
	m.killProcessGroup = func(int) error { t.Error("unexpected group kill"); return nil }
	m.procIdentity = func(pid int) (ProcIdentity, error) {
		if pid == orphanLeader {
			return leaderIdent, nil
		}
		if p, ok := procs[pid]; ok {
			return p.ident, nil
		}
		return ProcIdentity{}, errors.New("no such process")
	}
	pass := 0
	m.listSessionMembers = func(leader int) ([]sessionMember, error) {
		if leader != orphanLeader {
			t.Errorf("scanned leader %d, want %d", leader, orphanLeader)
		}
		pids := passes[min(pass, len(passes)-1)]
		pass++
		var out []sessionMember
		for _, pid := range pids {
			if p, ok := procs[pid]; ok {
				out = append(out, sessionMember{PID: pid, Ident: p.ident})
			}
		}
		return out, nil
	}
	m.sessionMarker = func(pid int, id string) (bool, error) {
		p, ok := procs[pid]
		if !ok {
			return false, errors.New("no such process")
		}
		return p.marker == id, nil
	}
	var killed []int
	m.killVerified = func(pid int, verify func() bool) error {
		if !verify() {
			return errNotVerified
		}
		killed = append(killed, pid)
		delete(procs, pid)
		return nil
	}
	origPgid, origSid, origKill := getpgid, getsid, sysKill
	getpgid = func(pid int) (int, error) {
		if p, ok := procs[pid]; ok {
			return p.pgid, nil
		}
		return 0, syscall.ESRCH
	}
	getsid = func(pid int) (int, error) {
		if p, ok := procs[pid]; ok {
			return p.sid, nil
		}
		return 0, syscall.ESRCH
	}
	// Never signal real processes; the fake leader pid has no other owner.
	sysKill = func(pid int, sig syscall.Signal) error {
		if sig != 0 {
			t.Errorf("unexpected real signal %v to %d", sig, pid)
		}
		return syscall.ESRCH
	}
	t.Cleanup(func() { getpgid, getsid, sysKill = origPgid, origSid, origKill })
	return m, &killed
}

func orphanSession() *Session {
	return &Session{ID: "sess-a", AgentPID: orphanLeader, AgentStartToken: orphanToken}
}

func sorted(pids []int) []int {
	out := append([]int(nil), pids...)
	sort.Ints(out)
	return out
}

func TestReapSessionJobs_KillsOnlyVerifiedMembers(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{
		5001: inGroup("200", "sess-a"),
		5002: inGroup("100", "sess-a"), // same tick as leader
		5003: inGroup("200", ""),       // no marker: reused group/session ID
		5004: inGroup("200", "sess-b"), // other session
		5005: inGroup("99", "sess-a"),  // started before leader
		5006: {pgid: orphanLeader, sid: orphanLeader, ident: ProcIdentity{StartToken: "200", Zombie: true}, marker: "sess-a"},
		5007: {pgid: 7777, sid: 7777, ident: ProcIdentity{StartToken: "200"}, marker: "sess-a"},         // left since the scan
		5008: {pgid: 5008, sid: orphanLeader, ident: ProcIdentity{StartToken: "200"}, marker: "sess-a"}, // job-controlled job
		1:    inGroup("200", "sess-a"),
	}
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, procs,
		[]int{5001, 5002, 5003, 5004, 5005, 5006, 5007, 5008, 1})

	m.reapAgentGroup(sess, "test")

	if want := []int{5001, 5002, 5008}; !reflect.DeepEqual(sorted(*killed), want) {
		t.Errorf("killed %v, want %v", *killed, want)
	}
}

func TestReapSessionJobs_LeaderPIDHeldSignalsNothing(t *testing.T) {
	for name, ident := range map[string]ProcIdentity{
		"leader alive, token mismatch (reused pid)": {StartToken: "999"},
		"zombie that is not our leader":             {StartToken: "999", Zombie: true},
	} {
		t.Run(name, func(t *testing.T) {
			sess := orphanSession()
			procs := map[int]*fakeProc{5001: inGroup("200", "sess-a")}
			m, killed := orphanMgr(t, sess, true, ident, procs, []int{5001})
			m.reapAgentGroup(sess, "test")
			if len(*killed) != 0 {
				t.Errorf("killed %v, want nothing", *killed)
			}
		})
	}
}

func TestReapSessionJobs_LeaderIdentityLookupFailureSignalsNothing(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "sess-a")}
	m, killed := orphanMgr(t, sess, true, ProcIdentity{}, procs, []int{5001})
	inner := m.procIdentity
	m.procIdentity = func(pid int) (ProcIdentity, error) {
		if pid == orphanLeader {
			return ProcIdentity{}, errors.New("lookup failed")
		}
		return inner(pid)
	}
	m.reapAgentGroup(sess, "test")
	if len(*killed) != 0 {
		t.Errorf("killed %v, want nothing", *killed)
	}
}

func TestReapSessionJobs_LeaderOwnedByOtherUserSignalsNothing(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "sess-a")}
	// processAlive (kill(pid, 0) == nil) reports the leader dead, but the
	// pid exists under another user (EPERM): a reused pid.
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, procs, []int{5001})
	sysKill = func(pid int, sig syscall.Signal) error {
		if pid == orphanLeader && sig == 0 {
			return syscall.EPERM
		}
		return syscall.ESRCH
	}
	m.reapAgentGroup(sess, "test")
	if len(*killed) != 0 {
		t.Errorf("killed %v, want nothing", *killed)
	}
}

func TestReapSessionJobs_OurZombieLeaderScans(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "sess-a")}
	m, killed := orphanMgr(t, sess, true, ProcIdentity{StartToken: orphanToken, Zombie: true}, procs, []int{5001})
	m.reapAgentGroup(sess, "test")
	if want := []int{5001}; !reflect.DeepEqual(*killed, want) {
		t.Errorf("killed %v, want %v", *killed, want)
	}
}

func TestReapSessionJobs_ZombieLeaderWithLegacyTokenScans(t *testing.T) {
	sess := orphanSession()
	sess.AgentStartToken = "Mon Jan  2 15:04:05 2006" // legacy, non-numeric
	procs := map[int]*fakeProc{5001: inGroup("200", "sess-a")}
	m, killed := orphanMgr(t, sess, true, ProcIdentity{StartToken: "999", Zombie: true}, procs, []int{5001})
	m.reapAgentGroup(sess, "test")
	if want := []int{5001}; !reflect.DeepEqual(*killed, want) {
		t.Errorf("killed %v, want %v", *killed, want)
	}
}

// TestReapAgentGroup_ConfirmedLeaderAlsoKillsJobControlledJobs: a confirmed
// group kill misses jobs in their own process groups (job control), so the
// session scan runs after it. The leader itself is left to the group kill.
func TestReapAgentGroup_ConfirmedLeaderAlsoKillsJobControlledJobs(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{
		orphanLeader: inGroup(orphanToken, "sess-a"),
		5001:         {pgid: 5001, sid: orphanLeader, ident: ProcIdentity{StartToken: "200"}, marker: "sess-a"},
		5002:         {pgid: 5001, sid: orphanLeader, ident: ProcIdentity{StartToken: "201"}, marker: "sess-a"},
		5003:         {pgid: 5003, sid: orphanLeader, ident: ProcIdentity{StartToken: "200"}}, // no marker
	}
	m, killed := orphanMgr(t, sess, true, ProcIdentity{StartToken: orphanToken}, procs,
		[]int{orphanLeader, 5001, 5002, 5003})
	var groupKills []int
	m.killProcessGroup = func(pid int) error { groupKills = append(groupKills, pid); return nil }

	m.reapAgentGroup(sess, "test")

	if want := []int{orphanLeader}; !reflect.DeepEqual(groupKills, want) {
		t.Errorf("group kills %v, want %v", groupKills, want)
	}
	if want := []int{5001, 5002}; !reflect.DeepEqual(sorted(*killed), want) {
		t.Errorf("pid kills %v, want %v", *killed, want)
	}
}

// TestReapSessionJobs_LeaderHeldCheckOnlyWhenUnconfirmed: the same scan
// with the leader PID held by a live process signals nothing when the leader
// is unconfirmed. It does run right after a confirmed group kill, where the
// leader may still be dying and is skipped by pid.
func TestReapSessionJobs_LeaderHeldCheckOnlyWhenUnconfirmed(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		sess := orphanSession()
		procs := map[int]*fakeProc{5001: inGroup("200", "sess-a")}
		m, killed := orphanMgr(t, sess, true, ProcIdentity{StartToken: orphanToken}, procs, []int{orphanLeader, 5001})
		m.reapSessionJobs(sess, "test", confirmed)
		if got, want := len(*killed), map[bool]int{false: 0, true: 1}[confirmed]; got != want {
			t.Errorf("confirmed=%v: killed %v, want %d kill(s)", confirmed, *killed, want)
		}
	}
}

func TestReapSessionJobs_TokenChangedBeforeKillIsSkipped(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "sess-a")}
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, procs, []int{5001})
	inner := m.listSessionMembers
	m.listSessionMembers = func(leader int) ([]sessionMember, error) {
		members, err := inner(leader)
		// The pid is recycled between the scan and the verified kill.
		procs[5001].ident.StartToken = "300"
		return members, err
	}
	m.reapAgentGroup(sess, "test")
	if len(*killed) != 0 {
		t.Errorf("killed %v, want nothing", *killed)
	}
}

func TestReapSessionJobs_RepeatsPassesForNewMembers(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{
		5001: inGroup("200", "sess-a"),
		5002: inGroup("201", "sess-a"),
	}
	// 5002 is forked by 5001 during the first pass.
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, procs, []int{5001}, []int{5002}, []int{})
	m.reapAgentGroup(sess, "test")
	if want := []int{5001, 5002}; !reflect.DeepEqual(*killed, want) {
		t.Errorf("killed %v, want %v", *killed, want)
	}
}

func TestReapSessionJobs_KilledButNotYetExitedIsNotReKilled(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{5001: inGroup("200", "sess-a")}
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, procs, []int{5001})
	// The kill is sent but the process lingers (still listed and readable).
	m.killVerified = func(pid int, verify func() bool) error {
		if !verify() {
			return errNotVerified
		}
		*killed = append(*killed, pid)
		return nil
	}
	scans := 0
	inner := m.listSessionMembers
	m.listSessionMembers = func(leader int) ([]sessionMember, error) { scans++; return inner(leader) }

	m.reapAgentGroup(sess, "test")
	if want := []int{5001}; !reflect.DeepEqual(*killed, want) {
		t.Errorf("killed %v, want %v", *killed, want)
	}
	if scans != 2 {
		t.Errorf("scans = %d, want 2 (stop once a pass kills nothing new)", scans)
	}
}

func TestReapSessionJobs_StopsAfterPassCap(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{}
	var passes [][]int
	for i := 0; i < orphanReapPasses+2; i++ {
		pid := 6000 + i
		procs[pid] = inGroup("200", "sess-a")
		passes = append(passes, []int{pid}) // a new job forks every pass
	}
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, procs, passes...)
	m.reapAgentGroup(sess, "test")
	if len(*killed) != orphanReapPasses {
		t.Errorf("killed %v, want %d kills (one per pass)", *killed, orphanReapPasses)
	}
}

func TestReapSessionJobs_KillErrorContinues(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{
		5001: inGroup("200", "sess-a"),
		5002: inGroup("200", "sess-a"),
	}
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, procs, []int{5001, 5002})
	inner := m.killVerified
	m.killVerified = func(pid int, verify func() bool) error {
		if pid == 5001 {
			return errors.New("pidfd_open: EMFILE")
		}
		return inner(pid, verify)
	}
	m.reapAgentGroup(sess, "test")
	if want := []int{5002}; !reflect.DeepEqual(*killed, want) {
		t.Errorf("killed %v, want %v", *killed, want)
	}
}

func TestReapSessionJobs_NoTokenStillRequiresMarker(t *testing.T) {
	sess := orphanSession()
	sess.AgentStartToken = ""
	procs := map[int]*fakeProc{
		5001: inGroup("5", "sess-a"),
		5002: inGroup("5", ""),
	}
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, procs, []int{5001, 5002})
	m.reapAgentGroup(sess, "test")
	if want := []int{5001}; !reflect.DeepEqual(*killed, want) {
		t.Errorf("killed %v, want %v", *killed, want)
	}
}

func TestReapSessionJobs_UnsupportedPlatformSignalsNothing(t *testing.T) {
	sess := orphanSession()
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, map[int]*fakeProc{}, []int{})
	m.listSessionMembers = func(int) ([]sessionMember, error) { return nil, errGroupScanUnsupported }
	m.reapAgentGroup(sess, "test")
	if len(*killed) != 0 {
		t.Errorf("killed %v, want nothing", *killed)
	}
}

func TestTokenNotBefore(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"200", "100", true},
		{"100", "100", true},
		{"99", "100", false},
		{"1000", "999", true}, // numeric, not lexical
		{"x", "1", false},
	}
	for _, c := range cases {
		if got := tokenNotBefore(c.a, c.b); got != c.want {
			t.Errorf("tokenNotBefore(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
