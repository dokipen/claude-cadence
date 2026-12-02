package session

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// newTestManager creates a Manager wired with fake PTY and process liveness
// functions, suitable for unit tests that don't need a real PTY or syscall.
// ptySessions maps session IDs to whether they are "alive" in the PTY manager.
func newTestManager(ptySessions map[string]bool, alivePIDs map[int]bool) *Manager {
	store := NewStore()
	m := &Manager{
		store:         store,
		ptyHasSession: func(id string) bool { return ptySessions[id] },
		processAlive:  func(pid int) bool { return alivePIDs[pid] },
	}
	return m
}

func TestCleaner_ImmediateDestroyOnProcessExit(t *testing.T) {
	// Session is Running with a dead PID and an existing PTY session.
	// Cleaner should destroy it immediately (not wait for TTL).
	ptySessions := map[string]bool{"sess-1": true}
	alivePIDs := map[int]bool{} // PID 42 is not alive

	m := newTestManager(ptySessions, alivePIDs)
	sess := &Session{
		ID:        "sess-1",
		Name:      "test-1",
		State:     StateRunning,
		AgentPID:  42,
		CreatedAt: time.Now().Add(-5 * time.Minute),
		StoppedAt: time.Time{}, // not stopped yet
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, 0)
	cleaner.cleanup()

	// Session should be gone from the store.
	if _, ok := m.store.Get("sess-1"); ok {
		t.Error("expected session to be destroyed, but it still exists in the store")
	}
}

func TestCleaner_ImmediateDestroyOnPTYGone(t *testing.T) {
	// Session is Running, the PTY session is gone and the agent process is dead
	// (e.g., daemon restart killed it). Cleaner should destroy it immediately.
	// (A live process with a missing PTY handle is NOT destroyed; see #704.)
	ptySessions := map[string]bool{} // sess-2 is not in PTY manager
	alivePIDs := map[int]bool{}

	m := newTestManager(ptySessions, alivePIDs)
	sess := &Session{
		ID:        "sess-2",
		Name:      "test-2",
		State:     StateRunning,
		AgentPID:  42,
		CreatedAt: time.Now().Add(-5 * time.Minute),
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, 0)
	cleaner.cleanup()

	if _, ok := m.store.Get("sess-2"); ok {
		t.Error("expected session to be destroyed when PTY session is gone, but it still exists")
	}
}

func TestCleaner_ImmediateDestroyOnCreatingProcessExit(t *testing.T) {
	// Session is in StateCreating (not yet fully running) but process died.
	ptySessions := map[string]bool{"sess-3": true}
	alivePIDs := map[int]bool{} // PID 99 not alive

	m := newTestManager(ptySessions, alivePIDs)
	sess := &Session{
		ID:        "sess-3",
		Name:      "test-3",
		State:     StateCreating,
		AgentPID:  99,
		CreatedAt: time.Now().Add(-1 * time.Minute),
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, 0)
	cleaner.cleanup()

	if _, ok := m.store.Get("sess-3"); ok {
		t.Error("expected StateCreating session with dead process to be destroyed")
	}
}

func TestCleaner_SkipsRunningSessionWithAliveProcess(t *testing.T) {
	// Session is Running with an alive PID — should NOT be destroyed.
	ptySessions := map[string]bool{"sess-4": true}
	alivePIDs := map[int]bool{100: true}

	m := newTestManager(ptySessions, alivePIDs)
	sess := &Session{
		ID:        "sess-4",
		Name:      "test-4",
		State:     StateRunning,
		AgentPID:  100,
		CreatedAt: time.Now().Add(-5 * time.Minute),
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, 0)
	cleaner.cleanup()

	if _, ok := m.store.Get("sess-4"); !ok {
		t.Error("expected running session with alive process to NOT be destroyed")
	}
}

