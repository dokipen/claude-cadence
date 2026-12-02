package rest_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
)

// TestIntegration_AgentMessagingRequiresAuth checks the new endpoints sit
// behind API token auth.
func TestIntegration_AgentMessagingRequiresAuth(t *testing.T) {
	cfg := testConfig("test-api-token", "test-agent-token")
	h, baseURL := startIntegrationServer(t, cfg)
	simulateAgent(t, baseURL, "test-agent-token", "auth-agent")
	waitForAgent(t, h, "auth-agent")

	cases := []struct{ method, path, body string }{
		{"GET", "/api/v1/agent-sessions", ""},
		{"POST", "/api/v1/sessions/s-1/messages", `{"text":"hi"}`},
	}
	for _, c := range cases {
		for _, token := range []string{"", "wrong-token"} {
			req, _ := http.NewRequest(c.method, baseURL+c.path, strings.NewReader(c.body))
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s %s token=%q: expected 401, got %d", c.method, c.path, token, resp.StatusCode)
			}
		}
	}

	// With the right token the routes are reachable.
	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agent-sessions", nil)
	req.Header.Set("Authorization", "Bearer test-api-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("authorized discovery: expected 200, got %d", resp.StatusCode)
	}
	req, _ = http.NewRequest("POST", baseURL+"/api/v1/sessions/s-1/messages", strings.NewReader(`{"text":"hi"}`))
	req.Header.Set("Authorization", "Bearer test-api-token")
	req.Header.Set("X-Agent-Session-Token", sessionToken("s-sender", "auth-agent", "secret"))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp.Body.Close()
	// Past API auth, the hub asks auth-agent (which does not implement
	// verifySessionToken) to verify the sender: anything but 401 means the
	// route was reached.
	if resp.StatusCode == http.StatusUnauthorized {
		t.Errorf("authorized message: got 401")
	}
}

// simulateSessionAgent registers an agent that reports two running agent
// sessions, accepts goodToken as s-sender's session token, and records
// the text of every sendInput call.
func simulateSessionAgent(t *testing.T, baseURL, agentToken, name string) func() []string {
	t.Helper()
	ctx := context.Background()
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/ws/agent"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + agentToken}},
	})
	if err != nil {
		t.Fatalf("dial hub: %v", err)
	}
	t.Cleanup(func() { conn.Close(websocket.StatusNormalClosure, "test done") })

	regReq, _ := hub.NewRequest("reg-1", "register", &hub.RegisterParams{
		Name:     name,
		Profiles: map[string]hub.ProfileInfo{"cadence": {Repo: "https://github.com/o/claude-cadence.git", Type: "agent"}},
	})
	data, _ := json.Marshal(regReq)
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write register: %v", err)
	}
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatalf("read register ack: %v", err)
	}

	var (
		mu    sync.Mutex
		texts []string
	)
	go func() {
		for {
			_, msg, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var req hub.Request
			if err := json.Unmarshal(msg, &req); err != nil {
				t.Errorf("fake agent: bad request %s: %v", msg, err)
				continue
			}
			var result any = map[string]bool{"ok": true}
			switch req.Method {
			case "ping":
				result = map[string]bool{"pong": true}
			case "listSessions":
				result = map[string]any{"sessions": []map[string]any{
					{"id": "s-sender", "name": "x-lead-7", "agent_profile": "cadence", "state": "running"},
					{"id": "s-target", "name": "x-lead-8", "agent_profile": "cadence", "state": "running"},
				}}
			case "verifySessionToken":
				var p struct {
					SessionID   string `json:"session_id"`
					TokenSHA256 string `json:"token_sha256"`
				}
				if err := json.Unmarshal(req.Params, &p); err != nil {
					t.Errorf("fake agent: bad verifySessionToken params %s: %v", req.Params, err)
				}
				result = map[string]bool{"valid": p.SessionID == "s-sender" && p.TokenSHA256 == goodTokenHash}
			case "sendInput":
				var p struct {
					Text string `json:"text"`
				}
				if err := json.Unmarshal(req.Params, &p); err != nil {
					t.Errorf("fake agent: bad sendInput params %s: %v", req.Params, err)
				}
				mu.Lock()
				texts = append(texts, p.Text)
				mu.Unlock()
			}
			resp, _ := hub.NewResponse(req.ID, result)
			out, _ := json.Marshal(resp)
			conn.Write(context.Background(), websocket.MessageText, out)
		}
	}()
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), texts...)
	}
}

// TestIntegration_AgentMessageDelivered sends a message through the real
// server, auth middleware and router.
func TestIntegration_AgentMessageDelivered(t *testing.T) {
	cfg := testConfig("test-api-token", "test-agent-token")
	h, baseURL := startIntegrationServer(t, cfg)
	texts := simulateSessionAgent(t, baseURL, "test-agent-token", "msg-agent")
	waitForAgent(t, h, "msg-agent")

	send := func(sessionToken string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("POST", baseURL+"/api/v1/sessions/s-target/messages",
			strings.NewReader(`{"text":"please rebase"}`))
		req.Header.Set("Authorization", "Bearer test-api-token")
		req.Header.Set("X-Agent-Session-Token", sessionToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		return resp
	}

	// A wrong secret for s-sender is refused and nothing is typed.
	bad := send(sessionToken("s-sender", "msg-agent", "wrong"))
	bad.Body.Close()
	if bad.StatusCode != http.StatusForbidden {
		t.Fatalf("spoofed token: expected 403, got %d", bad.StatusCode)
	}
	if got := texts(); len(got) != 0 {
		t.Fatalf("spoofed message was delivered: %q", got)
	}

	resp := send(goodToken)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", resp.StatusCode)
	}
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["status"] != "delivered" || body["agent_name"] != "msg-agent" {
		t.Errorf("unexpected body %v", body)
	}
	got := texts()
	if len(got) != 2 || got[0] != "[agent message from s-sender] please rebase" || got[1] != "\r" {
		t.Errorf("unexpected sendInput texts %q", got)
	}
}

// sessionToken builds a messaging token in agentd's format.
func sessionToken(id, agent, secret string) string {
	return id + "." + base64.RawURLEncoding.EncodeToString([]byte(agent)) + "." + secret
}

// goodToken is s-sender's token issued by msg-agent; goodTokenHash is its
// SHA-256, as the hub sends it in verifySessionToken.
var (
	goodToken     = sessionToken("s-sender", "msg-agent", "good")
	goodTokenHash = func() string {
		sum := sha256.Sum256([]byte(goodToken))
		return hex.EncodeToString(sum[:])
	}()
)
