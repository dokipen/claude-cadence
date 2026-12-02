package pty

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
)

// holderLink is agentd's side of a session backed by a PTY holder process.
type holderLink struct {
	socket    string
	pid       int // child pid, from the holder's hello
	holderPID int // verified against the socket peer's credentials

	mu         sync.Mutex // guards conn, destroying and redialing; serialises writes to conn
	conn       *net.UnixConn
	destroying bool
	redialing  bool          // the read loop lost conn and is redialing; holderPID is unverified
	closed     chan struct{} // closed when the link is being torn down; wakes a redial sleep
	closeOnce  sync.Once
}

func newHolderLink(socket string, pid, holderPID int, conn *net.UnixConn) *holderLink {
	return &holderLink{socket: socket, pid: pid, holderPID: holderPID, conn: conn, closed: make(chan struct{})}
}

// markDestroyingLocked flags teardown and wakes any redial sleep. Caller
// holds l.mu.
func (l *holderLink) markDestroyingLocked() {
	l.destroying = true
	l.closeOnce.Do(func() { close(l.closed) })
}

// sendKill asks the holder to kill the child and close the master. It also
// marks the link as destroying so a resulting disconnect is not redialled.
func (l *holderLink) sendKill() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.markDestroyingLocked()
	if l.conn == nil || l.redialing {
		return errors.New("pty holder: not connected")
	}
	_ = l.conn.SetWriteDeadline(time.Now().Add(holderWriteTimeout))
	return writeFrame(l.conn, frameKill, nil)
}

func (l *holderLink) isDestroying() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.destroying
}

// holderPIDVerified reports whether holderPID is known to be the live holder:
// the read loop holds an open connection whose peer was checked against it.
// While redialing the holder may be gone and its pid reused.
func (l *holderLink) holderPIDVerified() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.redialing && l.conn != nil && l.holderPID > 0
}

func (l *holderLink) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.markDestroyingLocked()
	if l.conn != nil {
		_ = l.conn.Close()
	}
}

// holderCommand returns the argv used to start a holder: the configured
// HolderCommand, or this executable with HolderArg.
func (m *PTYManager) holderCommand() ([]string, error) {
	if len(m.cfg.HolderCommand) > 0 {
		return m.cfg.HolderCommand, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("pty holder: locate executable: %w", err)
	}
	return []string{exe, HolderArg}, nil
}

// checkHolderDir verifies the holder dir is a real directory (not a symlink)
// owned by this user with no group/other access. Anyone who can connect to a
// holder socket can drive the session's terminal.
func checkHolderDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("pty holder: %s is not a directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("pty holder: %s is owned by uid %d, not %d", dir, st.Uid, os.Geteuid())
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("pty holder: %s has mode %v; it must not be accessible to group or others", dir, fi.Mode().Perm())
	}
	return nil
}

// ensureHolderDir creates the holder dir (0700) if needed, tightens the mode
// of an existing dir we own, and then checks it (see checkHolderDir).
func (m *PTYManager) ensureHolderDir() error {
	dir := m.cfg.HolderDir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("pty holder: create dir: %w", err)
	}
	if fi, err := os.Lstat(dir); err == nil && fi.IsDir() && fi.Mode().Perm()&0o077 != 0 {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) == os.Geteuid() {
			_ = os.Chmod(dir, 0o700)
		}
	}
	return checkHolderDir(dir)
}

