package hub

import (
	"context"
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

// TestRunTerminalRelay_CancelDuringBlockedHubWriteKeepsHubConnOpen is the
// agentd-side regression test for ticket 871. The relay's PTY->hub frame write
// uses the per-relay ctx. When a relay is replaced or ends, that ctx is
// cancelled; if it is cancelled while a write to the shared hub connection is
// blocked, coder/websocket closes the WHOLE connection, killing every other
// session's relay. The hub connection must survive.
func TestRunTerminalRelay_CancelDuringBlockedHubWriteKeepsHubConnOpen(t *testing.T) {
	m := pty.NewPTYManager(pty.PTYConfig{})
	sessID := uuid.New().String()
	// Endless output so the hub-side socket buffers fill while the peer is not
	// reading and the relay's frame write blocks.
	if err := m.Create(sessID, t.TempDir(), []string{"sh", "-c", "yes AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}, nil, 80, 24); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t.Cleanup(func() { m.Destroy(sessID) })

	// Fake hub peer: accepts, but does not read until released.
	release := make(chan struct{})
	marker := make(chan struct{})
	var markerOnce sync.Once
	peerErr := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(64 << 20)
		<-release
		for {
			typ, data, err := conn.Read(context.Background())
			if err != nil {
				select {
				case peerErr <- err:
				default:
				}
				return
			}
			if typ == websocket.MessageText && string(data) == "marker" {
				markerOnce.Do(func() { close(marker) })
			}
		}
	}))
	t.Cleanup(srv.Close)

	hubConn, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { hubConn.CloseNow() })

	c := &Client{
		relayCh:    make(map[string]chan []byte),
		dispatcher: newTestDispatcher(),
	}
	relayCtx, relayCancel := context.WithCancel(context.Background())
	defer relayCancel()
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		c.runTerminalRelay(relayCtx, relayCancel, hubConn, sessID, m, false)
	}()

	// Let the peer's buffers fill so a relay write is blocked mid-frame.
	time.Sleep(3 * time.Second)

	relayCancel() // relay replaced / ended while the write is blocked
	select {
	case <-relayDone:
	case <-time.After(5 * time.Second):
		t.Fatal("runTerminalRelay did not return after cancel")
	}

	// Peer resumes reading. The shared hub connection must still be open.
	close(release)

	deadline := time.After(10 * time.Second)
	for {
		wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
		werr := hubConn.Write(wctx, websocket.MessageText, []byte("marker"))
		wcancel()
		if werr != nil {
			t.Fatalf("hub connection unusable after relay ctx cancelled during blocked write: %v", werr)
		}
		select {
		case <-marker:
			return
		case err := <-peerErr:
			t.Fatalf("hub peer saw connection closed after relay cancel: %v", err)
		case <-deadline:
			t.Fatal("marker frame never reached the hub peer")
		case <-time.After(200 * time.Millisecond):
			// Poll again; the peer may still be draining queued PTY frames.
		}
	}
}
