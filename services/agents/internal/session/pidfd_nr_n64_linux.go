//go:build linux && (mips64 || mips64le)

package session

// pidfd syscall numbers for the MIPS n64 ABI (unified number + 5000).
const (
	sysPidfdSendSignal = 5424
	sysPidfdOpen       = 5434
)
