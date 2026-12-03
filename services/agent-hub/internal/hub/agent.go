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

// ptySizeFrame is the first byte of a server->client ttyd frame carrying the
// PTY's current size as JSON {"columns":C,"rows":R}. It mirrors agentd's PTY
// size frame (services/agents/internal/pty). agentd sends it when its relay's
// terminal connection opens and whenever a resize changes the PTY size (#834).
const ptySizeFrame = '3'

// maxSizeFrameBytes bounds a cacheable size frame. A real one is ~30 bytes;
// anything larger is still delivered but never cached.
const maxSizeFrameBytes = 64

// maxCachedSizeFrames caps how many sessions' size frames are cached per agent.
const maxCachedSizeFrames = 1024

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
	configYAML    string // already redacted; "" if none
	configSource  string // ConfigSourceFile, ConfigSourceParsed or ""

	terminalMu       sync.Mutex
	terminalChannels map[uuid.UUID]relaySet // every browser relay open on each session
	// sizeFrames caches each session's latest PTY size frame (#834). All
	// browsers on a session share one agentd relay, so a browser joining a
	// running relay never sees agentd's connect-time size frame, and on a
	// fresh relay that frame can arrive before the browser's relay is
	// registered. RegisterTerminalRelay replays the cached frame first.
	// Protected by terminalMu; lazily allocated.
	sizeFrames map[uuid.UUID][]byte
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

// relaySet is the set of browser relays open on one session. agentd sends a
// session's output once, over a single relay per session, and the hub fans
// each frame out to every browser in the set (#806).
type relaySet map[*terminalRelay]struct{}

// MaxConfigReportBytes caps the agent-reported config accepted at
// registration. Larger reports are ignored (registration still succeeds).
const MaxConfigReportBytes = 256 * 1024

// AgentMeta is build/host metadata reported by agentd at registration.
type AgentMeta struct {
	Version string `json:"version"`
	// CommitTime is the UTC RFC 3339 commit time of the agentd build, or ""
	// when the agentd predates it or sent no valid time (#809).
	CommitTime string `json:"commit_time"`
	Hostname   string `json:"hostname"`
	OS         string `json:"os"`
	Arch       string `json:"arch"`
}

// Config YAML sources reported in ConfigReport.Source.
const (
	// ConfigSourceFile: the config file as written (comments, key order).
	ConfigSourceFile = "file"
	// ConfigSourceParsed: the parsed config rendered as YAML, for agentd
	// versions that do not report the file.
	ConfigSourceParsed = "parsed"
)

// ConfigReport is a redacted snapshot of an agent's effective config.
type ConfigReport struct {
	Meta   AgentMeta
	Path   string
	Config map[string]any // nil if the agent never reported config
	YAML   string         // redacted YAML; "" if unavailable
	Source string         // ConfigSourceFile, ConfigSourceParsed or ""
}

// Config returns the agent's reported metadata and redacted config.
func (a *ConnectedAgent) Config() ConfigReport {
	a.mu.Lock()
	defer a.mu.Unlock()
	return ConfigReport{Meta: a.meta, Path: a.configPath, Config: a.configReport, YAML: a.configYAML, Source: a.configSource}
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
	a.meta = AgentMeta{Version: redact.String(params.Version), CommitTime: NormalizeCommitTime(params.CommitTime), Hostname: redact.String(params.Hostname), OS: redact.String(params.OS), Arch: redact.String(params.Arch)}
	a.configPath = redact.String(params.ConfigPath)
	a.configReport = redactConfigJSON(a.Name, params.Config)
	a.configYAML, a.configSource = "", ""
	if y := redactConfigYAML(a.Name, params.ConfigYAML); y != "" {
		a.configYAML, a.configSource = y, ConfigSourceFile
	} else if a.configReport != nil {
		if y, err := redact.MarshalYAML(a.configReport); err == nil {
			a.configYAML, a.configSource = y, ConfigSourceParsed
		}
	}
}

// redactConfigJSON parses and redacts the JSON config report. Oversized or
// malformed reports are dropped (nil).
func redactConfigJSON(agent string, raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	if len(raw) > MaxConfigReportBytes {
		slog.Warn("ignoring oversized agent config report", "agent", agent, "bytes", len(raw))
		return nil
	}
	var tree map[string]any
	if err := json.Unmarshal(raw, &tree); err != nil || tree == nil {
		slog.Warn("ignoring malformed agent config report", "agent", agent)
		return nil
	}
	out, _ := redact.Tree(tree).(map[string]any)
	return out
}

