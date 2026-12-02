package redact

import (
	"encoding/json"
	"strings"
	"testing"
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

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }
