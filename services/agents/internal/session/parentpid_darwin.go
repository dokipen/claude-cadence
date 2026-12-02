//go:build darwin

package session

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// readParentPID returns pid's parent pid, read with ps(1).
func readParentPID(pid int) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), psTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-o", "ppid=", "-p", strconv.Itoa(pid))
	cmd.Env = []string{"LC_ALL=C"}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return 0, fmt.Errorf("ps timed out after %s: %w", psTimeout, ctx.Err())
	}
	if err != nil {
		return 0, err
	}
	s := strings.TrimSpace(string(out))
	ppid, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("unexpected ps ppid output %q", s)
	}
	return ppid, nil
}
