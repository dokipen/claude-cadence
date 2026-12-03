package rest

// Agent-to-agent discovery and messaging (issue #723).
//
//   GET  /api/v1/agent-sessions?project=&ticket=&state=
//   POST /api/v1/sessions/{id}/messages   {"text": "...", "from"?: "..."}
//        X-Agent-Session-Token: <the sender's session token>
//
// Discovery fans out listSessions to every online agent (shared and briefly
// cached, see sessionDirectory) and flattens the result into one list
// annotated with the project and ticket each session is working on.
// Messaging locates the target session through a session-to-agent index,
// falling back to the same fan-out, and types a framed, sanitized line into
// its PTY via sendInput, followed by a separate "\r" to submit it.
//
// The sender is not self-reported (issue #739). agentd gives every session a
// token ("<session-id>.<base64url(agent-name)>.<secret>") through its token
// socket, only to processes inside that session (#788). The hub takes the sender's session id and issuing
// agent from the token and asks that agent, by name, to verify the token's
// hash (verifySessionToken RPC) before delivering. No other agent is ever
// asked, so an agent that merely claims to host the sender cannot vouch for
// it. The optional body "from" must match the token's session.

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"
)

const (
	// MaxAgentMessageTextSize caps the decoded message text (bytes).
	MaxAgentMessageTextSize = 4096

	// maxAgentMessageBodySize caps the raw request body. It leaves room for
	// JSON escaping of a maximum-size text (\u00XX is 6 bytes per input byte)
	// while staying far below the generic REST body limit.
	maxAgentMessageBodySize = 32 << 10

	// sessionTokenHeader carries the sender's session token.
	sessionTokenHeader = "X-Agent-Session-Token"

	// maxSessionTokenLen bounds the token header: a 128-byte session id, a
	// 128-byte agent name (172 bytes of base64url), a 43-byte secret and two
	// dots, with room to spare.
	maxSessionTokenLen = 384

	// maxAgentNameLen bounds the agent name carried in a token.
	maxAgentNameLen = 128

	// messageLimiterMaxEntries bounds each per-key limiter map.
	messageLimiterMaxEntries = 1024

	// sessionStateRunning is the agentd state a session must be in to
	// receive messages.
	sessionStateRunning = "running"

	// profileTypeAgent is the agentd profile type of AI agent sessions. An
	// empty type means the agentd default, which is also "agent". Any other
	// type (notably "shell") is refused as a message target, because a shell
	// would execute metacharacters in the text.
	profileTypeAgent = "agent"

	// messageRequestDeadline bounds the whole send request (fan-out plus both
	// sendInput calls) so it always answers within the server's 35s
	// WriteTimeout, and before the MCP client's 30s timeout.
	messageRequestDeadline = 25 * time.Second

	// messageFanOutDeadline bounds locating the target, leaving the rest of
	// messageRequestDeadline for the sender's verifySessionToken call (made
	// first) and both sendInput calls (3 x messageSendTimeout = 15s).
	messageFanOutDeadline = 10 * time.Second

	// messageSendTimeout bounds each sendInput call.
	messageSendTimeout = 5 * time.Second

	// maxLoggedAgentErrorLen caps the agent-controlled error text written to
	// the server log, so a misbehaving agent cannot bloat it.
	maxLoggedAgentErrorLen = 256
)

// safeIDPattern matches session IDs and sender identifiers: short, printable
// and free of anything a terminal could interpret.
var safeIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

var (
	ticketFromSessionName = regexp.MustCompile(`-(?:lead|refine)-(\d+)$`)
	ticketFromWorktree    = regexp.MustCompile(`^(\d+)-`)
)

// wireSession is the subset of agentd's sessionInfo used here.
type wireSession struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	AgentProfile    string `json:"agent_profile"`
	State           string `json:"state"`
	WorktreePath    string `json:"worktree_path,omitempty"`
	RepoURL         string `json:"repo_url,omitempty"`
	WaitingForInput bool   `json:"waiting_for_input"`
	// StaleNetwork is set by agentd on macOS when the session predates the
	// current agentd start and has lost Local Network access (#835).
	StaleNetwork bool `json:"stale_network,omitempty"`
}

