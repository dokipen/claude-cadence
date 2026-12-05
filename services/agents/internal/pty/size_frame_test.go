package pty_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	internalpty "github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

var chunkRe = regexp.MustCompile(`CHUNK_(\d+)`)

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
	conn.SetReadLimit(4 << 20) // room for a full ring buffer snapshot replay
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

// input sends data to the PTY as a '0' input frame on this client's
// connection. The server handles a connection's frames in order, so input
// sent after a resize is written to the PTY after the resize is applied.
func (c *frameClient) input(t *testing.T, data string) {
	t.Helper()
	if err := c.conn.Write(c.ctx, websocket.MessageBinary, append([]byte{'0'}, data...)); err != nil {
		t.Fatalf("input write: %v", err)
	}
}

// output returns the concatenated payloads of every '0' frame received.
func (c *frameClient) output() string {
	var b strings.Builder
	for _, f := range c.snapshot() {
		if len(f) > 0 && f[0] == '0' {
			b.Write(f[1:])
		}
	}
	return b.String()
}

// waitForOutput waits until the client's output contains marker and
// returns the size frames received before the frame that completed it. A
// size change queued before that output was written is always sent ahead of
// it, so this is the exact list of sizes announced up to that point.
func (c *frameClient) waitForOutput(t *testing.T, marker string) []ptySize {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		frames := c.snapshot()
		var out strings.Builder
		var sizes []ptySize
		for _, f := range frames {
			if len(f) == 0 {
				continue
			}
			switch f[0] {
			case '0':
				out.Write(f[1:])
				if strings.Contains(out.String(), marker) {
					return sizes
				}
			case '3':
				var s ptySize
				if err := json.Unmarshal(f[1:], &s); err != nil {
					t.Fatalf("bad size frame %q: %v", f, err)
				}
				sizes = append(sizes, s)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("output marker %q not received; output %q", marker, c.output())
	return nil
}

func assertSizes(t *testing.T, name string, got, want []ptySize) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("client %s: size frames = %v, want %v", name, got, want)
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

	// Same size again: no broadcast. Input sent after it on the same
	// connection is echoed only after the resize was handled, and any size
	// it queued would be sent ahead of that echo, so the sizes seen before
	// the echo are exactly those announced.
	a.resize(t, 120, 40)
	a.input(t, "NOOP_MARK\n")
	initial := ptySize{Columns: 80, Rows: 24}
	for name, c := range map[string]*frameClient{"a (sender)": a, "b": b} {
		assertSizes(t, name, c.waitForOutput(t, "NOOP_MARK"), []ptySize{initial, want})
	}

	// An oversized resize is clamped and the clamped size broadcast.
	a.resize(t, 9999, 9999)
	a.input(t, "CLAMP_MARK\n")
	clamped := ptySize{Columns: 500, Rows: 500}
	for name, c := range map[string]*frameClient{"a (sender)": a, "b": b} {
		assertSizes(t, name, c.waitForOutput(t, "CLAMP_MARK"), []ptySize{initial, want, clamped})
	}

	// A client connecting now is told the current size.
	c := dialFrameClient(t, wsURL)
	assertFirstFrameSize(t, c, clamped)
}

// TestServeTerminal_SizeFrame_RepaintNotAnnounced checks that a repaint's
// temporary column bump and restore produce no size frames, and that a client
// joining mid-bump is told the logical size, not the bump.
func TestServeTerminal_SizeFrame_RepaintNotAnnounced(t *testing.T) {
	// The gap is long enough that client b's connection reliably lands
	// inside it, even on a slow CI host; the test checks that it did.
	t.Cleanup(internalpty.SetRepaintGapForTest(1500 * time.Millisecond))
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
	// Mid-gap the PTY is bumped to 81 columns.
	waitForBufferMarker(t, m, id, "[24 81]")
	b := dialFrameClient(t, wsURL)
	logical := ptySize{Columns: 80, Rows: 24}
	assertFirstFrameSize(t, b, logical)
	// b's first frame arrived before the restore, so b connected mid-bump.
	buf, _ := m.ReadBuffer(id)
	if !strings.Contains(string(buf), "[24 81]") || strings.Contains(string(buf), "[24 81][24 80]") {
		t.Fatalf("client b did not connect mid-bump; buffer %q", buf)
	}

	// The trap prints after each resize. A size frame queued for the bump or
	// the restore would be sent ahead of that output, so the sizes each
	// client saw before the restore's output are all it was announced.
	for name, c := range map[string]*frameClient{"a": a, "b": b} {
		assertSizes(t, name, c.waitForOutput(t, "[24 81][24 80]"), []ptySize{logical})
	}
	<-done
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

// TestServeTerminal_SizeFrame_StalledViewerDoesNotBlock checks that a viewer
// that stops reading does not block other viewers' resizes, their size
// frames, or new connections. Size frames are never written while sizeMu or
// the session lock is held; before that fix a resize wrote the frame to the
// stalled viewer under sizeMu and hung.
//
// A websocket client that never calls Read leaves its TCP buffers to fill.
// The session then writes more output than loopback buffering can absorb
// (64 MB against at most a few MB of socket buffers, with a CHUNK_n marker
// after each 100 KB so the test can see how far the flood got), so emit blocks inside
// a write to the stalled viewer. That is the pre-existing, documented cost of
// ServeTerminal's unbounded writes (the hub relay path, used here); this test
// is about everything else carrying on.
func TestServeTerminal_SizeFrame_StalledViewerDoesNotBlock(t *testing.T) {
	const id = "size-stalled"
	m := internalpty.NewPTYManager(internalpty.PTYConfig{})
	script := `echo READY_MARK; read x; i=0; while [ $i -lt 640 ]; do head -c 100000 /dev/zero; i=$((i+1)); echo CHUNK_$i; done; echo FLOOD_DONE; sleep 30`
	if err := m.Create(id, t.TempDir(), []string{"sh", "-c", script}, nil, 80, 24); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy(id) })
	waitForBufferMarker(t, m, id, "READY_MARK")
	wsURL := startFanoutServer(t, m, id) // no write timeout: the unbounded case

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	stalled, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		cancel()
		t.Fatalf("dial failed: %v", err)
	}
	// Closing the stalled conn first lets the blocked server write fail.
	t.Cleanup(func() {
		cancel()
		stalled.CloseNow()
	})
	waitForWriters(t, m, id, 1)

	a := dialFrameClient(t, wsURL)
	waitForWriters(t, m, id, 2)
	a.waitForSizes(t, 1)

	// Flood the session and wait until the fan-out is stuck on the stalled
	// viewer: the ring buffer stops changing before the flood is done.
	if err := m.WriteInput(id, []byte("go\n")); err != nil {
		t.Fatalf("WriteInput: %v", err)
	}
	var last []byte
	stableSince := time.Now()
	deadline := time.Now().Add(20 * time.Second)
	for time.Since(stableSince) < 1500*time.Millisecond {
		if time.Now().After(deadline) {
			t.Fatal("session output never settled")
		}
		cur, _ := m.ReadBuffer(id)
		if !bytes.Equal(cur, last) {
			last, stableSince = cur, time.Now()
		}
		time.Sleep(20 * time.Millisecond)
	}
	if bytes.Contains(last, []byte("FLOOD_DONE")) {
		t.Logf("socket buffering absorbed the whole 64 MB flood")
		t.Skip("could not stall a viewer")
	}
	// A stalled fan-out stops partway: a shell that is merely slow would also
	// leave the buffer unchanged, so require that the flood demonstrably got
	// going (at least one full chunk emitted) and then stopped short of done.
	chunks := chunkRe.FindAllSubmatch(last, -1)
	if len(chunks) == 0 {
		t.Skip("no CHUNK marker in the buffer; flood did not start, cannot tell a stall from a slow shell")
	}
	t.Logf("fan-out stalled after %s", chunks[len(chunks)-1][0])

	// Client a resizes repeatedly; each resize must reach it promptly.
	sizes := []ptySize{{100, 30}, {110, 35}, {120, 40}, {90, 28}, {130, 45}}
	for i, sz := range sizes {
		a.resize(t, sz.Columns, sz.Rows)
		got := a.waitForSizes(t, i+2)
		if got[len(got)-1] != sz {
			t.Fatalf("client a: last size frame = %+v, want %+v (all %v)", got[len(got)-1], sz, got)
		}
	}

	// A new connection is registered and told the current size promptly.
	c := dialFrameClient(t, wsURL)
	assertFirstFrameSize(t, c, sizes[len(sizes)-1])
	waitForWriters(t, m, id, 3)
}
