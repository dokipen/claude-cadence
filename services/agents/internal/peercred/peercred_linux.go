//go:build linux

package peercred

import (
	"net"
	"syscall"
)

// Get returns the pid and uid of the process on the other end of c, as
// recorded by the kernel when that process connected (SO_PEERCRED).
func Get(c *net.UnixConn) (pid, uid int, err error) {
	rc, err := c.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	var cred *syscall.Ucred
	var gerr error
	if cerr := rc.Control(func(fd uintptr) {
		cred, gerr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED) //nolint:gosec // fd fits in int
	}); cerr != nil {
		return 0, 0, cerr
	}
	if gerr != nil {
		return 0, 0, gerr
	}
	return int(cred.Pid), int(cred.Uid), nil
}
