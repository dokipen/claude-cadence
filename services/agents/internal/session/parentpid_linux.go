//go:build linux

package session

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// readParentPID returns pid's parent pid from /proc/PID/stat (field 4).
func readParentPID(pid int) (int, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	return parseProcStatPPID(string(data))
}

// parseProcStatPPID parses the ppid (field 4) from a /proc/PID/stat line.
// The comm field (2) may contain spaces and parentheses, so fields are
// split after the last ')'.
func parseProcStatPPID(stat string) (int, error) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, fmt.Errorf("malformed /proc stat: no comm terminator")
	}
	fields := strings.Fields(stat[i+1:])
	if len(fields) < 2 {
		return 0, fmt.Errorf("malformed /proc stat: %d fields after comm", len(fields))
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, fmt.Errorf("malformed /proc stat: ppid %q: %w", fields[1], err)
	}
	return ppid, nil
}