// holderDirs returns the configured holder dir followed by the previous
// ones, cleaned and without duplicates or empty entries.
func (m *PTYManager) holderDirs() []string {
	seen := make(map[string]bool)
	var dirs []string
	for _, d := range append([]string{m.cfg.HolderDir}, m.cfg.PreviousHolderDirs...) {
		if d == "" {
			continue
		}
		d = filepath.Clean(d)
		if !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	return dirs
}

// validHolderSocket reports whether socket is a socket name directly inside
// the configured holder dir or a previous one. Socket paths come from
// persisted session files, so they are checked before agentd dials, signals
// or removes anything.
func (m *PTYManager) validHolderSocket(socket string) error {
	dirs := m.holderDirs()
	if len(dirs) == 0 {
		return errors.New("pty holder: no holder dir configured")
	}
	if isHolderFileName(filepath.Base(socket), ".sock") {
		parent := filepath.Dir(socket)
		for _, d := range dirs {
			if parent == d {
				return nil
			}
		}
	}
	return fmt.Errorf("pty holder: socket %q is not a holder socket in %q", socket, strings.Join(dirs, ", "))
}

// removeSocketFile removes path only if it is a unix socket.
func removeSocketFile(path string) {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(path)
	}
}

// removeHolderLog removes the log file of the holder at socket, if it is a
// regular file.
func removeHolderLog(socket string) {
	path := holderLogPath(socket)
	if !isHolderFileName(filepath.Base(path), ".log") {
		return
	}
	if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
		_ = os.Remove(path)
	}
}

// holderLogSweepAge is how old an unclaimed log without a socket must be
// before SweepHolders removes it.
const holderLogSweepAge = time.Minute

// holderLogTailMax is how much of a holder's log agentd quotes in its own log.
const holderLogTailMax = 2 << 10