func TestCleaner_DestroysStoppedSessionPastTTL(t *testing.T) {
	// Session is already Stopped and has been for longer than the TTL.
	// Cleaner should destroy it.
	m := newTestManager(nil, nil)
	stoppedAt := time.Now().Add(-2 * time.Hour)
	sess := &Session{
		ID:        "sess-5",
		Name:      "test-5",
		State:     StateStopped,
		CreatedAt: stoppedAt.Add(-10 * time.Minute),
		StoppedAt: stoppedAt,
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, 0)
	cleaner.cleanup()

	if _, ok := m.store.Get("sess-5"); ok {
		t.Error("expected stale stopped session to be destroyed past TTL")
	}
}

func TestCleaner_SkipsStoppedSessionWithinTTL(t *testing.T) {
	// Session is Stopped but within the TTL — should NOT be destroyed.
	m := newTestManager(nil, nil)
	sess := &Session{
		ID:        "sess-6",
		Name:      "test-6",
		State:     StateStopped,
		CreatedAt: time.Now().Add(-30 * time.Minute),
		StoppedAt: time.Now().Add(-10 * time.Minute),
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, 0)
	cleaner.cleanup()

	if _, ok := m.store.Get("sess-6"); !ok {
		t.Error("expected stopped session within TTL to NOT be destroyed")
	}
}

func TestCleaner_DestroysErrorSessionPastTTL(t *testing.T) {
	// Session is in StateError and older than the TTL — should be destroyed.
	m := newTestManager(nil, nil)
	sess := &Session{
		ID:        "sess-7",
		Name:      "test-7",
		State:     StateError,
		CreatedAt: time.Now().Add(-3 * time.Hour),
		// StoppedAt is zero (error sessions may not set it) — falls back to CreatedAt
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, 0)
	cleaner.cleanup()

	if _, ok := m.store.Get("sess-7"); ok {
		t.Error("expected stale error session to be destroyed past TTL")
	}
}

func TestCleaner_SkipsErrorSessionWithinTTL(t *testing.T) {
	// Session is in StateError but within the TTL — should NOT be destroyed.
	m := newTestManager(nil, nil)
	sess := &Session{
		ID:        "sess-8",
		Name:      "test-8",
		State:     StateError,
		CreatedAt: time.Now().Add(-30 * time.Minute),
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, 0)
	cleaner.cleanup()

	if _, ok := m.store.Get("sess-8"); !ok {
		t.Error("expected error session within TTL to NOT be destroyed")
	}
}

func TestCleaner_EmptyStoreNoOp(t *testing.T) {
	// Empty store should not panic.
	m := newTestManager(nil, nil)
	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, 0)
	cleaner.cleanup() // must not panic
}

func TestCleaner_StartStop(t *testing.T) {
	// Start and Stop should not block or panic.
	m := newTestManager(nil, nil)
	cleaner := NewCleaner(m, time.Hour, 10*time.Millisecond, 0, 0)
	cleaner.Start()
	cleaner.Stop() // must return promptly
}

func TestCleaner_SkipsCreatingSessionWithNoPTY(t *testing.T) {
	// Session is in StateCreating with AgentPID 0 and no PTY entry — simulating
	// the window between store.Add() and PTY creation inside manager.Create().
	// The cleaner must not touch it; destroying it here would cause mustGet()
	// to return an error when Create() later calls it.
	ptySessions := map[string]bool{} // sess-race is NOT in PTY manager yet
	alivePIDs := map[int]bool{}      // PID 0 is NOT alive

	m := newTestManager(ptySessions, alivePIDs)
	sess := &Session{
		ID:        "sess-race",
		Name:      "test-race",
		State:     StateCreating,
		AgentPID:  0,
		CreatedAt: time.Now().Add(-1 * time.Minute),
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, 0)
	cleaner.cleanup()

	// Session must still be present — cleaner should have skipped it entirely.
	if _, ok := m.store.Get("sess-race"); !ok {
		t.Error("expected StateCreating session with no PTY and PID 0 to be skipped by cleaner, but it was destroyed")
	}
}

