//go:build darwin

package session

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// readProcParent returns pid's parent pid and identity, read together by
// one ps(1) call (LC_ALL=C, TZ=UTC, as readProcIdentity).
func readProcParent(pid int) (int, ProcIdentity, error) {
	ctx, cancel := context.WithTimeout(context.Background(), psTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-o", "ppid=,stat=,lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = []string{"LC_ALL=C", "TZ=UTC"}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return 0, ProcIdentity{}, fmt.Errorf("ps timed out after %s: %w", psTimeout, ctx.Err())
	}
	if err != nil {
		return 0, ProcIdentity{}, err
	}
	return parsePSParentOutput(string(out))
}

// parsePSParentOutput parses `ps -o ppid=,stat=,lstart=` output, e.g.
// "  412 Ss   Mon Jan  2 15:04:05 2006".
func parsePSParentOutput(out string) (int, ProcIdentity, error) {
	s := strings.TrimSpace(out)
	ppidStr, rest, ok := strings.Cut(s, " ")
	if !ok {
		return 0, ProcIdentity{}, fmt.Errorf("unexpected ps output %q", s)
	}
	ppid, err := strconv.Atoi(ppidStr)
	if err != nil {
		return 0, ProcIdentity{}, fmt.Errorf("unexpected ps ppid %q", ppidStr)
	}
	id, err := parsePSOutput(rest)
	if err != nil {
		return 0, ProcIdentity{}, err
	}
	return ppid, id, nil
}
