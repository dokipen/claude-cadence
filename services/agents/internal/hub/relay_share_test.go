package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

// relayDispatcher answers getTerminalEndpoint with the relay path and treats
// every session as a TUI session, or as a shell session when shell is set.
type relayDispatcher struct {
	stubDispatcher
	shell bool
}

func (*relayDispatcher) GetTerminalEndpoint(_ json.RawMessage) (json.RawMessage, *rpcError) {
	return json.RawMessage(`{"relay":true}`), nil
}

func (d *relayDispatcher) IsShellSession(_ string) bool { return d.shell }

func TestClaimRelay(t *testing.T) {
	c := &Client{}
	ctx := context.Background()
	connA, connB := &websocket.Conn{}, &websocket.Conn{}
	const id = "12345678-1234-1234-1234-123456789abc"

	ctxA, _, releaseA, ok := c.claimRelay(ctx, id, connA, false)
	if !ok {
		t.Fatal("first claim was refused")
	}
	if _, _, _, ok := c.claimRelay(ctx, strings.ToUpper(id), connA, true); ok {
		t.Fatal("a join on the same connection started a second relay; " +
			"two relays would deliver every byte twice")
	}
	if ctxA.Err() != nil {
		t.Fatal("a join stopped the running relay")
	}

	// Not a join (first browser after the others left): the running relay is
	// replaced so the newcomer gets a fresh replay or repaint.
	ctxA2, _, releaseA2, ok := c.claimRelay(ctx, id, connA, false)
	if !ok {
		t.Fatal("a non-join claim was refused")
	}
	if ctxA.Err() == nil {
		t.Fatal("the replaced relay was not stopped")
	}
	releaseA() // the replaced relay exits; must not drop the new claim
	if _, _, _, ok := c.claimRelay(ctx, id, connA, true); ok {
		t.Fatal("a stale release dropped the live claim")
	}

	// A join on a new hub connection does not reuse a relay writing to the
	// old one; the old relay is stopped.
	_, _, releaseB, ok := c.claimRelay(ctx, id, connB, true)
	if !ok {
		t.Fatal("a join on a new hub connection reused the old connection's relay")
	}
	if ctxA2.Err() == nil {
		t.Fatal("the old connection's relay was not stopped")
	}
	releaseA2()

	// A join while the relay is shutting down starts a new one rather than
	// attaching to a relay that will never feed it.
	c.relayChMu.Lock()
	c.relayOwner[id].cancel()
	c.relayChMu.Unlock()
	_, _, releaseB2, ok := c.claimRelay(ctx, id, connB, true)
	if !ok {
		t.Fatal("a join attached to a relay that is shutting down")
	}
	releaseB()
	releaseB2()

	c.relayChMu.Lock()
	n := len(c.relayOwner)
	c.relayChMu.Unlock()
	if n != 0 {
		t.Fatalf("claims left after every relay was released: %d", n)
	}
}

// relayHarness runs a PTY session behind a Client whose hub connection goes
// to a fake hub that records the terminal output relayed to it.
type relayHarness struct {
	t      *testing.T
	c      *Client
	conn   *websocket.Conn
	ctx    context.Context
	ptyMgr *pty.PTYManager
	id     string
	reqID  int
	mu     sync.Mutex
	out    strings.Builder
}

func newRelayHarness(t *testing.T, script string, shell bool) *relayHarness {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping relay integration test in short mode")
	}
	h := &relayHarness{t: t, ptyMgr: pty.NewPTYManager(pty.PTYConfig{}), id: uuid.New().String()}
	if err := h.ptyMgr.Create(h.id, t.TempDir(), []string{"sh", "-c", script}, nil, 80, 24); err != nil {
		t.Fatalf("Create PTY session failed: %v", err)
	}
	t.Cleanup(func() { h.ptyMgr.Destroy(h.id) })

	hubReady := make(chan struct{})
	mockHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(-1)
		close(hubReady)
		for {
			typ, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if typ != websocket.MessageBinary {
				continue // JSON-RPC responses
			}
			if _, payload, err := decodeTerminalFrame(data); err == nil && len(payload) > 1 && payload[0] == '0' {
				h.mu.Lock()
				h.out.Write(payload[1:])
				h.mu.Unlock()
			}
		}
	}))
	t.Cleanup(mockHub.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	h.ctx = ctx
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(mockHub.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial mock hub: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	<-hubReady
	h.conn = conn
	h.c = &Client{relayCh: make(map[string]chan []byte), dispatcher: &relayDispatcher{shell: shell}, ptyMgr: h.ptyMgr}
	return h
}

// open sends getTerminalEndpoint as the hub does when a browser opens the
// session's terminal; join is what the hub sets when others already have it open.
func (h *relayHarness) open(join bool) {
	h.reqID++
	params, _ := json.Marshal(getTerminalEndpointParams{SessionID: h.id, Join: join})
	h.c.dispatchSessionAsync(h.ctx, h.conn, request{JSONRPC: "2.0", ID: strconv.Itoa(h.reqID), Method: "getTerminalEndpoint", Params: params})
}

func (h *relayHarness) count(marker string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Count(h.out.String(), marker)
}

func (h *relayHarness) waitCount(marker string, atLeast int, what string) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if h.count(marker) >= atLeast {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("%s: want at least %d %q in relay output, have %d", what, atLeast, marker, h.count(marker))
}

func (h *relayHarness) waitWriters(n int, what string) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if h.ptyMgr.WriterCount(h.id) == n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("%s: want %d PTY writers (relays), have %d", what, n, h.ptyMgr.WriterCount(h.id))
}

