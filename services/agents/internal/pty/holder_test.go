package pty

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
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
	if len(os.Args) > 2 && os.Args[1] == miniAgentdArg {
		miniAgentd(os.Args[2])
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

// pidAlive reports whether pid exists and is not a zombie. A process whose
// parent was killed is reparented to PID 1. Where PID 1 does not reap orphans
// (e.g. `go test` as a container's PID 1), it stays a zombie, which still
// answers kill(pid, 0). On Linux its state is read from /proc.
func pidAlive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true // no /proc (macOS): kill(pid, 0) is all we have
	}
	if i := bytes.LastIndexByte(stat, ')'); i >= 0 && i+2 < len(stat) {
		return stat[i+2] != 'Z'
	}
	return true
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
	// is never blocked on a full tty buffer: it finishes its output then.

	m2 := newHolderManager(dir)
	if err := m2.Reconnect("r1", socket, pid, holderPID); err != nil {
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
	if err := m2.Reconnect("b1", socket, pid+100000, 0); err == nil {
		t.Error("Reconnect with a mismatched pid succeeded")
	}
	if err := m2.Reconnect("b1", dir+"/missing.sock", pid, 0); err == nil {
		t.Error("Reconnect to a missing socket succeeded")
	}
	if err := m2.Reconnect("b1", "/elsewhere/x.sock", pid, 0); err == nil {
		t.Error("Reconnect to a socket outside the holder dir succeeded")
	}
	// A failed reconnect must leave nothing registered.
	if _, err := m2.PID("b1"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("PID after failed reconnects = %v, want not found", err)
	}
	// The holder is still fine; a correct reconnect works.
	if err := m2.Reconnect("b1", socket, pid, holderPID+1); err == nil {
		t.Error("Reconnect with a mismatched holder pid succeeded")
	}
	if err := m2.Reconnect("b1", socket, pid, holderPID); err != nil {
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
	// A stale socket (nothing listening) is removed; a regular file with a
	// .sock name is not a socket and is left alone.
	stale := dir + "/0000000000000000.sock"
	sl, err := net.ListenUnix("unix", &net.UnixAddr{Name: stale, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	sl.SetUnlinkOnClose(false)
	_ = sl.Close()
	notSocket := dir + "/1111111111111111.sock"
	if err := os.WriteFile(notSocket, nil, 0o600); err != nil {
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
	if !fileExists(notSocket) {
		t.Error("sweep removed a regular file that is not a socket")
	}
	if !pidAlive(keptPID) || !pidAlive(keptHolder) || !fileExists(keptSock) {
		t.Fatal("sweep touched a claimed holder")
	}
	if err := m2.Reconnect("kept", keptSock, keptPID, keptHolder); err != nil {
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
	if _, _, err := m.spawnHolder("x", "/", []string{"true"}, nil, 80, 24); err == nil || !strings.Contains(err.Error(), "too long") {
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

func TestHolderDirFits(t *testing.T) {
	if !HolderDirFits("/home/agentd/.local/share/agentd/sessions/holders") {
		t.Error("typical session dir reported as too long")
	}
	if HolderDirFits("/" + strings.Repeat("d", 90)) {
		t.Error("90-byte dir reported as fitting (socket name adds 22 bytes)")
	}
}

// A command that exits before agentd first connects to its holder must still
// produce a session (finished, with its exit status and output), as the
// in-process path does, not a Create error.
func TestHolder_FastExitRegistersFinishedSession(t *testing.T) {
	dir := shortTempDir(t)
	m := newHolderManager(dir)
	// Exit while agentd is still waiting for the ready report: the holder
	// reaps the child before the first dial.
	if err := m.Create("fx", t.TempDir(), []string{"sh", "-c", "echo FAST; exit 7"}, nil, 80, 24); err != nil {
		t.Fatalf("Create: %v", err)
	}
	waitFor(t, "exit status", func() bool { _, err := m.WaitError("fx"); return err == nil })
	waitErr, _ := m.WaitError("fx")
	if waitErr == nil || waitErr.Error() != "exit status 7" {
		t.Errorf("WaitError = %v, want exit status 7", waitErr)
	}
	if pid, err := m.PID("fx"); err != nil || pid <= 0 {
		t.Errorf("PID = %d, %v; want the exited child's pid", pid, err)
	}
	_, holderPID := m.HolderInfo("fx")
	if err := m.Destroy("fx"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "holder exit", func() bool { return !pidAlive(holderPID) })
}

func TestHolder_RefusesUnsafeHolderDirAndPaths(t *testing.T) {
	dir := shortTempDir(t)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkHolderDir(dir); err == nil {
		t.Error("checkHolderDir accepted a group/other-readable dir")
	}
	link := dir + "-link"
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
	if err := checkHolderDir(link); err == nil {
		t.Error("checkHolderDir accepted a symlink")
	}

	m := newHolderManager(dir)
	victim := dir + "/victim"
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.KillHolder(victim)            // not a .sock name
	m.KillHolder("/etc/hosts.sock") // outside the holder dir
	if !fileExists(victim) {
		t.Error("KillHolder removed a file that is not a holder socket")
	}
	if err := m.Reconnect("v", victim, 1, 0); err == nil {
		t.Error("Reconnect accepted a non-socket path")
	}
}

func TestRingBuffer_WrapMatchesBytewise(t *testing.T) {
	rb := NewRingBuffer(10)
	var all []byte
	for _, chunk := range []string{"abc", "defgh", "ijklmnop", "q", "0123456789ABCDEF", "xyz"} {
		_, _ = rb.Write([]byte(chunk))
		all = append(all, chunk...)
		want := all
		if len(want) > 10 {
			want = want[len(want)-10:]
		}
		if got := string(rb.Snapshot()); got != string(want) {
			t.Fatalf("after %q: snapshot %q, want %q", chunk, got, want)
		}
	}
}

// miniAgentdArg makes the test binary act as a minimal agentd: it creates one
// holder-backed session in dir, prints "<socket> <pid> <holderPID>" and
// blocks until killed. Used to SIGKILL a real process that owns sessions.
const miniAgentdArg = "__mini-agentd"

func miniAgentd(dir string) {
	m := NewPTYManager(PTYConfig{HolderDir: dir, HolderCommand: HolderCommandForTest()})
	if err := m.Create("k1", "/", []string{"sh", "-c", "echo KILLED-PARENT-TEST; while read l; do echo \"got:$l\"; done"}, nil, 80, 24); err != nil {
		fmt.Println("ERR", err)
		os.Exit(1)
	}
	pid, _ := m.PID("k1")
	socket, holderPID := m.HolderInfo("k1")
	fmt.Println(socket, pid, holderPID)
	select {}
}

// TestHolder_SurvivesAgentdSIGKILL kills a real process that owns a
// holder-backed session with SIGKILL (no cleanup runs), then reconnects from
// this process: the child keeps its pid, its terminal works, and destroying
// the session afterwards leaves no holder behind.
func TestHolder_SurvivesAgentdSIGKILL(t *testing.T) {
	dir := shortTempDir(t)
	exe, _ := os.Executable()
	cmd := exec.Command(exe, miniAgentdArg, dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatalf("mini agentd: %v", err)
	}
	var socket string
	var pid, holderPID int
	if _, err := fmt.Sscan(line, &socket, &pid, &holderPID); err != nil {
		t.Fatalf("mini agentd output %q: %v", line, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(holderPID, syscall.SIGKILL); _ = syscall.Kill(pid, syscall.SIGKILL) })

	_ = cmd.Process.Signal(syscall.SIGKILL)
	_ = cmd.Wait()
	time.Sleep(200 * time.Millisecond)
	if !pidAlive(pid) || !pidAlive(holderPID) {
		t.Fatalf("after SIGKILL of the owner: child alive %v, holder alive %v", pidAlive(pid), pidAlive(holderPID))
	}

	m := newHolderManager(dir)
	m.SweepHolders(map[string]bool{socket: true})
	if err := m.Reconnect("k1", socket, pid, holderPID); err != nil {
		t.Fatalf("Reconnect after SIGKILL: %v", err)
	}
	waitForBuffer(t, m, "k1", "KILLED-PARENT-TEST")
	if err := m.WriteInput("k1", []byte("still-here\n")); err != nil {
		t.Fatal(err)
	}
	waitForBuffer(t, m, "k1", "got:still-here")
	if err := m.Destroy("k1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "child exit", func() bool { return !pidAlive(pid) })
	waitFor(t, "holder exit", func() bool { return !pidAlive(holderPID) })
	if fileExists(socket) {
		t.Errorf("socket %s left after destroy", socket)
	}
}

// TestHolder_DisplacedClientRedials checks that when another client displaces
// agentd's connection, agentd redials and keeps streaming; the session stays
// live and nothing is lost from the ring buffer.
func TestHolder_DisplacedClientRedials(t *testing.T) {
	dir := shortTempDir(t)
	m := newHolderManager(dir)
	if err := m.Create("d1", t.TempDir(), []string{"sh", "-c", "echo UP; while read l; do echo \"got:$l\"; done"}, nil, 80, 24); err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = m.Destroy("d1") })
	waitForBuffer(t, m, "d1", "UP")
	socket, _ := m.HolderInfo("d1")

	intruder, err := dialHolder(socket) // displaces m's connection
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	intruder.close()

	if err := m.WriteInput("d1", []byte("after-displace\n")); err != nil {
		t.Fatal(err)
	}
	waitForBuffer(t, m, "d1", "got:after-displace")
	if _, err := m.WaitError("d1"); err == nil {
		t.Fatal("session ended after its connection was displaced")
	}
	b, _ := m.ReadBuffer("d1")
	if !strings.Contains(string(b), "UP") {
		t.Error("ring buffer lost earlier output across the redial")
	}
}

// unixConnPair returns the two ends of a connected Unix stream socket.
func unixConnPair(t *testing.T) (server, client *net.UnixConn) {
	t.Helper()
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: shortTempDir(t) + "/s", Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	client, err = net.DialUnix("unix", nil, ln.Addr().(*net.UnixAddr))
	if err != nil {
		t.Fatal(err)
	}
	server, err = ln.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	return server, client
}

// TestHolder_OverflowBeforeWriteLoopKeepsHello is the #778 race made
// deterministic: under load the child's output can fill a just-accepted
// client's queue before its write loop has run. Dropping the client then
// must not discard the queued hello and snapshot (the dial saw "read hello:
// EOF"); the client gets them and the queued output, then EOF, and redials.
func TestHolder_OverflowBeforeWriteLoopKeepsHello(t *testing.T) {
	server, client := unixConnPair(t)
	h := &holder{collected: make(chan struct{})}
	c := &holderClient{conn: server, out: make(chan clientFrame, clientQueueLen)}

	h.mu.Lock()
	c.out <- clientFrame{data: encodeFrame(frameHello, []byte(`{}`))}
	c.out <- clientFrame{data: encodeFrame(frameSnapshot, []byte("snap"))}
	h.client = c
	for i := 0; i < clientQueueLen; i++ { // one more than fits
		h.enqueueLocked(clientFrame{data: encodeFrame(frameOutput, []byte(strconv.Itoa(i)))})
	}
	dropped := h.client == nil
	h.mu.Unlock()
	if !dropped {
		t.Fatal("client with a full queue was not dropped")
	}

	go h.writeLoop(c)

	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReader(client)
	for _, want := range []byte{frameHello, frameSnapshot} {
		typ, _, err := readFrame(r)
		if err != nil {
			t.Fatalf("read frame %q: %v", want, err)
		}
		if typ != want {
			t.Fatalf("frame = %q, want %q", typ, want)
		}
	}
	outputs := 0
	for {
		typ, _, err := readFrame(r)
		if err != nil {
			if !errors.Is(err, io.EOF) { // clean EOF at a frame boundary, not a truncated frame
				t.Fatalf("after the queued frames: %v, want EOF", err)
			}
			break
		}
		if typ != frameOutput {
			t.Fatalf("frame = %q, want output", typ)
		}
		outputs++
	}
	if want := clientQueueLen - 2; outputs != want {
		t.Errorf("got %d output frames before EOF, want the %d queued", outputs, want)
	}
}
