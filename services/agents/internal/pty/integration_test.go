package pty_test

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	internalpty "github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

// TestServeTerminal_BufferReplay verifies that a second WebSocket client
// connecting to an existing session receives the replayed ring buffer.
func TestServeTerminal_BufferReplay(t *testing.T) {
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})

	// Create a session with a shell that immediately prints a known string.
	err := m.Create("replay-test", t.TempDir(),
		[]string{"sh", "-c", "echo 'REPLAY_MARKER'; sleep 30"},
		nil, 80, 24)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy("replay-test") })

	// Poll until REPLAY_MARKER appears in the ring buffer.
	deadline := time.Now().Add(5 * time.Second)
	for {
		buf, err := m.ReadBuffer("replay-test")
		if err != nil {
			t.Fatalf("ReadBuffer failed: %v", err)
		}
		if strings.Contains(string(buf), "REPLAY_MARKER") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for REPLAY_MARKER in ring buffer; got: %q", string(buf))
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Start an HTTP server that serves the terminal WebSocket.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/terminal", func(w http.ResponseWriter, r *http.Request) {
		conn, acceptErr := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if acceptErr != nil {
			return
		}
		defer conn.CloseNow()
		_ = m.ServeTerminal(r.Context(), "replay-test", conn, false)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	wsURL := "ws://" + ln.Addr().String() + "/ws/terminal"

	// Helper: connect a WS client and collect all received bytes.
	collectOutput := func(t *testing.T, label string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		conn, _, dialErr := websocket.Dial(ctx, wsURL, nil)
		if dialErr != nil {
			t.Fatalf("%s: dial failed: %v", label, dialErr)
		}
		defer conn.CloseNow()

		var received strings.Builder
		// Read frames until timeout.
		for {
			_, data, readErr := conn.Read(ctx)
			if readErr != nil {
				break
			}
			if len(data) > 1 && data[0] == '0' {
				received.Write(data[1:])
			}
			if strings.Contains(received.String(), "REPLAY_MARKER") {
				break
			}
		}
		return received.String()
	}

	// First client: connects and receives REPLAY_MARKER via live output or replay.
	out1 := collectOutput(t, "client1")
	if !strings.Contains(out1, "REPLAY_MARKER") {
		t.Errorf("client1: expected REPLAY_MARKER in output, got: %q", out1)
	}

	// Second client: connects after first has disconnected; must receive replay.
	out2 := collectOutput(t, "client2")
	if !strings.Contains(out2, "REPLAY_MARKER") {
		t.Errorf("client2 (sequential reconnect): expected REPLAY_MARKER in replay, got: %q", out2)
	}
}

// TestServeTerminal_SkipReplay_TUISession verifies that when skipReplay=true,
// the ring buffer snapshot is NOT sent to the client on connect. This covers
// the TUI session reconnect fix: replaying state-dependent escape sequences
// (cursor movement, color codes) from a TUI buffer produces garbled output,
// so agent/TUI sessions skip replay and send SIGWINCH instead.
func TestServeTerminal_SkipReplay_TUISession(t *testing.T) {
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})

	err := m.Create("tui-skip-replay-test", t.TempDir(),
		[]string{"sh", "-c", "echo 'REPLAY_MARKER'; sleep 30"},
		nil, 80, 24)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy("tui-skip-replay-test") })

	// Poll until REPLAY_MARKER appears in the ring buffer.
	deadline := time.Now().Add(5 * time.Second)
	for {
		buf, readErr := m.ReadBuffer("tui-skip-replay-test")
		if readErr != nil {
			t.Fatalf("ReadBuffer failed: %v", readErr)
		}
		if strings.Contains(string(buf), "REPLAY_MARKER") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for REPLAY_MARKER in ring buffer")
		}
		time.Sleep(10 * time.Millisecond)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/terminal", func(w http.ResponseWriter, r *http.Request) {
		conn, acceptErr := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if acceptErr != nil {
			return
		}
		defer conn.CloseNow()
		_ = m.ServeTerminal(r.Context(), "tui-skip-replay-test", conn, true)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	conn, _, dialErr := websocket.Dial(ctx, "ws://"+ln.Addr().String()+"/ws/terminal", nil)
	if dialErr != nil {
		t.Fatalf("dial failed: %v", dialErr)
	}
	defer conn.CloseNow()

	// Collect whatever the server sends during the connect window.
	var received strings.Builder
	for {
		_, data, readErr := conn.Read(ctx)
		if readErr != nil {
			break // timeout or close
		}
		if len(data) > 1 && data[0] == '0' {
			received.Write(data[1:])
		}
	}

	if strings.Contains(received.String(), "REPLAY_MARKER") {
		t.Errorf("skipReplay=true: ring buffer was replayed but should have been skipped; got: %q", received.String())
	}
}