// redactConfigYAML re-redacts the agent-reported config file. Oversized or
// invalid YAML is dropped (""). Neither the content nor the parser error is
// logged.
func redactConfigYAML(agent, src string) string {
	if src == "" {
		return ""
	}
	if len(src) > MaxConfigReportBytes {
		slog.Warn("ignoring oversized agent config yaml", "agent", agent, "bytes", len(src))
		return ""
	}
	out, err := redact.YAML(src)
	if err != nil {
		slog.Warn("ignoring invalid agent config yaml", "agent", agent, "bytes", len(src))
		return ""
	}
	return out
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
		terminalChannels: make(map[uuid.UUID]relaySet),
		sizeFrames:       make(map[uuid.UUID][]byte),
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

// TouchIfOnline updates the last-seen timestamp unless the agent is offline.
// The check and the update share one lock, so a frame read in the window
// between markOfflineIfCurrent setting the status and closing the connection
// cannot refresh an offline agent. An offline ConnectedAgent never comes back
// online: a reconnect registers a new one.
func (a *ConnectedAgent) TouchIfOnline() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.status != StatusOffline {
		a.lastSeen = time.Now()
	}
}

// RegisterTerminalRelay creates a buffered channel for terminal frames for the
// given session, alongside any other browser already open on it. Returns the
// receive channel and a cleanup function that removes this registration only
// and closes its channel. Calling the cleanup function more than once is safe.
//
// If a PTY size frame is cached for the session, it is queued on the new
// channel before the relay joins the set (under terminalMu), so it is the
// first frame this browser receives.
func (a *ConnectedAgent) RegisterTerminalRelay(sessionID uuid.UUID) (<-chan []byte, func()) {
	relay := &terminalRelay{ch: make(chan []byte, terminalChannelBufSize)}

	a.terminalMu.Lock()
	if frame, ok := a.sizeFrames[sessionID]; ok {
		// The channel is new and empty, so this cannot block; select keeps
		// it non-blocking regardless. Receivers only read the shared slice.
		select {
		case relay.ch <- frame:
		default:
		}
	}
	set := a.terminalChannels[sessionID]
	if set == nil {
		set = relaySet{}
		a.terminalChannels[sessionID] = set
	}
	set[relay] = struct{}{}
	a.terminalMu.Unlock()

	cleanup := func() {
		a.terminalMu.Lock()
		defer a.terminalMu.Unlock()
		// Remove only OUR relay; other browsers on the session stay. The set
		// may already be gone or replaced if CloseTerminalChannel(s) ran.
		if set, ok := a.terminalChannels[sessionID]; ok {
			delete(set, relay)
			if len(set) == 0 {
				delete(a.terminalChannels, sessionID)
			}
		}
		// Close under terminalMu (see terminalRelay invariant) so it cannot
		// race a concurrent DeliverTerminalFrame send. Idempotent: safe even
		// if CloseTerminalChannel(s) already closed it.
		relay.close()
	}
	return relay.ch, cleanup
}

