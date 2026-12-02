package session

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// restoreCreating restores a persisted Creating session with the given PID and
// token and returns the restored session and the PIDs passed to killProcessGroup.
func restoreCreating(t *testing.T, token string, identFn func(int) (ProcIdentity, error)) (*Session, []int) {
	t.Helper()
	dir := t.TempDir()
	sess := makeSession(StateCreating)
	sess.AgentPID = 777
	sess.AgentStartToken = token
	writeSessionFile(t, dir, sess)
	p, err := NewPersister(dir)
	if err != nil {
		t.Fatalf("NewPersister: %v", err)
	}
	defer p.Stop()

	store := NewStore()
	m := newManagerWithStore(store, map[string]bool{}, map[int]bool{777: true})
	m.procIdentity = identFn
	var killed []int
	m.killProcessGroup = func(pid int) error { killed = append(killed, pid); return nil }
	if err := m.RestoreFromPersister(p); err != nil {
		t.Fatalf("RestoreFromPersister: %v", err)
	}
	got, ok := store.Get(sess.ID)
	if !ok {
		t.Fatal("session missing after restore")
	}
	return got, killed
}

func TestRestoreCreating_OrphanKillGuard(t *testing.T) {
	ident := func(id ProcIdentity, err error) func(int) (ProcIdentity, error) {
		return func(int) (ProcIdentity, error) { return id, err }
	}
	tests := []struct {
		name     string
		token    string
		fn       func(int) (ProcIdentity, error)
		wantKill bool
	}{
		{"matching numeric token kills", "100", ident(ProcIdentity{StartToken: "100"}, nil), true},
		{"recycled pid", "100", ident(ProcIdentity{StartToken: "999"}, nil), false},
		{"zombie", "100", ident(ProcIdentity{StartToken: "100", Zombie: true}, nil), false},
		{"empty token", "", ident(ProcIdentity{StartToken: "100"}, nil), false},
		{"legacy non-numeric token", "Mon Jan  2 15:04:05 2006", ident(ProcIdentity{StartToken: "100"}, nil), false},
		{"identity error", "100", ident(ProcIdentity{}, errors.New("boom")), false},
		{"nil procIdentity", "100", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, killed := restoreCreating(t, tt.token, tt.fn)
			if got.State != StateError {
				t.Errorf("state = %v, want error", got.State)
			}
			if tt.wantKill && (len(killed) != 1 || killed[0] != 777) {
				t.Errorf("killed = %v, want [777]", killed)
			}
			if !tt.wantKill && len(killed) != 0 {
				t.Errorf("killed = %v, want none", killed)
			}
		})
	}
}

func TestRestoreRunning_Identity(t *testing.T) {
	tests := []struct {
		name string
		id   ProcIdentity
		want SessionState
	}{
		{"recycled pid", ProcIdentity{StartToken: "999"}, StateStopped},
		{"zombie", ProcIdentity{StartToken: "100", Zombie: true}, StateStopped},
		{"matching", ProcIdentity{StartToken: "100"}, StateRunning},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			sess := makeSession(StateRunning)
			sess.AgentPID = 777
			sess.AgentStartToken = "100"
			writeSessionFile(t, dir, sess)
			p, err := NewPersister(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Stop()
			store := NewStore()
			m := newManagerWithStore(store, map[string]bool{}, map[int]bool{777: true})
			m.procIdentity = func(int) (ProcIdentity, error) { return tt.id, nil }
			if err := m.RestoreFromPersister(p); err != nil {
				t.Fatal(err)
			}
			got, _ := store.Get(sess.ID)
			if got.State != tt.want {
				t.Errorf("state = %v, want %v", got.State, tt.want)
			}
			if tt.want == StateStopped && got.StoppedAt.IsZero() {
				t.Error("StoppedAt should be set")
			}
		})
	}
}

