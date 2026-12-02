//go:build !linux && !darwin

package session

import "syscall"

// useJobAnchors is false: this platform has no session member scan.
const useJobAnchors = false

// listMembersOfDefault is unused without job anchors.
var listMembersOfDefault func(leaders []int) (map[int][]sessionMember, error)

// listSessionMembersDefault is unsupported on this platform, so session jobs
// are left alone (fail safe).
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
