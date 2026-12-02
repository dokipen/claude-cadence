//go:build darwin

package pty

// recvmsgCloexecFlag is 0: macOS has no MSG_CMSG_CLOEXEC, so received fds
// are marked close-on-exec under ForkLock (see recvWithRights).
const recvmsgCloexecFlag = 0
