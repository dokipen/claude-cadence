package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/identity"
	sharedrelay "github.com/dokipen/claude-cadence/services/shared/relay"
)

// ErrAdvertiseAddressChanged is returned when a re-registering agent attempts
// to change its AdvertiseAddress.
var ErrAdvertiseAddressChanged = errors.New("advertise address changed on re-registration")

// ErrMaxAgentConnections is returned when a new agent tries to register while
// the hub already holds the configured maximum number of online agents.
var ErrMaxAgentConnections = errors.New("maximum agent connections reached")

// maxConsecutiveRPCFailures is the number of consecutive RPC timeout/deadline
// failures before the agent is demoted to offline. Only deadline-exceeded errors
// count; business-logic errors (e.g. rpcErrNotFound) do not.
const maxConsecutiveRPCFailures = 3

// AgentMaxMessageSize is the hub's read limit for a single WebSocket message
// on the agent connection (both JSON-RPC text frames and binary relay
// frames). It re-exports sharedrelay.AgentMaxMessageSize so both sides of the
// link are compiled against the same number.
//
// This is a bug backstop against runaway allocation, not a protocol
// constraint: every legitimate message is bounded by construction far below
// this value (sharedrelay.MaxSnapshotFrameSize for relay frames, a
// metadata-only listSessions for RPC). Never tune it downward to "catch"
// oversized payloads — exceeding it closes the agent connection, which is the
// worst possible response to a payload bug. Message size must never be a
// reason to mark an agent offline (issue #685).
const AgentMaxMessageSize = sharedrelay.AgentMaxMessageSize

// BrowserMaxMessageSize bounds a single WebSocket message read from a browser
// (or legacy ttyd) terminal connection: keystrokes, resize messages and small
// control frames. It is a separate link from the agent connection and is
// deliberately much smaller than AgentMaxMessageSize. It only governs reads;
// hub→browser writes (relay payloads up to sharedrelay.MaxSnapshotFrameSize)
// are not subject to SetReadLimit.
const BrowserMaxMessageSize = 1 << 20

// Hub manages registered agentd connections.
type Hub struct {
	mu     sync.RWMutex
	agents map[string]*ConnectedAgent

	// termSessions tracks active terminal proxy cancel functions for graceful drain.
	termMu              sync.Mutex
	termSessions        map[string]context.CancelFunc
	maxTerminalSessions int

	// maxAgentConnections caps concurrently online agents; 0 means unlimited
	// at the Hub level (config maps 0 to the default of 32).
	// Each connection may hold up to AgentMaxMessageSize of transient read
	// buffer, so this bounds worst-case memory. Set via SetMaxAgentConnections
	// before the hub accepts connections.
	maxAgentConnections int

	heartbeatInterval time.Duration
	heartbeatTimeout  time.Duration
	keepaliveInterval time.Duration
	agentTTL          time.Duration

	// keepalivePingTimeout bounds how long wsKeepaliveLoop waits for a pong
	// before marking the agent offline. New sets it to keepaliveInterval/2.
	// Tests may override it, but only before Start/Register (it is read
	// without synchronization by keepalive goroutines).
	keepalivePingTimeout time.Duration

	// onKeepalivePing is a test seam called after each successful keepalive
	// ping with the agent's name. Nil in production. Like
	// keepalivePingTimeout, it must be set only before Start/Register.
	onKeepalivePing func(agentName string)

	// regMu serialises the identity policy decision with Register in
	// AcceptRegistration, and guards identityMode and pins.
	regMu        sync.Mutex
	identityMode IdentityMode
	pins         *identity.Store

	// handshakeTimeout bounds each read and write of the register handshake
	// (RegisterHandshakeTimeout; tests shorten it).
	handshakeTimeout time.Duration
	// beforePinHook, if set (tests only), runs in decideAndRegister after
	// Register and before a verified identity is pinned.
	beforePinHook func(name string)

	cancel   context.CancelFunc
	done     chan struct{}
	stopOnce sync.Once
}

// New creates a new Hub. maxTerminalSessions sets the maximum number of
// concurrent terminal proxy sessions; 0 means unlimited.
func New(heartbeatInterval, heartbeatTimeout, keepaliveInterval, agentTTL time.Duration, maxTerminalSessions int) *Hub {
	return &Hub{
		agents:               make(map[string]*ConnectedAgent),
		termSessions:         make(map[string]context.CancelFunc),
		maxTerminalSessions:  maxTerminalSessions,
		heartbeatInterval:    heartbeatInterval,
		heartbeatTimeout:     heartbeatTimeout,
		keepaliveInterval:    keepaliveInterval,
		keepalivePingTimeout: keepaliveInterval / 2,
		agentTTL:             agentTTL,
		identityMode:         IdentityModeTransitional,
		pins:                 identity.NewMemoryStore(),
		handshakeTimeout:     RegisterHandshakeTimeout,
		done:                 make(chan struct{}),
	}
}

