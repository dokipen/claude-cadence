package pty_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	internalpty "github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

// fanoutClient is a terminal WebSocket client that accumulates the PTY
// output frames it receives.
type fanoutClient struct {
	conn   *websocket.Conn
	cancel context.CancelFunc
	mu     sync.Mutex
	out    strings.Builder
}

func (c *fanoutClient) output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

// waitFor reports whether marker shows up in the client's output within d.
func (c *fanoutClient) waitFor(marker string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if strings.Contains(c.output(), marker) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func (c *fanoutClient) close() {
	c.cancel()
	c.conn.CloseNow()
}

// startFanoutServer serves ServeTerminal for id and returns its WS URL.
func startFanoutServer(t *testing.T, m *internalpty.PTYManager, id string) string {
	t.Helper()
	return startFanoutServerTimeout(t, m, id, 0)
}

// startFanoutServerTimeout serves ServeTerminalTimeout for id.
func startFanoutServerTimeout(t *testing.T, m *internalpty.PTYManager, id string, writeTimeout time.Duration) string {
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
		conn.SetReadLimit(1 << 20)
		_ = m.ServeTerminalTimeout(r.Context(), id, conn, false, writeTimeout)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { srv.Close() })
	return "ws://" + ln.Addr().String() + "/ws/terminal"
}

// dialFanoutClient connects a client and waits until its writer is
// registered (the session reports an active writer and the client count has
// settled).
func dialFanoutClient(t *testing.T, wsURL string) *fanoutClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		cancel()
		t.Fatalf("dial failed: %v", err)
	}
	c := &fanoutClient{conn: conn, cancel: cancel}
	go func() {
		for {
			_, data, readErr := conn.Read(ctx)
			if readErr != nil {
				return
			}
			if len(data) > 1 && data[0] == '0' {
				c.mu.Lock()
				c.out.Write(data[1:])
				c.mu.Unlock()
			}
		}
	}()
	t.Cleanup(c.close)
	return c
}

// waitForWriters waits until the session has exactly n registered writers.
func waitForWriters(t *testing.T, m *internalpty.PTYManager, id string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m.WriterCount(id) == n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("session %q: want %d writers, have %d", id, n, m.WriterCount(id))
}

func newFanoutSession(t *testing.T, id string) *internalpty.PTYManager {
	t.Helper()
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})
	// A sleeping process keeps the PTY open; input typed into it comes back
	// as output through the terminal's echo.
	if err := m.Create(id, t.TempDir(), []string{"sh", "-c", "sleep 30"}, nil, 80, 24); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy(id) })
	return m
}

// TestServeTerminal_FanOut_AllClientsReceive checks that two connections open
// at once on one session both receive live PTY output (#806). Before the fix
// a new connection replaced the writer list, so the first client froze.
func TestServeTerminal_FanOut_AllClientsReceive(t *testing.T) {
	const id = "fanout-both"
	m := newFanoutSession(t, id)
	wsURL := startFanoutServer(t, m, id)

	a := dialFanoutClient(t, wsURL)
	waitForWriters(t, m, id, 1)
	b := dialFanoutClient(t, wsURL)
	waitForWriters(t, m, id, 2)

	if err := m.WriteInput(id, []byte("FANOUT_BOTH\n")); err != nil {
		t.Fatalf("WriteInput failed: %v", err)
	}
	if !a.waitFor("FANOUT_BOTH", 5*time.Second) {
		t.Errorf("first client got no output while a second client was connected; got %q", a.output())
	}
	if !b.waitFor("FANOUT_BOTH", 5*time.Second) {
		t.Errorf("second client got no output; got %q", b.output())
	}
}

// TestServeTerminal_FanOut_NewestCloseKeepsOthers is the peek scenario from
// #806: a viewer is open, a peek connects and then disconnects. The viewer
// must keep receiving output afterwards. Before the fix the peek's cleanup,
// holding the newest generation, set the writers to nil.
func TestServeTerminal_FanOut_NewestCloseKeepsOthers(t *testing.T) {
	const id = "fanout-peek"
	m := newFanoutSession(t, id)
	wsURL := startFanoutServer(t, m, id)

	viewer := dialFanoutClient(t, wsURL)
	waitForWriters(t, m, id, 1)
	peek := dialFanoutClient(t, wsURL)
	waitForWriters(t, m, id, 2)

	if err := m.WriteInput(id, []byte("DURING_PEEK\n")); err != nil {
		t.Fatalf("WriteInput failed: %v", err)
	}
	if !viewer.waitFor("DURING_PEEK", 5*time.Second) {
		t.Errorf("viewer froze while a peek was connected; got %q", viewer.output())
	}

	peek.close()
	waitForWriters(t, m, id, 1)

	if err := m.WriteInput(id, []byte("AFTER_PEEK\n")); err != nil {
		t.Fatalf("WriteInput failed: %v", err)
	}
	if !viewer.waitFor("AFTER_PEEK", 5*time.Second) {
		t.Errorf("viewer froze after the peek disconnected; got %q", viewer.output())
	}
}