// holderLogTail returns the last holderLogTailMax bytes of the holder's log
// file, or "" if there is none.
func holderLogTail(socket string) string {
	f, err := os.OpenFile(holderLogPath(socket), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	off := fi.Size() - holderLogTailMax
	if off < 0 {
		off = 0
	}
	buf := make([]byte, fi.Size()-off)
	n, _ := f.ReadAt(buf, off)
	return strings.TrimSpace(string(buf[:n]))
}

// spawnHolder starts a holder process for a new session and waits until its
// child is running. It returns the holder's socket path and pid.
func (m *PTYManager) spawnHolder(id, workdir string, command, env []string, cols, rows uint16) (string, int, error) {
	socket := holderSocketPath(m.cfg.HolderDir, id)
	if len(socket) >= maxSunPath {
		return "", 0, fmt.Errorf("pty holder: socket path %q is too long (max %d bytes); set pty.holder_dir to a shorter path", socket, maxSunPath-1)
	}
	if err := m.ensureHolderDir(); err != nil {
		return "", 0, err
	}
	argv, err := m.holderCommand()
	if err != nil {
		return "", 0, err
	}
	// Resolve the program here, with agentd's PATH, exactly as the in-process
	// exec.Command did: the holder runs with an empty environment.
	path, err := exec.LookPath(command[0])
	if err != nil {
		return "", 0, fmt.Errorf("pty: start: %w", err)
	}
	if !filepath.IsAbs(path) {
		if path, err = filepath.Abs(path); err != nil {
			return "", 0, err
		}
	}
	child := append([]string{path}, command[1:]...)
	if env == nil {
		env = os.Environ()
	}
	spec, err := json.Marshal(holderSpec{
		Argv: child, Dir: workdir, Env: env,
		Cols: cols, Rows: rows, BufferSize: m.cfg.BufferSize, Socket: socket,
		LingerMS: holderLinger.Milliseconds(),
	})
	if err != nil {
		return "", 0, err
	}

	// The holder's stderr goes to an owner-only log file next to its socket.
	// O_NOFOLLOW: the dir is checked, but never write through a planted link.
	// O_NONBLOCK: a FIFO planted at the path must not hang the open; the
	// mode check below then rejects it.
	logFile, lerr := os.OpenFile(holderLogPath(socket), os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if lerr == nil {
		if fi, err := logFile.Stat(); err != nil || !fi.Mode().IsRegular() {
			_ = logFile.Close()
			lerr = errors.New("not a regular file")
		}
	}
	if lerr != nil {
		slog.Warn("pty holder: cannot open log file; holder errors will not be recorded", "socket", socket, "error", lerr)
		logFile = nil
	} else {
		defer func() { _ = logFile.Close() }()
	}

	readyR, readyW, err := os.Pipe()
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = readyR.Close() }()

	hcmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec // agentd's own binary or a test-configured command
	hcmd.Dir = "/"
	hcmd.Env = []string{} // the holder needs none; the agent's env travels in the spec
	hcmd.Stdin = bytes.NewReader(spec)
	hcmd.ExtraFiles = []*os.File{readyW} // fd 3
	if logFile != nil {
		hcmd.Stderr = logFile
	}
	// Own session and process group: signals aimed at agentd's group
	// (launchd, a controlling terminal) must not reach the holder.
	hcmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := hcmd.Start(); err != nil {
		_ = readyW.Close()
		return "", 0, fmt.Errorf("pty holder: start: %w", err)
	}
	_ = readyW.Close()
	// Reap the holder whenever it exits while this agentd is alive. After an
	// agentd restart the holder is reparented and reaped by init.
	go func() { _ = hcmd.Wait() }()

	type result struct {
		r   holderReady
		err error
	}
	ch := make(chan result, 1)
	go func() {
		var r holderReady
		err := json.NewDecoder(readyR).Decode(&r)
		ch <- result{r, err}
	}()
	var res result
	select {
	case res = <-ch:
	case <-time.After(holderStartTimeout):
		_ = hcmd.Process.Kill()
		return "", 0, startFailed(socket, errors.New("pty holder: timed out waiting for holder to start"))
	}
	if res.err != nil {
		_ = hcmd.Process.Kill()
		return "", 0, startFailed(socket, fmt.Errorf("pty holder: read ready: %w", res.err))
	}
	if res.r.Error != "" {
		return "", 0, startFailed(socket, fmt.Errorf("pty holder: %s", res.r.Error))
	}
	return socket, hcmd.Process.Pid, nil
}

// startFailed logs the end of a holder's log file (a crash report, say)
// with a failed start, removes the log, and returns err.
func startFailed(socket string, err error) error {
	if tail := holderLogTail(socket); tail != "" {
		slog.Warn("pty holder failed to start", "socket", socket, "error", err, "holder_log", tail)
	}
	removeHolderLog(socket)
	return err
}

// holderConn is an open, handshaken connection to a holder.
type holderConn struct {
	conn     *net.UnixConn
	r        *bufio.Reader
	hello    holderHello
	master   *os.File // nil when the child already exited
	snapshot []byte
}

func (hc *holderConn) close() {
	_ = hc.conn.Close()
	if hc.master != nil {
		_ = hc.master.Close()
	}
}

// dialHolder connects to the holder at socket, checks that the peer is a
// process of this user whose pid matches the hello, and reads the hello
// (taking the master fd it carries) and the ring buffer snapshot.
//
// At most maxConcurrentHolderDials dials run at once: each may allocate up to
// a full ring buffer snapshot (~1 MiB), and at startup every restored session
// reconnects and every unclaimed socket is swept at about the same time.
func dialHolder(socket string) (*holderConn, error) {
	// Take the slot before connecting: a holder registers a client as soon
	// as it connects (displacing the previous one) and starts writing its
	// snapshot, so the connection must not sit idle waiting for a slot. Wait
	// at most holderDialTimeout, so callers (redial, Destroy, the sweep) stay
	// bounded even while unresponsive holders hold every slot.
	slot := time.NewTimer(holderDialTimeout)
	select {
	case holderDialSem <- struct{}{}:
		slot.Stop()
	case <-slot.C:
		return nil, fmt.Errorf("pty holder: dial %s: too many holder handshakes in progress", socket)
	}
	defer func() { <-holderDialSem }()
	c, err := net.DialTimeout("unix", socket, holderDialTimeout)
	if err != nil {
		return nil, fmt.Errorf("pty holder: dial %s: %w", socket, err)
	}
	conn := c.(*net.UnixConn)
	hc := &holderConn{conn: conn}
	fail := func(err error) (*holderConn, error) {
		hc.close()
		return nil, err
	}
	_ = conn.SetReadDeadline(time.Now().Add(holderDialTimeout))

	// The fd travels with the first byte of the hello frame. Read it with
	// ReadMsgUnix, then continue framing from whatever else that read returned.
	// ForkLock keeps a concurrent fork/exec from inheriting the received fd
	// before it is marked close-on-exec.
	buf := make([]byte, 64<<10)
	n, master, err := recvWithRights(conn, buf)
	hc.master = master
	if err != nil {
		return fail(fmt.Errorf("pty holder: read hello: %w", err))
	}
	hc.r = bufio.NewReader(io.MultiReader(bytes.NewReader(buf[:n]), conn))

	typ, payload, err := readFrame(hc.r)
	if err != nil {
		return fail(fmt.Errorf("pty holder: read hello: %w", err))
	}
	if typ != frameHello {
		return fail(fmt.Errorf("pty holder: expected hello frame, got %q", typ))
	}
	if err := json.Unmarshal(payload, &hc.hello); err != nil {
		return fail(fmt.Errorf("pty holder: decode hello: %w", err))
	}
	if hc.hello.Version != holderProtoVersion {
		return fail(fmt.Errorf("pty holder: unsupported protocol version %d", hc.hello.Version))
	}
	// The holder pid is what Destroy may SIGKILL, so take it from the kernel,
	// not from what the peer says.
	peerPID, peerUID, err := peerCred(conn)
	if err != nil {
		return fail(fmt.Errorf("pty holder: peer credentials: %w", err))
	}
	if peerUID != os.Geteuid() {
		return fail(fmt.Errorf("pty holder: socket peer runs as uid %d, not %d", peerUID, os.Geteuid()))
	}
	if peerPID != hc.hello.HolderPID {
		return fail(fmt.Errorf("pty holder: hello claims holder pid %d but the socket peer is pid %d", hc.hello.HolderPID, peerPID))
	}
	if !hc.hello.Exited && hc.master == nil {
		return fail(errors.New("pty holder: hello carried no master fd"))
	}
	typ, payload, err = readFrame(hc.r)
	if err != nil {
		return fail(fmt.Errorf("pty holder: read snapshot: %w", err))
	}
	if typ != frameSnapshot {
		return fail(fmt.Errorf("pty holder: expected snapshot frame, got %q", typ))
	}
	hc.snapshot = payload
	_ = conn.SetReadDeadline(time.Time{})
	return hc, nil
}

// recvWithRights reads the first bytes from conn together with an optional
// SCM_RIGHTS fd. The fd is marked close-on-exec atomically where the platform
// allows (MSG_CMSG_CLOEXEC on Linux), and otherwise while holding ForkLock so
// no concurrent fork/exec can inherit it. ForkLock is held only around the
// non-blocking recvmsg, never while waiting for data (RawConn.Read waits via
// the poller and honours conn's read deadline).
func recvWithRights(conn *net.UnixConn, buf []byte) (int, *os.File, error) {
	rc, err := conn.SyscallConn()
	if err != nil {
		return 0, nil, err
	}
	oob := make([]byte, syscall.CmsgSpace(4))
	var n int
	var f *os.File
	var rerr error
	err = rc.Read(func(fd uintptr) bool {
		syscall.ForkLock.RLock()
		defer syscall.ForkLock.RUnlock()
		var oobn int
		n, oobn, _, _, rerr = syscall.Recvmsg(int(fd), buf, oob, recvmsgCloexecFlag) //nolint:gosec // fd fits in int
		if rerr == syscall.EAGAIN {
			return false
		}
		if rerr == nil && oobn > 0 {
			f, rerr = fileFromRights(oob[:oobn])
		}
		return true
	})
	if err != nil {
		return 0, f, err
	}
	if rerr != nil {
		return 0, f, rerr
	}
	if n == 0 && f == nil {
		return 0, nil, io.EOF
	}
	return n, f, nil
}

// fileFromRights extracts the single fd from an SCM_RIGHTS control message,
// marks it close-on-exec, and closes any extras. Caller holds ForkLock.
func fileFromRights(oob []byte) (*os.File, error) {
	msgs, err := syscall.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, fmt.Errorf("pty holder: parse control message: %w", err)
	}
	var fds []int
	for i := range msgs {
		got, err := syscall.ParseUnixRights(&msgs[i])
		if err != nil {
			continue
		}
		fds = append(fds, got...)
	}
	if len(fds) == 0 {
		return nil, errors.New("pty holder: no fd in control message")
	}
	for _, fd := range fds {
		syscall.CloseOnExec(fd)
	}
	for _, extra := range fds[1:] {
		_ = syscall.Close(extra)
	}
	return os.NewFile(uintptr(fds[0]), "pty-master"), nil //nolint:gosec // fd is non-negative
}

