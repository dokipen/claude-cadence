package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/identity"
	"github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

// Version is the agentd build version reported to the hub. Override at build
// time with -ldflags "-X github.com/dokipen/claude-cadence/services/agents/internal/hub.Version=...".
var Version = "dev"

// CommitTime is the RFC 3339 commit time of the agentd build, reported to the
// hub so the UI can tell an older agentd from a newer one (#809). Override at
// build time with -ldflags "-X .../internal/hub.CommitTime=...". Empty for
// unstamped builds.
var CommitTime = ""

// terminalRelayChannelBufSize is the buffer size for per-session relay input channels.
// 256 entries absorbs larger PTY output bursts (e.g. cat of a large file) without
// dropping frames or blocking the hub read loop.
const terminalRelayChannelBufSize = 256

// dialTimeout bounds the WebSocket dial (TCP connect plus upgrade handshake)
// so a hub that accepts the connection but never completes the handshake
// fails fast and lets connectLoop back off and retry. It is a variable so
// tests can shorten it.
var dialTimeout = 15 * time.Second

// defaultMaxMessageBytes is the RPC message limit assumed when the hub's
// register acknowledgement does not carry max_message_bytes. Hubs predating
// issue #685 enforced a 512 KiB RPCMaxMessageSize on text frames and closed
// the agent connection when it was exceeded, so this is the largest response
// an un-negotiated hub is known to accept. Newer hubs advertise their real
// (much larger) backstop in the register result, which takes precedence.
const defaultMaxMessageBytes = 512 * 1024

// hubReadLimit is the largest single WebSocket message agentd accepts from the
// hub (text RPC requests and binary relay frames). It is set explicitly rather
// than relying on coder/websocket's 32 KiB default. RPC requests are bounded by
// the hub's REST body caps (rest.MaxSessionRequestBodySize, 512 KiB, for
// createSession/sendInput params; rest.MaxRestBodySize, 1 MiB, elsewhere), and
// browser→PTY relay frames by the hub's BrowserMaxMessageSize (1 MiB), so 4 MiB
// leaves 4x margin over the largest legitimate message while still bounding
// per-message allocation. Exceeding it closes the connection with
// StatusMessageTooBig and the connect loop reconnects.
const hubReadLimit = 4 << 20

// SessionDispatcher handles session CRUD and terminal operations dispatched from the hub.
type SessionDispatcher interface {
	CreateSession(params json.RawMessage) (json.RawMessage, *rpcError)
	GetSession(params json.RawMessage) (json.RawMessage, *rpcError)
	ListSessions(params json.RawMessage) (json.RawMessage, *rpcError)
	DestroySession(params json.RawMessage) (json.RawMessage, *rpcError)
	GetTerminalEndpoint(params json.RawMessage) (json.RawMessage, *rpcError)
	GetDiagnostics(ctx context.Context, params json.RawMessage) (json.RawMessage, *rpcError)
	SendInput(params json.RawMessage) (json.RawMessage, *rpcError)
	// VerifySessionToken checks the hash of a session's messaging token
	// (#739). Its params must never be logged.
	VerifySessionToken(params json.RawMessage) (json.RawMessage, *rpcError)
	// WriteConfig and RevertConfig replace the agentd config file (see
	// Dispatcher.WriteConfig). Their params must never be logged.
	WriteConfig(params json.RawMessage) (json.RawMessage, *rpcError)
	RevertConfig(params json.RawMessage) (json.RawMessage, *rpcError)
	// IsShellSession returns true if the session is a shell-type profile.
	// Shell sessions replay the ring buffer on reconnect; agent/TUI sessions do not.
	IsShellSession(sessionID string) bool
}

// Client manages the WebSocket connection from agentd to the hub.
type Client struct {
	cfg        config.HubConfig
	profiles   map[string]config.Profile
	ttyd       config.TtydConfig
	dispatcher SessionDispatcher
	ptyMgr     *pty.PTYManager

	// configPath and configReport describe the effective config reported to
	// the hub on every register. Set via SetConfigReport before Start.
	configPath   string
	configReport json.RawMessage
	// configYAML is the config file as written, with secrets redacted
	// (config.RedactYAML). Empty when the file could not be read or parsed.
	configYAML string

	// identity is the key proven to the hub at register (#798); nil sends
	// no identity. Set via SetIdentity before Start.
	identity *identity.Key

	mu      sync.Mutex
	conn    *websocket.Conn
	writeMu sync.Mutex // protects concurrent WebSocket writes
	cancel  context.CancelFunc
	done    chan struct{}

	// terminalRelayCh maps session ID → channel for incoming binary relay
	// frames from the hub (browser input forwarded to the PTY session).
	relayCh   map[string]chan []byte
	relayChMu sync.Mutex
	// relayOwner maps session ID → its running terminal relay (see
	// claimRelay). Guarded by relayChMu; allocated on first use.
	relayOwner map[string]*relayClaim

	// maxMessageBytes is the largest JSON-RPC text frame the connected hub
	// accepts, negotiated from the register acknowledgement (see
	// registerResult). It is written by register() on every (re)connect and
	// read by the dispatch goroutines, hence atomic. Zero means "not yet
	// negotiated" and MaxMessageBytes() reports defaultMaxMessageBytes.
	maxMessageBytes atomic.Int64
}

