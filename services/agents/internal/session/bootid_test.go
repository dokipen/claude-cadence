package session

import (
	"errors"
	"strings"
	"testing"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

func TestCreate_RecordsBootID(t *testing.T) {
	for _, tt := range []struct {
		name      string
		ident     func(int) (ProcIdentity, error)
		wantToken string
		wantBoot  string
	}{
		{"start token captured", func(int) (ProcIdentity, error) { return ProcIdentity{StartToken: "123"}, nil }, "123", "boot-x"},
		{"no start token", func(int) (ProcIdentity, error) { return ProcIdentity{}, errors.New("boom") }, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ptyMgr := pty.NewPTYManager(pty.PTYConfig{BufferSize: 4096})
			profiles := map[string]config.Profile{"sh": {Type: "shell", Command: "sleep 30"}}
			m := NewManager(NewStore(), ptyMgr, nil, nil, profiles, 0)
			m.bootID = "boot-x"
			m.procIdentity = tt.ident
			sess, err := m.Create(CreateRequest{AgentProfile: "sh", SessionName: "boot-id"})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			t.Cleanup(func() { _ = ptyMgr.Destroy(sess.ID) })
			stored, ok := m.store.Get(sess.ID)
			if !ok {
				t.Fatal("session missing from store")
			}
			for _, s := range []*Session{sess, stored} {
				if s.AgentStartToken != tt.wantToken || s.AgentBootID != tt.wantBoot {
					t.Errorf("token/boot = %q/%q, want %q/%q", s.AgentStartToken, s.AgentBootID, tt.wantToken, tt.wantBoot)
				}
			}
		})
	}
}

func TestCreate_UnknownBootIDRecordsEmpty(t *testing.T) {
	ptyMgr := pty.NewPTYManager(pty.PTYConfig{BufferSize: 4096})
	profiles := map[string]config.Profile{"sh": {Type: "shell", Command: "sleep 30"}}
	m := NewManager(NewStore(), ptyMgr, nil, nil, profiles, 0)
	m.bootID = "" // boot id unreadable at startup
	m.procIdentity = func(int) (ProcIdentity, error) { return ProcIdentity{StartToken: "123"}, nil }
	sess, err := m.Create(CreateRequest{AgentProfile: "sh", SessionName: "boot-id-unknown"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = ptyMgr.Destroy(sess.ID) })
	if sess.AgentStartToken != "123" || sess.AgentBootID != "" {
		t.Errorf("token/boot = %q/%q, want 123/empty", sess.AgentStartToken, sess.AgentBootID)
	}
	// Such a record behaves like a legacy one: the start token alone confirms.
	m.processAlive = func(int) bool { return true }
	sess.AgentPID = 5
	if !m.agentIdentityConfirmed(sess) {
		t.Error("record without boot id should be confirmed by its start token")
	}
}

func TestCurrentBootID(t *testing.T) {
	orig := readBootIDFn
	t.Cleanup(func() { readBootIDFn = orig })
	for _, tt := range []struct {
		name string
		fn   func() (string, error)
		want string
	}{
		{"ok", func() (string, error) { return "uuid:A", nil }, "uuid:A"},
		{"error", func() (string, error) { return "", errors.New("boom") }, ""},
		{"unsupported", func() (string, error) { return "", errProcIdentUnsupported }, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			readBootIDFn = tt.fn
			if got := currentBootID(); got != tt.want {
				t.Errorf("currentBootID() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseBootTime(t *testing.T) {
	got, err := parseBootTime("{ sec = 1785157983, usec = 636013 } Mon Jul 27 09:13:03 2026\n")
	if err != nil || got != "boottime:1785157983" {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, bad := range []string{"", "{ usec = 1 }", "{ sec = abc, usec = 1 }"} {
		if _, err := parseBootTime(bad); err == nil {
			t.Errorf("parseBootTime(%q): expected error", bad)
		}
	}
}

func TestSanitizeBootID(t *testing.T) {
	for _, ok := range []string{"", "0b2c6d1e-3f4a-4b5c-8d9e-0f1a2b3c4d5e", "uuid:FAC5BCCB-4ECF-4BE6-A1C7-FC75DB5FD3FD", "boottime:1785157983"} {
		if got := sanitizeBootID(ok); got != ok {
			t.Errorf("sanitizeBootID(%q) = %q, want unchanged", ok, got)
		}
	}
	for _, bad := range []string{strings.Repeat("a", maxBootIDLen+1), "boot id", "x\n", "a/b"} {
		if got := sanitizeBootID(bad); got != "" {
			t.Errorf("sanitizeBootID(%q) = %q, want empty", bad, got)
		}
	}
	if got := recordToSession(sessionRecord{ID: "z", AgentBootID: "bad value\n"}).AgentBootID; got != "" {
		t.Errorf("loaded invalid boot id = %q, want empty", got)
	}
}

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

func TestBootIDsDiffer(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{
		{"", "", false},
		{"x", "", false},
		{"x", "x", false},
		{"x", "y", true},
		{"uuid:A", "uuid:B", true},
		{"uuid:A", "uuid:A", false},
		// Different sources (UUID vs wall-clock boottime) cannot be compared.
		{"uuid:A", "boottime:1", false},
		{"boottime:1", "uuid:A", false},
		{"boottime:1", "boottime:2", true},
	} {
		if got := bootIDsDiffer(tt.a, tt.b); got != tt.want {
			t.Errorf("bootIDsDiffer(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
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
