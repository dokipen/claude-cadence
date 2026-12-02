package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRedactedHidesLiteralSecrets(t *testing.T) {
	yml := `
profiles:
  p:
    command: "claude --token=profsecret1 --api-key profsecret2 GH_TOKEN=profsecret3 -p"
    vault_secret: secret/data/agentd/secretpath
vault:
  address: http://vault:8200
  auth_method: approle
  token: vaulttoken123
  token_env_var: MY_VAULT_TOKEN
  role_id: roleid-literal
  secret_id: secretid-literal
  secret_id_env_var: MY_SECRET_ID
auth:
  mode: token
  token: authtoken456
  token_env_var: MY_AUTH_TOKEN
hub:
  url: ws://hub
  name: a1
  token: hubtoken789
  token_env_var: MY_HUB_TOKEN
`
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(cfg.Redacted())
	if err != nil {
		t.Fatal(err)
	}
	out := string(b)
	for _, lit := range []string{"profsecret1", "profsecret2", "profsecret3", "vaulttoken123", "roleid-literal", "secretid-literal", "authtoken456", "hubtoken789", "secretpath"} {
		if strings.Contains(out, lit) {
			t.Errorf("output leaks %q: %s", lit, out)
		}
	}
	for _, keep := range []string{"MY_VAULT_TOKEN", "MY_SECRET_ID", "MY_AUTH_TOKEN", "MY_HUB_TOKEN", "claude", "5s", "1h"} {
		if !strings.Contains(out, keep) {
			t.Errorf("output missing %q: %s", keep, out)
		}
	}
	if !strings.Contains(out, RedactedPlaceholder) {
		t.Error("no placeholder in output")
	}
}
