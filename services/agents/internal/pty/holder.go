package pty

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
)

// clientQueueLen bounds the frames queued for a connected agentd. Output
// frames are at most 32 KiB, so a full queue is about 2 MiB. If agentd falls
// this far behind it is dropped; it redials and resyncs from the snapshot.
const clientQueueLen = 64

// HolderMain runs the current process as a per-session PTY holder and returns
// its exit code. agentd starts it by re-executing its own binary with
// HolderArg (see spawnHolder); main must call it before any other setup.
//
// The holder owns the PTY master, is the child's parent, and outlives agentd:
//   - it survives SIGHUP and SIGPIPE (it cannot rely on the child for this:
//     Node resets inherited dispositions) and runs in its own session (agentd
//     starts it with Setsid), so launchd's process-group handling and the
//     hangup of agentd's terminal do not reach it;
//   - it is the only reader of the master and always drains it into its own
//     ring buffer, never blocking on agentd, so the child never stalls on a
//     full tty buffer, whether or not agentd is attached;
//   - it serves one agentd connection at a time on a unix socket, handing it a
//     dup of the master (SCM_RIGHTS) for input and size ioctls, and streaming
//     the ring buffer snapshot, output and the child's exit status.
//
// Inputs: a holderSpec JSON on stdin. Output: one holderReady JSON on fd 3.
func HolderMain() int {
	// Handle (not ignore) these signals: an ignored disposition would be
	// inherited across exec by the agent, while handled ones reset to default.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGHUP, syscall.SIGPIPE)
	// The ready pipe must not leak into the agent.
	syscall.CloseOnExec(3)

	ready := os.NewFile(3, "holder-ready")
	report := func(r holderReady) {
		if ready == nil {
			return
		}
		_ = json.NewEncoder(ready).Encode(r)
		_ = ready.Close()
		ready = nil
	}
	fail := func(err error) int {
		holderLogf("start failed: %v", err)
		report(holderReady{Error: err.Error()})
		return 1
	}

	var spec holderSpec
	if err := json.NewDecoder(io.LimitReader(os.Stdin, 16<<20)).Decode(&spec); err != nil {
		return fail(fmt.Errorf("read spec: %w", err))
	}
	if len(spec.Argv) == 0 || spec.Socket == "" {
		return fail(errors.New("invalid spec: argv and socket are required"))
	}
	if spec.BufferSize <= 0 {
		spec.BufferSize = defaultBufferSize
	}

	// A leftover socket at this path can only be stale: agentd picks the path
	// per session and never starts two holders for one session.
	if fi, err := os.Lstat(spec.Socket); err == nil && fi.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(spec.Socket)
	}
	oldMask := syscall.Umask(0o077)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: spec.Socket, Net: "unix"})
	syscall.Umask(oldMask)
	if err != nil {
		return fail(fmt.Errorf("listen: %w", err))
	}
	defer func() { _ = ln.Close() }() // also unlinks the socket

	cmd := &exec.Cmd{Path: spec.Argv[0], Args: spec.Argv, Dir: spec.Dir, Env: spec.Env}
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: spec.Rows, Cols: spec.Cols})
	if err != nil {
		return fail(fmt.Errorf("start: %w", err))
	}

	h := &holder{
		cmd:       cmd,
		master:    master,
		rb:        NewRingBuffer(spec.BufferSize),
		collected: make(chan struct{}),
	}
	report(holderReady{PID: cmd.Process.Pid, HolderPID: os.Getpid()})
	holderLogf("started child pid %d", cmd.Process.Pid)

	linger := holderLinger
	if spec.LingerMS > 0 {
		linger = time.Duration(spec.LingerMS) * time.Millisecond
	}

	go h.acceptLoop(ln)
	h.drain()

	select {
	case <-h.collected:
		holderLogf("exit status collected; exiting")
	case <-time.After(linger):
		holderLogf("no client collected the exit status within %s; exiting", linger)
	}
	return 0
}

// holderLogMu guards holderLogged, the bytes holderLogf has written.
var (
	holderLogMu  sync.Mutex
	holderLogged int
)

// holderLogf writes a timestamped line to the holder's stderr, which agentd
// points at the holder's log file (see holderLogPath). Output stops at
// maxHolderLog bytes so a misbehaving client cannot fill the disk.
func holderLogf(format string, args ...any) {
	line := time.Now().UTC().Format(time.RFC3339) + " " + fmt.Sprintf(format, args...) + "\n"
	holderLogMu.Lock()
	defer holderLogMu.Unlock()
	if holderLogged+len(line) > maxHolderLog {
		return
	}
	holderLogged += len(line)
	_, _ = os.Stderr.WriteString(line)
}

