package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

// relayDispatcher answers getTerminalEndpoint with the relay path and treats
// every session as a TUI session.
type relayDispatcher struct{ stubDispatcher }

func (*relayDispatcher) GetTerminalEndpoint(_ json.RawMessage) (json.RawMessage, *rpcError) {
	return json.RawMessage(`{"relay":true}`), nil
}

func TestClaimRelay(t *testing.T) {
	c := &Client{}
	connA, connB := &websocket.Conn{}, &websocket.Conn{}
	const id = "12345678-1234-1234-1234-123456789abc"

	releaseA, ok := c.claimRelay(id, connA)
	if !ok {
		t.Fatal("first claim on a connection was refused")
	}
	if _, ok := c.claimRelay(strings.ToUpper(id), connA); ok {
		t.Fatal("second claim for the same session on the same connection was granted; " +
			"two relays would deliver every byte twice")
	}

	// A new hub connection may claim while the old relay winds down, and the
	// old relay's release must not drop the new claim.
	releaseB, ok := c.claimRelay(id, connB)
	if !ok {
		t.Fatal("claim on a new hub connection was refused by a stale relay")
	}
	releaseA()
	if _, ok := c.claimRelay(id, connB); ok {
		t.Fatal("stale release dropped the live claim")
	}

	releaseB()
	if release, ok := c.claimRelay(id, connB); !ok {
		t.Fatal("claim refused after the relay was released")
	} else {
		release()
	}
}

// TestDispatch_TerminalEndpointSharesRelay checks the agentd side of #806:
// when a second browser asks for the same session's terminal on one hub
// connection, agentd reuses the running relay instead of starting another
// (which would register a second PTY writer, doubling the output the hub
// fans out), and makes the TUI repaint so the newcomer gets a screen.
func TestDispatch_TerminalEndpointSharesRelay(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping relay integration test in short mode")
	}

	ptyMgr := pty.NewPTYManager(pty.PTYConfig{})
	sessUUID := uuid.New()
	id := sessUUID.String()
	// Prints a marker on every SIGWINCH, so a repaint shows up as output.
	script := `trap 'echo WINCH' WINCH; echo READY; while :; do sleep 0.05; done`
	if err := ptyMgr.Create(id, t.TempDir(), []string{"sh", "-c", script}, nil, 80, 24); err != nil {
		t.Fatalf("Create PTY session failed: %v", err)
	}
	t.Cleanup(func() { ptyMgr.Destroy(id) })

	// Fake hub: collects the terminal output the relay sends it.
	var mu sync.Mutex
	var out strings.Builder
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
				mu.Lock()
				out.Write(payload[1:])
				mu.Unlock()
			}
		}
	}))
	t.Cleanup(mockHub.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(mockHub.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial mock hub: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	<-hubReady

	c := &Client{relayCh: make(map[string]chan []byte), dispatcher: &relayDispatcher{}, ptyMgr: ptyMgr}
	params, _ := json.Marshal(getTerminalEndpointParams{SessionID: id})
	req := request{JSONRPC: "2.0", ID: "1", Method: "getTerminalEndpoint", Params: params}

	countWinch := func() int {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(out.String(), "WINCH")
	}
	waitWinch := func(atLeast int, what string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if countWinch() >= atLeast {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("%s: want at least %d WINCH markers in relay output, have %d", what, atLeast, countWinch())
	}

	// First browser: starts the relay, whose ServeTerminal repaints (two
	// SIGWINCHes: bump and restore; sh may run its trap once for both).
	c.dispatchSessionAsync(ctx, conn, req)
	waitWinch(1, "first viewer")
	if n := ptyMgr.WriterCount(id); n != 1 {
		t.Fatalf("after first viewer: want 1 PTY writer, have %d", n)
	}
	// Let any trailing output settle before counting.
	time.Sleep(300 * time.Millisecond)
	before := countWinch()

	// Second browser on the same hub connection: no new relay, but a repaint.
	req.ID = "2"
	c.dispatchSessionAsync(ctx, conn, req)
	waitWinch(before+1, "second viewer repaint")
	if n := ptyMgr.WriterCount(id); n != 1 {
		t.Fatalf("after second viewer: want the relay shared (1 PTY writer), have %d", n)
	}
}
