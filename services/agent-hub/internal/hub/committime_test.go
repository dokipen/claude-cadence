package hub

import (
	"strings"
	"testing"
)

func TestNormalizeCommitTime(t *testing.T) {
	cases := map[string]string{
		"":                          "",
		"2026-12-03T07:27:20-05:00": "2026-12-03T12:27:20Z",
		"2026-12-03T12:27:20Z":      "2026-12-03T12:27:20Z",
		"2026-12-03 12:27:20":       "",
		"yesterday":                 "",
		"9c6a9680":                  "",
		"2026-12-03T12:27:20Z\n":    "",
		strings.Repeat("9", 100):    "",
	}
	for in, want := range cases {
		if got := NormalizeCommitTime(in); got != want {
			t.Errorf("NormalizeCommitTime(%q) = %q, want %q", in, got, want)
		}
	}
}