// SetMaxAgentConnections sets the maximum number of concurrently online
// agents; 0 means unlimited. Call before the hub accepts connections.
func (h *Hub) SetMaxAgentConnections(n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.maxAgentConnections = n
}

// Start begins the background reaper goroutine that removes stale agents.
func (h *Hub) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go h.reaper(ctx)
}

// Stop shuts down the hub, draining terminal proxy sessions and closing agent
// connections. It must follow Start. Stop is idempotent: calls after the
// first return immediately.
func (h *Hub) Stop() {
	h.stopOnce.Do(h.stop)
}

func (h *Hub) stop() {
	// Cancel the reaper goroutine.
	if h.cancel != nil {
		h.cancel()
	}
	<-h.done

	// Cancel all active terminal proxy sessions so they drain cleanly.
	h.termMu.Lock()
	for id, cancel := range h.termSessions {
		cancel()
		delete(h.termSessions, id)
	}
	h.termMu.Unlock()

	// Close all agent WebSocket connections.
	h.mu.Lock()
	defer h.mu.Unlock()
	for name, agent := range h.agents {
		agent.Conn().Close(websocket.StatusGoingAway, "hub shutting down")
		delete(h.agents, name)
	}
}

// AcquireTerminalSession atomically checks the concurrent session limit and, if
// the limit is not exceeded, registers the session. Returns true on success or
// false when the limit has been reached (in which case the session is not added).
// A maxTerminalSessions value of 0 means unlimited.
func (h *Hub) AcquireTerminalSession(id string, cancel context.CancelFunc) bool {
	h.termMu.Lock()
	defer h.termMu.Unlock()
	if h.maxTerminalSessions > 0 && len(h.termSessions) >= h.maxTerminalSessions {
		return false
	}
	h.termSessions[id] = cancel
	return true
}

// UntrackTerminalSession removes a terminal proxy session from the tracker.
func (h *Hub) UntrackTerminalSession(id string) {
	h.termMu.Lock()
	delete(h.termSessions, id)
	h.termMu.Unlock()
}

// TerminalSessionCount returns the number of active terminal proxy sessions.
func (h *Hub) TerminalSessionCount() int {
	h.termMu.Lock()
	defer h.termMu.Unlock()
	return len(h.termSessions)
}

// AgentCount returns the number of registered agents.
func (h *Hub) AgentCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.agents)
}

// OnlineAgentCount returns the number of online agents.
func (h *Hub) OnlineAgentCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	count := 0
	for _, a := range h.agents {
		if a.Status() == StatusOnline {
			count++
		}
	}
	return count
}

// Register adds or re-registers an agent. If an agent with the same name
// already exists, the old connection is closed and replaced. If the existing
// entry is online, a changed AdvertiseAddress is rejected with
// ErrAdvertiseAddressChanged; an offline entry is replaced regardless.
//
// The replaced connection is closed after the registry lock is released, so a
// stalled peer's close handshake never blocks other hub operations.
func (h *Hub) Register(name string, conn *websocket.Conn, params *RegisterParams) (*ConnectedAgent, error) {
	agent, prev, err := h.register(name, conn, params)
	if err != nil {
		return nil, err
	}
	closeReplaced(prev)
	return agent, nil
}

// closeReplaced closes the connection of an agent entry that a registration
// replaced. Call it with no hub lock held: Close can wait several seconds
// for a stalled peer.
func closeReplaced(prev *ConnectedAgent) {
	if prev == nil {
		return
	}
	if conn := prev.Conn(); conn != nil {
		conn.Close(websocket.StatusGoingAway, "replaced by new connection")
	}
}