// TestDispatch_TerminalEndpointJoinSharesRelay checks the agentd side of
// #806: when a second browser joins a TUI session, agentd reuses the running
// relay instead of starting another (which would register a second PTY
// writer, doubling the output the hub fans out), and makes the TUI repaint
// so the newcomer gets a screen.
func TestDispatch_TerminalEndpointJoinSharesRelay(t *testing.T) {
	// Prints a marker on every SIGWINCH, so a repaint shows up as output.
	h := newRelayHarness(t, `trap 'echo WINCH' WINCH; while :; do sleep 0.05; done`, false)

	// First browser: starts the relay, whose ServeTerminal repaints (two
	// SIGWINCHes: bump and restore; sh may run its trap once for both).
	h.open(false)
	h.waitCount("WINCH", 1, "first viewer")
	h.waitWriters(1, "first viewer")
	// The repaint is done once its two signals are handled; wait out the
	// rest of it so a trailing marker is not mistaken for the join's.
	time.Sleep(300 * time.Millisecond)
	before := h.count("WINCH")

	// Second browser joins: no new relay, but a repaint.
	h.open(true)
	h.waitCount("WINCH", before+1, "joining viewer repaint")
	h.waitWriters(1, "joining viewer")
}

// TestDispatch_TerminalEndpointReopenShellReplays covers the case the
// shared relay must not break: the only browser on a shell session leaves
// (agentd's relay keeps running) and a browser opens it again. The relay is
// replaced and the newcomer gets the ring-buffer history, as before #806.
// That holds even when the hub says join, since a reload can reach the hub
// before the old socket's close does: a shell session never reuses its relay,
// and always has exactly one.
func TestDispatch_TerminalEndpointReopenShellReplays(t *testing.T) {
	h := newRelayHarness(t, `echo HISTORY_MARK; sleep 30`, true)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if buf, _ := h.ptyMgr.ReadBuffer(h.id); strings.Contains(string(buf), "HISTORY_MARK") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("session never printed its history marker")
		}
		time.Sleep(10 * time.Millisecond)
	}

	h.open(false)
	h.waitCount("HISTORY_MARK", 1, "first viewer's replay")
	h.waitWriters(1, "first viewer")

	h.open(false) // the browser reloaded: a new first viewer
	h.waitCount("HISTORY_MARK", 2, "reopened viewer's replay")
	h.waitWriters(1, "reopened viewer (old relay replaced)")

	h.open(true) // reload raced the old socket's close: the hub says join
	h.waitCount("HISTORY_MARK", 3, "viewer opened with join on a shell session")
	h.waitWriters(1, "shell join (relay replaced, not doubled)")
}

// TestDispatchBinaryFrame_NoSendOnClosedChannel stresses input frames routed
// to a session while its relay is replaced over and over, as every shell
// session open now does (#806). A send that raced the old relay's cleanup
// used to panic with "send on closed channel".
func TestDispatchBinaryFrame_NoSendOnClosedChannel(t *testing.T) {
	c := &Client{relayCh: make(map[string]chan []byte)}
	sess := uuid.New()
	frame := encodeTerminalFrame(sess, []byte("0x"))

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					c.dispatchBinaryFrame(frame)
				}
			}
		}()
	}
	for i := 0; i < 20000; i++ {
		_, cleanup := c.RegisterRelaySession(sess.String(), func() {})
		cleanup()
	}
	close(stop)
	wg.Wait()
}
