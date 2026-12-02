//go:build linux

package session

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// useJobAnchors is false on Linux: session jobs carry a readable
// AGENTD_SESSION_ID marker in /proc/<pid>/environ.
const useJobAnchors = false

// listMembersOfDefault is unused without job anchors.
var listMembersOfDefault func(leaders []int) (map[int][]sessionMember, error)

// listSessionMembersDefault scans /proc for processes whose process group ID
// or session ID is leader. Processes that exit mid-scan, or whose stat cannot
// be parsed, are skipped.
func listSessionMembersDefault(leader int) ([]sessionMember, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var members []sessionMember
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		id, pg, sid, err := parseProcStatGroup(string(data))
		if err != nil || (pg != leader && sid != leader) {
			continue
		}
		members = append(members, sessionMember{PID: pid, Ident: id})
	}
	return members, nil
}

// environReadAttempts and environRetryDelay bound the retries of a
// transiently unreadable environ. While a process is in execve its environ
// can read back empty or fail, so a job caught exec'ing (e.g. a subshell
// exec'ing its command) would otherwise escape the reap.
const (
	environReadAttempts = 5
	environRetryDelay   = 2 * time.Millisecond
)

// readEnviron and procExiting are indirections for tests.
var (
	readEnviron = os.ReadFile
	procExiting = procExitingDefault
)

// pfExiting is the kernel's PF_EXITING task flag (set at the start of
// do_exit), as exposed in /proc/<pid>/stat field 9.
const pfExiting = 0x4

// procExitingDefault reports whether pid is exiting, a zombie, or gone. Such
// a process has dropped its address space, so its environ reads back empty
// for good and retrying would only stall the reap. Mostly this is a job just
// killed by the group kill.
func procExitingDefault(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	i := bytes.LastIndexByte(data, ')')
	if i < 0 {
		return false
	}
	fields := strings.Fields(string(data[i+1:]))
	if len(fields) < 7 {
		return false
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return true
	}
	flags, err := strconv.ParseUint(fields[6], 10, 64)
	return err == nil && flags&pfExiting != 0
}

// hasSessionMarkerDefault reports whether pid's environment (as it was at
// exec) contains the exact entry AGENTD_SESSION_ID=<sessionID>. Reading
// another user's environ fails, which callers treat as "no marker".
func hasSessionMarkerDefault(pid int, sessionID string) (bool, error) {
	path := fmt.Sprintf("/proc/%d/environ", pid)
	var data []byte
	var err error
	for attempt := 1; ; attempt++ {
		data, err = readEnviron(path)
		if err == nil && len(data) > 0 {
			break
		}
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ESRCH) {
			return false, err // gone, or not ours to read: no retry
		}
		if procExiting(pid) {
			return false, nil // dying: nothing to reap, and its environ will stay empty
		}
		if attempt == environReadAttempts {
			if err == nil {
				return false, nil
			}
			return false, err
		}
		time.Sleep(environRetryDelay)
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

// getsidImpl returns pid's session ID. Go's syscall package does not export
// Getsid on Linux.
func getsidImpl(pid int) (int, error) {
	sid, _, errno := syscall.RawSyscall(syscall.SYS_GETSID, uintptr(pid), 0, 0)
	if errno != 0 {
		return 0, errno
	}
	return int(sid), nil
}

// pidfdOpen and pidfdSendSignal are indirections for tests.
var (
	pidfdOpen = func(pid int) (int, error) {
		fd, _, errno := syscall.Syscall(sysPidfdOpen, uintptr(pid), 0, 0)
		if errno != 0 {
			return -1, errno
		}
		return int(fd), nil
	}
	pidfdSendSignal = func(fd int, sig syscall.Signal) error {
		_, _, errno := syscall.Syscall6(sysPidfdSendSignal, uintptr(fd), uintptr(sig), 0, 0, 0, 0)
		if errno != 0 {
			return errno
		}
		return nil
	}
)

// killVerifiedDefault SIGKILLs pid only if verify() approves it, with no
// PID-reuse window: it pins the process with a pidfd first, runs verify
// (which reads /proc/<pid>), then signals through the pidfd. If pid was
// recycled before the pidfd was opened, verify sees the new process and
// rejects it. If it is recycled afterwards, the pidfd still refers to the
// exited process and the signal fails with ESRCH, so the new process is
// never hit. Without pidfd_open the code falls back to verify-then-kill.
// That covers kernels older than 5.3 (ENOSYS) and seccomp profiles that
// block the call (typically EPERM; pidfd_open itself never checks
// permissions on the target). If only pidfd_send_signal is blocked, the
// process has already been verified while pinned, and it is signalled by
// PID instead. Either fallback is logged once.
func killVerifiedDefault(pid int, verify func() bool) error {
	fd, err := pidfdOpen(pid)
	if pidfdUnavailable(err) {
		warnPidfdFallback("pidfd_open", err)
		if !verify() {
			return errNotVerified
		}
		return sysKill(pid, syscall.SIGKILL)
	}
	if err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return errNotVerified // already gone
		}
		return fmt.Errorf("pidfd_open(%d): %w", pid, err)
	}
	defer func() { _ = syscall.Close(fd) }()
	if !verify() {
		return errNotVerified
	}
	err = pidfdSendSignal(fd, syscall.SIGKILL)
	switch {
	case err == nil, errors.Is(err, syscall.ESRCH): // ESRCH: the pinned process already exited
		return nil
	case pidfdUnavailable(err):
		warnPidfdFallback("pidfd_send_signal", err)
		return sysKill(pid, syscall.SIGKILL)
	default:
		return fmt.Errorf("pidfd_send_signal(%d): %w", pid, err)
	}
}

// pidfdUnavailable reports whether err means the pidfd syscalls cannot be
// used here: not implemented (kernel < 5.3) or blocked by seccomp.
func pidfdUnavailable(err error) bool {
	return errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EPERM)
}

var pidfdFallbackOnce sync.Once

func warnPidfdFallback(call string, err error) {
	pidfdFallbackOnce.Do(func() {
		slog.Warn("pidfd unavailable; session-job kills fall back to check-then-kill by PID",
			"call", call, "error", err)
	})
}