// agentSessionView is one entry of the discovery response.
type agentSessionView struct {
	SessionID       string `json:"session_id"`
	AgentName       string `json:"agent_name"`
	SessionName     string `json:"session_name"`
	Profile         string `json:"profile"`
	Project         string `json:"project"`
	Ticket          *int   `json:"ticket"`
	State           string `json:"state"`
	WaitingForInput bool   `json:"waiting_for_input"`
	StaleNetwork    bool   `json:"stale_network,omitempty"`
}

// agentFanOutError reports a per-agent failure during fan-out.
type agentFanOutError struct {
	AgentName string `json:"agent_name"`
	Error     string `json:"error"`
}

// repoBasename returns the final path component of a repository reference
// without a ".git" suffix. It accepts URLs (https://host/o/r), SCP-style
// remotes (git@host:o/r.git), bare "o/r" and plain names. Empty if none.
func repoBasename(repo string) string {
	s := strings.TrimSpace(repo)
	s = strings.TrimRight(s, "/")
	s = strings.TrimSuffix(s, ".git")
	s = strings.TrimRight(s, "/")
	if i := strings.LastIndexAny(s, "/:"); i >= 0 {
		s = s[i+1:]
	}
	return s
}

// deriveProject picks the project name for a session: the basename of the
// profile repo, else of the session's repo_url, else the profile name.
func deriveProject(profileRepo, sessionRepoURL, profileName string) string {
	if p := repoBasename(profileRepo); p != "" {
		return p
	}
	if p := repoBasename(sessionRepoURL); p != "" {
		return p
	}
	return profileName
}

// deriveTicket extracts the ticket number from the session name
// ("...-lead-123" / "...-refine-123") or else the worktree directory name
// ("123-some-description"). Returns nil when neither yields a positive int.
func deriveTicket(sessionName, worktreePath string) *int {
	if m := ticketFromSessionName.FindStringSubmatch(sessionName); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return &n
		}
	}
	wt := strings.TrimRight(strings.TrimSpace(worktreePath), "/")
	if wt == "" {
		return nil
	}
	if i := strings.LastIndex(wt, "/"); i >= 0 {
		wt = wt[i+1:]
	}
	if m := ticketFromWorktree.FindStringSubmatch(wt); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return &n
		}
	}
	return nil
}

// sanitizeMessageText replaces every character a terminal could act on
// (C0/C1 controls including \n, \r, \t and ESC, DEL, Unicode format chars
// such as bidi overrides and zero-width joiners, and line/paragraph
// separators) with a space, so a message cannot submit early, inject escape
// sequences or visually reorder text.
func sanitizeMessageText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) ||
			unicode.Is(unicode.Cf, r) ||
			unicode.Is(unicode.Zl, r) ||
			unicode.Is(unicode.Zp, r) {
			return ' '
		}
		return r
	}, s)
}

// formatAgentMessage frames sanitized text with its sender.
func formatAgentMessage(from, text string) string {
	return "[agent message from " + from + "] " + sanitizeMessageText(text)
}

// agentSessionsResult is the sessions reported by one agent.
type agentSessionsResult struct {
	agentName string
	// agent is the connection that answered; the session index uses it to
	// tell a reconnected agent (new pointer) from the one it indexed.
	agent    *hub.ConnectedAgent
	profiles map[string]hub.ProfileInfo
	sessions []wireSession
	// raw is the agent's "sessions" value as sent, for GET /api/v1/sessions.
	raw json.RawMessage
}

// fanOutOptions configures fanOutListSessions.
type fanOutOptions struct {
	// deadline bounds the whole fan-out.
	deadline time.Duration
	// params are the listSessions params; nil means {}.
	params map[string]any
	// agents restricts the fan-out to these agent names; nil means every
	// registered agent.
	agents []string
	// exclude skips these agent names (already asked by the caller).
	exclude []string
	// rawOnly skips decoding sessions into wireSession: results carry only
	// raw, exactly as the agent sent it (GET /api/v1/sessions passthrough).
	rawOnly bool
	// There is deliberately no early stop: messaging must see every agent
	// that claims a session id (#739).
}