// NewClient creates a new hub client.
// ptyMgr is optional: pass it to enable the terminal relay path. When nil
// (or when advertise_address is configured), the dispatcher falls back to the
// direct URL-based response. Task 5 will wire this up in main.go.
func NewClient(cfg config.HubConfig, profiles map[string]config.Profile, ttyd config.TtydConfig, dispatcher SessionDispatcher, ptyMgr ...*pty.PTYManager) *Client {
	var mgr *pty.PTYManager
	if len(ptyMgr) > 0 {
		mgr = ptyMgr[0]
	}
	return &Client{
		cfg:        cfg,
		profiles:   profiles,
		ttyd:       ttyd,
		dispatcher: dispatcher,
		ptyMgr:     mgr,
		done:       make(chan struct{}),
		relayCh:    make(map[string]chan []byte),
	}
}

// SetIdentity sets the identity key register proves to the hub, so the hub
// can bind this agent's name to it. Call before Start; nil (the default)
// registers without an identity.
func (c *Client) SetIdentity(k *identity.Key) {
	c.identity = k
}

// maxConfigYAMLBytes caps the config file read for the YAML report. Matches
// the hub's MaxConfigReportBytes; larger files are not reported as YAML.
const maxConfigYAMLBytes = 256 * 1024

// SetConfigReport records the config file path, the redacted effective
// config and the redacted config file source that register sends to the hub
// on every (re)connect. Call before Start. The raw config is never logged.
func (c *Client) SetConfigReport(path string, cfg *config.Config) {
	c.configPath = path
	c.configYAML = readConfigYAML(path)
	if cfg == nil {
		return
	}
	b, err := json.Marshal(cfg.Redacted())
	if err != nil {
		slog.Warn("failed to build config report", "error", err)
		return
	}
	c.configReport = b
}

// readConfigYAML returns the redacted YAML source of the config file at path,
// or "" when it is unset, unreadable, too large or invalid. Errors are logged
// without detail since they may quote file content.
func readConfigYAML(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		slog.Warn("failed to build config yaml report")
		return ""
	}
	defer f.Close()
	src, err := io.ReadAll(io.LimitReader(f, maxConfigYAMLBytes+1))
	if err != nil {
		slog.Warn("failed to build config yaml report")
		return ""
	}
	if len(src) > maxConfigYAMLBytes {
		slog.Warn("config file too large for yaml report", "limit_bytes", maxConfigYAMLBytes)
		return ""
	}
	out, err := config.RedactYAML(src)
	if err != nil || len(out) > maxConfigYAMLBytes {
		slog.Warn("failed to build config yaml report")
		return ""
	}
	return out
}

// Start begins the connection loop in a background goroutine.
func (c *Client) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	go c.connectLoop(ctx)
}

// Stop closes the connection and stops the client.
func (c *Client) Stop() {
	if c.cancel != nil {
		c.cancel()
	}
	<-c.done
}