// DeliverTerminalFrame routes a decoded frame payload to every browser relay
// registered for sessionID. Returns false if no relay is registered for that
// session, or if every relay's buffer was full and the frame was dropped. A
// full buffer drops the frame for that browser only.
//
// The lookup, payload copy, and non-blocking sends all happen while holding
// terminalMu. Channels are only closed while holding terminalMu, so a send
// can never race a close. The sends are non-blocking (select/default), so
// holding the lock across them cannot stall other terminalMu users. Drops
// are logged once per frame, after the lock is released.
//
// A PTY size frame is cached for the session (see sizeFrames) even when no
// relay is registered, so a browser that registers later still gets it.
func (a *ConnectedAgent) DeliverTerminalFrame(sessionID uuid.UUID, payload []byte) bool {
	a.terminalMu.Lock()
	var buf []byte
	if len(payload) > 0 && payload[0] == ptySizeFrame && len(payload) <= maxSizeFrameBytes {
		buf = make([]byte, len(payload))
		copy(buf, payload)
		a.cacheSizeFrameLocked(sessionID, buf)
	}

	set := a.terminalChannels[sessionID]
	if len(set) == 0 {
		a.terminalMu.Unlock()
		return false
	}

	// Copy payload so the caller's buffer can be reused. Receivers only read
	// it, so every relay (and the size-frame cache) can share the one copy.
	if buf == nil {
		buf = make([]byte, len(payload))
		copy(buf, payload)
	}

	delivered, dropped := false, 0
	for relay := range set {
		select {
		case relay.ch <- buf:
			delivered = true
		default:
			// Channel full — drop the frame for this browser rather than
			// blocking the read loop.
			dropped++
		}
	}
	browsers := len(set)
	a.terminalMu.Unlock()

	if dropped > 0 {
		slog.Warn("terminal relay channel full, dropping frame",
			"session_id", sessionID,
			"payload_len", len(payload),
			"dropped_for", dropped,
			"browsers", browsers,
		)
	}
	return delivered
}

// cacheSizeFrameLocked stores frame as sessionID's latest PTY size frame.
// When the cache is full and sessionID is new, one other entry is evicted,
// preferring a session with no registered relay so a live session keeps its
// size; an arbitrary entry goes only if every cached session has a relay.
// The O(n) scan runs only on insert-when-full, never on updates.
// The caller must hold terminalMu and must not mutate frame.
func (a *ConnectedAgent) cacheSizeFrameLocked(sessionID uuid.UUID, frame []byte) {
	if a.sizeFrames == nil {
		a.sizeFrames = make(map[uuid.UUID][]byte)
	}
	if _, ok := a.sizeFrames[sessionID]; !ok && len(a.sizeFrames) >= maxCachedSizeFrames {
		a.evictSizeFrameLocked()
	}
	a.sizeFrames[sessionID] = frame
}

// evictSizeFrameLocked removes one cached size frame, preferring a session
// with no registered relay. The caller must hold terminalMu.
func (a *ConnectedAgent) evictSizeFrameLocked() {
	var fallback uuid.UUID
	haveFallback := false
	for id := range a.sizeFrames {
		if len(a.terminalChannels[id]) == 0 {
			delete(a.sizeFrames, id)
			return
		}
		if !haveFallback {
			fallback, haveFallback = id, true
		}
	}
	if haveFallback {
		delete(a.sizeFrames, fallback)
	}
}

// HasTerminalRelay reports whether a browser has sessionID's terminal open on
// the relay path.
func (a *ConnectedAgent) HasTerminalRelay(sessionID uuid.UUID) bool {
	return a.TerminalRelayCount(sessionID) > 0
}

// TerminalRelayCount returns how many browsers have sessionID's terminal open
// on the relay path.
func (a *ConnectedAgent) TerminalRelayCount(sessionID uuid.UUID) int {
	a.terminalMu.Lock()
	defer a.terminalMu.Unlock()
	return len(a.terminalChannels[sessionID])
}

// CloseTerminalChannel closes every browser relay channel for a single session
// and removes the session from the map. Safe to call when no relay is
// registered for the session. The closes happen under terminalMu (see
// terminalRelay invariant).
//
// The session's cached PTY size frame is deliberately kept: the end of an old
// agentd relay can race the size frame of the new relay that replaces it, and
// clearing here could discard the fresh one.
func (a *ConnectedAgent) CloseTerminalChannel(sessionID uuid.UUID) {
	a.terminalMu.Lock()
	defer a.terminalMu.Unlock()
	for relay := range a.terminalChannels[sessionID] {
		relay.close()
	}
	delete(a.terminalChannels, sessionID)
}

// CloseTerminalChannels closes all terminal relay channels and clears the map.
// This unblocks any relay goroutines waiting on the channels, causing them to
// see ok=false and clean up. Closes happen under terminalMu (see terminalRelay
// invariant). It also drops every cached PTY size frame (agent disconnect).
func (a *ConnectedAgent) CloseTerminalChannels() {
	a.terminalMu.Lock()
	defer a.terminalMu.Unlock()

	a.sizeFrames = nil

	for id, set := range a.terminalChannels {
		for relay := range set {
			relay.close()
		}
		delete(a.terminalChannels, id)
	}
}