// TestServeTerminal_SkipReplay_SIGWINCH verifies that when skipReplay=true,
// SIGWINCH is delivered to the PTY process on connect. The process is a shell
// with a WINCH trap that prints a sentinel; the sentinel must appear after
// ServeTerminal connects.
func TestServeTerminal_SkipReplay_SIGWINCH(t *testing.T) {
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})

	err := m.Create("sigwinch-test", t.TempDir(),
		[]string{"sh", "-c", "trap 'printf SIGWINCH_RECEIVED' WINCH; while true; do sleep 0.1; done"},
		nil, 80, 24)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy("sigwinch-test") })

	// Wait briefly for the shell to reach its event loop before connecting.
	time.Sleep(100 * time.Millisecond)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/terminal", func(w http.ResponseWriter, r *http.Request) {
		conn, acceptErr := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if acceptErr != nil {
			return
		}
		defer conn.CloseNow()
		_ = m.ServeTerminal(r.Context(), "sigwinch-test", conn, true)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, dialErr := websocket.Dial(ctx, "ws://"+ln.Addr().String()+"/ws/terminal", nil)
	if dialErr != nil {
		t.Fatalf("dial failed: %v", dialErr)
	}
	defer conn.CloseNow()

	var received strings.Builder
	for {
		_, data, readErr := conn.Read(ctx)
		if readErr != nil {
			break
		}
		if len(data) > 1 && data[0] == '0' {
			received.Write(data[1:])
		}
		if strings.Contains(received.String(), "SIGWINCH_RECEIVED") {
			break
		}
	}

	if !strings.Contains(received.String(), "SIGWINCH_RECEIVED") {
		t.Errorf("skipReplay=true: SIGWINCH not delivered to PTY process; got: %q", received.String())
	}
}

// TestServeTerminal_ResizeClamped verifies that sending an oversized resize frame
// does not crash or panic the session — the session must remain usable afterwards.
func TestServeTerminal_ResizeClamped(t *testing.T) {
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})

	err := m.Create("resize-clamp-test", t.TempDir(),
		[]string{"sh", "-c", "sleep 30"},
		nil, 80, 24)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy("resize-clamp-test") })

	// Start an HTTP server that serves the terminal WebSocket.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/terminal", func(w http.ResponseWriter, r *http.Request) {
		conn, acceptErr := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if acceptErr != nil {
			return
		}
		defer conn.CloseNow()
		_ = m.ServeTerminal(r.Context(), "resize-clamp-test", conn, false)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	wsURL := "ws://" + ln.Addr().String() + "/ws/terminal"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, dialErr := websocket.Dial(ctx, wsURL, nil)
	if dialErr != nil {
		t.Fatalf("dial failed: %v", dialErr)
	}
	defer conn.CloseNow()

	// Send an oversized resize frame: byte '1' + JSON with 9999x9999 dimensions.
	resizeFrame := []byte(`1{"columns":9999,"rows":9999}`)
	if writeErr := conn.Write(ctx, websocket.MessageBinary, resizeFrame); writeErr != nil {
		t.Fatalf("failed to send resize frame: %v", writeErr)
	}

	// Send a small input frame after the resize to verify the session is still alive.
	inputFrame := []byte("0\n")
	if writeErr := conn.Write(ctx, websocket.MessageBinary, inputFrame); writeErr != nil {
		t.Fatalf("session appears broken after oversized resize: %v", writeErr)
	}

	// The test asserts no panic/crash occurred by reaching this point.
}

