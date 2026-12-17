package hub

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/coder/websocket"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/identity"
)

// IdentityMode controls whether agents must present an identity at register.
type IdentityMode string

const (
	// IdentityModeTransitional accepts agents without an identity unless
	// their name is pinned. Identity-bearing agents are verified and pinned.
	IdentityModeTransitional IdentityMode = "transitional"
	// IdentityModeRequired refuses every registration without an identity.
	IdentityModeRequired IdentityMode = "required"
)

// Register handshake protocol constants (issue #798). agentd builds the same
// bytes; keep the two sides in lockstep.
const (
	// RegisterMethod is the method of the first frame on an agent connection.
	RegisterMethod = "register"
	// RegisterProofMethod is the method of the identity proof frame.
	RegisterProofMethod = "register_proof"
	// IdentityProofDomain prefixes every signed proof message.
	IdentityProofDomain = "agent-hub-register-v1"
	// IdentityChallengeSize is the number of random challenge bytes.
	IdentityChallengeSize = 32
	// RegisterHandshakeTimeout bounds each read (the register request, the
	// register_proof) and each write (challenge, rejection, acknowledgment)
	// of the register handshake, so a stalled or silent client cannot hold
	// the connection.
	RegisterHandshakeTimeout = 10 * time.Second
	// RegisterProofTimeout bounds how long the hub waits for register_proof
	// after sending a challenge. It equals RegisterHandshakeTimeout.
	RegisterProofTimeout = RegisterHandshakeTimeout
)

// Registration rejection reasons. AcceptRegistration's error wraps one of
// these (or a Register error such as ErrMaxAgentConnections).
var (
	ErrAgentNameRequired     = errors.New("agent name is required")
	ErrInvalidIdentityKey    = errors.New("invalid identity public key")
	ErrIdentityProofInvalid  = errors.New("identity proof verification failed")
	ErrIdentityRequired      = errors.New("hub requires agent identity")
	ErrIdentityPinned        = errors.New("agent name is pinned but no identity was presented")
	ErrIdentityStore         = errors.New("identity pin store unavailable")
	ErrRegistrationProtocol  = errors.New("register protocol error")
	ErrInvalidRegisterParams = errors.New("invalid register params")
	// ErrInvalidAgentName matches identity.ErrInvalidAgentName.
	ErrInvalidAgentName = identity.ErrInvalidAgentName
	// ErrIdentityMismatch matches identity.ErrIdentityMismatch.
	ErrIdentityMismatch = identity.ErrIdentityMismatch
)

// IdentityProofMessage returns the exact bytes an agent signs to prove
// possession of its identity key: the domain, name, base64 public key and
// base64 challenge (all exactly as sent on the wire), newline separated.
func IdentityProofMessage(name, pubB64, challengeB64 string) []byte {
	return []byte(IdentityProofDomain + "\n" + name + "\n" + pubB64 + "\n" + challengeB64)
}

// SetIdentityPolicy sets the identity mode and pin store used by
// AcceptRegistration. A nil store keeps the current one. Call before the hub
// accepts connections. New defaults to transitional mode with an in-memory
// store.
func (h *Hub) SetIdentityPolicy(mode IdentityMode, pins *identity.Store) {
	h.regMu.Lock()
	defer h.regMu.Unlock()
	h.identityMode = mode
	if pins != nil {
		h.pins = pins
	}
}

// AcceptRegistration runs the agent register handshake on a freshly accepted
// WebSocket connection: it reads the register request, validates it, runs the
// identity challenge/proof when the agent presents an identity, applies the
// identity policy, registers the agent, and sends the acknowledgment. Every
// handshake read and write is bounded by RegisterHandshakeTimeout.
//
// On success the caller should hand the agent to HandleAgentConnection. On
// failure the connection has already been answered (where the protocol
// allows) and closed; the returned error describes why.
//
// A refused registration never replaces or closes a live connection and
// never changes a pin.
func (h *Hub) AcceptRegistration(ctx context.Context, conn *websocket.Conn) (*ConnectedAgent, error) {
	// Apply the agent-link read backstop before the first read. This is the
	// same limit HandleAgentConnection uses for the connection's lifetime.
	conn.SetReadLimit(AgentMaxMessageSize)

	readCtx, cancel := context.WithTimeout(ctx, h.handshakeTimeout)
	_, data, err := conn.Read(readCtx)
	cancel()
	if err != nil {
		slog.Error("failed to read register message", "error", err)
		conn.Close(websocket.StatusProtocolError, "expected register message")
		return nil, fmt.Errorf("%w: read register: %v", ErrRegistrationProtocol, err)
	}

	var req Request
	if err := json.Unmarshal(data, &req); err != nil || req.Method != RegisterMethod {
		slog.Error("invalid register message", "error", err)
		conn.Close(websocket.StatusProtocolError, "expected register message")
		return nil, fmt.Errorf("%w: expected register message", ErrRegistrationProtocol)
	}

	var params RegisterParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		slog.Error("invalid register params", "error", err)
		conn.Close(websocket.StatusProtocolError, "invalid register params")
		return nil, fmt.Errorf("%w: %v", ErrInvalidRegisterParams, err)
	}

	if params.Name == "" {
		slog.Warn("rejecting agent registration: empty agent name")
		return nil, h.rejectRegistration(ctx, conn, req.ID, "registration rejected: agent name is required", ErrAgentNameRequired)
	}
	if err := identity.ValidateAgentName(params.Name); err != nil {
		slog.Warn("rejecting agent registration: invalid agent name", "agent_quoted", fmt.Sprintf("%.200q", params.Name), "error", err)
		return nil, h.rejectRegistration(ctx, conn, req.ID, "registration rejected: "+err.Error(), err)
	}

	if err := ValidateAdvertiseAddress(params.Ttyd.AdvertiseAddress); err != nil {
		slog.Warn("rejecting agent registration: invalid advertise address",
			"agent", params.Name, "address", params.Ttyd.AdvertiseAddress, "error", err)
		conn.Close(websocket.StatusPolicyViolation, err.Error())
		return nil, fmt.Errorf("%w: %v", ErrInvalidRegisterParams, err)
	}

	for name, profile := range params.Profiles {
		if err := ValidateProfileRepo(profile.Repo); err != nil {
			slog.Warn("rejecting agent registration: invalid profile repo",
				"agent", params.Name, "profile", name, "error", err)
			conn.Close(websocket.StatusPolicyViolation, err.Error())
			return nil, fmt.Errorf("%w: %v", ErrInvalidRegisterParams, err)
		}
		if err := ValidateProfileType(profile.Type); err != nil {
			slog.Warn("rejecting agent registration: invalid profile type",
				"agent", params.Name, "profile", name, "error", err)
			conn.Close(websocket.StatusPolicyViolation, err.Error())
			return nil, fmt.Errorf("%w: %v", ErrInvalidRegisterParams, err)
		}
		if err := ValidateProfileHarness(profile.Harness); err != nil {
			// The harness is a hint for clients (the ticket watcher), which
			// fall back to the profile name without it: drop a bad one
			// rather than refuse the agent.
			slog.Warn("dropping invalid profile harness",
				"agent", params.Name, "profile", name, "error", err)
			profile.Harness = ""
			params.Profiles[name] = profile
		}
	}

	// pendingID is the request the final acknowledgment (or error) answers:
	// reg-1 without identity, the register_proof request with identity.
	pendingID := req.ID
	verified := false
	if params.Identity != nil {
		proofID, err := h.verifyIdentity(ctx, conn, req.ID, &params)
		if err != nil {
			return nil, err
		}
		pendingID = proofID
		verified = true
	}

	agent, replaced, msg, regErr := h.decideAndRegister(conn, &params, verified)
	if regErr != nil {
		return nil, h.rejectRegistration(ctx, conn, pendingID, msg, regErr)
	}
	// Close the replaced connection with no lock held and without delaying
	// this agent's acknowledgment: Close can wait seconds for a stalled peer.
	if replaced != nil {
		go closeReplaced(replaced)
	}

	resp, err := NewResponse(pendingID, &RegisterResult{
		Accepted:         true,
		MaxMessageBytes:  AgentMaxMessageSize,
		IdentityVerified: verified,
	})
	if err != nil {
		slog.Error("failed to create register response", "error", err)
		h.markOfflineIfCurrent(params.Name, agent)
		conn.Close(websocket.StatusInternalError, "internal error")
		return nil, fmt.Errorf("create register response: %w", err)
	}
	if err := h.writeResponse(ctx, conn, resp); err != nil {
		slog.Error("failed to send register response", "agent", params.Name, "error", err)
		// The agent is registered but will never be served: take it offline
		// (and close the conn) so the entry does not look live.
		h.markOfflineIfCurrent(params.Name, agent)
		return nil, fmt.Errorf("send register response: %w", err)
	}
	return agent, nil
}

