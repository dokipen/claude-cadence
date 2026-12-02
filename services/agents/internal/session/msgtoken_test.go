package session

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

// splitToken parses a token from the right, the way agent-hub and
// agent-hub-mcp do: "<session-id>.<b64url(agent)>.<secret>".
func splitToken(tok string) (sessionID, agent, secret string) {
	j := strings.LastIndexByte(tok, '.')
	if j <= 0 {
		return "", "", ""
	}
	i := strings.LastIndexByte(tok[:j], '.')
	if i <= 0 {
		return "", "", ""
	}
	name, err := base64.RawURLEncoding.DecodeString(tok[i+1 : j])
	if err != nil {
		return "", "", ""
	}
	return tok[:i], string(name), tok[j+1:]
}

func TestNewMessageToken(t *testing.T) {
	tok, hash, err := newMessageToken("sess-1", "host.lan-1")
	if err != nil {
		t.Fatalf("newMessageToken: %v", err)
	}
	id, agent, secret := splitToken(tok)
	if id != "sess-1" || agent != "host.lan-1" {
		t.Errorf("token %q parses to session %q agent %q", tok, id, agent)
	}
	if len(secret) != 43 || strings.ContainsAny(secret, ".+/=") {
		t.Errorf("secret %q is not 32 bytes of unpadded base64url", secret)
	}
	if strings.Count(tok, ".") != 2 {
		t.Errorf("token %q must have exactly two dots (agent name is encoded)", tok)
	}
	if hash == "" || strings.Contains(hash, tok) || hash != hashMessageToken(tok) {
		t.Errorf("hash %q is not the token's SHA-256", hash)
	}
	tok2, _, _ := newMessageToken("sess-1", "host.lan-1")
	if tok == tok2 {
		t.Error("two tokens for the same session must differ")
	}
}

func TestVerifyMessageTokenHash(t *testing.T) {
	m := newCreateTestManager(nil)
	tokA, hashA, _ := newMessageToken("sess-a", "agent-1")
	tokB, hashB, _ := newMessageToken("sess-b", "agent-1")
	m.store.Add(&Session{ID: "sess-a", Name: "a", State: StateRunning, MessageTokenHash: hashA})
	m.store.Add(&Session{ID: "sess-b", Name: "b", State: StateRunning, MessageTokenHash: hashB})
	m.store.Add(&Session{ID: "legacy", Name: "legacy", State: StateRunning})

	tests := []struct {
		name string
		id   string
		hash string
		want bool
	}{
		{"valid", "sess-a", hashMessageToken(tokA), true},
		{"valid other session", "sess-b", hashMessageToken(tokB), true},
		{"spoof: B's token claiming A", "sess-a", hashMessageToken(tokB), false},
		{"wrong secret", "sess-a", hashMessageToken("sess-a.not-the-secret"), false},
		{"plaintext token instead of hash", "sess-a", tokA, false},
		{"missing hash", "sess-a", "", false},
		{"truncated hash", "sess-a", hashMessageToken(tokA)[:63], false},
		{"unknown session", "nope", hashMessageToken("nope.x"), false},
		{"legacy session without token", "legacy", hashMessageToken("legacy.anything"), false},
		{"empty id", "", hashMessageToken(tokA), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := m.VerifyMessageTokenHash(tt.id, tt.hash); got != tt.want {
				t.Errorf("VerifyMessageTokenHash(%q, ...) = %v, want %v", tt.id, got, tt.want)
			}
		})
	}
}

// A session restored from disk after an agentd restart loses its old token:
// agentd keeps tokens in memory only, and a pre-#788 session's token may sit
// in its environment where other sessions can read it (#788). The session's
// next token request mints a new one.
func TestRestore_DropsMessageTokenHash(t *testing.T) {
	dir := t.TempDir()

	sess := makeSession(StateStopped)
	tok, hash, _ := newMessageToken(sess.ID, "agent-1")
	sess.MessageTokenHash = hash
	writeSessionFile(t, dir, sess)
	legacy := makeSession(StateStopped) // created before tokens existed
	writeSessionFile(t, dir, legacy)

	p, err := NewPersister(dir)
	if err != nil {
		t.Fatalf("NewPersister: %v", err)
	}
	defer p.Stop()

	m := newManagerWithStore(NewStore(), map[string]bool{}, map[int]bool{})
	if err := m.RestoreFromPersister(p); err != nil {
		t.Fatalf("RestoreFromPersister: %v", err)
	}

	if m.VerifyMessageTokenHash(sess.ID, hashMessageToken(tok)) {
		t.Error("token issued before the restart still verifies")
	}
	if got, _ := m.store.MessageTokenHash(sess.ID); got != "" {
		t.Errorf("restored hash = %q, want cleared", got)
	}
	if m.VerifyMessageTokenHash(legacy.ID, hashMessageToken(legacy.ID+".any")) {
		t.Error("legacy record without a hash must not verify")
	}
}

