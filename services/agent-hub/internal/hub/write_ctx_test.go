package hub

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
)

// Regression tests for ticket 871: a caller cancelling its context while the
// hub is writing to (or waiting for the write lock on) an agent's shared
// WebSocket must not close that connection or mark the agent offline.

// blockedWriteSettle gives a write time to fill the socket buffers and block
// while the raw agent is deliberately not reading.
const blockedWriteSettle = 2 * time.Second

// bigPayload is large enough to overflow loopback socket buffers.
func bigPayload() string { return strings.Repeat("x", 16<<20) }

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
	deadline := time.Now().Add(3 * time.Second)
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

func TestCall_CallerCancelDuringBlockedWriteKeepsAgentOnline(t *testing.T) {
	h, url := startTestHubWithHeartbeat(t, time.Hour, 30*time.Second)
	conn := connectRawAgent(t, url, "wctx-call")
	defer conn.CloseNow()
	agent := waitForAgent(t, h, "wctx-call")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := h.Call(ctx, agent, "big", map[string]string{"data": bigPayload()})
		done <- err
	}()

	time.Sleep(blockedWriteSettle)
	select {
	case err := <-done:
		t.Fatalf("write unexpectedly completed before cancel: %v", err)
	default:
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Call did not return after cancel")
	}

	drainAndEcho(conn)
	assertAgentSurvived(t, h, agent, "wctx-call")
}

func TestCall_CallerCancelWhileWaitingForWriteLockKeepsAgentOnline(t *testing.T) {
	h, url := startTestHubWithHeartbeat(t, time.Hour, 30*time.Second)
	conn := connectRawAgent(t, url, "wctx-lock")
	defer conn.CloseNow()
	agent := waitForAgent(t, h, "wctx-lock")

	// Call A: blocks in Write, holding the write lock. Uses its own live ctx.
	go func() {
		h.Call(context.Background(), agent, "big", map[string]string{"data": bigPayload()})
	}()
	time.Sleep(blockedWriteSettle)

	// Call B: small, queues behind A on the write lock; caller cancels.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := h.Call(ctx, agent, "small", nil)
		done <- err
	}()
	time.Sleep(blockedWriteSettle)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("queued Call did not return after cancel")
	}

	drainAndEcho(conn)
	assertAgentSurvived(t, h, agent, "wctx-lock")
}

func TestWriteTerminalFrame_CallerCancelDuringBlockedWriteKeepsAgentOnline(t *testing.T) {
	h, url := startTestHubWithHeartbeat(t, time.Hour, 30*time.Second)
	conn := connectRawAgent(t, url, "wctx-term")
	defer conn.CloseNow()
	agent := waitForAgent(t, h, "wctx-term")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- h.WriteTerminalFrame(ctx, "wctx-term", uuid.New(), []byte(bigPayload()))
	}()

	time.Sleep(blockedWriteSettle)
	select {
	case err := <-done:
		t.Fatalf("write unexpectedly completed before cancel: %v", err)
	default:
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("WriteTerminalFrame did not return after cancel")
	}

	drainAndEcho(conn)
	assertAgentSurvived(t, h, agent, "wctx-term")
}
