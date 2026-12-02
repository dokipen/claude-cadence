//go:build linux || darwin

package session

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

// TestTokenSocket_RealSessions runs two real sessions against a real token
// socket. A process in each session (a child in one, a grandchild in the
// other, like an MCP server under claude) gets its own session's token and
// no other, neither session sees a token in its environment, and a process
// outside every session is refused.
func TestTokenSocket_RealSessions(t *testing.T) {
	testTokenSocketRealSessions(t, func(*testing.T) *pty.PTYManager {
		return pty.NewPTYManager(pty.PTYConfig{BufferSize: 65536})
	})
}

// The same with PTY holders (persistent agentd): the agent's parent is a
// holder process outside the session, as in production.
func TestTokenSocket_RealHolderSessions(t *testing.T) {
	testTokenSocketRealSessions(t, func(t *testing.T) *pty.PTYManager {
		return newHolderPTY(t, shortTempDir(t))
	})
}

func testTokenSocketRealSessions(t *testing.T, newPTY func(*testing.T) *pty.PTYManager) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "token.sock")
	outA := filepath.Join(dir, "a.json")
	outB := filepath.Join(dir, "b.json")

	t.Setenv(SessionTokenEnv, "inherited-from-agentd") // must not leak through
	profiles := map[string]config.Profile{
		"child": {Type: "shell", Command: `"` + exe + `" ` + tokenClientArg + ` ` + outA + `; exec sleep 3600`},
		"grandchild": {Type: "shell", Command: `sh -c '"` + exe + `" ` + tokenClientArg + ` ` + outB +
			`; true'; exec sleep 3600`},
	}
	ptyMgr := newPTY(t)
	m := NewManager(NewStore(), ptyMgr, nil, nil, profiles, 0)
	m.SetHubAgentName("agent-7.lan")
	stop, err := m.ServeTokenSocket(sock)
	if err != nil {
		t.Fatalf("ServeTokenSocket: %v", err)
	}
	t.Cleanup(stop)

	a, err := m.Create(CreateRequest{AgentProfile: "child", SessionName: "tok-a"})
	if err != nil {
		t.Fatalf("Create A: %v", err)
	}
	t.Cleanup(func() { _ = ptyMgr.Destroy(a.ID) })
	b, err := m.Create(CreateRequest{AgentProfile: "grandchild", SessionName: "tok-b"})
	if err != nil {
		t.Fatalf("Create B: %v", err)
	}
	t.Cleanup(func() { _ = ptyMgr.Destroy(b.ID) })

	read := func(path string) tokenClientResult {
		t.Helper()
		var data []byte
		deadline := time.Now().Add(15 * time.Second)
		for {
			if data, err = os.ReadFile(path); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("session never wrote %s: %v", path, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		var res tokenClientResult
		if err := json.Unmarshal(data, &res); err != nil {
			t.Fatalf("parse %s: %v", data, err)
		}
		return res
	}

	tokens := map[string]string{}
	for _, c := range []struct {
		sess *Session
		out  string
	}{{a, outA}, {b, outB}} {
		res := read(c.out)
		if res.EnvToken != "" {
			t.Errorf("session %s saw %s=%q in its environment", c.sess.Name, SessionTokenEnv, res.EnvToken)
		}
		if res.Status != http.StatusOK {
			t.Fatalf("session %s: token socket answered %d %q", c.sess.Name, res.Status, res.Body)
		}
		var body tokenResponse
		if err := json.Unmarshal([]byte(res.Body), &body); err != nil {
			t.Fatalf("session %s: body %q: %v", c.sess.Name, res.Body, err)
		}
		if body.SessionID != c.sess.ID {
			t.Errorf("session %s got session_id %q, want %q", c.sess.Name, body.SessionID, c.sess.ID)
		}
		if id, agent, _ := splitToken(body.Token); id != c.sess.ID || agent != "agent-7.lan" {
			t.Errorf("session %s got token for session %q agent %q", c.sess.Name, id, agent)
		}
		if !m.VerifyMessageTokenHash(c.sess.ID, hashMessageToken(body.Token)) {
			t.Errorf("session %s: served token does not verify", c.sess.Name)
		}
		stored, _ := m.store.Get(c.sess.ID)
		rec, _ := json.Marshal(sessionToRecord(*stored))
		if strings.Contains(string(rec), body.Token) {
			t.Errorf("session %s: persisted record contains the plaintext token", c.sess.Name)
		}
		tokens[c.sess.ID] = body.Token
	}
	if tokens[a.ID] == tokens[b.ID] {
		t.Error("two sessions got the same token")
	}
	if m.VerifyMessageTokenHash(a.ID, hashMessageToken(tokens[b.ID])) {
		t.Error("B's token verifies as A")
	}

	// This test process is outside every session.
	status, body, err := fetchSessionToken(sock)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusForbidden || strings.Contains(body, tokens[a.ID]) || strings.Contains(body, tokens[b.ID]) {
		t.Errorf("caller outside any session got %d %q, want 403 without a token", status, body)
	}

	// Destroying a session drops its in-memory token.
	if err := m.Destroy(a.ID, true); err != nil {
		t.Fatalf("Destroy A: %v", err)
	}
	m.tokenMu.Lock()
	_, kept := m.msgTokens[a.ID]
	m.tokenMu.Unlock()
	if kept {
		t.Error("destroyed session's token is still held in memory")
	}
	if m.VerifyMessageTokenHash(a.ID, hashMessageToken(tokens[a.ID])) {
		t.Error("destroyed session's token still verifies")
	}
	if !m.VerifyMessageTokenHash(b.ID, hashMessageToken(tokens[b.ID])) {
		t.Error("destroying A broke B's token")
	}
}
