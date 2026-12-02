//go:build unix

package session

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
)

// groupKillMgr returns a Manager whose identity checks report pid 4242 as
// alive with start token "100", and which records killProcessGroup calls
// instead of signalling anything.
func groupKillMgr(t *testing.T, ident ProcIdentity) (*Manager, *[]int) {
	t.Helper()
	m := newTestManager(map[string]bool{}, map[int]bool{4242: true})
	m.procIdentity = func(int) (ProcIdentity, error) { return ident, nil }
	var killed []int
	m.killProcessGroup = func(pid int) error { killed = append(killed, pid); return nil }
	return m, &killed
}

func TestDestroy_KillsProcessGroupOnlyWhenIdentityConfirmed(t *testing.T) {
	tests := []struct {
		name     string
		token    string
		ident    ProcIdentity
		wantKill bool
	}{
		{"confirmed", "100", ProcIdentity{StartToken: "100"}, true},
		{"recycled pid", "100", ProcIdentity{StartToken: "999"}, false},
		{"zombie", "100", ProcIdentity{StartToken: "100", Zombie: true}, false},
		{"no token", "", ProcIdentity{StartToken: "100"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, killed := groupKillMgr(t, tt.ident)
			m.store.Add(&Session{ID: "s", Name: "s", State: StateStopped, AgentPID: 4242, AgentStartToken: tt.token})
			if err := m.Destroy("s", true); err != nil {
				t.Fatalf("Destroy: %v", err)
			}
			if _, ok := m.store.Get("s"); ok {
				t.Error("record should be removed")
			}
			if tt.wantKill && (len(*killed) != 1 || (*killed)[0] != 4242) {
				t.Errorf("killed = %v, want [4242]", *killed)
			}
			if !tt.wantKill && len(*killed) != 0 {
				t.Errorf("killed = %v, want none", *killed)
			}
		})
	}
}

func TestDestroy_KillGroupFailureStillRemovesRecord(t *testing.T) {
	m, _ := groupKillMgr(t, ProcIdentity{StartToken: "100"})
	m.killProcessGroup = func(int) error { return errors.New("boom") }
	m.store.Add(&Session{ID: "s", Name: "s", State: StateStopped, AgentPID: 4242, AgentStartToken: "100"})
	if err := m.Destroy("s", true); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if _, ok := m.store.Get("s"); ok {
		t.Error("record should be removed even when the group kill fails")
	}
}

func TestDestroy_RunningWithoutForceDoesNotKill(t *testing.T) {
	m, killed := groupKillMgr(t, ProcIdentity{StartToken: "100"})
	m.ptyHasSession = func(string) bool { return true }
	m.store.Add(&Session{ID: "s", Name: "s", State: StateRunning, AgentPID: 4242, AgentStartToken: "100"})
	err := m.Destroy("s", false)
	var se *Error
	if !errors.As(err, &se) || se.Code != ErrFailedPrecondition {
		t.Fatalf("Destroy(force=false) = %v, want ErrFailedPrecondition", err)
	}
	if len(*killed) != 0 {
		t.Errorf("killed = %v, want none", *killed)
	}
	if _, ok := m.store.Get("s"); !ok {
		t.Error("record should be kept")
	}
}

func TestRestore_SkippedRecordsKillConfirmedGroup(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(first, second *Session)
		token    string
		wantKill bool
	}{
		{"duplicate name confirmed", func(a, b *Session) { b.Name = a.Name }, "100", true},
		{"duplicate name recycled pid", func(a, b *Session) { b.Name = a.Name }, "999", false},
		{"invalid name confirmed", func(_, b *Session) { b.Name = "-bad name" }, "100", true},
		{"too-long name confirmed", func(_, b *Session) {
			b.Name = strings.Repeat("a", maxSessionNameLen+1)
		}, "100", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			first := makeSession(StateStopped)
			first.Name = "keeper"
			second := makeSession(StateStopped)
			second.Name = "other"
			second.AgentPID = 4242
			second.AgentStartToken = tt.token
			tt.mutate(first, second)
			// LoadAll reads files in directory (ID) order; fix the IDs so
			// the pid-less record is restored first and the pid-carrying
			// one is the duplicate that gets skipped.
			first.ID = "00000000-0000-4000-8000-000000000001"
			second.ID = "ffffffff-ffff-4fff-bfff-ffffffffffff"
			writeSessionFile(t, dir, first)
			writeSessionFile(t, dir, second)
			p, err := NewPersister(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Stop()

			m := newManagerWithStore(NewStore(), map[string]bool{}, map[int]bool{4242: true})
			m.procIdentity = func(int) (ProcIdentity, error) { return ProcIdentity{StartToken: "100"}, nil }
			var killed []int
			m.killProcessGroup = func(pid int) error { killed = append(killed, pid); return nil }
			if err := m.RestoreFromPersister(p); err != nil {
				t.Fatalf("RestoreFromPersister: %v", err)
			}
			if _, ok := m.store.Get(second.ID); ok {
				t.Fatal("second record should have been skipped")
			}
			if _, ok := m.store.Get(first.ID); !ok && tt.name[:9] == "duplicate" {
				t.Fatal("first record should have been kept")
			}
			if tt.wantKill && (len(killed) != 1 || killed[0] != 4242) {
				t.Errorf("killed = %v, want [4242]", killed)
			}
			if !tt.wantKill && len(killed) != 0 {
				t.Errorf("killed = %v, want none", killed)
			}
		})
	}
}

func TestKillProcessGroupDefault_RefusesOwnGroup(t *testing.T) {
	var signalled []int
	origPgid, origPgrp, origKill := getpgid, getpgrp, sysKill
	t.Cleanup(func() { getpgid, getpgrp, sysKill = origPgid, origPgrp, origKill })
	sysKill = func(pid int, _ syscall.Signal) error { signalled = append(signalled, pid); return nil }

	// pid leads agentd's own group.
	getpgrp = func() int { return 5000 }
	getpgid = func(int) (int, error) { return 5000, nil }
	if err := killProcessGroupDefault(5000); !errors.Is(err, errOwnProcessGroup) {
		t.Errorf("own group leader: err = %v, want errOwnProcessGroup", err)
	}
	// pid is a non-leader member of agentd's group: kill only pid.
	if err := killProcessGroupDefault(5001); err != nil {
		t.Errorf("own group member: %v", err)
	}
	// pid leads its own, different group: kill the group.
	getpgid = func(pid int) (int, error) { return pid, nil }
	if err := killProcessGroupDefault(6000); err != nil {
		t.Errorf("own group leader elsewhere: %v", err)
	}
	// pid belongs to some other group it does not lead: kill only pid.
	getpgid = func(int) (int, error) { return 7000, nil }
	if err := killProcessGroupDefault(6001); err != nil {
		t.Errorf("non-leader: %v", err)
	}
	// agentd itself and pid <= 1 are never signalled.
	getpgid = func(pid int) (int, error) { return pid, nil }
	if err := killProcessGroupDefault(os.Getpid()); err == nil {
		t.Error("agentd's own pid should be refused")
	}
	if err := killProcessGroupDefault(1); err == nil {
		t.Error("pid 1 should be refused")
	}

	want := []int{5001, -6000, 6001}
	if len(signalled) != len(want) {
		t.Fatalf("signalled = %v, want %v", signalled, want)
	}
	for i := range want {
		if signalled[i] != want[i] {
			t.Fatalf("signalled = %v, want %v", signalled, want)
		}
	}
}