// TestServeTerminal_BinaryFrameType verifies that PTY output is sent as
// WebSocket binary frames (not text frames). Sending text frames containing
// non-UTF-8 bytes causes browser WebSocket clients to disconnect.
//
// This test reproduces issue #320: the session runs a command that emits
// non-UTF-8 bytes (0x80, 0x81, 0x82) and the test asserts the data frame
// arrives as websocket.MessageBinary. It FAILS against the current code
// (which uses MessageText) and will pass once the fix lands.
func TestServeTerminal_BinaryFrameType(t *testing.T) {
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})

	// Emit non-UTF-8 bytes followed by a newline so the PTY flushes promptly.
	// Octal escapes are POSIX; \x is not, and dash (Debian/Ubuntu sh) prints
	// it literally.
	err := m.Create("binary-frame-test", t.TempDir(),
		[]string{"sh", "-c", "printf '\\200\\201\\202\\n'; sleep 30"},
		nil, 80, 24)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy("binary-frame-test") })

	// Poll until the ring buffer contains the non-UTF-8 bytes.
	deadline := time.Now().Add(5 * time.Second)
	for {
		buf, readErr := m.ReadBuffer("binary-frame-test")
		if readErr != nil {
			t.Fatalf("ReadBuffer failed: %v", readErr)
		}
		if bytes.Contains(buf, []byte{0x80}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for non-UTF-8 bytes in ring buffer; got: %q", string(buf))
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Stand up a real HTTP server serving the terminal WebSocket.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/terminal", func(w http.ResponseWriter, r *http.Request) {
		conn, acceptErr := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if acceptErr != nil {
			return
		}
		defer conn.CloseNow()
		_ = m.ServeTerminal(r.Context(), "binary-frame-test", conn, false)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	wsURL := "ws://" + ln.Addr().String() + "/ws/terminal"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, _, dialErr := websocket.Dial(ctx, wsURL, nil)
	if dialErr != nil {
		t.Fatalf("dial failed: %v", dialErr)
	}
	defer c.CloseNow()

	// Read frames until we find the first data frame (prefix byte '0').
	for {
		msgType, data, readErr := c.Read(ctx)
		if readErr != nil {
			t.Fatalf("read failed before finding a data frame: %v", readErr)
		}
		if len(data) == 0 {
			continue
		}
		if data[0] != '0' {
			// Not a data frame (could be a control/resize frame); keep reading.
			continue
		}
		// Found the first data frame — assert it is binary.
		if msgType != websocket.MessageBinary {
			t.Errorf("expected WebSocket MessageBinary (%d) for data frame, got MessageText (%d); "+
				"non-UTF-8 PTY output will cause browser disconnects (issue #320)",
				websocket.MessageBinary, msgType)
		}
		return
	}
}

// TestServeTerminal_ConcurrentReconnect_WriterSurvives reproduces the race
// described in issue #523: when client A disconnects, its deferred cleanup
// sets sess.writers = nil, wiping client B's writer even though B is still
// connected. The test verifies that B continues to receive PTY output after
// A disconnects.
//
// This test FAILS against the current code because the deferred cleanup in
// ServeTerminal unconditionally sets sess.writers = nil regardless of whether
// a newer writer has been registered.
func TestServeTerminal_ConcurrentReconnect_WriterSurvives(t *testing.T) {
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})

	err := m.Create("reconnect-race-test", t.TempDir(),
		[]string{"sh", "-c", "sleep 30"},
		nil, 80, 24)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy("reconnect-race-test") })

	// Start the HTTP server that serves the terminal WebSocket.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/terminal", func(w http.ResponseWriter, r *http.Request) {
		conn, acceptErr := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if acceptErr != nil {
			return
		}
		defer conn.CloseNow()
		_ = m.ServeTerminal(r.Context(), "reconnect-race-test", conn, false)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { srv.Close() })

	wsURL := "ws://" + ln.Addr().String() + "/ws/terminal"

	// --- Connect client A ---
	ctxA, cancelA := context.WithCancel(context.Background())
	connA, _, dialErrA := websocket.Dial(ctxA, wsURL, nil)
	if dialErrA != nil {
		cancelA()
		t.Fatalf("client A: dial failed: %v", dialErrA)
	}
	// Drain client A in the background so it doesn't block the server write path.
	go func() {
		for {
			_, _, readErr := connA.Read(ctxA)
			if readErr != nil {
				return
			}
		}
	}()

	// Give ServeTerminal time to register client A's writer.
	time.Sleep(50 * time.Millisecond)

	// --- Connect client B ---
	ctxB, cancelB := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelB()

	connB, _, dialErrB := websocket.Dial(ctxB, wsURL, nil)
	if dialErrB != nil {
		cancelA()
		t.Fatalf("client B: dial failed: %v", dialErrB)
	}
	defer connB.CloseNow()

	// Give ServeTerminal time to register client B's writer (which, in the
	// buggy code, also overwrites A's writer slot with a fresh []io.Writer{wfB}).
	time.Sleep(50 * time.Millisecond)

	// Channel on which client B signals receipt of the marker.
	receivedCh := make(chan string, 1)
	go func() {
		var received strings.Builder
		for {
			_, data, readErr := connB.Read(ctxB)
			if readErr != nil {
				return
			}
			if len(data) > 1 && data[0] == '0' {
				received.Write(data[1:])
			}
			if strings.Contains(received.String(), "WRITER_SURVIVES") {
				select {
				case receivedCh <- received.String():
				default:
				}
				return
			}
		}
	}()

	// --- Disconnect client A ---
	// Cancel A's context so ServeTerminal(A) returns, firing its deferred
	// cleanup. The buggy cleanup sets sess.writers = nil, killing B's writer.
	cancelA()
	connA.CloseNow()

	// Give the deferred cleanup time to fire.
	time.Sleep(100 * time.Millisecond)

	// --- Write to PTY after A has disconnected ---
	// Send a shell command that will echo the marker via the PTY. The shell
	// running under "sleep 30" is a plain `sh`, so we can't send a command
	// to it directly. Instead we use WriteInput to write to the PTY master,
	// which sends the bytes to the foreground process. The easiest approach
	// is to use a shell that echos: replace the session's underlying PTY with
	// one that runs `cat` by sending input that produces visible output.
	//
	// Since "sh -c 'sleep 30'" only runs sleep and won't echo, we write
	// directly to the PTY master through WriteInput. The terminal driver will
	// echo the typed characters back when the terminal is in canonical/echo
	// mode (the default for a PTY). So typing visible ASCII will be echoed
	// back as PTY output that client B can observe.
	input := []byte("WRITER_SURVIVES\n")
	if writeErr := m.WriteInput("reconnect-race-test", input); writeErr != nil {
		t.Fatalf("WriteInput failed: %v", writeErr)
	}

	// Assert client B receives the echoed marker within a generous timeout.
	select {
	case out := <-receivedCh:
		// Pass — B's writer survived A's disconnect.
		_ = out
	case <-time.After(5 * time.Second):
		t.Errorf("client B did not receive PTY output after client A disconnected; " +
			"A's deferred cleanup likely set sess.writers = nil, wiping B's writer (issue #523)")
	}

}

