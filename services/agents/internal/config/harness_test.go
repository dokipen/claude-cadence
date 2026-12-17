package config

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestInferHarness(t *testing.T) {
	tests := []struct {
		command string
		want    string
	}{
		{"claude --session-id {{.SessionID}} {{.ExtraArgs}}", "claude"},
		{"agy{{if .PluginDir}} --add-dir {{.PluginDir}}{{end}} {{.ExtraArgs}}", "agy"},
		{"codex --full-auto", "codex"},
		{"gemini", "gemini"},
		{"/opt/homebrew/bin/claude --model opus", "claude"},
		{"'/usr/local/bin/agy' -i", "agy"},
		{"env FOO=1 BAR=x claude", "claude"},
		{"FOO=1 agy", "agy"},
		{"env -i PATH=/usr/bin claude", "claude"},
		{"env -u ANTHROPIC_API_KEY --unset X agy -i", "agy"},
		{"exec claude", "claude"},
		{"-claude", ""},
		{"bwrap --bind /a /a -- claude", ""},
		{"bash", ""},
		{"./run-agent.sh", ""},
		{"{{.Binary}} --x", ""},
		{"", ""},
		{"   ", ""},
		{"claude-wrapper", ""},
	}
	for _, tc := range tests {
		if got := InferHarness(tc.command); got != tc.want {
			t.Errorf("InferHarness(%q) = %q, want %q", tc.command, got, tc.want)
		}
	}
}

func TestEffectiveHarness(t *testing.T) {
	tests := []struct {
		name string
		p    Profile
		want string
	}{
		{"explicit wins over command", Profile{Command: "claude", Harness: "agy"}, "agy"},
		{"explicit names a wrapped CLI", Profile{Command: "bwrap -- claude", Harness: "claude"}, "claude"},
		{"inferred from command", Profile{Command: "agy {{.ExtraArgs}}"}, "agy"},
		{"unknown command", Profile{Command: "bash"}, ""},
		{"shell profile not inferred", Profile{Command: "claude", Type: "shell"}, ""},
		{"shell profile with explicit harness", Profile{Command: "x", Type: "shell", Harness: "claude"}, "claude"},
	}
	for _, tc := range tests {
		if got := tc.p.EffectiveHarness(); got != tc.want {
			t.Errorf("%s: EffectiveHarness() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestProfileHarness_ExplicitLoads(t *testing.T) {
	path := writeConfigFile(t, `
profiles:
  wrapped:
    command: "bwrap -- agy {{.ExtraArgs}}"
    harness: agy
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	p := cfg.Profiles["wrapped"]
	if p.Harness != "agy" || p.EffectiveHarness() != "agy" {
		t.Errorf("harness = %q, effective %q; want agy", p.Harness, p.EffectiveHarness())
	}
}

func TestProfileHarness_UnsetIsInferredNotStored(t *testing.T) {
	path := writeConfigFile(t, `
profiles:
  plain:
    command: "claude --model opus"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	p := cfg.Profiles["plain"]
	// The config keeps what the file says; inference happens on report.
	if p.Harness != "" {
		t.Errorf("Harness = %q, want empty (not written back)", p.Harness)
	}
	if got := p.EffectiveHarness(); got != "claude" {
		t.Errorf("EffectiveHarness() = %q, want claude", got)
	}
}

func TestProfileHarness_InvalidRejected(t *testing.T) {
	for _, h := range []string{"Claude", "my harness", "-agy", strings.Repeat("a", 33), "agy;rm"} {
		path := writeConfigFile(t, "profiles:\n  p:\n    command: claude\n    harness: \""+h+"\"\n")
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "harness") {
			t.Errorf("harness %q: Load error = %v, want a harness error", h, err)
		}
	}
}

// The example config names its Antigravity profile agy-agent, which the
// watcher's name rule reads as Claude Code (#869): the reported harness must
// still say agy.
func TestExampleConfigProfileHarnesses(t *testing.T) {
	data, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatalf("reading config.example.yaml: %v", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parsing config.example.yaml: %v", err)
	}
	want := map[string]string{
		"claude-reviewer": "claude",
		"claude-opus":     "claude",
		"agy-agent":       "agy",
	}
	for name, h := range want {
		p, ok := cfg.Profiles[name]
		if !ok {
			t.Errorf("profile %q missing from config.example.yaml", name)
			continue
		}
		if got := p.EffectiveHarness(); got != h {
			t.Errorf("profile %q: EffectiveHarness() = %q, want %q", name, got, h)
		}
	}
}
