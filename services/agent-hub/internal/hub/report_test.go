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
