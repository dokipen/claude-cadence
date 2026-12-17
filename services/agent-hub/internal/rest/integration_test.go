package rest_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/config"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/rest"
	sharedrelay "github.com/dokipen/claude-cadence/services/shared/relay"
	"github.com/google/uuid"
)

// testConfig returns a minimal config for integration tests.
func testConfig(apiToken, agentToken string) *config.Config {
	return &config.Config{
		Host: "127.0.0.1",
		Port: 0, // OS-assigned
		Auth: config.AuthConfig{
			Mode:  "token",
			Token: apiToken,
		},
		HubAuth: config.HubAuthConfig{
			Token: agentToken,
		},
		Heartbeat: config.HeartbeatConfig{
			Interval: 30 * time.Second,
			Timeout:  5 * time.Second,
		},
		AgentTTL: 5 * time.Minute,
		RateLimit: config.RateLimitConfig{
			RequestsPerSecond: 100,
			Burst:             200,
		},
	}
}

// startIntegrationServer creates a hub, REST server, starts them, and returns
// the hub, base URL, and cleanup function.
func startIntegrationServer(t *testing.T, cfg *config.Config, opts ...rest.Option) (*hub.Hub, string) {
	t.Helper()

	h := hub.New(cfg.Heartbeat.Interval, cfg.Heartbeat.Timeout, cfg.Heartbeat.KeepaliveInterval, cfg.AgentTTL, 0)
	h.Start()
	t.Cleanup(h.Stop)

	srv := rest.New(h, cfg, opts...)
	go srv.Start()
	t.Cleanup(srv.Stop)

	// Wait for the server to be ready by trying to connect.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		addr := srv.Addr()
		if addr != "127.0.0.1:0" && addr != "" {
			conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
			if err == nil {
				conn.Close()
				return h, "http://" + addr
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("server did not start in time")
	return nil, ""
}

// simulateAgent connects a simulated agentd to the hub via WebSocket.
// It registers, then runs a read loop that echoes responses for all methods.
func simulateAgent(t *testing.T, baseURL, agentToken, name string) {
	t.Helper()

	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/ws/agent"
	ctx := context.Background()

	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + agentToken},
		},
	})
	if err != nil {
		t.Fatalf("dial hub: %v", err)
	}
	t.Cleanup(func() { conn.Close(websocket.StatusNormalClosure, "test done") })

	// Send register message.
	regReq, _ := hub.NewRequest("reg-1", "register", &hub.RegisterParams{
		Name: name,
		Profiles: map[string]hub.ProfileInfo{
			"default": {Description: "test profile", Repo: "https://github.com/test/repo"},
		},
	})
	data, _ := json.Marshal(regReq)
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write register: %v", err)
	}

	// Read register ack.
	_, _, err = conn.Read(ctx)
	if err != nil {
		t.Fatalf("read register ack: %v", err)
	}

	// Echo loop: respond to hub requests.
	go func() {
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var req hub.Request
			json.Unmarshal(data, &req)

			var resp *hub.Response
			if req.Method == "ping" {
				resp, _ = hub.NewResponse(req.ID, map[string]bool{"pong": true})
			} else {
				// Echo the method name back as the result.
				resp, _ = hub.NewResponse(req.ID, map[string]string{"echo": req.Method})
			}
			respData, _ := json.Marshal(resp)
			conn.Write(context.Background(), websocket.MessageText, respData)
		}
	}()
}

// waitForAgent polls until the named agent appears in the hub.
func waitForAgent(t *testing.T, h *hub.Hub, name string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := h.Get(name); ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("agent %q did not register in time", name)
}

