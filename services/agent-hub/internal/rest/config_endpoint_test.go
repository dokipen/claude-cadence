package rest_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
)

// registerAgentWithReport connects a simulated agentd that sends the given
// register params and then stays connected.
func registerAgentWithReport(t *testing.T, baseURL, agentToken string, params *hub.RegisterParams) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/ws/agent"
	ctx := context.Background()
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + agentToken}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close(websocket.StatusNormalClosure, "done") })
	req, _ := hub.NewRequest("reg-1", "register", params)
	data, _ := json.Marshal(req)
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatalf("ack: %v", err)
	}
}

func doReq(t *testing.T, method, url, token string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestIntegration_AgentConfigEndpoint(t *testing.T) {
	apiToken, agentToken := "api-tok", "agent-tok"
	h, baseURL := startIntegrationServer(t, testConfig(apiToken, agentToken))

	registerAgentWithReport(t, baseURL, agentToken, &hub.RegisterParams{
		Name:       "cfg-agent",
		Version:    "9.9.9",
		Hostname:   "box",
		OS:         "linux",
		Arch:       "arm64",
		ConfigPath: "/etc/agentd/config.yaml",
		Config: json.RawMessage(`{"hub":{"token":"RAWSECRET1","token_env_var":"HUB_TOKEN_ENV"},
			"profiles":{"p":{"command":"claude --token RAWSECRET2 API_KEY=RAWSECRET3"}}}`),
	})
	registerAgentWithReport(t, baseURL, agentToken, &hub.RegisterParams{Name: "bare-agent"})
	waitForAgent(t, h, "cfg-agent")
	waitForAgent(t, h, "bare-agent")

	// 200 with redacted config.
	code, body := doReq(t, "GET", baseURL+"/api/v1/agents/cfg-agent/config", apiToken)
	if code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	for _, raw := range []string{"RAWSECRET1", "RAWSECRET2", "RAWSECRET3"} {
		if strings.Contains(body, raw) {
			t.Errorf("response leaks %s: %s", raw, body)
		}
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"name": "cfg-agent", "status": "online", "version": "9.9.9", "hostname": "box", "os": "linux", "arch": "arm64", "path": "/etc/agentd/config.yaml"} {
		if got[k] != want {
			t.Errorf("%s = %v, want %s", k, got[k], want)
		}
	}
	if _, ok := got["last_seen"]; !ok {
		t.Error("last_seen missing")
	}
	if !strings.Contains(body, "HUB_TOKEN_ENV") || !strings.Contains(body, "[REDACTED]") {
		t.Errorf("expected env var name and placeholder: %s", body)
	}

	// Never reported config -> 200 with null.
	code, body = doReq(t, "GET", baseURL+"/api/v1/agents/bare-agent/config", apiToken)
	if code != 200 {
		t.Fatalf("bare status %d", code)
	}
	var bare map[string]any
	_ = json.Unmarshal([]byte(body), &bare)
	if v, ok := bare["config"]; !ok || v != nil {
		t.Errorf("config should be null, got %v", bare["config"])
	}

	// 404 unknown.
	if code, _ := doReq(t, "GET", baseURL+"/api/v1/agents/nope/config", apiToken); code != 404 {
		t.Errorf("unknown agent: %d", code)
	}
	// 401 without token.
	if code, _ := doReq(t, "GET", baseURL+"/api/v1/agents/cfg-agent/config", ""); code != 401 {
		t.Errorf("no token: %d", code)
	}
	// Non-GET rejected (PUT is the config write endpoint; see config_write_test.go).
	for _, m := range []string{"POST", "PATCH", "DELETE"} {
		if code, _ := doReq(t, m, baseURL+"/api/v1/agents/cfg-agent/config", apiToken); code != 405 {
			t.Errorf("%s: got %d, want 405", m, code)
		}
	}

	// List / get expose metadata.
	_, body = doReq(t, "GET", baseURL+"/api/v1/agents/cfg-agent", apiToken)
	if !strings.Contains(body, `"version":"9.9.9"`) || !strings.Contains(body, `"hostname":"box"`) {
		t.Errorf("get agent missing metadata: %s", body)
	}
	_, body = doReq(t, "GET", baseURL+"/api/v1/agents", apiToken)
	if !strings.Contains(body, `"arch":"arm64"`) || strings.Contains(body, "RAWSECRET") {
		t.Errorf("list agents: %s", body)
	}
}