func (c *Client) connectLoop(ctx context.Context) {
	defer close(c.done)

	attempt := 0
	for {
		select {
		case <-ctx.Done():
			c.closeConn()
			return
		default:
		}

		connectedAt, err := c.connect(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			stableThreshold := c.cfg.ReconnectInterval
			if stableThreshold <= 0 {
				// Match backoff()'s floor: an unset/misconfigured
				// ReconnectInterval must not make every disconnect look
				// "stable" and disable backoff entirely.
				stableThreshold = time.Second
			}
			// Measure from when the connection was established, not from when
			// connect began: a slow dial or registration that ultimately fails
			// (e.g. a frozen hub) never made a connection and must keep backing
			// off (issue #775). connectedAt is zero when no connection was made.
			if !connectedAt.IsZero() && time.Since(connectedAt) >= stableThreshold {
				// The connection stayed up long enough to be considered stable;
				// treat this disconnect as fresh and reset the backoff.
				slog.Warn("hub connection failed after stable period, resetting backoff", "error", err, "attempt", attempt)
				attempt = 0
			} else {
				slog.Warn("hub connection failed", "error", err, "attempt", attempt)
				attempt++
			}
		}

		// Exponential backoff with jitter: 1s → 30s max.
		delay := backoff(attempt, c.cfg.ReconnectInterval)
		slog.Info("reconnecting to hub", "delay", delay)

		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// connect dials the hub, registers, and serves the connection until it ends.
// It always returns a non-nil error once the connection is over. connectedAt
// is the time registration completed (the connection was established), or
// the zero time if the dial or registration failed.
func (c *Client) connect(ctx context.Context) (connectedAt time.Time, err error) {
	token := c.cfg.ResolveToken()

	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+token)

	dialURL := c.cfg.URL + "?" + url.Values{"name": {c.cfg.Name}}.Encode()

	// The timeout context covers only the dial; the established connection is
	// not bound to it (websocket.Dial uses ctx for the handshake only).
	dialCtx, dialCancel := context.WithTimeout(ctx, dialTimeout)
	conn, _, err := websocket.Dial(dialCtx, dialURL, &websocket.DialOptions{
		HTTPHeader: headers,
	})
	dialCancel()
	if err != nil {
		return time.Time{}, fmt.Errorf("dial hub: %w", err)
	}

	conn.SetReadLimit(hubReadLimit)

	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()

	// Send register message.
	if err := c.register(ctx, conn); err != nil {
		conn.Close(websocket.StatusProtocolError, "register failed")
		return time.Time{}, fmt.Errorf("register: %w", err)
	}

	connectedAt = time.Now()
	slog.Info("connected to hub", "url", c.cfg.URL, "name", c.cfg.Name)

	// Create a per-connection context that is cancelled when readLoop returns.
	// This ensures relay goroutines spawned on this connection are torn down
	// before a reconnect attempt reuses the client.
	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()

	// Keepalive loop detects silent TCP disconnections via periodic pings.
	go c.wsKeepaliveLoop(connCtx, conn, connCancel)

	// Read messages until disconnected.
	return connectedAt, c.readLoop(connCtx, conn)
}

func (c *Client) register(ctx context.Context, conn *websocket.Conn) error {
	profiles := make(map[string]profileInfo, len(c.profiles))
	for name, p := range c.profiles {
		profiles[name] = profileInfo{Name: p.Name, Description: p.Description, Repo: p.Repo, Type: p.Type, Harness: p.EffectiveHarness()}
	}

	params := registerParams{
		Name:     c.cfg.Name,
		Profiles: profiles,
		Ttyd: ttydInfo{
			AdvertiseAddress: c.ttyd.AdvertiseAddress,
			BasePort:         c.ttyd.BasePort,
			MaxPorts:         c.ttyd.MaxPorts,
		},
		Version:    Version,
		CommitTime: CommitTime,
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		ConfigPath: c.configPath,
		Config:     c.configReport,
		ConfigYAML: c.configYAML,
	}
	if h, err := os.Hostname(); err == nil {
		params.Hostname = h
	}
	if c.identity != nil {
		params.Identity = &registerIdentity{PublicKey: c.identity.PublicKeyB64()}
	}

	result, err := c.registerCall(ctx, conn, "reg-1", "register", params)
	if err != nil {
		return err
	}

	switch {
	case result.Challenge != "":
		// A hub that verifies identity (#798): prove we hold the key.
		if c.identity == nil {
			return fmt.Errorf("hub sent an identity challenge but this agentd has no identity key (set hub.identity_file or session.dir)")
		}
		sig, err := c.identity.SignRegister(c.cfg.Name, result.Challenge)
		if err != nil {
			return fmt.Errorf("answer register challenge: %w", err)
		}
		result, err = c.registerCall(ctx, conn, "reg-2", "register_proof", registerProofParams{Signature: sig})
		if err != nil {
			return err
		}
		if result.Accepted == nil || !*result.Accepted || result.Challenge != "" {
			return fmt.Errorf("register rejected: hub did not accept the identity proof")
		}
		slog.Info("hub verified agent identity", "name", c.cfg.Name, "public_key", c.identity.PublicKeyB64(), "identity_verified", result.IdentityVerified)
	case result.Accepted != nil && !*result.Accepted:
		return fmt.Errorf("register rejected: hub did not accept the registration")
	case c.identity != nil:
		slog.Warn("hub does not verify agent identity: any holder of the hub token can register under this agent's name until the hub is upgraded", "name", c.cfg.Name)
	}

	// Negotiate the RPC message limit from the response that completed
	// registration. An older hub returns {accepted} only (or an empty
	// object); fall back to defaultMaxMessageBytes in that case.
	limit := result.MaxMessageBytes
	negotiated := limit > 0
	if !negotiated {
		limit = defaultMaxMessageBytes
	}
	c.maxMessageBytes.Store(limit)
	slog.Info("hub message limit", "max_message_bytes", limit, "negotiated", negotiated)

	return nil
}

// isNameBoundElsewhere reports whether a hub register error means the agent
// name is pinned to a key this agentd did not prove: a different key, or no
// key at all. Only those are resolved by releasing or re-pinning the name;
// other identity errors (e.g. "identity pin store unavailable") are not.
func isNameBoundElsewhere(msg string) bool {
	return strings.Contains(msg, "is bound to a different identity key") ||
		strings.Contains(msg, "is bound to an identity key and this agentd sent no identity")
}

// registerRejectedError wraps a hub register error message. The hub already
// prefixes its rejections with "registration rejected", so those are used
// as-is; any other message becomes "register rejected: <hub message>".
func registerRejectedError(msg string) error {
	if strings.HasPrefix(msg, "registration rejected") {
		return errors.New(msg)
	}
	return fmt.Errorf("register rejected: %s", msg)
}

// registerCall sends one registration request and reads its response. An
// error response becomes registerRejectedError(<hub message>); when the message
// says the name is bound to another key, the log says how an operator
// resolves it.
func (c *Client) registerCall(ctx context.Context, conn *websocket.Conn, id, method string, params any) (registerResult, error) {
	var result registerResult
	req, err := newRequest(id, method, params)
	if err != nil {
		return result, err
	}
	data, err := json.Marshal(req)
	if err != nil {
		return result, err
	}
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		return result, fmt.Errorf("send %s: %w", method, err)
	}

	_, respData, err := conn.Read(ctx)
	if err != nil {
		return result, fmt.Errorf("read %s response: %w", method, err)
	}
	var resp response
	if err := json.Unmarshal(respData, &resp); err != nil {
		return result, fmt.Errorf("parse %s response: %w", method, err)
	}
	if resp.Error != nil {
		if isNameBoundElsewhere(resp.Error.Message) {
			slog.Error("hub rejected this agent's identity. If this agentd's key changed on purpose (new host, lost key file), release the name's pin on the hub with `agent-hub pins release NAME`; `agentd identity --config <path>` prints this agent's public key",
				"name", c.cfg.Name, "hub_message", resp.Error.Message)
		}
		return result, registerRejectedError(resp.Error.Message)
	}
	if len(resp.Result) > 0 {
		if err := json.Unmarshal(resp.Result, &result); err != nil {
			return result, fmt.Errorf("parse %s result: %w", method, err)
		}
	}
	return result, nil
}