func TestIntegration_AgentRegistrationAndRPC(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	h, baseURL := startIntegrationServer(t, cfg)
	simulateAgent(t, baseURL, agentToken, "test-agent")
	waitForAgent(t, h, "test-agent")

	// List agents via REST API.
	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("list agents: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var body map[string][]json.RawMessage
	json.NewDecoder(resp.Body).Decode(&body)
	if len(body["agents"]) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(body["agents"]))
	}

	// Get agent details.
	req, _ = http.NewRequest("GET", baseURL+"/api/v1/agents/test-agent", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("get agent: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var agentInfo map[string]any
	json.NewDecoder(resp.Body).Decode(&agentInfo)
	if agentInfo["name"] != "test-agent" {
		t.Errorf("expected name test-agent, got %v", agentInfo["name"])
	}
	if agentInfo["status"] != "online" {
		t.Errorf("expected status online, got %v", agentInfo["status"])
	}

	// Verify profile repo field is exposed in the REST response.
	profiles, ok := agentInfo["profiles"].(map[string]any)
	if !ok {
		t.Fatal("expected profiles map in agent response")
	}
	defaultProfile, ok := profiles["default"].(map[string]any)
	if !ok {
		t.Fatal("expected default profile in profiles map")
	}
	if defaultProfile["repo"] != "https://github.com/test/repo" {
		t.Errorf("expected repo https://github.com/test/repo, got %v", defaultProfile["repo"])
	}
}

func TestIntegration_RPCCallViaREST(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	h, baseURL := startIntegrationServer(t, cfg)
	simulateAgent(t, baseURL, agentToken, "test-agent")
	waitForAgent(t, h, "test-agent")

	// Call listSessions via REST — should get echoed response from simulated agent.
	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents/test-agent/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, body)
	}

	var result map[string]string
	json.NewDecoder(resp.Body).Decode(&result)
	if result["echo"] != "listSessions" {
		t.Errorf("expected echo=listSessions, got %v", result)
	}
}

func TestIntegration_AuthRequired(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	_, baseURL := startIntegrationServer(t, cfg)

	// Request without token should be rejected.
	resp, err := http.Get(baseURL + "/api/v1/agents")
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", resp.StatusCode)
	}

	// Request with wrong token should be rejected.
	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents", nil)
	req.Header.Set("Authorization", "Bearer wrong-token")

	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", resp.StatusCode)
	}
}

func TestIntegration_AgentNotFound(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	_, baseURL := startIntegrationServer(t, cfg)

	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents/nonexistent", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404, got %d", resp.StatusCode)
	}
}

func TestIntegration_RateLimiting(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)
	// Very low rate limit for testing.
	cfg.RateLimit.RequestsPerSecond = 1
	cfg.RateLimit.Burst = 3

	_, baseURL := startIntegrationServer(t, cfg)

	// Wait a moment for the startup probe requests to clear.
	time.Sleep(100 * time.Millisecond)

	// Send many rapid requests to exceed the burst limit.
	var rateLimited bool
	for i := 0; i < 20; i++ {
		req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents", nil)
		req.Header.Set("Authorization", "Bearer "+apiToken)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		resp.Body.Close()

		if resp.StatusCode == http.StatusTooManyRequests {
			rateLimited = true
			break
		}
	}

	if !rateLimited {
		t.Error("expected rate limiting to kick in after burst")
	}
}

