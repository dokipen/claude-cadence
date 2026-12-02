//go:build linux

package pty

import "syscall"

// recvmsgCloexecFlag makes recvmsg mark received fds close-on-exec atomically.
const recvmsgCloexecFlag = syscall.MSG_CMSG_CLOEXEC
