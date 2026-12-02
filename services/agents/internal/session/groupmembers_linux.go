//go:build linux

package session

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
)

// listGroupMembersDefault scans /proc for processes whose process group ID is
// pgid. Processes that exit mid-scan, or whose stat cannot be parsed, are
// skipped.
func listGroupMembersDefault(pgid int) ([]groupMember, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var members []groupMember
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		id, pg, err := parseProcStatGroup(string(data))
		if err != nil || pg != pgid {
			continue
		}
		members = append(members, groupMember{PID: pid, Ident: id})
	}
	return members, nil
}

// hasSessionMarkerDefault reports whether pid's environment (as it was at
// exec) contains the exact entry AGENTD_SESSION_ID=<sessionID>. Reading
// another user's environ fails, which callers treat as "no marker".
func hasSessionMarkerDefault(pid int, sessionID string) (bool, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return false, err
	}
	return environHasEntry(data, sessionMarkerEnv+"="+sessionID), nil
}

// environHasEntry reports whether the NUL-separated environ block contains
// want as a whole entry.
func environHasEntry(environ []byte, want string) bool {
	for _, kv := range bytes.Split(environ, []byte{0}) {
		if string(kv) == want {
			return true
		}
	}
	return false
}
