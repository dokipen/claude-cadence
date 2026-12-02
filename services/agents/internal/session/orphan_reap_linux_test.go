//go:build linux

package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

// orphanScript backgrounds a SIGHUP-immune sleep detached from the terminal
// (as `nohup cmd >log 2>&1 &` would be), records its pid in pidfile and lets
// the shell, the group leader, exit at once. The sleep stays in the leader's
// process group.
func orphanScript(pidfile string) string {
	return `(trap "" HUP; exec sleep 1000 </dev/null >/dev/null 2>&1) & echo $! > ` + pidfile
}

// spawnOrphanedGroup starts a process group whose leader exits (and is
// reaped) right away, leaving a background sleep alive in the group. env is
// appended to the child's environment. It returns the dead leader's pid and
// start token and the surviving sleep's pid.
func spawnOrphanedGroup(t *testing.T, env ...string) (leader int, token string, sleepPID int) {
	t.Helper()
	pidfile := filepath.Join(t.TempDir(), "sleep.pid")
	// The leader blocks on stdin until its identity has been read, so the
	// token is captured while it is alive without relying on timing.
	cmd := exec.Command("sh", "-c", "read _; "+orphanScript(pidfile))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(envWithoutMarker(), env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	leader = cmd.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-leader, syscall.SIGKILL) })
	id, err := readProcIdentity(leader)
	if err != nil {
		t.Fatalf("readProcIdentity: %v", err)
	}
	_, _ = stdin.Write([]byte("go\n"))
	_ = stdin.Close()
	_ = cmd.Wait() // leader exits and is reaped; the sleep survives
	sleepPID = waitForPidfile(t, pidfile)
	killOnCleanup(t, sleepPID)
	if pidDead(sleepPID) {
		t.Fatalf("background sleep %d died with its leader; test setup is wrong", sleepPID)
	}
	if !pidDead(leader) {
		t.Fatalf("leader %d still alive after Wait", leader)
	}
	return leader, id.StartToken, sleepPID
}

// envWithoutMarker is os.Environ() minus any AGENTD_SESSION_ID inherited from
// an agentd session the tests themselves may be running in.
func envWithoutMarker() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, sessionMarkerEnv+"=") {
			env = append(env, kv)
		}
	}
	return env
}

// spawnMarkedSleep starts a sleep carrying env in its own process group and
// returns its pid.
func spawnMarkedSleep(t *testing.T, env ...string) int {
	t.Helper()
	cmd := exec.Command("sleep", "1000")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(envWithoutMarker(), env...)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	go func() { _ = cmd.Wait() }()
	killOnCleanup(t, cmd.Process.Pid)
	return cmd.Process.Pid
}

// restoreRecord persists sess and restores it into a fresh Manager with no
// PTY manager, as after an agentd restart.
func restoreRecord(t *testing.T, sess *Session) *Manager {
	t.Helper()
	dir := t.TempDir()
	writeSessionFile(t, dir, sess)
	p, err := NewPersister(dir)
	if err != nil {
		t.Fatalf("NewPersister: %v", err)
	}
	defer p.Stop()
	m := NewManager(NewStore(), nil, nil, nil, map[string]config.Profile{}, 0)
	if err := m.RestoreFromPersister(p); err != nil {
		t.Fatalf("RestoreFromPersister: %v", err)
	}
	return m
}

func TestDestroy_ForceReapsOrphanedGroupWhenLeaderDead(t *testing.T) {
	sess := makeSession(StateStopped)
	leader, token, sleepPID := spawnOrphanedGroup(t, "AGENTD_SESSION_ID="+sess.ID)
	// Same marker, different process group (e.g. a job that ran setsid):
	// outside the session's group, so it must survive.
	outsider := spawnMarkedSleep(t, "AGENTD_SESSION_ID="+sess.ID)
	sess.AgentPID, sess.AgentStartToken = leader, token
	m := restoreRecord(t, sess)

	if err := m.Destroy(sess.ID, true); err != nil {
		t.Fatalf("Destroy(force=true): %v", err)
	}
	if !waitDead(sleepPID, 2*time.Second) {
		t.Errorf("background job %d survived forced Destroy after its leader %d died", sleepPID, leader)
	}
	if pidDead(outsider) {
		t.Errorf("marked process %d outside the session's group was signalled", outsider)
	}
}

