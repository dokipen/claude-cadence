package pty

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

// TestMain lets this test binary act as a PTY holder: holder-backed sessions
// in tests re-execute it with HolderArg (see HolderCommandForTest).
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == HolderArg {
		os.Exit(HolderMain())
	}
	os.Exit(m.Run())
}

// shortTempDir returns a temp dir short enough for unix socket paths
// (t.TempDir embeds the test name and can exceed sun_path on macOS).
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ph")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func newHolderManager(dir string) *PTYManager {
	return NewPTYManager(PTYConfig{HolderDir: dir, HolderCommand: HolderCommandForTest()})
}

func waitForBuffer(t *testing.T, m *PTYManager, id, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		buf, err := m.ReadBuffer(id)
		if err != nil {
			t.Fatalf("ReadBuffer(%s): %v", id, err)
		}
		if strings.Contains(string(buf), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q in %s buffer; got %q", want, id, buf)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func pidAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestHolder_CreateIOAndDestroy(t *testing.T) {
	dir := shortTempDir(t)
	m := newHolderManager(dir)
	if err := m.Create("h1", t.TempDir(), []string{"sh", "-c", "echo READY; exec cat"}, nil, 80, 24); err != nil {
		t.Fatalf("Create: %v", err)
	}
	waitForBuffer(t, m, "h1", "READY")

	pid, err := m.PID("h1")
	if err != nil || pid <= 0 {
		t.Fatalf("PID = %d, %v; want a live pid", pid, err)
	}
	socket, holderPID := m.HolderInfo("h1")
	if socket == "" || holderPID <= 0 {
		t.Fatalf("HolderInfo = (%q, %d), want a socket and holder pid", socket, holderPID)
	}
	if holderPID == os.Getpid() || holderPID == pid {
		t.Fatalf("holder pid %d must be its own process (agentd %d, child %d)", holderPID, os.Getpid(), pid)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("holder dir mode = %v, %v; want 0700", st.Mode().Perm(), err)
	}
	if st, err := os.Stat(socket); err != nil || st.Mode().Perm()&0o077 != 0 {
		t.Errorf("holder socket mode = %v, %v; want owner-only", st.Mode().Perm(), err)
	}
	// The holder must run in its own session (setsid), which makes it the
	// leader of a new process group, separate from agentd's.
	if pgid, err := syscall.Getpgid(holderPID); err != nil || pgid != holderPID {
		t.Errorf("holder pgid = %d, %v; want %d (own session/group)", pgid, err, holderPID)
	}

	if err := m.WriteInput("h1", []byte("ping-123\n")); err != nil {
		t.Fatalf("WriteInput: %v", err)
	}
	waitForBuffer(t, m, "h1", "ping-123")

	if err := m.Destroy("h1"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	waitFor(t, "child to exit", func() bool { return !pidAlive(pid) })
	waitFor(t, "holder to exit", func() bool { return !pidAlive(holderPID) })
	if fileExists(socket) {
		t.Errorf("socket %s still exists after Destroy", socket)
	}
}

// TestHolder_SurvivesManagerRestart simulates an agentd restart: the first
// manager goes away without killing anything, and a second manager
// reconnects to the live holder. The child keeps its pid, output produced
// while no agentd was attached is kept (ring buffer preserved across the
// restart), input and resize work, and a later child exit is detected with
// its exit status.
func TestHolder_SurvivesManagerRestart(t *testing.T) {
	dir := shortTempDir(t)
	m1 := newHolderManager(dir)
	script := `echo BEFORE; read go; i=0; while [ $i -lt 3000 ]; do echo "line-$i"; i=$((i+1)); done; echo DRAINED; ` +
		`while read l; do if [ "$l" = quit ]; then exit 3; fi; echo "got:$l"; done`
	if err := m1.Create("r1", t.TempDir(), []string{"sh", "-c", script}, nil, 80, 24); err != nil {
		t.Fatalf("Create: %v", err)
	}
	waitForBuffer(t, m1, "r1", "BEFORE")
	pid, _ := m1.PID("r1")
	socket, holderPID := m1.HolderInfo("r1")

	// Start output, then "kill agentd" while it is being produced.
	if err := m1.WriteInput("r1", []byte("go\n")); err != nil {
		t.Fatal(err)
	}
	m1.Detach()

	if !pidAlive(pid) || !pidAlive(holderPID) {
		t.Fatalf("child (%v) or holder (%v) died with the manager", pidAlive(pid), pidAlive(holderPID))
	}
	// The holder keeps draining while no agentd is attached, so the child
	// is never blocked on a full tty buffer.
	time.Sleep(500 * time.Millisecond)

	m2 := newHolderManager(dir)
	if err := m2.Reconnect("r1", socket, pid); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	waitForBuffer(t, m2, "r1", "DRAINED")
	buf, _ := m2.ReadBuffer("r1")
	if !strings.Contains(string(buf), "BEFORE") {
		t.Errorf("scrollback from before the restart was not preserved")
	}
	if got, err := m2.PID("r1"); err != nil || got != pid {
		t.Errorf("PID after reconnect = %d, %v; want %d", got, err, pid)
	}
	if _, err := m2.WaitError("r1"); err == nil {
		t.Error("WaitError reports exited for a running session")
	}

	if err := m2.WriteInput("r1", []byte("hello\n")); err != nil {
		t.Fatalf("WriteInput after reconnect: %v", err)
	}
	waitForBuffer(t, m2, "r1", "got:hello")

	sess, _ := m2.Get("r1")
	if err := sess.setsize(&pty.Winsize{Rows: 40, Cols: 100}); err != nil {
		t.Fatalf("setsize after reconnect: %v", err)
	}
	ws, err := sess.getsize()
	if err != nil || ws.Rows != 40 || ws.Cols != 100 {
		t.Fatalf("getsize after reconnect = %+v, %v; want 40x100", ws, err)
	}

	// Child exits after the restart: exit status comes from the holder.
	if err := m2.WriteInput("r1", []byte("quit\n")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "exit status", func() bool { _, err := m2.WaitError("r1"); return err == nil })
	waitErr, _ := m2.WaitError("r1")
	if waitErr == nil || waitErr.Error() != "exit status 3" {
		t.Errorf("WaitError = %v, want exit status 3", waitErr)
	}
	waitFor(t, "holder to exit after child exit", func() bool { return !pidAlive(holderPID) })
	if fileExists(socket) {
		t.Errorf("socket %s still exists after the holder exited", socket)
	}
	if err := m2.Destroy("r1"); err != nil {
		t.Errorf("Destroy after exit: %v", err)
	}
}

func TestHolder_ReconnectRejectsBadTargets(t *testing.T) {
	dir := shortTempDir(t)
	m1 := newHolderManager(dir)
	if err := m1.Create("b1", t.TempDir(), []string{"sh", "-c", "exec cat"}, nil, 80, 24); err != nil {
		t.Fatalf("Create: %v", err)
	}
	pid, _ := m1.PID("b1")
	socket, holderPID := m1.HolderInfo("b1")
	m1.Detach()

	m2 := newHolderManager(dir)
	if err := m2.Reconnect("b1", socket, pid+100000); err == nil {
		t.Error("Reconnect with a mismatched pid succeeded")
	}
	if err := m2.Reconnect("b1", dir+"/missing.sock", pid); err == nil {
		t.Error("Reconnect to a missing socket succeeded")
	}
	if err := m2.Reconnect("b1", "/elsewhere/x.sock", pid); err == nil {
		t.Error("Reconnect to a socket outside the holder dir succeeded")
	}
	// A failed reconnect must leave nothing registered.
	if _, err := m2.PID("b1"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("PID after failed reconnects = %v, want not found", err)
	}
	// The holder is still fine; a correct reconnect works.
	if err := m2.Reconnect("b1", socket, pid); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	if err := m2.Destroy("b1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "holder exit", func() bool { return !pidAlive(holderPID) })
}

// TestHolder_SweepKillsOrphansAndKeepsClaimed checks the startup sweep: an
// unclaimed live holder is killed, a claimed one is kept, a stale socket is
// removed, and a holder whose child exited while no agentd was attached
// gives up its exit status and exits.
func TestHolder_SweepKillsOrphansAndKeepsClaimed(t *testing.T) {
	dir := shortTempDir(t)
	m1 := newHolderManager(dir)
	for _, id := range []string{"orphan", "kept"} {
		if err := m1.Create(id, t.TempDir(), []string{"sh", "-c", "exec cat"}, nil, 80, 24); err != nil {
			t.Fatalf("Create %s: %v", id, err)
		}
	}
	if err := m1.Create("exited", t.TempDir(), []string{"sh", "-c", "read x; exit 0"}, nil, 80, 24); err != nil {
		t.Fatalf("Create exited: %v", err)
	}
	orphanPID, _ := m1.PID("orphan")
	orphanSock, orphanHolder := m1.HolderInfo("orphan")
	keptPID, _ := m1.PID("kept")
	keptSock, keptHolder := m1.HolderInfo("kept")
	exitedSock, exitedHolder := m1.HolderInfo("exited")
	_ = m1.WriteInput("exited", []byte("\n"))
	m1.Detach()
	stale := dir + "/0000000000000000.sock"
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	m2 := newHolderManager(dir)
	m2.SweepHolders(map[string]bool{keptSock: true})

	waitFor(t, "orphan child exit", func() bool { return !pidAlive(orphanPID) })
	waitFor(t, "orphan holder exit", func() bool { return !pidAlive(orphanHolder) })
	waitFor(t, "exited holder exit", func() bool { return !pidAlive(exitedHolder) })
	for _, p := range []string{orphanSock, exitedSock, stale} {
		if fileExists(p) {
			t.Errorf("socket %s survived the sweep", p)
		}
	}
	if !pidAlive(keptPID) || !pidAlive(keptHolder) || !fileExists(keptSock) {
		t.Fatal("sweep touched a claimed holder")
	}
	if err := m2.Reconnect("kept", keptSock, keptPID); err != nil {
		t.Fatalf("Reconnect kept: %v", err)
	}
	_ = m2.Destroy("kept")
	waitFor(t, "kept holder exit", func() bool { return !pidAlive(keptHolder) })
}

// TestHolder_ChildCrashCleansUp checks a holder exits and removes its socket
// when the child dies on its own while agentd is attached.
func TestHolder_ChildCrashCleansUp(t *testing.T) {
	dir := shortTempDir(t)
	m := newHolderManager(dir)
	if err := m.Create("c1", t.TempDir(), []string{"sh", "-c", "kill -SEGV $$"}, nil, 80, 24); err != nil {
		t.Fatalf("Create: %v", err)
	}
	socket, holderPID := m.HolderInfo("c1")
	waitFor(t, "exit status", func() bool { _, err := m.WaitError("c1"); return err == nil })
	if waitErr, _ := m.WaitError("c1"); waitErr == nil {
		t.Error("WaitError = nil for a crashed child")
	}
	waitFor(t, "holder exit", func() bool { return !pidAlive(holderPID) })
	if fileExists(socket) {
		t.Errorf("socket %s still exists after child crash", socket)
	}
	_ = m.Destroy("c1")
}

func TestHolder_SocketPathTooLong(t *testing.T) {
	long := "/" + strings.Repeat("d", 120)
	m := NewPTYManager(PTYConfig{HolderDir: long, HolderCommand: HolderCommandForTest()})
	if _, err := m.spawnHolder("x", "/", []string{"true"}, nil, 80, 24); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("spawnHolder with long dir = %v, want too-long error", err)
	}
}

func TestHolderFrames_RoundTrip(t *testing.T) {
	var b strings.Builder
	if err := writeFrame(&b, frameOutput, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	typ, payload, err := readFrame(strings.NewReader(b.String()))
	if err != nil || typ != frameOutput || string(payload) != "abc" {
		t.Fatalf("readFrame = %q %q %v", typ, payload, err)
	}
	// A corrupt length must not allocate unbounded memory.
	bad := string([]byte{'O', 0xff, 0xff, 0xff, 0xff})
	if _, _, err := readFrame(strings.NewReader(bad)); err == nil {
		t.Error("readFrame accepted an oversized frame")
	}
}
