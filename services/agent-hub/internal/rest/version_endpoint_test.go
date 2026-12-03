package rest_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/rest"
)

func TestIntegration_VersionEndpoint_NoAuth(t *testing.T) {
	apiToken, agentToken := "api-tok", "agent-tok"
	_, baseURL := startIntegrationServer(t, testConfig(apiToken, agentToken), rest.WithVersion("abc1234"))

	// Auth mode is "token", but /api/v1/version needs no token.
	code, body := doReq(t, "GET", baseURL+"/api/v1/version", "")
	if code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	var got struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	if got.Version != "abc1234" {
		t.Errorf("version = %q, want abc1234", got.Version)
	}

	// The rest of the API stays protected.
	if code, _ := doReq(t, "GET", baseURL+"/api/v1/agents", ""); code != 401 {
		t.Errorf("/api/v1/agents without token: status %d, want 401", code)
	}
	// Only GET is public: other methods fall through to the token-protected subtree.
	if code, _ := doReq(t, "POST", baseURL+"/api/v1/version", ""); code != 401 {
		t.Errorf("POST /api/v1/version without token: status %d, want 401", code)
	}
	// Sub-paths are not covered by the public pattern either.
	if code, _ := doReq(t, "GET", baseURL+"/api/v1/version/x", ""); code != 401 {
		t.Errorf("GET /api/v1/version/x without token: status %d, want 401", code)
	}

	resp, err := http.Get(baseURL + "/api/v1/version")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
}

func TestIntegration_VersionEndpoint_DefaultsToDev(t *testing.T) {
	_, baseURL := startIntegrationServer(t, testConfig("api-tok", "agent-tok"))
	code, body := doReq(t, "GET", baseURL+"/api/v1/version", "")
	if code != 200 || body != `{"version":"dev"}` {
		t.Fatalf("got %d %q, want 200 {\"version\":\"dev\"}", code, body)
	}
}

func TestIntegration_AgentsReportVersion(t *testing.T) {
	apiToken, agentToken := "api-tok", "agent-tok"
	h, baseURL := startIntegrationServer(t, testConfig(apiToken, agentToken))
	registerAgentWithReport(t, baseURL, agentToken, &hub.RegisterParams{Name: "v-agent", Version: "def5678"})
	waitForAgent(t, h, "v-agent")

	code, body := doReq(t, "GET", baseURL+"/api/v1/agents", apiToken)
	if code != 200 {
		t.Fatalf("list status %d: %s", code, body)
	}
	var list struct {
		Agents []struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"agents"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(list.Agents) != 1 || list.Agents[0].Version != "def5678" {
		t.Errorf("agents = %+v, want v-agent with version def5678", list.Agents)
	}

	code, body = doReq(t, "GET", baseURL+"/api/v1/agents/v-agent", apiToken)
	var one struct {
		Version string `json:"version"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &one) != nil || one.Version != "def5678" {
		t.Errorf("get agent: %d %s, want version def5678", code, body)
	}
}

func TestIntegration_VersionEndpoint_CommitTime(t *testing.T) {
	_, baseURL := startIntegrationServer(t, testConfig("api-tok", "agent-tok"),
		rest.WithVersion("abc1234"), rest.WithCommitTime("2026-12-03T07:27:20-05:00"))
	code, body := doReq(t, "GET", baseURL+"/api/v1/version", "")
	want := `{"commit_time":"2026-12-03T12:27:20Z","version":"abc1234"}`
	if code != 200 || body != want {
		t.Fatalf("got %d %q, want 200 %q", code, body, want)
	}
}

func TestIntegration_VersionEndpoint_InvalidCommitTimeOmitted(t *testing.T) {
	_, baseURL := startIntegrationServer(t, testConfig("api-tok", "agent-tok"),
		rest.WithVersion("abc1234"), rest.WithCommitTime("not-a-time"))
	code, body := doReq(t, "GET", baseURL+"/api/v1/version", "")
	if code != 200 || body != `{"version":"abc1234"}` {
		t.Fatalf("got %d %q, want 200 {\"version\":\"abc1234\"}", code, body)
	}
}

func TestIntegration_AgentsReportCommitTime(t *testing.T) {
	apiToken, agentToken := "api-tok", "agent-tok"
	h, baseURL := startIntegrationServer(t, testConfig(apiToken, agentToken))
	registerAgentWithReport(t, baseURL, agentToken, &hub.RegisterParams{
		Name: "t-agent", Version: "def5678", CommitTime: "2026-12-02T15:10:00-05:00",
	})
	registerAgentWithReport(t, baseURL, agentToken, &hub.RegisterParams{
		Name: "junk-agent", Version: "def5678", CommitTime: "yesterday",
	})
	waitForAgent(t, h, "t-agent")
	waitForAgent(t, h, "junk-agent")

	code, body := doReq(t, "GET", baseURL+"/api/v1/agents", apiToken)
	if code != 200 {
		t.Fatalf("list status %d: %s", code, body)
	}
	var list struct {
		Agents []struct {
			Name       string `json:"name"`
			CommitTime string `json:"commit_time"`
		} `json:"agents"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	got := map[string]string{}
	for _, a := range list.Agents {
		got[a.Name] = a.CommitTime
	}
	if got["t-agent"] != "2026-12-02T20:10:00Z" {
		t.Errorf("t-agent commit_time = %q, want 2026-12-02T20:10:00Z", got["t-agent"])
	}
	if ct, ok := got["junk-agent"]; !ok || ct != "" {
		t.Errorf("junk-agent commit_time = %q (present %v), want empty", ct, ok)
	}

	code, body = doReq(t, "GET", baseURL+"/api/v1/agents/t-agent", apiToken)
	var one struct {
		CommitTime string `json:"commit_time"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &one) != nil || one.CommitTime != "2026-12-02T20:10:00Z" {
		t.Errorf("get agent: %d %s, want commit_time 2026-12-02T20:10:00Z", code, body)
	}

	code, body = doReq(t, "GET", baseURL+"/api/v1/agents/t-agent/config", apiToken)
	if code != 200 || json.Unmarshal([]byte(body), &one) != nil || one.CommitTime != "2026-12-02T20:10:00Z" {
		t.Errorf("get agent config: %d %s, want commit_time 2026-12-02T20:10:00Z", code, body)
	}
}
