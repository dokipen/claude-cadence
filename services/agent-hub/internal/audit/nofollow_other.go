//go:build !unix

package audit

// oSafeOpen has no equivalent here; callers still refuse a non-regular file
// after opening it.
const oSafeOpen = 0

func skipOpenErr(error) bool { return false }
