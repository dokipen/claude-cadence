package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
)

// Regression tests for ticket 871: a caller cancelling its context while the
// hub is writing to an agent's shared WebSocket must not close that connection
// or mark the agent offline.

// wctxPayloadSize is far larger than any loopback socket buffer (autotuned
// buffers reach about 10 MiB on Linux), so a write to a peer that is not
// reading always blocks mid-frame.
const wctxPayloadSize = 32 << 20

func bigPayload() string { return strings.Repeat("x", wctxPayloadSize) }

// countingListener wraps accepted conns so the bytes the server side (the hub)
// writes to them are counted.
type countingListener struct {
	net.Listener
	written *atomic.Int64
}

func (l countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return countingConn{Conn: c, written: l.written}, nil
}

type countingConn struct {
	net.Conn
	written *atomic.Int64
}

func (c countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.written.Add(int64(n))
	return n, err
}

// startWctxHub starts a hub whose agent-facing server counts bytes the hub
// writes. hbTimeout is the hub's heartbeatTimeout (the detached write bound);
// the heartbeat interval is an hour so heartbeats never interfere.
func startWctxHub(t *testing.T, hbTimeout time.Duration) (*Hub, string, *atomic.Int64) {
	t.Helper()
	h := New(time.Hour, hbTimeout, 15*time.Second, 5*time.Minute, 0)
	h.Start()
	t.Cleanup(h.Stop)
	written := new(atomic.Int64)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		agent, err := h.AcceptRegistration(r.Context(), conn)
		if err != nil {
			return
		}
		h.HandleAgentConnection(r.Context(), agent)
	}))
	srv.Listener = countingListener{Listener: srv.Listener, written: written}
	srv.Start()
	t.Cleanup(srv.Close)
	return h, srv.URL, written
}

// waitWriteBlocked returns once the hub's write is observably blocked
// mid-frame: some bytes (but fewer than a whole frame, frameSize) were written
// since base, and the count has not grown for a settle period. It assumes
// nothing else writes to the conn after base, which holds because
// startWctxHub's heartbeat interval is an hour.
func waitWriteBlocked(t *testing.T, written *atomic.Int64, base int64, frameSize int) {
	t.Helper()
	const settle = 150 * time.Millisecond
	deadline := time.Now().Add(15 * time.Second)
	last := written.Load() - base
	stableSince := time.Now()
	for time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		cur := written.Load() - base
		if cur != last {
			last, stableSince = cur, time.Now()
			continue
		}
		if cur >= int64(frameSize) {
			t.Fatalf("write completed (%d of %d bytes) instead of blocking; payload too small for this host's socket buffers", cur, frameSize)
		}
		if cur > 0 && time.Since(stableSince) >= settle {
			return
		}
	}
	t.Fatalf("write never reached a blocked mid-frame state (%d of %d bytes written)", last, frameSize)
}

// drainAndEcho resumes reading on the raw agent conn, answering every JSON-RPC
// request with a result. It returns when the conn errors.
func drainAndEcho(conn *websocket.Conn) {
	conn.SetReadLimit(256 << 20)
	go func() {
		for {
			typ, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			var req Request
			if json.Unmarshal(data, &req) != nil || req.ID == "" {
				continue
			}
			res, _ := json.Marshal(map[string]string{"ok": req.Method})
			out, _ := json.Marshal(&Response{JSONRPC: "2.0", ID: req.ID, Result: res})
			if err := conn.Write(context.Background(), websocket.MessageText, out); err != nil {
				return
			}
		}
	}()
}

func assertAgentSurvived(t *testing.T, h *Hub, orig *ConnectedAgent, name string) {
	t.Helper()
	// Give a (buggy) close time to propagate through the read loop.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if orig.Status() != StatusOnline {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if orig.Status() != StatusOnline {
		t.Fatalf("agent went %s after caller cancelled a blocked write; want online", orig.Status())
	}
	cur, ok := h.Get(name)
	if !ok || cur != orig {
		t.Fatalf("agent no longer registered (ok=%v, same=%v)", ok, cur == orig)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := h.Call(ctx, orig, "ping", nil); err != nil {
		t.Fatalf("fresh Call after cancel failed: %v", err)
	}
}