// MaxMessageBytes returns the largest JSON-RPC response frame the hub accepts.
// Before the first successful register it reports defaultMaxMessageBytes.
func (c *Client) MaxMessageBytes() int64 {
	if v := c.maxMessageBytes.Load(); v > 0 {
		return v
	}
	return defaultMaxMessageBytes
}

func (c *Client) readLoop(ctx context.Context, conn *websocket.Conn) error {
	for {
		msgType, data, err := conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}

		// Binary frames carry terminal relay data (browser → PTY).
		if msgType == websocket.MessageBinary {
			c.dispatchBinaryFrame(data)
			continue
		}

		var req request
		if err := json.Unmarshal(data, &req); err != nil {
			slog.Warn("invalid message from hub", "error", err)
			continue
		}

		switch req.Method {
		case "ping":
			resp, _ := newResponse(req.ID, pongResult{Pong: true})
			if err := c.writeResponse(ctx, conn, resp); err != nil {
				return err
			}

		case "createSession", "getSession", "listSessions", "destroySession", "getTerminalEndpoint", "getDiagnostics", "sendInput", "verifySessionToken", "writeConfig", "revertConfig":
			// Dispatch asynchronously so long-running operations (e.g., git clone)
			// don't block the read loop from responding to heartbeat pings.
			go c.dispatchSessionAsync(ctx, conn, req)

		default:
			slog.Debug("unhandled hub method", "method", req.Method)
		}
	}
}

// dispatchBinaryFrame routes an incoming binary relay frame to the registered
// channel for the target session. Frames that cannot be decoded or have no
// registered channel are silently dropped.
func (c *Client) dispatchBinaryFrame(data []byte) {
	sessionUUID, payload, err := decodeTerminalFrame(data)
	if err != nil {
		slog.Warn("relay: dropping malformed binary frame", "error", err)
		return
	}
	sessID := sessionUUID.String()
	// The send happens under relayChMu, which RegisterRelaySession's cleanup
	// also holds when it closes the channel, so a relay being replaced (every
	// shell-session open does this, #806) can never make this send on a
	// closed channel. The send is non-blocking, so holding the lock is cheap.
	c.relayChMu.Lock()
	defer c.relayChMu.Unlock()
	ch, ok := c.relayCh[sessID]
	if !ok {
		slog.Debug("relay: no relay channel for session, dropping frame", "session_id", sessID)
		return
	}
	// Non-blocking send: drop if the channel is full.
	select {
	case ch <- payload:
	default:
		slog.Debug("relay: input channel full, dropping frame", "session_id", sessID)
	}
}

// dispatchSessionAsync dispatches a session method and writes the response.
// For getTerminalEndpoint with relay: true, it also starts the relay pump.
func (c *Client) dispatchSessionAsync(ctx context.Context, conn *websocket.Conn, req request) {
	var fn func(json.RawMessage) (json.RawMessage, *rpcError)
	switch req.Method {
	case "createSession":
		fn = c.dispatcher.CreateSession
	case "getSession":
		fn = c.dispatcher.GetSession
	case "listSessions":
		fn = c.dispatcher.ListSessions
	case "destroySession":
		fn = c.dispatcher.DestroySession
	case "getTerminalEndpoint":
		fn = c.dispatcher.GetTerminalEndpoint
	case "getDiagnostics":
		fn = func(params json.RawMessage) (json.RawMessage, *rpcError) {
			return c.dispatcher.GetDiagnostics(ctx, params)
		}
	case "sendInput":
		fn = c.dispatcher.SendInput
	case "verifySessionToken":
		fn = c.dispatcher.VerifySessionToken
	case "writeConfig":
		fn = c.dispatcher.WriteConfig
	case "revertConfig":
		fn = c.dispatcher.RevertConfig
	}

	resp := c.dispatchSession(req.ID, req.Params, fn)
	if err := c.writeResponseFor(ctx, conn, req.Method, resp); err != nil {
		slog.Warn("failed to write dispatch response", "method", req.Method, "error", err)
		return
	}

	// If this was a getTerminalEndpoint call that returned relay: true, start
	// the relay pump now that the JSON-RPC response has been sent.
	//
	// A derived context is used (rather than the readLoop's ctx) so the relay
	// goroutine can be torn down independently — e.g., on hub reconnect the old
	// relay is cancelled without waiting for the top-level context to cancel.
	if req.Method == "getTerminalEndpoint" && resp.Error == nil && c.ptyMgr != nil {
		var result terminalEndpointResult
		if err := json.Unmarshal(resp.Result, &result); err == nil && result.Relay {
			var p getTerminalEndpointParams
			if err := json.Unmarshal(req.Params, &p); err == nil {
				skipReplay := !c.dispatcher.IsShellSession(p.SessionID)
				// Only a TUI session joins a running relay: the repaint below
				// serves the newcomer without disturbing the others. A shell
				// session always gets a fresh relay so the newcomer is sure of
				// its history replay, which the hub then also shows the other
				// open viewers. A reload or strict-mode remount can reach the
				// hub before the old socket's close does, so join is not a
				// reliable sign that another viewer is really watching.
				join := p.Join && skipReplay
				if relayCtx, relayCancel, release, ok := c.claimRelay(ctx, p.SessionID, conn, join); ok {
					go func() {
						defer release()
						c.runTerminalRelay(relayCtx, relayCancel, conn, p.SessionID, c.ptyMgr, skipReplay)
					}()
				} else {
					// Another browser joined a TUI session whose relay is
					// already running on this hub connection. The hub fans the
					// relay's output out to every browser, so the newcomer only
					// needs the TUI to redraw.
					go func() { _ = c.ptyMgr.Repaint(ctx, p.SessionID) }()
				}
			}
		}
	}
}