func TestCleaner_SkipsCreatingSessionWithinTimeout(t *testing.T) {
	// StateCreating + PID==0, session age < TTL — must NOT be reaped.
	m := newTestManager(nil, nil)
	sess := &Session{
		ID:        "sess-ttl-within",
		Name:      "test-ttl-within",
		State:     StateCreating,
		AgentPID:  0,
		CreatedAt: time.Now().Add(-30 * time.Second), // 30s old
	}
	m.store.Add(sess)

	ttl := time.Minute // 30s old < 1m TTL
	cleaner := NewCleaner(m, time.Hour, time.Minute, ttl, 0)
	cleaner.cleanup()

	if _, ok := m.store.Get("sess-ttl-within"); !ok {
		t.Error("expected StateCreating session within TTL to NOT be reaped")
	}
}

func TestCleaner_ReapsCreatingSessionPastTimeout(t *testing.T) {
	// StateCreating + PID==0, session age > TTL — must be transitioned to StateError.
	m := newTestManager(nil, nil)
	ttl := time.Minute
	sess := &Session{
		ID:        "sess-ttl-past",
		Name:      "test-ttl-past",
		State:     StateCreating,
		AgentPID:  0,
		CreatedAt: time.Now().Add(-2 * ttl), // 2× TTL old — should be reaped
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, time.Hour, time.Minute, ttl, 0)
	cleaner.cleanup()

	// Session must still exist in store (transitioned, not deleted).
	updated, ok := m.store.Get("sess-ttl-past")
	if !ok {
		t.Fatal("expected session to remain in store after reaping, but it was deleted")
	}
	if updated.State != StateError {
		t.Errorf("session.State = %v, want StateError", updated.State)
	}
}

func TestCleaner_SkipsCreatingSessionWhenTTLDisabled(t *testing.T) {
	// StateCreating + PID==0, very old session, but creatingSessionTTL == 0 — must NOT be reaped.
	m := newTestManager(nil, nil)
	sess := &Session{
		ID:        "sess-ttl-disabled",
		Name:      "test-ttl-disabled",
		State:     StateCreating,
		AgentPID:  0,
		CreatedAt: time.Now().Add(-24 * time.Hour), // very old
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, 0) // 0 = TTL disabled
	cleaner.cleanup()

	if _, ok := m.store.Get("sess-ttl-disabled"); !ok {
		t.Error("expected StateCreating session to NOT be reaped when creatingSessionTTL is disabled (0)")
	}
}

func TestCleaner_ReapsErrorSessionPastErrorTTL(t *testing.T) {
	// StateError session older than errorSessionTTL — should be destroyed.
	m := newTestManager(nil, nil)
	errorTTL := 5 * time.Minute
	sess := &Session{
		ID:        "sess-err-ttl-past",
		Name:      "test-err-ttl-past",
		State:     StateError,
		CreatedAt: time.Now().Add(-2 * errorTTL),
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, errorTTL)
	cleaner.cleanup()

	if _, ok := m.store.Get("sess-err-ttl-past"); ok {
		t.Error("expected StateError session past errorSessionTTL to be destroyed")
	}
}

func TestCleaner_SkipsErrorSessionWithinErrorTTL(t *testing.T) {
	// StateError session within errorSessionTTL — should NOT be destroyed.
	// Use distinct TTLs: staleTTL=30m, errorTTL=2h, age=1h.
	// Session is past staleTTL but within errorTTL, so it should be skipped.
	m := newTestManager(nil, nil)
	staleTTL := 30 * time.Minute
	errorTTL := 2 * time.Hour
	sess := &Session{
		ID:        "sess-err-ttl-within",
		Name:      "test-err-ttl-within",
		State:     StateError,
		CreatedAt: time.Now().Add(-time.Hour), // 1h old: past staleTTL but within errorTTL
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, staleTTL, time.Minute, 0, errorTTL)
	cleaner.cleanup()

	if _, ok := m.store.Get("sess-err-ttl-within"); !ok {
		t.Error("expected StateError session within errorSessionTTL to NOT be destroyed")
	}
}

