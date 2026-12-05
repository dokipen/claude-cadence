package pty

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/creack/pty"

	sharedrelay "github.com/dokipen/claude-cadence/services/shared/relay"
)

// defaultBufferSize is the ring buffer capacity (and the maximum pty.buffer_size
// config accepts). A full-buffer snapshot replay over the hub relay is framed
// as: ttyd type prefix (sharedrelay.TtydFramePrefixLen = 1) + buffer contents
// + relay header (sharedrelay.TerminalFrameHeaderLen = 17), i.e.
// sharedrelay.MaxSnapshotFrameSize bytes. The hub's agent-connection read
// limit (sharedrelay.AgentMaxMessageSize) must exceed that frame size, or a
// single replay closes the whole agent connection (issue #685).
const defaultBufferSize = sharedrelay.MaxPTYBufferSize

const maxResizeDimension uint16 = 500

// Timing for the TUI repaint issued on connect (see ServeTerminal). Vars so tests can shorten them.
var (
	// repaintResizeWait bounds how long the repaint waits for the client's initial resize frame.
	repaintResizeWait = 500 * time.Millisecond
	// repaintGap separates the two Setsize calls so the TUI handles each SIGWINCH distinctly.
	repaintGap = 50 * time.Millisecond
)

// PTYConfig holds configuration for PTYManager.
type PTYConfig struct {
	// BufferSize is the ring buffer capacity in bytes. Defaults to
	// defaultBufferSize (sharedrelay.MaxPTYBufferSize); see that constant for
	// how it relates to the hub relay frame size.
	BufferSize int
	// MaxSessions is the maximum number of concurrent sessions. Zero means unlimited.
	MaxSessions int
	// HolderDir, when set, makes Create run each session under a PTY holder
	// process (see HolderMain) whose unix socket lives in this directory, so
	// the session survives an agentd restart. Empty keeps the in-process PTY.
	HolderDir string
	// PreviousHolderDirs are holder dirs that earlier agentd runs used (the
	// holder dir setting changed since). Holders found there are reconnected
	// or swept like those in HolderDir; new holders always go in HolderDir.
	PreviousHolderDirs []string
	// HolderCommand overrides the argv used to start a holder. Defaults to
	// this executable with HolderArg. Tests point it at the test binary.
	HolderCommand []string
}

// session holds per-session PTY state.
type session struct {
	id        string
	cmd       *exec.Cmd
	master    *os.File // PTY master
	rb        *RingBuffer
	writers   []io.Writer   // one per connected terminal client; emit fans output out to all of them
	done      chan struct{} // closed when PTY read goroutine exits AND cmd.Wait() has returned
	waitOnce  sync.Once     // ensures cmd.Wait() is called exactly once
	waitErr   error         // result of cmd.Wait(), set by waitOnce
	reapMu    sync.Mutex    // serialises the group kill in Destroy against the start of cmd.Wait()
	reaping   bool          // set under reapMu immediately before cmd.Wait() is called
	closeOnce sync.Once     // ensures master.Close() is called exactly once
	mu        sync.Mutex
	ioctlMu   sync.RWMutex // held for read around ioctls on master; held for write while closing it
	closed    bool         // set under ioctlMu when master is closed; guards ioctls against fd teardown
	slavePath string       // /dev/pts/N path of the slave side of the PTY
	sizeMu    sync.Mutex   // serialises PTY resizes (client resizes and repaint) and size-frame queueing across connections; never held across a network write
	repaintMu sync.Mutex   // held for the whole of a forceRepaint (bump, gap, restore)
	// repaintRestore is the size a running repaint will restore once its
	// gap ends, or nil when no repaint bump is in effect. Guarded by sizeMu.
	// While it is set the PTY reports the temporary bumped size, so size
	// frames report this instead; a client resize clears it.
	repaintRestore *pty.Winsize
	// holder is set for a session whose master is owned by a PTY holder
	// process. master is then a dup of the holder's fd, used for input and
	// size ioctls only; output arrives over the holder connection.
	holder *holderLink
}

