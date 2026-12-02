package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	secretAuthToken   = "auth-secret-token-1111"
	secretHubToken    = "hub-secret-token-2222"
	secretRoleID      = "role-id-3333"
	secretSecretID    = "secret-id-4444"
	secretVaultPath   = "secret/data/agentd/github/repo"
	secretAPIKey      = "sk-abcdefghijklmnopqrstuvwxyz"
	secretURLUserinfo = "hubuser:hubpass5555"
)

// storedYAML is a config holding every kind of secret Redacted hides.
const storedYAML = `# operator comment
root_dir: /srv/agentd
profiles:
  dev:
    command: claude --api-key=` + secretAPIKey + ` {{.ExtraArgs}}
    repo: https://github.com/example/repo
    description: dev profile
    vault_secret: ` + secretVaultPath + `
auth:
  mode: token
  token: ` + secretAuthToken + `
vault:
  address: https://vault.example.com
  auth_method: approle
  role_id: ` + secretRoleID + `
  secret_id: ` + secretSecretID + `
hub:
  url: wss://` + secretURLUserinfo + `@hub.example.com/ws
  name: test-agent
  token: ` + secretHubToken + `
`

var allSecrets = []string{secretAuthToken, secretHubToken, secretRoleID, secretSecretID, secretVaultPath, secretAPIKey, secretURLUserinfo}

// setupConfig writes content to a config file in a fresh directory.
func setupConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agentd.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// redactedDoc returns the redacted report of the config at path, after mutate,
// as the JSON document the hub would send back.
func redactedDoc(t *testing.T, path string, mutate func(m map[string]any)) []byte {
	t.Helper()
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	m := cfg.Redacted()
	if mutate != nil {
		mutate(m)
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sub(m map[string]any, keys ...string) map[string]any {
	for _, k := range keys {
		m = m[k].(map[string]any)
	}
	return m
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// assertOnlyFiles checks dir holds exactly the named files (no temp leftovers).
func assertOnlyFiles(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("dir contents = %v, want %v", got, want)
	}
}

func TestWrite_RedactedRoundTripPreservesSecrets(t *testing.T) {
	path := setupConfig(t, storedYAML)
	doc := redactedDoc(t, path, func(m map[string]any) {
		sub(m, "log")["level"] = "debug"
	})
	if !strings.Contains(string(doc), RedactedPlaceholder) {
		t.Fatal("test setup: redacted doc should contain placeholders")
	}
	for _, s := range allSecrets {
		if strings.Contains(string(doc), s) {
			t.Fatalf("test setup: redacted doc leaks %q", s)
		}
	}

	res, err := Write(path, doc)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !res.BackupCreated {
		t.Error("expected BackupCreated")
	}

	written := readFile(t, path)
	if strings.Contains(written, RedactedPlaceholder) {
		t.Errorf("placeholder written to config:\n%s", written)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load written config: %v", err)
	}
	if cfg.Log.Level != "debug" {
		t.Errorf("log.level = %q, want debug", cfg.Log.Level)
	}
	checks := map[string][2]string{
		"auth.token":        {cfg.Auth.Token, secretAuthToken},
		"hub.token":         {cfg.Hub.Token, secretHubToken},
		"hub.url":           {cfg.Hub.URL, "wss://" + secretURLUserinfo + "@hub.example.com/ws"},
		"vault.role_id":     {cfg.Vault.RoleID, secretRoleID},
		"vault.secret_id":   {cfg.Vault.SecretID, secretSecretID},
		"dev.vault_secret":  {cfg.Profiles["dev"].VaultSecret, secretVaultPath},
		"dev.command":       {cfg.Profiles["dev"].Command, "claude --api-key=" + secretAPIKey + " {{.ExtraArgs}}"},
		"dev.repo":          {cfg.Profiles["dev"].Repo, "https://github.com/example/repo"},
		"dev.description":   {cfg.Profiles["dev"].Description, "dev profile"},
		"vault.address":     {cfg.Vault.Address, "https://vault.example.com"},
		"cleanup.reap (ok)": {cfg.Cleanup.RawReapInterval, "30s"},
	}
	for field, c := range checks {
		if c[0] != c[1] {
			t.Errorf("%s = %q, want %q", field, c[0], c[1])
		}
	}

	if got := readFile(t, path+BackupSuffix); got != storedYAML {
		t.Errorf("backup does not match previous config:\n%s", got)
	}
	for _, p := range []string{path, path + BackupSuffix} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %v, want 0600", filepath.Base(p), fi.Mode().Perm())
		}
	}
	assertOnlyFiles(t, filepath.Dir(path), "agentd.yaml", "agentd.yaml.bak")

	// The redacted view returned to the hub must not leak secrets.
	view, _ := json.Marshal(res.Config.Redacted())
	for _, s := range allSecrets {
		if strings.Contains(string(view), s) {
			t.Errorf("result view leaks %q", s)
		}
	}
}

func TestWrite_ChangedSecretIsWritten(t *testing.T) {
	path := setupConfig(t, storedYAML)
	doc := redactedDoc(t, path, func(m map[string]any) {
		sub(m, "auth")["token"] = "new-auth-token"
	})
	if _, err := Write(path, doc); err != nil {
		t.Fatalf("Write: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.Token != "new-auth-token" {
		t.Errorf("auth.token = %q, want new value", cfg.Auth.Token)
	}
	if cfg.Hub.Token != secretHubToken {
		t.Errorf("unchanged hub.token not preserved")
	}
}

func TestWrite_RejectsAndWritesNothing(t *testing.T) {
	pluginFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(pluginFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		mutate  func(m map[string]any)
		raw     string // used instead of mutate when set
		wantErr string
	}{
		{name: "not an object", raw: `"hello"`, wantErr: "parsing config file"},
		{name: "empty", raw: ``, wantErr: "hub section"},
		{name: "unknown key", mutate: func(m map[string]any) { m["bogus_key"] = 1 }, wantErr: "bogus_key"},
		{name: "no profiles", mutate: func(m map[string]any) { m["profiles"] = map[string]any{} }, wantErr: "at least one profile"},
		{name: "empty command", mutate: func(m map[string]any) { sub(m, "profiles", "dev")["command"] = "" }, wantErr: "command is required"},
		{name: "bad template", mutate: func(m map[string]any) { sub(m, "profiles", "dev")["command"] = "claude {{.Broken" }, wantErr: "not a valid template"},
		{name: "relative plugin_dir", mutate: func(m map[string]any) { sub(m, "profiles", "dev")["plugin_dir"] = "rel/dir" }, wantErr: "absolute path"},
		{name: "missing plugin_dir", mutate: func(m map[string]any) { sub(m, "profiles", "dev")["plugin_dir"] = "/nonexistent/agentd/plugins" }, wantErr: "not an existing directory"},
		{name: "plugin_dir is a file", mutate: func(m map[string]any) { sub(m, "profiles", "dev")["plugin_dir"] = pluginFile }, wantErr: "not an existing directory"},
		{name: "relative root_dir", mutate: func(m map[string]any) { m["root_dir"] = "srv" }, wantErr: "root_dir must be an absolute path"},
		{name: "repo without root_dir", mutate: func(m map[string]any) { m["root_dir"] = "" }, wantErr: "repo requires root_dir"},
		{name: "bad duration", mutate: func(m map[string]any) { sub(m, "cleanup")["stale_session_ttl"] = "soon" }, wantErr: "stale_session_ttl"},
		{name: "bad auth mode", mutate: func(m map[string]any) { sub(m, "auth")["mode"] = "magic" }, wantErr: "invalid auth mode"},
		{
			name: "placeholder for new profile secret",
			mutate: func(m map[string]any) {
				sub(m, "profiles")["new"] = map[string]any{"command": "x", "vault_secret": RedactedPlaceholder}
			},
			wantErr: "profiles.new.vault_secret",
		},
		{
			name:    "placeholder inside secret value",
			mutate:  func(m map[string]any) { sub(m, "hub")["token"] = "prefix-" + RedactedPlaceholder },
			wantErr: "hub.token",
		},
		{
			name: "edited scrubbed command keeps placeholder",
			mutate: func(m map[string]any) {
				p := sub(m, "profiles", "dev")
				p["command"] = p["command"].(string) + " --verbose"
			},
			wantErr: "profiles.dev.command",
		},
		{
			name: "renamed profile keeps placeholder",
			mutate: func(m map[string]any) {
				profs := sub(m, "profiles")
				profs["renamed"] = profs["dev"]
				delete(profs, "dev")
			},
			wantErr: "profiles.renamed.",
		},
		{
			name:    "hub removed",
			mutate:  func(m map[string]any) { delete(m, "hub") },
			wantErr: "hub section",
		},
		{
			name:    "hub url changed keeping token",
			mutate:  func(m map[string]any) { sub(m, "hub")["url"] = "wss://evil.example.com/ws" },
			wantErr: "hub.url cannot be changed remotely",
		},
		{
			name: "hub url changed with env token",
			mutate: func(m map[string]any) {
				h := sub(m, "hub")
				h["url"] = "wss://evil.example.com/ws"
				h["token"] = ""
				h["token_env_var"] = "HUB_AGENT_TOKEN"
			},
			wantErr: "hub.url cannot be changed remotely",
		},
		{
			name:    "hub api_url added",
			mutate:  func(m map[string]any) { sub(m, "hub")["api_url"] = "https://evil.example.com/api/v1" },
			wantErr: "hub.api_url",
		},
		{
			name:    "hub identity_file added",
			mutate:  func(m map[string]any) { sub(m, "hub")["identity_file"] = "/srv/other-agentd/hub-identity.key" },
			wantErr: "hub.identity_file",
		},
		{
			name:    "session dir moves the default identity key",
			mutate:  func(m map[string]any) { sub(m, "session")["dir"] = "/srv/other-agentd/sessions" },
			wantErr: "hub.identity_file",
		},
		{
			name:    "vault address changed keeping credentials",
			mutate:  func(m map[string]any) { sub(m, "vault")["address"] = "https://evil.example.com" },
			wantErr: "vault.address cannot be changed remotely",
		},
		{
			name: "vault address changed with new credentials",
			mutate: func(m map[string]any) {
				v := sub(m, "vault")
				v["address"] = "https://evil.example.com"
				v["role_id"], v["secret_id"] = "r", "s"
			},
			wantErr: "vault.address cannot be changed remotely",
		},
		{
			name:    "vault removed",
			mutate:  func(m map[string]any) { delete(m, "vault"); delete(sub(m, "profiles", "dev"), "vault_secret") },
			wantErr: "vault section",
		},
		{
			name:    "inherit_env added to profile",
			mutate:  func(m map[string]any) { sub(m, "profiles", "dev")["inherit_env"] = []any{"HUB_AGENT_TOKEN"} },
			wantErr: "profiles.dev.inherit_env cannot be changed remotely",
		},
		{
			name: "new profile with inherit_env",
			mutate: func(m map[string]any) {
				sub(m, "profiles")["new"] = map[string]any{"command": "x", "inherit_env": []any{"VAULT_TOKEN"}}
			},
			wantErr: "profiles.new.inherit_env cannot be changed remotely",
		},
		{
			name:    "placeholder in non-secret field",
			mutate:  func(m map[string]any) { sub(m, "log")["path"] = RedactedPlaceholder },
			wantErr: "unresolved",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := setupConfig(t, storedYAML)
			doc := []byte(tt.raw)
			if tt.mutate != nil {
				doc = redactedDoc(t, path, tt.mutate)
			}
			_, err := Write(path, doc)
			var verr *ValidationError
			if !errors.As(err, &verr) {
				t.Fatalf("err = %v (%T), want *ValidationError", err, err)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %q, want it to contain %q", err, tt.wantErr)
			}
			for _, s := range allSecrets {
				if strings.Contains(err.Error(), s) {
					t.Errorf("error leaks secret %q", s)
				}
			}
			if got := readFile(t, path); got != storedYAML {
				t.Error("config file was modified")
			}
			assertOnlyFiles(t, filepath.Dir(path), "agentd.yaml")
		})
	}
}

