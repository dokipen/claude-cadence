//go:build !linux && !darwin

package pty

import (
	"errors"
	"net"
)

func peerCred(_ *net.UnixConn) (pid, uid int, err error) {
	return 0, 0, errors.New("peer credentials not supported on this platform")
}

const recvmsgCloexecFlag = 0
