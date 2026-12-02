package hub

import (
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/redact"
)

// AgentStatus represents the connection status of an agent.
type AgentStatus string

const (
	StatusOnline  AgentStatus = "online"
	StatusOffline AgentStatus = "offline"
)

// terminalChannelBufSize is the buffer size for per-session terminal relay channels.
// 256 entries absorbs larger PTY output bursts (e.g. cat of a large file) without
// dropping frames or blocking the read loop.
const terminalChannelBufSize = 256

// ConnectedAgent represents a registered agentd instance.
// All mutable fields (Status, LastSeen, conn, pending) are protected by mu.
// terminalChannels and terminalMu are independent to avoid lock ordering issues.
type ConnectedAgent struct {
	Name       string                 `json:"name"`
	Profiles   map[string]ProfileInfo `json:"profiles"`
	TtydConfig TtydInfo               `json:"ttyd"`

	mu                     sync.Mutex
	status                 AgentStatus
	lastSeen               time.Time
	conn                   *websocket.Conn
	pending                map[string]chan *Response
	consecutiveRPCFailures int
	meta                   AgentMeta
	configPath             string
	configReport           map[string]any // already redacted; nil if none reported
	// writtenConfig is the redacted view of the config agentd last wrote to
	// disk via writeConfig/revertConfig since this registration. It differs
	// from configReport (the running config) until agentd restarts.
	writtenConfig map[string]any
	// baselineStale is set when a write/revert had an unknown outcome, so the
	// hub no longer knows what is on disk.
	baselineStale bool

	terminalMu       sync.Mutex
	terminalChannels map[uuid.UUID]*terminalRelay
}

// terminalRelay is one registered relay channel. The close-once guard makes
// closing idempotent across all closers (the registration's cleanup func,
// CloseTerminalChannel, and CloseTerminalChannels), so a relay that the hub
// tore down on disconnect can still be cleaned up by its owner without a
// double-close panic.
//
// Invariant: relay channels are only ever closed while holding terminalMu,
// and DeliverTerminalFrame performs its (non-blocking) send while holding
// terminalMu, so a send can never race a close and panic.
type terminalRelay struct {
	ch        chan []byte
	closeOnce sync.Once
}

func (r *terminalRelay) close() {
	r.closeOnce.Do(func() { close(r.ch) })
}

// MaxConfigReportBytes caps the agent-reported config accepted at
// registration. Larger reports are ignored (registration still succeeds).
const MaxConfigReportBytes = 256 * 1024

// AgentMeta is build/host metadata reported by agentd at registration.
type AgentMeta struct {
	Version  string `json:"version"`
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
}

// ConfigReport is a redacted snapshot of an agent's effective config.
type ConfigReport struct {
	Meta   AgentMeta
	Path   string
	Config map[string]any // nil if the agent never reported config
}

// Config returns the agent's reported metadata and redacted config.
func (a *ConnectedAgent) Config() ConfigReport {
	a.mu.Lock()
	defer a.mu.Unlock()
	return ConfigReport{Meta: a.meta, Path: a.configPath, Config: a.configReport}
}

// ConfigBaseline returns the redacted view of the config currently on disk as
// far as the hub knows: the last written config if a write or revert happened
// since registration, otherwise the reported running config. Used as the "old"
// side of config-change audit diffs. stale is true when an earlier change had
// an unknown outcome, so the baseline may not match the file on disk.
func (a *ConnectedAgent) ConfigBaseline() (cfg map[string]any, stale bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.writtenConfig != nil {
		return a.writtenConfig, a.baselineStale
	}
	return a.configReport, a.baselineStale
}

// MarkConfigBaselineStale records that a config change had an unknown outcome
// (timeout or transport failure): agentd may or may not have applied it.
func (a *ConnectedAgent) MarkConfigBaselineStale() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.baselineStale = true
}

// SetWrittenConfig records the redacted view of a config agentd just wrote.
// The value is redacted again here so raw secrets can never be retained.
func (a *ConnectedAgent) SetWrittenConfig(cfg map[string]any) {
	red, _ := redact.Tree(cfg).(map[string]any)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.writtenConfig = red
	a.baselineStale = false
}

// Meta returns the agent's reported metadata.
func (a *ConnectedAgent) Meta() AgentMeta {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.meta
}

// setReport stores metadata and redacts + stores the config report. The raw
// config is never retained or logged. Oversized or malformed config is dropped.
func (a *ConnectedAgent) setReport(params *RegisterParams) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.meta = AgentMeta{Version: redact.String(params.Version), Hostname: redact.String(params.Hostname), OS: redact.String(params.OS), Arch: redact.String(params.Arch)}
	a.configPath = redact.String(params.ConfigPath)
	a.configReport = nil
	if len(params.Config) == 0 {
		return
	}
	if len(params.Config) > MaxConfigReportBytes {
		slog.Warn("ignoring oversized agent config report", "agent", a.Name, "bytes", len(params.Config))
		return
	}
	var tree map[string]any
	if err := json.Unmarshal(params.Config, &tree); err != nil || tree == nil {
		slog.Warn("ignoring malformed agent config report", "agent", a.Name)
		return
	}
	a.configReport, _ = redact.Tree(tree).(map[string]any)
}

