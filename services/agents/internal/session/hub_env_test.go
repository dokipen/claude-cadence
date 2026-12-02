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
		"sh": {Type: "shell", Command: `printf 'url=[%s] set=[%s] token_set=[%s]' "${AGENT_HUB_URL:-}" "${AGENT_HUB_URL+y}" "${HUB_API_TOKEN+y}" > '` + out + `.tmp' && mv '` + out + `.tmp' '` + out + `'`},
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
	// Clear HUB_API_TOKEN from agentd's own env so any value the session sees
	// (even an empty one) must have been injected by agentd.
	t.Setenv("HUB_API_TOKEN", "") // restores the original value on cleanup
	if err := os.Unsetenv("HUB_API_TOKEN"); err != nil {
		t.Fatal(err)
	}
	got := captureSessionEnv(t, "https://hub.example.com/api/v1", map[string]string{"OTHER": "x"})
	if !strings.Contains(got, "url=[https://hub.example.com/api/v1]") {
		t.Errorf("session env = %q, want AGENT_HUB_URL=https://hub.example.com/api/v1 (overriding inherited value)", got)
	}
	if !strings.Contains(got, "token_set=[]") {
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
	for _, key := range []string{"AGENT_HUB_URL", "AGENTD_SESSION_ID", "agent_hub_url", "CADENCE_API_URL", "cadence_api_url"} {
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
			if !strings.Contains(se.Message, "reserved") {
				t.Errorf("message %q should name %s as reserved", se.Message, key)
			}
		})
	}
}
