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

// listMembersOfDefault lists, for each of leaders, the processes whose
// process group ID or session ID is that leader. It takes two ps(1) calls in
// all, however many leaders are given:
//   - `ps -A -o pid=,pgid=` finds the members, with getsid supplying the
//     session ID, which ps does not print.
//   - `ps -o pid=,stat=,lstart= -p <members>` reads state and start time
//     for the members only. Formatting lstart for every process on the
//     host is most of the cost of a full listing.
//
// Processes that exit mid-scan, or whose line cannot be parsed, are skipped.
func listMembersOfDefault(leaders []int) (map[int][]sessionMember, error) {
	want := make(map[int]bool, len(leaders))
	for _, l := range leaders {
		if l > 1 {
			want[l] = true
		}
	}
	if len(want) == 0 {
		return map[int][]sessionMember{}, nil
	}
	out, err := runPS("-A", "-o", "pid=,pgid=")
	if err != nil {
		return nil, err
	}
	owner := matchMembers(out, want, getsid)
	if len(owner) == 0 {
		return map[int][]sessionMember{}, nil
	}
	pids := make([]string, 0, len(owner))
	for pid := range owner {
		pids = append(pids, strconv.Itoa(pid))
	}
	// ps exits 1 when some listed pids have exited; its output for the rest
	// is still complete, so an exit error with output is not a failure. With
	// no output at all, report an error rather than "no members": every pid
	// exiting between the two calls is indistinguishable from a ps failure,
	// and an error keeps the previous anchors instead of wiping them.
	out, err = runPS("-o", "pid=,stat=,lstart=", "-p", strings.Join(pids, ","))
	if err != nil && strings.TrimSpace(out) == "" {
		return nil, fmt.Errorf("ps -p: %w", err)
	}
	return groupMembers(out, owner), nil
}

func listSessionMembersDefault(leader int) ([]sessionMember, error) {
	all, err := listMembersOfDefault([]int{leader})
	if err != nil {
		return nil, err
	}
	return all[leader], nil
}

// runPS runs /bin/ps with a clean C/UTC environment and psTimeout.
func runPS(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), psTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", args...)
	cmd.Env = []string{"LC_ALL=C", "TZ=UTC"}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", fmt.Errorf("ps timed out after %s: %w", psTimeout, ctx.Err())
	}
	return string(out), err
}

// matchMembers parses `ps -A -o pid=,pgid=` output and maps each process
// whose pgid, or whose session ID per sidOf, is a wanted leader to that
// leader. A pgid match is preferred; it implies the same session.
func matchMembers(out string, want map[int]bool, sidOf func(int) (int, error)) map[int]int {
	owner := make(map[int]int)
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		pg, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil || pid <= 0 {
			continue
		}
		if want[pg] {
			owner[pid] = pg
			continue
		}
		if sid, err := sidOf(pid); err == nil && want[sid] {
			owner[pid] = sid
		}
	}
	return owner
}

// groupMembers parses `ps -o pid=,stat=,lstart=` output for the processes
// in owner and groups them by leader.
func groupMembers(out string, owner map[int]int) map[int][]sessionMember {
	res := make(map[int][]sessionMember)
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		leader, ok := owner[pid]
		if !ok {
			continue
		}
		id, err := parsePSOutput(strings.Join(fields[1:], " "))
		if err != nil {
			continue
		}
		res[leader] = append(res[leader], sessionMember{PID: pid, Ident: id})
	}
	return res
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
