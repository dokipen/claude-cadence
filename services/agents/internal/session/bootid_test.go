package session

import (
	"testing"
)

const (
	bootA = "boot-a"
	bootB = "boot-b"
)

func TestAgentIdentityConfirmed_BootID(t *testing.T) {
	tests := []struct {
		name     string
		recorded string
		current  string
		want     bool
	}{
		{"match", bootA, bootA, true},
		{"mismatch", bootA, bootB, false},
		{"legacy record without boot id", "", bootB, true},
		{"legacy record, current unknown", "", "", true},
		{"recorded, current unknown", bootA, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := identMgr(nil, map[int]bool{5: true}, ProcIdentity{StartToken: "100"})
			m.bootID = tt.current
			sess := &Session{ID: "s", AgentPID: 5, AgentStartToken: "100", AgentBootID: tt.recorded}
			if got := m.agentIdentityConfirmed(sess); got != tt.want {
				t.Errorf("agentIdentityConfirmed = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAgentAlive_BootID(t *testing.T) {
	tests := []struct {
		name     string
		recorded string
		current  string
		want     bool
	}{
		{"match", bootA, bootA, true},
		{"mismatch", bootA, bootB, false},
		{"legacy record without boot id", "", bootB, true},
		// agentAlive fails open: an unreadable current boot id is not proof
		// that the process is gone.
		{"recorded, current unknown", bootA, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := identMgr(nil, map[int]bool{5: true}, ProcIdentity{StartToken: "100"})
			m.bootID = tt.current
			sess := &Session{ID: "s", AgentPID: 5, AgentStartToken: "100", AgentBootID: tt.recorded}
			if got := m.agentAlive(sess); got != tt.want {
				t.Errorf("agentAlive = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAgentAlive_BootMismatchWithoutProcIdentity(t *testing.T) {
	m := newTestManager(nil, map[int]bool{5: true})
	m.bootID = bootB
	sess := &Session{ID: "s", AgentPID: 5, AgentStartToken: "100", AgentBootID: bootA}
	if m.agentAlive(sess) {
		t.Error("a process from a previous boot must be dead even without identity support")
	}
}

func TestRestoreCreating_BootMismatchNotKilled(t *testing.T) {
	for _, tt := range []struct {
		name     string
		recorded string
		wantKill bool
	}{
		{"same boot", bootA, true},
		{"previous boot", bootB, false},
		{"legacy record", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			sess := makeSession(StateCreating)
			sess.AgentPID = 777
			sess.AgentStartToken = "100"
			sess.AgentBootID = tt.recorded
			writeSessionFile(t, dir, sess)
			p, err := NewPersister(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Stop()
			m := newManagerWithStore(NewStore(), map[string]bool{}, map[int]bool{777: true})
			m.bootID = bootA
			m.procIdentity = func(int) (ProcIdentity, error) { return ProcIdentity{StartToken: "100"}, nil }
			var killed []int
			m.killProcessGroup = func(pid int) error { killed = append(killed, pid); return nil }
			if err := m.RestoreFromPersister(p); err != nil {
				t.Fatal(err)
			}
			if got := len(killed) == 1 && killed[0] == 777; got != tt.wantKill {
				t.Errorf("killed = %v, wantKill %v", killed, tt.wantKill)
			}
		})
	}
}

func TestLiveSessionWithProcess_BootID(t *testing.T) {
	for _, tt := range []struct {
		name        string
		live, other string
		wantOwner   bool
	}{
		{"same boot", bootA, bootA, true},
		{"different boots", bootA, bootB, false},
		{"live record legacy", "", bootA, true},
		{"skipped record legacy", bootA, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := newTestManager(nil, nil)
			m.store.Add(&Session{ID: "live", AgentPID: 5, AgentStartToken: "100", AgentBootID: tt.live})
			got := m.liveSessionWithProcess(&Session{ID: "copy", AgentPID: 5, AgentStartToken: "100", AgentBootID: tt.other})
			if (got != nil) != tt.wantOwner {
				t.Errorf("owner = %v, wantOwner %v", got, tt.wantOwner)
			}
		})
	}
}

func TestPersist_BootIDRoundTripAndLegacy(t *testing.T) {
	s := recordToSession(sessionToRecord(Session{ID: "x", AgentPID: 1, AgentStartToken: "1", AgentBootID: bootA}))
	if s.AgentBootID != bootA {
		t.Errorf("boot id = %q, want %q", s.AgentBootID, bootA)
	}
	if recordToSession(sessionRecord{ID: "y", AgentStartToken: "1"}).AgentBootID != "" {
		t.Error("legacy record should have empty boot id")
	}
}
