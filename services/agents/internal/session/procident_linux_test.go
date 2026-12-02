//go:build linux

package session

import (
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestParseProcStat(t *testing.T) {
	line := "123 (my (weird) cmd) S 1 123 123 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 1000 100 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 0 0 0 0 0 0"
	id, err := parseProcStat(line)
	if err != nil || id.StartToken != "987654" || id.Zombie {
		t.Fatalf("got %+v, %v", id, err)
	}
	id, _ = parseProcStat("123 (x) Z" + line[len("123 (my (weird) cmd) S"):])
	if !id.Zombie {
		t.Error("expected zombie")
	}
	if _, err := parseProcStat("garbage"); err == nil {
		t.Error("expected error")
	}
}

func TestParseProcStat_Malformed(t *testing.T) {
	const tail = " 1 123 123 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 %s 1000"
	nonNumeric := "123 (x) S" + strings.Replace(tail, "%s", "12x4", 1)
	if _, err := parseProcStat(nonNumeric); err == nil {
		t.Error("non-numeric starttime should be rejected")
	}
	if _, err := parseProcStat("123 (x) S 1 123 123 0 -1"); err == nil {
		t.Error("truncated fields should be rejected")
	}
	if _, err := parseProcStat("123 (x)"); err == nil {
		t.Error("no fields after comm should be rejected")
	}
	running := "123 (x) R" + strings.Replace(tail, "%s", "555", 1)
	id, err := parseProcStat(running)
	if err != nil || id.Zombie || id.StartToken != "555" {
		t.Errorf("state R: got %+v, %v", id, err)
	}
	dead := "123 (x) X" + strings.Replace(tail, "%s", "555", 1)
	if id, _ := parseProcStat(dead); !id.Zombie {
		t.Error("state X treated as zombie by implementation")
	}
}

func TestParseProcStatGroup(t *testing.T) {
	line := "123 (my (weird) cmd) S 1 456 789 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 1000 100"
	id, pgrp, sid, err := parseProcStatGroup(line)
	if err != nil || pgrp != 456 || sid != 789 || id.StartToken != "987654" {
		t.Fatalf("got %+v pgrp=%d sid=%d err=%v", id, pgrp, sid, err)
	}
	if _, _, _, err := parseProcStatGroup("123 (x) S 1 abc 789 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 1000"); err == nil {
		t.Error("non-numeric pgrp should be rejected")
	}
	if _, _, _, err := parseProcStatGroup("123 (x) S 1 456 abc 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 1000"); err == nil {
		t.Error("non-numeric session should be rejected")
	}
}

// TestHasSessionMarkerDefault_RetriesTransientEnviron: a process caught in
// execve can return an empty environ or a transient error; the marker read
// retries instead of treating it as "not ours". Gone or unreadable
// processes are not retried.
func TestHasSessionMarkerDefault_RetriesTransientEnviron(t *testing.T) {
	orig, origExiting := readEnviron, procExiting
	t.Cleanup(func() { readEnviron, procExiting = orig, origExiting })
	procExiting = func(int) bool { return false }
	good := []byte("A=1\x00AGENTD_SESSION_ID=s1\x00")

	for name, c := range map[string]struct {
		first     func() ([]byte, error)
		want      bool
		wantCalls int
	}{
		"empty then ok":         {func() ([]byte, error) { return nil, nil }, true, 2},
		"transient err then ok": {func() ([]byte, error) { return nil, syscall.EIO }, true, 2},
		"gone":                  {func() ([]byte, error) { return nil, os.ErrNotExist }, false, 1},
		"permission":            {func() ([]byte, error) { return nil, os.ErrPermission }, false, 1},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			readEnviron = func(string) ([]byte, error) {
				calls++
				if calls == 1 {
					return c.first()
				}
				return good, nil
			}
			got, _ := hasSessionMarkerDefault(1234, "s1")
			if got != c.want || calls != c.wantCalls {
				t.Errorf("got %v after %d reads, want %v after %d", got, calls, c.want, c.wantCalls)
			}
		})
	}

	calls := 0
	readEnviron = func(string) ([]byte, error) { calls++; return nil, nil }
	if got, err := hasSessionMarkerDefault(1234, "s1"); got || err != nil || calls != environReadAttempts {
		t.Errorf("always empty: got %v, %v after %d reads; want false, nil after %d", got, err, calls, environReadAttempts)
	}

	// An exiting process (e.g. just SIGKILLed by the group kill) has an empty
	// environ for good: no retries, so a big dying group cannot stall Destroy.
	procExiting = func(int) bool { return true }
	calls = 0
	if got, _ := hasSessionMarkerDefault(1234, "s1"); got || calls != 1 {
		t.Errorf("exiting: got %v after %d reads, want false after 1", got, calls)
	}
}

func TestProcExitingDefault(t *testing.T) {
	if procExitingDefault(os.Getpid()) {
		t.Error("the test process is not exiting")
	}
	if !procExitingDefault(1 << 30) {
		t.Error("a nonexistent pid counts as exiting")
	}
	// A zombie: a child that exited but has not been waited for.
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }()
	deadline := time.Now().Add(2 * time.Second)
	for !procExitingDefault(cmd.Process.Pid) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !procExitingDefault(cmd.Process.Pid) {
		t.Error("an unreaped exited child (zombie) counts as exiting")
	}
}

