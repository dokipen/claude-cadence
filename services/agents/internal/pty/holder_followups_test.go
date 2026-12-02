package pty

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Tests here override package-level timing vars and the dial semaphore:
// none of them may use t.Parallel.

// TestHolder_LingerExpiresWithoutClient checks that a holder whose child
// exited, and whose exit status nobody collects, waits out its linger (set
// through the spec) and then exits and removes its socket.
func TestHolder_LingerExpiresWithoutClient(t *testing.T) {
	old := holderLinger
	holderLinger = time.Second
	t.Cleanup(func() { holderLinger = old })

	dir := shortTempDir(t)
	m := newHolderManager(dir)
	start := time.Now()
	socket, holderPID, err := m.spawnHolder("l1", t.TempDir(), []string{"sh", "-c", "exit 0"}, nil, 80, 24)
	if err != nil {
		t.Fatalf("spawnHolder: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if !pidAlive(holderPID) {
		t.Fatal("holder exited before its linger expired")
	}
	waitFor(t, "holder to exit after its linger", func() bool { return !pidAlive(holderPID) })
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond {
		t.Errorf("holder exited after %s, before its 1s linger", elapsed)
	}
	if fileExists(socket) {
		t.Errorf("socket %s still exists after the holder exited", socket)
	}
	log := holderLogTail(socket)
	for _, want := range []string{"started child pid", "child exited: code 0", "no client collected the exit status within 1s"} {
		if !strings.Contains(log, want) {
			t.Errorf("holder log missing %q; got %q", want, log)
		}
	}
}

// fakeHolder listens on socket and answers every connection with a hello
// carrying version, then a snapshot. It records whether a kill was sent.
func fakeHolder(t *testing.T, socket string, version int) *atomic.Bool {
	t.Helper()
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var killed atomic.Bool
	go func() {
		for {
			c, err := ln.AcceptUnix()
			if err != nil {
				return
			}
			hello, _ := json.Marshal(holderHello{Version: version, PID: 4242, HolderPID: os.Getpid()})
			_ = writeFrame(c, frameHello, hello)
			_ = writeFrame(c, frameSnapshot, nil)
			go func() {
				defer func() { _ = c.Close() }()
				for {
					typ, _, err := readFrameMax(c, 0)
					if err != nil {
						return
					}
					if typ == frameKill {
						killed.Store(true)
					}
				}
			}()
		}
	}()
	return &killed
}

// TestHolder_ProtocolVersionMismatch checks the fallback for a holder that
// speaks another protocol version (one left running by a different agentd
// build): Reconnect fails without registering a session, so the session
// manager keeps the session under its no-PTY guard, and KillHolder neither
// sends it anything nor removes its socket.
func TestHolder_ProtocolVersionMismatch(t *testing.T) {
	dir := shortTempDir(t)
	m := newHolderManager(dir)
	socket := holderSocketPath(dir, "v1")
	killed := fakeHolder(t, socket, holderProtoVersion+1)

	err := m.Reconnect("v1", socket, 4242, 0)
	if err == nil || !strings.Contains(err.Error(), "unsupported protocol version") {
		t.Fatalf("Reconnect = %v, want an unsupported protocol version error", err)
	}
	if _, err := m.PID("v1"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("PID after failed reconnect = %v, want ErrSessionNotFound", err)
	}

	m.KillHolder(socket)
	time.Sleep(100 * time.Millisecond) // let the fake holder read anything sent
	if killed.Load() {
		t.Error("KillHolder sent a kill to a holder it could not verify")
	}
	if !fileExists(socket) {
		t.Error("KillHolder removed the socket of a live holder it could not verify")
	}

	// The same holder speaking our version is accepted up to the fd check,
	// which proves the version is what failed above.
	other := holderSocketPath(dir, "v2")
	fakeHolder(t, other, holderProtoVersion)
	if err := m.Reconnect("v2", other, 4242, 0); err == nil || strings.Contains(err.Error(), "protocol version") {
		t.Errorf("Reconnect with matching version = %v, want a non-version error", err)
	}
}

// TestHolder_PreviousHolderDir checks that after pty.holder_dir changes, a
// manager given the old dir as a previous dir reconnects its live holders,
// sweeps its orphans (and their logs), and that a manager without it refuses
// sockets there.
func TestHolder_PreviousHolderDir(t *testing.T) {
	oldDir := shortTempDir(t)
	m1 := newHolderManager(oldDir)
	for _, id := range []string{"keep", "orphan"} {
		if err := m1.Create(id, t.TempDir(), []string{"sh", "-c", "exec cat"}, nil, 80, 24); err != nil {
			t.Fatalf("Create %s: %v", id, err)
		}
	}
	keepPID, _ := m1.PID("keep")
	keepSock, keepHolder := m1.HolderInfo("keep")
	orphanPID, _ := m1.PID("orphan")
	orphanSock, orphanHolder := m1.HolderInfo("orphan")
	m1.Detach()

	newDir := shortTempDir(t)
	plain := newHolderManager(newDir)
	if err := plain.Reconnect("keep", keepSock, keepPID, keepHolder); err == nil {
		_ = plain.Destroy("keep")
		t.Fatal("a manager without the previous dir reconnected to a socket outside its holder dir")
	}

	m2 := NewPTYManager(PTYConfig{HolderDir: newDir, PreviousHolderDirs: []string{oldDir + "/"}, HolderCommand: HolderCommandForTest()})
	if err := m2.Reconnect("keep", keepSock, keepPID, keepHolder); err != nil {
		t.Fatalf("Reconnect in previous dir: %v", err)
	}
	m2.SweepHolders(nil)
	waitFor(t, "orphan child exit", func() bool { return !pidAlive(orphanPID) })
	waitFor(t, "orphan holder exit", func() bool { return !pidAlive(orphanHolder) })
	if fileExists(orphanSock) || fileExists(holderLogPath(orphanSock)) {
		t.Error("orphan socket or log in the previous dir survived the sweep")
	}
	if !pidAlive(keepHolder) || !fileExists(holderLogPath(keepSock)) {
		t.Fatal("sweep touched the reconnected holder in the previous dir")
	}
	if err := m2.Destroy("keep"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	waitFor(t, "kept holder exit", func() bool { return !pidAlive(keepHolder) })
	if fileExists(holderLogPath(keepSock)) {
		t.Error("Destroy left the holder log behind")
	}
}

// TestHolder_LogFile checks the holder's log file: owner-only, written by the
// holder, and removed by Destroy. A log without a socket is swept.
func TestHolder_LogFile(t *testing.T) {
	dir := shortTempDir(t)
	m := newHolderManager(dir)
	if err := m.Create("lg", t.TempDir(), []string{"sh", "-c", "exec cat"}, nil, 80, 24); err != nil {
		t.Fatalf("Create: %v", err)
	}
	socket, _ := m.HolderInfo("lg")
	logPath := holderLogPath(socket)
	st, err := os.Lstat(logPath)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
		t.Fatalf("holder log %s: %v, %v; want a 0600 regular file", logPath, st, err)
	}
	waitFor(t, "holder log line", func() bool { return strings.Contains(holderLogTail(socket), "started child pid") })
	if err := m.Destroy("lg"); err != nil {
		t.Fatal(err)
	}
	if fileExists(logPath) {
		t.Error("Destroy left the holder log behind")
	}

	// An old holder log without a socket is swept; a recent one (its holder
	// may be starting) and files not named like holder logs are kept.
	old := time.Now().Add(-2 * holderLogSweepAge)
	stray := filepath.Join(dir, "2222222222222222.log")
	fresh := filepath.Join(dir, "3333333333333333.log")
	other := filepath.Join(dir, "notes.log")
	for _, p := range []string{stray, fresh, other} {
		if err := os.WriteFile(p, []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{stray, other} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	m.SweepHolders(nil)
	if fileExists(stray) {
		t.Error("sweep kept an old holder log with no holder socket")
	}
	if !fileExists(fresh) {
		t.Error("sweep removed a recent holder log (its holder may be starting)")
	}
	if !fileExists(other) {
		t.Error("sweep removed a file not named like a holder log")
	}
}

// TestHolder_LogTailOnLostHolder checks that a holder's failures reach
// agentd's own log: when the holder dies and cannot be redialled, agentd's
// warning quotes the holder's log.
func TestHolder_LogTailOnLostHolder(t *testing.T) {
	var buf safeBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	dir := shortTempDir(t)
	m := newHolderManager(dir)
	if err := m.Create("lost", t.TempDir(), []string{"sh", "-c", "exec cat"}, nil, 80, 24); err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = m.Destroy("lost") })
	socket, holderPID := m.HolderInfo("lost")
	pid, _ := m.PID("lost")
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	waitFor(t, "holder log line", func() bool { return strings.Contains(holderLogTail(socket), "started child pid") })

	if err := syscall.Kill(holderPID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "session to end", func() bool { _, err := m.WaitError("lost"); return err == nil })
	waitFor(t, "lost-holder warning", func() bool { return strings.Contains(buf.String(), "pty holder connection lost") })
	if line := buf.String(); !strings.Contains(line, "holder_log=") || !strings.Contains(line, "started child pid") {
		t.Errorf("lost-holder warning does not quote the holder log: %s", line)
	}
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestHolder_DialSlotsBounded checks that holder handshakes are capped and a
// dial that finds every slot taken gives up after the dial timeout instead
// of queueing without bound.
func TestHolder_DialSlotsBounded(t *testing.T) {
	old := holderDialTimeout
	holderDialTimeout = 200 * time.Millisecond
	t.Cleanup(func() { holderDialTimeout = old })

	dir := shortTempDir(t)
	socket := holderSocketPath(dir, "slots")
	fakeHolder(t, socket, holderProtoVersion)
	for i := 0; i < maxConcurrentHolderDials; i++ {
		holderDialSem <- struct{}{}
	}
	start := time.Now()
	_, err := dialHolder(socket)
	for i := 0; i < maxConcurrentHolderDials; i++ {
		<-holderDialSem
	}
	if err == nil || !strings.Contains(err.Error(), "too many holder handshakes") {
		t.Fatalf("dial with all slots taken = %v, want a too-many-handshakes error", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("dial waited %s for a slot; want about the dial timeout", elapsed)
	}
}

// TestHolderLogTail_FIFODoesNotBlock checks a FIFO planted at a log path
// neither hangs agentd nor is read as a log.
func TestHolderLogTail_FIFODoesNotBlock(t *testing.T) {
	dir := shortTempDir(t)
	socket := holderSocketPath(dir, "fifo")
	if err := syscall.Mkfifo(holderLogPath(socket), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() { done <- holderLogTail(socket) }()
	select {
	case got := <-done:
		if got != "" {
			t.Errorf("holderLogTail on a FIFO = %q, want empty", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("holderLogTail blocked on a FIFO")
	}
}

func TestRecordHolderDir(t *testing.T) {
	root := t.TempDir()
	rec := filepath.Join(root, "holder-dirs.state")
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	for _, d := range []string{a, b} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if prev, err := RecordHolderDir(rec, a); err != nil || len(prev) != 0 {
		t.Fatalf("first record = %v, %v; want none", prev, err)
	}
	if prev, err := RecordHolderDir(rec, a); err != nil || len(prev) != 0 {
		t.Fatalf("same dir again = %v, %v; want none", prev, err)
	}
	if prev, err := RecordHolderDir(rec, b); err != nil || !reflect.DeepEqual(prev, []string{a}) {
		t.Fatalf("after switching to b = %v, %v; want [%s]", prev, err, a)
	}
	if prev, err := RecordHolderDir(rec, a); err != nil || !reflect.DeepEqual(prev, []string{b}) {
		t.Fatalf("after switching back to a = %v, %v; want [%s]", prev, err, b)
	}
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	if prev, err := RecordHolderDir(rec, a); err != nil || len(prev) != 0 {
		t.Fatalf("after b was deleted = %v, %v; want none", prev, err)
	}
	if st, err := os.Stat(rec); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("record mode = %v, %v; want 0600", st, err)
	}

	if err := os.WriteFile(rec, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RecordHolderDir(rec, a); err == nil {
		t.Error("a corrupt record was not reported")
	}
	if prev, err := RecordHolderDir(rec, b+"x"); err != nil || !reflect.DeepEqual(prev, []string{a}) {
		t.Errorf("after rewriting a corrupt record = %v, %v; want [%s]", prev, err, a)
	}
}
