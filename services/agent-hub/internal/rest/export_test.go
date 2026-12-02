package rest

import "time"

// SetConfigWriteRPCTimeout shortens the config write RPC timeout for tests and
// returns a restore func.
func SetConfigWriteRPCTimeout(d time.Duration) func() {
	old := configWriteRPCTimeout
	configWriteRPCTimeout = d
	return func() { configWriteRPCTimeout = old }
}
