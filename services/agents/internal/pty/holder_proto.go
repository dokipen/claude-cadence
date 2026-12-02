package pty

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// HolderArg is the argv[1] that makes the agentd binary run as a PTY holder
// (see HolderMain) instead of as the daemon.
const HolderArg = "__pty-holder"

// holderProtoVersion is the version agentd and the holder exchange in the
// hello frame. A holder started by an older binary keeps running across an
// upgrade, so agentd must reject (and fall back for) versions it cannot speak.
const holderProtoVersion = 1

// Frame types. Every frame is type(1) | len(4, big endian) | payload.
const (
	frameHello    byte = 'H' // holder -> agentd: holderHello JSON, master fd attached (SCM_RIGHTS) while the child runs
	frameSnapshot byte = 'S' // holder -> agentd: ring buffer contents, sent with client registration
	frameOutput   byte = 'O' // holder -> agentd: PTY output
	frameExit     byte = 'X' // holder -> agentd: holderExit JSON, sent once the child is reaped
	frameKill     byte = 'K' // agentd -> holder: kill the child (if not reaped) and close the master
)

const (
	frameHeaderLen = 5
	// maxFramePayload bounds a frame so a corrupt length cannot make either side
	// allocate unbounded memory. The largest legitimate frame is a full ring
	// buffer snapshot (< 1 MiB, see sharedrelay.MaxPTYBufferSize).
	maxFramePayload = 4 << 20
	// maxSunPath is the smallest sockaddr_un.sun_path size among supported
	// platforms (104 on macOS, 108 on Linux), including the trailing NUL.
	maxSunPath = 104
)

// Timeouts. Vars so tests can shorten them.
var (
	// holderWriteTimeout bounds every holder -> agentd write. A stalled agentd
	// is dropped instead of blocking the master drain (and so the child).
	holderWriteTimeout = 5 * time.Second
	// holderLinger is how long a holder whose child exited waits for a client
	// to collect the exit status before exiting anyway.
	holderLinger = 10 * time.Minute
	// holderStartTimeout bounds how long agentd waits for a new holder to
	// report its child pid.
	holderStartTimeout = 10 * time.Second
	// holderDialTimeout bounds connecting to a holder and reading its hello.
	holderDialTimeout = 5 * time.Second
	// holderKillWait is how long Destroy waits for the holder to report the
	// child's exit after a kill request before killing the holder itself.
	holderKillWait = 5 * time.Second
)

// maxConcurrentHolderDials bounds dialHolder calls in flight (see dialHolder).
const maxConcurrentHolderDials = 4

var holderDialSem = make(chan struct{}, maxConcurrentHolderDials)

// maxHolderLog caps what a holder writes to its log file itself. A Go runtime
// crash report also goes to the file and is not counted.
const maxHolderLog = 64 << 10

// holderSpec is what agentd sends a new holder on its stdin. It travels over
// a pipe rather than argv so the child's environment stays out of ps.
type holderSpec struct {
	Argv       []string `json:"argv"`
	Dir        string   `json:"dir"`
	Env        []string `json:"env"`
	Cols       uint16   `json:"cols"`
	Rows       uint16   `json:"rows"`
	BufferSize int      `json:"buffer_size"`
	Socket     string   `json:"socket"`
	// LingerMS is how long the holder waits, once its child has exited, for
	// a client to collect the exit status. Zero means holderLinger's default.
	LingerMS int64 `json:"linger_ms,omitempty"`
}

// holderReady is what the holder reports on its ready pipe (fd 3) once its
// socket is listening and the child has started, or why it could not start.
type holderReady struct {
	PID       int    `json:"pid,omitempty"`
	HolderPID int    `json:"holder_pid,omitempty"`
	Error     string `json:"error,omitempty"`
}

// holderHello is the first frame on every holder connection.
type holderHello struct {
	Version   int  `json:"version"`
	PID       int  `json:"pid"`
	HolderPID int  `json:"holder_pid"`
	Exited    bool `json:"exited"` // child already reaped: no fd attached, an X frame follows the snapshot
}

// holderExit carries the child's wait status.
type holderExit struct {
	Code   int    `json:"code"`   // exit code, or -1 if killed by a signal
	Status string `json:"status"` // os.ProcessState.String(), e.g. "exit status 1" or "signal: killed"
}

// err converts the exit status into the error cmd.Wait() would have returned:
// nil for a clean exit, otherwise an error carrying the status text.
func (e holderExit) err() error {
	if e.Code == 0 {
		return nil
	}
	if e.Status == "" {
		return fmt.Errorf("exit status %d", e.Code)
	}
	return errors.New(e.Status)
}

// encodeFrame returns a complete frame. Building it in one buffer lets each
// frame go out in a single write, so frames from concurrent writers never
// interleave.
func encodeFrame(typ byte, payload []byte) []byte {
	buf := make([]byte, frameHeaderLen+len(payload))
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:frameHeaderLen], uint32(len(payload))) //nolint:gosec // payload is bounded by maxFramePayload
	copy(buf[frameHeaderLen:], payload)
	return buf
}

func writeFrame(w io.Writer, typ byte, payload []byte) error {
	if len(payload) > maxFramePayload {
		return fmt.Errorf("pty holder: frame payload too large (%d bytes)", len(payload))
	}
	_, err := w.Write(encodeFrame(typ, payload))
	return err
}

func readFrame(r io.Reader) (byte, []byte, error) {
	return readFrameMax(r, maxFramePayload)
}

// readFrameMax reads a frame whose payload may be at most limit bytes. The
// holder reads agentd's frames with limit 0: the only one it accepts (kill)
// is empty, so a client cannot make it allocate.
func readFrameMax(r io.Reader, limit uint32) (byte, []byte, error) {
	var hdr [frameHeaderLen]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > limit {
		return 0, nil, fmt.Errorf("pty holder: frame payload too large (%d bytes)", n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return hdr[0], payload, nil
}

// holderSocketPath returns the socket path for a session's holder. The name
// is a short hash of the session id so the path stays within sun_path limits.
func holderSocketPath(dir, id string) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(dir, hex.EncodeToString(sum[:8])+".sock")
}

// isHolderFileName reports whether name is what holderSocketPath (ext
// ".sock") or holderLogPath (ext ".log") produce: 16 lowercase hex digits
// and ext. agentd dials, kills or removes only files named like this, so a
// holder dir that also holds other files (a misconfigured pty.holder_dir)
// does not lose them.
func isHolderFileName(name, ext string) bool {
	stem, ok := strings.CutSuffix(name, ext)
	if !ok || len(stem) != 16 {
		return false
	}
	for _, c := range stem {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// holderLogPath returns the log file of the holder listening on socket. The
// holder's stderr goes there, so its own errors and Go runtime crash reports
// are not lost.
func holderLogPath(socket string) string {
	return strings.TrimSuffix(socket, ".sock") + ".log"
}

// HolderDirFits reports whether holder sockets in dir fit within the unix
// socket path limit on every supported platform.
func HolderDirFits(dir string) bool {
	return len(holderSocketPath(dir, "x")) < maxSunPath
}

// peerIsSameUser reports whether the process on the other end of c runs as
// this process's effective uid. The socket and its directory are owner-only,
// so this is defense in depth.
func peerIsSameUser(c *net.UnixConn) bool {
	_, uid, err := peerCred(c)
	return err == nil && uid == os.Geteuid()
}