func TestCreate_ReservedSessionTokenEnvRejected(t *testing.T) {
	m := newCreateTestManager(map[string]config.Profile{"default": {Command: "true"}})
	for _, key := range []string{SessionTokenEnv, TokenSocketEnv, sessionIDEnv} {
		_, err := m.Create(CreateRequest{
			AgentProfile: "default",
			SessionName:  "reserved-" + strings.ToLower(key),
			Env:          map[string]string{key: "forged"},
		})
		var se *Error
		if !errors.As(err, &se) || se.Code != ErrInvalidArgument || !strings.Contains(se.Message, key) {
			t.Errorf("Create with env %s = %v, want ErrInvalidArgument naming the key", key, err)
		}
	}
}

func TestPersist_MessageTokenHashRoundTrip(t *testing.T) {
	s := Session{ID: "x", Name: "x", State: StateRunning, MessageTokenHash: "abc123"}
	rec := sessionToRecord(s)
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"message_token_hash":"abc123"`) {
		t.Errorf("record JSON %s missing message_token_hash", b)
	}
	var back sessionRecord
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if got := recordToSession(back).MessageTokenHash; got != "abc123" {
		t.Errorf("round-tripped hash = %q, want abc123", got)
	}
}

// TestCreate_TokenNotInEnv runs a real session and checks that its
// environment carries its id and the token socket path but no messaging
// token, not even one inherited from agentd or set by a vault-like source
// (#788). No token is minted until a process asks the socket.
func TestCreate_TokenNotInEnv(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "env")
	ptyMgr := pty.NewPTYManager(pty.PTYConfig{BufferSize: 65536})
	t.Setenv(SessionTokenEnv, "inherited-from-agentd") // must not leak through
	t.Setenv(TokenSocketEnv, "/inherited/token.sock")  // must be replaced
	profiles := map[string]config.Profile{
		"sh": {Type: "shell", Command: `printf '%s\n%s\n%s' "$AGENTD_SESSION_ID" "$AGENTD_SESSION_TOKEN" "$AGENTD_TOKEN_SOCKET" > ` +
			envFile + `.tmp; mv ` + envFile + `.tmp ` + envFile + `; exec sleep 3600`},
	}
	m := NewManager(NewStore(), ptyMgr, nil, nil, profiles, 0)
	m.SetHubAgentName("agent-7.lan")
	m.tokenSocket = "/run/agentd/token.sock" // as ServeTokenSocket sets it

	sess, err := m.Create(CreateRequest{AgentProfile: "sh", SessionName: "token-env"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = ptyMgr.Destroy(sess.ID) })

	var data []byte
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err = os.ReadFile(envFile); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("session never wrote its env: %v", err)
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) != 3 {
		t.Fatalf("env file %q: want 3 lines", data)
	}
	if lines[0] != sess.ID {
		t.Errorf("AGENTD_SESSION_ID = %q, want %q", lines[0], sess.ID)
	}
	if lines[1] != "" {
		t.Errorf("session env has AGENTD_SESSION_TOKEN=%q, want none", lines[1])
	}
	if lines[2] != "/run/agentd/token.sock" {
		t.Errorf("AGENTD_TOKEN_SOCKET = %q, want agentd's socket", lines[2])
	}
	stored, _ := m.store.Get(sess.ID)
	if stored.MessageTokenHash != "" {
		t.Errorf("token minted at Create (hash %q); want it minted on first socket request", stored.MessageTokenHash)
	}
	b, _ := json.Marshal(sessionToRecord(*stored))
	if strings.Contains(string(b), "inherited-from-agentd") {
		t.Error("persisted record contains the inherited token")
	}
}
