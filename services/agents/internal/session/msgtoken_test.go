package session

import (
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

func TestSessionIDFromToken(t *testing.T) {
	tests := []struct {
		token string
		want  string
	}{
		{"abc.secret", "abc"},
		{"a.b.secret", "a.b"},
		{"", ""},
		{"nodot", ""},
		{".secret", ""},
		{"abc.", ""},
	}
	for _, tt := range tests {
		if got := SessionIDFromToken(tt.token); got != tt.want {
			t.Errorf("SessionIDFromToken(%q) = %q, want %q", tt.token, got, tt.want)
		}
	}
}

func TestNewMessageToken(t *testing.T) {
	tok, hash, err := newMessageToken("sess-1")
	if err != nil {
		t.Fatalf("newMessageToken: %v", err)
	}
	if SessionIDFromToken(tok) != "sess-1" {
		t.Errorf("token %q does not carry the session id", tok)
	}
	if hash == "" || strings.Contains(hash, tok) || hash != hashMessageToken(tok) {
		t.Errorf("hash %q is not the token's SHA-256", hash)
	}
	tok2, _, _ := newMessageToken("sess-1")
	if tok == tok2 {
		t.Error("two tokens for the same session must differ")
	}
}

func TestVerifyMessageToken(t *testing.T) {
	m := newCreateTestManager(nil)
	tokA, hashA, _ := newMessageToken("sess-a")
	tokB, hashB, _ := newMessageToken("sess-b")
	m.store.Add(&Session{ID: "sess-a", Name: "a", State: StateRunning, MessageTokenHash: hashA})
	m.store.Add(&Session{ID: "sess-b", Name: "b", State: StateRunning, MessageTokenHash: hashB})
	m.store.Add(&Session{ID: "legacy", Name: "legacy", State: StateRunning})

	tests := []struct {
		name  string
		id    string
		token string
		want  bool
	}{
		{"valid", "sess-a", tokA, true},
		{"valid other session", "sess-b", tokB, true},
		{"spoof: B's token claiming A", "sess-a", tokB, false},
		{"wrong secret", "sess-a", "sess-a.not-the-secret", false},
		{"missing token", "sess-a", "", false},
		{"unknown session", "nope", "nope.x", false},
		{"legacy session without token", "legacy", "legacy.anything", false},
		{"empty id", "", tokA, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := m.VerifyMessageToken(tt.id, tt.token); got != tt.want {
				t.Errorf("VerifyMessageToken(%q, ...) = %v, want %v", tt.id, got, tt.want)
			}
		})
	}
}

func TestCreate_ReservedSessionTokenEnvRejected(t *testing.T) {
	m := newCreateTestManager(map[string]config.Profile{"default": {Command: "true"}})
	for _, key := range []string{SessionTokenEnv, sessionIDEnv} {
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

// TestCreate_InjectsSessionToken runs a real session and checks that it sees
// its own id and a token that verifies for it, while agentd keeps only the
// token's hash.
func TestCreate_InjectsSessionToken(t *testing.T) {
	dir := t.TempDir()
	tokFile := filepath.Join(dir, "token")
	idFile := filepath.Join(dir, "id")
	ptyMgr := pty.NewPTYManager(pty.PTYConfig{BufferSize: 65536})
	t.Setenv(SessionTokenEnv, "inherited-from-agentd") // must not leak through
	profiles := map[string]config.Profile{
		"sh": {Type: "shell", Command: `printf '%s' "$AGENTD_SESSION_ID" > ` + idFile +
			`; printf '%s' "$AGENTD_SESSION_TOKEN" > ` + tokFile + `.tmp; mv ` + tokFile + `.tmp ` + tokFile +
			`; exec sleep 3600`},
	}
	m := NewManager(NewStore(), ptyMgr, nil, nil, profiles, 0)

	sess, err := m.Create(CreateRequest{AgentProfile: "sh", SessionName: "token-inject"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = ptyMgr.Destroy(sess.ID) })

	var token []byte
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if token, err = os.ReadFile(tokFile); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("session never wrote its token: %v", err)
	}
	id, _ := os.ReadFile(idFile)
	if string(id) != sess.ID {
		t.Errorf("AGENTD_SESSION_ID = %q, want %q", id, sess.ID)
	}
	tok := string(token)
	if tok == "inherited-from-agentd" {
		t.Fatal("session inherited agentd's AGENTD_SESSION_TOKEN instead of its own")
	}
	if SessionIDFromToken(tok) != sess.ID {
		t.Errorf("token %q does not carry session id %q", tok, sess.ID)
	}
	if !m.VerifyMessageToken(sess.ID, tok) {
		t.Error("the injected token does not verify for its session")
	}
	stored, _ := m.store.Get(sess.ID)
	if stored.MessageTokenHash == "" || stored.MessageTokenHash == tok {
		t.Errorf("store must hold the token's hash, got %q", stored.MessageTokenHash)
	}
	b, _ := json.Marshal(sessionToRecord(*stored))
	if strings.Contains(string(b), tok) {
		t.Error("persisted record contains the plaintext token")
	}
}
