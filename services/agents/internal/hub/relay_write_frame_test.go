package hub

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// frameSink dials a fake hub peer that forwards every frame it reads.
func frameSink(t *testing.T) (*websocket.Conn, <-chan []byte) {
	t.Helper()
	frames := make(chan []byte, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			frames <- data
		}
	}))
	t.Cleanup(srv.Close)
	hubConn, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { hubConn.CloseNow() })
	return hubConn, frames
}

func TestWriteRelayFrame_CancelledStopSendsNothing(t *testing.T) {
	hubConn, frames := frameSink(t)
	c := &Client{}
	stop, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.writeRelayFrame(stop, hubConn, []byte("dead")); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v; want context.Canceled", err)
	}
	select {
	case f := <-frames:
		t.Fatalf("peer received %q from a cancelled relay", f)
	case <-time.After(300 * time.Millisecond):
	}
	// The connection is still usable.
	if err := c.writeRelayFrame(context.Background(), hubConn, []byte("alive")); err != nil {
		t.Fatalf("write after skipped frame: %v", err)
	}
}

// The relay-end path writes with a live stop ctx; the frame must be delivered.
func TestWriteRelayFrame_LiveStopDeliversFrame(t *testing.T) {
	hubConn, frames := frameSink(t)
	c := &Client{}
	stop, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := c.writeRelayFrame(stop, hubConn, []byte("hello")); err != nil {
		t.Fatalf("write: %v", err)
	}
	select {
	case f := <-frames:
		if string(f) != "hello" {
			t.Fatalf("peer received %q; want hello", f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("frame never reached the peer")
	}
}
