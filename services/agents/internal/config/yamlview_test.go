package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// quotedPlaceholder is how the encoder renders the placeholder as a value:
// a plain [REDACTED] would parse as a flow sequence.
const quotedPlaceholder = "'" + RedactedPlaceholder + "'"

func TestRedactYAML(t *testing.T) {
	tests := []struct {
		name string
		in   string
		// leak lists raw secret strings that must never appear in the output.
		leak []string
		// keep lists substrings that must survive, in this order.
		keep []string
	}{
		{
			name: "comments and key order preserved, secrets redacted",
			in: `# agentd config
root_dir: /srv/agentd # where repos live
auth:
  mode: token
  token: authtoken456
  token_env_var: MY_AUTH_TOKEN
hub:
  url: wss://hub.example.com/ws
  name: a1
  token: hubtoken789
  token_env_var: MY_HUB_TOKEN
  reconnect_interval: 5s
  allow_config_write: true
vault:
  address: http://vault:8200
  auth_method: approle
  token: vaulttoken123
  role_id: roleid-literal
  secret_id: secretid-literal
  secret_id_env_var: MY_SECRET_ID
# trailing comment
`,
			leak: []string{"authtoken456", "hubtoken789", "vaulttoken123", "roleid-literal", "secretid-literal"},
			keep: []string{
				"# agentd config", "root_dir: /srv/agentd # where repos live",
				"auth:", "mode: token", "token: " + quotedPlaceholder, "token_env_var: MY_AUTH_TOKEN",
				"hub:", "url: wss://hub.example.com/ws", "name: a1", "token: " + quotedPlaceholder,
				"token_env_var: MY_HUB_TOKEN", "reconnect_interval: 5s", "allow_config_write: true",
				"vault:", "address: http://vault:8200", "auth_method: approle",
				"token: " + quotedPlaceholder, "role_id: " + quotedPlaceholder,
				"secret_id: " + quotedPlaceholder, "secret_id_env_var: MY_SECRET_ID",
				"# trailing comment",
			},
		},
		{
			name: "empty and null secrets left as is",
			in:   "auth:\n  token: \"\"\nhub:\n  token: ~\nvault:\n  token:\n",
			keep: []string{`token: ""`, "token: ~", "token:"},
		},
		{
			name: "profile command and env assignment scrubbed",
			in: `profiles:
  p:
    command: claude --token abc123secret --model opus GITHUB_TOKEN=ghp_abcdefghijklmnopqrstuvwxyz0123 -p
    vault_secret: secret/data/agentd/secretpath
    description: plain text
`,
			leak: []string{"abc123secret", "ghp_abcdefghijklmnopqrstuvwxyz0123", "secretpath"},
			keep: []string{"--token " + RedactedPlaceholder, "--model opus", "GITHUB_TOKEN=" + RedactedPlaceholder, "vault_secret: " + quotedPlaceholder, "description: plain text"},
		},
		{
			name: "#748 vocabulary: keys, comments and short flags",
			in: `vault:
  passphrase: s3cr3t-pp
  wifi_psk: s3cr3t-psk
  jwt_issuer: keep-iss
  otp_enabled: true
auth:
  jwt: s3cr3t-jwt
  otp: 123456
  sig: s3cr3t-sig
# old_pw: s3cr3t-cpw
# sig_alg: keep-alg
profiles:
  p:
    command: mysql -u root -ps3cr3t-my db && ssh -p 2222 h
  q:
    command: claude -p keep-prompt
`,
			leak: []string{"s3cr3t-pp", "s3cr3t-psk", "s3cr3t-jwt", "123456", "s3cr3t-sig", "s3cr3t-cpw", "s3cr3t-my"},
			keep: []string{"jwt_issuer: keep-iss", "otp_enabled: true", "# sig_alg: keep-alg", "ssh -p 2222 h", "claude -p keep-prompt"},
		},
		{
			name: "url userinfo scrubbed",
			in:   "vault:\n  address: https://admin:hunter2pw@vault.example.com:8200\n",
			leak: []string{"hunter2pw", "admin:"},
			keep: []string{"https://" + RedactedPlaceholder + "@vault.example.com:8200"},
		},
		{
			name: "commented-out secrets scrubbed",
			in: `hub:
  # token: s3cr3t-old
  # hub_token: "quoted-old-token"
  #   - secret_id: listsecret
  # old: {name: a, token: flowsecret}
  # token: ""
  # previous token: proseoldsecret
  # old hub api_key: prose2secret
  name: a1 # was ghp_abcdefghijklmnopqrstuvwxyz0123
  url: ws://hub # Note: see docs
# export GH_TOKEN=envsecret
`,
			leak: []string{"s3cr3t-old", "quoted-old-token", "listsecret", "flowsecret", "ghp_abcdefghijklmnopqrstuvwxyz0123", "envsecret", "proseoldsecret", "prose2secret"},
			keep: []string{
				"# token: " + RedactedPlaceholder, "# hub_token: " + RedactedPlaceholder,
				"#   - secret_id: " + RedactedPlaceholder, "{name: a, token: " + RedactedPlaceholder + "}",
				`# token: ""`,
				"# previous token: " + RedactedPlaceholder, "# old hub api_key: " + RedactedPlaceholder, "# was " + RedactedPlaceholder, "# Note: see docs", "GH_TOKEN=" + RedactedPlaceholder,
			},
		},
		{
			name: "comment-only file",
			in:   "# placeholder config\n# token: commentonlysecret\n",
			leak: []string{"commentonlysecret"},
			keep: []string{"# placeholder config", "# token: " + RedactedPlaceholder},
		},
		{
			name: "non-string scalars unchanged",
			in:   "ttyd:\n  enabled: true\n  base_port: 7681\npty:\n  max_sessions: 0\ncleanup:\n  stale_session_ttl: 1h\n  ratio: 0.5\n",
			keep: []string{"enabled: true", "base_port: 7681", "max_sessions: 0", "stale_session_ttl: 1h", "ratio: 0.5"},
		},
		{
			name: "weak auth key recursed, scalar replaced",
			in:   "auth:\n  mode: token\nproxy_authorization: Basic dXNlcjpwYXNz\n",
			leak: []string{"dXNlcjpwYXNz"},
			keep: []string{"auth:", "mode: token", "proxy_authorization: " + quotedPlaceholder},
		},
		{
			name: "multi-document",
			in:   "# first\nhub:\n  token: doc1secret\n---\n# second\nauth:\n  token: doc2secret\n",
			leak: []string{"doc1secret", "doc2secret"},
			keep: []string{"# first", "token: " + quotedPlaceholder, "---", "# second", "token: " + quotedPlaceholder},
		},
		{
			name: "anchors and aliases",
			in: `base: &base
  command: claude --api-key anchoredsecret
  type: agent
tok: &tok aliasedtoken
profiles:
  p:
    <<: *base
    description: shared
hub:
  token: *tok
  name: *tok
`,
			leak: []string{"anchoredsecret", "aliasedtoken"},
			keep: []string{"&base", "--api-key " + RedactedPlaceholder, "tok: &tok " + quotedPlaceholder, "<<: *base", "token: " + quotedPlaceholder, "name: *tok"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := RedactYAML([]byte(tc.in))
			if err != nil {
				t.Fatalf("RedactYAML: %v", err)
			}
			for _, lit := range tc.leak {
				if strings.Contains(out, lit) {
					t.Errorf("output leaks %q:\n%s", lit, out)
				}
			}
			rest := out
			for _, k := range tc.keep {
				i := strings.Index(rest, k)
				if i < 0 {
					t.Errorf("output missing %q (in order):\n%s", k, out)
					continue
				}
				rest = rest[i+len(k):]
			}
			// The output must stay valid YAML.
			dec := yaml.NewDecoder(strings.NewReader(out))
			for {
				var n yaml.Node
				if err := dec.Decode(&n); err != nil {
					if err.Error() != "EOF" {
						t.Errorf("output is not valid YAML: %v\n%s", err, out)
					}
					break
				}
			}
		})
	}
}