func TestCleaner_ReapsErrorSessionPastErrorTTLWithinStaleTTL(t *testing.T) {
	// errorSessionTTL takes precedence over staleTTL:
	// staleTTL=2h, errorTTL=30m, age=1h — past errorTTL but within staleTTL.
	// Session should be destroyed because errorSessionTTL is the effective TTL.
	m := newTestManager(nil, nil)
	staleTTL := 2 * time.Hour
	errorTTL := 30 * time.Minute
	sess := &Session{
		ID:        "sess-err-ttl-precedence",
		Name:      "test-err-ttl-precedence",
		State:     StateError,
		CreatedAt: time.Now().Add(-time.Hour), // 1h old: past errorTTL, within staleTTL
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, staleTTL, time.Minute, 0, errorTTL)
	cleaner.cleanup()

	if _, ok := m.store.Get("sess-err-ttl-precedence"); ok {
		t.Error("expected StateError session past errorSessionTTL to be destroyed even though within staleTTL")
	}
}

func TestCleaner_ErrorTTLDisabledFallsBackToStaleTTL(t *testing.T) {
	// errorSessionTTL == 0 (disabled): StateError falls back to stale TTL.
	// Session is past the stale TTL — should be destroyed.
	m := newTestManager(nil, nil)
	sess := &Session{
		ID:        "sess-err-ttl-disabled",
		Name:      "test-err-ttl-disabled",
		State:     StateError,
		CreatedAt: time.Now().Add(-2 * time.Hour),
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, 0) // errorTTL disabled
	cleaner.cleanup()

	if _, ok := m.store.Get("sess-err-ttl-disabled"); ok {
		t.Error("expected StateError session past stale TTL to be destroyed when errorSessionTTL is disabled")
	}
}

// TestCleaner_ErrorSessionTTL_LatencyBaseline documents and verifies the
// cleanup latency contract for error sessions.
//
// Worst-case latency from StateError entry to reaping:
//
//	max_latency ≈ errorSessionTTL + cleanerInterval
//
// This test confirms the boundary conditions that produce that window:
//   - A session just at errorSessionTTL is reaped on the next cleanup call.
//   - A session 1ms before errorSessionTTL is NOT reaped (must wait another tick).
//
// In production (errorSessionTTL=5m, interval=30s) the cleanup window is 5m–5m30s.
func TestCleaner_ErrorSessionTTL_LatencyBaseline(t *testing.T) {
	const errorTTL = 5 * time.Minute

	m := newTestManager(map[string]bool{}, map[int]bool{})

	// Session that has exactly reached errorSessionTTL — must be reaped this tick.
	atTTL := &Session{
		ID:        "at-ttl",
		State:     StateError,
		CreatedAt: time.Now().Add(-errorTTL),
	}
	// Session 1ms short of errorSessionTTL — must survive this tick.
	beforeTTL := &Session{
		ID:        "before-ttl",
		State:     StateError,
		CreatedAt: time.Now().Add(-errorTTL + time.Millisecond),
	}
	m.store.Add(atTTL)
	m.store.Add(beforeTTL)

	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, errorTTL)
	cleaner.cleanup()

	if _, ok := m.store.Get("at-ttl"); ok {
		t.Error("session at errorSessionTTL boundary should be reaped on this tick")
	}
	if _, ok := m.store.Get("before-ttl"); !ok {
		t.Error("session 1ms before errorSessionTTL boundary must survive to the next tick")
	}
}

// Regression for #704: a Stopped session whose agent process is still alive
// must not be destroyed by the stale-TTL pass; it is restored to Running.
func TestCleaner_StoppedSessionWithLiveProcessIsRestoredNotDestroyed(t *testing.T) {
	ptySessions := map[string]bool{}
	alivePIDs := map[int]bool{42: true}

	m := newTestManager(ptySessions, alivePIDs)
	sess := &Session{
		ID:        "sess-704a",
		Name:      "test-704a",
		State:     StateStopped,
		AgentPID:  42,
		CreatedAt: time.Now().Add(-3 * time.Hour),
		StoppedAt: time.Now().Add(-2 * time.Hour), // older than TTL
	}
	m.store.Add(sess)

	cleaner := NewCleaner(m, time.Hour, time.Minute, 0, 0)
	cleaner.cleanup()

	got, ok := m.store.Get("sess-704a")
	if !ok {
		t.Fatal("live-process session was destroyed by stale-TTL pass")
	}
	if got.State != StateRunning {
		t.Errorf("state = %s, want %s", got.State, StateRunning)
	}
	if !got.StoppedAt.IsZero() {
		t.Errorf("StoppedAt = %v, want zero", got.StoppedAt)
	}
}