// shrinkable is implemented by result types that can drop optional bulk
// (today: per-session prompt_context) when a response would exceed the hub's
// message limit. Shrink reports whether anything was actually removed, so the
// caller can skip a pointless re-marshal.
type shrinkable interface {
	Shrink() bool
}

// shrinkableFor returns an empty result value of the type produced by method
// that can be shrunk when oversized, or nil when the method's result carries
// no droppable payload. The dispatcher hands results over as json.RawMessage,
// so the degrade path re-decodes into the typed result to shrink it.
func shrinkableFor(method string) shrinkable {
	switch method {
	case "listSessions":
		return &sessionsJSON{}
	case "getSession", "createSession":
		return &sessionJSON{}
	default:
		return nil
	}
}

// writeResponse serializes and writes a response, protected by the write mutex.
// Responses whose result has no droppable payload (ping, ack-style methods)
// use this directly; session dispatch goes through writeResponseFor so the
// degrade path knows the result type.
func (c *Client) writeResponse(ctx context.Context, conn *websocket.Conn, resp *response) error {
	return c.writeResponseFor(ctx, conn, "", resp)
}

// writeResponseFor serializes resp, bounds it to the hub's negotiated message
// limit (degrading via shrinkableFor(method) or a JSON-RPC error, never
// sending a frame the hub is known to reject), and writes it under writeMu.
// All marshal/size work happens before the mutex is taken: writeMu is
// non-reentrant and shared with the relay goroutines' binary-frame writes.
func (c *Client) writeResponseFor(ctx context.Context, conn *websocket.Conn, method string, resp *response) error {
	respData := prepareResponseFrame(method, resp, c.MaxMessageBytes(), shrinkableFor(method))
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := conn.Write(ctx, websocket.MessageText, respData); err != nil {
		return fmt.Errorf("write response: %w", err)
	}
	return nil
}

// prepareResponseFrame returns the text frame to send for resp, guaranteed to
// be at most limit bytes:
//
//  1. resp is marshaled as-is. A marshal failure becomes a JSON-RPC internal
//     error for the same id (previously it was silently swallowed).
//  2. If the frame exceeds limit and shrink is non-nil, the result is decoded
//     into shrink, Shrink() drops its optional payload, and the response is
//     re-marshaled.
//  3. If the frame is still over limit (or nothing could be shrunk), a
//     JSON-RPC internal error (-32000) for the same id replaces it.
//
// The error frame itself is tiny, so the returned bytes never exceed a limit
// large enough to carry any JSON-RPC error envelope.
func prepareResponseFrame(method string, resp *response, limit int64, shrink shrinkable) []byte {
	respData, err := json.Marshal(resp)
	if err != nil {
		slog.Error("marshal response failed", "method", method, "id", resp.ID, "error", err)
		return marshalErrorResponse(resp.ID, "internal error: failed to encode response")
	}
	if int64(len(respData)) <= limit {
		return respData
	}
	originalSize := len(respData)

	if shrink != nil && resp.Error == nil && len(resp.Result) > 0 {
		if err := json.Unmarshal(resp.Result, shrink); err != nil {
			slog.Warn("degrade: cannot decode result for shrinking", "method", method, "id", resp.ID, "error", err)
		} else if shrink.Shrink() {
			shrunk, err := json.Marshal(shrink)
			if err == nil {
				shrunkResp := &response{JSONRPC: resp.JSONRPC, ID: resp.ID, Result: shrunk}
				if respData, err = json.Marshal(shrunkResp); err == nil && int64(len(respData)) <= limit {
					slog.Warn("response exceeded hub message limit; sent without prompt_context",
						"method", method, "id", resp.ID, "size", originalSize, "shrunk_size", len(respData), "limit", limit)
					return respData
				}
			}
		}
	}

	slog.Warn("response exceeds hub message limit; replaced with error",
		"method", method, "id", resp.ID, "size", originalSize, "limit", limit)
	return marshalErrorResponse(resp.ID,
		fmt.Sprintf("response size %d exceeds hub message limit %d", originalSize, limit))
}

// marshalErrorResponse builds a JSON-RPC internal error (-32000) frame for id.
// The envelope is built from fixed, well-formed fields so encoding cannot fail.
func marshalErrorResponse(id, message string) []byte {
	b, _ := json.Marshal(&response{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: rpcErrInternal, Message: message},
	})
	return b
}

// relayClaim is the running terminal relay for one session: the hub
// connection it writes to and the context that stops it.
type relayClaim struct {
	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
}

