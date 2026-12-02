package redact

import (
	"encoding/json"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestIsSecretKey(t *testing.T) {
	yes := []string{"token", "Token", "auth_token", "client_secret", "password", "passwd", "credentials", "api_key", "api-key", "apikey", "private_key", "key", "ssh_key", "key_id", "role_id", "vault_secret", "auth", "Authorization", "cookie", "Set-Cookie", "pass", "pwd", "pat", "dsn", "accessKey", "apiKey", "access_key", "access-key", "AccessKeyId", "privateKey"}
	no := []string{"token_env_var", "secret_id_env_var", "SOME_ENV", "name", "keyboard", "monkey", "path", "passthrough", "auth_mode", "patch", "dispatch", "accessKeyEnv", "mode", "url", "command"}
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
	for _, lit := range []string{"lit1", "lit2", "lit3", "lit4", "lit5", "lit6", "lit8", `lit 7`} {
		if strings.Contains(out, lit) {
			t.Errorf("leaked %s in %s", lit, out)
		}
	}
	for _, keep := range []string{"MY_TOKEN", "--model x", "/bin", "8200", `"mode":"token"`} {
		if !strings.Contains(out, keep) {
			t.Errorf("missing %s in %s", keep, out)
		}
	}
	if strings.Contains(string(mustJSON(in)), Placeholder) {
		t.Error("input mutated")
	}
}

func TestTreeArgvLists(t *testing.T) {
	P := Placeholder
	cases := []struct{ in, want []any }{
		{[]any{"--password", "hunter2"}, []any{"--password", P}},
		{[]any{"-password", "hunter2"}, []any{"-password", P}},
		{[]any{"run", "--api-key", "k 1", "--model", "x"}, []any{"run", "--api-key", P, "--model", "x"}},
		{[]any{"--token", "--verbose"}, []any{"--token", "--verbose"}},
		{[]any{"--password", "-hunter2"}, []any{"--password", P}},
		{[]any{"--password", 12345.0}, []any{"--password", P}},
		{[]any{"--password", true}, []any{"--password", P}},
		{[]any{"--password", nil}, []any{"--password", nil}},
		{[]any{"--model", 3.0}, []any{"--model", 3.0}},
		{[]any{"--token", ""}, []any{"--token", ""}},
		{[]any{"--token=a", "b"}, []any{"--token=" + P, "b"}},
		{[]any{"--token-env", "MYTOK"}, []any{"--token-env", "MYTOK"}},
		{[]any{"--path", "/x", "--passthrough", "y"}, []any{"--path", "/x", "--passthrough", "y"}},
		{[]any{"-H", "X-Api-Key: abc"}, []any{"-H", "X-Api-Key: " + P}},
		{[]any{"--header", "X-Secret:abc"}, []any{"--header", "X-Secret:" + P}},
		{[]any{"-H", "Authorization: Bearer abc"}, []any{"-H", "Authorization: " + P}},
		{[]any{"-H", "Authorization: Basic Ym9iOnB3"}, []any{"-H", "Authorization: " + P}},
		{[]any{"-H", "Cookie: sid=abc; token=zzz"}, []any{"-H", "Cookie: " + P}},
		{[]any{"-H", "X-Api-Key: abc sk-aaaaaaaaaaaaaaaaaaaaaa"}, []any{"-H", "X-Api-Key: " + P}},
		{[]any{"--api-key", "k1", "--api-key", "k2"}, []any{"--api-key", P, "--api-key", P}},
		{[]any{"--password", "--token", "x"}, []any{"--password", "--token", P}},
		{[]any{"-H", "Accept: json"}, []any{"-H", "Accept: json"}},
		{[]any{"-u", "bob:hunter2"}, []any{"-u", P}},
		{[]any{"--user", "bob"}, []any{"--user", "bob"}},
		{[]any{"sed", "-u", "file"}, []any{"sed", "-u", "file"}},
		{[]any{"--password", P}, []any{"--password", P}},
		{[]any{"echo", "password", "x"}, []any{"echo", "password", "x"}},
	}
	for _, c := range cases {
		if got, want := string(mustJSON(Tree(c.in))), string(mustJSON(c.want)); got != want {
			t.Errorf("Tree(%v) = %s, want %s", c.in, got, want)
		}
	}
	// Nested in a config and in an audit-style diff value.
	out := string(mustJSON(Tree(map[string]any{"p": map[string]any{"args": []any{"x", "--password", "hunter2"}}})))
	if want := `{"p":{"args":["x","--password","` + P + `"]}}`; out != want {
		t.Errorf("nested argv = %s, want %s", out, want)
	}
}

func TestStringCases(t *testing.T) {
	cases := map[string]string{
		"run --token abc123 now":                                             "run --token " + Placeholder + " now",
		"run --token=abc123":                                                 "run --token=" + Placeholder,
		"x --api-key=zzz":                                                    "x --api-key=" + Placeholder,
		"FOO_SECRET=abc cmd":                                                 "FOO_SECRET=" + Placeholder + " cmd",
		"Authorization: Bearer abc.def":                                      "Authorization: Bearer " + Placeholder,
		"curl -H 'Authorization: Bearer abc'":                                "curl -H 'Authorization: Bearer " + Placeholder + "'",
		"TOKEN_ENV_VAR=MY_VAR run":                                           "TOKEN_ENV_VAR=MY_VAR run",
		"git clone https://user:pw123@host/x":                                "git clone https://" + Placeholder + "@host/x",
		"git clone https://ghtok@github.com/x":                               "git clone https://" + Placeholder + "@github.com/x",
		"ghp_" + strings.Repeat("a", 36):                                     Placeholder,
		"x github_pat_" + strings.Repeat("A1_", 10):                          "x " + Placeholder,
		"gho_" + strings.Repeat("b", 30) + " ghs_" + strings.Repeat("c", 30): Placeholder + " " + Placeholder,
		"k sk-" + strings.Repeat("z", 24):                                    "k " + Placeholder,
		"xoxb-1234567890-abcdef":                                             Placeholder,
		"id AKIAABCDEFGHIJKLMNOP":                                            "id " + Placeholder,
		"jwt eyJhbGciOi.eyJzdWIiOiIx.sig_nat-ure":                            "jwt " + Placeholder,
		"curl -H 'X-Api-Key: abc123' url":                                    "curl -H 'X-Api-Key: " + Placeholder + "' url",
		`curl --header "X-Auth-Token: abc" u`:                                `curl --header "X-Auth-Token: ` + Placeholder + `" u`,
		"curl -H X-Secret:abc u":                                             "curl -H X-Secret:" + Placeholder + " u",
		"curl -H 'Accept: json' u":                                           "curl -H 'Accept: json' u",
		"curl -u bob:hunter2 u":                                              "curl -u " + Placeholder + " u",
		"curl --user=bob:hunter2 u":                                          "curl --user=" + Placeholder + " u",
		"sed -u file":                                                        "sed -u file",
		"--token --verbose":                                                  "--token --verbose",
		"--password --foo bar":                                               "--password --foo bar",
		"--auth abc":                                                         "--auth " + Placeholder,
		"--pass=abc":                                                         "--pass=" + Placeholder,
		"--pat abc":                                                          "--pat " + Placeholder,
		"--dsn=postgres-x":                                                   "--dsn=" + Placeholder,
		"--access-key AK1":                                                   "--access-key " + Placeholder,
		"--cookie c=1":                                                       "--cookie " + Placeholder,
		"--path /x --passthrough y":                                          "--path /x --passthrough y",
		"--token-env MYTOK run":                                              "--token-env MYTOK run",
		"AUTH=abc PATH=/bin":                                                 "AUTH=" + Placeholder + " PATH=/bin",
		"plain command --flag value":                                         "plain command --flag value",
	}
	for in, want := range cases {
		if got := String(in); got != want {
			t.Errorf("String(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTreeDepthGuard(t *testing.T) {
	var v any = "leaf-ghp_" + strings.Repeat("a", 30)
	for i := 0; i < 100; i++ {
		v = map[string]any{"n": v}
	}
	out := string(mustJSON(Tree(v)))
	if strings.Contains(out, "ghp_") || !strings.Contains(out, Placeholder) {
		t.Errorf("deep subtree not replaced: %.200s", out)
	}
	if got := Tree(map[string]any{"a": map[string]any{"b": "x"}}); !strings.Contains(string(mustJSON(got)), `"x"`) {
		t.Error("shallow tree altered")
	}
}

func TestTreeAuthContainerAndCamel(t *testing.T) {
	out := string(mustJSON(Tree(map[string]any{
		"auth":      map[string]any{"mode": "token", "token": "lit"},
		"authToken": "lit2", "accessKey": "lit3", "tokenEnv": "MY_ENV", "dsn": "pg://u:p@h/db",
	})))
	for _, lit := range []string{"lit", "pg://"} {
		if strings.Contains(out, lit) {
			t.Errorf("leaked %s: %s", lit, out)
		}
	}
	if !strings.Contains(out, `"mode":"token"`) || !strings.Contains(out, "MY_ENV") {
		t.Errorf("over-redacted: %s", out)
	}
}

// Vocabulary added in #748: passphrase, psk, bearer, jwt, otp, signature/sig,
// pw, and the ambiguous short flags -p, -a, -b.
func TestSecretVocabulary748(t *testing.T) {
	P := Placeholder
	yes := []string{"passphrase", "key_passphrase", "sshPassphrase", "psk", "wifi_psk", "wifiPSK", "bearer", "bearer_value", "jwt", "id_jwt", "jwt_value", "otp", "otp_code", "otp_seed", "signature", "signature_value", "sig", "request_sig", "requestSig", "sig_hex", "pw", "db_pw", "pw_hash", "x_sig_y", "psk_file", "pw_file", "sig_url"}
	no := []string{"jwt_issuer", "otp_enabled", "signature_algorithm", "sig_alg", "psk_file_env", "bearer_mode", "pwd_env", "otp_digits", "jwt_ttl", "signatures", "power", "spw"}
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

	out := string(mustJSON(Tree(map[string]any{
		"passphrase": "lit1", "psk": "lit2", "bearer": "lit3", "jwt": "lit4",
		"otp": "lit5", "signature": "lit6", "sig": "lit7", "pw": "lit8",
		"jwt_issuer": "keep1", "otp_enabled": true,
	})))
	for _, lit := range []string{"lit1", "lit2", "lit3", "lit4", "lit5", "lit6", "lit7", "lit8"} {
		if strings.Contains(out, lit) {
			t.Errorf("leaked %s in %s", lit, out)
		}
	}
	if !strings.Contains(out, "keep1") || !strings.Contains(out, `"otp_enabled":true`) {
		t.Errorf("over-redacted: %s", out)
	}

	strs := []struct{ in, want string }{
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
		// Round 4 review: unclosed quote on a command word, deep nesting,
		// requoting, ANSI-C quoting.
		{"sh -c 'mysql -p hunter2", "sh -c 'mysql -p " + P},
		{`bash -c "mysql -p hunter2`, `bash -c "mysql -p ` + P},
		{"ssh h 'mysql -p hunter2", "ssh h 'mysql -p " + P},
		{`sh -c "mysql -pS3cret`, `sh -c "mysql -p` + P},
		{"sh -c 'curl -b sess=abc http://x", "sh -c 'curl -b " + P + " http://x"},
		{"mysql -p 'hunter2", "mysql -p '" + P},
		{`sh -c 'a '\'' mysql -p hunter2'`, `sh -c 'a '\'' mysql -p ` + P + `'`},
		{`sh -c "mysql -p \"a b\" db"`, `sh -c "mysql -p ` + P + ` db"`},
		{"mysql -p $'a\\'b hunter2'", "mysql -p " + P},
		{"sh -c $'mysql -p x'", "sh -c $'mysql -p " + P + "'"},
		{"mysql -p $'unclosed", "mysql -p $'" + P},
		// #779: secret pairs in a query string.
		{"curl 'https://h/x?a=b&pw=hunter2'", "curl 'https://h/x?a=b&pw=" + P + "'"},
		{"curl 'u?x=1&token=abc&y=2'", "curl 'u?x=1&token=" + P + "&y=2'"},
		{"https://s3/o?X-Amz-Signature=abc123&X-Amz-Date=1", "https://s3/o?X-Amz-Signature=" + P + "&X-Amz-Date=1"},
		{"https://h/x?page=2&sort=asc", "https://h/x?page=2&sort=asc"},
	}
	for _, c := range strs {
		if got := String(c.in); got != c.want {
			t.Errorf("String(%q) = %q, want %q", c.in, got, c.want)
		}
		// Idempotent: the hub re-scrubs agentd's scrubbed config and
		// mergeScrubbed compares scrubbed forms.
		if once := String(c.in); String(once) != once {
			t.Errorf("String not idempotent for %q: %q then %q", c.in, once, String(once))
		}
	}

	// Past maxShortDepth levels a quoted command line is redacted whole.
	deep := "mysql -p hunter2"
	for i := 0; i < 10; i++ {
		deep = "sh -c " + strconv.Quote(deep)
	}
	if out := String(deep); strings.Contains(out, "hunter2") || String(out) != out {
		t.Errorf("deep nesting leaked or is not idempotent: %s", out)
	}

	argv := []struct{ in, want []any }{
		{[]any{"--passphrase", "x"}, []any{"--passphrase", P}},
		{[]any{"--jwt", "x"}, []any{"--jwt", P}},
		{[]any{"--pw", "x"}, []any{"--pw", P}},
		{[]any{"--otp", 123456.0}, []any{"--otp", P}},
		{[]any{"mysql", "-p", "hunter2"}, []any{"mysql", "-p", P}},
		{[]any{"mysql", "-p", 123456.0}, []any{"mysql", "-p", P}},
		{[]any{"mysql", "-phunter2"}, []any{"mysql", "-p" + P}},
		{[]any{"/usr/bin/sshpass", "-p=x", "ssh"}, []any{"/usr/bin/sshpass", "-p=" + P, "ssh"}},
		{[]any{"redis-cli", "-a", "hunter2"}, []any{"redis-cli", "-a", P}},
		{[]any{"curl", "-b", "session=abc"}, []any{"curl", "-b", P}},
		{[]any{"mysql", "-p", "-v"}, []any{"mysql", "-p", "-v"}},
		{[]any{"mysql", "-p"}, []any{"mysql", "-p"}},
		{[]any{"curl", "-b", ""}, []any{"curl", "-b", ""}},
		{[]any{"ssh", "-p", "2222"}, []any{"ssh", "-p", "2222"}},
		{[]any{"ssh", "-p", 2222.0}, []any{"ssh", "-p", 2222.0}},
		{[]any{"claude", "-p", "fix it"}, []any{"claude", "-p", "fix it"}},
		{[]any{"git", "checkout", "-b", "feat"}, []any{"git", "checkout", "-b", "feat"}},
		{[]any{"gcc", "-pthread"}, []any{"gcc", "-pthread"}},
		{[]any{"mysql", "-e", "q", "&&", "ssh", "-p", "22"}, []any{"mysql", "-e", "q", "&&", "ssh", "-p", "22"}},
		{[]any{"-p", "x"}, []any{"-p", "x"}},
		{[]any{"mysql -u root", "-p", "hunter2"}, []any{"mysql -u root", "-p", P}},
		{[]any{"sh", "-c", "mysql -u root -p", "hunter2"}, []any{"sh", "-c", "mysql -u root -p", P}},
		{[]any{"sh", "-c", "mysql -px"}, []any{"sh", "-c", "mysql -p" + P}},
		{[]any{"(mysql", "-p", "x"}, []any{"(mysql", "-p", P}},
		{[]any{"mysql", "-p-x"}, []any{"mysql", "-p" + P}},
		{[]any{"mysql", "-p", nil, "x"}, []any{"mysql", "-p", nil, "x"}},
		// Round 3 review: an argv element is one word, replaced whole.
		{[]any{"mysql", "-p", "hun ter2"}, []any{"mysql", "-p", P}},
		{[]any{"mysql", "-p", "pa;ss"}, []any{"mysql", "-p", P}},
		{[]any{"mysql", "-p", "a&b|c`d\ne"}, []any{"mysql", "-p", P}},
		{[]any{"mysql", "-p", "(x"}, []any{"mysql", "-p", P}},
		{[]any{"mysql", "-p", " "}, []any{"mysql", "-p", P}},
		{[]any{"mysql", "-pab cd"}, []any{"mysql", "-p" + P}},
		{[]any{"redis-cli", "-a", "a b"}, []any{"redis-cli", "-a", P}},
		{[]any{"curl", "-b", "sid=a b"}, []any{"curl", "-b", P}},
		{[]any{"mysql", "-p", 5.0}, []any{"mysql", "-p", P}},
		{[]any{"mysql", "-p", []any{"a"}, "b"}, []any{"mysql", "-p", []any{"a"}, "b"}},
		{[]any{"sh", "-c", "mysql -p 'a b'"}, []any{"sh", "-c", "mysql -p " + P}},
		// Round 4 review: separators inside an element are data.
		{[]any{"mysql", "-e", "select 1; select 2", "-p", "L"}, []any{"mysql", "-e", "select 1; select 2", "-p", P}},
		{[]any{"mysql", "-e", "a|b", "-pL"}, []any{"mysql", "-e", "a|b", "-p" + P}},
		{[]any{"mysql", "-e", "(x)", "-p", "L"}, []any{"mysql", "-e", "(x)", "-p", P}},
		{[]any{"mysql", "-e", "a\nb", "-p", "L"}, []any{"mysql", "-e", "a\nb", "-p", P}},
		{[]any{"curl", "-H", "X: a;b", "-b", "L"}, []any{"curl", "-H", "X: a;b", "-b", P}},
		{[]any{"redis-cli", "-e", "a&b", "-a", "L"}, []any{"redis-cli", "-e", "a&b", "-a", P}},
		{[]any{"mysql", "--init-command=set a=1; set b=2", "-p", "L"}, []any{"mysql", "--init-command=set a=1; set b=2", "-p", P}},
		{[]any{"sh", "-c", "'mysql -p hunter2"}, []any{"sh", "-c", "'mysql -p " + P}},
		{[]any{"mysql", "-p", "", "db"}, []any{"mysql", "-p", "", "db"}},
		// Only a separator element ends the segment.
		{[]any{"mysql", "-e", "q", ";", "ssh", "-p", "22"}, []any{"mysql", "-e", "q", ";", "ssh", "-p", "22"}},
	}
	for _, c := range argv {
		if got, want := string(mustJSON(Tree(c.in))), string(mustJSON(c.want)); got != want {
			t.Errorf("Tree(%v) = %s, want %s", c.in, got, want)
		}
	}
}

// The short-flag scan must stay linear: round 2 measured 32s for 40KB of
// "-p x " with the earlier per-match prefix rescan.
// shortFlagsInput builds the TestShortFlagsLinear workload for n repeats: a
// String input of n "-p x -a y " groups and a Tree argv of n "-p x" pairs.
func shortFlagsInput(n int) (string, []any) {
	s := "mysql " + strings.Repeat("-p x -a y ", n)
	argv := make([]any, 0, 2*n+1)
	argv = append(argv, "mysql")
	for i := 0; i < n; i++ {
		argv = append(argv, "-p", "x")
	}
	return s, argv
}

// cpuTime returns the process's user+system CPU time. Unlike wall time it
// doesn't count time spent descheduled, so an oversubscribed machine doesn't
// inflate one measurement more than another.
func cpuTime(t *testing.T) time.Duration {
	t.Helper()
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		t.Fatalf("getrusage: %v", err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// timeShortFlags returns the CPU time of one String+Tree pass over a
// shortFlagsInput workload.
func timeShortFlags(t *testing.T, s string, argv []any) time.Duration {
	t.Helper()
	runtime.GC() // don't bill an earlier run's garbage to this one
	start := cpuTime(t)
	if out := String(s); strings.Contains(out, "-p x ") {
		t.Fatal("not redacted")
	}
	Tree(argv)
	return cpuTime(t) - start
}

// The short-flag scan must stay linear: a per-match prefix rescan once made it
// quadratic (32s for 40KB). An absolute wall-clock bound flaked under -race and
// on loaded machines (#784), so this compares growth instead: a 4x larger
// input takes ~4x as long when linear and ~16x when quadratic. A ratio is
// immune to constant-factor slowdowns like -race (~50x here) or a slow
// machine. To keep it immune to load too, it measures CPU time rather than
// wall time, and the two sizes are timed interleaved, each keeping its
// fastest run.
func TestShortFlagsLinear(t *testing.T) {
	const (
		growth   = 4
		maxRatio = 10.0
	)
	// Grow the base size until a run is well clear of timer granularity and
	// fixed costs, so the ratio isn't dominated by them. Under -race (~50x
	// slower) it stops at once.
	n := 250
	for n < 4000 {
		s, argv := shortFlagsInput(n)
		if min(timeShortFlags(t, s, argv), timeShortFlags(t, s, argv)) >= 20*time.Millisecond {
			break
		}
		n *= 2
	}
	smallS, smallArgv := shortFlagsInput(n)
	largeS, largeArgv := shortFlagsInput(growth * n)
	small, large := time.Duration(1<<62), time.Duration(1<<62)
	for i := 0; i < 3; i++ {
		small = min(small, timeShortFlags(t, smallS, smallArgv))
		large = min(large, timeShortFlags(t, largeS, largeArgv))
	}
	ratio := float64(large) / float64(small)
	if ratio >= maxRatio {
		t.Errorf("short-flag scan not linear: n=%d took %v, n=%d took %v (ratio %.1f, want < %.0f; linear ~%d, quadratic ~%d)",
			n, small, growth*n, large, ratio, maxRatio, growth, growth*growth)
	}
	t.Logf("n=%d: %v, n=%d: %v, ratio %.1f", n, small, growth*n, large, ratio)
}

// FuzzStringIdempotent checks that String never panics and that scrubbing a
// scrubbed string changes nothing (the hub re-scrubs agentd's output, and
// agentd's mergeScrubbed compares scrubbed forms).
func FuzzStringIdempotent(f *testing.F) {
	for _, s := range []string{
		"mysql -u root -p hunter2 db", `sh -c "bash -c 'mysql -px'"`, "echo it's done; mysql -p x",
		"mysql -p $'a\\'b c'", "mysql -u r \\\r\n -p x", "x=$(mysql -p y)", "--pw x; ssh -p 22 h",
		"curl -b 'a=1; b' -H 'Cookie: z' u?a=b&pw=x", `sh -c 'a '\'' mysql -p hunter2'`, "\\", `"'$'`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		once := String(s)
		if twice := String(once); twice != once {
			t.Errorf("not idempotent for %q:\n once:  %q\n twice: %q", s, once, twice)
		}
	})
}

// #780: typed containers are redacted, keeping their type where values fit.
func TestTreeTypedContainers(t *testing.T) {
	P := Placeholder
	type label string
	cases := []struct {
		name     string
		in, want any
	}{
		{"map[string]string", map[string]string{"password": "z", "user": "u"}, map[string]string{"password": P, "user": "u"}},
		{"named key type", map[label]string{"token": "z"}, map[label]string{"token": P}},
		{"[]map[string]any", []map[string]any{{"token": "x", "n": 1.0}}, []map[string]any{{"token": P, "n": 1.0}}},
		{"map[string][]string", map[string][]string{"args": {"--password", "x"}}, map[string][]string{"args": {"--password", P}}},
		{"array", [2]string{"--jwt", "x"}, [2]string{"--jwt", P}},
		{"map[string]int falls back", map[string]int{"pw": 1234, "n": 1}, map[string]any{"pw": P, "n": 1}},
		{"nil map", map[string]string(nil), map[string]string(nil)},
		{"[]byte untouched", []byte("password=x"), []byte("password=x")},
		{"int keys untouched", map[int]string{1: "x"}, map[int]string{1: "x"}},
	}
	for _, c := range cases {
		got := Tree(c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: Tree(%#v) = %#v, want %#v", c.name, c.in, got, c.want)
		}
	}
	in := map[string]string{"password": "z"}
	Tree(in)
	if in["password"] != "z" {
		t.Error("input mutated")
	}
}

func TestTreeTypedStringSlice(t *testing.T) {
	in := []string{"run", "--password", "hunter2", "--token=abc", "--model", "x"}
	got, ok := Tree(in).([]string)
	if !ok {
		t.Fatalf("Tree([]string) returned %T, want []string", Tree(in))
	}
	want := []string{"run", "--password", Placeholder, "--token=" + Placeholder, "--model", "x"}
	if string(mustJSON(got)) != string(mustJSON(want)) {
		t.Errorf("Tree([]string) = %v, want %v", got, want)
	}
	if in[2] != "hunter2" {
		t.Error("input mutated")
	}
	nested := string(mustJSON(Tree(map[string]any{"args": []string{"--jwt", "abc"}})))
	if strings.Contains(nested, "abc") {
		t.Errorf("nested []string leaked: %s", nested)
	}
	if got := Tree([]string(nil)).([]string); got != nil {
		t.Errorf("Tree([]string(nil)) = %#v, want nil", got)
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }
