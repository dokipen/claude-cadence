//go:build !linux && !darwin

package pty

const recvmsgCloexecFlag = 0
