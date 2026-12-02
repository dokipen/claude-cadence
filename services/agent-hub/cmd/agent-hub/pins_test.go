package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/config"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/identity"
)

func pinKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(pub)
}

func runPinsT(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = runPins(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func writeHubConfig(t *testing.T, extra string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := "hub_auth:\n  token: x\nauth:\n  mode: none\n" + extra
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPins_PinListRelease(t *testing.T) {
	t.Setenv("AGENT_HUB_CONFIG", "")
	path := filepath.Join(t.TempDir(), "state", "agent-pins.json")
	k1, k2 := pinKey(t), pinKey(t)

	if code, out, _ := runPinsT(t, "--pin-file", path, "list"); code != 0 || !strings.Contains(out, "no pins") {
		t.Fatalf("empty list: code=%d out=%q", code, out)
	}

	// TOFU pin taken by the hub, visible to the CLI.
	store, err := identity.NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CheckOrPin("bob", k1); err != nil {
		t.Fatal(err)
	}
	code, out, _ := runPinsT(t, "--pin-file", path, "list")
	if code != 0 || !strings.Contains(out, "NAME") || !strings.Contains(out, "bob") || !strings.Contains(out, k1) {
		t.Fatalf("list: code=%d out=%q", code, out)
	}

	// pin replaces the key; the running store sees it without reload.
	if code, out, errOut := runPinsT(t, "--pin-file", path, "pin", "bob", k2); code != 0 || !strings.Contains(out, "pinned bob") {
		t.Fatalf("pin: code=%d out=%q err=%q", code, out, errOut)
	}
	if _, err := store.CheckOrPin("bob", k1); !errors.Is(err, identity.ErrIdentityMismatch) {
		t.Fatalf("old key after pin: err=%v, want mismatch", err)
	}

	// release removes it; the next key pins.
	if code, _, errOut := runPinsT(t, "--pin-file", path, "release", "bob"); code != 0 {
		t.Fatalf("release: code=%d err=%q", code, errOut)
	}
	if pinned, err := store.CheckOrPin("bob", k1); err != nil || !pinned {
		t.Fatalf("after release CheckOrPin = (%v, %v)", pinned, err)
	}
	if code, _, errOut := runPinsT(t, "--pin-file", path, "release", "nobody"); code == 0 || !strings.Contains(errOut, "not pinned") {
		t.Fatalf("release unknown: code=%d err=%q", code, errOut)
	}
}

func TestPins_ConfigResolution(t *testing.T) {
	pinPath := filepath.Join(t.TempDir(), "agent-pins.json")
	cfgPath := writeHubConfig(t, "agent_identity:\n  pin_file: "+pinPath+"\n")
	k := pinKey(t)

	t.Setenv("AGENT_HUB_CONFIG", "")
	if code, _, errOut := runPinsT(t, "--config", cfgPath, "pin", "a", k); code != 0 {
		t.Fatalf("pin via --config: code=%d err=%q", code, errOut)
	}
	t.Setenv("AGENT_HUB_CONFIG", cfgPath)
	if code, out, _ := runPinsT(t, "list"); code != 0 || !strings.Contains(out, k) {
		t.Fatalf("list via AGENT_HUB_CONFIG: code=%d out=%q", code, out)
	}
}

func TestPins_Errors(t *testing.T) {
	t.Setenv("AGENT_HUB_CONFIG", "")
	path := filepath.Join(t.TempDir(), "pins.json")
	noPinCfg := writeHubConfig(t, "")
	corrupt := filepath.Join(t.TempDir(), "corrupt.json")
	if err := os.WriteFile(corrupt, []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"no pin file", []string{"list"}, "no pin file"},
		{"config without pin_file", []string{"--config", noPinCfg, "list"}, "pin_file is not set"},
		{"both flags", []string{"--config", noPinCfg, "--pin-file", path, "list"}, "either --config or --pin-file"},
		{"no command", []string{"--pin-file", path}, "usage"},
		{"unknown command", []string{"--pin-file", path, "frob"}, "unknown command"},
		{"pin missing key", []string{"--pin-file", path, "pin", "a"}, "expected 2 argument"},
		{"pin bad key", []string{"--pin-file", path, "pin", "a", base64.StdEncoding.EncodeToString(make([]byte, 16))}, "16 bytes"},
		{"pin not base64", []string{"--pin-file", path, "pin", "a", "%%%"}, "base64"},
		{"corrupt file", []string{"--pin-file", corrupt, "list"}, "corrupt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, errOut := runPinsT(t, tc.args...)
			if code == 0 {
				t.Fatalf("exit 0, want failure")
			}
			if !strings.Contains(errOut, tc.wantErr) {
				t.Fatalf("stderr %q does not contain %q", errOut, tc.wantErr)
			}
		})
	}
}

func TestSetupAgentIdentity(t *testing.T) {
	newHub := func() *hub.Hub { return hub.New(time.Second, time.Second, 0, time.Minute, 0) }
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	// No pin file: in-memory with a restart warning.
	if err := setupAgentIdentity(logger, newHub(), config.AgentIdentityConfig{Mode: "transitional"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "do not survive a restart") {
		t.Fatalf("missing in-memory warning: %q", buf.String())
	}

	// Pin file: opened; a corrupt one fails startup.
	buf.Reset()
	good := filepath.Join(t.TempDir(), "pins.json")
	if err := setupAgentIdentity(logger, newHub(), config.AgentIdentityConfig{Mode: "required", PinFile: good}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "do not survive a restart") {
		t.Fatal("warned about in-memory pins with a pin file configured")
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	os.WriteFile(bad, []byte("garbage"), 0o600)
	if err := setupAgentIdentity(logger, newHub(), config.AgentIdentityConfig{PinFile: bad}); err == nil {
		t.Fatal("corrupt pin file accepted at startup")
	}
}
