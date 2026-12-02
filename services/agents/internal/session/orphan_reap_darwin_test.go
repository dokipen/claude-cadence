//go:build darwin

package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
)

// darwinLeader is a setsid'd shell, standing in for an agent, that starts
// two SIGHUP-immune background jobs and then blocks on stdin:
//   - one in the leader's own process group
//   - one under job control (set -m), in its own group but in the
//     leader's session
type darwinLeader struct {
	pid      int
	token    string
	job      int
	jobCtl   int
	stdin    func()
	waitDone func()
}

func startDarwinLeader(t *testing.T) *darwinLeader {
	t.Helper()
	dir := t.TempDir()
	job, jobCtl := filepath.Join(dir, "job.pid"), filepath.Join(dir, "jobctl.pid")
	bg := `(trap "" HUP; exec sleep 1000 </dev/null >/dev/null 2>&1) &`
	script := bg + " echo $! > " + job + "; set -m; " + bg + " echo $! > " + jobCtl + "; set +m; read _"
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	l := &darwinLeader{pid: cmd.Process.Pid}
	t.Cleanup(func() { _ = syscall.Kill(l.pid, syscall.SIGKILL) })
	l.job = waitForPidfile(t, job)
	l.jobCtl = waitForPidfile(t, jobCtl)
	killOnCleanup(t, l.job)
	killOnCleanup(t, l.jobCtl)
	id, err := readProcIdentity(l.pid)
	if err != nil {
		t.Fatalf("readProcIdentity: %v", err)
	}
	l.token = id.StartToken
	if pg, _ := syscall.Getpgid(l.jobCtl); pg == l.pid {
		t.Fatalf("job-controlled job %d is in the leader's group; test setup is wrong", l.jobCtl)
	}
	l.stdin = func() { _, _ = in.Write([]byte("go\n")); _ = in.Close() }
	l.waitDone = func() { _ = cmd.Wait() }
	return l
}

// kill makes the leader exit and reaps it, leaving its jobs orphaned.
func (l *darwinLeader) kill(t *testing.T) {
	t.Helper()
	l.stdin()
	l.waitDone()
	if !pidDead(l.pid) {
		t.Fatalf("leader %d still alive after Wait", l.pid)
	}
	for _, pid := range []int{l.job, l.jobCtl} {
		if pidDead(pid) {
			t.Fatalf("job %d died with its leader; test setup is wrong", pid)
		}
		if sid, err := syscall.Getsid(pid); err != nil || sid != l.pid {
			t.Fatalf("job %d sid = %d (%v), want %d", pid, sid, err, l.pid)
		}
	}
}

// spawnOutsider starts a sleep in its own session, outside any agent.
func spawnOutsider(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "1000")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	go func() { _ = cmd.Wait() }()
	killOnCleanup(t, cmd.Process.Pid)
	return cmd.Process.Pid
}

func darwinSession(t *testing.T, l *darwinLeader) (*Manager, *Session) {
	t.Helper()
	m := NewManager(NewStore(), nil, nil, nil, map[string]config.Profile{}, 0)
	if m.jobAnchors == nil {
		t.Fatal("NewManager did not enable job anchors on darwin")
	}
	sess := makeSession(StateRunning)
	sess.AgentPID, sess.AgentStartToken, sess.AgentBootID = l.pid, l.token, m.bootID
	m.store.Add(sess)
	return m, sess
}

func TestDarwin_ForceDestroyReapsJobsOfDeadLeader(t *testing.T) {
	l := startDarwinLeader(t)
	outsider := spawnOutsider(t)
	m, sess := darwinSession(t, l)

	// The Monitor's periodic snapshot, taken while the leader is alive.
	m.refreshJobAnchors(m.store.List())
	l.kill(t)

	if err := m.Destroy(sess.ID, true); err != nil {
		t.Fatalf("Destroy(force=true): %v", err)
	}
	for _, pid := range []int{l.job, l.jobCtl} {
		if !waitDead(pid, 5*time.Second) {
			t.Errorf("session job %d survived forced Destroy", pid)
		}
	}
	// Sanity check only: the outsider is in its own session, so the scan
	// never lists it. Rejection of listed processes outside the original
	// session is covered by the fake tests in jobanchors_test.go, and the
	// kernel's session-ID reuse rule was checked by hand (see PR #876).
	if pidDead(outsider) {
		t.Errorf("outsider %d was signalled", outsider)
	}
}