// register is Register without closing the replaced entry's connection: it
// returns the replaced entry (nil if the name was free) for the caller to
// close, or to restore with unregister, once its locks are released.
func (h *Hub) register(name string, conn *websocket.Conn, params *RegisterParams) (agent, prev *ConnectedAgent, err error) {
	// Build the agent (which parses and redacts its config report, up to
	// MaxConfigReportBytes of YAML) before taking the registry lock, so a
	// large report does not stall every other register/lookup. It has no side
	// effects and is simply dropped if the registration is rejected.
	agent = NewConnectedAgent(name, conn, params)

	h.mu.Lock()
	defer h.mu.Unlock()

	existing, exists := h.agents[name]
	if exists && params.Ttyd.AdvertiseAddress != existing.TtydConfig.AdvertiseAddress {
		if existing.Status() == StatusOnline {
			slog.Warn("rejecting re-registration: AdvertiseAddress changed",
				"agent", name,
				"existing", existing.TtydConfig.AdvertiseAddress,
				"requested", params.Ttyd.AdvertiseAddress,
			)
			return nil, nil, ErrAdvertiseAddressChanged
		}
		// An offline entry serves nothing, so the hijack guard does not apply.
		slog.Info("AdvertiseAddress changed on reconnect; replacing offline entry",
			"agent", name,
			"existing", existing.TtydConfig.AdvertiseAddress,
			"requested", params.Ttyd.AdvertiseAddress,
		)
	}

	// Replacing an online agent leaves the online count unchanged, so only
	// new names and offline names (which become online) are gated. Offline
	// entries hold no live connection and do not count toward the cap. The
	// check precedes closing the existing connection so a rejected
	// registration never disturbs a live one.
	if h.maxAgentConnections > 0 && !(exists && existing.Status() == StatusOnline) {
		online := 0
		for _, a := range h.agents {
			if a.Status() == StatusOnline {
				online++
			}
		}
		if online >= h.maxAgentConnections {
			slog.Warn("rejecting agent registration: max agent connections reached",
				"agent", name, "online", online, "max", h.maxAgentConnections)
			return nil, nil, ErrMaxAgentConnections
		}
	}

	if exists {
		slog.Warn("replacing existing agent connection", "agent", name)
		prev = existing
	}

	h.agents[name] = agent
	slog.Info("agent registered", "agent", name, "profiles", len(params.Profiles))
	return agent, prev, nil
}

// unregister undoes a register whose registration was refused afterwards: if
// agent still owns the name slot it puts prev back (or frees the slot when
// prev is nil) and marks agent offline. prev's connection was never closed,
// so a restored entry keeps serving. The caller closes agent's connection.
func (h *Hub) unregister(name string, agent, prev *ConnectedAgent) {
	h.mu.Lock()
	if cur, ok := h.agents[name]; ok && cur == agent {
		if prev != nil {
			h.agents[name] = prev
		} else {
			delete(h.agents, name)
		}
	}
	h.mu.Unlock()
	agent.SetStatus(StatusOffline)
	slog.Info("agent registration undone", "agent", name, "restored_previous", prev != nil)
}

// MarkOffline sets an agent's status to offline without removing it.
// The reaper will clean it up after the TTL expires.
func (h *Hub) MarkOffline(name string) {
	h.mu.RLock()
	agent, ok := h.agents[name]
	h.mu.RUnlock()

	if ok {
		agent.SetStatus(StatusOffline)
		slog.Info("agent marked offline", "agent", name)
	}
}

// markOfflineIfCurrent sets the agent offline only if the given pointer still
// owns the name slot. This prevents a stale connection goroutine from marking
// a replacement agent offline after re-registration.
func (h *Hub) markOfflineIfCurrent(name string, expected *ConnectedAgent) {
	h.mu.RLock()
	current, ok := h.agents[name]
	h.mu.RUnlock()

	if ok && current == expected {
		expected.SetStatus(StatusOffline)
		if conn := expected.Conn(); conn != nil {
			conn.Close(websocket.StatusGoingAway, "liveness check failed")
		}
		slog.Info("agent marked offline", "agent", name)
	}
}

// Get returns an agent by name.
func (h *Hub) Get(name string) (*ConnectedAgent, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	agent, ok := h.agents[name]
	return agent, ok
}

// AgentInfo is a snapshot of an agent's state for the REST API.
type AgentInfo struct {
	Name       string                 `json:"name"`
	Profiles   map[string]ProfileInfo `json:"profiles"`
	Status     AgentStatus            `json:"status"`
	LastSeen   time.Time              `json:"last_seen"`
	Version    string                 `json:"version"`
	CommitTime string                 `json:"commit_time"`
	Hostname   string                 `json:"hostname"`
	OS         string                 `json:"os"`
	Arch       string                 `json:"arch"`
}

