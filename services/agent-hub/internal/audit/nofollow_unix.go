//go:build unix

package audit

import "syscall"

// oSafeOpen makes opening an audit file fail if it is a symlink, and keeps a
// FIFO or device planted in its place from blocking the open; callers then
// refuse anything that is not a regular file.
const oSafeOpen = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
