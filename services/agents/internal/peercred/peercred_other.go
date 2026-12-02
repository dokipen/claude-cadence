//go:build !linux && !darwin

package peercred

import (
	"errors"
	"net"
)

// Get is unsupported on this platform.
func Get(_ *net.UnixConn) (pid, uid int, err error) {
	return 0, 0, errors.New("peer credentials not supported on this platform")
}