// attachHolder dials a holder and registers a session backed by it.
//
// For a new session (wantPID == 0, reserved by createWithHolder) a child that
// already exited is registered as a finished session with its exit status,
// like a fast-exiting in-process command. For a reconnect, the holder must
// report the expected child pid (and holder pid, when known) and a running
// child with a working master.
func (m *PTYManager) attachHolder(id, socket string, wantPID, wantHolderPID int, reserved bool) error {
	hc, err := dialHolder(socket)
	if err != nil {
		return err
	}
	newSession := wantPID == 0
	if !newSession && hc.hello.PID != wantPID {
		hc.close()
		return fmt.Errorf("pty holder: child pid %d does not match expected %d", hc.hello.PID, wantPID)
	}
	if wantHolderPID != 0 && hc.hello.HolderPID != wantHolderPID {
		hc.close()
		return fmt.Errorf("pty holder: holder pid %d does not match expected %d", hc.hello.HolderPID, wantHolderPID)
	}

	var exitErr error
	exited := hc.hello.Exited
	if exited {
		if !newSession {
			hc.close()
			return fmt.Errorf("pty holder: child %d already exited", hc.hello.PID)
		}
		_ = hc.conn.SetReadDeadline(time.Now().Add(holderDialTimeout))
		typ, payload, rerr := readFrame(hc.r)
		if rerr != nil || typ != frameExit {
			hc.close()
			return fmt.Errorf("pty holder: child exited but no exit status: %v", rerr)
		}
		var exit holderExit
		if jerr := json.Unmarshal(payload, &exit); jerr != nil {
			hc.close()
			return fmt.Errorf("pty holder: decode exit: %w", jerr)
		}
		exitErr = exit.err()
	} else if _, err := pty.GetsizeFull(hc.master); err != nil {
		// Prove the terminal works, not just that a socket answered: the
		// received fd must be a live PTY master.
		hc.close()
		return fmt.Errorf("pty holder: master fd is not a usable terminal: %w", err)
	}

	rb := NewRingBuffer(m.cfg.BufferSize)
	_, _ = rb.Write(hc.snapshot)
	sess := &session{
		id:     id,
		master: hc.master,
		rb:     rb,
		done:   make(chan struct{}),
		holder: newHolderLink(socket, hc.hello.PID, hc.hello.HolderPID, hc.conn),
	}
	if exited {
		// Nothing to stream; the master is gone. Destroy just cleans up.
		sess.master, _ = os.Open(os.DevNull)
		sess.waitErr = exitErr
		sess.holder.markDestroyingLocked()
		_ = hc.conn.Close()
		close(sess.done)
	}

	m.mu.Lock()
	if reserved {
		delete(m.pending, id)
	} else if err := m.checkCapacityLocked(id); err != nil {
		m.mu.Unlock()
		hc.close()
		return err
	}
	m.sessions[id] = sess
	m.mu.Unlock()

	if !exited {
		go m.holderReadLoop(sess, hc.r)
	}
	return nil
}

