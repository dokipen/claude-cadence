//go:build darwin

package session

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// readProcIdentity uses ps(1) to read the process state and start time.
func readProcIdentity(pid int) (ProcIdentity, error) {
	out, err := exec.Command("ps", "-o", "stat=,lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ProcIdentity{}, err
	}
	return parsePSOutput(string(out))
}

// parsePSOutput parses `ps -o stat=,lstart=` output, e.g. "Ss   Mon Jan  2 15:04:05 2006".
func parsePSOutput(out string) (ProcIdentity, error) {
	fields := strings.Fields(out)
	if len(fields) < 2 {
		return ProcIdentity{}, fmt.Errorf("unexpected ps output %q", strings.TrimSpace(out))
	}
	return ProcIdentity{
		StartToken: strings.Join(fields[1:], " "),
		Zombie:     strings.HasPrefix(fields[0], "Z"),
	}, nil
}
