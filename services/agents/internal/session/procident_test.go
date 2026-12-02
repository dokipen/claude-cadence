package session

import (
	"testing"
	"time"
)

func identMgr(ptySessions map[string]bool, alive map[int]bool, id ProcIdentity) *Manager {
	m := newTestManager(ptySessions, alive)
	m.procIdentity = func(pid int) (ProcIdentity, error) { return id, nil }
	return m
}

func TestAgentAlive_MatchingIdentity(t *testing.T) {
	m := identMgr(nil, map[int]bool{42: true}, ProcIdentity{StartToken: "100"})
	if !m.agentAlive(&Session{ID: "a", AgentPID: 42, AgentStartToken: "100"}) {
		t.Error("matching identity should be alive")
	}
}

func TestAgentAlive_RecycledPIDIsDead(t *testing.T) {
	m := identMgr(nil, map[int]bool{42: true}, ProcIdentity{StartToken: "999"})
	if m.agentAlive(&Session{ID: "a", AgentPID: 42, AgentStartToken: "100"}) {
		t.Error("mismatched start token should be dead")
	}
}

func TestAgentAlive_ZombieIsDead(t *testing.T) {
	m := identMgr(nil, map[int]bool{42: true}, ProcIdentity{StartToken: "100", Zombie: true})
	if m.agentAlive(&Session{ID: "a", AgentPID: 42, AgentStartToken: "100"}) {
		t.Error("zombie should be dead")
	}
	if m.agentAlive(&Session{ID: "a", AgentPID: 42}) {
		t.Error("zombie without token should be dead")
	}
}

func TestAgentAlive_LegacyRecordWithoutToken(t *testing.T) {
	m := identMgr(nil, map[int]bool{42: true}, ProcIdentity{StartToken: "999"})
	if !m.agentAlive(&Session{ID: "a", AgentPID: 42}) {
		t.Error("legacy record without token should fall back to kill(0) alive")
	}
	m2 := identMgr(nil, map[int]bool{}, ProcIdentity{})
	if m2.agentAlive(&Session{ID: "a", AgentPID: 42}) {
		t.Error("kill(0) failure should be dead")
	}
}

func TestAgentAlive_IdentityUnsupportedFallsBack(t *testing.T) {
	m := newTestManager(nil, map[int]bool{42: true})
	m.procIdentity = func(int) (ProcIdentity, error) { return ProcIdentity{}, errProcIdentUnsupported }
	if !m.agentAlive(&Session{ID: "a", AgentPID: 42, AgentStartToken: "100"}) {
		t.Error("unsupported platform should degrade to legacy alive")
	}
}

func TestRecoverIfAlive_RejectsRecycledAndZombie(t *testing.T) {
	for name, id := range map[string]ProcIdentity{
		"recycled": {StartToken: "999"},
		"zombie":   {StartToken: "100", Zombie: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := identMgr(map[string]bool{}, map[int]bool{42: true}, id)
			sess := &Session{ID: "s", Name: "s", State: StateStopped, AgentPID: 42, AgentStartToken: "100",
				CreatedAt: time.Now().Add(-time.Hour), StoppedAt: time.Now().Add(-time.Minute)}
			m.store.Add(sess)
			if m.recoverIfAlive(sess) {
				t.Error("must not resurrect")
			}
			if got, _ := m.store.Get("s"); got.State != StateStopped {
				t.Errorf("state = %s, want stopped", got.State)
			}
		})
	}
}

func TestReconcile_RecycledPIDStopsSession(t *testing.T) {
	m := identMgr(map[string]bool{"s": true}, map[int]bool{42: true}, ProcIdentity{StartToken: "999"})
	sess := &Session{ID: "s", Name: "s", State: StateRunning, AgentPID: 42, AgentStartToken: "100", CreatedAt: time.Now()}
	m.store.Add(sess)
	m.reconcile(sess)
	if sess.State != StateStopped {
		t.Errorf("state = %s, want stopped", sess.State)
	}
}

func TestReconcile_NoPTYHoldExpiry(t *testing.T) {
	m := identMgr(map[string]bool{}, map[int]bool{42: true}, ProcIdentity{StartToken: "100"})
	m.noPTYSince = map[string]time.Time{}
	m.SetNoPTYHold(time.Hour)
	sess := &Session{ID: "s", Name: "s", State: StateRunning, AgentPID: 42, AgentStartToken: "100", CreatedAt: time.Now()}
	m.store.Add(sess)

	m.reconcile(sess)
	if sess.State != StateRunning {
		t.Fatalf("state = %s, want running within hold", sess.State)
	}
	m.noPTYSince["s"] = time.Now().Add(-2 * time.Hour)
	m.reconcile(sess)
	if sess.State != StateStopped {
		t.Errorf("state = %s, want stopped after hold expiry", sess.State)
	}
}

func TestReconcile_NoPTYHoldZeroIsUnlimited(t *testing.T) {
	m := identMgr(map[string]bool{}, map[int]bool{42: true}, ProcIdentity{StartToken: "100"})
	m.noPTYSince = map[string]time.Time{"s": time.Now().Add(-1000 * time.Hour)}
	sess := &Session{ID: "s", Name: "s", State: StateRunning, AgentPID: 42, CreatedAt: time.Now()}
	m.store.Add(sess)
	m.reconcile(sess)
	if sess.State != StateRunning {
		t.Errorf("state = %s, want running with unlimited hold", sess.State)
	}
}

func TestPersist_StartTokenRoundTripAndLegacy(t *testing.T) {
	s := recordToSession(sessionToRecord(Session{ID: "x", AgentPID: 1, AgentStartToken: "tok"}))
	if s.AgentStartToken != "tok" {
		t.Errorf("token = %q", s.AgentStartToken)
	}
	if recordToSession(sessionRecord{ID: "y"}).AgentStartToken != "" {
		t.Error("legacy record should have empty token")
	}
}
