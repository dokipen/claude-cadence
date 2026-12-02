//go:build !linux

package session

// listGroupMembersDefault is unsupported off Linux. On macOS a session
// leader's exit revokes the terminal for its surviving jobs and other
// processes' environments are not readable, so there is no reliable way to
// tell this session's jobs from a process that reused the group ID. Orphaned
// jobs are therefore left alone (fail safe).
func listGroupMembersDefault(int) ([]groupMember, error) {
	return nil, errGroupScanUnsupported
}

func hasSessionMarkerDefault(int, string) (bool, error) {
	return false, errGroupScanUnsupported
}
