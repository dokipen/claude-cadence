//go:build unix

package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Tests in this file swap package globals (getpgid, getpgrp, sysKill), so
// they must not call t.Parallel.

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

// TestRestore_SkippedAliasOfLiveSessionIsNotReaped checks that a skipped
// record which aliases a restored live session (a copied or backup .json with
// the same ID, or with the same AgentPID and start token) neither kills the
// live process group nor releases the live session's PTY handle, regardless
// of which file sorts first.
func TestRestore_SkippedAliasOfLiveSessionIsNotReaped(t *testing.T) {
	const liveID = "11111111-1111-4111-8111-111111111111"
	const copyID = "22222222-2222-4222-8222-222222222222"
	tests := []struct {
		name     string
		copyFile string // file name of the alias record
		copyID   string
		copyName string
		// wantDestroyed are the PTY handle IDs expected to be released.
		wantDestroyed []string
	}{
		// Same ID, duplicate name, copy sorts after the live record.
		{"same id copy after", "zz-backup.json", liveID, "keeper", nil},
		// Same ID, copy sorts first: the copy is restored and the original
		// is the skipped duplicate; same ID, so still nothing is touched.
		{"same id copy first", "00-backup.json", liveID, "keeper", nil},
		// Different ID, same pid+token, duplicate name: the copy reattached
		// its own handle under copyID, which is released; liveID survives.
		{"same pid and token", "zz-backup.json", copyID, "keeper", []string{copyID}},
		// Invalid name sorting before the live record: reaping is deferred
		// until the live record is in the store.
		{"invalid name copy first", "00-backup.json", copyID, "-bad name", []string{copyID}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			live := makeSession(StateRunning)
			live.ID = liveID
			live.Name = "keeper"
			live.AgentPID = 4242
			live.AgentStartToken = "100"
			live.HolderSocket = "/h/live.sock"
			writeSessionFile(t, dir, live)

			alias := *live
			alias.ID = tt.copyID
			alias.Name = tt.copyName
			data, err := json.Marshal(sessionToRecord(alias))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, tt.copyFile), data, 0600); err != nil {
				t.Fatal(err)
			}
			p, err := NewPersister(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Stop()

			m := newManagerWithStore(NewStore(), map[string]bool{}, map[int]bool{4242: true})
			m.procIdentity = func(int) (ProcIdentity, error) { return ProcIdentity{StartToken: "100"}, nil }
			var killed []int
			m.killProcessGroup = func(pid int) error { killed = append(killed, pid); return nil }
			handles := map[string]bool{}
			m.ptyReconnect = func(id, _ string, _, _ int) error {
				if handles[id] {
					return errors.New("already exists")
				}
				handles[id] = true
				return nil
			}
			var destroyed []string
			m.ptyRelease = func(id string) error {
				destroyed = append(destroyed, id)
				if !handles[id] {
					return errors.New("not found")
				}
				delete(handles, id)
				return nil
			}

			if err := m.RestoreFromPersister(p); err != nil {
				t.Fatalf("RestoreFromPersister: %v", err)
			}
			if _, ok := m.store.Get(liveID); !ok {
				t.Fatal("live session should be restored")
			}
			if len(killed) != 0 {
				t.Errorf("killed = %v, want none: live session's group must not be reaped", killed)
			}
			if !handles[liveID] {
				t.Error("live session's PTY handle must survive")
			}
			if len(destroyed) != len(tt.wantDestroyed) {
				t.Fatalf("ptyRelease calls = %v, want %v", destroyed, tt.wantDestroyed)
			}
			for i := range destroyed {
				if destroyed[i] != tt.wantDestroyed[i] {
					t.Fatalf("ptyRelease calls = %v, want %v", destroyed, tt.wantDestroyed)
				}
			}
		})
	}
}

// TestRestore_DuplicateIDDifferentNameKeepsFirst checks that a second file
// carrying the same session ID under a different name (a copied or backup
// .json) neither replaces the live record, written by the persister as
// <id>.json, nor is reaped, and that a warning is logged. Neither the copy's
// state nor whether its file sorts before or after <id>.json may matter: a
// mid-destroy copy must not delete the live record's file or kill anything,
// and a running copy must not touch any PTY handle. The copy records its own
// confirmed-alive process (5151), so any path that reaps it is caught rather
// than masked by the same-process alias guard.
func TestRestore_DuplicateIDDifferentNameKeepsFirst(t *testing.T) {
	const liveID = "11111111-1111-4111-8111-111111111111"
	for _, copyFile := range []string{"00-backup.json", "zz-backup.json"} {
		for _, copyState := range []SessionState{StateRunning, StateStopped, StateCreating, StateDestroying} {
			t.Run(copyFile+"/"+copyState.String(), func(t *testing.T) {
				testRestoreDuplicateID(t, liveID, copyFile, copyState)
			})
		}
	}
}

