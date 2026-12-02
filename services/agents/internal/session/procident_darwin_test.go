//go:build darwin

package session

import "testing"

func TestParsePSOutput(t *testing.T) {
	id, err := parsePSOutput("Ss   Mon Jan  2 15:04:05 2006\n")
	if err != nil || id.StartToken != "1136214245" || id.Zombie {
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

func TestParseBootTime(t *testing.T) {
	got, err := parseBootTime("{ sec = 1785157983, usec = 636013 } Mon Jul 27 09:13:03 2026\n")
	if err != nil || got != "boottime:1785157983" {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, bad := range []string{"", "{ usec = 1 }", "{ sec = abc, usec = 1 }"} {
		if _, err := parseBootTime(bad); err == nil {
			t.Errorf("parseBootTime(%q): expected error", bad)
		}
	}
}