// List returns a snapshot of all registered agents.
func (h *Hub) List() []AgentInfo {
	h.mu.RLock()
	defer h.mu.RUnlock()

	list := make([]AgentInfo, 0, len(h.agents))
	for _, agent := range h.agents {
		meta := agent.Meta()
		list = append(list, AgentInfo{
			Name:       agent.Name,
			Profiles:   agent.Profiles,
			Status:     agent.Status(),
			LastSeen:   agent.LastSeen(),
			Version:    meta.Version,
			CommitTime: meta.CommitTime,
			Hostname:   meta.Hostname,
			OS:         meta.OS,
			Arch:       meta.Arch,
		})
	}
	return list
}

// CallError is returned by Call when the agent returns a JSON-RPC error.
type CallError struct {
	RPCError *RPCError
}

func (e *CallError) Error() string {
	return e.RPCError.Message
}

// Call sends a JSON-RPC request to the agent and waits for the response.
// It returns the raw result JSON on success, or a *CallError on RPC error.
func (h *Hub) Call(ctx context.Context, agent *ConnectedAgent, method string, params any) (json.RawMessage, error) {
	if agent.Status() != StatusOnline {
		return nil, fmt.Errorf("agent offline")
	}

	id := "req-" + uuid.NewString()
	req, err := NewRequest(id, method, params)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	// Register pending response channel.
	respCh := make(chan *Response, 1)
	agent.mu.Lock()
	agent.pending[id] = respCh
	agent.mu.Unlock()

	// Clean up on exit.
	defer func() {
		agent.mu.Lock()
		delete(agent.pending, id)
		agent.mu.Unlock()
	}()

	// The write is detached from ctx's cancellation (writeAgentConn, ticket
	// 871): a caller that gives up mid-write must not close the agent's shared
	// connection. ctx still bounds how long this call waits, for the write and
	// for the response below. If ctx ends while the write is queued or in
	// progress, Call returns ctx.Err() but the detached write may still deliver
	// the request, and the agent may run it (createSession, destroySession,
	// writeConfig, ...) although the caller saw a cancel or timeout. Only a ctx
	// already done on entry guarantees nothing is sent.
	err = h.writeAgentConn(ctx, agent, websocket.MessageText, data)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// The caller left. The connection is fine, but the request may
			// still have been delivered.
			return nil, ctxErr
		}
		// Do not increment consecutiveRPCFailures here. A write failure means
		// the WebSocket connection itself is broken; HandleAgentConnection's read
		// loop will detect the error, exit, and call markOfflineIfCurrent to
		// handle offline detection through the normal heartbeat/connection path.
		return nil, fmt.Errorf("write request: %w", err)
	}

	select {
	case <-ctx.Done():
		callErr := ctx.Err()
		if errors.Is(callErr, context.DeadlineExceeded) {
			if n := agent.incRPCFailures(); n >= maxConsecutiveRPCFailures {
				slog.Warn("agent demoted: too many consecutive RPC timeouts",
					"agent", agent.Name,
					"consecutive_failures", n,
				)
				h.markOfflineIfCurrent(agent.Name, agent)
			}
		}
		return nil, callErr
	case resp := <-respCh:
		if resp.Error != nil {
			return nil, &CallError{RPCError: resp.Error}
		}
		agent.resetRPCFailures()
		return resp.Result, nil
	}
}

