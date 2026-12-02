package redact

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestYAML(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    []string // substrings that must appear
		secrets []string // substrings that must not appear
	}{
		{
			name: "comments and key order preserved",
			in:   "# top comment\nroot_dir: /var/lib/agentd # where clones go\n\nlog:\n  level: info\n  format: json\nauth:\n  mode: token\n",
			want: []string{"# top comment", "root_dir: /var/lib/agentd # where clones go", "log:\n  level: info\n  format: json\nauth:\n  mode: token"},
		},
		{
			name:    "secret keys redacted, env var names kept",
			in:      "auth:\n  token: s3cr3t-auth\n  token_env_var: AGENTD_TOKEN\nhub:\n  token: s3cr3t-hub\nvault:\n  role_id: s3cr3t-role\n  secret_id: s3cr3t-sid\n  secret_id_env_var: VAULT_SID\n",
			want:    []string{"token: '[REDACTED]'", "token_env_var: AGENTD_TOKEN", "secret_id_env_var: VAULT_SID"},
			secrets: []string{"s3cr3t-auth", "s3cr3t-hub", "s3cr3t-role", "s3cr3t-sid"},
		},
		{
			name: "empty and null secrets left as is",
			in:   "auth:\n  token: \"\"\nhub:\n  token: ~\n",
			want: []string{`token: ""`, "token: ~"},
		},
		{
			name:    "commented-out entries redacted",
			in:      "# token: s3cr3t-c1\n#   - api_key: s3cr3t-c2\n# hub: {name: a, token: s3cr3t-c3}\nmode: none # was secret_id: s3cr3t-c4\n",
			want:    []string{"# token: [REDACTED]", "#   - api_key: [REDACTED]", "name: a", "mode: none"},
			secrets: []string{"s3cr3t-c1", "s3cr3t-c2", "s3cr3t-c3"},
		},
		{
			name:    "token literal in comment",
			in:      "# old ghp_abcdefghijklmnopqrstuvwxyz0123\nmode: none\n",
			secrets: []string{"ghp_abcdefghijklmnopqrstuvwxyz0123"},
		},
		{
			name:    "secrets inside string values",
			in:      "profiles:\n  p:\n    repo: https://user:s3cr3t-pw@github.com/o/r.git\n    command: run --token s3cr3t-flag GITHUB_TOKEN=s3cr3t-env --verbose\n",
			want:    []string{"github.com/o/r.git", "--verbose", "run --token"},
			secrets: []string{"s3cr3t-pw", "s3cr3t-flag", "s3cr3t-env"},
		},
		{
			name: "non-string scalars untouched",
			in:   "ttyd:\n  enabled: true\n  base_port: 7681\npty:\n  buffer_size: 1048575\ncleanup:\n  stale_session_ttl: 24h\n",
			want: []string{"enabled: true", "base_port: 7681", "buffer_size: 1048575", "stale_session_ttl: 24h"},
		},
		{
			name:    "#748 vocabulary: keys, comments and short flags",
			in:      "vault:\n  passphrase: s3cr3t-pp\n  wifi_psk: s3cr3t-psk\n  jwt_issuer: keep-iss\n  otp_enabled: true\nauth:\n  jwt: s3cr3t-jwt\n  otp: 123456\n  sig: s3cr3t-sig\n# old_pw: s3cr3t-cpw\n# sig_alg: keep-alg\nprofiles:\n  p:\n    command: mysql -u root -ps3cr3t-my db && ssh -p 2222 h\n  q:\n    command: claude -p keep-prompt\n",
			want:    []string{"jwt_issuer: keep-iss", "otp_enabled: true", "# sig_alg: keep-alg", "ssh -p 2222 h", "claude -p keep-prompt"},
			secrets: []string{"s3cr3t-pp", "s3cr3t-psk", "s3cr3t-jwt", "123456", "s3cr3t-sig", "s3cr3t-cpw", "s3cr3t-my"},
		},
		{
			name:    "alias to a secret redacts the anchor",
			in:      "base: &tok s3cr3t-anchor\nhub:\n  token: *tok\nother: *tok\n",
			want:    []string{"&tok", "*tok"},
			secrets: []string{"s3cr3t-anchor"},
		},
		{
			name:    "multi-document",
			in:      "a: 1\n---\ntoken: s3cr3t-doc2\n",
			want:    []string{"a: 1\n---\ntoken: '[REDACTED]'"},
			secrets: []string{"s3cr3t-doc2"},
		},
		{
			name:    "comment-only file",
			in:      "# token: s3cr3t-only\n# nothing else\n",
			want:    []string{"# token: [REDACTED]", "# nothing else"},
			secrets: []string{"s3cr3t-only"},
		},
		{
			name:    "weak key container recursed",
			in:      "auth:\n  mode: token\n  token: s3cr3t-weak\n",
			want:    []string{"mode: token"},
			secrets: []string{"s3cr3t-weak"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := YAML(tc.in)
			if err != nil {
				t.Fatalf("YAML: %v", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q in:\n%s", w, out)
				}
			}
			for _, s := range tc.secrets {
				if strings.Contains(out, s) {
					t.Errorf("leaked %q in:\n%s", s, out)
				}
			}
			var anyDoc any
			dec := yaml.NewDecoder(strings.NewReader(out))
			for dec.Decode(&anyDoc) == nil {
			}
			again, err := YAML(out)
			if err != nil || again != out {
				t.Errorf("not idempotent (err=%v):\n%s\n---- vs ----\n%s", err, out, again)
			}
		})
	}
}

func TestYAMLInvalidHidesInput(t *testing.T) {
	_, err := YAML("token: s3cr3t-bad\nlist: [unclosed\n")
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "s3cr3t") || err.Error() != errInvalidYAML.Error() {
		t.Errorf("error leaks input: %v", err)
	}
}

func TestYAMLEmpty(t *testing.T) {
	for _, in := range []string{"", "   \n"} {
		if out, err := YAML(in); err != nil || out != "" {
			t.Errorf("YAML(%q) = %q, %v", in, out, err)
		}
	}
}

func TestMarshalYAMLSortedKeys(t *testing.T) {
	out, err := MarshalYAML(map[string]any{"b": 1, "a": map[string]any{"token": Placeholder}})
	if err != nil {
		t.Fatal(err)
	}
	if out != "a:\n  token: '[REDACTED]'\nb: 1\n" {
		t.Errorf("got %q", out)
	}
}