// verifyIdentity validates the presented public key, sends the challenge in
// reply to regID, reads the register_proof request and verifies its
// signature. It returns the proof request's ID. On failure it has already
// answered and closed the connection.
func (h *Hub) verifyIdentity(ctx context.Context, conn *websocket.Conn, regID string, params *RegisterParams) (string, error) {
	pubB64 := params.Identity.PublicKey
	pub, err := identity.ValidatePublicKey(pubB64)
	if err != nil {
		slog.Warn("rejecting agent registration: invalid identity public key", "agent", params.Name, "error", err)
		return "", h.rejectRegistration(ctx, conn, regID,
			"registration rejected: invalid identity public key: "+err.Error(),
			fmt.Errorf("%w: %v", ErrInvalidIdentityKey, err))
	}

	challenge := make([]byte, IdentityChallengeSize)
	if _, err := rand.Read(challenge); err != nil {
		slog.Error("failed to generate identity challenge", "error", err)
		conn.Close(websocket.StatusInternalError, "internal error")
		return "", fmt.Errorf("generate challenge: %w", err)
	}
	challengeB64 := base64.StdEncoding.EncodeToString(challenge)

	resp, err := NewResponse(regID, &RegisterResult{Accepted: false, Challenge: challengeB64})
	if err != nil {
		conn.Close(websocket.StatusInternalError, "internal error")
		return "", fmt.Errorf("create challenge response: %w", err)
	}
	if err := h.writeResponse(ctx, conn, resp); err != nil {
		slog.Error("failed to send identity challenge", "agent", params.Name, "error", err)
		conn.Close(websocket.StatusPolicyViolation, "registration failed")
		return "", fmt.Errorf("send challenge: %w", err)
	}

	readCtx, cancel := context.WithTimeout(ctx, h.handshakeTimeout)
	_, data, err := conn.Read(readCtx)
	cancel()
	if err != nil {
		slog.Warn("rejecting agent registration: no identity proof", "agent", params.Name, "error", err)
		conn.Close(websocket.StatusPolicyViolation, "expected register_proof")
		return "", fmt.Errorf("%w: read register_proof: %v", ErrIdentityProofInvalid, err)
	}

	var proofReq Request
	if err := json.Unmarshal(data, &proofReq); err != nil || proofReq.Method != RegisterProofMethod {
		slog.Warn("rejecting agent registration: expected register_proof", "agent", params.Name, "error", err)
		conn.Close(websocket.StatusProtocolError, "expected register_proof")
		return "", fmt.Errorf("%w: expected register_proof", ErrRegistrationProtocol)
	}

	var proof RegisterProofParams
	if err := json.Unmarshal(proofReq.Params, &proof); err != nil {
		return "", h.rejectRegistration(ctx, conn, proofReq.ID, "registration rejected: invalid register_proof params",
			fmt.Errorf("%w: %v", ErrIdentityProofInvalid, err))
	}
	sig, err := base64.StdEncoding.DecodeString(proof.Signature)
	if err != nil || len(sig) != ed25519.SignatureSize ||
		!ed25519.Verify(pub, IdentityProofMessage(params.Name, pubB64, challengeB64), sig) {
		slog.Warn("rejecting agent registration: identity proof verification failed",
			"agent", params.Name, "key_fingerprint", identity.Fingerprint(pubB64))
		return "", h.rejectRegistration(ctx, conn, proofReq.ID, "registration rejected: identity proof verification failed", ErrIdentityProofInvalid)
	}
	return proofReq.ID, nil
}