// HandleAgentConnection processes messages from a connected agent.
// It blocks until the connection is closed or an error occurs.
// Text frames are dispatched as JSON-RPC responses; binary frames are decoded
// as terminal relay frames and delivered to the registered session channel.
func (h *Hub) HandleAgentConnection(ctx context.Context, agent *ConnectedAgent) {
	agent.Conn().SetReadLimit(AgentMaxMessageSize)

	go h.heartbeatLoop(ctx, agent)
	go h.wsKeepaliveLoop(ctx, agent)

	for {
		msgType, data, err := agent.Conn().Read(ctx)
		if err != nil {
			slog.Info("agent connection closed", "agent", agent.Name, "error", err)
			agent.CloseTerminalChannels()
			h.markOfflineIfCurrent(agent.Name, agent)
			return
		}

		// Frames can still arrive after markOfflineIfCurrent sets the status
		// but before the close lands. They are still dispatched (so in-flight
		// RPC replies are delivered), but must not refresh LastSeen.
		agent.TouchIfOnline()

		switch msgType {
		case websocket.MessageBinary:
			if len(data) < sharedrelay.TerminalFrameHeaderLen {
				slog.Warn("binary frame too short from agent", "agent", agent.Name, "len", len(data))
				continue
			}
			switch data[0] {
			case sharedrelay.FrameTypeTerminal:
				sessionID, payload, err := DecodeTerminalFrame(data)
				if err != nil {
					slog.Warn("invalid terminal frame from agent", "agent", agent.Name, "error", err)
					continue
				}
				if !agent.DeliverTerminalFrame(sessionID, payload) {
					slog.Debug("no relay registered for session", "agent", agent.Name, "session_id", sessionID)
				}
			case sharedrelay.FrameTypeRelayEnd:
				sessionID, err := DecodeRelayEndFrame(data)
				if err != nil {
					slog.Warn("invalid relay-end frame from agent", "agent", agent.Name, "error", err)
					continue
				}
				slog.Debug("relay ended for session", "agent", agent.Name, "session_id", sessionID)
				agent.CloseTerminalChannel(sessionID)
			default:
				slog.Debug("unknown binary frame type from agent", "agent", agent.Name, "type", fmt.Sprintf("0x%02x", data[0]))
			}

		case websocket.MessageText:
			// Message size is never a reason to close the connection or mark
			// the agent offline (issue #685); the only size bound is the
			// AgentMaxMessageSize read backstop applied above.
			var msg Response
			if err := json.Unmarshal(data, &msg); err != nil {
				slog.Warn("invalid message from agent", "agent", agent.Name, "error", err)
				continue
			}

			// Route responses to pending request channels.
			if msg.ID != "" {
				agent.mu.Lock()
				if ch, ok := agent.pending[msg.ID]; ok {
					ch <- &msg
					delete(agent.pending, msg.ID)
				}
				agent.mu.Unlock()
			}
		}
	}
}

// heartbeatLoop sends periodic ping requests to the agent.
func (h *Hub) heartbeatLoop(ctx context.Context, agent *ConnectedAgent) {
	ticker := time.NewTicker(h.heartbeatInterval)
	defer ticker.Stop()

	pingID := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pingID++
			id := fmt.Sprintf("ping-%d", pingID)

			req, err := NewRequest(id, "ping", nil)
			if err != nil {
				slog.Warn("failed to create ping request", "agent", agent.Name, "error", err)
				continue
			}

			data, err := json.Marshal(req)
			if err != nil {
				continue
			}

			// Set up response channel.
			respCh := make(chan *Response, 1)
			agent.mu.Lock()
			agent.pending[id] = respCh
			agent.mu.Unlock()

			writeCtx, writeCancel := context.WithTimeout(ctx, h.heartbeatTimeout)
			err = agent.Conn().Write(writeCtx, websocket.MessageText, data)
			writeCancel()
			if err != nil {
				slog.Warn("failed to send ping", "agent", agent.Name, "error", err)
				agent.mu.Lock()
				delete(agent.pending, id)
				agent.mu.Unlock()
				h.markOfflineIfCurrent(agent.Name, agent)
				return
			}

			// Wait for pong response.
			select {
			case <-ctx.Done():
				agent.mu.Lock()
				delete(agent.pending, id)
				agent.mu.Unlock()
				return
			case <-time.After(h.heartbeatTimeout):
				slog.Warn("heartbeat timeout", "agent", agent.Name)
				agent.mu.Lock()
				delete(agent.pending, id)
				agent.mu.Unlock()
				h.markOfflineIfCurrent(agent.Name, agent)
				return
			case <-respCh:
				// Pong received, agent is alive.
			}
		}
	}
}

// wsKeepaliveLoop sends periodic protocol-level WebSocket pings (RFC 6455 opcode
// 0x9) on the agent connection to prevent NAT/firewall devices from silently
// dropping idle TCP connections between application-level heartbeats. A zero
// keepaliveInterval disables the loop. A pong not received within
// keepalivePingTimeout marks the agent offline.
//
// Ping requires that Read is being called concurrently on the connection so that
// pong frames can be received — this is satisfied by HandleAgentConnection's read
// loop running in the same goroutine scope.
func (h *Hub) wsKeepaliveLoop(ctx context.Context, agent *ConnectedAgent) {
	if h.keepaliveInterval <= 0 {
		return
	}
	ticker := time.NewTicker(h.keepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(ctx, h.keepalivePingTimeout)
			err := agent.Conn().Ping(pingCtx)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				slog.Warn("ws keepalive ping failed", "agent", agent.Name, "error", err)
				h.markOfflineIfCurrent(agent.Name, agent)
				return
			}
			if h.onKeepalivePing != nil {
				h.onKeepalivePing(agent.Name)
			}
		}
	}
}

