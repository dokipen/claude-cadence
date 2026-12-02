package pty

import (
	"net"

	"github.com/dokipen/claude-cadence/services/agents/internal/peercred"
)

// peerCred returns the pid and uid of the process on the other end of c.
func peerCred(c *net.UnixConn) (pid, uid int, err error) {
	return peercred.Get(c)
}