func TestRestore_ClearsNoPTYSince(t *testing.T) {
	dir := t.TempDir()
	sess := makeSession(StateStopped)
	writeSessionFile(t, dir, sess)
	p, err := NewPersister(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	m := newManagerWithStore(NewStore(), map[string]bool{}, map[int]bool{})
	m.noPTYSince[sess.ID] = time.Now().Add(-time.Hour)
	if err := m.RestoreFromPersister(p); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.noPTYSince[sess.ID]; ok {
		t.Error("restore should clear noPTYSince")
	}
}

// Create spawns a real PTY and cannot be unit-tested cheaply, so the token
// capture it relies on is tested directly.
func TestCaptureStartToken(t *testing.T) {
	m := newTestManager(nil, nil)
	if got := m.captureStartToken("s", 5); got != "" {
		t.Errorf("nil procIdentity: got %q", got)
	}
	m.procIdentity = func(pid int) (ProcIdentity, error) { return ProcIdentity{StartToken: "12345"}, nil }
	if got := m.captureStartToken("s", 5); got != "12345" {
		t.Errorf("got %q, want 12345", got)
	}
	if got := m.captureStartToken("s", 0); got != "" {
		t.Errorf("pid 0: got %q", got)
	}
	m.procIdentity = func(int) (ProcIdentity, error) { return ProcIdentity{}, errors.New("boom") }
	if got := m.captureStartToken("s", 5); got != "" {
		t.Errorf("error: got %q", got)
	}
	m.procIdentity = func(int) (ProcIdentity, error) { return ProcIdentity{}, errProcIdentUnsupported }
	if got := m.captureStartToken("s", 5); got != "" {
		t.Errorf("unsupported: got %q", got)
	}
	m.procIdentity = func(int) (ProcIdentity, error) { return ProcIdentity{StartToken: "Mon Jan 2"}, nil }
	if got := m.captureStartToken("s", 5); got != "" {
		t.Errorf("non-numeric: got %q", got)
	}
}

func TestReconcile_NoPTY_MismatchStopsImmediately(t *testing.T) {
	for name, id := range map[string]ProcIdentity{
		"recycled": {StartToken: "999"},
		"zombie":   {StartToken: "100", Zombie: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := identMgr(map[string]bool{}, map[int]bool{42: true}, id)
			m.noPTYSince = map[string]time.Time{}
			m.SetNoPTYHold(time.Hour)
			sess := &Session{ID: "s", Name: "s", State: StateRunning, AgentPID: 42, AgentStartToken: "100", CreatedAt: time.Now()}
			m.store.Add(sess)
			m.reconcile(sess)
			if sess.State != StateStopped {
				t.Errorf("state = %v, want stopped", sess.State)
			}
			if _, ok := m.noPTYSince["s"]; ok {
				t.Error("hold timer should not be set")
			}
		})
	}
}

func TestReconcile_PTYReturnClearsHold(t *testing.T) {
	pty := map[string]bool{}
	m := identMgr(pty, map[int]bool{42: true}, ProcIdentity{StartToken: "100"})
	m.noPTYSince = map[string]time.Time{}
	m.SetNoPTYHold(time.Hour)
	sess := &Session{ID: "s", Name: "s", State: StateRunning, AgentPID: 42, AgentStartToken: "100", CreatedAt: time.Now()}
	m.store.Add(sess)
	m.reconcile(sess)
	if _, ok := m.noPTYSince["s"]; !ok {
		t.Fatal("hold timer should be set after first sighting")
	}
	pty["s"] = true
	m.reconcile(sess)
	if _, ok := m.noPTYSince["s"]; ok {
		t.Error("hold timer should be cleared when PTY handle returns")
	}
	if sess.State != StateRunning {
		t.Errorf("state = %v, want running", sess.State)
	}
}

func TestNoPTYHoldExpired_Boundary(t *testing.T) {
	m := newTestManager(nil, nil)
	m.SetNoPTYHold(time.Hour)
	sess := &Session{ID: "s"}
	now := time.Now()

	// First sighting records and does not expire.
	if m.noPTYHoldExpired(sess, now) {
		t.Fatal("first sighting must not expire")
	}
	if !m.noPTYSince["s"].Equal(now) {
		t.Error("first sighting should record now")
	}
	if m.noPTYHoldExpired(sess, now.Add(time.Hour-time.Nanosecond)) {
		t.Error("just under hold should not expire")
	}
	if !m.noPTYHoldExpired(sess, now.Add(time.Hour)) {
		t.Error("elapsed == hold should expire (>=)")
	}

	// hold == 0 never expires, even long after.
	m.SetNoPTYHold(0)
	m.clearNoPTY("s")
	if m.noPTYHoldExpired(sess, now) {
		t.Error("hold=0 first sighting must not expire")
	}
	if m.noPTYHoldExpired(sess, now.Add(10000*time.Hour)) {
		t.Error("hold=0 must be unlimited")
	}
}

func TestReconcile_HoldZeroEmptySinceStaysRunning(t *testing.T) {
	m := identMgr(map[string]bool{}, map[int]bool{42: true}, ProcIdentity{StartToken: "100"})
	m.SetNoPTYHold(0)
	sess := &Session{ID: "s", Name: "s", State: StateRunning, AgentPID: 42, CreatedAt: time.Now()}
	m.store.Add(sess)
	m.reconcile(sess)
	if sess.State != StateRunning {
		t.Errorf("state = %v, want running", sess.State)
	}
}

