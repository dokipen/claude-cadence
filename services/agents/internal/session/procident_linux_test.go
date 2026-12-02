//go:build linux

package session

import "testing"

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