// decideAndRegister applies the identity policy and, if it allows the
// registration, registers the agent. regMu serialises every decision with
// its Register, so two registrations for a name cannot interleave.
//
// The order guarantees a refused registration never changes a pin:
//
//  1. read-only pin lookup; refuse a mismatched key (verified) or a pinned
//     name (unverified);
//  2. register (which can still refuse: advertise address changed, hub at
//     maximum agent connections);
//  3. only then, for a verified agent whose name was unpinned, take the pin
//     (re-checked under the pin file lock). If that fails, or a concurrent
//     writer (the pins CLI) pinned another key meanwhile, the registration
//     is undone: the previous entry is restored untouched.
//
// Between steps 2 and 3 there is a brief window where the new agent is
// already in h.agents but its pin is not yet written (or is about to be
// rolled back). regMu only serialises registrations, not lookups, so a call
// routed to the name in that window can reach the new conn before it has
// been acked. That is acceptable: the window is one pin-file write long,
// and if the registration is rolled back the restored previous entry may
// hold a conn that has since died; that entry self-heals on the next missed
// heartbeat like any other dead connection.
//
// It returns the agent, the entry it replaced (for the caller to close once
// regMu is released), or the client-facing rejection message and error.
func (h *Hub) decideAndRegister(conn *websocket.Conn, params *RegisterParams, verified bool) (agent, replaced *ConnectedAgent, msg string, err error) {
	h.regMu.Lock()
	defer h.regMu.Unlock()

	name := params.Name
	releaseHint := fmt.Sprintf("an operator must release or re-pin it (agent-hub pins release %s)", name)
	mismatchMsg := fmt.Sprintf("registration rejected: agent name %s is bound to a different identity key; %s", name, releaseHint)
	const storeMsg = "registration rejected: identity pin store unavailable"

	if !verified && h.identityMode == IdentityModeRequired {
		slog.Warn("rejecting agent registration: no identity (required mode)", "agent", name)
		return nil, nil, "registration rejected: this hub requires agent identity; upgrade agentd", ErrIdentityRequired
	}

	pinnedKey, pinned, err := h.pins.Lookup(name)
	if err != nil {
		slog.Error("rejecting agent registration: identity pin store error", "agent", name, "error", err)
		return nil, nil, storeMsg, fmt.Errorf("%w: %v", ErrIdentityStore, err)
	}

	var pubB64 string
	if verified {
		pubB64 = params.Identity.PublicKey
		if pinned && pinnedKey != pubB64 {
			slog.Warn("rejecting agent registration: identity key does not match pinned key",
				"agent", name,
				"pinned_key_fingerprint", identity.Fingerprint(pinnedKey),
				"presented_key_fingerprint", identity.Fingerprint(pubB64))
			return nil, nil, mismatchMsg, &identity.MismatchError{Name: name, PinnedKey: pinnedKey}
		}
	} else if pinned {
		slog.Warn("rejecting agent registration: name is pinned but no identity was presented", "agent", name)
		return nil, nil, fmt.Sprintf("registration rejected: agent name %s is bound to an identity key and this agentd sent no identity; upgrade agentd or %s", name, releaseHint), ErrIdentityPinned
	}

	agent, prev, err := h.register(name, conn, params)
	if err != nil {
		msg := "registration rejected"
		if errors.Is(err, ErrMaxAgentConnections) {
			msg = "registration rejected: hub at maximum agent connections"
		} else if errors.Is(err, ErrAdvertiseAddressChanged) {
			msg = "registration rejected: advertise address changed while agent name is held by an online connection"
		}
		slog.Warn("agent registration rejected", "agent", name, "error", err)
		return nil, nil, msg, err
	}

	if verified && !pinned {
		if h.beforePinHook != nil {
			h.beforePinHook(name)
		}
		pinnedNow, err := h.pins.CheckOrPin(name, pubB64)
		if err != nil {
			h.unregister(name, agent, prev)
			var mismatch *identity.MismatchError
			if errors.As(err, &mismatch) {
				slog.Warn("rejecting agent registration: name was pinned to a different key during registration",
					"agent", name,
					"pinned_key_fingerprint", identity.Fingerprint(mismatch.PinnedKey),
					"presented_key_fingerprint", identity.Fingerprint(pubB64))
				return nil, nil, mismatchMsg, err
			}
			slog.Error("rejecting agent registration: identity pin store error", "agent", name, "error", err)
			return nil, nil, storeMsg, fmt.Errorf("%w: %v", ErrIdentityStore, err)
		}
		if pinnedNow {
			slog.Info("pinned agent identity key", "agent", name, "key_fingerprint", identity.Fingerprint(pubB64))
		}
	}
	if !verified {
		slog.Warn("agent registered without identity (transitional mode)", "agent", name)
	}
	return agent, prev, "", nil
}

// rejectRegistration answers request id with a failed-precondition error,
// closes the connection with StatusPolicyViolation and returns cause.
func (h *Hub) rejectRegistration(ctx context.Context, conn *websocket.Conn, id, msg string, cause error) error {
	if err := h.writeResponse(ctx, conn, NewErrorResponse(id, RPCErrFailedPrecondition, msg)); err != nil {
		slog.Error("failed to send register rejection", "error", err)
	}
	conn.Close(websocket.StatusPolicyViolation, "registration rejected")
	return cause
}

// writeResponse writes resp, bounded by the handshake timeout.
func (h *Hub) writeResponse(ctx context.Context, conn *websocket.Conn, resp *Response) error {
	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, h.handshakeTimeout)
	defer cancel()
	return conn.Write(writeCtx, websocket.MessageText, data)
}
