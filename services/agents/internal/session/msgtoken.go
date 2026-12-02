package session

// Per-session messaging tokens (issue #739).
//
// Each session gets a secret token when it is created. agentd injects it into
// the session's environment as AGENTD_SESSION_TOKEN and keeps only its SHA-256
// hash. agent-hub asks agentd to verify a token (verifySessionToken RPC)
// before delivering an agent-to-agent message, so a caller cannot claim to be
// a session whose token it does not hold.
//
// Token format: "<session-id>.<base64url(32 random bytes)>". The session id
// prefix lets the hub derive the sender from the token alone.

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"strings"
)

const (
	// SessionTokenEnv is the env var holding the session's messaging token.
	SessionTokenEnv = "AGENTD_SESSION_TOKEN"

	// sessionIDEnv is the env var holding the session's id.
	sessionIDEnv = "AGENTD_SESSION_ID"

	messageTokenSecretBytes = 32
)

// newMessageToken returns a fresh token for sessionID and the hex SHA-256
// hash of it to store.
func newMessageToken(sessionID string) (token, hash string, err error) {
	b := make([]byte, messageTokenSecretBytes)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	token = sessionID + "." + base64.RawURLEncoding.EncodeToString(b)
	return token, hashMessageToken(token), nil
}

func hashMessageToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// SessionIDFromToken returns the session id a token claims, or "" when the
// token is not of the form "<id>.<secret>".
func SessionIDFromToken(token string) string {
	i := strings.LastIndexByte(token, '.')
	if i <= 0 || i == len(token)-1 {
		return ""
	}
	return token[:i]
}

// VerifyMessageToken reports whether token is the messaging token of session
// id. It is false for unknown sessions, sessions without a token (created
// before tokens existed) and tokens that claim a different session.
func (m *Manager) VerifyMessageToken(id, token string) bool {
	if id == "" || token == "" || SessionIDFromToken(token) != id {
		return false
	}
	sess, ok := m.store.Get(id)
	if !ok || sess.MessageTokenHash == "" {
		return false
	}
	got := hashMessageToken(token)
	return subtle.ConstantTimeCompare([]byte(got), []byte(sess.MessageTokenHash)) == 1
}
