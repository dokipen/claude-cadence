package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestWarnIfAuthDisabled(t *testing.T) {
	tests := []struct {
		name      string
		mode      string
		wantWarns int
	}{
		{name: "none warns", mode: "none", wantWarns: 1},
		{name: "token silent", mode: "token", wantWarns: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			warnIfAuthDisabled(logger, tt.mode, "0.0.0.0:4200")

			out := strings.TrimSpace(buf.String())
			if tt.wantWarns == 0 {
				if out != "" {
					t.Fatalf("expected no log output, got %q", out)
				}
				return
			}
			lines := strings.Split(out, "\n")
			if len(lines) != tt.wantWarns {
				t.Fatalf("expected %d record(s), got %d: %q", tt.wantWarns, len(lines), out)
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
				t.Fatalf("unmarshal log record: %v", err)
			}
			if rec["level"] != "WARN" {
				t.Errorf("level = %v, want WARN", rec["level"])
			}
			msg, _ := rec["msg"].(string)
			for _, want := range []string{"/api/v1 endpoints and the terminal WebSocket are unauthenticated"} {
				if !strings.Contains(msg, want) {
					t.Errorf("msg %q does not mention %q", msg, want)
				}
			}
			if rec["auth_mode"] != tt.mode {
				t.Errorf("auth_mode = %v, want %q", rec["auth_mode"], tt.mode)
			}
			if rec["addr"] != "0.0.0.0:4200" {
				t.Errorf("addr = %v, want 0.0.0.0:4200", rec["addr"])
			}
		})
	}
}
