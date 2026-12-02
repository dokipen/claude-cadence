//go:build linux

package session

import (
	"strings"
	"testing"
)

func TestParseProcStat(t *testing.T) {
	line := "123 (my (weird) cmd) S 1 123 123 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 1000 100 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 0 0 0 0 0 0"
	id, err := parseProcStat(line)
	if err != nil || id.StartToken != "987654" || id.Zombie {
		t.Fatalf("got %+v, %v", id, err)
	}
	id, _ = parseProcStat("123 (x) Z" + line[len("123 (my (weird) cmd) S"):])
	if !id.Zombie {
		t.Error("expected zombie")
	}
	if _, err := parseProcStat("garbage"); err == nil {
		t.Error("expected error")
	}
}

func TestParseProcStat_Malformed(t *testing.T) {
	const tail = " 1 123 123 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 %s 1000"
	nonNumeric := "123 (x) S" + strings.Replace(tail, "%s", "12x4", 1)
	if _, err := parseProcStat(nonNumeric); err == nil {
		t.Error("non-numeric starttime should be rejected")
	}
	if _, err := parseProcStat("123 (x) S 1 123 123 0 -1"); err == nil {
		t.Error("truncated fields should be rejected")
	}
	if _, err := parseProcStat("123 (x)"); err == nil {
		t.Error("no fields after comm should be rejected")
	}
	running := "123 (x) R" + strings.Replace(tail, "%s", "555", 1)
	id, err := parseProcStat(running)
	if err != nil || id.Zombie || id.StartToken != "555" {
		t.Errorf("state R: got %+v, %v", id, err)
	}
	dead := "123 (x) X" + strings.Replace(tail, "%s", "555", 1)
	if id, _ := parseProcStat(dead); !id.Zombie {
		t.Error("state X treated as zombie by implementation")
	}
}