// TestServeTerminal_FanOut_RemoveOnlyOwnWriter checks that each disconnect
// removes exactly its own writer, in any order, and the last one leaves none.
func TestServeTerminal_FanOut_RemoveOnlyOwnWriter(t *testing.T) {
	const id = "fanout-remove"
	m := newFanoutSession(t, id)
	wsURL := startFanoutServer(t, m, id)

	a := dialFanoutClient(t, wsURL)
	waitForWriters(t, m, id, 1)
	b := dialFanoutClient(t, wsURL)
	waitForWriters(t, m, id, 2)
	c := dialFanoutClient(t, wsURL)
	waitForWriters(t, m, id, 3)

	b.close()
	waitForWriters(t, m, id, 2)

	if err := m.WriteInput(id, []byte("AFTER_MIDDLE\n")); err != nil {
		t.Fatalf("WriteInput failed: %v", err)
	}
	for name, cl := range map[string]*fanoutClient{"a": a, "c": c} {
		if !cl.waitFor("AFTER_MIDDLE", 5*time.Second) {
			t.Errorf("client %s got no output after another client left; got %q", name, cl.output())
		}
	}

	a.close()
	waitForWriters(t, m, id, 1)
	c.close()
	waitForWriters(t, m, id, 0)
	if m.HasActiveWriter(id) {
		t.Error("session still reports an active writer after every client left")
	}
}

// TestServeTerminal_FanOut_InputFromEveryClient checks that input typed on
// either of two open connections reaches the PTY, and both see the echo.
func TestServeTerminal_FanOut_InputFromEveryClient(t *testing.T) {
	const id = "fanout-input"
	m := newFanoutSession(t, id)
	wsURL := startFanoutServer(t, m, id)

	a := dialFanoutClient(t, wsURL)
	waitForWriters(t, m, id, 1)
	b := dialFanoutClient(t, wsURL)
	waitForWriters(t, m, id, 2)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for name, cl := range map[string]*fanoutClient{"a": a, "b": b} {
		marker := "TYPED_BY_" + strings.ToUpper(name)
		if err := cl.conn.Write(ctx, websocket.MessageBinary, []byte("0"+marker+"\n")); err != nil {
			t.Fatalf("client %s: write input: %v", name, err)
		}
		for other, ocl := range map[string]*fanoutClient{"a": a, "b": b} {
			if !ocl.waitFor(marker, 5*time.Second) {
				t.Errorf("input from client %s not echoed to client %s; got %q", name, other, ocl.output())
			}
		}
	}
}

// TestServeTerminalTimeout_StuckClientDoesNotFreezeOthers checks that with a
// write deadline, a client that stops reading is dropped and the other viewer
// keeps receiving output. Without it, emit would block on the stuck client's
// write and freeze every viewer of the session.
func TestServeTerminalTimeout_StuckClientDoesNotFreezeOthers(t *testing.T) {
	const id = "fanout-stuck"
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})
	// Waits for a line of input, then floods far more output than the
	// socket buffers of a client that never reads can absorb.
	script := `read x; head -c 33554432 /dev/zero | tr '\0' A; echo; echo FLOOD_DONE; sleep 30`
	if err := m.Create(id, t.TempDir(), []string{"sh", "-c", script}, nil, 80, 24); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy(id) })
	wsURL := startFanoutServerTimeout(t, m, id, 500*time.Millisecond)

	viewer := dialFanoutClient(t, wsURL)
	waitForWriters(t, m, id, 1)

	// The stuck client connects but never reads.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stuck, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial stuck client: %v", err)
	}
	t.Cleanup(func() { stuck.CloseNow() })
	waitForWriters(t, m, id, 2)

	if err := m.WriteInput(id, []byte("go\n")); err != nil {
		t.Fatalf("WriteInput failed: %v", err)
	}
	if !viewer.waitFor("FLOOD_DONE", 45*time.Second) {
		t.Fatalf("viewer froze behind a client that stopped reading (got %d bytes)", len(viewer.output()))
	}
	waitForWriters(t, m, id, 1)
}

func TestRepaint_UnknownSession(t *testing.T) {
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})
	if err := m.Repaint(context.Background(), "no-such-session"); !errors.Is(err, internalpty.ErrSessionNotFound) {
		t.Fatalf("Repaint on unknown session: got %v, want ErrSessionNotFound", err)
	}
}