func TestRedactYAMLAliasTargetIsPlainTextUnderNonSecretKey(t *testing.T) {
	// An anchored literal token referenced from a secret key is still visible
	// where it is defined under a benign key unless scrubString catches it,
	// so a well-known token format is scrubbed at the anchor itself.
	in := "x: &t ghp_abcdefghijklmnopqrstuvwxyz0123\nhub:\n  token: *t\n"
	out, err := RedactYAML([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "ghp_abcdefghijklmnopqrstuvwxyz0123") {
		t.Errorf("leaks token:\n%s", out)
	}
}

func TestRedactYAMLSecretAnchorKeepsAliasesValid(t *testing.T) {
	in := "hub:\n  token: &t literal-secret\nother: *t\n"
	out, err := RedactYAML([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "literal-secret") {
		t.Errorf("leaks secret:\n%s", out)
	}
	var v map[string]any
	if err := yaml.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("output not valid YAML: %v\n%s", err, out)
	}
	if v["other"] != RedactedPlaceholder {
		t.Errorf("alias of redacted anchor = %v, want placeholder", v["other"])
	}
}

func TestRedactYAMLDepthCap(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 100; i++ {
		b.WriteString(strings.Repeat("  ", i) + "k:\n")
	}
	b.WriteString(strings.Repeat("  ", 100) + "leaf: deepvalue\n")
	out, err := RedactYAML([]byte(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "deepvalue") || !strings.Contains(out, RedactedPlaceholder) {
		t.Errorf("deep subtree not capped:\n%s", out)
	}
}

func TestRedactYAMLEmpty(t *testing.T) {
	out, err := RedactYAML(nil)
	if err != nil || out != "" {
		t.Errorf("RedactYAML(nil) = %q, %v", out, err)
	}
}

func TestRedactYAMLInvalid(t *testing.T) {
	for _, in := range []string{"a: [1, 2\n", "a: b\n c: d\n  - e\n", "\tkey: tab-indent\n"} {
		if _, err := RedactYAML([]byte(in)); err == nil {
			t.Errorf("RedactYAML(%q) = nil error, want error", in)
		}
	}
}