// claimRelay decides whether a getTerminalEndpoint for sessionID on hub
// connection conn needs a new terminal relay. Every browser viewing a session
// shares one relay: its frames carry only the session ID and the hub fans
// them out to all of the session's browsers (#806), so a second relay would
// make the hub deliver every byte twice.
//
// join is set by the hub when the session already has a browser open. If so
// and a live relay is running on conn, claimRelay returns ok=false and the
// caller reuses it. Otherwise (the first browser, an older hub that never
// sets join, a relay that is shutting down, or one left from an earlier hub
// connection) any existing relay is stopped and ok=true hands back the
// context for a fresh one, whose ServeTerminal replays the ring buffer or
// repaints for the new browser as before. A relay outlives its last browser,
// so without this a browser reopening a shell session would get no history.
//
// The caller must start the relay with relayCtx and relayCancel and call
// release when it exits; a release leaves a newer claim alone.
func (c *Client) claimRelay(parent context.Context, sessionID string, conn *websocket.Conn, join bool) (relayCtx context.Context, relayCancel context.CancelFunc, release func(), ok bool) {
	if parsed, err := uuid.Parse(sessionID); err == nil {
		sessionID = parsed.String()
	}
	c.relayChMu.Lock()
	defer c.relayChMu.Unlock()
	if c.relayOwner == nil {
		c.relayOwner = make(map[string]*relayClaim)
	}
	if cur := c.relayOwner[sessionID]; cur != nil {
		if join && cur.conn == conn && cur.ctx.Err() == nil {
			return nil, nil, nil, false
		}
		cur.cancel()
	}
	relayCtx, relayCancel = context.WithCancel(parent)
	claim := &relayClaim{conn: conn, ctx: relayCtx, cancel: relayCancel}
	c.relayOwner[sessionID] = claim
	return relayCtx, relayCancel, func() {
		c.relayChMu.Lock()
		defer c.relayChMu.Unlock()
		if c.relayOwner[sessionID] == claim {
			delete(c.relayOwner, sessionID)
		}
	}, true
}

// RegisterRelaySession creates a buffered input channel for terminal relay
// frames destined for sessionID. Returns the channel and a cleanup function
// that removes the registration. The caller must invoke cleanup when the relay
// session ends.
//
// A newer registration for the same session (a relay started on a new hub
// connection while the old one is still winding down) replaces the map entry;
// the old relay's cleanup then leaves the newer entry in place. Browsers on
// one hub connection share a single relay (see claimRelay).
func (c *Client) RegisterRelaySession(sessionID string, relayCancel context.CancelFunc) (<-chan []byte, func()) {
	// Normalize to canonical lowercase UUID form so the key always matches
	// dispatchBinaryFrame's lookup, which uses uuid.UUID.String().
	if parsed, err := uuid.Parse(sessionID); err == nil {
		sessionID = parsed.String()
	} else {
		slog.Warn("RegisterRelaySession: sessionID is not a valid UUID; frames may not be delivered", "sessionID", sessionID, "err", err)
	}
	ch := make(chan []byte, terminalRelayChannelBufSize)
	c.relayChMu.Lock()
	c.relayCh[sessionID] = ch
	c.relayChMu.Unlock()
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			c.relayChMu.Lock()
			// Only delete if the map still points to OUR channel.
			if c.relayCh[sessionID] == ch {
				delete(c.relayCh, sessionID)
			}
			c.relayChMu.Unlock()
			// Cancel the relay goroutine's context so it stops attempting
			// writes on a stale hub connection (e.g., after hub reconnect).
			relayCancel()
			// Close so the relay loop's `case payload, ok := <-ch` branch
			// detects teardown via the !ok path instead of blocking forever.
			// Safe outside the lock: dispatchBinaryFrame sends only while
			// holding relayChMu and finding ch in the map, and ch has left
			// the map (or was already replaced) by now.
			close(ch)
		})
	}
	return ch, cleanup
}

// dispatchSession calls a SessionDispatcher method and wraps the result in a response.
func (c *Client) dispatchSession(id string, params json.RawMessage, fn func(json.RawMessage) (json.RawMessage, *rpcError)) *response {
	result, rpcErr := fn(params)
	if rpcErr != nil {
		return &response{
			JSONRPC: "2.0",
			ID:      id,
			Error:   rpcErr,
		}
	}
	return &response{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	}
}