type holder struct {
	cmd    *exec.Cmd
	master *os.File
	rb     *RingBuffer

	closeOnce sync.Once

	mu           sync.Mutex // guards client, reaping, masterClosed, exited and exit; never held across socket I/O
	client       *holderClient
	reaping      bool // set under mu immediately before cmd.Wait(): the pid may be reaped from then on
	masterClosed bool // set under mu just before the master is closed
	exited       bool
	exit         holderExit

	collected   chan struct{} // closed once a client has received the exit frame
	collectOnce sync.Once
}

// holderClient is one connected agentd. Frames are queued under holder.mu and
// written by the client's own goroutine, so a slow or stalled agentd never
// blocks the master drain.
type holderClient struct {
	conn      *net.UnixConn
	out       chan clientFrame
	stopOnce  sync.Once
	closeOnce sync.Once
	// flushBy is the UnixNano deadline for flushing the queue once stop has
	// been called, or 0 while the client is live.
	flushBy atomic.Int64
}

// stop ends c's queue without closing conn: writeLoop flushes the frames
// already queued (always including the hello and snapshot), all within one
// holderWriteTimeout, then closes conn. Dropping a lagging client this way,
// rather than closing conn at once, means a client dropped before its write
// loop ran still gets its hello, sees the drop as a lost connection and
// redials, instead of failing the dial with "read hello: EOF". The flush
// window is absolute from stop: a write loop not scheduled for a whole
// holderWriteTimeout fails its writes, which is accepted as pathological.
// serve's read loop deliberately outlives stop, until writeLoop closes conn.
// Caller holds h.mu (it is the only sender on out).
func (c *holderClient) stop() {
	c.stopOnce.Do(func() {
		by := time.Now().Add(holderWriteTimeout)
		c.flushBy.Store(by.UnixNano())
		// Also bound a write already in flight; this does not block.
		_ = c.conn.SetWriteDeadline(by)
		close(c.out)
	})
}

type clientFrame struct {
	data  []byte
	hasFD bool // attach fd, a dup of the master (hello frame); writeLoop closes it
	fd    int

	exitMark bool // successful write delivers the exit status
}

func (c *holderClient) close() {
	c.stopOnce.Do(func() { close(c.out) })
	c.closeOnce.Do(func() { _ = c.conn.Close() })
}

// closeMaster closes the master once. masterClosed is set under mu first, so
// serve never promises a new client a master fd it can no longer dup.
// Caller must not hold mu.
func (h *holder) closeMaster() {
	h.closeOnce.Do(func() {
		h.mu.Lock()
		h.masterClosed = true
		h.mu.Unlock()
		_ = h.master.Close()
	})
}

// dupMasterLocked returns a close-on-exec dup of the master fd, or -1 once
// the master is closed or cannot be duplicated. Caller holds mu.
func (h *holder) dupMasterLocked() int {
	if h.masterClosed {
		return -1
	}
	rc, err := h.master.SyscallConn()
	if err != nil {
		return -1
	}
	dup := -1
	if cerr := rc.Control(func(fd uintptr) {
		syscall.ForkLock.RLock()
		defer syscall.ForkLock.RUnlock()
		if d, derr := syscall.Dup(int(fd)); derr == nil { //nolint:gosec // fd fits in int
			syscall.CloseOnExec(d)
			dup = d
		}
	}); cerr != nil {
		return -1
	}
	return dup
}

// enqueueLocked queues a frame for the current client. If its queue is full
// the client is dropped: it gets no more frames, and writeLoop closes it once
// the queued ones are flushed (see holderClient.stop). Caller holds h.mu.
func (h *holder) enqueueLocked(f clientFrame) {
	c := h.client
	if c == nil {
		return
	}
	select {
	case c.out <- f:
	default:
		h.client = nil
		c.stop()
		holderLogf("dropping client: output queue full")
	}
}

// drain reads the master until the child side hangs up, then reaps the child
// and queues its exit status for the connected client, if any.
func (h *holder) drain() {
	buf := make([]byte, 32<<10)
	for {
		n, err := h.master.Read(buf)
		if n > 0 {
			frame := encodeFrame(frameOutput, buf[:n])
			h.mu.Lock()
			_, _ = h.rb.Write(buf[:n])
			h.enqueueLocked(clientFrame{data: frame})
			h.mu.Unlock()
		}
		if err != nil {
			break
		}
	}
	h.mu.Lock()
	h.reaping = true
	h.mu.Unlock()
	waitErr := h.cmd.Wait()
	h.closeMaster()

	exit := holderExit{Code: 0}
	if ps := h.cmd.ProcessState; ps != nil {
		exit.Code = ps.ExitCode()
		exit.Status = ps.String()
	} else if waitErr != nil {
		exit.Code = -1
		exit.Status = waitErr.Error()
	}

	holderLogf("child exited: code %d (%s)", exit.Code, exit.Status)
	h.mu.Lock()
	h.exited = true
	h.exit = exit
	h.enqueueLocked(h.exitFrameLocked())
	h.mu.Unlock()
}

