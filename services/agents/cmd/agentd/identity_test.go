package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/identity"
)

func writeIdentityConfig(t *testing.T, sessionDir string) string {
	t.Helper()
	src := "hub:\n  url: wss://hub.example.com/ws/agent\n  name: a\n  token: t\nprofiles:\n  p:\n    command: claude\n"
	if sessionDir != "" {
		src += "session:\n  dir: " + sessionDir + "\n"
	}
	path := filepath.Join(t.TempDir(), "agentd.yaml")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunIdentity_CreatesAndPrintsStableKey(t *testing.T) {
	// Run as a non-root user even if the tests themselves run as root.
	prev := geteuid
	t.Cleanup(func() { geteuid = prev })
	geteuid = func() int { return 1000 }

	sessionDir := filepath.Join(t.TempDir(), "sessions")
	cfgPath := writeIdentityConfig(t, sessionDir)

	var out1, errOut bytes.Buffer
	if code := runIdentity([]string{"--config", cfgPath}, &out1, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	keyPath := filepath.Join(sessionDir, "hub-identity.key")
	k, err := identity.Load(keyPath)
	if err != nil {
		t.Fatalf("key not created at the default path: %v", err)
	}
	if got := strings.TrimSpace(out1.String()); got != k.PublicKeyB64() {
		t.Errorf("stdout = %q, want public key %q", got, k.PublicKeyB64())
	}
	if !strings.Contains(errOut.String(), keyPath) {
		t.Errorf("stderr should name the key file: %q", errOut.String())
	}

	// Same key on the next run, resolved through AGENTD_CONFIG.
	t.Setenv("AGENTD_CONFIG", cfgPath)
	var out2 bytes.Buffer
	if code := runIdentity(nil, &out2, &bytes.Buffer{}); code != 0 {
		t.Fatal("second run failed")
	}
	if out2.String() != out1.String() {
		t.Errorf("second run printed %q, want %q", out2.String(), out1.String())
	}
}

func TestRunIdentity_Errors(t *testing.T) {
	t.Setenv("AGENTD_CONFIG", "")
	var errOut bytes.Buffer
	if code := runIdentity(nil, &bytes.Buffer{}, &errOut); code == 0 || !strings.Contains(errOut.String(), "config path required") {
		t.Errorf("no config: exit %d, stderr %q", code, errOut.String())
	}

	errOut.Reset()
	cfgPath := writeIdentityConfig(t, "")
	if code := runIdentity([]string{"--config", cfgPath}, &bytes.Buffer{}, &errOut); code == 0 || !strings.Contains(errOut.String(), "hub.identity_file or session.dir") {
		t.Errorf("no identity location: exit %d, stderr %q", code, errOut.String())
	}

	if code := runIdentity([]string{"--config", cfgPath, "extra"}, &bytes.Buffer{}, &bytes.Buffer{}); code != 2 {
		t.Errorf("extra arg: exit %d, want 2", code)
	}
}

func TestRunIdentity_AsRoot(t *testing.T) {
	prev := geteuid
	t.Cleanup(func() { geteuid = prev })

	sessionDir := filepath.Join(t.TempDir(), "sessions")
	cfgPath := writeIdentityConfig(t, sessionDir)
	keyPath := filepath.Join(sessionDir, "hub-identity.key")

	// No key yet: root must not create one.
	geteuid = func() int { return 0 }
	var errOut bytes.Buffer
	if code := runIdentity([]string{"--config", cfgPath}, &bytes.Buffer{}, &errOut); code == 0 {
		t.Fatal("root created a key")
	}
	if !strings.Contains(errOut.String(), "agentd service user") {
		t.Errorf("stderr should say to run as the service user: %q", errOut.String())
	}
	if _, err := os.Stat(keyPath); err == nil {
		t.Fatal("key file exists after a refused root run")
	}

	// The service user creates it; root may then print it.
	geteuid = func() int { return 1000 }
	var userOut bytes.Buffer
	if code := runIdentity([]string{"--config", cfgPath}, &userOut, &bytes.Buffer{}); code != 0 {
		t.Fatal("service user run failed")
	}
	geteuid = func() int { return 0 }
	var rootOut bytes.Buffer
	errOut.Reset()
	if code := runIdentity([]string{"--config", cfgPath}, &rootOut, &errOut); code != 0 {
		t.Fatalf("root run on an existing key: exit %d: %s", code, errOut.String())
	}
	if rootOut.String() != userOut.String() {
		t.Errorf("root printed %q, want %q", rootOut.String(), userOut.String())
	}
}

func TestStartupHubIdentity(t *testing.T) {
	// No location: run without identity (warned), not an error.
	k, err := startupHubIdentity(&config.Config{Hub: &config.HubConfig{Name: "a"}})
	if k != nil || err != nil {
		t.Fatalf("no location: got (%v, %v), want (nil, nil)", k, err)
	}

	// A corrupt key is fatal rather than silently replaced.
	path := filepath.Join(t.TempDir(), "hub-identity.key")
	if err := os.WriteFile(path, []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := startupHubIdentity(&config.Config{Hub: &config.HubConfig{Name: "a", IdentityFile: path}}); err == nil {
		t.Fatal("corrupt key accepted")
	}
}
