//go:build linux

package session

import (
	"fmt"
	"os"
	"strconv"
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
	id, _, _, err := parseProcStatGroup(stat)
	return id, err
}

// parseProcStatGroup is parseProcStat that also returns the process group ID
// (field 5) and session ID (field 6).
func parseProcStatGroup(stat string) (id ProcIdentity, pgrp, sid int, err error) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return ProcIdentity{}, 0, 0, fmt.Errorf("malformed /proc stat: no comm terminator")
	}
	fields := strings.Fields(stat[i+1:])
	// fields[0] is state (field 3), fields[2] pgrp (field 5), fields[3]
	// session (field 6); starttime is field 22 => index 19.
	if len(fields) < 20 {
		return ProcIdentity{}, 0, 0, fmt.Errorf("malformed /proc stat: %d fields after comm", len(fields))
	}
	if !isNumericToken(fields[19]) {
		return ProcIdentity{}, 0, 0, fmt.Errorf("malformed /proc stat: non-numeric starttime %q", fields[19])
	}
	if pgrp, err = strconv.Atoi(fields[2]); err != nil {
		return ProcIdentity{}, 0, 0, fmt.Errorf("malformed /proc stat: pgrp %q: %w", fields[2], err)
	}
	if sid, err = strconv.Atoi(fields[3]); err != nil {
		return ProcIdentity{}, 0, 0, fmt.Errorf("malformed /proc stat: session %q: %w", fields[3], err)
	}
	return ProcIdentity{
		StartToken: fields[19],
		Zombie:     fields[0] == "Z" || fields[0] == "X",
	}, pgrp, sid, nil
}