func TestWrite_NoAuthTokenStoredRejectsPlaceholder(t *testing.T) {
	path := setupConfig(t, "profiles:\n  dev:\n    command: echo\n")
	doc := redactedDoc(t, path, func(m map[string]any) {
		sub(m, "auth")["mode"] = "token"
		sub(m, "auth")["token"] = RedactedPlaceholder
	})
	if _, err := Write(path, doc); err == nil || !strings.Contains(err.Error(), "auth.token") {
		t.Fatalf("err = %v, want auth.token rejection", err)
	}
}

func TestWrite_NewFileNoBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agentd.yaml")
	res, err := Write(path, []byte(`{"profiles":{"dev":{"command":"echo hi"}}}`))
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if res.BackupCreated {
		t.Error("BackupCreated should be false when no config existed")
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}
	assertOnlyFiles(t, filepath.Dir(path), "agentd.yaml")
}

// The hub's config editor submits the Redacted view back; plugin_sync must
// survive that round trip, both at its default and when changed.
func TestWrite_PluginSyncRoundTrip(t *testing.T) {
	path := setupConfig(t, storedYAML)

	if _, err := Write(path, redactedDoc(t, path, nil)); err != nil {
		t.Fatalf("Write default: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.PluginSync.Interval != DefaultPluginSyncInterval {
		t.Fatalf("Interval = %v, want default %v", cfg.PluginSync.Interval, DefaultPluginSyncInterval)
	}

	doc := redactedDoc(t, path, func(m map[string]any) { sub(m, "plugin_sync")["interval"] = "1m" })
	if _, err := Write(path, doc); err != nil {
		t.Fatalf("Write 1m: %v", err)
	}
	if cfg, err = Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.PluginSync.Interval != time.Minute {
		t.Fatalf("Interval = %v, want 1m", cfg.PluginSync.Interval)
	}

	doc = redactedDoc(t, path, func(m map[string]any) { sub(m, "plugin_sync")["interval"] = "0s" })
	if _, err := Write(path, doc); err != nil {
		t.Fatalf("Write 0s: %v", err)
	}
	if cfg, err = Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.PluginSync.Interval != 0 {
		t.Fatalf("Interval = %v, want 0 (disabled)", cfg.PluginSync.Interval)
	}
}

func TestWrite_FollowsSymlink(t *testing.T) {
	path := setupConfig(t, storedYAML)
	link := filepath.Join(t.TempDir(), "link.yaml")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	doc := redactedDoc(t, link, func(m map[string]any) { sub(m, "log")["level"] = "warn" })
	if _, err := Write(link, doc); err != nil {
		t.Fatalf("Write: %v", err)
	}
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Error("symlink was replaced by a regular file")
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Log.Level != "warn" {
		t.Errorf("target not updated: log.level = %q", cfg.Log.Level)
	}
	if _, err := os.Stat(path + BackupSuffix); err != nil {
		t.Errorf("backup not written next to target: %v", err)
	}
}

func TestRevert_RestoresBackupAndIsReversible(t *testing.T) {
	path := setupConfig(t, storedYAML)
	doc := redactedDoc(t, path, func(m map[string]any) { sub(m, "log")["level"] = "debug" })
	if _, err := Write(path, doc); err != nil {
		t.Fatalf("Write: %v", err)
	}
	v2 := readFile(t, path)

	res, err := Revert(path)
	if err != nil {
		t.Fatalf("Revert: %v", err)
	}
	if !res.BackupCreated {
		t.Error("revert should back up the config it replaces")
	}
	if got := readFile(t, path); got != storedYAML {
		t.Errorf("revert did not restore original bytes (comments included):\n%s", got)
	}
	if got := readFile(t, path+BackupSuffix); got != v2 {
		t.Error("revert should keep the replaced config as the new backup")
	}
	if res.Config.Auth.Token != secretAuthToken {
		t.Error("reverted config not returned")
	}

	// Reverting again swaps back.
	if _, err := Revert(path); err != nil {
		t.Fatalf("second Revert: %v", err)
	}
	if got := readFile(t, path); got != v2 {
		t.Error("second revert did not restore written config")
	}
	assertOnlyFiles(t, filepath.Dir(path), "agentd.yaml", "agentd.yaml.bak")
}

func TestRevert_NoBackup(t *testing.T) {
	path := setupConfig(t, storedYAML)
	if _, err := Revert(path); !errors.Is(err, ErrNoBackup) {
		t.Fatalf("err = %v, want ErrNoBackup", err)
	}
	if got := readFile(t, path); got != storedYAML {
		t.Error("config file was modified")
	}
}

func TestRevert_InvalidBackupWritesNothing(t *testing.T) {
	path := setupConfig(t, storedYAML)
	if err := os.WriteFile(path+BackupSuffix, []byte("profiles: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Revert(path)
	var verr *ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("err = %v, want *ValidationError", err)
	}
	if got := readFile(t, path); got != storedYAML {
		t.Error("config file was modified")
	}
	if got := readFile(t, path+BackupSuffix); got != "profiles: {}\n" {
		t.Error("backup was modified")
	}
	assertOnlyFiles(t, filepath.Dir(path), "agentd.yaml", "agentd.yaml.bak")
}

func TestParseStrict_ErrorsDoNotEchoValues(t *testing.T) {
	_, err := ParseStrict([]byte("profiles:\n  dev:\n    command: echo\npty:\n  buffer_size: supersecretvalue\n"))
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "supersecretvalue") {
		t.Errorf("parse error echoes value: %v", err)
	}
}

func TestParseStrict_RejectsUnknownKeysParseIgnores(t *testing.T) {
	doc := []byte("profiles:\n  dev:\n    command: echo\nunknown_key: 1\n")
	if _, err := Parse(doc); err != nil {
		t.Errorf("Parse should ignore unknown keys: %v", err)
	}
	if _, err := ParseStrict(doc); err == nil || !strings.Contains(err.Error(), "unknown_key") {
		t.Errorf("ParseStrict err = %v, want unknown key rejection", err)
	}
}

func TestWrite_RotatedSecretsSameDestinationAccepted(t *testing.T) {
	path := setupConfig(t, storedYAML)
	doc := redactedDoc(t, path, func(m map[string]any) {
		sub(m, "hub")["token"] = "new-hub-token"
		v := sub(m, "vault")
		v["role_id"] = "new-role"
		v["secret_id"] = "new-secret"
	})
	if _, err := Write(path, doc); err != nil {
		t.Fatalf("Write: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Hub.Token != "new-hub-token" || cfg.Vault.SecretID != "new-secret" {
		t.Errorf("rotated secrets not written: hub=%q vault=%q", cfg.Hub.Token, cfg.Vault.SecretID)
	}
}

func TestWrite_PreservesFileMode(t *testing.T) {
	path := setupConfig(t, storedYAML)
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	doc := redactedDoc(t, path, func(m map[string]any) { sub(m, "log")["level"] = "debug" })
	if _, err := Write(path, doc); err != nil {
		t.Fatalf("Write: %v", err)
	}
	for _, p := range []string{path, path + BackupSuffix} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		want := os.FileMode(0o640)
		if p != path {
			want = 0o600 // backup keeps only owner bits
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s mode = %v, want %v", filepath.Base(p), fi.Mode().Perm(), want)
		}
	}
}

func TestParseStrict_SanitizesUnmatchedBacktick(t *testing.T) {
	_, err := ParseStrict([]byte("profiles:\n  dev:\n    command: echo\npty:\n  buffer_size: \"ab`cdefgh\"\n"))
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "cdefgh") || strings.Contains(err.Error(), "ab") && strings.Contains(err.Error(), "ab`") {
		t.Errorf("error echoes value: %v", err)
	}
}