// TestServeTerminal_LargeSnapshotReplay verifies that a WebSocket client can
// receive a snapshot replay larger than the default coder/websocket read limit
// of 32 KB. This exercises the scenario described in issue #531 where vim
// sessions fill the ring buffer past 32 KB and the relay's localConn read
// would fail silently.
func TestServeTerminal_LargeSnapshotReplay(t *testing.T) {
	// Use a 64 KB buffer so the snapshot exceeds the default 32 KB WS read limit.
	const bufSize = 64 * 1024
	m := internalpty.NewPTYManager(internalpty.PTYConfig{BufferSize: bufSize})

	// Create a session that writes >32 KB of data to the PTY.
	// We use printf in a loop to emit enough data to fill the ring buffer
	// well past the default WebSocket read limit.
	err := m.Create("large-snapshot-test", t.TempDir(),
		[]string{"sh", "-c", "dd if=/dev/zero bs=1024 count=40 2>/dev/null | tr '\\0' 'A'; sleep 30"},
		nil, 80, 24)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy("large-snapshot-test") })

	// Poll until the ring buffer contains >32 KB of data.
	deadline := time.Now().Add(5 * time.Second)
	for {
		buf, readErr := m.ReadBuffer("large-snapshot-test")
		if readErr != nil {
			t.Fatalf("ReadBuffer failed: %v", readErr)
		}
		if len(buf) > 32*1024 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for >32KB in ring buffer; got %d bytes", len(buf))
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Start an HTTP server that serves the terminal WebSocket.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/terminal", func(w http.ResponseWriter, r *http.Request) {
		conn, acceptErr := websocket.Accept(w, r, &websocket.AcceptOptions{
			// InsecureSkipVerify skips the Origin header check. Safe here because
			// the listener is bound to 127.0.0.1:0 and dialed within the same
			// process — not reachable from external hosts, no real TLS bypass.
			InsecureSkipVerify: true,
		})
		if acceptErr != nil {
			return
		}
		defer conn.CloseNow()
		_ = m.ServeTerminal(r.Context(), "large-snapshot-test", conn, false)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { srv.Close() })

	wsURL := "ws://" + ln.Addr().String() + "/ws/terminal"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, dialErr := websocket.Dial(ctx, wsURL, nil)
	if dialErr != nil {
		t.Fatalf("dial failed: %v", dialErr)
	}
	defer conn.CloseNow()

	// The client must set a read limit large enough for the snapshot frame.
	conn.SetReadLimit(int64(bufSize + 1))

	// Read frames and accumulate total data received. Track the largest
	// single frame to verify the snapshot arrived as one oversized message
	// (not many small ones that happen to sum past 32 KB).
	var totalReceived, maxFrameSize int
	for {
		_, data, readErr := conn.Read(ctx)
		if readErr != nil {
			t.Fatalf("read failed: %v (totalReceived=%d)", readErr, totalReceived)
		}
		if len(data) > 1 && data[0] == '0' {
			framePayload := len(data) - 1 // subtract the '0' prefix
			totalReceived += framePayload
			if framePayload > maxFrameSize {
				maxFrameSize = framePayload
			}
		}
		if maxFrameSize > 32*1024 {
			break
		}
	}

	if maxFrameSize <= 32*1024 {
		t.Errorf("largest frame was %d bytes; expected >32KB to confirm snapshot replay as a single large message", maxFrameSize)
	}
	t.Logf("received %d bytes of terminal data; largest frame %d bytes", totalReceived, maxFrameSize)
}

// vimTestConn wraps a WebSocket connection with a background read goroutine
// that drains frames onto a channel. This avoids the problem where cancelling
// a read context on a coder/websocket connection closes the entire connection.
type vimTestConn struct {
	conn   *websocket.Conn
	frames chan string // terminal data payloads (prefix byte stripped)
}

// newVimTestConn dials wsURL and starts a background goroutine that reads
// frames until ctx is cancelled or the connection closes. All data frames
// (prefix byte '0') are sent to the returned channel.
func newVimTestConn(t *testing.T, ctx context.Context, wsURL string) *vimTestConn {
	t.Helper()
	conn, _, dialErr := websocket.Dial(ctx, wsURL, nil)
	if dialErr != nil {
		t.Fatalf("dial failed: %v", dialErr)
	}
	conn.SetReadLimit(1 << 20)

	tc := &vimTestConn{
		conn:   conn,
		frames: make(chan string, 1024),
	}

	go func() {
		defer close(tc.frames)
		for {
			_, data, readErr := conn.Read(ctx)
			if readErr != nil {
				return
			}
			if len(data) > 1 && data[0] == '0' {
				tc.frames <- string(data[1:])
			}
		}
	}()

	return tc
}

