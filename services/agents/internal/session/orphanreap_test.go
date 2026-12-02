//go:build unix

package session

import (
	"errors"
	"reflect"
	"sort"
	"testing"
)

// Tests in this file swap the getpgid package global, so they must not call
// t.Parallel.

const (
	orphanLeader = 4242
	orphanToken  = "100"
)

type fakeProc struct {
	pgid   int
	ident  ProcIdentity
	marker string // AGENTD_SESSION_ID value, "" for none
}

// orphanMgr returns a Manager whose process table is procs. Each scan pass
// returns the next entry of passes (pids looked up in procs), repeating the
// last one. Kills are recorded instead of sent; a killed pid disappears.
func orphanMgr(t *testing.T, sess *Session, leaderAlive bool, leaderIdent ProcIdentity,
	procs map[int]*fakeProc, passes ...[]int) (*Manager, *[]int) {
	t.Helper()
	m := newTestManager(map[string]bool{}, map[int]bool{orphanLeader: leaderAlive})
	m.killProcessGroup = func(int) error { t.Error("group kill must not be used"); return nil }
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
	m.listGroupMembers = func(pgid int) ([]groupMember, error) {
		if pgid != orphanLeader {
			t.Errorf("scanned pgid %d, want %d", pgid, orphanLeader)
		}
		pids := passes[min(pass, len(passes)-1)]
		pass++
		var out []groupMember
		for _, pid := range pids {
			if p, ok := procs[pid]; ok {
				out = append(out, groupMember{PID: pid, Ident: p.ident})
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
	m.killPID = func(pid int) error {
		killed = append(killed, pid)
		delete(procs, pid)
		return nil
	}
	orig := getpgid
	getpgid = func(pid int) (int, error) {
		if p, ok := procs[pid]; ok {
			return p.pgid, nil
		}
		return 0, errors.New("no such process")
	}
	t.Cleanup(func() { getpgid = orig })
	return m, &killed
}

func orphanSession() *Session {
	return &Session{ID: "sess-a", AgentPID: orphanLeader, AgentStartToken: orphanToken}
}

func TestReapOrphanedGroup_KillsOnlyVerifiedMembers(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{
		5001: {pgid: orphanLeader, ident: ProcIdentity{StartToken: "200"}, marker: "sess-a"},
		5002: {pgid: orphanLeader, ident: ProcIdentity{StartToken: "100"}, marker: "sess-a"}, // same tick as leader
		5003: {pgid: orphanLeader, ident: ProcIdentity{StartToken: "200"}},                   // no marker: reused pgid
		5004: {pgid: orphanLeader, ident: ProcIdentity{StartToken: "200"}, marker: "sess-b"}, // other session
		5005: {pgid: orphanLeader, ident: ProcIdentity{StartToken: "99"}, marker: "sess-a"},  // started before leader
		5006: {pgid: orphanLeader, ident: ProcIdentity{StartToken: "200", Zombie: true}, marker: "sess-a"},
		5007: {pgid: 7777, ident: ProcIdentity{StartToken: "200"}, marker: "sess-a"}, // left the group since the scan
		1:    {pgid: orphanLeader, ident: ProcIdentity{StartToken: "200"}, marker: "sess-a"},
	}
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, procs,
		[]int{5001, 5002, 5003, 5004, 5005, 5006, 5007, 1})

	m.reapAgentGroup(sess, "test")

	got := append([]int(nil), *killed...)
	sort.Ints(got)
	if want := []int{5001, 5002}; !reflect.DeepEqual(got, want) {
		t.Errorf("killed %v, want %v", got, want)
	}
}

func TestReapOrphanedGroup_LeaderPIDHeldSignalsNothing(t *testing.T) {
	for name, ident := range map[string]ProcIdentity{
		"leader alive, token mismatch (reused pid)": {StartToken: "999"},
		"zombie that is not our leader":             {StartToken: "999", Zombie: true},
	} {
		t.Run(name, func(t *testing.T) {
			sess := orphanSession()
			procs := map[int]*fakeProc{
				5001: {pgid: orphanLeader, ident: ProcIdentity{StartToken: "200"}, marker: "sess-a"},
			}
			m, killed := orphanMgr(t, sess, true, ident, procs, []int{5001})
			m.reapAgentGroup(sess, "test")
			if len(*killed) != 0 {
				t.Errorf("killed %v, want nothing", *killed)
			}
		})
	}
}

func TestReapOrphanedGroup_LeaderIdentityLookupFailureSignalsNothing(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{
		5001: {pgid: orphanLeader, ident: ProcIdentity{StartToken: "200"}, marker: "sess-a"},
	}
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

func TestReapOrphanedGroup_OurZombieLeaderScans(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{
		5001: {pgid: orphanLeader, ident: ProcIdentity{StartToken: "200"}, marker: "sess-a"},
	}
	m, killed := orphanMgr(t, sess, true, ProcIdentity{StartToken: orphanToken, Zombie: true}, procs, []int{5001})
	m.reapAgentGroup(sess, "test")
	if want := []int{5001}; !reflect.DeepEqual(*killed, want) {
		t.Errorf("killed %v, want %v", *killed, want)
	}
}

func TestReapOrphanedGroup_TokenChangedBeforeKillIsSkipped(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{
		5001: {pgid: orphanLeader, ident: ProcIdentity{StartToken: "200"}, marker: "sess-a"},
	}
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, procs, []int{5001})
	inner := m.listGroupMembers
	m.listGroupMembers = func(pgid int) ([]groupMember, error) {
		members, err := inner(pgid)
		// The pid is recycled between the scan and the pre-kill re-read.
		procs[5001].ident.StartToken = "300"
		return members, err
	}
	m.reapAgentGroup(sess, "test")
	if len(*killed) != 0 {
		t.Errorf("killed %v, want nothing", *killed)
	}
}

func TestReapOrphanedGroup_RepeatsPassesForNewMembers(t *testing.T) {
	sess := orphanSession()
	procs := map[int]*fakeProc{
		5001: {pgid: orphanLeader, ident: ProcIdentity{StartToken: "200"}, marker: "sess-a"},
		5002: {pgid: orphanLeader, ident: ProcIdentity{StartToken: "201"}, marker: "sess-a"},
	}
	// 5002 is forked by 5001 during the first pass.
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, procs, []int{5001}, []int{5002}, []int{})
	m.reapAgentGroup(sess, "test")
	if want := []int{5001, 5002}; !reflect.DeepEqual(*killed, want) {
		t.Errorf("killed %v, want %v", *killed, want)
	}
}

func TestReapOrphanedGroup_NoTokenStillRequiresMarker(t *testing.T) {
	sess := orphanSession()
	sess.AgentStartToken = ""
	procs := map[int]*fakeProc{
		5001: {pgid: orphanLeader, ident: ProcIdentity{StartToken: "5"}, marker: "sess-a"},
		5002: {pgid: orphanLeader, ident: ProcIdentity{StartToken: "5"}},
	}
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, procs, []int{5001, 5002})
	m.reapAgentGroup(sess, "test")
	if want := []int{5001}; !reflect.DeepEqual(*killed, want) {
		t.Errorf("killed %v, want %v", *killed, want)
	}
}

func TestReapOrphanedGroup_UnsupportedPlatformSignalsNothing(t *testing.T) {
	sess := orphanSession()
	m, killed := orphanMgr(t, sess, false, ProcIdentity{}, map[int]*fakeProc{}, []int{})
	m.listGroupMembers = func(int) ([]groupMember, error) { return nil, errGroupScanUnsupported }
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
