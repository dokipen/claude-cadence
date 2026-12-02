//go:build unix

package audit

import "syscall"

// oNoFollow makes opening the current audit file fail if it is a symlink.
const oNoFollow = syscall.O_NOFOLLOW