// TestRestore_ReapsOrphanedGroupWhenLeaderDead covers each restore path that
// reaps: a mid-destroy record, a mid-create record, and a record skipped for
// an invalid name.
func TestRestore_ReapsOrphanedGroupWhenLeaderDead(t *testing.T) {
	for name, mk := range map[string]func() *Session{
		"destroying": func() *Session { return makeSession(StateDestroying) },
		"creating":   func() *Session { return makeSession(StateCreating) },
		"skipped invalid name": func() *Session {
			s := makeSession(StateStopped)
			s.Name = "bad name!"
			return s
		},
	} {
		t.Run(name, func(t *testing.T) {
			sess := mk()
			leader, token, sleepPID := spawnOrphanedGroup(t, "AGENTD_SESSION_ID="+sess.ID)
			sess.AgentPID, sess.AgentStartToken = leader, token
			restoreRecord(t, sess)

			if !waitDead(sleepPID, 2*time.Second) {
				t.Errorf("background job %d survived restore after its leader %d died", sleepPID, leader)
			}
		})
	}
}

// TestDestroy_LeaderPIDHeldByOtherProcessSignalsNothing models the realistic
// PID-reuse case with real processes: the recorded leader pid is held by a
// live process whose start token differs from the record (so it is not our
// leader). Even though its group members carry this session's marker,
// nothing in the group is signalled.
func TestDestroy_LeaderPIDHeldByOtherProcessSignalsNothing(t *testing.T) {
	sess := makeSession(StateStopped)
	pidfile := filepath.Join(t.TempDir(), "sleep.pid")
	cmd := exec.Command("sh", "-c", reapGroupScript(pidfile))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(envWithoutMarker(), "AGENTD_SESSION_ID="+sess.ID)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	go func() { _ = cmd.Wait() }()
	leader := cmd.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-leader, syscall.SIGKILL) })
	sleepPID := waitForPidfile(t, pidfile)
	killOnCleanup(t, sleepPID)
	id, err := readProcIdentity(leader)
	if err != nil {
		t.Fatalf("readProcIdentity: %v", err)
	}
	sess.AgentPID, sess.AgentStartToken = leader, id.StartToken+"1"
	m := restoreRecord(t, sess)

	if err := m.Destroy(sess.ID, true); err != nil {
		t.Fatalf("Destroy(force=true): %v", err)
	}
	if waitDead(leader, 500*time.Millisecond) || pidDead(sleepPID) {
		t.Error("group of a live process that reused the leader pid must not be signalled")
	}
}

// TestDestroy_OrphanedGroupWithoutMarkerIsNotSignalled models PID reuse: the
// recorded leader pid is dead and a process group with that ID exists, but
// its members do not carry this session's AGENTD_SESSION_ID, so they belong
// to some other process that reused the pid. They must not be signalled.
func TestDestroy_OrphanedGroupWithoutMarkerIsNotSignalled(t *testing.T) {
	for name, env := range map[string][]string{
		"no marker":     nil,
		"other session": {"AGENTD_SESSION_ID=" + makeSession(StateStopped).ID},
	} {
		t.Run(name, func(t *testing.T) {
			sess := makeSession(StateStopped)
			leader, token, sleepPID := spawnOrphanedGroup(t, env...)
			sess.AgentPID, sess.AgentStartToken = leader, token
			m := restoreRecord(t, sess)

			if err := m.Destroy(sess.ID, true); err != nil {
				t.Fatalf("Destroy(force=true): %v", err)
			}
			if _, ok := m.store.Get(sess.ID); ok {
				t.Error("record should be removed")
			}
			if waitDead(sleepPID, 500*time.Millisecond) {
				t.Errorf("process %d without this session's marker was signalled", sleepPID)
			}
		})
	}
}

// TestDestroy_OrphanedGroupStartedBeforeLeaderIsNotSignalled: a member that
// started before the recorded leader cannot be one of its jobs, even if it
// carries the marker, so a stale record whose token predates the group
// signals nothing.
func TestDestroy_OrphanedGroupStartedBeforeLeaderIsNotSignalled(t *testing.T) {
	sess := makeSession(StateStopped)
	leader, token, sleepPID := spawnOrphanedGroup(t, "AGENTD_SESSION_ID="+sess.ID)
	sess.AgentPID, sess.AgentStartToken = leader, token+"0" // far later start
	m := restoreRecord(t, sess)

	if err := m.Destroy(sess.ID, true); err != nil {
		t.Fatalf("Destroy(force=true): %v", err)
	}
	if waitDead(sleepPID, 500*time.Millisecond) {
		t.Errorf("process %d that started before the recorded leader was signalled", sleepPID)
	}
}