// reaper periodically removes agents that have been offline longer than the TTL.
func (h *Hub) reaper(ctx context.Context) {
	defer close(h.done)

	ticker := time.NewTicker(h.agentTTL / 2)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.mu.Lock()
			now := time.Now()
			var staleConns []*websocket.Conn
			for name, agent := range h.agents {
				if agent.Status() == StatusOffline && now.Sub(agent.LastSeen()) > h.agentTTL {
					slog.Info("reaping stale agent", "agent", name, "last_seen", agent.LastSeen())
					if conn := agent.Conn(); conn != nil {
						staleConns = append(staleConns, conn)
					}
					delete(h.agents, name)
				}
			}
			h.mu.Unlock()

			// Close connections outside the lock: Close can block for the
			// duration of the close handshake (up to several seconds), and
			// must not stall other hub map operations while reaping.
			for _, conn := range staleConns {
				conn.Close(websocket.StatusGoingAway, "reaped: stale agent")
			}
		}
	}
}

// OpenTerminalRelay registers a relay channel for the given session on the
// named agent. It returns a receive-only channel that delivers PTY output
// frames (already decoded payloads) and a cleanup function that must be
// called when the session ends.
//
// Returns an error if the agent is not found or is offline.
func (h *Hub) OpenTerminalRelay(ctx context.Context, agentName string, sessionID uuid.UUID) (<-chan []byte, func(), error) {
	h.mu.RLock()
	agent, ok := h.agents[agentName]
	h.mu.RUnlock()

	if !ok {
		return nil, nil, fmt.Errorf("agent not found: %s", agentName)
	}
	if agent.Status() != StatusOnline {
		return nil, nil, fmt.Errorf("agent offline: %s", agentName)
	}

	ch, cleanup := agent.RegisterTerminalRelay(sessionID)
	return ch, cleanup, nil
}

// WriteTerminalFrame encodes payload as a terminal relay binary frame for
// sessionID and writes it to the named agent's WebSocket connection.
//
// Concurrent write safety: coder/websocket serializes concurrent Write calls
// internally via its own mutex, so no additional per-agent write mutex is
// required here. heartbeatLoop also writes to the same connection; both callers
// rely on coder/websocket's internal serialization to avoid interleaving.
//
// Returns an error if the agent is not found, offline, or the write fails.
func (h *Hub) WriteTerminalFrame(ctx context.Context, agentName string, sessionID uuid.UUID, payload []byte) error {
	h.mu.RLock()
	agent, ok := h.agents[agentName]
	h.mu.RUnlock()

	if !ok {
		return fmt.Errorf("agent not found: %s", agentName)
	}
	if agent.Status() != StatusOnline {
		return fmt.Errorf("agent offline: %s", agentName)
	}

	frame := EncodeTerminalFrame(sessionID, payload)
	return h.writeAgentConn(ctx, agent, websocket.MessageBinary, frame)
}

// writeAgentConn writes one message to agent's shared WebSocket on behalf of a
// caller (an RPC caller or a browser's terminal relay).
//
// The write must not inherit the caller's cancellation (ticket 871).
// coder/websocket closes the WHOLE connection when the ctx passed to Write
// ends while the frame is being written, and this connection is shared by
// every caller, the heartbeat and all terminal relays for the agent. A browser
// closing its tab or a REST client disconnecting mid-write would otherwise
// knock the agent offline for everyone. So:
//
//   - a caller whose ctx is already done sends nothing;
//   - the write runs with context.WithoutCancel(ctx) (values kept,
//     cancellation and deadline dropped), bounded by heartbeatTimeout so a
//     write to a stalled agent still ends (closing a connection that is dead
//     anyway);
//   - the write runs in its own goroutine, so a caller whose ctx ends while
//     the write is queued or in progress returns ctx.Err() at once and the
//     write finishes (or times out) in the background. A detached write
//     outlives its caller by at most heartbeatTimeout.
//
// A ctx.Err() return therefore does not mean nothing was sent: the background
// write may still deliver data, and the agent may act on it (for an RPC, run
// the request). Only a ctx already done on entry guarantees nothing is sent.
func (h *Hub) writeAgentConn(ctx context.Context, agent *ConnectedAgent, typ websocket.MessageType, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn := agent.Conn()
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.heartbeatTimeout)
	errCh := make(chan error, 1)
	go func() {
		defer cancel()
		errCh <- conn.Write(writeCtx, typ, data)
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
