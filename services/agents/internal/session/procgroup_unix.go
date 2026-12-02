//go:build unix

package session

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// errOwnProcessGroup is returned by killProcessGroupDefault when the target
// process group is agentd's own; signalling it would kill the daemon.
var errOwnProcessGroup = errors.New("refusing to signal agentd's own process group")

// getpgid, getsid, getpgrp and sysKill are indirections so tests can
// exercise the guards without signalling anything.
var (
	getpgid = syscall.Getpgid
	getsid  = getsidImpl
	getpgrp = syscall.Getpgrp
	sysKill = syscall.Kill
)

// killProcessGroupDefault sends SIGKILL to the whole process group led by
// pid. Agent processes are started with setsid (pty.StartWithSize), so the
// session leader's pgid equals its pid and every shell job it spawned shares
// that group.
//
// The group is signalled only when pid leads its own group (getpgid(pid) ==
// pid). If it does not, only pid itself is killed: signalling some other
// group the process merely belongs to could hit unrelated processes.
// agentd's own group is never signalled.
//
// Callers must have confirmed pid's identity (agentIdentityConfirmed) first;
// this helper does no PID-reuse check of its own.
func killProcessGroupDefault(pid int) error {
	if pid <= 1 {
		return fmt.Errorf("refusing to signal pid %d", pid)
	}
	if pid == os.Getpid() {
		return fmt.Errorf("refusing to signal agentd itself (pid %d)", pid)
	}
	pgid, err := getpgid(pid)
	if err != nil {
		return fmt.Errorf("getpgid(%d): %w", pid, err)
	}
	if pgid == getpgrp() {
		if pgid == pid {
			return errOwnProcessGroup
		}
		// pid shares agentd's group without leading it: kill only pid.
		// Residual PID-reuse window: as with the caller's identity check,
		// pid could exit and be recycled between that check and this kill.
		return sysKill(pid, syscall.SIGKILL)
	}
	if pgid != pid {
		// Not a group leader: kill only pid. The same residual PID-reuse
		// window as the caller's identity check applies here.
		return sysKill(pid, syscall.SIGKILL)
	}
	return sysKill(-pid, syscall.SIGKILL)
}