// TestKillVerifiedDefault_RealPidfd exercises the real pidfd syscalls: a
// verified child is killed, a rejected one is not.
func TestKillVerifiedDefault_RealPidfd(t *testing.T) {
	start := func() *exec.Cmd {
		cmd := exec.Command("sleep", "1000")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd
	}
	rejected := start()
	if err := killVerifiedDefault(rejected.Process.Pid, func() bool { return false }); !errors.Is(err, errNotVerified) {
		t.Fatalf("rejected: err=%v, want errNotVerified", err)
	}
	if syscall.Kill(rejected.Process.Pid, 0) != nil {
		t.Fatal("rejected process was signalled")
	}

	victim := start()
	if err := killVerifiedDefault(victim.Process.Pid, func() bool { return true }); err != nil {
		t.Fatalf("verified kill: %v", err)
	}
	if err := victim.Wait(); err == nil || !strings.Contains(err.Error(), "killed") {
		t.Errorf("victim wait = %v, want killed", err)
	}
}

// TestKillVerifiedDefault covers the pidfd flow with stubbed syscalls.
func TestKillVerifiedDefault(t *testing.T) {
	origOpen, origSend, origKill := pidfdOpen, pidfdSendSignal, sysKill
	t.Cleanup(func() { pidfdOpen, pidfdSendSignal, sysKill = origOpen, origSend, origKill })

	var order []string
	var sent, killed []int
	reset := func() { order, sent, killed = nil, nil, nil }
	verify := func(ok bool) func() bool {
		return func() bool { order = append(order, "verify"); return ok }
	}
	pidfdSendSignal = func(fd int, sig syscall.Signal) error { sent = append(sent, fd); return nil }
	sysKill = func(pid int, sig syscall.Signal) error { killed = append(killed, pid); return nil }

	// A real fd so the deferred Close is harmless.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	pidfdOpen = func(pid int) (int, error) {
		order = append(order, "open")
		fd, err := syscall.Dup(int(r.Fd()))
		return fd, err
	}

	reset()
	if err := killVerifiedDefault(42, verify(true)); err != nil || len(sent) != 1 || len(killed) != 0 {
		t.Errorf("pidfd path: err=%v sent=%v killed=%v", err, sent, killed)
	}
	if want := []string{"open", "verify"}; !reflect.DeepEqual(order, want) {
		t.Errorf("order %v, want %v (pidfd must be opened before verify)", order, want)
	}

	reset()
	if err := killVerifiedDefault(42, verify(false)); !errors.Is(err, errNotVerified) || len(sent) != 0 {
		t.Errorf("rejected: err=%v sent=%v", err, sent)
	}

	pidfdOpen = func(int) (int, error) { return -1, syscall.ESRCH }
	reset()
	if err := killVerifiedDefault(42, verify(true)); !errors.Is(err, errNotVerified) || len(sent)+len(killed) != 0 {
		t.Errorf("gone before open: err=%v sent=%v killed=%v", err, sent, killed)
	}

	pidfdOpen = func(int) (int, error) { return syscall.Dup(int(r.Fd())) }
	for name, c := range map[string]struct {
		sendErr    error
		wantErr    bool
		wantKilled bool
	}{
		"send ESRCH (exited after pin)":   {syscall.ESRCH, false, false},
		"send EPERM (seccomp) falls back": {syscall.EPERM, false, true},
		"send ENOSYS falls back":          {syscall.ENOSYS, false, true},
		"send other errno":                {syscall.EINVAL, true, false},
	} {
		pidfdSendSignal = func(int, syscall.Signal) error { return c.sendErr }
		reset()
		err := killVerifiedDefault(42, verify(true))
		if (err != nil) != c.wantErr || (len(killed) == 1) != c.wantKilled {
			t.Errorf("%s: err=%v killed=%v", name, err, killed)
		}
	}
	pidfdSendSignal = func(fd int, sig syscall.Signal) error { sent = append(sent, fd); return nil }

	for _, errno := range []syscall.Errno{syscall.ENOSYS, syscall.EPERM} {
		pidfdOpen = func(int) (int, error) { return -1, errno }
		reset()
		if err := killVerifiedDefault(42, verify(true)); err != nil || !reflect.DeepEqual(killed, []int{42}) {
			t.Errorf("%v fallback: err=%v killed=%v", errno, err, killed)
		}
		reset()
		if err := killVerifiedDefault(42, verify(false)); !errors.Is(err, errNotVerified) || len(killed) != 0 {
			t.Errorf("%v fallback rejected: err=%v killed=%v", errno, err, killed)
		}
	}
}

func TestEnvironHasEntry(t *testing.T) {
	env := []byte("PATH=/bin\x00AGENTD_SESSION_ID=abc\x00XAGENTD_SESSION_ID=def\x00")
	if !environHasEntry(env, "AGENTD_SESSION_ID=abc") {
		t.Error("exact entry not found")
	}
	for _, want := range []string{"AGENTD_SESSION_ID=ab", "AGENTD_SESSION_ID=def", "AGENTD_SESSION_ID=abcd"} {
		if environHasEntry(env, want) {
			t.Errorf("%q must not match", want)
		}
	}
}
