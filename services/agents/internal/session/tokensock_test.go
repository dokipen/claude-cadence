package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// tokenClientArg makes the test binary act as a process inside a session
// that asks the token socket for its token (see TestMain).
const tokenClientArg = "__agentd_token_client__"

// tokenClientResult is what tokenClientMain writes for the test to read.
type tokenClientResult struct {
	Status   int    `json:"status"`
	Body     string `json:"body"`
	EnvToken string `json:"env_token"` // AGENTD_SESSION_TOKEN as the session saw it
}

// fetchSessionToken asks the token socket at path for the caller's token.
func fetchSessionToken(path string) (status int, body string, err error) {
	c := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}},
	}
	resp, err := c.Get("http://agentd" + TokenSocketPath)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

func tokenClientMain(out string) int {
	var res tokenClientResult
	status, body, err := fetchSessionToken(os.Getenv(TokenSocketEnv))
	if err != nil {
		body = "error: " + err.Error()
	}
	res.Status, res.Body, res.EnvToken = status, body, os.Getenv(SessionTokenEnv)
	b, _ := json.Marshal(res)
	if err := os.WriteFile(out+".tmp", b, 0o600); err != nil {
		return 1
	}
	if err := os.Rename(out+".tmp", out); err != nil {
		return 1
	}
	return 0
}

// shortTempDir returns a temp dir short enough for a unix socket path
// (t.TempDir can exceed sun_path on macOS).
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "tk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// fakeProcs is a process table for sessionForPID unit tests.
type fakeProcs struct {
	parent map[int]int
	start  map[int]string
	// reuse and reparent, when set for a pid, replace its start token or
	// parent from the second procParent read on: the process exited (its
	// pid reused) or its parent exited (it was reparented) mid-walk.
	reuse    map[int]string
	reparent map[int]int
	reads    map[int]int
}

func newFakeProcs(parent map[int]int, start map[int]string) *fakeProcs {
	return &fakeProcs{parent: parent, start: start, reuse: map[int]string{}, reparent: map[int]int{}, reads: map[int]int{}}
}

// identity backs agentIdentityConfirmed (the session's agent process).
func (f *fakeProcs) identity(pid int) (ProcIdentity, error) {
	tok, ok := f.start[pid]
	if !ok {
		return ProcIdentity{}, errors.New("no such process")
	}
	return ProcIdentity{StartToken: tok}, nil
}

func (f *fakeProcs) procParent(pid int) (int, ProcIdentity, error) {
	p, ok := f.parent[pid]
	if !ok {
		return 0, ProcIdentity{}, errors.New("no such process")
	}
	f.reads[pid]++
	tok := f.start[pid]
	if f.reads[pid] > 1 {
		if r, ok := f.reuse[pid]; ok {
			tok = r
		}
		if r, ok := f.reparent[pid]; ok {
			p = r
		}
	}
	return p, ProcIdentity{StartToken: tok}, nil
}

