//go:build darwin

package session

import "testing"

func TestParsePSOutput(t *testing.T) {
	id, err := parsePSOutput("Ss   Mon Jan  2 15:04:05 2006\n")
	if err != nil || id.StartToken != "Mon Jan 2 15:04:05 2006" || id.Zombie {
		t.Fatalf("got %+v, %v", id, err)
	}
	id, _ = parsePSOutput("Z+ Mon Jan  2 15:04:05 2006")
	if !id.Zombie {
		t.Error("expected zombie")
	}
	if _, err := parsePSOutput(""); err == nil {
		t.Error("expected error")
	}
}