// Stopped sessions whose process is dead or never started are still destroyed
// by the stale-TTL pass (negative cases for #704).
func TestCleaner_StoppedSessionWithDeadOrNoPIDIsDestroyed(t *testing.T) {
	for name, pid := range map[string]int{"dead-pid": 42, "no-pid": 0} {
		t.Run(name, func(t *testing.T) {
			m := newTestManager(map[string]bool{}, map[int]bool{})
			m.store.Add(&Session{
				ID:        "sess-704n",
				Name:      "test-704n",
				State:     StateStopped,
				AgentPID:  pid,
				CreatedAt: time.Now().Add(-3 * time.Hour),
				StoppedAt: time.Now().Add(-2 * time.Hour),
			})

			NewCleaner(m, time.Hour, time.Minute, 0, 0).cleanup()

			if _, ok := m.store.Get("sess-704n"); ok {
				t.Error("stale stopped session with dead/no PID should be destroyed")
			}
		})
	}
}

// A recovered session with a saved holder socket and no PTY handle triggers a
// PTY holder reconnect attempt.
func TestRecoverIfAlive_ReconnectsPTY(t *testing.T) {
	m := newTestManager(map[string]bool{}, map[int]bool{42: true})
	var gotID, gotPath string
	var gotPID int
	m.ptyReconnect = func(id, holderSocket string, pid, holderPID int) error {
		gotID, gotPath, gotPID = id, holderSocket, pid
		return nil
	}
	sess := &Session{
		ID:           "sess-704r",
		Name:         "test-704r",
		State:        StateStopped,
		AgentPID:     42,
		HolderSocket: "/h/9.sock",
		CreatedAt:    time.Now().Add(-3 * time.Hour),
		StoppedAt:    time.Now().Add(-2 * time.Hour),
	}
	m.store.Add(sess)

	if !m.recoverIfAlive(sess) {
		t.Fatal("recoverIfAlive = false, want true")
	}
	if gotID != "sess-704r" || gotPath != "/h/9.sock" || gotPID != 42 {
		t.Errorf("ptyReconnect called with (%q, %q, %d)", gotID, gotPath, gotPID)
	}
	if sess.State != StateRunning {
		t.Errorf("state = %s, want running", sess.State)
	}
}

// fakeHolderReconnect is a ptyReconnect stand-in whose attempts block until
// the test releases them, so tests can observe an attempt in flight.
type fakeHolderReconnect struct {
	t        *testing.T
	started  chan string
	release  chan error // the result of the attempt being released
	mu       sync.Mutex
	calls    int
	attached map[string]bool
}

func newFakeHolderReconnect(t *testing.T, m *Manager) *fakeHolderReconnect {
	f := &fakeHolderReconnect{t: t, started: make(chan string, 4), release: make(chan error), attached: map[string]bool{}}
	m.ptyReconnect = func(id, holderSocket string, pid, holderPID int) error {
		if pid != 42 || holderPID != 43 || holderSocket != "/h/r.sock" {
			t.Errorf("ptyReconnect(%q, %q, %d, %d)", id, holderSocket, pid, holderPID)
		}
		f.mu.Lock()
		f.calls++
		f.mu.Unlock()
		f.started <- id
		err := <-f.release
		if err == nil {
			f.mu.Lock()
			f.attached[id] = true
			f.mu.Unlock()
		}
		return err
	}
	m.ptyHasSession = func(id string) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.attached[id]
	}
	return f
}

func (f *fakeHolderReconnect) expectStart() {
	f.t.Helper()
	select {
	case <-f.started:
	case <-time.After(5 * time.Second):
		f.t.Fatal("reconcile did not start a reconnect attempt")
	}
}

