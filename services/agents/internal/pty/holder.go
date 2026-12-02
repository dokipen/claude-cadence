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
	"syscall"
	"time"

	"github.com/creack/pty"
)

// HolderMain runs the current process as a per-session PTY holder and returns
// its exit code. agentd starts it by re-executing its own binary with
// HolderArg (see spawnHolder); main must call it before any other setup.
//
// The holder owns the PTY master, is the child's parent, and outlives agentd:
//   - it ignores SIGHUP and SIGPIPE (it cannot rely on the child for this:
//     Node resets inherited dispositions) and runs in its own session (agentd
//     starts it with Setsid), so launchd's process-group handling and the
//     hangup of agentd's terminal do not reach it;
//   - it is the only reader of the master and always drains it into its own
//     ring buffer, so the child never blocks on a full tty buffer while agentd
//     is down;
//   - it serves one agentd connection at a time on a unix socket, handing it a
//     dup of the master (SCM_RIGHTS) for input and size ioctls, and streaming
//     the ring buffer snapshot, output and the child's exit status.
//
// Inputs: a holderSpec JSON on stdin. Output: one holderReady JSON on fd 3.
func HolderMain() int {
	signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)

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

	// A leftover socket file at this path can only be stale: agentd picks the
	// path per session and never starts two holders for one session.
	_ = os.Remove(spec.Socket)
	oldMask := syscall.Umask(0o077)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: spec.Socket, Net: "unix"})
	syscall.Umask(oldMask)
	if err != nil {
		return fail(fmt.Errorf("listen: %w", err))
	}
	defer func() { _ = ln.Close() }() // also unlinks the socket

	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...) //nolint:gosec // argv comes from agentd over a private pipe
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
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

	go h.acceptLoop(ln)
	h.drain()

	select {
	case <-h.collected:
	case <-time.After(holderLinger):
	}
	return 0
}

type holder struct {
	cmd    *exec.Cmd
	master *os.File
	rb     *RingBuffer

	closeOnce sync.Once

	mu     sync.Mutex // guards client, exited, exit and every write to client
	client *net.UnixConn
	exited bool
	exit   holderExit

	collected   chan struct{} // closed once a client has received the exit frame
	collectOnce sync.Once
}

func (h *holder) closeMaster() {
	h.closeOnce.Do(func() { _ = h.master.Close() })
}

// send writes one frame to c with a deadline. Caller holds h.mu.
func (h *holder) send(c *net.UnixConn, typ byte, payload []byte) error {
	_ = c.SetWriteDeadline(time.Now().Add(holderWriteTimeout))
	return writeFrame(c, typ, payload)
}

// dropClientLocked disconnects the current client. Caller holds h.mu.
func (h *holder) dropClientLocked() {
	if h.client != nil {
		_ = h.client.Close()
		h.client = nil
	}
}

// drain reads the master until the child side hangs up, then reaps the child
// and reports its exit status to the connected client, if any.
func (h *holder) drain() {
	buf := make([]byte, 32<<10)
	for {
		n, err := h.master.Read(buf)
		if n > 0 {
			h.mu.Lock()
			_, _ = h.rb.Write(buf[:n])
			if h.client != nil {
				if werr := h.send(h.client, frameOutput, buf[:n]); werr != nil {
					h.dropClientLocked()
				}
			}
			h.mu.Unlock()
		}
		if err != nil {
			break
		}
	}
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

	h.mu.Lock()
	h.exited = true
	h.exit = exit
	if h.client != nil {
		h.deliverExitLocked(h.client)
	}
	h.mu.Unlock()
}

// deliverExitLocked sends the exit frame to c. Caller holds h.mu.
func (h *holder) deliverExitLocked(c *net.UnixConn) {
	payload, _ := json.Marshal(h.exit)
	if err := h.send(c, frameExit, payload); err != nil {
		h.dropClientLocked()
		return
	}
	h.collectOnce.Do(func() { close(h.collected) })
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

// serve registers c as the client (displacing any previous one), sends the
// hello (with the master fd), the ring buffer snapshot and, if the child has
// already exited, its exit status; then handles kill requests until c closes.
func (h *holder) serve(c *net.UnixConn) {
	h.mu.Lock()
	h.dropClientLocked()

	hello, _ := json.Marshal(holderHello{
		Version:   holderProtoVersion,
		PID:       h.cmd.Process.Pid,
		HolderPID: os.Getpid(),
		Exited:    h.exited,
	})
	frame := encodeFrame(frameHello, hello)
	_ = c.SetWriteDeadline(time.Now().Add(holderWriteTimeout))
	var err error
	if h.exited {
		_, err = c.Write(frame)
	} else {
		err = h.sendWithMaster(c, frame)
	}
	if err == nil {
		err = h.send(c, frameSnapshot, h.rb.Snapshot())
	}
	if err != nil {
		h.mu.Unlock()
		_ = c.Close()
		return
	}
	h.client = c
	if h.exited {
		h.deliverExitLocked(c)
	}
	h.mu.Unlock()

	for {
		typ, _, err := readFrame(c)
		if err != nil {
			break
		}
		if typ == frameKill {
			h.kill()
		}
	}

	h.mu.Lock()
	if h.client == c {
		h.client = nil
	}
	h.mu.Unlock()
	_ = c.Close()
}

// sendWithMaster writes frame with a dup of the master fd attached. The fd is
// obtained via SyscallConn so the master is not switched to blocking mode.
func (h *holder) sendWithMaster(c *net.UnixConn, frame []byte) error {
	rc, err := h.master.SyscallConn()
	if err != nil {
		return err
	}
	var werr error
	if cerr := rc.Control(func(fd uintptr) {
		_, _, werr = c.WriteMsgUnix(frame, syscall.UnixRights(int(fd)), nil) //nolint:gosec // fd fits in int
	}); cerr != nil {
		return cerr
	}
	return werr
}

// kill terminates the child, the same way PTYManager.Destroy does for an
// in-process session: SIGKILL the child (only while it is unreaped, so the
// pid cannot have been reused) and close the master, which hangs up the slave
// for any remaining descendants. drain then reaps the child and reports X.
func (h *holder) kill() {
	h.mu.Lock()
	exited := h.exited
	h.mu.Unlock()
	if !exited {
		_ = h.cmd.Process.Kill()
	}
	h.closeMaster()
}