// holderReadLoop consumes frames from the holder: output feeds the ring
// buffer and active writers, and the exit frame records the wait status and
// ends the session. If the connection drops while the session is not being
// destroyed (for example the holder dropped a stalled agentd), it redials.
func (m *PTYManager) holderReadLoop(sess *session, r *bufio.Reader) {
	defer close(sess.done)
	for {
		typ, payload, err := readFrame(r)
		if err != nil {
			if sess.holder.isDestroying() {
				sess.waitErr = errors.New("pty holder: session destroyed")
				return
			}
			sess.holder.mu.Lock()
			sess.holder.redialing = true
			if sess.holder.conn != nil {
				_ = sess.holder.conn.Close()
			}
			sess.holder.mu.Unlock()
			nr, rerr := m.redialHolder(sess)
			if rerr != nil {
				slog.Warn("pty holder connection lost", "session", sess.id, "error", err, "redial_error", rerr,
					"holder_log", holderLogTail(sess.holder.socket))
				sess.waitErr = fmt.Errorf("pty holder lost: %w", err)
				return
			}
			r = nr
			continue
		}
		switch typ {
		case frameOutput:
			sess.emit(payload)
		case frameExit:
			var exit holderExit
			if jerr := json.Unmarshal(payload, &exit); jerr != nil {
				sess.waitErr = fmt.Errorf("pty holder: decode exit: %w", jerr)
			} else {
				sess.waitErr = exit.err()
			}
			return
		}
	}
}

