package hub

import "time"

// maxCommitTimeSkew is how far past the hub's clock a reported commit time may
// be. A later time is refused: a build cannot come from the future, and an
// agentd claiming one would read as "newer" in the UI and hide its stale
// warning (#809). The margin absorbs clock skew between machines.
const maxCommitTimeSkew = 24 * time.Hour

// now is the hub's clock, swappable in tests.
var now = time.Now

// NormalizeCommitTime parses a build's commit time (RFC 3339, as written by
// `git log -1 --format=%cI`) and returns it in UTC RFC 3339 form. Anything
// that does not parse, or lies more than maxCommitTimeSkew in the future,
// returns "", so an agent-reported value that is not a plausible timestamp is
// dropped rather than shown or compared.
//
// The UI compares commit times to tell an older component build from a newer
// one (#809): a differing sha says nothing about which side is behind.
func NormalizeCommitTime(s string) string {
	if s == "" || len(s) > 64 {
		return ""
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil || t.After(now().Add(maxCommitTimeSkew)) {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