func TestIntegration_MetricsEndpoint(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	_, baseURL := startIntegrationServer(t, cfg)

	// Metrics endpoint should require auth.
	resp, err := http.Get(baseURL + "/debug/vars")
	if err != nil {
		t.Fatalf("metrics request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", resp.StatusCode)
	}

	// With auth, should return metrics.
	req, _ := http.NewRequest("GET", baseURL+"/debug/vars", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("metrics request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var vars map[string]any
	json.NewDecoder(resp.Body).Decode(&vars)

	// Check that our custom metrics exist.
	for _, key := range []string{"connected_agents", "online_agents", "active_terminal_sessions", "requests_total"} {
		if _, ok := vars[key]; !ok {
			t.Errorf("expected metric %q in /debug/vars", key)
		}
	}
}

func TestIntegration_GracefulShutdown(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	// Don't use startIntegrationServer to avoid double-stop via t.Cleanup.
	h := hub.New(cfg.Heartbeat.Interval, cfg.Heartbeat.Timeout, cfg.Heartbeat.KeepaliveInterval, cfg.AgentTTL, 0)
	h.Start()

	srv := rest.New(h, cfg)
	go srv.Start()

	// Wait for server readiness.
	deadline := time.Now().Add(2 * time.Second)
	var baseURL string
	for time.Now().Before(deadline) {
		addr := srv.Addr()
		if addr != "127.0.0.1:0" && addr != "" {
			conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
			if err == nil {
				conn.Close()
				baseURL = "http://" + addr
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if baseURL == "" {
		t.Fatal("server did not start in time")
	}

	simulateAgent(t, baseURL, agentToken, "shutdown-agent")
	waitForAgent(t, h, "shutdown-agent")

	if h.AgentCount() != 1 {
		t.Fatalf("expected 1 agent, got %d", h.AgentCount())
	}

	// Stop (simulating SIGTERM) — HTTP first, then hub.
	srv.Stop()
	h.Stop()

	if h.AgentCount() != 0 {
		t.Errorf("expected 0 agents after stop, got %d", h.AgentCount())
	}
}

func TestIntegration_MultipleAgents(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	h, baseURL := startIntegrationServer(t, cfg)

	for i := 0; i < 3; i++ {
		name := fmt.Sprintf("agent-%d", i)
		simulateAgent(t, baseURL, agentToken, name)
		waitForAgent(t, h, name)
	}

	// List all agents.
	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("list agents: %v", err)
	}
	defer resp.Body.Close()

	var body map[string][]json.RawMessage
	json.NewDecoder(resp.Body).Decode(&body)
	if len(body["agents"]) != 3 {
		t.Fatalf("expected 3 agents, got %d", len(body["agents"]))
	}
}

func TestIntegration_RejectLoopbackAdvertiseAddress(t *testing.T) {
	apiToken := "api-tok"
	agentToken := "agent-tok"
	cfg := testConfig(apiToken, agentToken)

	_, baseURL := startIntegrationServer(t, cfg)

	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/ws/agent"
	ctx := context.Background()

	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + agentToken},
		},
	})
	if err != nil {
		t.Fatalf("dial hub: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "test done")

	// Send a register message with a loopback advertise address.
	regReq, _ := hub.NewRequest("reg-bad", "register", &hub.RegisterParams{
		Name: "bad-agent",
		Ttyd: hub.TtydInfo{AdvertiseAddress: "127.0.0.1", BasePort: 7681},
	})
	data, _ := json.Marshal(regReq)
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write register: %v", err)
	}

	// The hub should close the connection — any read must return an error.
	_, _, readErr := conn.Read(ctx)
	if readErr == nil {
		t.Fatal("expected connection to be closed after loopback address rejection, but read succeeded")
	}

	// Verify the agent did NOT end up in the hub's agent list.
	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("list agents: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from /agents, got %d", resp.StatusCode)
	}

	var body map[string][]json.RawMessage
	json.NewDecoder(resp.Body).Decode(&body)
	if len(body["agents"]) != 0 {
		t.Fatalf("expected 0 agents after loopback rejection, got %d", len(body["agents"]))
	}
}

// simulateAgentWithDelay connects a simulated agentd that adds a controlled
// delay to listSessions responses. It increments/decrements the provided
// atomic counter to track concurrency, recording the observed peak in peak.
func simulateAgentWithDelay(t *testing.T, baseURL, agentToken, name string, inflight *int64, peak *int64, delay time.Duration) {
	t.Helper()

	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/ws/agent"
	ctx := context.Background()

	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + agentToken},
		},
	})
	if err != nil {
		t.Errorf("dial hub (%s): %v", name, err)
		return
	}
	t.Cleanup(func() { conn.Close(websocket.StatusNormalClosure, "test done") })

	// Send register message.
	regReq, _ := hub.NewRequest("reg-1", "register", &hub.RegisterParams{
		Name: name,
		Profiles: map[string]hub.ProfileInfo{
			"default": {Description: "test profile", Repo: "https://github.com/test/repo"},
		},
	})
	data, _ := json.Marshal(regReq)
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Errorf("write register (%s): %v", name, err)
		return
	}

	// Read register ack.
	if _, _, err = conn.Read(ctx); err != nil {
		t.Errorf("read register ack (%s): %v", name, err)
		return
	}

	// Echo loop with delay for listSessions.
	go func() {
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var req hub.Request
			json.Unmarshal(data, &req)

			var resp *hub.Response
			if req.Method == "listSessions" {
				// Track concurrency.
				cur := atomic.AddInt64(inflight, 1)
				// Record peak using a CAS loop.
				for {
					old := atomic.LoadInt64(peak)
					if cur <= old {
						break
					}
					if atomic.CompareAndSwapInt64(peak, old, cur) {
						break
					}
				}
				time.Sleep(delay)
				atomic.AddInt64(inflight, -1)
				// Return a well-formed sessions response so the handler appends this agent.
				resp, _ = hub.NewResponse(req.ID, map[string]any{"sessions": []any{}})
			} else if req.Method == "ping" {
				resp, _ = hub.NewResponse(req.ID, map[string]bool{"pong": true})
			} else {
				resp, _ = hub.NewResponse(req.ID, map[string]string{"echo": req.Method})
			}
			respData, _ := json.Marshal(resp)
			conn.Write(context.Background(), websocket.MessageText, respData)
		}
	}()
}