// emit appends PTY output to the ring buffer and fans it out to active writers.
//
// The ring buffer write and the writer-list copy happen together under s.mu,
// so a connection registering in addWriter sees each chunk exactly once:
// either in its snapshot or live, never both.
func (s *session) emit(chunk []byte) {
	s.mu.Lock()
	_, _ = s.rb.Write(chunk)
	writers := append([]io.Writer(nil), s.writers...)
	s.mu.Unlock()
	for _, w := range writers {
		_, _ = w.Write(chunk)
	}
}

// hasWriters reports whether a terminal client is attached.
func (s *session) hasWriters() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.writers) > 0
}

// forceRepaint makes the program on the PTY redraw its screen: it bumps the
// column count by one (SIGWINCH) and, after gap, restores it (a second
// SIGWINCH at the real size). Columns, not rows: on a rows-only change agy
// redraws just its status line, so a viewer joining an 80-column agy session
// saw only "? for shortcuts"; a width change makes agy and claude both clear
// and redraw the whole screen (ticket 848). The restore happens only if the
// size is still the bump, so a client resize in between wins. A close of stop
// cuts the gap short; the restore still runs so the PTY is never left bumped. Only one repaint
// runs per session at a time: one started meanwhile (a redial during an
// attach repaint, say) is dropped, since the running one already makes the
// program redraw; overlapping bumps would restore to a bumped size.
func (s *session) forceRepaint(stop <-chan struct{}, gap time.Duration) {
	if !s.repaintMu.TryLock() {
		return
	}
	defer s.repaintMu.Unlock()
	s.repaintLocked(stop, gap)
}

// forceRepaintAfter is forceRepaint for a viewer joining a shared output
// stream (see PTYManager.Repaint). A repaint already running may have drawn
// before the newcomer was listening, so instead of being dropped this one
// waits for it to finish and then runs its own. A repaint lasts about gap, so
// the wait is short.
func (s *session) forceRepaintAfter(stop <-chan struct{}, gap time.Duration) {
	s.repaintMu.Lock()
	defer s.repaintMu.Unlock()
	s.repaintLocked(stop, gap)
}

// repaintLocked does the bump and restore; the caller holds repaintMu.
func (s *session) repaintLocked(stop <-chan struct{}, gap time.Duration) {
	s.sizeMu.Lock()
	size, err := s.getsize()
	if err != nil {
		s.sizeMu.Unlock()
		return
	}
	orig := *size
	bump := orig
	bump.Cols++
	_ = s.setsize(&bump)
	s.repaintRestore = &orig
	s.sizeMu.Unlock()

	// Do not hold the lock across the gap so client resizes are not blocked.
	t := time.NewTimer(gap)
	select {
	case <-t.C:
	case <-stop:
		t.Stop()
	}

	// The bump and restore are not announced with size frames: viewers keep
	// the logical size (orig) throughout. A client resize during the gap
	// clears repaintRestore and wins, so the restore is skipped.
	s.sizeMu.Lock()
	if s.repaintRestore != nil {
		if cur, err := s.getsize(); err == nil && cur.Rows == bump.Rows && cur.Cols == bump.Cols {
			_ = s.setsize(&orig)
		}
		s.repaintRestore = nil
	}
	s.sizeMu.Unlock()
}

// logicalSizeLocked returns the size viewers should be told the PTY has:
// the PTY's size, or, while a repaint bump is in effect, the size the
// repaint will restore. The caller holds sizeMu.
func (s *session) logicalSizeLocked() (*pty.Winsize, error) {
	if s.repaintRestore != nil {
		ws := *s.repaintRestore
		return &ws, nil
	}
	return s.getsize()
}

