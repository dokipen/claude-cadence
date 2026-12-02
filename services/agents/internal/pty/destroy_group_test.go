//go:build unix

package pty

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// alive reports whether pid exists and is not a zombie. A killed background
// child is reparented to init (or a subreaper) once the shell dies, but if
// nothing reaps it promptly it lingers as a zombie; kill(pid, 0) still
// succeeds on a zombie, so check the process state too to avoid flakes.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		// ps exits non-zero when the pid is gone.
		return false
	}
	return !strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

func TestPTYManager_DestroyKillsWholeProcessGroup(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "sleep.pid")
	m := NewPTYManager(PTYConfig{})
	// The child ignores SIGHUP: otherwise the kernel's hangup of the
	// foreground group when the session leader dies would kill it even
	// without a group kill, hiding the bug.
	script := "trap '' HUP; sleep 1000 & echo $! > " + pidfile + "; wait"
	if err := m.Create("grp", "", []string{"sh", "-c", script}, nil, 80, 24); err != nil {
		t.Fatalf("Create: %v", err)
	}

	var sleepPID int
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && sleepPID == 0 {
		if b, err := os.ReadFile(pidfile); err == nil {
			sleepPID, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if sleepPID == 0 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if sleepPID == 0 {
		_ = m.Destroy("grp")
		t.Fatal("background child pid never recorded")
	}
	t.Cleanup(func() { _ = syscall.Kill(sleepPID, syscall.SIGKILL) })

	if !m.OwnsProcess("grp") {
		t.Error("OwnsProcess should be true for a spawned session")
	}
	if err := m.Destroy("grp"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if m.OwnsProcess("grp") {
		t.Error("OwnsProcess should be false once the session is destroyed")
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && alive(sleepPID) {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(sleepPID) {
		t.Errorf("background child %d survived PTYManager.Destroy", sleepPID)
	}
}
