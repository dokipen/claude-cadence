package hub

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNewConnectedAgentStoresRedactedReport(t *testing.T) {
	params := &RegisterParams{
		Name:       "a",
		Version:    "1.2.3",
		Hostname:   "host1",
		OS:         "linux",
		Arch:       "amd64",
		ConfigPath: "/etc/agentd.yaml",
		Config: json.RawMessage(`{"auth":{"token":"lit-secret","token_env_var":"ENV_T"},
			"profiles":{"p":{"command":"run --token=lit2"}}}`),
	}
	a := NewConnectedAgent("a", nil, params)
	rep := a.Config()
	if rep.Meta.Version != "1.2.3" || rep.Meta.Hostname != "host1" || rep.Meta.OS != "linux" || rep.Meta.Arch != "amd64" || rep.Path != "/etc/agentd.yaml" {
		t.Fatalf("meta/path wrong: %+v", rep)
	}
	b, _ := json.Marshal(rep.Config)
	s := string(b)
	if strings.Contains(s, "lit-secret") || strings.Contains(s, "lit2") {
		t.Errorf("stored report leaks secrets: %s", s)
	}
	if !strings.Contains(s, "ENV_T") {
		t.Errorf("env var name dropped: %s", s)
	}
}

func TestNewConnectedAgentIgnoresOversizedOrMalformedReport(t *testing.T) {
	big := `{"x":"` + strings.Repeat("a", MaxConfigReportBytes) + `"}`
	for name, raw := range map[string]string{"big": big, "malformed": `{nope`, "array": `[1]`, "null": `null`} {
		a := NewConnectedAgent("a", nil, &RegisterParams{Name: "a", Version: "v", Config: json.RawMessage(raw)})
		if a.Config().Config != nil {
			t.Errorf("%s: expected nil config", name)
		}
		if a.Meta().Version != "v" {
			t.Errorf("%s: registration meta should still be stored", name)
		}
	}
}

func TestNewConnectedAgentConfigYAMLSource(t *testing.T) {
	const jsonCfg = `{"auth":{"token":"json-secret","mode":"token"}}`
	fileYAML := "# previous token: comment-secret\nauth:\n  mode: token\n  token: file-secret # set by hand\n"
	big := "x: " + strings.Repeat("a", MaxConfigReportBytes) + "\n"

	cases := []struct {
		name       string
		params     RegisterParams
		wantSource string
		wantIn     []string
	}{
		{"file", RegisterParams{Config: json.RawMessage(jsonCfg), ConfigYAML: fileYAML}, ConfigSourceFile,
			[]string{"# set by hand", "mode: token", "token: '[REDACTED]'", "# previous token: [REDACTED]"}},
		{"file without json", RegisterParams{ConfigYAML: fileYAML}, ConfigSourceFile, []string{"# set by hand"}},
		{"json only", RegisterParams{Config: json.RawMessage(jsonCfg)}, ConfigSourceParsed,
			[]string{"auth:\n  mode: token\n  token: '[REDACTED]'"}},
		{"invalid yaml falls back", RegisterParams{Config: json.RawMessage(jsonCfg), ConfigYAML: "a: [unclosed"}, ConfigSourceParsed, []string{"mode: token"}},
		{"oversized yaml falls back", RegisterParams{Config: json.RawMessage(jsonCfg), ConfigYAML: big}, ConfigSourceParsed, []string{"mode: token"}},
		{"nothing", RegisterParams{}, "", nil},
		{"invalid yaml, no json", RegisterParams{ConfigYAML: "a: [unclosed"}, "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.params.Name = "a"
			rep := NewConnectedAgent("a", nil, &tc.params).Config()
			if rep.Source != tc.wantSource {
				t.Fatalf("source = %q, want %q", rep.Source, tc.wantSource)
			}
			if tc.wantSource == "" && rep.YAML != "" {
				t.Fatalf("expected no yaml, got %q", rep.YAML)
			}
			for _, leak := range []string{"json-secret", "file-secret", "comment-secret"} {
				if strings.Contains(rep.YAML, leak) {
					t.Errorf("yaml leaks %s:\n%s", leak, rep.YAML)
				}
			}
			for _, want := range tc.wantIn {
				if !strings.Contains(rep.YAML, want) {
					t.Errorf("yaml missing %q:\n%s", want, rep.YAML)
				}
			}
		})
	}
}

func TestNewConnectedAgentRedactsMetaStrings(t *testing.T) {
	a := NewConnectedAgent("a", nil, &RegisterParams{
		Name:       "a",
		Hostname:   "https://u:pw@host",
		ConfigPath: "/etc/x --token=lit9",
	})
	rep := a.Config()
	if strings.Contains(rep.Meta.Hostname, "pw") || strings.Contains(rep.Path, "lit9") {
		t.Errorf("meta not redacted: %+v", rep)
	}
}
