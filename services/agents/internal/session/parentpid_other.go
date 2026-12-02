//go:build !linux && !darwin

package session

// readParentPID is unsupported on this platform, so no caller can be
// matched to a session and the token socket refuses every request.
func readParentPID(pid int) (int, error) {
	return 0, errProcIdentUnsupported
}