// sendInput sends a ttyd input frame (prefix '0' + payload) to the PTY.
func (tc *vimTestConn) sendInput(ctx context.Context, t *testing.T, label string, payload []byte) {
	t.Helper()
	msg := make([]byte, len(payload)+1)
	msg[0] = '0'
	copy(msg[1:], payload)
	if writeErr := tc.conn.Write(ctx, websocket.MessageBinary, msg); writeErr != nil {
		t.Fatalf("%s: failed to send input: %v", label, writeErr)
	}
}

// collectFor drains the frames channel for dur, returning everything received.
func (tc *vimTestConn) collectFor(dur time.Duration) string {
	timer := time.NewTimer(dur)
	defer timer.Stop()
	var sb strings.Builder
	for {
		select {
		case chunk, ok := <-tc.frames:
			if !ok {
				return sb.String()
			}
			sb.WriteString(chunk)
		case <-timer.C:
			return sb.String()
		}
	}
}

// startVimTestServer creates a PTY session and HTTP/WebSocket server following
// the pattern used by other integration tests. Returns the WebSocket URL.
func startVimTestServer(t *testing.T, sessionID string, m *internalpty.PTYManager) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/terminal", func(w http.ResponseWriter, r *http.Request) {
		conn, acceptErr := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if acceptErr != nil {
			return
		}
		defer conn.CloseNow()
		_ = m.ServeTerminal(r.Context(), sessionID, conn, false)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { srv.Close() })

	return "ws://" + ln.Addr().String() + "/ws/terminal"
}

// TestServeTerminal_VimNocompatible_OutputDelivery reproduces issue #527:
// when vim enters nocompatible mode it sends terminal capability queries
// (DA2/t_RV, cursor position/t_u7) that break the WebSocket output delivery
// path. Input reaches vim and vim processes it, but output stops being
// delivered to the client after the initial startup sequence.
//
// This test is expected to FAIL against the current code because step 8
// (receiving output after typing "hello" in insert mode) never delivers
// output through the WebSocket, demonstrating the bug.
func TestServeTerminal_VimNocompatible_OutputDelivery(t *testing.T) {
	vimPath, lookErr := exec.LookPath("vim")
	if lookErr != nil {
		t.Skip("vim not found in PATH; skipping vim nocompatible output delivery test")
	}
	t.Logf("using vim at %s", vimPath)

	m := internalpty.NewPTYManager(internalpty.PTYConfig{})

	sessionID := "vim-nocompat-test"
	if createErr := m.Create(sessionID, t.TempDir(), []string{"sh"}, nil, 80, 24); createErr != nil {
		t.Fatalf("Create failed: %v", createErr)
	}
	t.Cleanup(func() { m.Destroy(sessionID) })

	wsURL := startVimTestServer(t, sessionID, m)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	tc := newVimTestConn(t, ctx, wsURL)
	defer tc.conn.CloseNow()

	// Step 4: Wait for shell prompt output.
	promptOutput := tc.collectFor(3 * time.Second)
	if len(promptOutput) == 0 {
		t.Fatal("step 4: timed out waiting for shell prompt; no output received")
	}
	t.Logf("step 4: shell prompt received (%d bytes)", len(promptOutput))

	// Step 5: Launch vim with nocompatible mode.
	tc.sendInput(ctx, t, "step 5", []byte("vim -u NONE --cmd \"set nocompatible\"\r"))

	// Step 6: Read output for a few seconds — should see vim's screen
	// (alternate buffer switch, tildes, etc.).
	vimStartOutput := tc.collectFor(4 * time.Second)
	if len(vimStartOutput) == 0 {
		t.Fatal("step 6: no output received after vim start — vim may not have launched")
	}
	t.Logf("step 6: vim startup output received (%d bytes)", len(vimStartOutput))

	// Step 7: Enter insert mode, type "hello", then ESC back to normal mode.
	tc.sendInput(ctx, t, "step 7", []byte("ihello\x1b"))

	// Step 8: Read output — should see vim's response (cursor movement,
	// "hello" text, mode change). THIS IS THE ASSERTION EXPECTED TO FAIL.
	insertOutput := tc.collectFor(4 * time.Second)
	if len(insertOutput) == 0 {
		t.Errorf("step 8 FAIL (bug #527): no output received after typing in vim nocompatible mode; " +
			"input reached vim but WebSocket writer stopped delivering output after terminal capability queries")
	} else {
		t.Logf("step 8: insert output received (%d bytes)", len(insertOutput))
	}

	// Step 9: Quit vim.
	tc.sendInput(ctx, t, "step 9", []byte(":q!\r"))

	// Step 10: Read output — should see vim exit and shell return.
	quitOutput := tc.collectFor(4 * time.Second)
	if len(quitOutput) == 0 {
		t.Logf("step 10: no output received after :q! (vim may already have exited silently)")
	} else {
		t.Logf("step 10: quit output received (%d bytes)", len(quitOutput))
	}
}