// applyClientResize resizes the PTY to cols x rows (already clamped) on
// behalf of a client resize frame. When the size viewers see changes, it
// sends a size frame with the size actually applied (read back from the PTY)
// to every connected viewer, the sender included. A resize to the current
// size sends nothing.
//
// No network write happens under sizeMu. Under sizeMu the new size is only
// stored in each writer's latest-wins pendingSize slot (see connWriter);
// the frames are sent afterwards, on one goroutine per writer that needs a
// flush, so a viewer that stops reading delays neither this resize, the
// sender's read loop, other viewers, nor new connections. Storing the slots
// under sizeMu, in the order the resizes were applied, means each slot ends
// up holding the latest size; a connection registering in
// ServeTerminalTimeout (which takes sizeMu around addWriter) either has the
// new size in its initial slot or is in the writer list here. s.mu is held
// only to copy the writer list, as in emit.
func (s *session) applyClientResize(cols, rows uint16) {
	var toFlush []*connWriter
	s.sizeMu.Lock()
	before, beforeErr := s.logicalSizeLocked()
	if err := s.setsize(&pty.Winsize{Rows: rows, Cols: cols}); err != nil {
		s.sizeMu.Unlock()
		return
	}
	// A client resize supersedes any repaint bump in progress.
	s.repaintRestore = nil
	after, err := s.getsize()
	if err == nil && (beforeErr != nil || before.Rows != after.Rows || before.Cols != after.Cols) {
		frame := sizeFrame(after)
		s.mu.Lock()
		writers := append([]io.Writer(nil), s.writers...)
		s.mu.Unlock()
		for _, w := range writers {
			if cw, ok := w.(*connWriter); ok && cw.setPendingSize(frame) {
				toFlush = append(toFlush, cw)
			}
		}
	}
	s.sizeMu.Unlock()
	for _, cw := range toFlush {
		go cw.flushSize()
	}
}

// reap calls cmd.Wait() exactly once. reaping is set under reapMu before the
// wait starts, so killGroup can tell whether the leader may already be reaped.
func (s *session) reap() {
	s.waitOnce.Do(func() {
		s.reapMu.Lock()
		s.reaping = true
		s.reapMu.Unlock()
		s.waitErr = s.cmd.Wait()
	})
}

