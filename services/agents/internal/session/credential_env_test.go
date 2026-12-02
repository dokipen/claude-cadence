package session

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

// captureCredentialEnv starts a real PTY session with the given profile
// inherit_env and request env, whose command reports which of agentd's
// credential env vars it can see, and returns that report.
func captureCredentialEnv(t *testing.T, inherit []string, reqEnv map[string]string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "env.out")
	ptyMgr := pty.NewPTYManager(pty.PTYConfig{BufferSize: 65536})
	profiles := map[string]config.Profile{
		"sh": {
			Type:       "shell",
			InheritEnv: inherit,
			Command: `printf 'hub=[%s] vault=[%s] other=[%s] auth=[%s] sid=[%s]' "${QA_HUB_AGENT_TOKEN-unset}" "${VAULT_TOKEN-unset}" "${QA_NOT_A_CREDENTIAL-unset}" "${QA_AUTH_TOKEN-unset}" "${QA_VAULT_SECRET_ID-unset}" > '` +
				out + `.tmp' && mv '` + out + `.tmp' '` + out + `'`,
		},
	}
	m := NewManager(NewStore(), ptyMgr, nil, nil, profiles, 0)
	cfg := &config.Config{
		Auth:  config.AuthConfig{TokenEnvVar: "QA_AUTH_TOKEN"},
		Vault: &config.VaultConfig{SecretIDEnvVar: "QA_VAULT_SECRET_ID"},
		Hub:   &config.HubConfig{TokenEnvVar: "QA_HUB_AGENT_TOKEN"},
	}
	m.SetCredentialEnvVars(cfg.CredentialEnvVars())

	sess, err := m.Create(CreateRequest{AgentProfile: "sh", SessionName: "cred-env", Env: reqEnv})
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

func setCredentialEnv(t *testing.T) {
	t.Helper()
	t.Setenv("QA_HUB_AGENT_TOKEN", "hub-secret")
	t.Setenv("VAULT_TOKEN", "vault-secret")
	t.Setenv("QA_NOT_A_CREDENTIAL", "kept")
	t.Setenv("QA_AUTH_TOKEN", "auth-secret")
	t.Setenv("QA_VAULT_SECRET_ID", "sid-secret")
}

func TestCreate_StripsCredentialEnvVars(t *testing.T) {
	setCredentialEnv(t)
	got := captureCredentialEnv(t, nil, nil)
	want := "hub=[unset] vault=[unset] other=[kept] auth=[unset] sid=[unset]"
	if got != want {
		t.Errorf("session env = %q, want %q (agentd's credential env vars must not be inherited)", got, want)
	}
}

func TestCreate_InheritEnvOptsIn(t *testing.T) {
	setCredentialEnv(t)
	got := captureCredentialEnv(t, []string{"QA_HUB_AGENT_TOKEN"}, nil)
	want := "hub=[hub-secret] vault=[unset] other=[kept] auth=[unset] sid=[unset]"
	if got != want {
		t.Errorf("session env = %q, want %q (only the opted-in var is inherited)", got, want)
	}
}

func TestCreate_RequestEnvMaySetCredentialVar(t *testing.T) {
	setCredentialEnv(t)
	got := captureCredentialEnv(t, nil, map[string]string{"VAULT_TOKEN": "explicit"})
	want := "hub=[unset] vault=[explicit] other=[kept] auth=[unset] sid=[unset]"
	if got != want {
		t.Errorf("session env = %q, want %q", got, want)
	}
}

func TestInheritedEnv(t *testing.T) {
	m := &Manager{}
	environ := []string{"PATH=/bin", "VAULT_TOKEN=v", "HUB_AGENT_TOKEN=h", "vault_token=lower", "MALFORMED"}
	if got := m.inheritedEnv(environ, config.Profile{}); !reflect.DeepEqual(got, environ) {
		t.Errorf("no credential vars configured: got %v, want environ unchanged", got)
	}
	m.SetCredentialEnvVars([]string{"VAULT_TOKEN", "HUB_AGENT_TOKEN", ""})
	got := m.inheritedEnv(environ, config.Profile{InheritEnv: []string{"HUB_AGENT_TOKEN"}})
	want := []string{"PATH=/bin", "HUB_AGENT_TOKEN=h", "vault_token=lower", "MALFORMED"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("inheritedEnv = %v, want %v", got, want)
	}
	if strings.Join(environ, ",") != "PATH=/bin,VAULT_TOKEN=v,HUB_AGENT_TOKEN=h,vault_token=lower,MALFORMED" {
		t.Errorf("inheritedEnv modified its input: %v", environ)
	}
}