// TestServeTerminal_VimCompatible_OutputDelivery is the control companion to
// TestServeTerminal_VimNocompatible_OutputDelivery. It runs vim without
// nocompatible mode (vim -u NONE) and asserts that output is correctly
// delivered at every interaction step. This test is expected to PASS.
func TestServeTerminal_VimCompatible_OutputDelivery(t *testing.T) {
	vimPath, lookErr := exec.LookPath("vim")
	if lookErr != nil {
		t.Skip("vim not found in PATH; skipping vim compatible output delivery test")
	}
	t.Logf("using vim at %s", vimPath)

	m := internalpty.NewPTYManager(internalpty.PTYConfig{})

	sessionID := "vim-compat-test"
	if createErr := m.Create(sessionID, t.TempDir(), []string{"sh"}, nil, 80, 24); createErr != nil {
		t.Fatalf("Create failed: %v", createErr)
	}
	t.Cleanup(func() { m.Destroy(sessionID) })

	wsURL := startVimTestServer(t, sessionID, m)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	tc := newVimTestConn(t, ctx, wsURL)
	defer tc.conn.CloseNow()

	// Step 4: Wait for shell prompt output.
	promptOutput := tc.collectFor(3 * time.Second)
	if len(promptOutput) == 0 {
		t.Fatal("step 4: timed out waiting for shell prompt; no output received")
	}
	t.Logf("step 4: shell prompt received (%d bytes)", len(promptOutput))

	// Step 5: Launch vim in compatible mode (no nocompatible).
	tc.sendInput(ctx, t, "step 5", []byte("vim -u NONE\r"))

	// Step 6: Read output — should see vim's screen (alternate buffer, tildes).
	vimStartOutput := tc.collectFor(4 * time.Second)
	if len(vimStartOutput) == 0 {
		t.Fatal("step 6: no output received after vim start")
	}
	t.Logf("step 6: vim startup output received (%d bytes)", len(vimStartOutput))

	// Step 7: Enter insert mode, type "hello", then ESC.
	tc.sendInput(ctx, t, "step 7", []byte("ihello\x1b"))

	// Step 8: Read output — control path should deliver output normally.
	insertOutput := tc.collectFor(4 * time.Second)
	if len(insertOutput) == 0 {
		t.Errorf("step 8: no output received after typing in vim compatible mode; " +
			"expected cursor movement / text echo from vim")
	} else {
		t.Logf("step 8: insert output received (%d bytes)", len(insertOutput))
	}

	// Step 9: Quit vim.
	tc.sendInput(ctx, t, "step 9", []byte(":q!\r"))

	// Step 10: Read output — should see shell return.
	quitOutput := tc.collectFor(4 * time.Second)
	if len(quitOutput) == 0 {
		t.Logf("step 10: no output after :q! (vim may have exited cleanly with no shell echo)")
	} else {
		t.Logf("step 10: quit output received (%d bytes)", len(quitOutput))
	}
}

