//go:build unix

package audit

import (
	"errors"
	"syscall"
)

// oSafeOpen makes opening an audit file fail if it is a symlink, and keeps a
// FIFO or device planted in its place from blocking the open; callers then
// refuse anything that is not a regular file.
const oSafeOpen = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// skipOpenErr reports whether a failed oSafeOpen open means the entry is not
// an audit file (a symlink, or a FIFO with no writer) rather than an error.
func skipOpenErr(err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENXIO)
}