func (f *fakeHolderReconnect) expectNoStart() {
	f.t.Helper()
	select {
	case id := <-f.started:
		f.t.Fatalf("unexpected reconnect attempt for %s", id)
	case <-time.After(50 * time.Millisecond):
	}
}

func (f *fakeHolderReconnect) expectCalls(n int) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls != n {
		f.t.Fatalf("reconnect attempts = %d, want %d", f.calls, n)
	}
}

func waitNotInFlight(t *testing.T, m *Manager, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.reconnectMu.Lock()
		busy := m.reconnectInFlight[id]
		m.reconnectMu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("reconnect attempt still in flight")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func expireRetryGap(m *Manager, id string) {
	m.reconnectMu.Lock()
	m.reconnectTried[id] = time.Now().Add(-holderReconnectRetry)
	m.reconnectMu.Unlock()
}

// A restored live session whose holder reconnect failed is retried from
// reconcile in the background (reconcile never waits on a dial), at most once
// per holderReconnectRetry and one attempt at a time, and is attached (not
// held without a PTY or stopped) once a retry succeeds.
func TestReconcile_RetriesHolderReconnect(t *testing.T) {
	m := newTestManager(map[string]bool{}, map[int]bool{42: true})
	f := newFakeHolderReconnect(t, m)
	sess := &Session{
		ID: "sess-retry", Name: "retry", State: StateRunning, AgentPID: 42,
		HolderSocket: "/h/r.sock", HolderPID: 43, CreatedAt: time.Now(),
	}
	m.store.Add(sess)

	m.reconcile(sess) // returns while the attempt is blocked
	f.expectStart()
	if sess.State != StateRunning {
		t.Fatalf("state = %s, want running while the agent is alive", sess.State)
	}
	expireRetryGap(m, sess.ID)
	m.reconcile(sess) // an attempt is in flight: no second one
	f.expectNoStart()
	f.release <- errors.New("holder busy")
	waitNotInFlight(t, m, sess.ID)
	f.expectCalls(1)

	m.reconcile(sess) // within the retry gap: no attempt
	m.reconnectMu.Lock()
	launched := m.reconnectInFlight[sess.ID] // set synchronously by reconcile when it launches one
	m.reconnectMu.Unlock()
	if launched {
		t.Fatal("reconcile launched an attempt within the retry gap")
	}
	f.expectNoStart()

	expireRetryGap(m, sess.ID)
	m.reconcile(sess)
	f.expectStart()
	f.release <- nil
	waitNotInFlight(t, m, sess.ID)
	if !m.ptyHasSession(sess.ID) {
		t.Fatal("session not attached after a successful retry")
	}
	m.reconcile(sess)
	f.expectNoStart()
	if sess.State != StateRunning {
		t.Errorf("state = %s, want running", sess.State)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls != 2 {
		t.Errorf("reconnect attempts = %d, want 2", f.calls)
	}
	m.reconnectMu.Lock()
	defer m.reconnectMu.Unlock()
	if _, ok := m.reconnectTried[sess.ID]; ok {
		t.Error("retry gap not cleared after a successful reconnect")
	}
}

// A background reconnect that succeeds after its session stopped being
// Running must not leave an orphaned PTY handle: it is destroyed.
func TestReconcile_HolderReconnectAfterStopDestroysHandle(t *testing.T) {
	m := newTestManager(map[string]bool{}, map[int]bool{42: true})
	f := newFakeHolderReconnect(t, m)
	destroyed := make(chan string, 1)
	m.ptyDestroy = func(id string) error { destroyed <- id; return nil }
	sess := &Session{
		ID: "sess-race", Name: "race", State: StateRunning, AgentPID: 42,
		HolderSocket: "/h/r.sock", HolderPID: 43, CreatedAt: time.Now(),
	}
	m.store.Add(sess)

	m.reconcile(sess)
	f.expectStart()
	if err := m.store.Transition(sess.ID, StateDestroying); err != nil {
		t.Fatal(err)
	}
	f.release <- nil
	select {
	case id := <-destroyed:
		if id != sess.ID {
			t.Errorf("destroyed %q, want %q", id, sess.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handle attached after the session left Running was not destroyed")
	}
}
