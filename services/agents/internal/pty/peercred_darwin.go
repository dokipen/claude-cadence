//go:build darwin

package pty

import (
	"net"
	"syscall"
	"unsafe"
)

// From <sys/un.h>: socket options at level SOL_LOCAL (0).
const (
	solLocal      = 0
	localPeerCred = 0x001 // struct xucred
	localPeerPID  = 0x002 // pid_t
)

// xucred mirrors struct xucred from <sys/ucred.h>.
type xucred struct {
	Version uint32
	UID     uint32
	NGroups int16
	_       int16
	Groups  [16]uint32
}

// peerCred returns the pid and uid of the process on the other end of c.
func peerCred(c *net.UnixConn) (pid, uid int, err error) {
	rc, err := c.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	var gerr error
	if cerr := rc.Control(func(fd uintptr) {
		var cred xucred
		l := uint32(unsafe.Sizeof(cred))
		if _, _, e := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, solLocal, localPeerCred,
			uintptr(unsafe.Pointer(&cred)), uintptr(unsafe.Pointer(&l)), 0); e != 0 { //nolint:gosec // getsockopt out-params
			gerr = e
			return
		}
		uid = int(cred.UID)
		var p int32
		pl := uint32(unsafe.Sizeof(p))
		if _, _, e := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, solLocal, localPeerPID,
			uintptr(unsafe.Pointer(&p)), uintptr(unsafe.Pointer(&pl)), 0); e != 0 { //nolint:gosec // getsockopt out-params
			gerr = e
			return
		}
		pid = int(p)
	}); cerr != nil {
		return 0, 0, cerr
	}
	return pid, uid, gerr
}

// recvmsgCloexecFlag is 0: macOS has no MSG_CMSG_CLOEXEC, so received fds
// are marked close-on-exec under ForkLock (see recvWithRights).
const recvmsgCloexecFlag = 0