// fanOutResult is what fanOutListSessions gathered.
type fanOutResult struct {
	results []agentSessionsResult
	// errs lists offline agents, failed calls and agents that did not
	// answer before the fan-out ended.
	errs []agentFanOutError
	// timedOut is true when the fan-out deadline expired.
	timedOut bool
}

// complete reports whether every registered agent asked answered: none was
// offline, failed or cut off by the deadline.
func (f fanOutResult) complete() bool {
	return len(f.errs) == 0 && !f.timedOut
}

// fanOutListSessions calls listSessions on every online agent (or the
// opts.agents subset), bounded by MaxAgentFanOut concurrent calls,
// listAllSessionsTimeout per call and opts.deadline overall. Offline agents
// and failed calls are reported in the result's errs instead of failing the
// request. It is the single fan-out behind GET /api/v1/sessions,
// GET /api/v1/agent-sessions and agent message delivery.
func fanOutListSessions(ctx context.Context, h *hub.Hub, opts fanOutOptions) fanOutResult {
	agents := h.List()
	if opts.agents != nil || len(opts.exclude) > 0 {
		var only map[string]bool
		if opts.agents != nil {
			only = make(map[string]bool, len(opts.agents))
			for _, name := range opts.agents {
				only[name] = true
			}
		}
		skip := make(map[string]bool, len(opts.exclude))
		for _, name := range opts.exclude {
			skip[name] = true
		}
		filtered := agents[:0] // h.List returns a fresh slice
		for _, info := range agents {
			if (only == nil || only[info.Name]) && !skip[info.Name] {
				filtered = append(filtered, info)
			}
		}
		agents = filtered
	}
	params := opts.params
	if params == nil {
		params = map[string]any{}
	}

	var (
		mu      sync.Mutex
		results = make([]agentSessionsResult, 0, len(agents))
		errs    = []agentFanOutError{}
		done    = make(map[string]bool, len(agents))
	)
	addErr := func(name, msg string) {
		mu.Lock()
		errs = append(errs, agentFanOutError{AgentName: name, Error: msg})
		done[name] = true
		mu.Unlock()
	}

	fanOutCtx, cancel := context.WithTimeout(ctx, opts.deadline)
	defer cancel()
	eg, egCtx := errgroup.WithContext(fanOutCtx)
	// sem is per call so concurrent callers each get their own pool.
	sem := make(chan struct{}, MaxAgentFanOut)

loop:
	for _, info := range agents {
		if info.Status != hub.StatusOnline {
			addErr(info.Name, "agent offline")
			continue
		}
		agent, ok := h.Get(info.Name)
		if !ok {
			continue
		}
		// Acquire before spawning to bound both goroutines and RPCs.
		select {
		case sem <- struct{}{}:
		case <-egCtx.Done():
			break loop
		}
		eg.Go(func() error {
			defer func() { <-sem }()
			callCtx, callCancel := context.WithTimeout(egCtx, listAllSessionsTimeout)
			defer callCancel()

			raw, err := h.Call(callCtx, agent, "listSessions", params)
			if err != nil {
				// The RPC error text is agent-controlled: log it, but give
				// clients only a generic message.
				slog.Warn("listSessions fan-out: call failed", append([]any{"agent", info.Name}, agentErrorLogAttrs(err)...)...)
				addErr(info.Name, fanOutCallError(err))
				return nil
			}
			var parsed struct {
				Sessions json.RawMessage `json:"sessions"`
			}
			var sessions []wireSession
			if err := json.Unmarshal(raw, &parsed); err != nil {
				addErr(info.Name, "invalid listSessions response")
				return nil
			}
			if !opts.rawOnly && len(parsed.Sessions) > 0 {
				if err := json.Unmarshal(parsed.Sessions, &sessions); err != nil {
					addErr(info.Name, "invalid listSessions response")
					return nil
				}
			}
			mu.Lock()
			results = append(results, agentSessionsResult{
				agentName: info.Name,
				agent:     agent,
				profiles:  info.Profiles,
				sessions:  sessions,
				raw:       parsed.Sessions,
			})
			done[info.Name] = true
			mu.Unlock()
			return nil
		})
	}
	eg.Wait() //nolint:errcheck // goroutines only return nil

	// Online agents that did not answer, or were never started because the
	// deadline expired.
	for _, info := range agents {
		if info.Status == hub.StatusOnline && !done[info.Name] {
			errs = append(errs, agentFanOutError{AgentName: info.Name, Error: "fan-out deadline exceeded"})
		}
	}
	return fanOutResult{
		results:  results,
		errs:     errs,
		timedOut: errors.Is(fanOutCtx.Err(), context.DeadlineExceeded),
	}
}

