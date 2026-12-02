//go:build darwin

package session

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// useJobAnchors is true on macOS: other processes' environments are not
// readable (ps -E and KERN_PROCARGS2 return nothing for them), so session
// jobs are identified by job anchors instead (see jobanchors_unix.go).
const useJobAnchors = true

// listSessionMembersDefault lists processes whose process group ID or
// session ID is leader. ps(1) supplies pid, pgid, state and start time;
// getsid supplies the session ID, which ps does not print. Processes that
// exit mid-scan, or whose line cannot be parsed, are skipped.
func listSessionMembersDefault(leader int) ([]sessionMember, error) {
	ctx, cancel := context.WithTimeout(context.Background(), psTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-A", "-o", "pid=,pgid=,stat=,lstart=")
	cmd.Env = []string{"LC_ALL=C", "TZ=UTC"}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("ps timed out after %s: %w", psTimeout, ctx.Err())
	}
	if err != nil {
		return nil, err
	}
	return parseSessionMembers(string(out), leader, getsid), nil
}

// parseSessionMembers parses `ps -A -o pid=,pgid=,stat=,lstart=` output and
// keeps the processes whose pgid, or whose session ID per sidOf, is leader.
func parseSessionMembers(out string, leader int, sidOf func(int) (int, error)) []sessionMember {
	var members []sessionMember
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		pg, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil || pid <= 0 {
			continue
		}
		if pg != leader {
			if sid, err := sidOf(pid); err != nil || sid != leader {
				continue
			}
		}
		id, err := parsePSOutput(strings.Join(fields[2:], " "))
		if err != nil {
			continue
		}
		members = append(members, sessionMember{PID: pid, Ident: id})
	}
	return members
}

// hasSessionMarkerDefault is unused on macOS: NewManager installs
// Manager.anchoredSessionJob as the session marker instead.
func hasSessionMarkerDefault(int, string) (bool, error) {
	return false, errGroupScanUnsupported
}

func getsidImpl(pid int) (int, error) { return syscall.Getsid(pid) }

// killVerifiedDefault SIGKILLs pid if verify() approves it. macOS has no
// pidfds, so a small window remains between the check and the signal.
// PIDs are allocated sequentially up to 99999 before wrapping, so the PID
// would have to cycle through the whole range inside that window.
func killVerifiedDefault(pid int, verify func() bool) error {
	if !verify() {
		return errNotVerified
	}
	return sysKill(pid, syscall.SIGKILL)
}
