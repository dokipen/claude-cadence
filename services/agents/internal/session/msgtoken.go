package session

// Per-session messaging tokens (issue #739).
//
// Each session gets a secret token the first time a process inside it asks
// agentd's token socket for one (see tokensock.go, #788). The token is never
// put in the session's environment: every session runs as the same uid, so
// one session could read another's environment. agentd keeps the token in
// memory and persists only its SHA-256 hash; after an agentd restart the
// next request mints a new token and replaces the hash. Before delivering an
// agent-to-agent message, agent-hub hashes the
// token the caller presented and asks agentd whether it matches
// (verifySessionToken RPC), so a caller cannot claim to be a session whose
// token it does not hold. Only the hash crosses the hub connection, so an
// agent answering the RPC never learns a token it could replay.
//
// Token format: "<session-id>.<base64url(agent-name)>.<base64url(32 random
// bytes)>". The hub derives the sender's session id and its issuing agent
// from the token alone, and asks that agent by name to verify it. An agent
// that merely claims to host the session (a duplicate) is never asked. The
// hub agent token remains the trust root: an agent holding it that names
// itself in a forged token, or registers under the owner's name, can still
// vouch falsely (see the agent-service skill).

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
)

const (
	// SessionTokenEnv is the env var that held the session's messaging token
	// before #788. agentd no longer sets it and strips any inherited value,
	// so a stale token never reaches a session.
	SessionTokenEnv = "AGENTD_SESSION_TOKEN"

	// sessionIDEnv is the env var holding the session's id.
	sessionIDEnv = "AGENTD_SESSION_ID"

	messageTokenSecretBytes = 32
)

// newMessageToken returns a fresh token for sessionID, issued by the agent
// registered with the hub as agentName, and the hex SHA-256 hash of it to
// store. Format: "<session-id>.<base64url(agent-name)>.<base64url(secret)>",
// both unpadded, so neither encoded part contains ".". The hub asks the
// agent named in the token, and only that agent, to verify it; no other
// agent can vouch for the session. parseSessionToken (agent-hub) and
// sessionIdFromToken (agent-hub-mcp) parse the same format from the right.
func newMessageToken(sessionID, agentName string) (token, hash string, err error) {
	b := make([]byte, messageTokenSecretBytes)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	token = sessionID + "." + base64.RawURLEncoding.EncodeToString([]byte(agentName)) + "." + base64.RawURLEncoding.EncodeToString(b)
	return token, hashMessageToken(token), nil
}

func hashMessageToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// SessionToken returns session id's messaging token. A session has no token
// until the first call, which mints one and persists its hash. The token is
// kept in memory only, so after an agentd restart the first call mints a new
// one; its hash replaces the old one, which then no longer verifies.
func (m *Manager) SessionToken(id string) (string, error) {
	m.tokenMu.Lock()
	defer m.tokenMu.Unlock()
	if tok, ok := m.msgTokens[id]; ok {
		return tok, nil
	}
	tok, hash, err := newMessageToken(id, m.hubAgentName)
	if err != nil {
		return "", err
	}
	found, err := m.store.Update(id, func(s *Session) { s.MessageTokenHash = hash })
	if err != nil {
		return "", err
	}
	if !found {
		return "", &Error{Code: ErrNotFound, Message: "session not found"}
	}
	if m.msgTokens == nil {
		m.msgTokens = make(map[string]string)
	}
	m.msgTokens[id] = tok
	return tok, nil
}

// forgetSessionToken drops the in-memory token of a removed session.
func (m *Manager) forgetSessionToken(id string) {
	m.tokenMu.Lock()
	delete(m.msgTokens, id)
	m.tokenMu.Unlock()
}

// VerifyMessageTokenHash reports whether tokenHash (hex SHA-256, as sent by
// agent-hub) is the hash of session id's messaging token. It is false for
// unknown sessions, sessions without a token (created before tokens existed)
// and malformed hashes. A token minted for another session hashes
// differently, so it never matches.
func (m *Manager) VerifyMessageTokenHash(id, tokenHash string) bool {
	if id == "" || len(tokenHash) != sha256.Size*2 {
		return false
	}
	stored, ok := m.store.MessageTokenHash(id)
	if !ok || stored == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(tokenHash), []byte(stored)) == 1
}