func TestIntegration_ListAllSessionsConcurrencyCap(t *testing.T) {
	const numAgents = 24
	maxFanOut := rest.MaxAgentFanOut

	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	h, baseURL := startIntegrationServer(t, cfg)

	var inflight, peak int64

	for i := 0; i < numAgents; i++ {
		name := fmt.Sprintf("fanout-agent-%d", i)
		simulateAgentWithDelay(t, baseURL, agentToken, name, &inflight, &peak, 150*time.Millisecond)
		waitForAgent(t, h, name)
	}

	req, _ := http.NewRequest("GET", baseURL+"/api/v1/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("list all sessions: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, body)
	}

	var result struct {
		Agents []json.RawMessage `json:"agents"`
	}
	json.NewDecoder(resp.Body).Decode(&result)

	// All agents should have responded (none timed out with a 150ms delay and 5s timeout).
	if len(result.Agents) != numAgents {
		t.Errorf("expected sessions from all %d agents, got %d", numAgents, len(result.Agents))
	}

	// Peak in-flight RPCs must never have exceeded the semaphore cap.
	if peak > int64(maxFanOut) {
		t.Errorf("peak concurrent listSessions RPCs = %d, want <= %d", peak, maxFanOut)
	}
}

func TestIntegration_RateLimiting_WSAgent(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)
	// Very low rate limit so burst is exhausted quickly.
	cfg.RateLimit.RequestsPerSecond = 1
	cfg.RateLimit.Burst = 2

	_, baseURL := startIntegrationServer(t, cfg)

	// Brief pause so token-bucket refills to its initial burst capacity after
	// any internal server setup requests (none fire against rate-limited paths,
	// but the pause keeps the timing consistent with other rate limit tests).
	time.Sleep(100 * time.Millisecond)

	// Send 20 rapid HTTP requests to /ws/agent with WebSocket upgrade headers.
	// With Burst=2, the token bucket allows 2 requests before returning 429;
	// the 3rd request and beyond should be rejected. We fire 20 to be safe.
	// The rate limiter fires before any WebSocket upgrade occurs.
	client := &http.Client{
		// Do not follow redirects; we want the raw status code.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	var rateLimited bool
	for i := 0; i < 20; i++ {
		req, _ := http.NewRequest("GET", baseURL+"/ws/agent", nil)
		req.Header.Set("Authorization", "Bearer "+agentToken)
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		req.Header.Set("Sec-WebSocket-Version", "13")

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		resp.Body.Close()

		if resp.StatusCode == http.StatusTooManyRequests {
			rateLimited = true
			break
		}
	}

	if !rateLimited {
		t.Error("expected /ws/agent to be rate limited after burst exhausted, but no 429 was returned")
	}
}

func TestIntegration_RateLimiting_WSTerminal(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)
	// Very low rate limit so burst is exhausted quickly.
	cfg.RateLimit.RequestsPerSecond = 1
	cfg.RateLimit.Burst = 2

	_, baseURL := startIntegrationServer(t, cfg)

	// Brief pause for token-bucket consistency (mirrors WSAgent test above).
	time.Sleep(100 * time.Millisecond)

	// Send 20 rapid HTTP requests to /ws/terminal/<session-id> with WebSocket
	// upgrade headers. /ws/terminal/ routes through apiHandler which wraps
	// rateLimiter, so the rate limiter fires before any WebSocket upgrade.
	// With Burst=2, the 3rd request should return 429.
	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	var rateLimited bool
	for i := 0; i < 20; i++ {
		req, _ := http.NewRequest("GET", baseURL+"/ws/terminal/test-agent/session-id", nil)
		req.Header.Set("Authorization", "Bearer "+apiToken)
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		req.Header.Set("Sec-WebSocket-Version", "13")

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		resp.Body.Close()

		if resp.StatusCode == http.StatusTooManyRequests {
			rateLimited = true
			break
		}
	}

	if !rateLimited {
		t.Error("expected /ws/terminal/ to be rate limited after burst exhausted, but no 429 was returned")
	}
}

