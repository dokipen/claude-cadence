package session

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
)

// TestExampleConfigProfilesLoadPluginDir renders every profile in
// config.example.yaml that sets plugin_dir and checks the command hands the
// plugin checkout to its harness: --plugin-dir for Claude Code, --add-dir for
// Antigravity (agy), which loads <plugin_dir>/.agents/plugins/cadence/ in
// place. A profile that set plugin_dir but never used it would keep running a
// stale or missing plugin while pluginsync fast-forwarded the checkout.
func TestExampleConfigProfilesLoadPluginDir(t *testing.T) {
	// go test runs in the package dir; config.example.yaml is at the module root.
	data, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatalf("reading config.example.yaml: %v", err)
	}
	var cfg config.Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parsing config.example.yaml: %v", err)
	}

	const pluginDir = "/var/lib/agentd/plugins/claude-cadence"
	m := &Manager{}
	sess := &Session{ID: "test-id", Name: "test-name", WorktreePath: "/wt"}

	sawAgy := false
	for name, p := range cfg.Profiles {
		if p.PluginDir == "" {
			continue
		}
		got, err := m.renderCommand(p.Command, sess, nil, pluginDir)
		if err != nil {
			t.Fatalf("profile %q: renderCommand: %v", name, err)
		}
		fields := strings.Fields(got)
		if len(fields) == 0 {
			t.Errorf("profile %q: command renders empty", name)
			continue
		}
		bin := fields[0]
		var flag string
		switch bin {
		case "claude":
			flag = "--plugin-dir"
		case "agy":
			flag = "--add-dir"
			sawAgy = true
		default:
			// A harness this test does not know (a custom script or a
			// sandbox wrapper): only require that it is handed the plugin
			// dir at all.
			if !strings.Contains(got, "'"+pluginDir+"'") {
				t.Errorf("profile %q: sets plugin_dir but its command %q never uses {{.PluginDir}}", name, got)
			}
			continue
		}
		if want := flag + " '" + pluginDir + "'"; !strings.Contains(got, want) {
			t.Errorf("profile %q: command %q does not contain %q", name, got, want)
		}
		if bin == "agy" && strings.Contains(got, "--plugin-dir") {
			t.Errorf("profile %q: agy has no --plugin-dir flag: %q", name, got)
		}

		// Without plugin_dir the flag must be omitted, not left dangling.
		got, err = m.renderCommand(p.Command, sess, nil, "")
		if err != nil {
			t.Fatalf("profile %q: renderCommand without plugin_dir: %v", name, err)
		}
		if strings.Contains(got, flag) {
			t.Errorf("profile %q: command without plugin_dir still has %s: %q", name, flag, got)
		}
	}
	if !sawAgy {
		t.Error("config.example.yaml has no agy profile with plugin_dir")
	}
}