func TestReconcile_HoldExpiryErrorNotResurrected(t *testing.T) {
	m := identMgr(map[string]bool{}, map[int]bool{42: true}, ProcIdentity{StartToken: "100"})
	m.noPTYSince = map[string]time.Time{"s": time.Now().Add(-2 * time.Hour)}
	m.SetNoPTYHold(time.Hour)
	sess := &Session{ID: "s", Name: "s", State: StateRunning, AgentPID: 42, AgentStartToken: "100", CreatedAt: time.Now()}
	m.store.Add(sess)
	m.reconcile(sess)
	if sess.State != StateError {
		t.Fatalf("state = %v, want error", sess.State)
	}
	if !strings.Contains(sess.ErrorMessage, "no PTY handle") {
		t.Errorf("ErrorMessage = %q", sess.ErrorMessage)
	}
	if _, ok := m.noPTYSince["s"]; ok {
		t.Error("hold timer should be cleared on expiry")
	}
	if m.recoverIfAlive(sess) {
		t.Error("recoverIfAlive must not resurrect an Error session")
	}
	if got, _ := m.store.Get("s"); got.State != StateError {
		t.Errorf("stored state = %v, want error", got.State)
	}
	m.reconcile(sess)
	if sess.State != StateError {
		t.Errorf("state after second reconcile = %v, want error", sess.State)
	}
}

func TestLookupIdentity_Cache(t *testing.T) {
	var calls int32
	m := newTestManager(nil, nil)
	m.procIdentity = func(int) (ProcIdentity, error) {
		atomic.AddInt32(&calls, 1)
		return ProcIdentity{StartToken: "1"}, nil
	}
	m.identCacheTTL = time.Hour
	_, _ = m.lookupIdentity(5)
	_, _ = m.lookupIdentity(5)
	if calls != 1 {
		t.Errorf("calls within TTL = %d, want 1", calls)
	}
	_, _ = m.lookupIdentity(6)
	if calls != 2 {
		t.Errorf("different pid should miss; calls = %d", calls)
	}

	// Expire the entry.
	m.identMu.Lock()
	e := m.identCache[5]
	e.at = time.Now().Add(-2 * time.Hour)
	m.identCache[5] = e
	m.identMu.Unlock()
	_, _ = m.lookupIdentity(5)
	if calls != 3 {
		t.Errorf("after TTL calls = %d, want 3", calls)
	}

	// TTL 0 disables caching.
	m.identCacheTTL = 0
	_, _ = m.lookupIdentity(5)
	_, _ = m.lookupIdentity(5)
	if calls != 5 {
		t.Errorf("TTL 0 calls = %d, want 5", calls)
	}
}

func TestAgentIdentityConfirmed_BypassesCache(t *testing.T) {
	var calls int32
	m := newTestManager(nil, map[int]bool{5: true})
	m.identCacheTTL = time.Hour
	m.procIdentity = func(int) (ProcIdentity, error) {
		atomic.AddInt32(&calls, 1)
		return ProcIdentity{StartToken: "1"}, nil
	}
	sess := &Session{ID: "s", AgentPID: 5, AgentStartToken: "1"}
	_, _ = m.lookupIdentity(5) // prime cache
	if !m.agentIdentityConfirmed(sess) || !m.agentIdentityConfirmed(sess) {
		t.Fatal("expected confirmed")
	}
	if calls != 3 {
		t.Errorf("calls = %d, want 3 (confirmed must not use cache)", calls)
	}
}

func TestIsNumericToken(t *testing.T) {
	for tok, want := range map[string]bool{
		"": false, "0": true, "123456": true, "12a": false, "-1": false,
		" 1": false, "1.5": false, "Mon Jan  2 15:04:05 2006": false,
	} {
		if got := isNumericToken(tok); got != want {
			t.Errorf("isNumericToken(%q) = %v, want %v", tok, got, want)
		}
	}
}

