package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dokipen/claude-cadence/services/agents/internal/session"
)

func TestTokenSocketPath(t *testing.T) {
	long := "/" + strings.Repeat("d", session.MaxTokenSocketPath)

	if p, tmp, err := tokenSocketPath("/var/lib/agentd/sessions", "/h"); err != nil || tmp != "" || p != "/var/lib/agentd/sessions/token.sock" {
		t.Errorf("session dir: got %q %q %v", p, tmp, err)
	}
	if p, tmp, err := tokenSocketPath(long, "/run/agentd/holders"); err != nil || tmp != "" || p != "/run/agentd/holders/token.sock" {
		t.Errorf("long session dir falls back to holder dir: got %q %q %v", p, tmp, err)
	}

	p, tmp, err := tokenSocketPath("", "")
	if err != nil {
		t.Fatalf("no dirs: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	if tmp == "" || filepath.Dir(p) != tmp {
		t.Errorf("no dirs: want a socket in a fresh temp dir, got %q in %q", p, tmp)
	}
	fi, err := os.Stat(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("temp dir mode = %v, want owner-only", fi.Mode())
	}
}