// TestServeTerminal_WriterNeverNilDuringHandoff verifies that sess.writers is
// never nil during the window between ServeTerminal#1 being cancelled and
// ServeTerminal#2 registering its writer.
//
// This directly reproduces the regression introduced by PR #670's oldCancel()
// call in RegisterRelaySession: when the old relay's context was cancelled
// immediately upon registration of a new relay (React strict-mode double-connect),
// ServeTerminal#1 could exit and nil sess.writers before ServeTerminal#2 had
// registered, creating a window where PTY output was silently dropped to the ring
// buffer and never delivered to the browser.
//
// The fix (PR #675) removes the oldCancel() call so relay#1 stays alive until
// relay#2's ServeTerminal has registered its own writer (writers fan out, #806). This test
// verifies the pty-layer invariant: writers is non-nil whenever a relay is active.
//
// The test fails with pre-fix code (unconditional cancel before B registers) and
// passes with the fix (no cancel; or cancel only after B has registered).
func TestServeTerminal_WriterNeverNilDuringHandoff(t *testing.T) {
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})

	const sessID = "writer-handoff-test"
	if err := m.Create(sessID, t.TempDir(), []string{"sh", "-c", "sleep 60"}, nil, 80, 24); err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { m.Destroy(sessID) })

	wsURL := startVimTestServer(t, sessID, m)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Step 1: Connect client A and wait for ServeTerminal#1 to register its writer.
	ctxA, cancelA := context.WithCancel(ctx)
	connA, _, dialErrA := websocket.Dial(ctxA, wsURL, nil)
	if dialErrA != nil {
		cancelA()
		t.Fatalf("client A dial: %v", dialErrA)
	}
	go func() {
		for {
			if _, _, err := connA.Read(ctxA); err != nil {
				return
			}
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !m.HasActiveWriter(sessID) {
		if time.Now().After(deadline) {
			cancelA()
			t.Fatal("timed out waiting for ServeTerminal#1 to register writer")
		}
		time.Sleep(1 * time.Millisecond)
	}
	t.Log("step 1: ServeTerminal#1 registered; HasActiveWriter=true")

	// Step 2: Poll HasActiveWriter in a tight loop while the handoff happens.
	// Any nil observed here represents the bug.
	writerNilObserved := false
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		end := time.Now().Add(300 * time.Millisecond)
		for time.Now().Before(end) {
			if !m.HasActiveWriter(sessID) {
				writerNilObserved = true
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()

	// Step 3: Connect client B and wait for ServeTerminal#2 to register its
	// writer. 50ms is generous — the HTTP upgrade + ServeTerminal lock acquisition
	// takes <5ms on localhost. After this sleep both wf1 (A) and wf2 (B) are
	// registered.
	connB, _, dialErrB := websocket.Dial(ctx, wsURL, nil)
	if dialErrB != nil {
		cancelA()
		t.Fatalf("client B dial: %v", dialErrB)
	}
	defer connB.CloseNow()
	time.Sleep(50 * time.Millisecond) // let ServeTerminal#2 register its writer

	// Step 4: Cancel A AFTER B has registered its writer.
	//
	// Pre-fix pty code (before PR #670): ServeTerminal#1's deferred cleanup
	//   unconditionally set sess.writers = nil, even though B was already
	//   registered — creating a nil-writers window until B's next write.
	//
	// Current pty code (#806): ServeTerminal#1's deferred cleanup removes only
	//   its own writer, so sess.writers stays [wf2]. No nil-writers window.
	cancelA()
	connA.CloseNow()

	<-pollDone

	if writerNilObserved {
		t.Errorf("FAIL (nil-writers regression #527): sess.writers was nil during ServeTerminal handoff — " +
			"PTY output was silently dropped to the ring buffer during this window; " +
			"this is the regression from PR #670's oldCancel() call")
	} else {
		t.Log("PASS: sess.writers was never nil during the handoff window")
	}

	// Verify client B receives output after the handoff.
	if writeErr := m.WriteInput(sessID, []byte("echo HANDOFF_OK\n")); writeErr != nil {
		t.Fatalf("WriteInput: %v", writeErr)
	}
	ctxB, cancelB := context.WithTimeout(ctx, 5*time.Second)
	defer cancelB()
	var received strings.Builder
	for {
		_, data, readErr := connB.Read(ctxB)
		if readErr != nil {
			break
		}
		if len(data) > 1 && data[0] == '0' {
			received.WriteString(string(data[1:]))
		}
		if strings.Contains(received.String(), "HANDOFF_OK") {
			break
		}
	}
	if !strings.Contains(received.String(), "HANDOFF_OK") {
		t.Errorf("client B did not receive PTY output after handoff")
	} else {
		t.Log("PASS: client B received output after handoff")
	}
}

// TestServeTerminal_SkipReplay_RepaintAfterClientResize verifies that for TUI
// sessions the repaint bump/restore happens after the client's initial resize
// is applied: the process must see cols+1 then the restored cols, both at the
// client's dimensions (30x100), not the initial 24x80.
func TestServeTerminal_SkipReplay_RepaintAfterClientResize(t *testing.T) {
	// A wide gap keeps the shell's trap from coalescing the two SIGWINCHs under
	// load: if the trap runs late it reads the size only after the restore.
	t.Cleanup(internalpty.SetRepaintGapForTest(time.Second))
	// The repaint must be triggered by the client's resize, not the fallback
	// timer: under load the resize frame can arrive after the default 500ms,
	// which would bump at 24x80 instead of 30x100.
	t.Cleanup(internalpty.SetRepaintResizeWaitForTest(4 * time.Second))
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})

	err := m.Create("repaint-order-test", t.TempDir(),
		[]string{"sh", "-c", trapWinchScript},
		nil, 80, 24)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy("repaint-order-test") })
	waitForTrapReady(t, m, "repaint-order-test")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/terminal", func(w http.ResponseWriter, r *http.Request) {
		conn, acceptErr := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if acceptErr != nil {
			return
		}
		defer conn.CloseNow()
		_ = m.ServeTerminal(r.Context(), "repaint-order-test", conn, true)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, dialErr := websocket.Dial(ctx, "ws://"+ln.Addr().String()+"/ws/terminal", nil)
	if dialErr != nil {
		t.Fatalf("dial failed: %v", dialErr)
	}
	defer conn.CloseNow()

	if err := conn.Write(ctx, websocket.MessageBinary, []byte(`1{"columns":100,"rows":30}`)); err != nil {
		t.Fatalf("resize write failed: %v", err)
	}

	// stty size prints "rows cols". Expect client size, bump, restore — in order.
	want := "[30 101][30 100]"
	var received strings.Builder
	for {
		_, data, readErr := conn.Read(ctx)
		if readErr != nil {
			break
		}
		if len(data) > 1 && data[0] == '0' {
			received.Write(data[1:])
		}
		if strings.Contains(received.String(), want) {
			return
		}
	}
	t.Errorf("repaint not sequenced after client resize; want %q in output, got: %q", want, received.String())
}

// trapWinchScript prints "[rows cols]" on every SIGWINCH. TRAP_READY is printed
// only after the trap is installed; before that SIGWINCH is ignored by default
// and a resize would be silently lost.
const trapWinchScript = `trap 'printf "[%s]" "$(stty size)"' WINCH; echo TRAP_READY; while true; do sleep 0.01; done`