// jobControlScript runs bash with job control on (as in an interactive
// shell), so the background job gets its own process group within the
// leader's session. With leaderStays, the leader keeps running.
func jobControlScript(pidfile string, leaderStays bool) string {
	s := `set -m; (trap "" HUP; exec sleep 1000 </dev/null >/dev/null 2>&1) & echo $! > ` + pidfile
	if leaderStays {
		s += "; exec sleep 1000"
	}
	return "exec bash -c '" + s + "'"
}

// createPTYSession starts a real PTY session running command and returns
// the manager, the session, and the pid written to pidfile.
func createPTYSession(t *testing.T, command, pidfile string) (*Manager, *Session, int) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	ptyMgr := pty.NewPTYManager(pty.PTYConfig{BufferSize: 65536})
	profiles := map[string]config.Profile{"sh": {Type: "shell", Command: command}}
	m := NewManager(NewStore(), ptyMgr, nil, nil, profiles, 0)
	sess, err := m.Create(CreateRequest{AgentProfile: "sh", SessionName: "job-control"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = ptyMgr.Destroy(sess.ID) })
	leader := sess.AgentPID
	t.Cleanup(func() { _ = syscall.Kill(-leader, syscall.SIGKILL) })
	jobPID := waitForPidfile(t, pidfile)
	killOnCleanup(t, jobPID)
	if pg, err := syscall.Getpgid(jobPID); err != nil || pg == leader {
		t.Fatalf("job %d pgid=%d err=%v; want its own group (job control), leader %d", jobPID, pg, err, leader)
	}
	return m, sess, jobPID
}

// TestDestroy_KillsJobControlledJobWithLiveLeader: the confirmed group kill
// reaches only the leader's group, so a job-controlled job in its own group
// must be found through the session.
func TestDestroy_KillsJobControlledJobWithLiveLeader(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "job.pid")
	m, sess, jobPID := createPTYSession(t, jobControlScript(pidfile, true), pidfile)

	if err := m.Destroy(sess.ID, true); err != nil {
		t.Fatalf("Destroy(force=true): %v", err)
	}
	if !waitDead(jobPID, 2*time.Second) {
		t.Errorf("job-controlled job %d survived forced Destroy", jobPID)
	}
}

// TestDestroy_KillsJobControlledJobAfterLeaderExited: same, with the leader
// already exited and reaped.
func TestDestroy_KillsJobControlledJobAfterLeaderExited(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "job.pid")
	m, sess, jobPID := createPTYSession(t, jobControlScript(pidfile, false), pidfile)
	leader := sess.AgentPID
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(leader, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if syscall.Kill(leader, 0) == nil {
		t.Fatalf("leader %d was not reaped", leader)
	}

	if err := m.Destroy(sess.ID, true); err != nil {
		t.Fatalf("Destroy(force=true): %v", err)
	}
	if !waitDead(jobPID, 2*time.Second) {
		t.Errorf("job-controlled job %d survived forced Destroy after leader %d exited", jobPID, leader)
	}
}

// TestDestroy_PTYSessionReapsJobAfterLeaderExited covers the PTY-owned path:
// the leader exits and agentd's PTY reader reaps it, so PTYManager.killGroup
// skips the group; the session-level reap must still kill the job.
func TestDestroy_PTYSessionReapsJobAfterLeaderExited(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "sleep.pid")
	ptyMgr := pty.NewPTYManager(pty.PTYConfig{BufferSize: 65536})
	profiles := map[string]config.Profile{
		"sh": {Type: "shell", Command: "exec sh -c '" + orphanScript(pidfile) + "'"},
	}
	m := NewManager(NewStore(), ptyMgr, nil, nil, profiles, 0)

	sess, err := m.Create(CreateRequest{AgentProfile: "sh", SessionName: "orphan-group"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = ptyMgr.Destroy(sess.ID) })
	leader := sess.AgentPID
	t.Cleanup(func() { _ = syscall.Kill(-leader, syscall.SIGKILL) })
	sleepPID := waitForPidfile(t, pidfile)
	killOnCleanup(t, sleepPID)

	// Wait until the PTY reader has reaped the leader (not merely a zombie).
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(leader, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if syscall.Kill(leader, 0) == nil {
		t.Fatalf("leader %d was not reaped", leader)
	}

	if err := m.Destroy(sess.ID, true); err != nil {
		t.Fatalf("Destroy(force=true): %v", err)
	}
	if !waitDead(sleepPID, 2*time.Second) {
		t.Errorf("background job %d survived forced Destroy of a PTY session whose leader %d had exited", sleepPID, leader)
	}
}