// killGroup SIGKILLs the session's whole process group, not just the leader,
// so background jobs started by the agent's shell die with it.
// pty.StartWithSize starts the child with Setsid, so its pgid equals its pid.
//
// Race safety: the signal is sent only while holding reapMu with reaping ==
// false. reap sets reaping under the same lock before calling cmd.Wait(), so
// while we hold the lock the leader has not been reaped: it is either alive
// or a zombie, and in both cases its PID (and therefore the pgid we signal)
// is still allocated to it and cannot have been recycled. The lock is never
// held across the blocking wait, so Destroy cannot deadlock against the read
// goroutine.
//
// Once reaping has started the group kill is skipped. POSIX does forbid
// reusing a PID while a process group with that ID exists, so signalling a
// non-empty group would still be safe; but if the group has emptied, the PID
// is free and a new process could take it and lead a group of the same ID.
// We cannot tell those cases apart without racing, so we rely on
// session.Manager instead: its group kill needs a confirmed leader, and
// otherwise its session-job scan (reapSessionJobs) kills only the members it
// can verify as this session's. The reaper only runs after every holder of
// the PTY slave has closed it, so surviving jobs at this point are ones that
// detached from the terminal (e.g. `nohup cmd >log &`).
//
// As defence in depth the group is signalled only if the pid still leads its
// own group and that group is not agentd's.
func (s *session) killGroup() {
	s.reapMu.Lock()
	defer s.reapMu.Unlock()
	if s.reaping {
		slog.Debug("pty: skipping process group kill: leader reaping already started", "session", s.id,
			"pid", s.cmd.Process.Pid)
		return
	}
	pid := s.cmd.Process.Pid
	if pid <= 1 {
		return
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil || pgid != pid || pgid == syscall.Getpgrp() {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// closeMaster closes the PTY master fd idempotently. The second and subsequent
// calls are no-ops.
func (s *session) closeMaster() {
	s.closeOnce.Do(func() {
		s.ioctlMu.Lock()
		defer s.ioctlMu.Unlock()
		s.closed = true
		_ = s.master.Close()
	})
}

// setsize resizes the PTY, returning os.ErrClosed if the master has been closed.
// pty.Setsize reads the os.File's fd field, which races with the fd teardown
// that follows Close, so ioctls are serialized against closeMaster. PTY reads
// and writes do not take this lock.
func (s *session) setsize(ws *pty.Winsize) error {
	s.ioctlMu.RLock()
	defer s.ioctlMu.RUnlock()
	if s.closed {
		return os.ErrClosed
	}
	return pty.Setsize(s.master, ws)
}

// getsize returns the PTY window size; see setsize for the locking rationale.
func (s *session) getsize() (*pty.Winsize, error) {
	s.ioctlMu.RLock()
	defer s.ioctlMu.RUnlock()
	if s.closed {
		return nil, os.ErrClosed
	}
	return pty.GetsizeFull(s.master)
}

// PTYManager manages PTY sessions.
type PTYManager struct {
	sessions map[string]*session
	pending  map[string]struct{} // ids whose holder is starting; counted against MaxSessions
	mu       sync.RWMutex
	cfg      PTYConfig
}

// NewPTYManager creates a PTYManager with the given config.
func NewPTYManager(cfg PTYConfig) *PTYManager {
	if cfg.BufferSize == 0 {
		cfg.BufferSize = defaultBufferSize
	}
	return &PTYManager{
		sessions: make(map[string]*session),
		pending:  make(map[string]struct{}),
		cfg:      cfg,
	}
}

// Create starts a new PTY session. id must be unique. command is a slice of
// args (not a shell string). cols and rows of 0 default to 80x24.
func (m *PTYManager) Create(id, workdir string, command []string, env []string, cols, rows uint16) error {
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}
	if cols > maxResizeDimension {
		cols = maxResizeDimension
	}
	if rows > maxResizeDimension {
		rows = maxResizeDimension
	}
	if len(command) == 0 {
		return errors.New("pty: command must not be empty")
	}

	if m.cfg.HolderDir != "" {
		return m.createWithHolder(id, workdir, command, env, cols, rows)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.checkCapacityLocked(id); err != nil {
		return err
	}

	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = workdir
	if env != nil {
		cmd.Env = env
	}

	master, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: rows, Cols: cols})
	if err != nil {
		return fmt.Errorf("pty: start: %w", err)
	}

	slavePath := masterSlavePath(master)

	sess := &session{
		id:        id,
		cmd:       cmd,
		master:    master,
		rb:        NewRingBuffer(m.cfg.BufferSize),
		done:      make(chan struct{}),
		slavePath: slavePath,
	}
	m.sessions[id] = sess

	// Read goroutine: fan PTY output to ring buffer and active writers.
	// When the child exits, the slave PTY fd closes and master.Read returns
	// EIO. We call cmd.Wait() here to reap the child so it does not become
	// a zombie — otherwise syscall.Kill(pid, 0) would still succeed and the
	// session.Manager reconciler would never mark the session as stopped.
	go func() {
		defer close(sess.done)
		buf := make([]byte, 4096)
		for {
			n, readErr := master.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				sess.emit(chunk)
			}
			if readErr != nil {
				// Reap the child before signalling done. waitOnce ensures
				// Destroy's cmd.Wait() call is a harmless no-op if it races.
				sess.reap()
				return
			}
		}
	}()

	return nil
}

// checkCapacityLocked rejects a duplicate id or a create beyond MaxSessions.
// Caller holds m.mu.
func (m *PTYManager) checkCapacityLocked(id string) error {
	_, starting := m.pending[id]
	if _, exists := m.sessions[id]; exists || starting {
		return fmt.Errorf("pty: session %q already exists", id)
	}
	if m.cfg.MaxSessions > 0 && len(m.sessions)+len(m.pending) >= m.cfg.MaxSessions {
		return fmt.Errorf("pty: max sessions reached (%d)", m.cfg.MaxSessions)
	}
	return nil
}

// createWithHolder starts the session under a PTY holder process. The id is
// reserved while the holder starts, without holding m.mu across the wait.
func (m *PTYManager) createWithHolder(id, workdir string, command, env []string, cols, rows uint16) error {
	m.mu.Lock()
	if err := m.checkCapacityLocked(id); err != nil {
		m.mu.Unlock()
		return err
	}
	m.pending[id] = struct{}{}
	m.mu.Unlock()

	socket, _, err := m.spawnHolder(id, workdir, command, env, cols, rows)
	if err != nil {
		m.mu.Lock()
		delete(m.pending, id)
		m.mu.Unlock()
		return fmt.Errorf("pty: start holder: %w", err)
	}
	// attachHolder registers the session and releases the reservation.
	if err := m.attachHolder(id, socket, 0, 0, true); err != nil {
		m.mu.Lock()
		delete(m.pending, id)
		m.mu.Unlock()
		m.KillHolder(socket)
		return fmt.Errorf("pty: attach holder: %w", err)
	}
	return nil
}