// redialHolder reconnects a live session to its holder, retrying for up to
// about 30s. The ring buffer is replaced by the holder's snapshot, which
// includes anything missed. Attached terminals are not replayed the gap;
// instead the program is made to repaint (see forceRepaint).
func (m *PTYManager) redialHolder(sess *session) (*bufio.Reader, error) {
	var lastErr error
	delay := 100 * time.Millisecond
	for attempt := 0; attempt < 8; attempt++ {
		select {
		case <-time.After(delay):
		case <-sess.holder.closed:
			return nil, errors.New("session destroyed")
		}
		if delay < 8*time.Second {
			delay *= 2
		}
		hc, err := dialHolder(sess.holder.socket)
		if err != nil {
			lastErr = err
			if isStaleSocketErr(err) {
				break // the holder is gone
			}
			continue
		}
		if hc.master != nil {
			_ = hc.master.Close() // the session keeps its original fd (same open file)
			hc.master = nil
		}
		if hc.hello.PID != sess.holder.pid || hc.hello.HolderPID != sess.holder.holderPID {
			hc.close()
			return nil, fmt.Errorf("pty holder: holder or child pid changed (%d/%d, want %d/%d)",
				hc.hello.HolderPID, hc.hello.PID, sess.holder.holderPID, sess.holder.pid)
		}
		sess.holder.mu.Lock()
		if sess.holder.destroying {
			sess.holder.mu.Unlock()
			hc.close()
			return nil, errors.New("session destroyed")
		}
		sess.holder.conn = hc.conn
		sess.holder.redialing = false
		sess.holder.mu.Unlock()
		sess.rb.Reset(hc.snapshot)
		slog.Info("pty holder reconnected", "session", sess.id)
		if sess.hasWriters() {
			// Attached terminals missed whatever the child wrote while the
			// link was down. Make the program redraw rather than replaying
			// raw bytes out of context.
			go sess.forceRepaint(sess.holder.closed, repaintGap)
		}
		return hc.r, nil
	}
	return nil, lastErr
}

// isStaleSocketErr reports whether a dial error means no holder is listening.
func isStaleSocketErr(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT)
}

// destroyHolderSession tears down a holder-backed session: ask the holder to
// kill the child and wait for the exit report. If the holder cannot be asked
// or does not answer, fall back to a fresh connection, then to killing the
// holder process (its pid was verified from the socket peer credentials).
func (m *PTYManager) destroyHolderSession(sess *session) {
	l := sess.holder
	killErr := l.sendKill()
	sess.closeMaster()
	timer := time.NewTimer(holderKillWait)
	defer timer.Stop()
	select {
	case <-sess.done:
		if killErr != nil {
			// The read loop ended without our kill (lost connection): make
			// sure the holder goes too.
			m.KillHolder(l.socket)
		}
	case <-timer.C:
		// Kill the holder directly only while the read loop holds an open,
		// peer-verified connection to it: then it is alive and its pid cannot
		// have been reused. Otherwise go through the socket.
		if l.holderPIDVerified() {
			slog.Warn("pty holder did not report exit after kill; killing holder",
				"session", sess.id, "holder_pid", l.holderPID, "kill_error", killErr)
			_ = syscall.Kill(l.holderPID, syscall.SIGKILL)
		} else {
			m.KillHolder(l.socket)
		}
	}
	l.close()
	<-sess.done
	// The holder unlinks its socket on exit; remove it only if nothing listens.
	if c, err := net.DialTimeout("unix", l.socket, time.Second); err == nil {
		_ = c.Close()
	} else if isStaleSocketErr(err) {
		removeSocketFile(l.socket)
	}
	removeHolderLog(l.socket)
}

// Reconnect attaches to the live holder of a session created by a previous
// agentd process. agentPID and holderPID are the pids recorded for the
// session (holderPID 0 if unknown); the holder must report the same. It fails
// unless the holder answers, hands over a working PTY master and its child is
// still running, so a session whose terminal is gone is never reported as
// reconnected.
func (m *PTYManager) Reconnect(id, socket string, agentPID, holderPID int) error {
	if err := m.validHolderSocket(socket); err != nil {
		return fmt.Errorf("pty: reconnect: %w", err)
	}
	if err := checkHolderDir(filepath.Dir(socket)); err != nil {
		return fmt.Errorf("pty: reconnect: %w", err)
	}
	if agentPID <= 0 {
		return errors.New("pty: reconnect: no agent pid")
	}
	if err := m.attachHolder(id, socket, agentPID, holderPID, false); err != nil {
		return fmt.Errorf("pty: reconnect: %w", err)
	}
	return nil
}

// HolderInfo returns the holder socket path and holder pid for a
// holder-backed session, or ("", 0) for an in-process session.
func (m *PTYManager) HolderInfo(id string) (string, int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	sess, ok := m.sessions[id]
	if !ok || sess.holder == nil {
		return "", 0
	}
	return sess.holder.socket, sess.holder.holderPID
}

// KillHolder terminates the holder listening on socket without a registered
// session (an orphan, or a session whose reconnect failed): it asks the
// holder to kill its child and waits briefly for it to report or hang up.
// A socket nobody listens on is stale and is removed. Any other dial failure
// leaves the socket in place for a later sweep. Socket paths outside the
// holder dir are refused.
func (m *PTYManager) KillHolder(socket string) {
	if err := m.validHolderSocket(socket); err != nil {
		slog.Warn("pty holder: refusing to kill", "error", err)
		return
	}
	if err := checkHolderDir(filepath.Dir(socket)); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("pty holder: refusing to kill", "error", err)
		}
		return
	}
	hc, err := dialHolder(socket)
	if err != nil {
		if isStaleSocketErr(err) {
			removeSocketFile(socket)
			removeHolderLog(socket)
		} else {
			slog.Warn("pty holder: could not reach holder to stop it; leaving its socket for the next sweep",
				"socket", socket, "error", err, "holder_log", holderLogTail(socket))
		}
		return
	}
	defer removeHolderLog(socket)
	_ = hc.conn.SetWriteDeadline(time.Now().Add(holderWriteTimeout))
	if werr := writeFrame(hc.conn, frameKill, nil); werr == nil {
		// Wait for the exit frame or the holder hanging up.
		_ = hc.conn.SetReadDeadline(time.Now().Add(holderKillWait))
		for {
			typ, _, rerr := readFrame(hc.r)
			if rerr != nil || typ == frameExit {
				break
			}
		}
	}
	hc.close()
}

// SweepHolders handles holder sockets left in the holder dir, and in any
// previous holder dir, at startup. Sockets in keep (sessions restored as
// live, whether or not their reconnect succeeded) and sockets of registered
// sessions are left alone. Any other socket belongs to an orphaned holder,
// which is stopped, or is stale and is removed. Only unix sockets are
// considered. Log files whose socket is gone and unclaimed are removed.
// Call after restoring sessions.
func (m *PTYManager) SweepHolders(keep map[string]bool) {
	m.mu.RLock()
	owned := make(map[string]bool, len(m.sessions))
	for _, s := range m.sessions {
		if s.holder != nil {
			owned[s.holder.socket] = true
		}
	}
	m.mu.RUnlock()
	claimed := func(socket string) bool { return keep[socket] || owned[socket] }

	var wg sync.WaitGroup
	var logs []string
	for _, dir := range m.holderDirs() {
		if err := checkHolderDir(dir); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				slog.Warn("pty holder sweep skipped", "dir", dir, "error", err)
			}
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			slog.Warn("pty holder sweep: read dir failed", "dir", dir, "error", err)
			continue
		}
		for _, e := range entries {
			path := filepath.Join(dir, e.Name())
			if e.Type().IsRegular() && isHolderFileName(e.Name(), ".log") {
				logs = append(logs, path)
				continue
			}
			if e.Type()&os.ModeSocket == 0 || !isHolderFileName(e.Name(), ".sock") || claimed(path) {
				continue
			}
			slog.Info("pty holder sweep: cleaning up unclaimed holder socket", "socket", path)
			wg.Add(1)
			go func() {
				defer wg.Done()
				m.KillHolder(path) // dials are bounded by holderDialSem
			}()
		}
	}
	wg.Wait()
	for _, l := range logs {
		socket := strings.TrimSuffix(l, ".log") + ".sock"
		if claimed(socket) {
			continue
		}
		if _, err := os.Lstat(socket); err == nil {
			continue // a holder KillHolder could not reach; kept for the next sweep
		}
		// A holder that is starting has its log before its socket: leave
		// recent logs for the next sweep.
		if fi, err := os.Lstat(l); err != nil || time.Since(fi.ModTime()) < holderLogSweepAge {
			continue
		}
		removeHolderLog(socket)
	}
}

// Detach releases every holder-backed session without stopping it: the
// holder connections and master fds are closed and the sessions are dropped
// from m, while the holders and their children keep running for the next
// agentd to Reconnect. In-process sessions are left as they are. agentd calls
// it on shutdown; it has the same effect as the process exiting.
func (m *PTYManager) Detach() {
	m.mu.Lock()
	var detached []*session
	for id, sess := range m.sessions {
		if sess.holder != nil {
			detached = append(detached, sess)
			delete(m.sessions, id)
		}
	}
	m.mu.Unlock()
	for _, sess := range detached {
		sess.holder.close()
		sess.closeMaster()
		<-sess.done
	}
}

// Release drops the session id from m without stopping it. For a
// holder-backed session the holder connection and master fd are closed and
// the holder and its child keep running (the caller decides separately
// whether the process should die). An in-process session cannot outlive its
// handle, so it is destroyed.
func (m *PTYManager) Release(id string) error {
	m.mu.Lock()
	sess, ok := m.sessions[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("pty: session %q not found: %w", id, ErrSessionNotFound)
	}
	if sess.holder == nil {
		m.mu.Unlock()
		return m.Destroy(id)
	}
	delete(m.sessions, id)
	m.mu.Unlock()
	sess.holder.close()
	sess.closeMaster()
	<-sess.done
	return nil
}
