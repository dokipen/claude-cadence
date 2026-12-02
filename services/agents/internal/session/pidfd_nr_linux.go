//go:build linux && !mips && !mipsle && !mips64 && !mips64le

package session

// pidfd syscall numbers (Linux >= 5.3). Go's syscall package predates them.
// They come from the unified syscall table that all non-MIPS Linux
// architectures share.
const (
	sysPidfdSendSignal = 424
	sysPidfdOpen       = 434
)
