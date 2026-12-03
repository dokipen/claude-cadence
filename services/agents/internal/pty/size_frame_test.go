package pty_test

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	internalpty "github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

// ptySize is the JSON payload of a '3' size frame.
type ptySize struct {
	Columns int `json:"columns"`
	Rows    int `json:"rows"`
}

// frameClient records every frame a terminal client receives, in order.
type frameClient struct {
	conn   *websocket.Conn
	ctx    context.Context
	mu     sync.Mutex
	frames [][]byte
}

func dialFrameClient(t *testing.T, wsURL string) *frameClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		cancel()
		t.Fatalf("dial failed: %v", err)
	}
	c := &frameClient{conn: conn, ctx: ctx}
	go func() {
		for {
			_, data, readErr := conn.Read(ctx)
			if readErr != nil {
				return
			}
			c.mu.Lock()
			c.frames = append(c.frames, data)
			c.mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		cancel()
		conn.CloseNow()
	})
	return c
}

func (c *frameClient) snapshot() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]byte(nil), c.frames...)
}

// sizes returns the sizes carried by every '3' frame received so far.
func (c *frameClient) sizes(t *testing.T) []ptySize {
	t.Helper()
	var out []ptySize
	for _, f := range c.snapshot() {
		if len(f) > 0 && f[0] == '3' {
			var s ptySize
			if err := json.Unmarshal(f[1:], &s); err != nil {
				t.Fatalf("bad size frame %q: %v", f, err)
			}
			out = append(out, s)
		}
	}
	return out
}

// waitForSizes waits until the client has received at least n size frames.
func (c *frameClient) waitForSizes(t *testing.T, n int) []ptySize {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := c.sizes(t); len(s) >= n {
			return s
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("want %d size frames, have %v", n, c.sizes(t))
	return nil
}

func (c *frameClient) resize(t *testing.T, cols, rows int) {
	t.Helper()
	msg, _ := json.Marshal(ptySize{Columns: cols, Rows: rows})
	if err := c.conn.Write(c.ctx, websocket.MessageBinary, append([]byte{'1'}, msg...)); err != nil {
		t.Fatalf("resize write: %v", err)
	}
}

// assertFirstFrameSize waits for the client's first frame and checks it is a
// size frame carrying want.
func assertFirstFrameSize(t *testing.T, c *frameClient, want ptySize) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f := c.snapshot(); len(f) > 0 {
			if f[0][0] != '3' {
				t.Fatalf("first frame is %q, want a '3' size frame", f[0])
			}
			var got ptySize
			if err := json.Unmarshal(f[0][1:], &got); err != nil {
				t.Fatalf("bad size frame %q: %v", f[0], err)
			}
			if got != want {
				t.Fatalf("initial size frame = %+v, want %+v", got, want)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no frame received")
}

// TestServeTerminal_SizeFrame_FirstFrameOnConnect checks that a new
// connection's first frame is a '3' size frame with the PTY's size, ahead of
// the shell snapshot replay.
func TestServeTerminal_SizeFrame_FirstFrameOnConnect(t *testing.T) {
	const id = "size-first"
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})
	if err := m.Create(id, t.TempDir(), []string{"sh", "-c", "echo SNAPSHOT_MARK; sleep 30"}, nil, 91, 27); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy(id) })
	waitForBufferMarker(t, m, id, "SNAPSHOT_MARK")

	wsURL := startFanoutServer(t, m, id)
	c := dialFrameClient(t, wsURL)
	assertFirstFrameSize(t, c, ptySize{Columns: 91, Rows: 27})

	// The snapshot replay follows as a '0' frame.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f := c.snapshot(); len(f) > 1 {
			if f[1][0] != '0' {
				t.Fatalf("second frame is %q, want the '0' snapshot replay", f[1])
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no snapshot replay frame after the size frame")
}