func TestSessionForPID(t *testing.T) {
	// 1 init
	// ├─ 100 holder A ─ 101 agent A ─ 102 claude ─ 103 mcp
	// ├─ 200 holder B ─ 201 agent B ─ 202 claude
	// ├─ 300 unrelated
	// ├─ 400 agent of a session whose pid was reused (start token differs)
	// └─ 500 agent pid claimed by two sessions ─ 501
	newProcs := func() *fakeProcs {
		return newFakeProcs(
			map[int]int{100: 1, 101: 100, 102: 101, 103: 102, 200: 1, 201: 200, 202: 201, 300: 1, 400: 1, 401: 400, 500: 1, 501: 500, 600: 600},
			map[int]string{1: "1", 100: "10", 101: "11", 102: "12", 103: "13", 200: "20", 201: "21", 202: "22", 300: "30", 400: "40", 401: "41", 500: "50", 501: "51", 600: "60"},
		)
	}
	setup := func(f *fakeProcs) *Manager {
		m := newCreateTestManager(nil)
		m.processAlive = func(int) bool { return true }
		m.procIdentity = f.identity
		m.procParent = f.procParent
		add := func(id string, pid int, tok string, st SessionState) {
			m.store.Add(&Session{ID: id, Name: id, State: st, AgentPID: pid, AgentStartToken: tok})
		}
		add("A", 101, "11", StateRunning)
		add("B", 201, "21", StateRunning)
		add("reused", 400, "39", StateRunning)
		add("dup1", 500, "50", StateRunning)
		add("dup2", 500, "50", StateRunning)
		add("stopped", 300, "30", StateStopped)
		return m
	}

	tests := []struct {
		name     string
		pid      int
		pinned   string // caller start token at accept; "" = as now
		reuse    map[int]string
		reparent map[int]int
		parent   map[int]int    // overrides of the process table
		start    map[int]string // overrides of the process table
		wantID   string         // "" = refused
	}{
		{name: "agent itself", pid: 101, wantID: "A"},
		{name: "child", pid: 102, wantID: "A"},
		{name: "grandchild (MCP server)", pid: 103, wantID: "A"},
		{name: "other session", pid: 202, wantID: "B"},
		{name: "holder is outside the session", pid: 100},
		{name: "unrelated process", pid: 300},
		{name: "stopped session's pid is not a leader", pid: 300},
		{name: "reused agent pid", pid: 401},
		{name: "duplicate agent pid", pid: 501},
		{name: "init", pid: 1},
		{name: "self-parented process", pid: 600},
		{name: "unknown pid", pid: 999},
		{name: "caller exited and pid reused before the request", pid: 103, pinned: "7"},
		{name: "agent caller exited and pid reused before the request", pid: 101, pinned: "7"},
		{name: "caller exited and pid reused during walk", pid: 103, reuse: map[int]string{103: "99"}},
		{
			// 103's parent 102 exited and its pid now names a process under
			// B's agent: the walk reaches B, but 103 was reparented to init.
			name:     "ancestor pid reused into another session during walk",
			pid:      103,
			parent:   map[int]int{102: 201},
			start:    map[int]string{102: "77"},
			reparent: map[int]int{103: 1},
		},
		{name: "ancestor reused during walk", pid: 103, reuse: map[int]string{102: "88"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newProcs()
			for k, v := range tt.parent {
				f.parent[k] = v
			}
			for k, v := range tt.start {
				f.start[k] = v
			}
			for k, v := range tt.reuse {
				f.reuse[k] = v
			}
			for k, v := range tt.reparent {
				f.reparent[k] = v
			}
			pinned := &ProcIdentity{StartToken: f.start[tt.pid]}
			if tt.pinned != "" {
				pinned.StartToken = tt.pinned
			}
			m := setup(f)
			sess, err := m.sessionForPID(tt.pid, pinned)
			switch {
			case tt.wantID == "" && err == nil:
				t.Fatalf("sessionForPID(%d) = %s, want refusal", tt.pid, sess.ID)
			case tt.wantID != "" && err != nil:
				t.Fatalf("sessionForPID(%d) refused: %v", tt.pid, err)
			case tt.wantID != "" && sess.ID != tt.wantID:
				t.Fatalf("sessionForPID(%d) = %s, want %s", tt.pid, sess.ID, tt.wantID)
			}
		})
	}

	t.Run("no parent reader refuses", func(t *testing.T) {
		m := setup(newProcs())
		m.procParent = nil
		if _, err := m.sessionForPID(103, nil); err == nil {
			t.Fatal("want refusal without a parent-pid reader")
		}
	})
}