func TestIntegration_OversizedBody(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	h, baseURL := startIntegrationServer(t, cfg)
	simulateAgent(t, baseURL, agentToken, "test-agent")
	waitForAgent(t, h, "test-agent")

	// handleCreateSession caps the body at rest.MaxSessionRequestBodySize,
	// tighter than the global REST limit. Build a body that exceeds it by 1 byte.
	oversizedBody := strings.NewReader(strings.Repeat("x", rest.MaxSessionRequestBodySize+1))

	req, _ := http.NewRequest("POST", baseURL+"/api/v1/agents/test-agent/sessions", oversizedBody)
	req.Header.Set("Authorization", "Bearer "+apiToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 413, got %d: %s", resp.StatusCode, body)
	}
}

// simulateAgentWithProfiles connects a simulated agentd to the hub and
// registers with the provided profiles map.
func simulateAgentWithProfiles(t *testing.T, baseURL, agentToken, name string, profiles map[string]hub.ProfileInfo) {
	t.Helper()

	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/ws/agent"
	ctx := context.Background()

	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + agentToken},
		},
	})
	if err != nil {
		t.Fatalf("dial hub: %v", err)
	}
	t.Cleanup(func() { conn.Close(websocket.StatusNormalClosure, "test done") })

	regReq, _ := hub.NewRequest("reg-1", "register", &hub.RegisterParams{
		Name:     name,
		Profiles: profiles,
	})
	data, _ := json.Marshal(regReq)
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write register: %v", err)
	}

	// Read register ack.
	_, _, err = conn.Read(ctx)
	if err != nil {
		t.Fatalf("read register ack: %v", err)
	}

	// Echo loop.
	go func() {
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var req hub.Request
			json.Unmarshal(data, &req)
			var resp *hub.Response
			if req.Method == "ping" {
				resp, _ = hub.NewResponse(req.ID, map[string]bool{"pong": true})
			} else {
				resp, _ = hub.NewResponse(req.ID, map[string]string{"echo": req.Method})
			}
			respData, _ := json.Marshal(resp)
			conn.Write(context.Background(), websocket.MessageText, respData)
		}
	}()
}

// TestIntegration_ListAgents_NoRepoFilter checks that GET /api/v1/agents with
// no ?repo= query param returns all profiles unfiltered.
func TestIntegration_ListAgents_NoRepoFilter(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	h, baseURL := startIntegrationServer(t, cfg)

	profiles := map[string]hub.ProfileInfo{
		"project-a": {Description: "profile for project a", Repo: "https://github.com/owner/repo-a"},
		"project-b": {Description: "profile for project b", Repo: "https://github.com/owner/repo-b"},
		"generic":   {Description: "generic profile", Repo: ""},
	}
	simulateAgentWithProfiles(t, baseURL, agentToken, "filter-agent", profiles)
	waitForAgent(t, h, "filter-agent")

	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("list agents: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var body struct {
		Agents []struct {
			Name     string                     `json:"name"`
			Profiles map[string]json.RawMessage `json:"profiles"`
		} `json:"agents"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(body.Agents))
	}
	agent := body.Agents[0]
	if len(agent.Profiles) != 3 {
		t.Errorf("expected all 3 profiles without ?repo= filter, got %d", len(agent.Profiles))
	}
	for _, name := range []string{"project-a", "project-b", "generic"} {
		if _, ok := agent.Profiles[name]; !ok {
			t.Errorf("expected profile %q to be present", name)
		}
	}
}

// TestIntegration_ListAgents_RepoFilter checks that GET /api/v1/agents?repo=<url>
// returns only profiles matching that repo (plus generic profiles with empty Repo).
func TestIntegration_ListAgents_RepoFilter(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	h, baseURL := startIntegrationServer(t, cfg)

	profiles := map[string]hub.ProfileInfo{
		"match":   {Description: "matches target repo", Repo: "https://github.com/owner/target"},
		"nomatch": {Description: "different repo", Repo: "https://github.com/owner/other"},
		"generic": {Description: "generic profile", Repo: ""},
	}
	simulateAgentWithProfiles(t, baseURL, agentToken, "filter-agent", profiles)
	waitForAgent(t, h, "filter-agent")

	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents?repo=https://github.com/owner/target", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("list agents: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var body struct {
		Agents []struct {
			Name     string                     `json:"name"`
			Profiles map[string]json.RawMessage `json:"profiles"`
		} `json:"agents"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(body.Agents))
	}
	agent := body.Agents[0]

	if _, ok := agent.Profiles["match"]; !ok {
		t.Error("expected 'match' profile to be present")
	}
	if _, ok := agent.Profiles["generic"]; !ok {
		t.Error("expected 'generic' profile (empty Repo) to be present")
	}
	if _, ok := agent.Profiles["nomatch"]; ok {
		t.Error("expected 'nomatch' profile to be excluded")
	}
}