// Get returns the internal session by ID. Returns an error if not found.
func (m *PTYManager) Get(id string) (*session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	sess, ok := m.sessions[id]
	if !ok {
		return nil, fmt.Errorf("pty: session %q not found: %w", id, ErrSessionNotFound)
	}
	return sess, nil
}

// WriteInput writes data to the PTY master for the given session.
func (m *PTYManager) WriteInput(id string, data []byte) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	sess, ok := m.sessions[id]
	if !ok {
		return fmt.Errorf("pty: session %q not found: %w", id, ErrSessionNotFound)
	}
	_, err := sess.master.Write(data)
	return err
}

// PID returns the PID of the child process for the given session.
func (m *PTYManager) PID(id string) (int, error) {
	sess, err := m.Get(id)
	if err != nil {
		return 0, err
	}
	if sess.holder != nil {
		return sess.holder.pid, nil
	}
	if sess.cmd == nil || sess.cmd.Process == nil {
		return 0, fmt.Errorf("pty: session %q has no process", id)
	}
	return sess.cmd.Process.Pid, nil
}

// OwnsProcess reports whether the session id has a handle that spawned its
// child process in this agentd run (cmd/Process set). Handles created by
// Reattach after a restart have no child process and report false, as do
// unknown IDs.
func (m *PTYManager) OwnsProcess(id string) bool {
	sess, err := m.Get(id)
	if err != nil {
		return false
	}
	return sess.cmd != nil && sess.cmd.Process != nil
}

// Destroy terminates the PTY session and cleans up its resources.
func (m *PTYManager) Destroy(id string) error {
	m.mu.Lock()
	sess, ok := m.sessions[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("pty: session %q not found: %w", id, ErrSessionNotFound)
	}
	delete(m.sessions, id)
	m.mu.Unlock()

	if sess.holder != nil {
		m.destroyHolderSession(sess)
		return nil
	}
	if sess.cmd != nil && sess.cmd.Process != nil {
		sess.killGroup()
		_ = sess.cmd.Process.Kill()
	}
	sess.closeMaster()
	<-sess.done // wait for read goroutine to exit (it calls cmd.Wait via waitOnce)
	if sess.cmd != nil {
		sess.reap() // no-op if goroutine already reaped
	}
	return nil
}

// WaitError returns the error from cmd.Wait() for the given session, or an
// error if the session is not found or has not yet exited. Callers should
// wait until the session is no longer running before calling this.
func (m *PTYManager) WaitError(id string) (error, error) {
	m.mu.RLock()
	sess, ok := m.sessions[id]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("pty: session %q not found: %w", id, ErrSessionNotFound)
	}
	select {
	case <-sess.done:
		return sess.waitErr, nil
	default:
		return nil, fmt.Errorf("pty: session %q has not exited", id)
	}
}

// HasActiveWriter reports whether the session currently has at least one active
// writer registered. Used in tests to verify the writer is never nil between
// ServeTerminal calls (no nil-writers window during relay handoff).
func (m *PTYManager) HasActiveWriter(id string) bool {
	m.mu.RLock()
	sess, ok := m.sessions[id]
	m.mu.RUnlock()
	if !ok {
		return false
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return len(sess.writers) > 0
}

// Repaint makes a TUI session redraw for a viewer that joined an output
// stream already being served, such as a second browser on a session's
// shared hub relay: ServeTerminal's repaint ran when that stream connected,
// not now. It waits the same resize window ServeTerminal does, so the
// joining viewer's initial resize lands first and the redraw happens at the
// final size, then bumps and restores the row count. ctx cancels the wait
// and cuts the gap short. Returns ErrSessionNotFound if id is unknown.
func (m *PTYManager) Repaint(ctx context.Context, id string) error {
	sess, err := m.Get(id)
	if err != nil {
		return err
	}
	resizeWait, gapDur := repaintResizeWait, repaintGap
	timer := time.NewTimer(resizeWait)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return nil
	case <-sess.done:
		return nil
	}
	sess.forceRepaintAfter(ctx.Done(), gapDur)
	return nil
}

