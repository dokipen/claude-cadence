package rest_test

import (
	"net/http"
	"strings"
	"testing"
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
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("authorized message to unknown session: expected 404, got %d", resp.StatusCode)
	}
}
