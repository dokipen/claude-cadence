package hub

import "encoding/json"

// JSON-RPC 2.0 message types for the hub ↔ agentd protocol.

// Request is a JSON-RPC 2.0 request.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      string          `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response is a JSON-RPC 2.0 response.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      string          `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError is a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// RegisterParams is sent by agentd when it connects.
type RegisterParams struct {
	Name     string                 `json:"name"`
	Profiles map[string]ProfileInfo `json:"profiles"`
	Ttyd     TtydInfo               `json:"ttyd"`

	// Optional agent metadata and effective config report (issue #706).
	// Config is raw agentd-reported JSON: it is redacted before storage and
	// must never be logged.
	Version string `json:"version,omitempty"`
	// CommitTime is the RFC 3339 commit time of the agentd build (#809).
	// The hub keeps it only if it parses (NormalizeCommitTime).
	CommitTime string          `json:"commit_time,omitempty"`
	Hostname   string          `json:"hostname,omitempty"`
	OS         string          `json:"os,omitempty"`
	Arch       string          `json:"arch,omitempty"`
	ConfigPath string          `json:"config_path,omitempty"`
	Config     json.RawMessage `json:"config,omitempty"`
	// ConfigYAML is the config file as written (issue #726), scrubbed by
	// agentd. The hub re-redacts it before storage; it must never be logged.
	ConfigYAML string `json:"config_yaml,omitempty"`

	// Identity is the agent's ed25519 identity (issue #798). Absent for
	// agentds that predate per-agent identity. When present the hub answers
	// with a challenge that the agent must sign (register_proof).
	Identity *RegisterIdentity `json:"identity,omitempty"`
}

// RegisterIdentity carries the agent's identity public key.
type RegisterIdentity struct {
	// PublicKey is the standard-base64 encoding of a 32-byte ed25519 public key.
	PublicKey string `json:"public_key"`
}

// RegisterProofParams is sent by agentd in the register_proof request that
// answers the hub's identity challenge.
type RegisterProofParams struct {
	// Signature is the standard-base64 ed25519 signature over
	// IdentityProofMessage(name, public_key, challenge).
	Signature string `json:"signature"`
}

// ProfileInfo describes an agent profile.
type ProfileInfo struct {
	// Name is the optional human-readable display label. Falls back to the map
	// key when empty.
	Name        string `json:"name,omitempty"`
	Description string `json:"description"`
	Repo        string `json:"repo"`
	Type        string `json:"type"`
	// Harness is the agent CLI the profile runs ("claude", "agy", ...), as
	// agentd reports it: its harness: setting, else inferred from the
	// command. Omitted when agentd does not know it or is too old to send
	// it; the ticket watcher then falls back to the profile name.
	Harness string `json:"harness,omitempty"`
}

// TtydInfo describes the agentd's ttyd configuration.
type TtydInfo struct {
	AdvertiseAddress string `json:"advertise_address"`
	BasePort         int    `json:"base_port"`
	MaxPorts         int    `json:"max_ports"`
}

// RegisterResult is returned by the hub to acknowledge registration.
type RegisterResult struct {
	Accepted bool `json:"accepted"`
	// MaxMessageBytes advertises the hub's agent-connection read limit
	// (AgentMaxMessageSize) so agentd can size outgoing messages against the
	// hub it is actually talking to instead of a compiled-in constant.
	MaxMessageBytes int64 `json:"max_message_bytes,omitempty"`
	// Challenge is set (with Accepted false) when the agent sent an identity:
	// the standard-base64 encoding of IdentityChallengeSize random bytes that
	// the agent must sign in its register_proof request.
	Challenge string `json:"challenge,omitempty"`
	// IdentityVerified is true in the final acknowledgment when the agent
	// proved possession of its identity key.
	IdentityVerified bool `json:"identity_verified,omitempty"`
}

// PongResult is returned by agentd in response to a ping.
type PongResult struct {
	Pong bool `json:"pong"`
}

// NewRequest creates a JSON-RPC 2.0 request.
func NewRequest(id, method string, params any) (*Request, error) {
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	return &Request{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  raw,
	}, nil
}

// NewResponse creates a JSON-RPC 2.0 success response.
func NewResponse(id string, result any) (*Response, error) {
	b, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return &Response{
		JSONRPC: "2.0",
		ID:      id,
		Result:  b,
	}, nil
}

// JSON-RPC error codes used across the hub ↔ agentd protocol.
const (
	RPCErrNotFound           = -32001
	RPCErrAlreadyExists      = -32002
	RPCErrInvalidArgument    = -32003
	RPCErrFailedPrecondition = -32004
	RPCErrResourceExhausted  = -32005
	RPCErrInternal           = -32000
)

// GetTerminalEndpointParams is sent by the hub to request the ttyd address for a session.
type GetTerminalEndpointParams struct {
	SessionID string `json:"session_id"`
	// Join tells agentd another browser already has this session's terminal
	// open on the relay path, so it reuses its running relay rather than
	// starting a fresh one (which would replay or repaint for every viewer).
	// Older agentd ignore it.
	Join bool `json:"join,omitempty"`
}

// GetTerminalEndpointResult contains the ttyd endpoint for a session.
type GetTerminalEndpointResult struct {
	URL   string `json:"url,omitempty"`   // legacy direct-dial
	Relay bool   `json:"relay,omitempty"` // relay through hub WS
}

// NewErrorResponse creates a JSON-RPC 2.0 error response.
func NewErrorResponse(id string, code int, message string) *Response {
	return &Response{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &RPCError{Code: code, Message: message},
	}
}
