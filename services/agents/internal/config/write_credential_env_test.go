package config

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// credEnvYAML names a credential env var in every section and has a profile
// that opts into one via inherit_env (#759).
const credEnvYAML = `profiles:
  dev:
    command: claude
    inherit_env: [HUB_AGENT_TOKEN]
auth:
  mode: token
  token_env_var: AGENTD_TOKEN
vault:
  address: https://vault.example.com
  auth_method: approle
  role_id: role
  secret_id_env_var: VAULT_SECRET_ID
  token_env_var: MY_VAULT_TOKEN
hub:
  url: wss://hub.example.com/ws
  name: test-agent
  token_env_var: HUB_AGENT_TOKEN
`

func TestWrite_UnchangedCredentialEnvRoundTrips(t *testing.T) {
	path := setupConfig(t, credEnvYAML)
	doc := redactedDoc(t, path, func(m map[string]any) {
		sub(m, "profiles", "dev")["description"] = "edited"
	})
	if _, err := Write(path, doc); err != nil {
		t.Fatalf("Write of unchanged inherit_env / *_env_var: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Profiles["dev"].InheritEnv; !reflect.DeepEqual(got, []string{"HUB_AGENT_TOKEN"}) {
		t.Errorf("inherit_env after round trip = %v", got)
	}
	if cfg.Profiles["dev"].Description != "edited" {
		t.Error("edit not written")
	}
}

func TestWrite_RejectsCredentialEnvChanges(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(m map[string]any)
		wantErr string
	}{
		{"inherit_env removed", func(m map[string]any) { delete(sub(m, "profiles", "dev"), "inherit_env") }, "profiles.dev.inherit_env"},
		{"inherit_env extended", func(m map[string]any) {
			sub(m, "profiles", "dev")["inherit_env"] = []any{"HUB_AGENT_TOKEN", "VAULT_TOKEN"}
		}, "profiles.dev.inherit_env"},
		{"auth.token_env_var renamed", func(m map[string]any) { sub(m, "auth")["token_env_var"] = "OTHER" }, "token_env_var"},
		{"hub.token_env_var renamed", func(m map[string]any) { sub(m, "hub")["token_env_var"] = "OTHER" }, "token_env_var"},
		{"vault.token_env_var renamed", func(m map[string]any) { sub(m, "vault")["token_env_var"] = "OTHER" }, "token_env_var"},
		{"vault.secret_id_env_var cleared", func(m map[string]any) { sub(m, "vault")["secret_id_env_var"] = "" }, "secret_id_env_var"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := setupConfig(t, credEnvYAML)
			_, err := Write(path, redactedDoc(t, path, tt.mutate))
			var verr *ValidationError
			if !errors.As(err, &verr) {
				t.Fatalf("err = %v (%T), want *ValidationError", err, err)
			}
			if !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), "cannot be changed remotely") {
				t.Errorf("err = %q, want a %q cannot-be-changed-remotely error", err, tt.wantErr)
			}
			if got := readFile(t, path); got != credEnvYAML {
				t.Error("config file was modified")
			}
		})
	}
}