func TestParseStrict_SanitizesEscapedNewline(t *testing.T) {
	_, err := ParseStrict([]byte("profiles:\n  dev:\n    command: echo\npty:\n  buffer_size: \"abcd\\nsecretXY\"\n"))
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "secr") || strings.Contains(err.Error(), "abcd") {
		t.Errorf("error echoes value: %v", err)
	}
	if !strings.Contains(err.Error(), "line 5") {
		t.Errorf("error lost line number: %v", err)
	}
}

func TestParse_EmptyDocumentReportsMissingProfiles(t *testing.T) {
	for _, doc := range []string{"", "# only a comment\n"} {
		if _, err := Parse([]byte(doc)); err == nil || !strings.Contains(err.Error(), "at least one profile") {
			t.Errorf("Parse(%q) err = %v, want missing-profile error", doc, err)
		}
	}
}

func TestWrite_RemoteCanDisableConfigWrite(t *testing.T) {
	path := setupConfig(t, storedYAML+"  allow_config_write: true\n")
	doc := redactedDoc(t, path, func(m map[string]any) {
		h := sub(m, "hub")
		if h["allow_config_write"] != true {
			t.Fatalf("redacted view should expose allow_config_write: %v", h)
		}
		h["allow_config_write"] = false
	})
	if _, err := Write(path, doc); err != nil {
		t.Fatalf("Write: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Hub.AllowConfigWrite {
		t.Error("allow_config_write should be off")
	}
}

// TestRedacted_CoversEveryYAMLField guards the Write round trip: the hub edits
// the Redacted view and sends it back, so any yaml field missing from the view
// would be silently dropped from the config on the next write.
func TestRedacted_CoversEveryYAMLField(t *testing.T) {
	cfg := &Config{
		Vault:    &VaultConfig{},
		Hub:      &HubConfig{},
		Profiles: map[string]Profile{"p": {}},
	}
	view := cfg.Redacted()

	var walk func(rt reflect.Type, m map[string]any, prefix string)
	walk = func(rt reflect.Type, m map[string]any, prefix string) {
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			key := strings.Split(f.Tag.Get("yaml"), ",")[0]
			if key == "" || key == "-" {
				continue
			}
			v, ok := m[key]
			if !ok {
				t.Errorf("Redacted() is missing %s%s", prefix, key)
				continue
			}
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			switch {
			case ft.Kind() == reflect.Struct:
				walk(ft, v.(map[string]any), prefix+key+".")
			case ft.Kind() == reflect.Map && ft.Elem().Kind() == reflect.Struct:
				for name, pv := range v.(map[string]any) {
					walk(ft.Elem(), pv.(map[string]any), prefix+key+"."+name+".")
				}
			}
		}
	}
	walk(reflect.TypeOf(Config{}), view, "")
}
