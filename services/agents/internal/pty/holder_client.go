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
	holderPID int

	mu         sync.Mutex // guards conn and destroying; serialises writes to conn
	conn       *net.UnixConn
	destroying bool
}

func (l *holderLink) currentConn() *net.UnixConn {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.conn
}

// sendKill asks the holder to kill the child and close the master. It also
// marks the link as destroying so a resulting disconnect is not redialled.
func (l *holderLink) sendKill() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.destroying = true
	if l.conn == nil {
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

func (l *holderLink) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.destroying = true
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

// ensureHolderDir creates the holder socket directory with owner-only access.
// Anyone who can connect to a holder socket can drive the session's terminal.
func (m *PTYManager) ensureHolderDir() error {
	if err := os.MkdirAll(m.cfg.HolderDir, 0o700); err != nil {
		return fmt.Errorf("pty holder: create dir: %w", err)
	}
	return os.Chmod(m.cfg.HolderDir, 0o700)
}

// spawnHolder starts a holder process for a new session and waits until its
// child is running. It returns the holder's socket path.
func (m *PTYManager) spawnHolder(id, workdir string, command, env []string, cols, rows uint16) (string, error) {
	socket := holderSocketPath(m.cfg.HolderDir, id)
	if len(socket) >= maxSunPath {
		return "", fmt.Errorf("pty holder: socket path %q is too long (max %d bytes); set pty.holder_dir to a shorter path", socket, maxSunPath-1)
	}
	if err := m.ensureHolderDir(); err != nil {
		return "", err
	}
	argv, err := m.holderCommand()
	if err != nil {
		return "", err
	}
	if env == nil {
		env = os.Environ()
	}
	spec, err := json.Marshal(holderSpec{
		Argv: command, Dir: workdir, Env: env,
		Cols: cols, Rows: rows, BufferSize: m.cfg.BufferSize, Socket: socket,
	})
	if err != nil {
		return "", err
	}

	readyR, readyW, err := os.Pipe()
	if err != nil {
		return "", err
	}
	defer func() { _ = readyR.Close() }()

	hcmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec // agentd's own binary or a test-configured command
	hcmd.Dir = "/"
	hcmd.Stdin = bytes.NewReader(spec)
	hcmd.ExtraFiles = []*os.File{readyW} // fd 3
	// Own session and process group: signals aimed at agentd's group
	// (launchd, a controlling terminal) must not reach the holder.
	hcmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := hcmd.Start(); err != nil {
		_ = readyW.Close()
		return "", fmt.Errorf("pty holder: start: %w", err)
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
		return "", errors.New("pty holder: timed out waiting for holder to start")
	}
	if res.err != nil {
		_ = hcmd.Process.Kill()
		return "", fmt.Errorf("pty holder: read ready: %w", res.err)
	}
	if res.r.Error != "" {
		return "", fmt.Errorf("pty holder: %s", res.r.Error)
	}
	return socket, nil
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

// dialHolder connects to the holder at socket and reads its hello (taking the
// master fd it carries) and the ring buffer snapshot.
func dialHolder(socket string) (*holderConn, error) {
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
	buf := make([]byte, 64<<10)
	oob := make([]byte, syscall.CmsgSpace(4))
	n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		return fail(fmt.Errorf("pty holder: read hello: %w", err))
	}
	if oobn > 0 {
		f, perr := fileFromRights(oob[:oobn])
		if perr != nil {
			return fail(perr)
		}
		hc.master = f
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
	for _, extra := range fds[1:] {
		_ = syscall.Close(extra)
	}
	syscall.CloseOnExec(fds[0])
	return os.NewFile(uintptr(fds[0]), "pty-master"), nil //nolint:gosec // fd is non-negative
}

// attachHolder dials a holder and registers a session backed by it.
// wantPID, if non-zero, must match the child pid the holder reports.
func (m *PTYManager) attachHolder(id, socket string, wantPID int) error {
	hc, err := dialHolder(socket)
	if err != nil {
		return err
	}
	if wantPID != 0 && hc.hello.PID != wantPID {
		hc.close()
		return fmt.Errorf("pty holder: child pid %d does not match expected %d", hc.hello.PID, wantPID)
	}
	if hc.hello.Exited {
		hc.close()
		return fmt.Errorf("pty holder: child %d already exited", hc.hello.PID)
	}
	// Prove the terminal works, not just that a socket answered: the received
	// fd must be a live PTY master.
	if _, err := pty.GetsizeFull(hc.master); err != nil {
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
		holder: &holderLink{
			socket:    socket,
			pid:       hc.hello.PID,
			holderPID: hc.hello.HolderPID,
			conn:      hc.conn,
		},
	}

	m.mu.Lock()
	if _, exists := m.sessions[id]; exists {
		m.mu.Unlock()
		hc.close()
		return fmt.Errorf("pty: session %q already exists", id)
	}
	if m.cfg.MaxSessions > 0 && len(m.sessions) >= m.cfg.MaxSessions {
		m.mu.Unlock()
		hc.close()
		return fmt.Errorf("pty: max sessions reached (%d)", m.cfg.MaxSessions)
	}
	m.sessions[id] = sess
	m.mu.Unlock()

	go m.holderReadLoop(sess, hc.r)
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
			nr, rerr := m.redialHolder(sess)
			if rerr != nil {
				slog.Warn("pty holder connection lost", "session", sess.id, "error", err, "redial_error", rerr)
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

// redialHolder reconnects a live session to its holder. The ring buffer is
// replaced by the holder's snapshot, which includes anything missed.
func (m *PTYManager) redialHolder(sess *session) (*bufio.Reader, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		time.Sleep(time.Duration(100<<attempt) * time.Millisecond)
		if sess.holder.isDestroying() {
			return nil, errors.New("session destroyed")
		}
		hc, err := dialHolder(sess.holder.socket)
		if err != nil {
			lastErr = err
			continue
		}
		if hc.master != nil {
			_ = hc.master.Close() // the session keeps its original fd (same open file)
			hc.master = nil
		}
		if hc.hello.PID != sess.holder.pid {
			hc.close()
			return nil, fmt.Errorf("pty holder: child pid changed from %d to %d", sess.holder.pid, hc.hello.PID)
		}
		sess.holder.mu.Lock()
		if sess.holder.destroying {
			sess.holder.mu.Unlock()
			hc.close()
			return nil, errors.New("session destroyed")
		}
		sess.holder.conn = hc.conn
		sess.holder.mu.Unlock()
		sess.rb.Reset(hc.snapshot)
		slog.Info("pty holder reconnected", "session", sess.id)
		return hc.r, nil
	}
	return nil, lastErr
}

// destroyHolderSession tears down a holder-backed session: ask the holder to
// kill the child, wait for the exit report, and fall back to killing the
// holder if it does not answer.
func (m *PTYManager) destroyHolderSession(sess *session) {
	l := sess.holder
	killErr := l.sendKill()
	sess.closeMaster()
	timer := time.NewTimer(holderKillWait)
	defer timer.Stop()
	select {
	case <-sess.done:
	case <-timer.C:
		// The read loop is still waiting on an open connection, so the
		// holder process is alive and its pid cannot have been reused.
		slog.Warn("pty holder did not report exit after kill; killing holder",
			"session", sess.id, "holder_pid", l.holderPID, "kill_error", killErr)
		if l.holderPID > 0 {
			_ = syscall.Kill(l.holderPID, syscall.SIGKILL)
		}
	}
	l.close()
	<-sess.done
	_ = os.Remove(l.socket)
}

// Reconnect attaches to the live holder of a session created by a previous
// agentd process. agentPID is the child pid recorded for the session; the
// holder must report the same pid. It fails unless the holder answers, hands
// over a working PTY master and its child is still running, so a session
// whose terminal is gone is never reported as reconnected.
func (m *PTYManager) Reconnect(id, socket string, agentPID int) error {
	if socket == "" {
		return errors.New("pty: reconnect: no holder socket")
	}
	if m.cfg.HolderDir != "" && filepath.Dir(socket) != filepath.Clean(m.cfg.HolderDir) {
		return fmt.Errorf("pty: reconnect: holder socket %q is outside holder dir %q", socket, m.cfg.HolderDir)
	}
	if err := m.attachHolder(id, socket, agentPID); err != nil {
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
// holder to kill its child and waits briefly for it to hang up, then removes
// the socket. A socket nobody answers on is stale and is just removed.
func (m *PTYManager) KillHolder(socket string) {
	hc, err := dialHolder(socket)
	if err == nil {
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
	_ = os.Remove(socket)
}

// SweepHolders handles holder sockets left in the holder dir at startup.
// Sockets in keep (sessions restored as live, whether or not their reconnect
// succeeded) and sockets of registered sessions are left alone. Any other
// socket belongs to an orphaned holder, which is killed, or is stale and is
// removed. Call after restoring sessions.
func (m *PTYManager) SweepHolders(keep map[string]bool) {
	if m.cfg.HolderDir == "" {
		return
	}
	entries, err := os.ReadDir(m.cfg.HolderDir)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("pty holder sweep: read dir failed", "dir", m.cfg.HolderDir, "error", err)
		}
		return
	}
	m.mu.RLock()
	owned := make(map[string]bool, len(m.sessions))
	for _, s := range m.sessions {
		if s.holder != nil {
			owned[s.holder.socket] = true
		}
	}
	m.mu.RUnlock()
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".sock") {
			continue
		}
		path := filepath.Join(m.cfg.HolderDir, e.Name())
		if keep[path] || owned[path] {
			continue
		}
		slog.Info("pty holder sweep: cleaning up unclaimed holder socket", "socket", path)
		m.KillHolder(path)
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