func TestAgentAlive_LegacyTokenFallsBackToZombieCheck(t *testing.T) {
	legacy := "Mon Jan  2 15:04:05 2006"
	m := identMgr(nil, map[int]bool{42: true}, ProcIdentity{StartToken: "999"})
	if !m.agentAlive(&Session{ID: "a", AgentPID: 42, AgentStartToken: legacy}) {
		t.Error("legacy token with live non-zombie pid should be alive (no comparison)")
	}
	mz := identMgr(nil, map[int]bool{42: true}, ProcIdentity{StartToken: "999", Zombie: true})
	if mz.agentAlive(&Session{ID: "a", AgentPID: 42, AgentStartToken: legacy}) {
		t.Error("legacy token with zombie should be dead")
	}
	md := identMgr(nil, map[int]bool{}, ProcIdentity{})
	if md.agentAlive(&Session{ID: "a", AgentPID: 42, AgentStartToken: legacy}) {
		t.Error("legacy token with dead pid should be dead")
	}
}

func TestWarnLookupFailure_OncePerSessionPID(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(old)

	m := newTestManager(nil, nil)
	sess := &Session{ID: "s", AgentPID: 5}
	err := errors.New("lookup boom")
	m.warnLookupFailure(sess, err)
	m.warnLookupFailure(sess, err)
	m.warnLookupFailure(sess, err)
	if n := strings.Count(buf.String(), "level=WARN"); n != 1 {
		t.Errorf("warn count = %d, want 1\n%s", n, buf.String())
	}
	if n := strings.Count(buf.String(), "level=DEBUG"); n != 2 {
		t.Errorf("debug count = %d, want 2", n)
	}
	// A new PID for the same session warns again.
	m.warnLookupFailure(&Session{ID: "s", AgentPID: 6}, err)
	if n := strings.Count(buf.String(), "level=WARN"); n != 2 {
		t.Errorf("warn count after new pid = %d, want 2", n)
	}
}

func TestAgentAlive_DeadWarningsOncePerSessionPID(t *testing.T) {
	tests := []struct {
		name string
		id   ProcIdentity
		msg  string
	}{
		{"recycled", ProcIdentity{StartToken: "200"}, "agent PID reused by a different process"},
		{"zombie", ProcIdentity{StartToken: "100", Zombie: true}, "agent process is a zombie"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
			defer slog.SetDefault(old)

			m := newTestManager(nil, map[int]bool{5: true, 6: true})
			m.procIdentity = func(int) (ProcIdentity, error) { return tt.id, nil }
			sess := &Session{ID: "s", AgentPID: 5, AgentStartToken: "100"}
			for i := 0; i < 3; i++ {
				if m.agentAlive(sess) {
					t.Fatal("agentAlive = true, want false")
				}
			}
			if n := strings.Count(buf.String(), "level=WARN msg=\""+tt.msg); n != 1 {
				t.Errorf("warn count = %d, want 1\n%s", n, buf.String())
			}
			if n := strings.Count(buf.String(), "level=DEBUG msg=\""+tt.msg); n != 2 {
				t.Errorf("debug count = %d, want 2\n%s", n, buf.String())
			}
			// A new PID for the same session warns again.
			m.agentAlive(&Session{ID: "s", AgentPID: 6, AgentStartToken: "100"})
			if n := strings.Count(buf.String(), "level=WARN msg=\""+tt.msg); n != 2 {
				t.Errorf("warn count after new pid = %d, want 2", n)
			}
			// forgetSession clears the marker.
			m.forgetSession(sess)
			m.agentAlive(sess)
			if n := strings.Count(buf.String(), "level=WARN msg=\""+tt.msg); n != 3 {
				t.Errorf("warn count after forgetSession = %d, want 3", n)
			}
		})
	}
}

func TestForgetSession_ClearsState(t *testing.T) {
	m := newTestManager(nil, nil)
	sess := &Session{ID: "s", AgentPID: 5}
	m.noPTYSince = map[string]time.Time{"s": time.Now()}
	m.warnLookupFailure(sess, errors.New("x"))
	if len(m.identWarned) != 1 {
		t.Fatalf("identWarned = %d, want 1", len(m.identWarned))
	}
	m.forgetSession(sess)
	if _, ok := m.noPTYSince["s"]; ok {
		t.Error("noPTYSince not cleared")
	}
	if len(m.identWarned) != 0 {
		t.Error("identWarned not cleared")
	}
}

func TestDestroy_ClearsNoPTYSince(t *testing.T) {
	m := newTestManager(nil, nil)
	m.noPTYSince = map[string]time.Time{}
	m.ptyDestroy = func(string) error { return nil }
	sess := &Session{ID: "s", Name: "s", State: StateStopped, CreatedAt: time.Now()}
	m.store.Add(sess)
	m.noPTYSince["s"] = time.Now()
	if err := m.Destroy("s", false); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if _, ok := m.noPTYSince["s"]; ok {
		t.Error("Destroy should clear noPTYSince")
	}
}