// wsKeepaliveLoop sends periodic protocol-level WebSocket pings (RFC 6455
// opcode 0x9) to detect silent TCP disconnections. If a ping fails — i.e. no
// pong is received within the keepalive interval — connCancel is called to
// abort readLoop and trigger a reconnect. A zero KeepaliveInterval disables
// the loop.
//
// Requires that conn.Read is being called concurrently so pong frames can be
// received — this is satisfied by readLoop running in the same goroutine
// scope as connect.
func (c *Client) wsKeepaliveLoop(ctx context.Context, conn *websocket.Conn, connCancel context.CancelFunc) {
	if c.cfg.KeepaliveInterval <= 0 {
		return
	}
	ticker := time.NewTicker(c.cfg.KeepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pingCtx, pingCancel := context.WithTimeout(ctx, c.cfg.KeepaliveInterval/2)
			err := conn.Ping(pingCtx)
			pingCancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				slog.Warn("ws keepalive ping failed, reconnecting", "error", err)
				connCancel()
				return
			}
		}
	}
}

func (c *Client) closeConn() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		c.conn.Close(websocket.StatusGoingAway, "client stopping")
		c.conn = nil
	}
}

// backoff calculates exponential backoff with jitter. Base delay starts at
// reconnectInterval and caps at 30s.
func backoff(attempt int, base time.Duration) time.Duration {
	if base <= 0 {
		base = time.Second
	}
	maxDelay := 30 * time.Second

	delay := time.Duration(float64(base) * math.Pow(2, float64(attempt)))
	if delay > maxDelay {
		delay = maxDelay
	}

	// Add jitter: ±25%.
	jitter := float64(delay) * 0.25
	delay = time.Duration(float64(delay) + (rand.Float64()*2-1)*jitter)
	return delay
}

// JSON-RPC types (local to agentd hub client).

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      string          `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      string          `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type registerParams struct {
	Name     string                 `json:"name"`
	Profiles map[string]profileInfo `json:"profiles"`
	Ttyd     ttydInfo               `json:"ttyd"`

	// Optional agent metadata and redacted effective config (issue #706).
	Version    string          `json:"version,omitempty"`
	CommitTime string          `json:"commit_time,omitempty"`
	Hostname   string          `json:"hostname,omitempty"`
	OS         string          `json:"os,omitempty"`
	Arch       string          `json:"arch,omitempty"`
	ConfigPath string          `json:"config_path,omitempty"`
	Config     json.RawMessage `json:"config,omitempty"`
	// ConfigYAML is the config file as written (comments and key order
	// preserved) with secrets redacted (issue #726).
	ConfigYAML string `json:"config_yaml,omitempty"`
	// Identity carries this agentd's identity public key (#798). Omitted
	// when no identity key is configured.
	Identity *registerIdentity `json:"identity,omitempty"`
}

// registerIdentity is the identity block of register params.
type registerIdentity struct {
	PublicKey string `json:"public_key"`
}

// registerProofParams answers the hub's register challenge (#798).
type registerProofParams struct {
	Signature string `json:"signature"`
}

type profileInfo struct {
	// Name is the optional human-readable display label. Falls back to the map
	// key when empty.
	Name        string `json:"name,omitempty"`
	Description string `json:"description"`
	Repo        string `json:"repo"`
	Type        string `json:"type"`
	// Harness is the agent CLI the profile runs (config.Profile.
	// EffectiveHarness); omitted when unknown. Older hubs ignore it.
	Harness string `json:"harness,omitempty"`
}

type ttydInfo struct {
	AdvertiseAddress string `json:"advertise_address"`
	BasePort         int    `json:"base_port"`
	MaxPorts         int    `json:"max_ports"`
}

// registerResult is the hub's acknowledgement of a register request.
// MaxMessageBytes is the largest JSON-RPC text frame the hub will accept on
// this connection; it is absent (zero) on hubs that predate issue #685.
//
// A hub that verifies agent identity (#798) answers the first register with
// accepted false and a Challenge, and completes registration in its answer
// to register_proof. Accepted is a pointer so an empty result (very old
// hubs) still counts as accepted.
type registerResult struct {
	Accepted         *bool  `json:"accepted,omitempty"`
	MaxMessageBytes  int64  `json:"max_message_bytes,omitempty"`
	Challenge        string `json:"challenge,omitempty"`
	IdentityVerified bool   `json:"identity_verified,omitempty"`
}

type pongResult struct {
	Pong bool `json:"pong"`
}

func newRequest(id, method string, params any) (*request, error) {
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	return &request{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  raw,
	}, nil
}

func newResponse(id string, result any) (*response, error) {
	b, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return &response{
		JSONRPC: "2.0",
		ID:      id,
		Result:  b,
	}, nil
}