func TestDarwin_NoSnapshotSignalsNothing(t *testing.T) {
	l := startDarwinLeader(t)
	m, sess := darwinSession(t, l)
	l.kill(t)

	if err := m.Destroy(sess.ID, true); err != nil {
		t.Fatalf("Destroy(force=true): %v", err)
	}
	for _, pid := range []int{l.job, l.jobCtl} {
		if pidDead(pid) {
			t.Errorf("job %d signalled without an anchor", pid)
		}
	}
}

// Destroy of a live session snapshots before its teardown kills the leader,
// so jobs started since the last periodic snapshot are reaped too.
func TestDarwin_ForceDestroyLiveLeaderReapsJobControlledJob(t *testing.T) {
	l := startDarwinLeader(t)
	m, sess := darwinSession(t, l)

	if err := m.Destroy(sess.ID, true); err != nil {
		t.Fatalf("Destroy(force=true): %v", err)
	}
	for _, pid := range []int{l.pid, l.job, l.jobCtl} {
		if !waitDead(pid, 5*time.Second) {
			t.Errorf("process %d survived forced Destroy", pid)
		}
	}
}

func TestListSessionMembersDefault_Darwin(t *testing.T) {
	l := startDarwinLeader(t)
	outsider := spawnOutsider(t)
	members, err := listSessionMembersDefault(l.pid)
	if err != nil {
		t.Fatalf("listSessionMembersDefault: %v", err)
	}
	got := map[int]bool{}
	for _, mem := range members {
		got[mem.PID] = true
		if !isNumericToken(mem.Ident.StartToken) {
			t.Errorf("member %d has non-numeric token %q", mem.PID, mem.Ident.StartToken)
		}
	}
	for _, pid := range []int{l.pid, l.job, l.jobCtl} {
		if !got[pid] {
			t.Errorf("member %d missing from %v", pid, members)
		}
	}
	if got[outsider] || got[os.Getpid()] {
		t.Errorf("non-member listed: %v", members)
	}
}

func TestMatchAndGroupMembers(t *testing.T) {
	list := strings.Join([]string{
		"  100   100",
		"  101   100",
		"  102   102", // sid 100 via getsid (job-controlled)
		"  103   103", // other session
		"  200   200",
		"  201   201",       // sid 200
		"  202   200 extra", // malformed
		"bogus",
		"",
	}, "\n")
	sids := map[int]int{100: 100, 101: 100, 102: 100, 103: 103, 200: 200, 201: 200}
	owner := matchMembers(list, map[int]bool{100: true, 200: true}, func(pid int) (int, error) {
		if s, ok := sids[pid]; ok {
			return s, nil
		}
		return 0, syscall.ESRCH
	})
	wantOwner := map[int]int{100: 100, 101: 100, 102: 100, 200: 200, 201: 200}
	if !reflect.DeepEqual(owner, wantOwner) {
		t.Fatalf("owner %v, want %v", owner, wantOwner)
	}

	detail := strings.Join([]string{
		"  100 Ss   Mon Jan  2 15:04:05 2006",
		"  101 S    Mon Jan  2 15:04:06 2006",
		"  102 Z    Mon Jan  2 15:04:07 2006",
		"  201 S    garbage",
		"  999 S    Mon Jan  2 15:04:07 2006", // not requested
		"",
	}, "\n")
	got := groupMembers(detail, owner)
	var s []string
	for _, l := range []int{100, 200} {
		for _, mem := range got[l] {
			s = append(s, strconv.Itoa(l)+":"+strconv.Itoa(mem.PID)+"@"+mem.Ident.StartToken+
				map[bool]string{true: "Z", false: ""}[mem.Ident.Zombie])
		}
	}
	want := "100:100@1136214245 100:101@1136214246 100:102@1136214247Z"
	if g := strings.Join(s, " "); g != want {
		t.Errorf("members %q, want %q", g, want)
	}
}

// Two leaders, one ps -A: each gets only its own members.
func TestListMembersOfDefault_TwoLeaders(t *testing.T) {
	a, b := startDarwinLeader(t), startDarwinLeader(t)
	all, err := listMembersOfDefault([]int{a.pid, b.pid})
	if err != nil {
		t.Fatalf("listMembersOfDefault: %v", err)
	}
	for _, l := range []*darwinLeader{a, b} {
		got := map[int]bool{}
		for _, mem := range all[l.pid] {
			got[mem.PID] = true
		}
		for _, pid := range []int{l.pid, l.job, l.jobCtl} {
			if !got[pid] {
				t.Errorf("leader %d: member %d missing", l.pid, pid)
			}
		}
		other := a
		if l == a {
			other = b
		}
		if got[other.job] || got[other.jobCtl] {
			t.Errorf("leader %d lists the other session's jobs", l.pid)
		}
	}
}