// SessionToken mints once and then returns the same token; a manager that
// lost its memory (an agentd restart) mints a new one, and only the new one
// verifies.
func TestSessionToken_StableThenRemintedAfterRestart(t *testing.T) {
	dir := t.TempDir()
	p, err := NewPersister(dir)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStoreWithPersister(p)
	m := newManagerWithStore(store, map[string]bool{}, map[int]bool{})
	m.SetHubAgentName("agent-1")
	sess := makeSession(StateRunning)
	store.Add(sess)

	tok1, err := m.SessionToken(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := m.SessionToken(sess.ID); again != tok1 {
		t.Fatal("second call minted a new token")
	}
	if id, agent, _ := splitToken(tok1); id != sess.ID || agent != "agent-1" {
		t.Fatalf("token %q carries session %q agent %q", tok1, id, agent)
	}
	if !m.VerifyMessageTokenHash(sess.ID, hashMessageToken(tok1)) {
		t.Fatal("minted token does not verify")
	}
	p.Stop() // flush

	p2, err := NewPersister(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Stop()
	m2 := newManagerWithStore(NewStoreWithPersister(p2), map[string]bool{}, map[int]bool{})
	m2.SetHubAgentName("agent-1")
	if err := m2.RestoreFromPersister(p2); err != nil {
		t.Fatal(err)
	}
	if m2.VerifyMessageTokenHash(sess.ID, hashMessageToken(tok1)) {
		t.Fatal("a token from before the restart still verifies")
	}
	tok2, err := m2.SessionToken(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tok2 == tok1 {
		t.Fatal("restarted manager returned the old token; it does not keep plaintext")
	}
	if !m2.VerifyMessageTokenHash(sess.ID, hashMessageToken(tok2)) {
		t.Error("re-minted token does not verify")
	}
	if m2.VerifyMessageTokenHash(sess.ID, hashMessageToken(tok1)) {
		t.Error("old token still verifies after re-mint")
	}

	if _, err := m2.SessionToken("missing"); err == nil {
		t.Error("SessionToken for an unknown session must fail")
	}
}

func TestServeTokenSocket_PathChecks(t *testing.T) {
	m := newCreateTestManager(nil)
	if _, err := m.ServeTokenSocket("relative/token.sock"); err == nil {
		t.Error("relative path accepted")
	}
	long := "/" + string(make([]byte, MaxTokenSocketPath))
	if _, err := m.ServeTokenSocket(long); err == nil {
		t.Error("over-long path accepted")
	}
	dir := shortTempDir(t)
	file := filepath.Join(dir, "token.sock")
	if err := os.WriteFile(file, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ServeTokenSocket(file); err == nil {
		t.Error("regular file at the socket path was replaced")
	}
	if b, _ := os.ReadFile(file); string(b) != "keep me" {
		t.Error("regular file at the socket path was modified")
	}
}

func TestServeTokenSocket_ReplacesStaleSocketAndIsOwnerOnly(t *testing.T) {
	dir := shortTempDir(t)
	path := filepath.Join(dir, "token.sock")
	stale, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	// Leave the socket file behind, as a killed agentd would.
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = stale.Close()

	m := newCreateTestManager(nil)
	stop, err := m.ServeTokenSocket(path)
	if err != nil {
		t.Fatalf("ServeTokenSocket over a stale socket: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("socket mode = %o, want 600", perm)
	}
	// The test process is in no session: refused.
	status, body, err := fetchSessionToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusForbidden {
		t.Errorf("caller outside any session got %d %q, want 403", status, body)
	}
	stop()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("socket not removed on stop: %v", err)
	}
}

func TestServeTokenSocket_RefusesLiveSocketAndBusy(t *testing.T) {
	dir := shortTempDir(t)
	path := filepath.Join(dir, "token.sock")
	m1 := newCreateTestManager(nil)
	stop, err := m1.ServeTokenSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	// A second agentd on the same path must not steal the live socket.
	if _, err := newCreateTestManager(nil).ServeTokenSocket(path); err == nil {
		t.Fatal("second ServeTokenSocket replaced a live socket")
	}
	if status, _, err := fetchSessionToken(path); err != nil || status != http.StatusForbidden {
		t.Fatalf("first server no longer answers: %d %v", status, err)
	}

	// With every lookup slot taken, callers get 503 instead of queueing.
	for i := 0; i < cap(m1.tokenSem); i++ {
		m1.tokenSem <- struct{}{}
	}
	if status, _, err := fetchSessionToken(path); err != nil || status != http.StatusServiceUnavailable {
		t.Errorf("busy server answered %d %v, want 503", status, err)
	}
	for i := 0; i < cap(m1.tokenSem); i++ {
		<-m1.tokenSem
	}
}

func TestDropEnvKeys(t *testing.T) {
	in := []string{"A=1", SessionTokenEnv + "=x", "B=2", TokenSocketEnv + "=/y", SessionTokenEnv + "=z", "AGENTD_SESSION_TOKENX=keep"}
	got := dropEnvKeys(in, SessionTokenEnv, TokenSocketEnv)
	want := []string{"A=1", "B=2", "AGENTD_SESSION_TOKENX=keep"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("dropEnvKeys = %v, want %v", got, want)
	}
	if in[1] != SessionTokenEnv+"=x" {
		t.Error("dropEnvKeys modified its input")
	}
}
