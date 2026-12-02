package session

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

// TestMain lets this test binary act as a PTY holder for holder-backed
// sessions (see newHolderPTY).
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == pty.HolderArg {
		os.Exit(pty.HolderMain())
	}
	if len(os.Args) > 2 && os.Args[1] == tokenClientArg {
		os.Exit(tokenClientMain(os.Args[2]))
	}
	os.Exit(m.Run())
}

func newHolderPTY(t *testing.T, holderDir string) *pty.PTYManager {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return pty.NewPTYManager(pty.PTYConfig{HolderDir: holderDir, HolderCommand: []string{exe, pty.HolderArg}})
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestHolderSession_SurvivesDaemonRestart runs the agentd restart path end to
// end inside one process: a session created by one Manager keeps running
// after that Manager goes away, and a second Manager restores it from disk,
// reconnects to its holder, and keeps it Running through Get and a Cleaner
// tick with the same agent pid. When the agent later exits, the next Cleaner
// tick stops and destroys the session and the holder exits.
func TestHolderSession_SurvivesDaemonRestart(t *testing.T) {
	root, err := os.MkdirTemp("", "hs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	sessDir := filepath.Join(root, "s")
	holderDir := filepath.Join(sessDir, "holders")
	profiles := map[string]config.Profile{
		"echo": {Command: `echo STARTED; while read l; do echo "got:$l"; done`, Type: "shell"},
	}

	// --- first agentd ---
	p1, err := NewPersister(sessDir)
	if err != nil {
		t.Fatal(err)
	}
	pty1 := newHolderPTY(t, holderDir)
	m1 := NewManager(NewStoreWithPersister(p1), pty1, nil, nil, profiles, 0)
	sess, err := m1.Create(CreateRequest{AgentProfile: "echo", SessionName: "survivor"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sess.State != StateRunning || sess.HolderSocket == "" || sess.HolderPID == 0 {
		t.Fatalf("created session = state %s, holder (%q, %d); want running with a holder", sess.State, sess.HolderSocket, sess.HolderPID)
	}
	id, pid, holderPID, socket := sess.ID, sess.AgentPID, sess.HolderPID, sess.HolderSocket
	t.Cleanup(func() { _ = syscall.Kill(holderPID, syscall.SIGKILL); _ = syscall.Kill(pid, syscall.SIGKILL) })
	waitUntil(t, "STARTED", func() bool {
		b, _ := pty1.ReadBuffer(id)
		return strings.Contains(string(b), "STARTED")
	})

	// agentd exits: nothing is killed, holder connections drop.
	pty1.Detach()
	p1.Stop()
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("agent died with the first agentd")
	}

	// --- second agentd ---
	p2, err := NewPersister(sessDir)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Stop()
	pty2 := newHolderPTY(t, holderDir)
	m2 := NewManager(NewStoreWithPersister(p2), pty2, nil, nil, profiles, 0)
	if err := m2.RestoreFromPersister(p2); err != nil {
		t.Fatalf("RestoreFromPersister: %v", err)
	}
	m2.SweepHolders()

	got, err := m2.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != StateRunning || got.AgentPID != pid {
		t.Fatalf("after restart: state %s pid %d; want running pid %d", got.State, got.AgentPID, pid)
	}
	if got.restoredFromDisk {
		t.Error("restoredFromDisk = true; the holder reconnect should have succeeded")
	}
	if p, err := pty2.PID(id); err != nil || p != pid {
		t.Errorf("pty PID after restart = %d, %v; want %d", p, err, pid)
	}

	cleaner := NewCleaner(m2, time.Hour, time.Minute, 0, 0)
	cleaner.cleanup()
	if got, err := m2.Get(id); err != nil || got.State != StateRunning {
		t.Fatalf("after cleaner tick: %+v, %v; want running", got, err)
	}

	// The terminal works after the restart, and scrollback was kept.
	if err := pty2.WriteInput(id, []byte("after-restart\n")); err != nil {
		t.Fatalf("WriteInput: %v", err)
	}
	waitUntil(t, "echoed input", func() bool {
		b, _ := pty2.ReadBuffer(id)
		return strings.Contains(string(b), "got:after-restart") && strings.Contains(string(b), "STARTED")
	})

	// The agent exits after the restart: detected, stopped, destroyed.
	if err := pty2.WriteInput(id, []byte{4}); err != nil { // ^D ends the read loop
		t.Fatal(err)
	}
	waitUntil(t, "agent exit", func() bool { _, err := pty2.WaitError(id); return err == nil })
	waitUntil(t, "pid gone", func() bool { return syscall.Kill(pid, 0) != nil })
	cleaner.cleanup()
	if _, err := m2.Get(id); err == nil {
		t.Error("session still present after its agent exited and the cleaner ran")
	}
	waitUntil(t, "holder exit", func() bool { return syscall.Kill(holderPID, 0) != nil })
	if _, err := os.Stat(socket); err == nil {
		t.Errorf("holder socket %s left behind", socket)
	}
}

// TestHolderSession_DestroyAfterFailedReconnectKillsHolder covers a session
// whose holder is alive but was not reconnected (here: restored by a Manager
// that skips reconnect). Destroying it must still stop the holder and agent.
func TestHolderSession_DestroyAfterFailedReconnectKillsHolder(t *testing.T) {
	root, err := os.MkdirTemp("", "hs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	sessDir := filepath.Join(root, "s")
	holderDir := filepath.Join(sessDir, "holders")
	profiles := map[string]config.Profile{"cat": {Command: "exec cat", Type: "shell"}}

	p1, err := NewPersister(sessDir)
	if err != nil {
		t.Fatal(err)
	}
	pty1 := newHolderPTY(t, holderDir)
	m1 := NewManager(NewStoreWithPersister(p1), pty1, nil, nil, profiles, 0)
	sess, err := m1.Create(CreateRequest{AgentProfile: "cat", SessionName: "orphaned"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	pid, holderPID := sess.AgentPID, sess.HolderPID
	t.Cleanup(func() { _ = syscall.Kill(holderPID, syscall.SIGKILL); _ = syscall.Kill(pid, syscall.SIGKILL) })
	pty1.Detach()
	p1.Stop()

	p2, err := NewPersister(sessDir)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Stop()
	pty2 := newHolderPTY(t, holderDir)
	m2 := NewManager(NewStoreWithPersister(p2), pty2, nil, nil, profiles, 0)
	m2.ptyReconnect = func(string, string, int, int) error { return os.ErrDeadlineExceeded }
	if err := m2.RestoreFromPersister(p2); err != nil {
		t.Fatal(err)
	}
	m2.SweepHolders() // the restored-but-unreconnected holder is claimed: kept
	if syscall.Kill(holderPID, 0) != nil {
		t.Fatal("sweep killed a holder claimed by a restored session")
	}
	if err := m2.Destroy(sess.ID, true); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	waitUntil(t, "agent exit", func() bool { return syscall.Kill(pid, 0) != nil })
	waitUntil(t, "holder exit", func() bool { return syscall.Kill(holderPID, 0) != nil })
}

// TestHolderSession_SweepsHoldersOfStoppedAndErroredSessions covers holders
// still running for sessions persisted as Stopped or Error (for example an
// agentd that recorded the state and then died before stopping the holder).
// After a restart, RestoreFromPersister keeps those records, and SweepHolders
// does not count them as claims: their holders and agents are stopped and
// their sockets removed, while a Running session's holder is kept.
func TestHolderSession_SweepsHoldersOfStoppedAndErroredSessions(t *testing.T) {
	root, err := os.MkdirTemp("", "hs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	sessDir := filepath.Join(root, "s")
	holderDir := filepath.Join(sessDir, "holders")
	profiles := map[string]config.Profile{"cat": {Command: "exec cat", Type: "shell"}}

	p1, err := NewPersister(sessDir)
	if err != nil {
		t.Fatal(err)
	}
	pty1 := newHolderPTY(t, holderDir)
	m1 := NewManager(NewStoreWithPersister(p1), pty1, nil, nil, profiles, 0)
	created := map[string]*Session{}
	for _, name := range []string{"running", "stopped", "errored"} {
		sess, err := m1.Create(CreateRequest{AgentProfile: "cat", SessionName: name})
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}
		pid, holderPID := sess.AgentPID, sess.HolderPID
		t.Cleanup(func() { _ = syscall.Kill(holderPID, syscall.SIGKILL); _ = syscall.Kill(pid, syscall.SIGKILL) })
		created[name] = sess
	}
	if err := m1.store.Transition(created["stopped"].ID, StateStopped); err != nil {
		t.Fatal(err)
	}
	if err := m1.store.Transition(created["errored"].ID, StateError); err != nil {
		t.Fatal(err)
	}
	pty1.Detach()
	p1.Stop()

	p2, err := NewPersister(sessDir)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Stop()
	pty2 := newHolderPTY(t, holderDir)
	m2 := NewManager(NewStoreWithPersister(p2), pty2, nil, nil, profiles, 0)
	if err := m2.RestoreFromPersister(p2); err != nil {
		t.Fatalf("RestoreFromPersister: %v", err)
	}
	for _, name := range []string{"stopped", "errored"} {
		if _, ok := m2.store.Get(created[name].ID); !ok {
			t.Fatalf("%s session was not restored", name)
		}
	}
	m2.SweepHolders()

	for _, name := range []string{"stopped", "errored"} {
		s := created[name]
		waitUntil(t, name+" agent exit", func() bool { return syscall.Kill(s.AgentPID, 0) != nil })
		waitUntil(t, name+" holder exit", func() bool { return syscall.Kill(s.HolderPID, 0) != nil })
		if _, err := os.Lstat(s.HolderSocket); err == nil {
			t.Errorf("%s holder socket %s survived the sweep", name, s.HolderSocket)
		}
		logPath := strings.TrimSuffix(s.HolderSocket, ".sock") + ".log"
		if _, err := os.Lstat(logPath); err == nil {
			t.Errorf("%s holder log %s survived the sweep", name, logPath)
		}
	}
	run := created["running"]
	if syscall.Kill(run.HolderPID, 0) != nil || syscall.Kill(run.AgentPID, 0) != nil {
		t.Fatal("sweep stopped the running session's holder")
	}
	if p, err := pty2.PID(run.ID); err != nil || p != run.AgentPID {
		t.Errorf("running session not reconnected: pid %d, %v", p, err)
	}
	if err := m2.Destroy(run.ID, true); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	waitUntil(t, "running holder exit", func() bool { return syscall.Kill(run.HolderPID, 0) != nil })
}