func (h *holder) exitFrameLocked() clientFrame {
	payload, _ := json.Marshal(h.exit)
	return clientFrame{data: encodeFrame(frameExit, payload), exitMark: true}
}

func (h *holder) acceptLoop(ln *net.UnixListener) {
	for {
		c, err := ln.AcceptUnix()
		if err != nil {
			return
		}
		go h.serve(c)
	}
}

// serve registers conn as the client (displacing any previous one) and queues
// the hello (with the master fd), the ring buffer snapshot and, if the child
// has already exited, its exit status. Taking the snapshot and registering
// the client under one lock hold means no output is lost or duplicated. It
// then handles kill requests until conn closes.
func (h *holder) serve(conn *net.UnixConn) {
	if !peerIsSameUser(conn) {
		holderLogf("rejected connection from a process of another user")
		_ = conn.Close()
		return
	}
	c := &holderClient{conn: conn, out: make(chan clientFrame, clientQueueLen)}

	h.mu.Lock()
	if old := h.client; old != nil {
		old.close()
	}
	// Once the master is closed the child is dead or being killed: report it
	// as exited, without an fd; the exit frame follows (now, or from drain).
	fd := -1
	if !h.exited {
		fd = h.dupMasterLocked()
	}
	hello, _ := json.Marshal(holderHello{
		Version:   holderProtoVersion,
		PID:       h.cmd.Process.Pid,
		HolderPID: os.Getpid(),
		Exited:    fd < 0,
	})
	// The hello, the only frame with an fd, must be queued first: writeLoop
	// closes each frame's fd as it writes it, and a client it gives up on
	// (write error) leaves the rest of its queue unwritten.
	c.out <- clientFrame{data: encodeFrame(frameHello, hello), hasFD: fd >= 0, fd: fd}
	c.out <- clientFrame{data: encodeFrame(frameSnapshot, h.rb.Snapshot())}
	if h.exited {
		c.out <- h.exitFrameLocked()
	}
	h.client = c
	h.mu.Unlock()

	go h.writeLoop(c)

	for {
		typ, _, err := readFrameMax(conn, 0)
		if err != nil {
			break
		}
		if typ == frameKill {
			holderLogf("kill requested")
			h.kill()
		}
	}

	h.mu.Lock()
	if h.client == c {
		h.client = nil
	}
	h.mu.Unlock()
	c.close()
}

// writeLoop writes queued frames to c with a deadline per frame, or one
// deadline for the whole flush once c is stopped. A write error drops the
// client; so does the end of its queue, after the flush.
func (h *holder) writeLoop(c *holderClient) {
	defer c.close()
	for f := range c.out {
		deadline := time.Now().Add(holderWriteTimeout)
		if by := c.flushBy.Load(); by != 0 && by < deadline.UnixNano() {
			deadline = time.Unix(0, by)
		}
		_ = c.conn.SetWriteDeadline(deadline)
		var err error
		if f.hasFD {
			_, _, err = c.conn.WriteMsgUnix(f.data, syscall.UnixRights(f.fd), nil)
			_ = syscall.Close(f.fd)
		} else {
			_, err = c.conn.Write(f.data)
		}
		if err != nil {
			h.mu.Lock()
			current := h.client == c
			if current {
				h.client = nil
			}
			h.mu.Unlock()
			if current {
				holderLogf("dropping client: write: %v", err)
			}
			return
		}
		if f.exitMark {
			h.collectOnce.Do(func() { close(h.collected) })
		}
	}
}

// kill terminates the child, the same way PTYManager.Destroy does for an
// in-process session: SIGKILL the child's whole process group (the child
// leads its own session and group) and close the master, which hangs up the
// slave for anything left. The group is signalled only under mu while
// reaping has not started, so the pid cannot have been reaped and reused.
// drain then reaps the child and reports X.
func (h *holder) kill() {
	h.mu.Lock()
	if !h.reaping {
		pid := h.cmd.Process.Pid
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	h.mu.Unlock()
	h.closeMaster()
}