// cancelReturnsPromptly cancels while the write is blocked and asserts the
// caller returns quickly with context.Canceled.
func cancelReturnsPromptly(t *testing.T, cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v; want context.Canceled", err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("caller took %v to return after cancel; want < 1s", d)
		}
	case <-time.After(time.Second):
		t.Fatal("caller did not return within 1s of cancel")
	}
}

func TestCall_CallerCancelDuringBlockedWriteKeepsAgentOnline(t *testing.T) {
	h, url, written := startWctxHub(t, 30*time.Second)
	conn := connectRawAgent(t, url, "wctx-call")
	defer conn.CloseNow()
	agent := waitForAgent(t, h, "wctx-call")
	base := written.Load()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	payload := bigPayload()
	done := make(chan error, 1)
	go func() {
		_, err := h.Call(ctx, agent, "big", map[string]string{"data": payload})
		done <- err
	}()

	waitWriteBlocked(t, written, base, len(payload))
	cancelReturnsPromptly(t, cancel, done)

	// A cancelled caller is not an RPC timeout: it must not count as a failure.
	agent.mu.Lock()
	failures := agent.consecutiveRPCFailures
	agent.mu.Unlock()
	if failures != 0 {
		t.Fatalf("consecutiveRPCFailures = %d after cancelled Call; want 0", failures)
	}

	drainAndEcho(conn)
	assertAgentSurvived(t, h, agent, "wctx-call")
}

func TestWriteTerminalFrame_CallerCancelDuringBlockedWriteKeepsAgentOnline(t *testing.T) {
	h, url, written := startWctxHub(t, 30*time.Second)
	conn := connectRawAgent(t, url, "wctx-term")
	defer conn.CloseNow()
	agent := waitForAgent(t, h, "wctx-term")
	base := written.Load()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	payload := make([]byte, wctxPayloadSize)
	done := make(chan error, 1)
	go func() {
		done <- h.WriteTerminalFrame(ctx, "wctx-term", uuid.New(), payload)
	}()

	waitWriteBlocked(t, written, base, len(payload))
	cancelReturnsPromptly(t, cancel, done)

	drainAndEcho(conn)
	assertAgentSurvived(t, h, agent, "wctx-term")
}

// A caller whose ctx is already done sends nothing at all.
func TestCall_AlreadyCancelledCtxSendsNothing(t *testing.T) {
	h, url, _ := startWctxHub(t, 30*time.Second)
	conn := connectRawAgent(t, url, "wctx-pre")
	defer conn.CloseNow()
	agent := waitForAgent(t, h, "wctx-pre")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.Call(ctx, agent, "never", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Call err = %v; want context.Canceled", err)
	}
	if err := h.WriteTerminalFrame(ctx, "wctx-pre", uuid.New(), []byte("x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("WriteTerminalFrame err = %v; want context.Canceled", err)
	}

	rctx, rcancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer rcancel()
	if typ, data, err := conn.Read(rctx); err == nil {
		t.Fatalf("agent received a frame (type %v, %d bytes) from a cancelled caller", typ, len(data))
	}
}

// The detached write is bounded by heartbeatTimeout: against a peer that never
// reads, it ends after that bound and closes the stalled connection, even
// though its caller left long before.
func TestCall_DetachedWriteBoundedByHeartbeatTimeout(t *testing.T) {
	// Long enough that waitWriteBlocked's settle period fits well inside it on
	// a slow CI runner, so the write is still in flight when the caller cancels.
	const hbTimeout = 2 * time.Second
	h, url, written := startWctxHub(t, hbTimeout)
	conn := connectRawAgent(t, url, "wctx-bound")
	defer conn.CloseNow()
	agent := waitForAgent(t, h, "wctx-bound")
	base := written.Load()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	payload := bigPayload()
	done := make(chan error, 1)
	go func() {
		_, err := h.Call(ctx, agent, "big", map[string]string{"data": payload})
		done <- err
	}()

	// The agent never reads. Cancel as soon as the write is blocked; the
	// caller must return, and the write must still end by itself.
	waitWriteBlocked(t, written, base, len(payload))
	cancelReturnsPromptly(t, cancel, done)

	deadline := time.Now().Add(hbTimeout + 5*time.Second)
	for agent.Status() == StatusOnline && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if agent.Status() == StatusOnline {
		t.Fatal("agent still online: detached write to a non-reading peer was not bounded by heartbeatTimeout")
	}
}