func testRestoreDuplicateID(t *testing.T, liveID, copyFile string, copyState SessionState) {
	t.Helper()
	dir := t.TempDir()
	live := makeSession(StateRunning)
	live.ID = liveID
	live.Name = "keeper"
	live.AgentPID = 4242
	live.AgentStartToken = "100"
	live.HolderSocket = "/h/live.sock"
	writeSessionFile(t, dir, live)

	dup := *live
	dup.Name = "copy"
	dup.State = copyState
	dup.AgentPID = 5151
	dup.AgentStartToken = "200"
	dup.HolderSocket = "/h/copy.sock"
	data, err := json.Marshal(sessionToRecord(dup))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, copyFile), data, 0600); err != nil {
		t.Fatal(err)
	}
	p, err := NewPersister(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()

	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(old)

	m := newManagerWithStore(NewStore(), map[string]bool{}, map[int]bool{4242: true, 5151: true})
	m.procIdentity = func(pid int) (ProcIdentity, error) {
		if pid == 5151 {
			return ProcIdentity{StartToken: "200"}, nil
		}
		return ProcIdentity{StartToken: "100"}, nil
	}
	var killed []int
	m.killProcessGroup = func(pid int) error { killed = append(killed, pid); return nil }
	var reconnects []string
	m.ptyReconnect = func(id, _ string, _, _ int) error {
		reconnects = append(reconnects, id)
		return nil
	}
	var released []string
	m.ptyRelease = func(id string) error { released = append(released, id); return nil }

	if err := m.RestoreFromPersister(p); err != nil {
		t.Fatalf("RestoreFromPersister: %v", err)
	}

	got, ok := m.store.Get(liveID)
	if !ok {
		t.Fatal("live record should be restored")
	}
	if got.Name != "keeper" || got.State != StateRunning || got.AgentPID != 4242 {
		t.Errorf("stored record = name %q state %v pid %d, want the live record (keeper, running, 4242)", got.Name, got.State, got.AgentPID)
	}
	if _, ok := m.store.GetByName("copy"); ok {
		t.Error("duplicate-ID copy must not be indexed by name")
	}
	if n := len(m.store.List()); n != 1 {
		t.Errorf("store holds %d sessions, want 1", n)
	}
	if len(killed) != 0 {
		t.Errorf("killed = %v, want none: the skipped copy must not be reaped", killed)
	}
	if len(reconnects) != 1 || reconnects[0] != liveID {
		t.Errorf("ptyReconnect calls = %v, want only the live record's", reconnects)
	}
	if len(released) != 0 {
		t.Errorf("ptyRelease calls = %v, want none", released)
	}
	if _, err := os.Stat(filepath.Join(dir, liveID+".json")); err != nil {
		t.Errorf("live record's file must survive: %v", err)
	}
	out := logs.String()
	for _, want := range []string{
		"level=WARN",
		`msg="persist: session file duplicates another file's session ID, skipping"`,
		"file=" + copyFile,
		"id=" + liveID,
		"kept=" + liveID + ".json",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("want a duplicate-ID warning containing %q, logs:\n%s", want, out)
		}
	}
}

// TestDestroy_GroupKillOrderDependsOnHandleOwnership pins the order of the
// group kill and the PTY teardown in Destroy. A handle that spawned its
// process is torn down first (its killGroup is race-safe); for a reattached
// handle or no handle, the group is killed first, while the leader is still
// alive and its identity confirmable.
func TestDestroy_GroupKillOrderDependsOnHandleOwnership(t *testing.T) {
	tests := []struct {
		name        string
		ownsProcess bool
		want        []string
	}{
		{"reattached or no handle", false, []string{"kill", "ptyDestroy"}},
		{"spawned handle", true, []string{"ptyDestroy", "kill"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _ := groupKillMgr(t, ProcIdentity{StartToken: "100"})
			var events []string
			m.killProcessGroup = func(int) error { events = append(events, "kill"); return nil }
			m.ptyDestroy = func(string) error { events = append(events, "ptyDestroy"); return nil }
			m.ptyOwnsProcess = func(string) bool { return tt.ownsProcess }
			m.store.Add(&Session{ID: "s", Name: "s", State: StateStopped, AgentPID: 4242, AgentStartToken: "100"})
			if err := m.Destroy("s", true); err != nil {
				t.Fatalf("Destroy: %v", err)
			}
			if len(events) != len(tt.want) {
				t.Fatalf("events = %v, want %v", events, tt.want)
			}
			for i := range tt.want {
				if events[i] != tt.want[i] {
					t.Fatalf("events = %v, want %v", events, tt.want)
				}
			}
		})
	}
}