// fanOutCallError is the client-facing text for a failed listSessions call.
// It never includes the underlying error, which is logged instead.
func fanOutCallError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "agent timeout"
	}
	return "agent request failed"
}

// agentErrorLogAttrs returns slog attributes for a failed agent RPC: the
// error text truncated to maxLoggedAgentErrorLen bytes (on a UTF-8 boundary,
// with error_truncated set when cut) and, for agent-reported errors, the RPC
// code as rpc_code.
func agentErrorLogAttrs(err error) []any {
	msg := err.Error()
	attrs := make([]any, 0, 6)
	if len(msg) > maxLoggedAgentErrorLen {
		attrs = append(attrs, "error", truncateForLog(msg), "error_truncated", true)
	} else {
		attrs = append(attrs, "error", msg)
	}
	var callErr *hub.CallError
	if errors.As(err, &callErr) && callErr.RPCError != nil {
		attrs = append(attrs, "rpc_code", callErr.RPCError.Code)
	}
	return attrs
}

// truncateForLog cuts an agent-supplied string to maxLoggedAgentErrorLen bytes
// on a UTF-8 boundary, so a misbehaving agent cannot bloat the log.
func truncateForLog(s string) string {
	if len(s) <= maxLoggedAgentErrorLen {
		return s
	}
	cut := maxLoggedAgentErrorLen
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Agent-supplied values that may appear in client-facing error messages.
// Anything else is reported as "unknown", so an agent cannot inject text
// into hub responses.
var (
	knownProfileTypes  = []string{"agent", "shell"}
	knownSessionStates = []string{"creating", "running", "stopped", "error", "destroying"}
)

// knownLabel returns v if it is one of known, otherwise "unknown".
func knownLabel(v string, known []string) string {
	if slices.Contains(known, v) {
		return v
	}
	return "unknown"
}

// toSessionView annotates a wire session with project and ticket.
func toSessionView(agentName string, profiles map[string]hub.ProfileInfo, s wireSession) agentSessionView {
	profile := profiles[s.AgentProfile]
	return agentSessionView{
		SessionID:       s.ID,
		AgentName:       agentName,
		SessionName:     s.Name,
		Profile:         s.AgentProfile,
		Project:         deriveProject(profile.Repo, s.RepoURL, s.AgentProfile),
		Ticket:          deriveTicket(s.Name, s.WorktreePath),
		State:           s.State,
		WaitingForInput: s.WaitingForInput,
		StaleNetwork:    s.StaleNetwork,
	}
}

// handleListAgentSessions serves GET /api/v1/agent-sessions. Results come
// from dir, which shares one fan-out between concurrent callers and reuses it
// for agentSessionsCacheTTL.
func handleListAgentSessions(dir *sessionDirectory) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		project := strings.TrimSpace(q.Get("project"))
		state := strings.TrimSpace(q.Get("state"))
		if len(project) > maxRepoParamLen || len(state) > 64 {
			writeJSONError(w, http.StatusBadRequest, "query parameter too long")
			return
		}
		var ticket int
		if t := strings.TrimSpace(q.Get("ticket")); t != "" {
			n, err := strconv.Atoi(t)
			if err != nil || n <= 0 {
				writeJSONError(w, http.StatusBadRequest, "ticket must be a positive integer")
				return
			}
			ticket = n
		}

		results, errs := dir.discover(r.Context())

		sessions := []agentSessionView{}
		for _, res := range results {
			for _, s := range res.sessions {
				v := toSessionView(res.agentName, res.profiles, s)
				if project != "" && !strings.EqualFold(v.Project, project) {
					continue
				}
				if ticket != 0 && (v.Ticket == nil || *v.Ticket != ticket) {
					continue
				}
				if state != "" && v.State != state {
					continue
				}
				sessions = append(sessions, v)
			}
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"sessions": sessions,
			"errors":   errs,
		}); err != nil {
			slog.Error("failed to encode agent-sessions response", "error", err)
		}
	}
}