// WriterCount returns how many terminal connections are receiving the
// session's output, or 0 if the session does not exist.
func (m *PTYManager) WriterCount(id string) int {
	m.mu.RLock()
	sess, ok := m.sessions[id]
	m.mu.RUnlock()
	if !ok {
		return 0
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return len(sess.writers)
}

// GetSlavePath returns the /dev/pts/N slave path for the given session, or
// an empty string if the session does not exist or has no slave path recorded.
func (p *PTYManager) GetSlavePath(id string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if s, ok := p.sessions[id]; ok {
		return s.slavePath
	}
	return ""
}

// BufferSize returns the configured ring buffer capacity in bytes.
func (m *PTYManager) BufferSize() int {
	return m.cfg.BufferSize
}

// ReadBuffer returns a snapshot of the ring buffer for the given session.
func (m *PTYManager) ReadBuffer(id string) ([]byte, error) {
	sess, err := m.Get(id)
	if err != nil {
		return nil, err
	}
	return sess.rb.Snapshot(), nil
}

// resizeMsg is the JSON payload for ttyd resize frames.
type resizeMsg struct {
	Columns uint16 `json:"columns"`
	Rows    uint16 `json:"rows"`
}

// sizeFramePrefix is the type byte of a server->client size frame: '3'
// followed by JSON {"columns":C,"rows":R} (the resizeMsg fields) giving the
// PTY's current size. ttyd uses '0' for output, '1' for the window title and
// '2' for preferences, so '3' is the next free type. A connection receives
// one as its very first frame, and every connection receives one whenever a
// client resize changes the PTY size. Repaint's temporary column bump is not
// announced. Clients that only handle '0' frames ignore it, so a read-only
// viewer can learn the shared PTY size without sending a resize of its own.
// The frame passes opaquely through the agentd and hub relays.
const sizeFramePrefix byte = '3'

// sizeFrame encodes ws as a size frame (see sizeFramePrefix).
func sizeFrame(ws *pty.Winsize) []byte {
	payload, _ := json.Marshal(resizeMsg{Columns: ws.Cols, Rows: ws.Rows})
	frame := make([]byte, 0, len(payload)+1)
	frame = append(frame, sizeFramePrefix)
	return append(frame, payload...)
}

// connWriter sends PTY output and size frames to one terminal connection. It
// is used by pointer so a connection can find and remove its own entry in
// session.writers.
//
// Locking. Size changes reach a connection through pendingSize, a
// latest-wins slot guarded by wmu: setting it never writes to the network,
// so it may be done while s.mu or sizeMu is held. Every frame this
// connection sends (size frames, live output, the snapshot replay) is
// written while holding sendMu, and a pending size is always swapped out
// and written under sendMu before any other frame. sendMu may be held across
// a network write, so it is per connection and is never acquired while s.mu
// or sizeMu is held. The lock order is sendMu, then sizeMu, then s.mu, then
// wmu. Together these mean that sizes reach the connection in the order they
// were applied (superseded ones may be skipped), that a size change is never
// overtaken by output written after it, and that a stalled connection only
// blocks goroutines writing to that connection.
//
// Write errors from flushSize and Write are dropped on purpose: a failed
// write means the connection is dead, and its read loop sees the same error
// and tears the connection down.
type connWriter struct {
	writeFrame func([]byte) error // sends '0' + data
	writeRaw   func([]byte) error // sends data as-is (already framed)

	sendMu sync.Mutex // held across each frame write to the connection

	wmu         sync.Mutex // guards pendingSize; never held across a write
	pendingSize []byte     // latest size frame not yet sent, or nil
}

// setPendingSize stores frame as the size to send next, replacing any
// older one not yet sent. It reports whether the slot was empty, in which
// case the caller must arrange a flushSize; otherwise a flush is already due.
func (w *connWriter) setPendingSize(frame []byte) bool {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	wasEmpty := w.pendingSize == nil
	w.pendingSize = frame
	return wasEmpty
}

// takePendingSizeLocked swaps the pending size out. The caller holds sendMu,
// so the frame it returns is written before any newer one can be taken.
func (w *connWriter) takePendingSizeLocked() []byte {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	frame := w.pendingSize
	w.pendingSize = nil
	return frame
}

// flushPendingLocked writes the pending size frame, if any. The caller
// holds sendMu.
func (w *connWriter) flushPendingLocked() error {
	if frame := w.takePendingSizeLocked(); frame != nil {
		return w.writeRaw(frame)
	}
	return nil
}

// flushSize writes the pending size frame, if any. It must not be called
// with s.mu or sizeMu held.
func (w *connWriter) flushSize() {
	w.sendMu.Lock()
	defer w.sendMu.Unlock()
	_ = w.flushPendingLocked() // best-effort, like the output writes
}

// Write sends p as a '0' output frame, after any pending size frame. emit
// calls it without holding s.mu.
func (w *connWriter) Write(p []byte) (int, error) {
	w.sendMu.Lock()
	defer w.sendMu.Unlock()
	_ = w.flushPendingLocked()
	if err := w.writeFrame(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// addWriter registers w to receive PTY output and returns the ring buffer
// snapshot taken at that instant. If initial is non-nil it is called just
// before registering, under s.mu; it must not write to the network. Both
// happen under s.mu, which emit holds while it writes the ring buffer and
// copies the writer list, so no output is missed or duplicated between the
// snapshot and the first live write.
func (s *session) addWriter(w io.Writer, initial func()) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if initial != nil {
		initial()
	}
	snapshot := s.rb.Snapshot()
	s.writers = append(s.writers, w)
	return snapshot
}

// removeWriter unregisters w, leaving every other connection's writer in
// place.
func (s *session) removeWriter(w io.Writer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := make([]io.Writer, 0, len(s.writers))
	for _, x := range s.writers {
		if x != w {
			kept = append(kept, x)
		}
	}
	if len(kept) == 0 {
		kept = nil
	}
	s.writers = kept
}

// ServeTerminal handles a WebSocket terminal connection for an existing session.
// It speaks the ttyd binary framing protocol (same as the existing ttyd implementation)
// so Terminal.tsx requires no changes during this phase.
//
// Frame format:
//   - Server->Client text frame: byte '0' + raw terminal bytes
//   - Server->Client text frame: byte '3' + JSON size {"columns":C,"rows":R}
//     (sizeFramePrefix): sent first on connect and to every viewer whenever a
//     client resize changes the PTY size. Sizes are latest-wins: a size
//     superseded before it was sent may be skipped, but the last size frame
//     a connection receives is always the PTY's current size
//   - Client->Server text frame: byte '0' + input bytes (write to PTY)
//   - Client->Server text frame: byte '1' + JSON resize {"columns":C,"rows":R}
//
// When skipReplay is false (shell sessions), the ring buffer snapshot is sent to
// the client on connect to restore recent context. When skipReplay is true (TUI/agent
// sessions), the snapshot is not replayed because TUI escape sequences are
// state-dependent and produce garbled output when replayed out of context. Instead,
// once the client's initial resize has been applied (or a short timeout elapses),
// the PTY row count is bumped and restored with a gap between, prompting the TUI
// to perform a full repaint at the final size.
//
// Several connections may be open on one session at once: each receives all
// PTY output, any of them may send input, and the last resize wins.
//
// Writes to conn have no deadline, so a client that stops reading stalls the
// session's output for every viewer. Use this only for a trusted in-process
// client such as the hub relay's loopback; serve remote clients with
// ServeTerminalTimeout.
func (m *PTYManager) ServeTerminal(ctx context.Context, id string, conn *websocket.Conn, skipReplay bool) error {
	return m.ServeTerminalTimeout(ctx, id, conn, skipReplay, 0)
}

// ServeTerminalTimeout is ServeTerminal with a deadline on each write to conn.
// PTY output is written to each viewer in turn on the session's read
// goroutine, so one client that stops reading would freeze the session for
// every other viewer and stop the PTY being drained. When a write takes longer
// than writeTimeout, coder/websocket closes conn; the read loop then ends,
// this connection's writer is removed and the other viewers carry on. Zero
// means no deadline.
func (m *PTYManager) ServeTerminalTimeout(ctx context.Context, id string, conn *websocket.Conn, skipReplay bool, writeTimeout time.Duration) error {
	sess, err := m.Get(id)
	if err != nil {
		return err
	}

	writeRaw := func(msg []byte) error {
		wctx := ctx
		if writeTimeout > 0 {
			var cancel context.CancelFunc
			wctx, cancel = context.WithTimeout(ctx, writeTimeout)
			defer cancel()
		}
		return conn.Write(wctx, websocket.MessageBinary, msg)
	}
	writeFrame := func(data []byte) error {
		msg := make([]byte, len(data)+1)
		msg[0] = '0'
		copy(msg[1:], data)
		return writeRaw(msg)
	}

	// Register this connection's writer alongside any others, taking the
	// snapshot atomically with the registration (see addWriter). On
	// disconnect only this connection's writer is removed, so other viewers
	// of the session keep receiving output (#806).
	//
	// emit releases sess.mu before calling w.Write, so the fan-out does not
	// hold sess.mu while writing to the conn. No websocket write happens
	// under sess.mu or sizeMu (see connWriter for the locking rules).
	//
	// The PTY size goes out as this connection's first frame. addWriter's
	// initial hook only stores it in the writer's pendingSize slot; sizeMu is
	// held around the registration so a concurrent client resize either lands
	// before (and is reflected in that slot) or after (and replaces it, since
	// the writer is then in the list). If the size cannot be read no frame is
	// queued. wf.sendMu is held from before registration until the size frame
	// and the snapshot replay are written, so a live emit write to this
	// connection waits behind them: the size frame comes first, then the
	// snapshot, then live output. A pending size is always written before
	// any later frame (connWriter.Write flushes it first).
	wf := &connWriter{writeFrame: writeFrame, writeRaw: writeRaw}
	wf.sendMu.Lock()
	sess.sizeMu.Lock()
	snapshot := sess.addWriter(wf, func() {
		if ws, sizeErr := sess.logicalSizeLocked(); sizeErr == nil {
			wf.setPendingSize(sizeFrame(ws))
		}
	})
	sess.sizeMu.Unlock()
	_ = wf.flushPendingLocked() // best-effort
	if !skipReplay && len(snapshot) > 0 {
		// Shell sessions: replay buffered output to give the client recent context.
		_ = writeFrame(snapshot) // best-effort
	}
	wf.sendMu.Unlock()
	rctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		sess.removeWriter(wf)
	}()

	firstResize := make(chan struct{})
	var firstResizeOnce sync.Once

	if skipReplay {
		// TUI sessions: skip ring buffer replay (state-dependent escape sequences
		// garble when replayed) and force a full repaint via SIGWINCH. The repaint
		// runs after the client's initial resize (or a short timeout) so it happens
		// at the final size while the client's terminal is listening, and the two
		// Setsize calls are separated by a gap so the TUI handles both signals.
		// Read the timing vars here, not in the goroutine, so it never races with test overrides.
		resizeWait, gapDur := repaintResizeWait, repaintGap
		go func() {
			timer := time.NewTimer(resizeWait)
			defer timer.Stop()
			select {
			case <-firstResize:
			case <-timer.C:
			case <-rctx.Done():
				return
			}
			sess.forceRepaint(rctx.Done(), gapDur)
		}()
	}

	// Read loop: process input and resize frames from the client.
	for {
		_, data, readErr := conn.Read(ctx)
		if readErr != nil {
			return nil // client disconnected — not an error
		}
		if len(data) == 0 {
			continue
		}
		switch data[0] {
		case '0': // input to PTY
			_, _ = sess.master.Write(data[1:])
		case '1': // resize
			var resize resizeMsg
			if jsonErr := json.Unmarshal(data[1:], &resize); jsonErr == nil {
				if resize.Columns > 0 && resize.Rows > 0 {
					if resize.Columns > maxResizeDimension {
						resize.Columns = maxResizeDimension
					}
					if resize.Rows > maxResizeDimension {
						resize.Rows = maxResizeDimension
					}
					sess.applyClientResize(resize.Columns, resize.Rows)
					firstResizeOnce.Do(func() { close(firstResize) })
				}
			}
		}
	}
}
