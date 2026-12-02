//go:build linux && (mips || mipsle)

package session

// pidfd syscall numbers for the MIPS o32 ABI (unified number + 4000).
const (
	sysPidfdSendSignal = 4424
	sysPidfdOpen       = 4434
)
