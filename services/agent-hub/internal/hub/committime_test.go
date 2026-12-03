package hub

import (
	"strings"
	"testing"
	"time"
)

func TestNormalizeCommitTime(t *testing.T) {
	prev := now
	now = func() time.Time { return time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { now = prev })

	cases := map[string]string{
		"":                          "",
		"2026-12-03T07:27:20-05:00": "2026-12-03T12:27:20Z",
		"2026-12-03T12:27:20Z":      "2026-12-03T12:27:20Z",
		// Within the skew margin: accepted.
		"2026-12-04T11:59:59Z": "2026-12-04T11:59:59Z",
		// Beyond it: a build cannot come from the future.
		"2026-12-04T12:00:01Z":   "",
		"9999-12-31T23:59:59Z":   "",
		"2026-12-03 12:27:20":    "",
		"yesterday":              "",
		"9c6a9680":               "",
		"2026-12-03T12:27:20Z\n": "",
		strings.Repeat("9", 100): "",
	}
	for in, want := range cases {
		if got := NormalizeCommitTime(in); got != want {
			t.Errorf("NormalizeCommitTime(%q) = %q, want %q", in, got, want)
		}
	}
}
