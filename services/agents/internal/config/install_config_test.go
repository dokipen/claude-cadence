package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestInstallGeneratedConfigLoads runs install.sh's generate_config and loads
// the result the way agentd does at startup. A config agentd rejects makes
// launchd/systemd restart it forever, and the installer's health check can't
// tell that apart from a healthy start (#801).
func TestInstallGeneratedConfigLoads(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	installSh, err := filepath.Abs("../../install/install.sh")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, os, hubURL string }{
		{"darwin without hub", "darwin", ""},
		{"darwin with hub", "darwin", "wss://hub.example.com/ws/agent"},
		{"linux with hub", "linux", "wss://hub.example.com/ws/agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command("bash", "-c", `source "$1"; generate_config "$2"`, "_", installSh, tc.os)
			cmd.Env = append(os.Environ(),
				"AGENTD_CONFIG_DIR="+dir,
				"AGENTD_ROOT_DIR="+filepath.Join(dir, "root"),
				"AGENTD_LOG_DIR="+filepath.Join(dir, "logs"),
				"HUB_URL="+tc.hubURL,
				"HUB_NAME=test-host",
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("generate_config: %v\n%s", err, out)
			}
			path := filepath.Join(dir, "config.yaml")
			cfg, err := Load(path)
			if err != nil {
				data, _ := os.ReadFile(path)
				t.Fatalf("agentd rejects the generated config: %v\n%s", err, data)
			}
			shell, ok := cfg.Profiles["shell"]
			if !ok {
				t.Fatalf("generated config has no shell profile: %+v", cfg.Profiles)
			}
			if shell.Type != "shell" || shell.Command == "" {
				t.Fatalf("shell profile: type=%q command=%q", shell.Type, shell.Command)
			}
			if !strings.HasPrefix(shell.Repo, "https://") || strings.Contains(shell.Repo, "@") {
				t.Fatalf("shell profile repo %q: want an https URL without credentials", shell.Repo)
			}
			if tc.hubURL != "" && (cfg.Hub == nil || cfg.Hub.URL != tc.hubURL) {
				t.Fatalf("hub url not written: %+v", cfg.Hub)
			}
		})
	}
}
