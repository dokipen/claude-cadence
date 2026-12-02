//go:build !unix

package audit

// oNoFollow is unavailable here; openCurrent still refuses a non-regular
// file after opening it.
const oNoFollow = 0
