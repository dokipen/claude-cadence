//go:build !linux && !darwin

package pty

import "os"

// masterSlavePath returns the slave PTY path for the given master file.
// Not implemented on platforms other than Linux and macOS.
func masterSlavePath(_ *os.File) string {
	return ""
}
