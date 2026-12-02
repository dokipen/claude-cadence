package session

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

// captureSessionEnv starts a real PTY session whose command writes
// AGENT_HUB_URL and HUB_API_TOKEN to a file, and returns the file contents.
func captureSessionEnv(t *testing.T, hubAPIURL string, reqEnv map[string]string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "env.out")
	ptyMgr := pty.NewPTYManager(pty.PTYConfig{BufferSize: 65536})
	profiles := map[string]config.Profile{
		"sh": {Type: "shell", Command: `printf 'url=[%s] set=[%s] token=[%s]' "${AGENT_HUB_URL:-}" "${AGENT_HUB_URL+y}" "${HUB_API_TOKEN:-}" > ` + out + `.tmp && mv ` + out + `.tmp ` + out},
	}
	m := NewManager(NewStore(), ptyMgr, nil, nil, profiles, 0)
	m.SetHubAPIURL(hubAPIURL)

	sess, err := m.Create(CreateRequest{AgentProfile: "sh", SessionName: "hub-env", Env: reqEnv})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = ptyMgr.Destroy(sess.ID) })

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(out); err == nil {
			return string(b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("session did not write %s", out)
	return ""
}

func TestCreate_InjectsAgentHubURL(t *testing.T) {
	t.Setenv("AGENT_HUB_URL", "http://inherited.example/api/v1")
	t.Setenv("HUB_API_TOKEN", "")
	got := captureSessionEnv(t, "https://hub.example.com/api/v1", map[string]string{"OTHER": "x"})
	if !strings.Contains(got, "url=[https://hub.example.com/api/v1]") {
		t.Errorf("session env = %q, want AGENT_HUB_URL=https://hub.example.com/api/v1 (overriding inherited value)", got)
	}
	if !strings.Contains(got, "token=[]") {
		t.Errorf("session env = %q, HUB_API_TOKEN must not be injected", got)
	}
}

func TestCreate_NoHubNoAgentHubURL(t *testing.T) {
	// Make sure agentd's own environment does not mask the result.
	t.Setenv("AGENT_HUB_URL", "") // restores the original value on cleanup
	if err := os.Unsetenv("AGENT_HUB_URL"); err != nil {
		t.Fatal(err)
	}
	got := captureSessionEnv(t, "", nil)
	if !strings.Contains(got, "set=[]") {
		t.Errorf("session env = %q, AGENT_HUB_URL must not be set without a hub", got)
	}
}

func TestCreate_AgentHubURLReservedInRequestEnv(t *testing.T) {
	for _, key := range []string{"AGENT_HUB_URL", "AGENTD_SESSION_ID"} {
		t.Run(key, func(t *testing.T) {
			m := newCreateTestManager(map[string]config.Profile{"default": {Command: "true"}})
			m.SetHubAPIURL("https://hub.example.com/api/v1")
			_, err := m.Create(CreateRequest{
				AgentProfile: "default",
				SessionName:  "reserved",
				Env:          map[string]string{key: "http://evil.example/api/v1"},
			})
			var se *Error
			if !errors.As(err, &se) || se.Code != ErrInvalidArgument {
				t.Fatalf("Create with %s in request env = %v, want ErrInvalidArgument", key, err)
			}
			if !strings.Contains(se.Message, key) || !strings.Contains(se.Message, "reserved") {
				t.Errorf("message %q should name %s as reserved", se.Message, key)
			}
		})
	}
}

// Derivation lives in config.HubConfig.ResolveAPIURL; these cases pin the
// values sessions actually receive.
func TestHubAPIURLDerivation(t *testing.T) {
	tests := []struct {
		name    string
		hub     config.HubConfig
		want    string
		wantErr bool
	}{
		{"wss", config.HubConfig{URL: "wss://hub.example.com/ws/agent"}, "https://hub.example.com/api/v1", false},
		{"ws with port", config.HubConfig{URL: "ws://127.0.0.1:4200/ws/agent"}, "http://127.0.0.1:4200/api/v1", false},
		{"https", config.HubConfig{URL: "https://hub.example.com/ws/agent"}, "https://hub.example.com/api/v1", false},
		{"http", config.HubConfig{URL: "http://hub.example.com/ws/agent"}, "http://hub.example.com/api/v1", false},
		{"path prefix kept", config.HubConfig{URL: "wss://hub.example.com/cadence/ws/agent/"}, "https://hub.example.com/cadence/api/v1", false},
		{"no path", config.HubConfig{URL: "wss://hub.example.com"}, "https://hub.example.com/api/v1", false},
		{"credentials and query dropped", config.HubConfig{URL: "wss://user:pw@hub.example.com/ws/agent?token=s#f"}, "https://hub.example.com/api/v1", false},
		{"explicit api_url wins", config.HubConfig{URL: "wss://hub.example.com/ws/agent", APIURL: "https://api.example.com/api/v1/"}, "https://api.example.com/api/v1", false},
		{"bad derived scheme", config.HubConfig{URL: "ftp://hub.example.com/ws/agent"}, "", true},
		{"no host", config.HubConfig{URL: "wss:///ws/agent"}, "", true},
		{"explicit ws scheme rejected", config.HubConfig{URL: "wss://h/ws/agent", APIURL: "wss://h/api/v1"}, "", true},
		{"explicit credentials rejected", config.HubConfig{URL: "wss://h/ws/agent", APIURL: "https://u:p@h/api/v1"}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.hub.ResolveAPIURL()
			if (err != nil) != tt.wantErr {
				t.Fatalf("ResolveAPIURL() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("ResolveAPIURL() = %q, want %q", got, tt.want)
			}
		})
	}
}
