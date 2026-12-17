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

func TestScrubStringForms(t *testing.T) {
	P := RedactedPlaceholder
	cases := map[string]string{
		"git clone https://user:pw123@host/x":       "git clone https://" + P + "@host/x",
		"git clone https://ghtok@github.com/x":      "git clone https://" + P + "@github.com/x",
		"ghp_" + strings.Repeat("a", 36):            P,
		"x github_pat_" + strings.Repeat("A1_", 10): "x " + P,
		"gho_" + strings.Repeat("b", 30):            P,
		"ghs_" + strings.Repeat("c", 30):            P,
		"k sk-" + strings.Repeat("z", 24):           "k " + P,
		"xoxb-1234567890-abcdef":                    P,
		"id AKIAABCDEFGHIJKLMNOP":                   "id " + P,
		"jwt eyJhbGciOi.eyJzdWIiOiIx.sig_nat-ure":   "jwt " + P,
		"curl -H 'X-Api-Key: abc123' url":           "curl -H 'X-Api-Key: " + P + "' url",
		`curl --header "X-Auth-Token: abc" u`:       `curl --header "X-Auth-Token: ` + P + `" u`,
		"curl -H X-Secret:abc u":                    "curl -H X-Secret:" + P + " u",
		"curl -H 'Accept: json' u":                  "curl -H 'Accept: json' u",
		"curl -H 'Authorization: Bearer abc'":       "curl -H 'Authorization: Bearer " + P + "'",
		"curl -u bob:hunter2 u":                     "curl -u " + P + " u",
		"curl --user=bob:hunter2 u":                 "curl --user=" + P + " u",
		"sed -u file":                               "sed -u file",
		"--token --verbose":                         "--token --verbose",
		"--auth abc":                                "--auth " + P,
		"--pass=abc":                                "--pass=" + P,
		"--pat abc":                                 "--pat " + P,
		"--dsn=pg":                                  "--dsn=" + P,
		"--access-key AK1":                          "--access-key " + P,
		"--cookie c=1":                              "--cookie " + P,
		"--path /x --passthrough y":                 "--path /x --passthrough y",
		"--token-env MYTOK run":                     "--token-env MYTOK run",
		"AUTH=abc PATH=/bin":                        "AUTH=" + P + " PATH=/bin",
		"accessKey=abc TOKEN_ENV_VAR=X":             "accessKey=" + P + " TOKEN_ENV_VAR=X",
	}
	for in, want := range cases {
		if got := scrubString(in); got != want {
			t.Errorf("scrubString(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsSecretKeyAligned(t *testing.T) {
	for _, k := range []string{"token", "auth", "Authorization", "cookie", "pass", "pwd", "pat", "dsn", "accessKey", "apiKey", "access-key", "key_id", "role_id"} {
		if sec, _ := keyClass(k); !sec {
			t.Errorf("%q should be secret", k)
		}
	}
	for _, k := range []string{"path", "passthrough", "auth_mode", "keyboard", "token_env_var", "token_env", "accessKeyEnv", "patch"} {
		if sec, _ := keyClass(k); sec {
			t.Errorf("%q should not be secret", k)
		}
	}
}

// Mirrors redact.TestSecretVocabulary748 in the hub.
func TestSecretVocabulary748(t *testing.T) {
	P := RedactedPlaceholder
	for _, k := range []string{"passphrase", "key_passphrase", "sshPassphrase", "psk", "wifi_psk", "wifiPSK", "bearer", "bearer_value", "jwt", "id_jwt", "jwt_value", "otp", "otp_code", "otp_seed", "signature", "signature_value", "sig", "request_sig", "requestSig", "sig_hex", "pw", "db_pw", "pw_hash", "x_sig_y", "psk_file", "pw_file", "sig_url"} {
		if sec, _ := keyClass(k); !sec {
			t.Errorf("%q should be secret", k)
		}
	}
	for _, k := range []string{"jwt_issuer", "otp_enabled", "signature_algorithm", "sig_alg", "psk_file_env", "bearer_mode", "pwd_env", "otp_digits", "jwt_ttl", "signatures", "power", "spw"} {
		if sec, _ := keyClass(k); sec {
			t.Errorf("%q should not be secret", k)
		}
	}
	cases := []struct{ in, want string }{
		{"x --passphrase hunter2", "x --passphrase " + P},
		{"x --passphrase=hunter2", "x --passphrase=" + P},
		{"x --jwt abc", "x --jwt " + P},
		{"x --pw abc", "x --pw " + P},
		{"x --psk abc --otp 123456", "x --psk " + P + " --otp " + P},
		{"x --sig abc --signature def", "x --sig " + P + " --signature " + P},
		{"x --bearer abc", "x --bearer " + P},
		{"PASSPHRASE=abc JWT=def OTP=1", "PASSPHRASE=" + P + " JWT=" + P + " OTP=" + P},
		{"x --jwt-issuer me --otp-enabled y", "x --jwt-issuer me --otp-enabled y"},
		// Short flags count only after a command that uses them for a secret.
		{"mysql -u root -p hunter2 db", "mysql -u root -p " + P + " db"},
		{"mysql -u root -phunter2 db", "mysql -u root -p" + P + " db"},
		{"mysql -p'hunter 2' db", "mysql -p" + P + " db"},
		{"mysql -p=hunter2", "mysql -p=" + P},
		{"mysql -p 123456", "mysql -p " + P},
		{"/usr/bin/mysql -p x", "/usr/bin/mysql -p " + P},
		{"sudo mysqldump -p x db", "sudo mysqldump -p " + P + " db"},
		{"docker exec db mariadb -p x", "docker exec db mariadb -p " + P},
		{"sshpass -p 'hunter 2' ssh h", "sshpass -p " + P + " ssh h"},
		{"sshpass -p 1234 ssh h", "sshpass -p " + P + " ssh h"},
		{"redis-cli -a hunter2 ping", "redis-cli -a " + P + " ping"},
		{"curl -b session=abc u", "curl -b " + P + " u"},
		{"curl -b 'session=abc; t=1' u", "curl -b " + P + " u"},
		{"mysql -p -v", "mysql -p -v"},
		{"ssh -p 2222 host", "ssh -p 2222 host"},
		{"x -p hunter2", "x -p hunter2"},
		{"claude -p 'fix the bug'", "claude -p 'fix the bug'"},
		{"docker run -p 8080:80 img", "docker run -p 8080:80 img"},
		{"git checkout -b feature/x", "git checkout -b feature/x"},
		{"ls -a /tmp", "ls -a /tmp"},
		{"gcc -pthread x.c", "gcc -pthread x.c"},
		{"redis-cli ping; ls -a /tmp", "redis-cli ping; ls -a /tmp"},
		{"mysql -e q && ssh -p 22 h", "mysql -e q && ssh -p 22 h"},
		// Found in QA: an earlier rule's value swallowed the ';'.
		{"mysql --pw x; ssh -p 22 h", "mysql --pw " + P + "; ssh -p 22 h"},
		{"x --cookie a=1;b=2 y", "x --cookie " + P + " y"},
		{"Authorization: Bearer abc; ssh -p 22 h", "Authorization: Bearer " + P + "; ssh -p 22 h"},
		{"PASSWORD=x&& ssh -p 22 h", "PASSWORD=" + P + "&& ssh -p 22 h"},
		{"mysql -px; ssh -p 22 h", "mysql -p" + P + "; ssh -p 22 h"},
		{"mysql -P 3306 -B", "mysql -P 3306 -B"},
		// Round 2 review: quoting, subshells, continuations, more commands.
		{"mysql -e 'select 1;' -p hunter2", "mysql -e 'select 1;' -p " + P},
		{`mysql -e "select 1 | 2" -p hunter2`, `mysql -e "select 1 | 2" -p ` + P},
		{"mysql -u root \\\n  -p hunter2", "mysql -u root \\\n  -p " + P},
		{"mysql -u root \\\n  -phunter2", "mysql -u root \\\n  -p" + P},
		{"x=$(mysql -p hunter2)", "x=$(mysql -p " + P + ")"},
		{"(mysql -p hunter2)", "(mysql -p " + P + ")"},
		{"`mysql -p hunter2`", "`mysql -p " + P + "`"},
		{`mysql "-p" hunter2`, `mysql "-p" ` + P},
		{"mysql '-p' hunter2", "mysql '-p' " + P},
		{"mysql -p-hunter2", "mysql -p" + P},
		{`mysql -p"pa\"ss tail" db`, "mysql -p" + P + " db"},
		{"MYSQL.EXE -p x", "MYSQL.EXE -p " + P},
		{"mycli -p x; keydb-cli -a y", "mycli -p " + P + "; keydb-cli -a " + P},
		{"ssh -p 2222; mysql -p x", "ssh -p 2222; mysql -p " + P},
		{"mysql -p1234&&echo ok", "mysql -p" + P + "&&echo ok"},
		{"mysql \\", "mysql \\"},
		{"mysql -p", "mysql -p"},
		// Round 3 review: nested command lines, unclosed quotes, CRLF.
		{`sh -c "mysql -p hunter2"`, `sh -c "mysql -p ` + P + `"`},
		{"sh -c 'mysql -u root -p hunter2'", "sh -c 'mysql -u root -p " + P + "'"},
		{`bash -lc "redis-cli -a hunter2"`, `bash -lc "redis-cli -a ` + P + `"`},
		{`sh -c "bash -c 'mysql -px'"`, `sh -c "bash -c 'mysql -p` + P + `'"`},
		{`sh -c "echo hi"`, `sh -c "echo hi"`},
		{"echo it's done; mysql -p hunter2", "echo it's done; mysql -p " + P},
		{"# don't\nmysql -p hunter2", "# don't\nmysql -p " + P},
		{`mysql -e "select 1; -p hunter2`, `mysql -e "select 1; -p ` + P},
		{"mysql -u root \\\r\n  -p hunter2", "mysql -u root \\\r\n  -p " + P},
		{"mysql -u root \\\r\n  -phunter2", "mysql -u root \\\r\n  -p" + P},
		{`mysql -p ""`, `mysql -p ""`},
		// Round 4 review: unclosed quote on a command word, requoting, ANSI-C.
		{"sh -c 'mysql -p hunter2", "sh -c 'mysql -p " + P},
		{`bash -c "mysql -p hunter2`, `bash -c "mysql -p ` + P},
		{"mysql -p 'hunter2", "mysql -p '" + P},
		{`sh -c 'a '\'' mysql -p hunter2'`, `sh -c 'a '\'' mysql -p ` + P + `'`},
		{`sh -c "mysql -p \"a b\" db"`, `sh -c "mysql -p ` + P + ` db"`},
		{"mysql -p $'a\\'b hunter2'", "mysql -p " + P},
		{"sh -c $'mysql -p x'", "sh -c $'mysql -p " + P + "'"},
		// #779: secret pairs in a query string.
		{"curl 'https://h/x?a=b&pw=hunter2'", "curl 'https://h/x?a=b&pw=" + P + "'"},
		{"https://h/x?page=2&sort=asc", "https://h/x?page=2&sort=asc"},
	}
	for _, c := range cases {
		if got := scrubString(c.in); got != c.want {
			t.Errorf("scrubString(%q) = %q, want %q", c.in, got, c.want)
		}
		// Idempotent, so mergeScrubbed and the hub's re-scrub agree.
		if once := scrubString(c.in); scrubString(once) != once {
			t.Errorf("scrubString not idempotent for %q: %q then %q", c.in, once, scrubString(once))
		}
	}
}

func TestRedactedScrubsURLUserinfo(t *testing.T) {
	cfg := &Config{Hub: &HubConfig{URL: "wss://u:pw9@hub/ws"}}
	b, _ := json.Marshal(cfg.Redacted())
	if strings.Contains(string(b), "pw9") {
		t.Errorf("leaked: %s", b)
	}
}

// The config view shows the stored harness setting (#869), not the
// inferred one: it mirrors the file.
func TestRedactedIncludesProfileHarness(t *testing.T) {
	cfg := &Config{Profiles: map[string]Profile{
		"set":   {Command: "bwrap -- agy", Harness: "agy"},
		"unset": {Command: "claude"},
	}}
	profiles := cfg.Redacted()["profiles"].(map[string]any)
	if got := profiles["set"].(map[string]any)["harness"]; got != "agy" {
		t.Errorf("set: harness = %v, want agy", got)
	}
	if got := profiles["unset"].(map[string]any)["harness"]; got != "" {
		t.Errorf("unset: harness = %v, want empty", got)
	}
}
