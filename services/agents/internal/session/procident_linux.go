//go:build linux

package session

import (
	"fmt"
	"os"
	"strings"
)

// readProcIdentity reads state and start time from /proc/PID/stat.
func readProcIdentity(pid int) (ProcIdentity, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ProcIdentity{}, err
	}
	return parseProcStat(string(data))
}

// readBootID returns the kernel's random per-boot UUID.
func readBootID() (string, error) {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if id == "" {
		return "", fmt.Errorf("empty boot_id")
	}
	return id, nil
}

// parseProcStat parses a /proc/PID/stat line. The comm field (2) may contain
// spaces and parentheses, so fields are split after the last ')'.
func parseProcStat(stat string) (ProcIdentity, error) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return ProcIdentity{}, fmt.Errorf("malformed /proc stat: no comm terminator")
	}
	fields := strings.Fields(stat[i+1:])
	// fields[0] is state (field 3); starttime is field 22 => index 19.
	if len(fields) < 20 {
		return ProcIdentity{}, fmt.Errorf("malformed /proc stat: %d fields after comm", len(fields))
	}
	if !isNumericToken(fields[19]) {
		return ProcIdentity{}, fmt.Errorf("malformed /proc stat: non-numeric starttime %q", fields[19])
	}
	return ProcIdentity{
		StartToken: fields[19],
		Zombie:     fields[0] == "Z" || fields[0] == "X",
	}, nil
}