// TestIntegration_GetAgent_RepoFilter checks that GET /api/v1/agents/{name}?repo=<url>
// returns only profiles matching the given repo for the single agent.
func TestIntegration_GetAgent_RepoFilter(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	h, baseURL := startIntegrationServer(t, cfg)

	profiles := map[string]hub.ProfileInfo{
		"match":   {Description: "matches target repo", Repo: "https://github.com/owner/target"},
		"nomatch": {Description: "different repo", Repo: "https://github.com/owner/other"},
		"generic": {Description: "generic profile", Repo: ""},
	}
	simulateAgentWithProfiles(t, baseURL, agentToken, "filter-agent", profiles)
	waitForAgent(t, h, "filter-agent")

	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents/filter-agent?repo=https://github.com/owner/target", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("get agent: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var body struct {
		Name     string                     `json:"name"`
		Profiles map[string]json.RawMessage `json:"profiles"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Name != "filter-agent" {
		t.Errorf("expected name filter-agent, got %q", body.Name)
	}
	if _, ok := body.Profiles["match"]; !ok {
		t.Error("expected 'match' profile to be present")
	}
	if _, ok := body.Profiles["generic"]; !ok {
		t.Error("expected 'generic' profile (empty Repo) to be present")
	}
	if _, ok := body.Profiles["nomatch"]; ok {
		t.Error("expected 'nomatch' profile to be excluded")
	}
}

// TestIntegration_ListAgents_RepoFilter_NoMatch checks that when ?repo= matches
// no profiles, the agent is still returned with an empty profiles map.
func TestIntegration_ListAgents_RepoFilter_NoMatch(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	h, baseURL := startIntegrationServer(t, cfg)

	// Agent has only a repo-specific profile; no generic profiles.
	profiles := map[string]hub.ProfileInfo{
		"specific": {Description: "specific to a different repo", Repo: "https://github.com/owner/other"},
	}
	simulateAgentWithProfiles(t, baseURL, agentToken, "filter-agent", profiles)
	waitForAgent(t, h, "filter-agent")

	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents?repo=https://github.com/owner/target", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("list agents: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var body struct {
		Agents []struct {
			Name     string                     `json:"name"`
			Profiles map[string]json.RawMessage `json:"profiles"`
		} `json:"agents"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// The agent should still be present (filterAgentsByRepo keeps all agents).
	if len(body.Agents) != 1 {
		t.Fatalf("expected 1 agent (with empty profiles), got %d", len(body.Agents))
	}
	agent := body.Agents[0]
	if agent.Name != "filter-agent" {
		t.Errorf("expected agent name filter-agent, got %q", agent.Name)
	}
	if len(agent.Profiles) != 0 {
		t.Errorf("expected empty profiles map when no profiles match, got %d", len(agent.Profiles))
	}
}