// TestServeTerminal_SizeFrame_BroadcastOnResize checks that a resize from one
// client sends the new size to every connected client, the sender included,
// clamped to maxResizeDimension, and that a resize to the current size sends
// nothing (by design: only changes are announced).
func TestServeTerminal_SizeFrame_BroadcastOnResize(t *testing.T) {
	const id = "size-broadcast"
	m := newFanoutSession(t, id) // 80x24
	wsURL := startFanoutServer(t, m, id)

	a := dialFrameClient(t, wsURL)
	waitForWriters(t, m, id, 1)
	b := dialFrameClient(t, wsURL)
	waitForWriters(t, m, id, 2)
	a.waitForSizes(t, 1)
	b.waitForSizes(t, 1)

	b.resize(t, 120, 40)
	want := ptySize{Columns: 120, Rows: 40}
	for name, c := range map[string]*frameClient{"a": a, "b (sender)": b} {
		if s := c.waitForSizes(t, 2); s[1] != want {
			t.Errorf("client %s: broadcast size = %+v, want %+v", name, s[1], want)
		}
	}

	// Same size again: no broadcast. Then an oversized resize, whose clamped
	// size is broadcast; if the no-op had broadcast, it would show up as the
	// third frame instead.
	a.resize(t, 120, 40)
	a.resize(t, 9999, 9999)
	clamped := ptySize{Columns: 500, Rows: 500}
	for name, c := range map[string]*frameClient{"a (sender)": a, "b": b} {
		s := c.waitForSizes(t, 3)
		if s[2] != clamped {
			t.Errorf("client %s: third size frame = %+v, want %+v (a same-size resize must not broadcast)", name, s[2], clamped)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(b.sizes(t)); n != 3 {
		t.Errorf("client b: got %d size frames, want 3: %v", n, b.sizes(t))
	}

	// A client connecting now is told the current size.
	c := dialFrameClient(t, wsURL)
	assertFirstFrameSize(t, c, clamped)
}

// TestServeTerminal_SizeFrame_RepaintNotAnnounced checks that a repaint's
// temporary row bump and restore produce no size frames, and that a client
// joining mid-bump is told the logical size, not the bump.
func TestServeTerminal_SizeFrame_RepaintNotAnnounced(t *testing.T) {
	t.Cleanup(internalpty.SetRepaintGapForTest(500 * time.Millisecond))
	t.Cleanup(internalpty.SetRepaintResizeWaitForTest(10 * time.Millisecond))
	const id = "size-repaint"
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})
	script := `trap 'printf "[%s]" "$(stty size)"' WINCH; echo TRAP_READY; while true; do sleep 0.01; done`
	if err := m.Create(id, t.TempDir(), []string{"sh", "-c", script}, nil, 80, 24); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy(id) })
	waitForTrapReady(t, m, id)

	wsURL := startFanoutServer(t, m, id)
	a := dialFrameClient(t, wsURL)
	waitForWriters(t, m, id, 1)
	a.waitForSizes(t, 1)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = m.Repaint(context.Background(), id)
	}()
	// Mid-gap the PTY is bumped to 25 rows.
	waitForBufferMarker(t, m, id, "[25 80]")
	b := dialFrameClient(t, wsURL)
	assertFirstFrameSize(t, b, ptySize{Columns: 80, Rows: 24})
	<-done
	waitForBufferMarker(t, m, id, "[25 80][24 80]")
	time.Sleep(100 * time.Millisecond)

	if s := a.sizes(t); len(s) != 1 {
		t.Errorf("client a: repaint produced size frames: %v", s)
	}
	if s := b.sizes(t); len(s) != 1 {
		t.Errorf("client b: repaint produced size frames: %v", s)
	}
}

// TestServeTerminal_SizeFrame_HolderSession checks size frames on a
// holder-backed session, whose sizing goes through a dup of the holder's
// master fd.
func TestServeTerminal_SizeFrame_HolderSession(t *testing.T) {
	dir, err := os.MkdirTemp("", "ph")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	m := internalpty.NewPTYManager(internalpty.PTYConfig{HolderDir: dir, HolderCommand: internalpty.HolderCommandForTest()})
	const id = "size-holder"
	if err := m.Create(id, t.TempDir(), []string{"sh", "-c", "sleep 30"}, nil, 101, 33); err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = m.Destroy(id) })

	wsURL := startFanoutServer(t, m, id)
	a := dialFrameClient(t, wsURL)
	assertFirstFrameSize(t, a, ptySize{Columns: 101, Rows: 33})
	waitForWriters(t, m, id, 1)
	b := dialFrameClient(t, wsURL)
	waitForWriters(t, m, id, 2)
	b.waitForSizes(t, 1)

	a.resize(t, 70, 20)
	want := ptySize{Columns: 70, Rows: 20}
	for name, c := range map[string]*frameClient{"a (sender)": a, "b": b} {
		if s := c.waitForSizes(t, 2); s[1] != want {
			t.Errorf("client %s: broadcast size = %+v, want %+v", name, s[1], want)
		}
	}
}