// keyedLimiter is a bounded, LRU-evicting map of token buckets.
type keyedLimiter struct {
	mu      sync.Mutex
	limit   rate.Limit
	burst   int
	max     int
	entries map[string]*list.Element
	lru     *list.List
}

type keyedLimiterEntry struct {
	key string
	lim *rate.Limiter
}

func newKeyedLimiter(limit rate.Limit, burst, maxEntries int) *keyedLimiter {
	return &keyedLimiter{
		limit:   limit,
		burst:   burst,
		max:     maxEntries,
		entries: make(map[string]*list.Element),
		lru:     list.New(),
	}
}

// allow consumes one token for key at time now.
func (k *keyedLimiter) allow(key string, now time.Time) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if el, ok := k.entries[key]; ok {
		k.lru.MoveToFront(el)
		return el.Value.(*keyedLimiterEntry).lim.AllowN(now, 1)
	}
	for len(k.entries) >= k.max {
		back := k.lru.Back()
		if back == nil {
			break
		}
		k.lru.Remove(back)
		delete(k.entries, back.Value.(*keyedLimiterEntry).key)
	}
	e := &keyedLimiterEntry{key: key, lim: rate.NewLimiter(k.limit, k.burst)}
	k.entries[key] = k.lru.PushFront(e)
	return e.lim.AllowN(now, 1)
}

func (k *keyedLimiter) len() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.entries)
}

// messageLimiter applies per-client-IP, per-sender and per-target rate
// limits to agent messages. now is injectable for tests.
type messageLimiter struct {
	ip *keyedLimiter
	// There is deliberately no limit keyed on the claimed (unverified)
	// sender: anyone can forge a token naming any session, so such a bucket
	// would let them drain the real session's budget, and behind a reverse
	// proxy every caller shares one IP. An unverified request costs one
	// verify RPC and is bounded by the IP flood cap; the secret is 256 bits,
	// so guessing is hopeless.
	sender *keyedLimiter
	target *keyedLimiter
	now    func() time.Time
}

// newMessageLimiter returns the production limits: 300/min burst 60 per
// client IP, 10/min burst 5 per verified sender, 20/min burst 10 per target
// session.
//
// The IP limit is a coarse flood cap, not a per-caller limit: it keys on the
// resolved client IP (see clientIP), so behind a reverse proxy not listed in
// trusted_proxies every caller shares one bucket. It is sized so normal
// multi-agent traffic stays well under it while a caller rotating "from"
// values is still bounded.
func newMessageLimiter() *messageLimiter {
	return &messageLimiter{
		ip:     newKeyedLimiter(rate.Every(time.Minute/300), 60, messageLimiterMaxEntries),
		sender: newKeyedLimiter(rate.Every(time.Minute/10), 5, messageLimiterMaxEntries),
		target: newKeyedLimiter(rate.Every(time.Minute/20), 10, messageLimiterMaxEntries),
		now:    time.Now,
	}
}

func (m *messageLimiter) allowIP(ip string) bool      { return m.ip.allow(ip, m.now()) }
func (m *messageLimiter) allowSender(key string) bool { return m.sender.allow(key, m.now()) }
func (m *messageLimiter) allowTarget(key string) bool { return m.target.allow(key, m.now()) }

// parseSessionToken returns the session id and issuing agent name a messaging
// token claims, or ok=false when the token is not
// "<session-id>.<base64url(agent-name)>.<secret>" with a safe session id and
// a non-empty agent name free of control characters.
//
// Keep in step with the other two parsers of this format: newMessageToken in
// services/agents/internal/session/msgtoken.go (which mints it) and
// sessionIdFromToken in services/agent-hub-mcp/src/config.ts. All parse from
// the right; neither encoded part contains ".".
func parseSessionToken(token string) (sessionID, agentName string, ok bool) {
	j := strings.LastIndexByte(token, '.')
	if j <= 0 || j == len(token)-1 {
		return "", "", false
	}
	i := strings.LastIndexByte(token[:j], '.')
	if i <= 0 {
		return "", "", false
	}
	sessionID = token[:i]
	if !safeIDPattern.MatchString(sessionID) {
		return "", "", false
	}
	name, err := base64.RawURLEncoding.DecodeString(token[i+1 : j])
	if err != nil || len(name) == 0 || len(name) > maxAgentNameLen ||
		!utf8.Valid(name) || strings.IndexFunc(string(name), unsafeNameRune) >= 0 {
		return "", "", false
	}
	return sessionID, string(name), true
}

