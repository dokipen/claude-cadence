//go:build linux

package session

import (
	"os"
	"testing"
)

func TestParseProcStatPPID(t *testing.T) {
	tests := []struct {
		stat string
		want int
		ok   bool
	}{
		{"123 (bash) S 456 123 123 0 -1", 456, true},
		{"123 (my prog) S 7 1 1 0 -1", 7, true},
		{"123 (a) b) (c) R 99 1 1 0 -1", 99, true}, // comm with ") (" inside
		{"123 (x) S", 0, false},
		{"123 (x) S abc 1", 0, false},
		{"no terminator", 0, false},
	}
	for _, tt := range tests {
		got, err := parseProcStatPPID(tt.stat)
		if (err == nil) != tt.ok || got != tt.want {
			t.Errorf("parseProcStatPPID(%q) = %d, %v; want %d ok=%v", tt.stat, got, err, tt.want, tt.ok)
		}
	}
}

func TestReadProcParent_Self(t *testing.T) {
	ppid, id, err := readProcParent(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if ppid != os.Getppid() || !isNumericToken(id.StartToken) || id.Zombie {
		t.Errorf("readProcParent(self) = %d %+v, want ppid %d and a live numeric identity", ppid, id, os.Getppid())
	}
}