// TestIntegration_ListAgents_WhitespaceRepoParam checks that a ?repo= param
// containing only whitespace is treated as absent (no filtering applied).
func TestIntegration_ListAgents_WhitespaceRepoParam(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	h, baseURL := startIntegrationServer(t, cfg)

	profiles := map[string]hub.ProfileInfo{
		"project-a": {Description: "profile for project a", Repo: "https://github.com/owner/repo-a"},
		"project-b": {Description: "profile for project b", Repo: "https://github.com/owner/repo-b"},
	}
	simulateAgentWithProfiles(t, baseURL, agentToken, "filter-agent", profiles)
	waitForAgent(t, h, "filter-agent")

	// URL-encode a whitespace-only repo param ("   " → "%20%20%20").
	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents?repo=%20%20%20", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("list agents: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var body struct {
		Agents []struct {
			Name     string                     `json:"name"`
			Profiles map[string]json.RawMessage `json:"profiles"`
		} `json:"agents"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(body.Agents))
	}
	// Whitespace-only param is treated as absent → both profiles returned.
	if len(body.Agents[0].Profiles) != 2 {
		t.Errorf("expected both profiles when repo param is whitespace-only, got %d", len(body.Agents[0].Profiles))
	}
}

func TestIntegration_RejectInvalidProfileType(t *testing.T) {
	apiToken := "api-tok"
	agentToken := "agent-tok"
	cfg := testConfig(apiToken, agentToken)

	_, baseURL := startIntegrationServer(t, cfg)

	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/ws/agent"
	ctx := context.Background()

	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + agentToken},
		},
	})
	if err != nil {
		t.Fatalf("dial hub: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "test done")

	// Send a register message with an invalid profile type.
	regReq, _ := hub.NewRequest("reg-bad", "register", &hub.RegisterParams{
		Name: "bad-agent",
		Profiles: map[string]hub.ProfileInfo{
			"default": {Description: "test profile", Type: "invalid-type"},
		},
	})
	data, _ := json.Marshal(regReq)
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write register: %v", err)
	}

	// The hub should close the connection — any read must return an error.
	_, _, readErr := conn.Read(ctx)
	if readErr == nil {
		t.Fatal("expected connection to be closed after invalid profile type rejection, but read succeeded")
	}

	// Verify the agent did NOT end up in the hub's agent list.
	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("list agents: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from /agents, got %d", resp.StatusCode)
	}

	var agentsBody map[string][]json.RawMessage
	json.NewDecoder(resp.Body).Decode(&agentsBody)
	if len(agentsBody["agents"]) != 0 {
		t.Fatalf("expected 0 agents after invalid type rejection, got %d", len(agentsBody["agents"]))
	}
}

// simulateAgentWithLargeListSessions connects a fake agent whose listSessions
// reply is a JSON document of roughly payloadSize bytes. It returns the agent
// connection so the test can also push relay frames through it.
func simulateAgentWithLargeListSessions(t *testing.T, baseURL, agentToken, name string, payloadSize int) *websocket.Conn {
	t.Helper()

	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/ws/agent"
	ctx := context.Background()

	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + agentToken},
		},
	})
	if err != nil {
		t.Fatalf("dial hub: %v", err)
	}
	t.Cleanup(func() { conn.Close(websocket.StatusNormalClosure, "test done") })

	regReq, _ := hub.NewRequest("reg-1", "register", &hub.RegisterParams{
		Name: name,
		Profiles: map[string]hub.ProfileInfo{
			"default": {Description: "test profile", Repo: "https://github.com/test/repo"},
		},
	})
	data, _ := json.Marshal(regReq)
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write register: %v", err)
	}

	_, ack, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read register ack: %v", err)
	}
	var ackResp struct {
		Result hub.RegisterResult `json:"result"`
	}
	if err := json.Unmarshal(ack, &ackResp); err != nil {
		t.Fatalf("unmarshal register ack: %v", err)
	}
	if ackResp.Result.MaxMessageBytes != hub.AgentMaxMessageSize {
		t.Fatalf("register ack max_message_bytes = %d, want %d", ackResp.Result.MaxMessageBytes, hub.AgentMaxMessageSize)
	}

	// Pre-build the oversized listSessions result: a sessions array whose
	// single entry carries a prompt_context blob of the requested size.
	padding := strings.Repeat("x", payloadSize)
	largeResult, _ := json.Marshal(map[string]any{
		"sessions": []map[string]any{{
			"id":             "sess-1",
			"prompt_context": padding,
		}},
	})

	go func() {
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var req hub.Request
			json.Unmarshal(data, &req)

			var respData []byte
			switch req.Method {
			case "listSessions":
				resp := &hub.Response{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(largeResult)}
				respData, _ = json.Marshal(resp)
			case "ping":
				resp, _ := hub.NewResponse(req.ID, map[string]bool{"pong": true})
				respData, _ = json.Marshal(resp)
			default:
				resp, _ := hub.NewResponse(req.ID, map[string]string{"echo": req.Method})
				respData, _ = json.Marshal(resp)
			}
			conn.Write(context.Background(), websocket.MessageText, respData)
		}
	}()

	return conn
}

// TestIntegration_MultiMiBListSessionsKeepsAgentOnline verifies Layer 1 of
// issue #685: a multi-MiB listSessions reply (well above the old 512 KiB RPC
// cap, well below the 16 MiB read backstop) is delivered to the REST caller
// unchanged, and the agent is neither closed nor marked offline. A terminal
// relay registered before the call must still be open and deliverable
// afterwards — previously the oversized-frame path closed every relay.
func TestIntegration_MultiMiBListSessionsKeepsAgentOnline(t *testing.T) {
	const payloadSize = 3 << 20 // 3 MiB
	if payloadSize >= sharedrelay.AgentMaxMessageSize {
		t.Fatalf("test setup: payload %d must be under the backstop %d", payloadSize, sharedrelay.AgentMaxMessageSize)
	}

	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)

	h, baseURL := startIntegrationServer(t, cfg)
	agentConn := simulateAgentWithLargeListSessions(t, baseURL, agentToken, "fat-agent", payloadSize)
	waitForAgent(t, h, "fat-agent")

	agent, ok := h.Get("fat-agent")
	if !ok {
		t.Fatal("agent not found after registration")
	}

	// Open a terminal relay so we can prove terminals survive the large RPC.
	sessionID := uuid.New()
	relayCh, cleanup, err := h.OpenTerminalRelay(context.Background(), "fat-agent", sessionID)
	if err != nil {
		t.Fatalf("OpenTerminalRelay: %v", err)
	}
	defer cleanup()

	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents/fat-agent/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %.200s", resp.StatusCode, body)
	}
	if len(body) < payloadSize {
		t.Fatalf("expected passthrough body of at least %d bytes, got %d", payloadSize, len(body))
	}
	var result struct {
		Sessions []struct {
			ID            string `json:"id"`
			PromptContext string `json:"prompt_context"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("unmarshal passthrough body: %v", err)
	}
	if len(result.Sessions) != 1 || result.Sessions[0].ID != "sess-1" || len(result.Sessions[0].PromptContext) != payloadSize {
		t.Fatalf("passthrough body altered: sessions=%d", len(result.Sessions))
	}

	// The agent must still be online; poll briefly so a delayed offline
	// transition (close handshake) cannot slip past the check.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if agent.Status() != hub.StatusOnline {
			t.Fatalf("agent went offline after multi-MiB listSessions reply (status=%s)", agent.Status())
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The relay channel must still be registered and open: push a frame
	// through the agent connection and expect it on the channel.
	select {
	case _, open := <-relayCh:
		if !open {
			t.Fatal("terminal relay channel was closed by the large listSessions reply")
		}
		t.Fatal("unexpected frame on relay channel before any was sent")
	default:
	}
	frame := hub.EncodeTerminalFrame(sessionID, []byte("0hello"))
	if err := agentConn.Write(context.Background(), websocket.MessageBinary, frame); err != nil {
		t.Fatalf("write relay frame after large reply — agent connection closed: %v", err)
	}
	select {
	case payload, open := <-relayCh:
		if !open {
			t.Fatal("terminal relay channel closed after large listSessions reply")
		}
		if string(payload) != "0hello" {
			t.Errorf("relay payload = %q, want %q", payload, "0hello")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for relay frame after large listSessions reply")
	}
}

// /agents reports each profile's harness as agentd sent it (#869), omits it
// when agentd sent none (an older agentd), and drops an invalid one without
// refusing the agent.
func TestIntegration_ProfileHarnessExposed(t *testing.T) {
	apiToken := "test-api-token"
	agentToken := "test-agent-token"
	cfg := testConfig(apiToken, agentToken)
	h, baseURL := startIntegrationServer(t, cfg)

	simulateAgentWithProfiles(t, baseURL, agentToken, "harness-agent", map[string]hub.ProfileInfo{
		"agy-agent": {Description: "agy", Repo: "https://github.com/test/repo", Harness: "agy"},
		"old":       {Description: "older agentd", Repo: "https://github.com/test/repo"},
		"bad":       {Description: "bad", Repo: "https://github.com/test/repo", Harness: "Not A Harness"},
	})
	waitForAgent(t, h, "harness-agent")

	req, _ := http.NewRequest("GET", baseURL+"/api/v1/agents", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("list agents: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		Agents []struct {
			Name     string                    `json:"name"`
			Profiles map[string]map[string]any `json:"profiles"`
		} `json:"agents"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Agents) != 1 {
		t.Fatalf("got %d agents, want 1", len(body.Agents))
	}
	p := body.Agents[0].Profiles
	if got := p["agy-agent"]["harness"]; got != "agy" {
		t.Errorf("agy-agent harness = %v, want agy", got)
	}
	for _, name := range []string{"old", "bad"} {
		if v, ok := p[name]["harness"]; ok {
			t.Errorf("%s: harness = %v, want omitted", name, v)
		}
	}
}