// waitForTrapReady blocks until the session's shell has installed its WINCH
// trap. A fixed sleep is not enough: under load (full `go test ./...`) sh can
// take longer to start than the sleep, and the SIGWINCHs sent before the trap
// exists are dropped.
func waitForTrapReady(t *testing.T, m *internalpty.PTYManager, id string) {
	t.Helper()
	waitForBufferMarker(t, m, id, "TRAP_READY")
}

// waitForBufferMarker polls the session's ring buffer until it contains marker,
// failing the test after 10s. Use it instead of a fixed sleep to wait for a
// shell script to reach a known point (e.g. after installing a trap).
func waitForBufferMarker(t *testing.T, m *internalpty.PTYManager, id, marker string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if b, _ := m.ReadBuffer(id); strings.Contains(string(b), marker) {
			return
		}
		if time.Now().After(deadline) {
			b, _ := m.ReadBuffer(id)
			t.Fatalf("timed out waiting for %s; buffer: %q", marker, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startRepaintTestServer serves ServeTerminal for session id and returns a dialed client conn.
func startRepaintTestServer(t *testing.T, m *internalpty.PTYManager, id string, skipReplay bool) (*websocket.Conn, context.Context) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/terminal", func(w http.ResponseWriter, r *http.Request) {
		conn, acceptErr := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if acceptErr != nil {
			return
		}
		defer conn.CloseNow()
		_ = m.ServeTerminal(r.Context(), id, conn, skipReplay)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	conn, _, dialErr := websocket.Dial(ctx, "ws://"+ln.Addr().String()+"/ws/terminal", nil)
	if dialErr != nil {
		t.Fatalf("dial failed: %v", dialErr)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn, ctx
}

// TestServeTerminal_SkipReplay_RepaintOnResizeTimeout verifies that when the
// client never sends a resize, the repaint still fires after the timeout at
// the PTY's original size (81 then 80 cols at 24 rows). This is the 80-column
// case from ticket 848: the bump must change the width, which makes agy
// redraw its whole screen rather than just its status line.
func TestServeTerminal_SkipReplay_RepaintOnResizeTimeout(t *testing.T) {
	// Wide gap for the same reason as RepaintAfterClientResize.
	t.Cleanup(internalpty.SetRepaintGapForTest(time.Second))
	t.Cleanup(internalpty.SetRepaintResizeWaitForTest(50 * time.Millisecond))
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})

	err := m.Create("repaint-timeout-test", t.TempDir(),
		[]string{"sh", "-c", trapWinchScript},
		nil, 80, 24)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy("repaint-timeout-test") })
	waitForTrapReady(t, m, "repaint-timeout-test")

	conn, ctx := startRepaintTestServer(t, m, "repaint-timeout-test", true)

	want := "[24 81][24 80]"
	var received strings.Builder
	for {
		_, data, readErr := conn.Read(ctx)
		if readErr != nil {
			break
		}
		if len(data) > 1 && data[0] == '0' {
			received.Write(data[1:])
		}
		if strings.Contains(received.String(), want) {
			return
		}
	}
	t.Errorf("timeout repaint missing; want %q in output, got: %q", want, received.String())
}

// TestServeTerminal_ShellSession_NoRepaint verifies that with skipReplay=false
// the snapshot is replayed and no repaint (WINCH) is triggered on connect.
func TestServeTerminal_ShellSession_NoRepaint(t *testing.T) {
	t.Cleanup(internalpty.SetRepaintGapForTest(50 * time.Millisecond))
	t.Cleanup(internalpty.SetRepaintResizeWaitForTest(50 * time.Millisecond))
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})

	err := m.Create("repaint-shell-test", t.TempDir(),
		[]string{"sh", "-c", "trap 'printf \"[WINCH %s]\" \"$(stty size)\"' WINCH; echo SNAPSHOT_MARK; while true; do sleep 0.01; done"},
		nil, 80, 24)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy("repaint-shell-test") })
	// SNAPSHOT_MARK is printed after the trap is installed; wait for it so the
	// snapshot holds it and a stray WINCH can't be missed (no fixed sleep).
	waitForBufferMarker(t, m, "repaint-shell-test", "SNAPSHOT_MARK")

	conn, ctx := startRepaintTestServer(t, m, "repaint-shell-test", false)

	// Read for long enough that a repaint (50ms wait + 50ms gap) would have shown up.
	readCtx, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
	defer cancel()
	var received strings.Builder
	for {
		_, data, readErr := conn.Read(readCtx)
		if readErr != nil {
			break
		}
		if len(data) > 1 && data[0] == '0' {
			received.Write(data[1:])
		}
	}
	if !strings.Contains(received.String(), "SNAPSHOT_MARK") {
		t.Errorf("snapshot not replayed; got: %q", received.String())
	}
	if strings.Contains(received.String(), "WINCH") {
		t.Errorf("unexpected repaint on shell session; got: %q", received.String())
	}
}
