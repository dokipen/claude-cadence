package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/session"
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// newTokenDispatcher returns a dispatcher whose store holds session "sess-a"
// with messaging token "sess-a.secret" (#739).
func newTokenDispatcher() *Dispatcher {
	store := session.NewStore()
	store.Add(&session.Session{
		ID:               "sess-a",
		Name:             "a",
		State:            session.StateRunning,
		MessageTokenHash: sha256Hex("sess-a.secret"),
	})
	m := session.NewManager(store, nil, nil, nil, map[string]config.Profile{}, 0)
	return NewDispatcher(m, "127.0.0.1", "ws", "", nil)
}

func verifyParams(id, hash string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{"session_id": id, "token_sha256": hash})
	return b
}

func TestDispatcher_VerifySessionToken(t *testing.T) {
	d := newTokenDispatcher()

	tests := []struct {
		name   string
		params json.RawMessage
		want   bool
	}{
		{"right token hash", verifyParams("sess-a", sha256Hex("sess-a.secret")), true},
		{"wrong secret", verifyParams("sess-a", sha256Hex("sess-a.wrong")), false},
		{"plaintext token is not a hash", verifyParams("sess-a", "sess-a.secret"), false},
		{"unknown session", verifyParams("nope", sha256Hex("nope.x")), false},
		{"old param name is ignored", json.RawMessage(`{"session_id":"sess-a","token":"sess-a.secret"}`), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, rpcErr := d.VerifySessionToken(tt.params)
			if rpcErr != nil {
				t.Fatalf("unexpected error: %v", rpcErr)
			}
			var out struct {
				Valid *bool `json:"valid"`
			}
			if err := json.Unmarshal(result, &out); err != nil || out.Valid == nil {
				t.Fatalf("result %s is not {\"valid\": bool}", result)
			}
			if *out.Valid != tt.want {
				t.Errorf("valid = %v, want %v", *out.Valid, tt.want)
			}
		})
	}

	if _, rpcErr := d.VerifySessionToken(json.RawMessage(`{bad`)); rpcErr == nil || rpcErr.Code != rpcErrInvalidArgument {
		t.Errorf("invalid params: got %v, want invalid argument", rpcErr)
	}
}

// TestClient_RoutesVerifySessionToken drives verifySessionToken through the
// real hub client read loop, as agent-hub sends it.
func TestClient_RoutesVerifySessionToken(t *testing.T) {
	responses := make(chan response, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		_, data, err := conn.Read(ctx) // register
		if err != nil {
			return
		}
		var reg request
		_ = json.Unmarshal(data, &reg)
		ack, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": reg.ID, "result": map[string]any{"accepted": true}})
		_ = conn.Write(ctx, websocket.MessageText, ack)

		b, _ := json.Marshal(request{JSONRPC: "2.0", ID: "v1", Method: "verifySessionToken",
			Params: verifyParams("sess-a", sha256Hex("sess-a.secret"))})
		if conn.Write(ctx, websocket.MessageText, b) != nil {
			return
		}
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var resp response
			if json.Unmarshal(data, &resp) == nil && resp.ID == "v1" {
				responses <- resp
				break
			}
		}
		<-ctx.Done()
	}))
	t.Cleanup(srv.Close)

	client := NewClient(config.HubConfig{
		URL:               "ws" + strings.TrimPrefix(srv.URL, "http"),
		Name:              "verify-agent",
		Token:             "t",
		ReconnectInterval: 50 * time.Millisecond,
	}, map[string]config.Profile{}, config.TtydConfig{}, newTokenDispatcher())
	client.Start()
	t.Cleanup(client.Stop)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	select {
	case resp := <-responses:
		if resp.Error != nil {
			t.Fatalf("verifySessionToken returned error %+v", resp.Error)
		}
		if string(resp.Result) != `{"valid":true}` {
			t.Errorf("result = %s, want {\"valid\":true}", resp.Result)
		}
	case <-ctx.Done():
		t.Fatal("no response to verifySessionToken (method not routed?)")
	}
}
