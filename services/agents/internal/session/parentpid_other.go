//go:build !linux && !darwin

package session

// readProcParent is unsupported on this platform, so no caller can be
// matched to a session and the token socket refuses every request.
func readProcParent(pid int) (int, ProcIdentity, error) {
	return 0, ProcIdentity{}, errProcIdentUnsupported
}
