//go:build !linux

package session

import "syscall"

// listSessionMembersDefault is unsupported off Linux. On macOS a session
// leader's exit revokes the terminal for its surviving jobs and other
// processes' environments are not readable, so there is no reliable way to
// tell this session's jobs from a process that reused the group or session
// ID. Such jobs are therefore left alone (fail safe).
func listSessionMembersDefault(int) ([]sessionMember, error) {
	return nil, errGroupScanUnsupported
}

func hasSessionMarkerDefault(int, string) (bool, error) {
	return false, errGroupScanUnsupported
}

func getsidImpl(pid int) (int, error) { return syscall.Getsid(pid) }

// killVerifiedDefault SIGKILLs pid if verify() approves it. Without pidfds
// a small window remains between the check and the signal.
func killVerifiedDefault(pid int, verify func() bool) error {
	if !verify() {
		return errNotVerified
	}
	return sysKill(pid, syscall.SIGKILL)
}
