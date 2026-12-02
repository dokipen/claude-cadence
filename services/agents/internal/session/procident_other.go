//go:build !linux && !darwin

package session

// readProcIdentity is unsupported on this platform; callers fall back to the
// legacy kill(pid, 0) liveness check.
func readProcIdentity(pid int) (ProcIdentity, error) {
	return ProcIdentity{}, errProcIdentUnsupported
}

// readBootID is unsupported on this platform; sessions record no boot id.
func readBootID() (string, error) {
	return "", errProcIdentUnsupported
}
