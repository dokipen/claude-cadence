//go:build unix

package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

// reapGroupScript backgrounds a sleep in the same process group, records its
// pid in the file given as $1-style substitution, then waits.
func reapGroupScript(pidfile string) string {
	return "sleep 1000 & echo $! > " + pidfile + "; wait"
}

func waitForPidfile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("pidfile %s never appeared", path)
	return 0
}

// pidDead reports whether pid is gone or a zombie.
func pidDead(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	id, err := readProcIdentity(pid)
	return err == nil && id.Zombie
}

func waitDead(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if pidDead(pid) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return pidDead(pid)
}

func killOnCleanup(t *testing.T, pid int) {
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
}

// TestDestroy_ForceKillsShellProcessGroup exercises the session-level group
// kill end to end through Manager.Destroy. The PTY-layer kill
// (PTYManager.Destroy -> killGroup) is covered in isolation by
// pty/destroy_group_test.go.
func TestDestroy_ForceKillsShellProcessGroup(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "sleep.pid")
	ptyMgr := pty.NewPTYManager(pty.PTYConfig{BufferSize: 65536})
	store := NewStore()
	profiles := map[string]config.Profile{
		"sh": {Type: "shell", Command: "exec sh -c '" + reapGroupScript(pidfile) + "'"},
	}
	m := NewManager(store, ptyMgr, nil, nil, profiles, 0)

	sess, err := m.Create(CreateRequest{AgentProfile: "sh", SessionName: "reap-group"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = ptyMgr.Destroy(sess.ID) })
	sleepPID := waitForPidfile(t, pidfile)
	killOnCleanup(t, sleepPID)

	err = m.Destroy(sess.ID, false)
	se, ok := err.(*Error)
	if !ok || se.Code != ErrFailedPrecondition {
		t.Fatalf("Destroy(force=false) = %v, want ErrFailedPrecondition", err)
	}
	for _, want := range []string{"is running", "stop it first", "force=true", "process group"} {
		if !strings.Contains(se.Message, want) {
			t.Errorf("message %q should contain %q", se.Message, want)
		}
	}

	if err := m.Destroy(sess.ID, true); err != nil {
		t.Fatalf("Destroy(force=true): %v", err)
	}
	if !waitDead(sleepPID, 2*time.Second) {
		t.Errorf("background child pid %d survived forced Destroy (only the group leader was killed)", sleepPID)
	}
}

// spawnGroup starts a real process group (leader + background sleep) and
// returns the leader pid, the sleep pid and the leader's start token.
func spawnGroup(t *testing.T) (leader, sleepPID int, token string) {
	t.Helper()
	pidfile := filepath.Join(t.TempDir(), "sleep.pid")
	cmd := exec.Command("sh", "-c", reapGroupScript(pidfile))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	go func() { _ = cmd.Wait() }() // reap so a killed leader is not a zombie
	leader = cmd.Process.Pid
	killOnCleanup(t, leader)
	sleepPID = waitForPidfile(t, pidfile)
	killOnCleanup(t, sleepPID)
	t.Cleanup(func() { _ = syscall.Kill(-leader, syscall.SIGKILL) })
	id, err := readProcIdentity(leader)
	if err != nil {
		t.Fatalf("readProcIdentity: %v", err)
	}
	return leader, sleepPID, id.StartToken
}

func restoreWith(t *testing.T, state SessionState, pid int, token string) (*Manager, *Session) {
	t.Helper()
	dir := t.TempDir()
	sess := makeSession(state)
	sess.AgentPID = pid
	sess.AgentStartToken = token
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
	return m, sess
}

func TestDestroy_ForceWithoutPTYHandleKillsConfirmedGroup(t *testing.T) {
	leader, sleepPID, token := spawnGroup(t)
	m, sess := restoreWith(t, StateRunning, leader, token)

	if err := m.Destroy(sess.ID, true); err != nil {
		t.Fatalf("Destroy(force=true): %v", err)
	}
	if !waitDead(leader, 2*time.Second) {
		t.Errorf("leader pid %d survived forced Destroy without PTY handle", leader)
	}
	if !waitDead(sleepPID, 2*time.Second) {
		t.Errorf("group member pid %d survived forced Destroy without PTY handle", sleepPID)
	}
}

func TestDestroy_ForceWithoutPTYHandleMismatchedTokenDoesNotKill(t *testing.T) {
	leader, sleepPID, token := spawnGroup(t)
	// Only the token is wrong; the pid is live and unrelated as far as the
	// record is concerned.
	m, sess := restoreWith(t, StateRunning, leader, token+"1")

	if err := m.Destroy(sess.ID, true); err != nil {
		t.Fatalf("Destroy(force=true): %v", err)
	}
	if _, ok := m.store.Get(sess.ID); ok {
		t.Error("record should be removed")
	}
	if waitDead(leader, 500*time.Millisecond) || waitDead(sleepPID, 100*time.Millisecond) {
		t.Error("process with mismatched start token must not be signalled")
	}
}

func TestRestore_DestroyingRecordReapsConfirmedGroup(t *testing.T) {
	leader, sleepPID, token := spawnGroup(t)
	restoreWith(t, StateDestroying, leader, token)
	if !waitDead(leader, 2*time.Second) {
		t.Errorf("leader pid %d survived restore of a Destroying record", leader)
	}
	if !waitDead(sleepPID, 2*time.Second) {
		t.Errorf("group member pid %d survived restore of a Destroying record", sleepPID)
	}
}

func TestRestore_DestroyingRecordMismatchedTokenDoesNotKill(t *testing.T) {
	leader, sleepPID, token := spawnGroup(t)
	restoreWith(t, StateDestroying, leader, token+"1")
	if waitDead(leader, 500*time.Millisecond) || waitDead(sleepPID, 100*time.Millisecond) {
		t.Error("process with mismatched start token must not be killed on restore")
	}
}

// TestDestroy_ReattachedHandleKillsGroupBeforeHangup uses real processes to
// check the reattached/no-handle path: the PTY teardown is simulated by a
// ptyDestroy that hangs up the group leader and waits for it to exit (as a
// closing terminal would). If the group kill ran after it, the identity check
// would fail on the dead leader and the background child would survive.
func TestDestroy_ReattachedHandleKillsGroupBeforeHangup(t *testing.T) {
	leader, sleepPID, token := spawnGroup(t)
	m, sess := restoreWith(t, StateRunning, leader, token)
	m.ptyOwnsProcess = func(string) bool { return false }
	m.ptyDestroy = func(string) error {
		_ = syscall.Kill(leader, syscall.SIGHUP)
		waitDead(leader, 2*time.Second)
		return nil
	}

	if err := m.Destroy(sess.ID, true); err != nil {
		t.Fatalf("Destroy(force=true): %v", err)
	}
	if !waitDead(sleepPID, 2*time.Second) {
		t.Errorf("group member pid %d survived forced Destroy of a reattached session", sleepPID)
	}
}
