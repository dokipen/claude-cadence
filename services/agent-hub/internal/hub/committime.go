package hub

import "time"

// NormalizeCommitTime parses a build's commit time (RFC 3339, as written by
// `git log -1 --format=%cI`) and returns it in UTC RFC 3339 form. Anything
// that does not parse returns "", so an agent-reported value that is not a
// timestamp is dropped rather than shown or compared.
//
// The UI compares commit times to tell an older component build from a newer
// one (#809): a shared sha says nothing about which side is behind.
func NormalizeCommitTime(s string) string {
	if s == "" || len(s) > 64 {
		return ""
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