// unsafeNameRune reports runes refused in an agent name taken from a token:
// controls, format characters (bidi overrides, zero-width) and line or
// paragraph separators, which could mislead in logs and error messages.
// Keep in step with validateHubName in services/agents/internal/config.
func unsafeNameRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) ||
		unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
}

// tokenSHA256 is the hex SHA-256 of a messaging token, as agentd stores it.
func tokenSHA256(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// invalidSessionToken is the single 403 message for any sender that fails
// verification, so the response does not tell an unknown session apart from
// a wrong secret.
func invalidSessionToken(senderID string) string {
	return "session token is not valid for session " + senderID
}

// verifySender asks the agent hosting session senderID whether token is that
// session's messaging token. Only the token's SHA-256 is sent, so an agent
// that answers (even one that falsely claims to host senderID) never learns a
// token it could replay. It writes the error response and returns false when
// the sender cannot be verified. The token must never be logged.
func verifySender(ctx context.Context, w http.ResponseWriter, h *hub.Hub, agentName, senderID, token string) bool {
	agent, ok := h.Get(agentName)
	if !ok || agent.Status() != hub.StatusOnline {
		writeJSONError(w, http.StatusBadGateway, "cannot verify sender: its agent "+strconv.Quote(agentName)+" is offline or not registered")
		return false
	}
	callCtx, cancel := context.WithTimeout(ctx, messageSendTimeout)
	defer cancel()
	raw, err := h.Call(callCtx, agent, "verifySessionToken", map[string]any{"session_id": senderID, "token_sha256": tokenSHA256(token)})
	if err != nil {
		slog.Warn("agent message: sender verification failed", "agent", agentName, "sender", senderID, "error", err)
		if errors.Is(err, context.DeadlineExceeded) {
			// agentd before #739 ignores unknown methods, so it never answers.
			writeJSONError(w, http.StatusBadGateway, "cannot verify sender: agent "+strconv.Quote(agentName)+" did not answer verifySessionToken; it probably predates verified messaging, so upgrade agentd on that host")
			return false
		}
		writeJSONError(w, http.StatusBadGateway, "cannot verify sender: agent "+strconv.Quote(agentName)+" did not verify the session token (it may predate verified messaging)")
		return false
	}
	var res struct {
		Valid bool `json:"valid"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		writeJSONError(w, http.StatusBadGateway, "cannot verify sender: invalid verifySessionToken response")
		return false
	}
	if !res.Valid {
		slog.Warn("agent message rejected: invalid session token", "agent", agentName, "sender", senderID)
		writeJSONError(w, http.StatusForbidden, invalidSessionToken(senderID))
		return false
	}
	return true
}

// unreachableAgents formats fan-out errors for a client-facing message.
func unreachableAgents(errs []agentFanOutError) string {
	names := make([]string, 0, len(errs))
	for _, e := range errs {
		names = append(names, e.AgentName)
	}
	return strings.Join(names, ", ")
}

// findSession returns the agent hosting session id and the session itself.
func findSession(results []agentSessionsResult, id string) (*agentSessionsResult, *wireSession) {
	for i := range results {
		for j := range results[i].sessions {
			if results[i].sessions[j].ID == id {
				return &results[i], &results[i].sessions[j]
			}
		}
	}
	return nil, nil
}

// countSession returns how many agents reported session id.
func countSession(results []agentSessionsResult, id string) int {
	n := 0
	for i := range results {
		for j := range results[i].sessions {
			if results[i].sessions[j].ID == id {
				n++
				break
			}
		}
	}
	return n
}

// writeDeliveryError maps a sendInput failure. Agent-reported "not found",
// "failed precondition" and "invalid argument" keep their usual status codes;
// any other failure to deliver is an upstream problem (502), as is an
// unreachable agent. The agent's error text never reaches the client: the
// caller logs it.
func writeDeliveryError(w http.ResponseWriter, err error) {
	var callErr *hub.CallError
	if errors.As(err, &callErr) && callErr.RPCError != nil {
		switch callErr.RPCError.Code {
		case hub.RPCErrNotFound:
			writeJSONError(w, http.StatusNotFound, "session not found by agent")
		case hub.RPCErrFailedPrecondition:
			writeJSONError(w, http.StatusConflict, "session cannot accept input")
		case hub.RPCErrInvalidArgument:
			writeJSONError(w, http.StatusBadRequest, "agent rejected the message")
		default:
			writeJSONError(w, http.StatusBadGateway, "agent failed to deliver message")
		}
		return
	}
	// Not an agent-reported error: writeRPCError uses fixed messages.
	writeRPCError(w, err)
}

// handleSendAgentMessage serves POST /api/v1/sessions/{id}/messages. The
// target and sender are located through dir's session-to-agent index, with a
// full fan-out only on a miss or stale entry.
func handleSendAgentMessage(h *hub.Hub, dir *sessionDirectory, limits *messageLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("id")
		if !safeIDPattern.MatchString(sessionID) {
			writeJSONError(w, http.StatusBadRequest, "invalid session id")
			return
		}

		// The sender is the session named in the token (verified below).
		token := strings.TrimSpace(r.Header.Get(sessionTokenHeader))
		if token == "" {
			writeJSONError(w, http.StatusUnauthorized, "missing "+sessionTokenHeader+": messages must be sent from an agentd session with its session token")
			return
		}
		var from, senderAgent string
		ok := false
		if len(token) <= maxSessionTokenLen {
			from, senderAgent, ok = parseSessionToken(token)
		}
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "malformed "+sessionTokenHeader)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxAgentMessageBodySize)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
			writeJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}

		var req struct {
			From string `json:"from"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON")
			return
		}

		if len(req.Text) > MaxAgentMessageTextSize {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "text exceeds 4096 bytes")
			return
		}
		if strings.TrimSpace(sanitizeMessageText(req.Text)) == "" {
			writeJSONError(w, http.StatusBadRequest, "text must not be empty")
			return
		}

		// "from" is optional; when given it must name the token's session.
		if req.From != "" && req.From != from {
			writeJSONError(w, http.StatusForbidden, "from does not match the session token's session")
			return
		}
		if from == sessionID {
			writeJSONError(w, http.StatusBadRequest, "a session cannot message itself")
			return
		}

		// The IP flood cap is checked before any RPC. The per-sender limit
		// waits until the sender is verified, so a caller cannot drain
		// another session's bucket by naming it.
		if !limits.allowIP(clientIP(r)) {
			writeJSONError(w, http.StatusTooManyRequests, "sender rate limit exceeded")
			return
		}

		// One deadline for the whole request, under the 35s WriteTimeout.
		ctx, cancel := context.WithTimeout(r.Context(), messageRequestDeadline)
		defer cancel()

		// A token naming an agent other than the one the sender's session is
		// pinned to is refused without asking anyone: otherwise an agent
		// holding the hub agent token could mint a token for another agent's
		// session, name itself, and vouch for it. (Unpinned sessions and an
		// agent registering under the owner's own name are not covered: the
		// hub agent token is the trust root, see the agent-service skill.)
		if owner, pinned := dir.pinOwner(from); pinned && owner != senderAgent {
			slog.Warn("agent message refused: token names an agent other than the sender's pinned owner", "session_id", from, "owner", owner, "token_agent", senderAgent)
			writeJSONError(w, http.StatusForbidden, invalidSessionToken(from))
			return
		}

		// Verify the sender first, with the agent named in its token and no
		// other: an agent that merely claims to host the sender is never
		// asked. An unverified caller costs one RPC and learns nothing about
		// the target.
		if !verifySender(ctx, w, h, senderAgent, from, token) {
			return
		}
		if !limits.allowSender("from:" + from) {
			writeJSONError(w, http.StatusTooManyRequests, "sender rate limit exceeded")
			return
		}

		// Locate the target: via the index when it knows it, else across all
		// online agents (see sessionDirectory.locate).
		results, errs := dir.locate(ctx, messageFanOutDeadline, sessionID)

		// Fail closed when an agent other than the target's pinned owner
		// reports it, even if the owner is offline and the claimant is the
		// only one heard from: the claimant must never receive the message.
		if id, owner, claimant, found := dir.foreignClaim(results, sessionID); found {
			slog.Warn("agent message refused: session claimed by an agent other than its owner", "session_id", id, "owner", owner, "claimant", claimant)
			writeJSONError(w, http.StatusConflict, "session "+id+" belongs to agent "+strconv.Quote(owner)+" but is also reported by agent "+strconv.Quote(claimant)+"; refusing to deliver (if the owner was renamed, its pin clears once the old name is reaped or agent-hub restarts)")
			return
		}

		// Fail closed when two agents report the target: the hub cannot tell
		// which one should receive the message.
		if countSession(results, sessionID) > 1 {
			slog.Warn("agent message refused: session id reported by multiple agents", "session_id", sessionID)
			writeJSONError(w, http.StatusConflict, "session "+sessionID+" is reported by more than one agent; refusing to deliver")
			return
		}
		res, target := findSession(results, sessionID)
		if target == nil {
			if len(errs) > 0 {
				// The session may live on an agent we could not reach.
				writeJSONError(w, http.StatusBadGateway, "session not found; could not reach agent(s): "+unreachableAgents(errs))
				return
			}
			writeJSONError(w, http.StatusNotFound, "session not found")
			return
		}
		agentName := res.agentName

		// Fail closed: a session whose profile the agent did not register
		// (stale registration, renamed profile) could be a shell.
		profile, ok := res.profiles[target.AgentProfile]
		if !ok {
			slog.Warn("agent message refused: unregistered profile", "agent", agentName, "session_id", sessionID, "profile", truncateForLog(target.AgentProfile))
			writeJSONError(w, http.StatusForbidden, "cannot determine session type: the session's profile is not registered by agent "+agentName)
			return
		}
		if t := profile.Type; t != "" && t != profileTypeAgent {
			writeJSONError(w, http.StatusForbidden, "target session is a "+knownLabel(t, knownProfileTypes)+" session; messages can only be sent to agent sessions")
			return
		}
		if target.State != sessionStateRunning {
			writeJSONError(w, http.StatusConflict, "session is not running (state: "+knownLabel(target.State, knownSessionStates)+")")
			return
		}

		if !limits.allowTarget(sessionID) {
			writeJSONError(w, http.StatusTooManyRequests, "target session rate limit exceeded")
			return
		}

		// Deliver over the exact connection that just confirmed the target:
		// a reconnect under the same name since then has not confirmed it.
		agent := res.agent
		if cur, ok := h.Get(agentName); !ok || cur != agent || agent.Status() != hub.StatusOnline {
			writeJSONError(w, http.StatusBadGateway, "agent offline or reconnected")
			return
		}

		// Type the framed line, then submit it with a separate "\r" (the
		// watcher pattern: a combined write can be swallowed by paste mode).
		for i, text := range []string{formatAgentMessage(from, req.Text), "\r"} {
			callCtx, callCancel := context.WithTimeout(ctx, messageSendTimeout)
			_, err := h.Call(callCtx, agent, "sendInput", map[string]any{"session_id": sessionID, "text": text})
			callCancel()
			if err != nil {
				slog.Warn("agent message delivery failed", append([]any{"agent", agentName, "session_id", sessionID, "submit", i == 1}, agentErrorLogAttrs(err)...)...)
				if i == 1 {
					// The text is already in the target's input line.
					writeJSONError(w, http.StatusBadGateway, "message partially delivered: text was typed but not submitted; do not resend")
					return
				}
				writeDeliveryError(w, err)
				return
			}
		}

		slog.Info("agent message delivered", "agent", agentName, "session_id", sessionID, "from", from, "bytes", len(req.Text))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		if err := json.NewEncoder(w).Encode(map[string]string{
			"status":     "delivered",
			"session_id": sessionID,
			"agent_name": agentName,
		}); err != nil {
			slog.Error("failed to encode message response", "error", err)
		}
	}
}