// NewConnectedAgent creates a new agent entry.
func NewConnectedAgent(name string, conn *websocket.Conn, params *RegisterParams) *ConnectedAgent {
	a := &ConnectedAgent{
		Name:             name,
		Profiles:         params.Profiles,
		status:           StatusOnline,
		TtydConfig:       params.Ttyd,
		lastSeen:         time.Now(),
		conn:             conn,
		pending:          make(map[string]chan *Response),
		terminalChannels: make(map[uuid.UUID]*terminalRelay),
	}
	a.setReport(params)
	return a
}

// Conn returns the agent's WebSocket connection.
func (a *ConnectedAgent) Conn() *websocket.Conn {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.conn
}

// Status returns the agent's current status.
func (a *ConnectedAgent) Status() AgentStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status
}

// LastSeen returns the agent's last-seen timestamp.
func (a *ConnectedAgent) LastSeen() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastSeen
}

// SetStatus sets the agent's status.
func (a *ConnectedAgent) SetStatus(s AgentStatus) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.status = s
}

// incRPCFailures increments the consecutive RPC failure counter and returns the new value.
func (a *ConnectedAgent) incRPCFailures() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.consecutiveRPCFailures++
	return a.consecutiveRPCFailures
}

// resetRPCFailures resets the consecutive RPC failure counter to zero.
func (a *ConnectedAgent) resetRPCFailures() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.consecutiveRPCFailures = 0
}

// Touch updates the agent's last-seen timestamp.
func (a *ConnectedAgent) Touch() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastSeen = time.Now()
}

// RegisterTerminalRelay creates a buffered channel for terminal frames for the
// given session. Returns the receive channel and a cleanup function that
// removes the registration and closes the channel. Calling the cleanup
// function more than once is safe.
func (a *ConnectedAgent) RegisterTerminalRelay(sessionID uuid.UUID) (<-chan []byte, func()) {
	relay := &terminalRelay{ch: make(chan []byte, terminalChannelBufSize)}

	a.terminalMu.Lock()
	a.terminalChannels[sessionID] = relay
	a.terminalMu.Unlock()

	cleanup := func() {
		a.terminalMu.Lock()
		defer a.terminalMu.Unlock()
		// Only delete if the map still points to OUR relay.
		if a.terminalChannels[sessionID] == relay {
			delete(a.terminalChannels, sessionID)
		}
		// Close under terminalMu (see terminalRelay invariant) so it cannot
		// race a concurrent DeliverTerminalFrame send. Idempotent: safe even
		// if CloseTerminalChannel(s) already closed it.
		relay.close()
	}
	return relay.ch, cleanup
}

// DeliverTerminalFrame routes a decoded frame payload to the channel registered
// for sessionID. Returns false if no relay is registered for that session, or
// if the relay's buffer is full and the frame was dropped.
//
// The lookup, payload copy, and non-blocking send all happen while holding
// terminalMu. Channels are only closed while holding terminalMu, so the send
// can never race a close. The send is non-blocking (select/default), so
// holding the lock across it cannot stall other terminalMu users.
func (a *ConnectedAgent) DeliverTerminalFrame(sessionID uuid.UUID, payload []byte) bool {
	a.terminalMu.Lock()
	defer a.terminalMu.Unlock()

	relay, ok := a.terminalChannels[sessionID]
	if !ok {
		return false
	}

	// Copy payload so the caller's buffer can be reused.
	buf := make([]byte, len(payload))
	copy(buf, payload)

	select {
	case relay.ch <- buf:
		return true
	default:
		// Channel full — drop the frame rather than blocking the read loop.
		slog.Warn("terminal relay channel full, dropping frame",
			"session_id", sessionID,
			"payload_len", len(payload),
		)
		return false
	}
}

// CloseTerminalChannel closes the relay channel for a single session and removes
// it from the map. Safe to call when no relay is registered for the session.
// The close happens under terminalMu (see terminalRelay invariant).
func (a *ConnectedAgent) CloseTerminalChannel(sessionID uuid.UUID) {
	a.terminalMu.Lock()
	defer a.terminalMu.Unlock()
	if relay, ok := a.terminalChannels[sessionID]; ok {
		relay.close()
		delete(a.terminalChannels, sessionID)
	}
}

// CloseTerminalChannels closes all terminal relay channels and clears the map.
// This unblocks any relay goroutines waiting on the channels, causing them to
// see ok=false and clean up. Closes happen under terminalMu (see terminalRelay
// invariant).
func (a *ConnectedAgent) CloseTerminalChannels() {
	a.terminalMu.Lock()
	defer a.terminalMu.Unlock()

	for id, relay := range a.terminalChannels {
		relay.close()
		delete(a.terminalChannels, id)
	}
}
