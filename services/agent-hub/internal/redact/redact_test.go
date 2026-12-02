package redact

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestIsSecretKey(t *testing.T) {
	yes := []string{"token", "Token", "auth_token", "client_secret", "password", "passwd", "credentials", "api_key", "api-key", "apikey", "private_key", "key", "ssh_key", "key_id", "role_id", "vault_secret"}
	no := []string{"token_env_var", "secret_id_env_var", "SOME_ENV", "name", "keyboard", "monkey", "mode", "url", "command"}
	for _, k := range yes {
		if !IsSecretKey(k) {
			t.Errorf("%q should be secret", k)
		}
	}
	for _, k := range no {
		if IsSecretKey(k) {
			t.Errorf("%q should not be secret", k)
		}
	}
}

func TestTree(t *testing.T) {
	in := map[string]any{
		"auth": map[string]any{"mode": "token", "token": "lit1", "token_env_var": "MY_TOKEN"},
		"profiles": map[string]any{
			"p": map[string]any{
				"command": "claude --token=lit2 --api-key lit3 GH_TOKEN=lit4 --model x",
				"args":    []any{"--password", "lit5", "Authorization: Bearer lit6", "--token \"lit 7\""},
				"env":     map[string]any{"MY_SECRET": "lit8", "PATH": "/bin"},
			},
		},
		"vault": map[string]any{"secret_id": "", "port": 8200},
	}
	b, _ := json.Marshal(Tree(in))
	out := string(b)
	for _, lit := range []string{"lit1", "lit2", "lit3", "lit4", "lit6", "lit8", `lit 7`} {
		if strings.Contains(out, lit) {
			t.Errorf("leaked %s in %s", lit, out)
		}
	}
	// "--password" as its own arg followed by a separate arg is not detectable
	// per-string; the following element is plain text. Document, don't assert.
	for _, keep := range []string{"MY_TOKEN", "--model x", "/bin", "8200", `"mode":"token"`} {
		if !strings.Contains(out, keep) {
			t.Errorf("missing %s in %s", keep, out)
		}
	}
	if strings.Contains(string(mustJSON(in)), Placeholder) {
		t.Error("input mutated")
	}
}

func TestStringCases(t *testing.T) {
	cases := map[string]string{
		"run --token abc123 now":              "run --token " + Placeholder + " now",
		"run --token=abc123":                  "run --token=" + Placeholder,
		"x --api-key=zzz":                     "x --api-key=" + Placeholder,
		"FOO_SECRET=abc cmd":                  "FOO_SECRET=" + Placeholder + " cmd",
		"Authorization: Bearer abc.def":       "Authorization: Bearer " + Placeholder,
		"curl -H 'Authorization: Bearer abc'": "curl -H 'Authorization: Bearer " + Placeholder + "'",
		"TOKEN_ENV_VAR=MY_VAR run":            "TOKEN_ENV_VAR=MY_VAR run",
		"plain command --flag value":          "plain command --flag value",
	}
	for in, want := range cases {
		if got := String(in); got != want {
			t.Errorf("String(%q) = %q, want %q", in, got, want)
		}
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }
