package rest

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/audit"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/config"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/redact"
	"github.com/google/uuid"
)

// Config writes are a separate authorization tier from the shared read token:
// only named principals from config_write.principals may change an agentd's
// config, and each change is recorded in the audit log under that name.
//
// Status codes for PUT /api/v1/agents/{name}/config and
// POST /api/v1/agents/{name}/config/revert:
//
//	401 missing or unknown token
//	403 valid read token that is not on the write allow-list, or writes not enabled
//	404 unknown agent, or (revert) no backup to restore
//	409 live sessions without force, or writes disabled on the agentd
//	400 invalid config or an unresolvable [REDACTED] placeholder
//	503 agent offline, live-session probe failed without force, or audit unavailable
//	502/504 agent communication error / timeout
//
// 403 and 409 refusals append a "denied" audit record (when an audit store
// exists) naming the write principal or "read-token", with the reason and
// remote host. The request body is never recorded. 401s, and refusals of
// unauthenticated callers (auth mode "none"), are only logged: anyone can
// trigger those, so recording them would let them grow the audit file.
// Refusals are not audited when the hub has no audit store.

// minPrincipalTokenLen is the minimum write token length (e.g. 16 random
// bytes hex-encoded).
const minPrincipalTokenLen = 32

// configWriteRPCTimeout bounds the writeConfig/revertConfig call. A variable
// so tests can shorten it.
var configWriteRPCTimeout = rpcCallTimeout

// principal is a resolved write identity.
type principal struct {
	name  string
	token []byte
}

type principalCtxKey struct{}

// resolvePrincipals reads each principal's token from its env var. Principals
// with an unset token, a token equal to the read API token, or a token shared
// with an earlier principal are skipped with a warning (fail closed).
func resolvePrincipals(cfg *config.Config) []principal {
	// Other hub secrets a write token must not reuse: holders of those must
	// not gain write access.
	otherSecrets := []string{cfg.HubAuth.ResolveToken(), cfg.Terminal.ResolveToken()}
	if cfg.Auth.Mode == "token" {
		otherSecrets = append(otherSecrets, cfg.Auth.ResolveToken())
	}
	reused := func(tok string) bool {
		for _, s := range otherSecrets {
			if s != "" && tok == s {
				return true
			}
		}
		return false
	}
	var out []principal
	seen := make(map[string]bool)
	for _, p := range cfg.ConfigWrite.Principals {
		tok := strings.TrimSpace(os.Getenv(p.TokenEnvVar))
		switch {
		case tok == "":
			slog.Warn("config_write principal disabled: token env var is empty", "principal", p.Name, "env_var", p.TokenEnvVar)
			continue
		case len(tok) < minPrincipalTokenLen:
			slog.Warn("config_write principal disabled: token too short", "principal", p.Name, "min_length", minPrincipalTokenLen)
			continue
		case reused(tok):
			slog.Warn("config_write principal disabled: token reuses another hub token (auth, hub_auth or terminal)", "principal", p.Name)
			continue
		case seen[tok]:
			slog.Warn("config_write principal disabled: token shared with another principal", "principal", p.Name)
			continue
		}
		seen[tok] = true
		out = append(out, principal{name: p.Name, token: []byte(tok)})
	}
	return out
}

// configWriter serves the config write/revert endpoints.
type configWriter struct {
	h          *hub.Hub
	store      *audit.Store
	principals []principal
	readToken  string // empty when auth mode is "none"

	locksMu sync.Mutex
	locks   map[string]chan struct{} // per-agent serialization of writes (1-slot semaphore)
}

func newConfigWriter(h *hub.Hub, cfg *config.Config, store *audit.Store) *configWriter {
	cw := &configWriter{h: h, store: store, principals: resolvePrincipals(cfg), locks: make(map[string]chan struct{})}
	if cfg.Auth.Mode == "token" {
		cw.readToken = cfg.Auth.ResolveToken()
	}
	if len(cw.principals) > 0 && store == nil {
		slog.Error("config_write principals configured but no audit store; remote config writes disabled")
	}
	return cw
}

func (cw *configWriter) enabled() bool { return len(cw.principals) > 0 && cw.store != nil }

// auth authenticates a write principal. Every principal token is compared in
// constant time; no token is ever logged.
func (cw *configWriter) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "Bearer "
		hdr := r.Header.Get("Authorization")
		if !strings.HasPrefix(hdr, prefix) {
			writeJSONError(w, http.StatusUnauthorized, "missing or invalid authorization header")
			return
		}
		provided := []byte(hdr[len(prefix):])
		var match string
		for _, p := range cw.principals {
			if subtle.ConstantTimeCompare(provided, p.token) == 1 && match == "" {
				match = p.name
			}
		}
		isRead := cw.readToken != "" && subtle.ConstantTimeCompare(provided, []byte(cw.readToken)) == 1
		switch {
		case match != "" && cw.enabled():
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalCtxKey{}, match)))
		case match != "" || isRead || cw.readToken == "":
			who := match
			switch {
			case who != "":
			case isRead:
				who = audit.PrincipalReadToken
			default:
				who = audit.PrincipalUnauthenticated
			}
			if !cw.enabled() {
				cw.denied(r, who, audit.ReasonWritesNotEnabled, 0)
				writeJSONError(w, http.StatusForbidden, "remote agentd config writes are not enabled on this hub")
				return
			}
			// The path carries the unvalidated agent name: scrub and cap it.
			slog.Warn("config write denied: caller not on write allow-list", "path", redact.String(capField(r.URL.Path)), "remote_addr", clientIP(r))
			cw.denied(r, who, audit.ReasonNotAllowed, 0)
			writeJSONError(w, http.StatusForbidden, "not authorized to modify agent config")
		default:
			writeJSONError(w, http.StatusUnauthorized, "invalid token")
		}
	})
}

// actionFor maps a config write route to its audit action.
func actionFor(r *http.Request) string {
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/config/revert") {
		return audit.ActionRevert
	}
	return audit.ActionWrite
}

// denied appends a denied audit record for a refused config change. It never
// records the request body. Append failures are logged, not surfaced: the
// request is refused either way. No-op (debug log) without an audit store
// or for unauthenticated callers.
func (cw *configWriter) denied(r *http.Request, who, reason string, liveSessions int) {
	if cw.store == nil || who == audit.PrincipalUnauthenticated {
		// Debug only: anonymous callers must not be able to flood the logs
		// either. Not-on-allow-list refusals are already warned in auth.
		slog.Debug("config write denied (not audited)", "principal", who, "reason", reason, "remote_addr", clientIP(r))
		return
	}
	rec := audit.Record{
		ID:           uuid.NewString(),
		Time:         time.Now().UTC(),
		Principal:    who,
		Agent:        capField(r.PathValue("name")),
		Action:       actionFor(r),
		Outcome:      audit.OutcomeDenied,
		LiveSessions: liveSessions,
		Reason:       reason,
		RemoteAddr:   capField(clientIP(r)),
	}
	if err := cw.store.Append(rec); err != nil {
		slog.Error("failed to write denied audit record", "agent", redact.String(rec.Agent), "action", rec.Action, "reason", reason, "error", err)
	}
}

// maxDeniedFieldBytes loosely pre-caps caller-controlled strings in denied
// records (on a 403 the agent name comes straight from the URL, unvalidated)
// to bound redaction work. The audit store redacts them and then caps them
// to their final, smaller size, so a secret is not cut short of redaction.
const maxDeniedFieldBytes = 4096

func capField(s string) string {
	if len(s) > maxDeniedFieldBytes {
		s = strings.ToValidUTF8(s[:maxDeniedFieldBytes], "")
	}
	return s
}

func principalFrom(r *http.Request) string {
	s, _ := r.Context().Value(principalCtxKey{}).(string)
	return s
}

// lockAgent serializes changes per agent. It gives up when ctx ends (e.g. the
// client disconnects while queued behind a slow change).
func (cw *configWriter) lockAgent(ctx context.Context, name string) (func(), error) {
	cw.locksMu.Lock()
	sem, ok := cw.locks[name]
	if !ok {
		sem = make(chan struct{}, 1)
		cw.locks[name] = sem
	}
	cw.locksMu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type writeConfigBody struct {
	Config json.RawMessage `json:"config"`
	Force  bool            `json:"force"`
}

type revertConfigBody struct {
	Force bool `json:"force"`
}

// handleWrite serves PUT /api/v1/agents/{name}/config. The body is
// {"config": {...}, "force": bool}; the config is the redacted view as
// returned by GET .../config, edited. "[REDACTED]" values are resolved by
// agentd against its stored config, so the hub never holds raw secrets.
func (cw *configWriter) handleWrite(w http.ResponseWriter, r *http.Request) {
	var body writeConfigBody
	if err := decodeStrict(r, &body, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	var submitted map[string]any
	if len(body.Config) == 0 || json.Unmarshal(body.Config, &submitted) != nil || submitted == nil {
		writeJSONError(w, http.StatusBadRequest, "config must be a JSON object")
		return
	}
	params := map[string]json.RawMessage{"config": body.Config}
	cw.change(w, r, audit.ActionWrite, "writeConfig", params, submitted, body.Force || queryForce(r))
}

// handleRevert serves POST /api/v1/agents/{name}/config/revert. The optional
// body is {"force": bool}.
func (cw *configWriter) handleRevert(w http.ResponseWriter, r *http.Request) {
	var body revertConfigBody
	if err := decodeStrict(r, &body, true); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	cw.change(w, r, audit.ActionRevert, "revertConfig", map[string]any{}, nil, body.Force || queryForce(r))
}

func queryForce(r *http.Request) bool {
	v := strings.ToLower(r.URL.Query().Get("force"))
	return v == "true" || v == "1"
}

// decodeStrict decodes a JSON request body, rejecting unknown fields and
// trailing data. An empty body is allowed only when allowEmpty is set.
func decodeStrict(r *http.Request, v any, allowEmpty bool) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if allowEmpty && errors.Is(err, io.EOF) {
			return nil
		}
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return fmt.Errorf("request body too large")
		}
		return fmt.Errorf("invalid request body")
	}
	if dec.More() {
		return fmt.Errorf("invalid request body: trailing data")
	}
	return nil
}

type liveSession struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
}

// liveSessions lists the agent's sessions and returns those that a restart
// would kill: state creating or running (same rule as install/deploy's
// guard_live_sessions).
func (cw *configWriter) liveSessions(ctx context.Context, agent *hub.ConnectedAgent) ([]liveSession, error) {
	callCtx, cancel := context.WithTimeout(ctx, listAllSessionsTimeout)
	defer cancel()
	raw, err := cw.h.Call(callCtx, agent, "listSessions", map[string]any{})
	if err != nil {
		return nil, err
	}
	var res struct {
		Sessions []liveSession `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("invalid listSessions response")
	}
	live := []liveSession{}
	for _, s := range res.Sessions {
		if s.State == "creating" || s.State == "running" {
			live = append(live, liveSession{ID: redact.String(s.ID), Name: redact.String(s.Name), State: s.State})
		}
	}
	return live, nil
}

// allowsConfigWrite reports whether the agent's running config enables remote
// writes. Checking up front avoids a 30s RPC timeout against agentd builds
// that predate writeConfig (they ignore unknown methods).
func allowsConfigWrite(cfg map[string]any) bool {
	hubSec, _ := cfg["hub"].(map[string]any)
	v, _ := hubSec["allow_config_write"].(bool)
	return v
}

type configWriteRPCResult struct {
	OK              bool           `json:"ok"`
	BackupCreated   bool           `json:"backup_created"`
	RestartRequired bool           `json:"restart_required"`
	Config          map[string]any `json:"config"`
}

// change runs the shared write/revert flow: resolve agent, precheck, live
// session guard, audit "attempted", call agentd, audit the outcome.
func (cw *configWriter) change(w http.ResponseWriter, r *http.Request, action, method string, params any, submitted map[string]any, force bool) {
	name := r.PathValue("name")
	who := principalFrom(r)

	agent, ok := cw.h.Get(name)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "agent not found")
		return
	}
	if agent.Status() != hub.StatusOnline {
		writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("agent %q is offline: config changes need a connected agentd", name))
		return
	}
	rep := agent.Config()
	if rep.Config == nil {
		cw.denied(r, who, audit.ReasonConfigUnreported, 0)
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("agent %q did not report its config; upgrade agentd to enable remote config writes", name))
		return
	}
	if !allowsConfigWrite(rep.Config) {
		cw.denied(r, who, audit.ReasonAgentWritesOff, 0)
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("remote config writes are disabled on agent %q (set hub.allow_config_write: true in its config and restart agentd)", name))
		return
	}

	unlock, err := cw.lockAgent(r.Context(), name)
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("another config change for agent %q is in progress", name))
		return
	}
	defer unlock()

	live, err := cw.liveSessions(r.Context(), agent)
	switch {
	case err != nil && !force:
		writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("could not verify live sessions on agent %q; retry, or set force to proceed", name))
		return
	case len(live) > 0 && !force:
		cw.denied(r, who, audit.ReasonLiveSessions, len(live))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":         fmt.Sprintf("%d live session(s) on agent %q would be terminated when agentd restarts to apply this change; finish them first or set force", len(live), name),
			"live_sessions": len(live),
			"sessions":      live,
		})
		return
	}

	rec := audit.Record{
		ID:           uuid.NewString(),
		Time:         time.Now().UTC(),
		Principal:    who,
		Agent:        name,
		Action:       action,
		Outcome:      audit.OutcomeAttempted,
		Forced:       force,
		LiveSessions: len(live),
		// Only reachable with force: the probe failed but the caller overrode.
		LiveSessionsUnverified: err != nil,
	}
	if err := cw.store.Append(rec); err != nil {
		slog.Error("config change refused: audit log unavailable", "agent", name, "action", action, "error", err)
		writeJSONError(w, http.StatusServiceUnavailable, "audit log unavailable; config change refused")
		return
	}
	oldCfg, stale := agent.ConfigBaseline()
	rec.BaselineStale = stale

	// Detach from the client: once agentd has the request it may apply it,
	// so a client disconnect must not cut the wait short and mis-audit it.
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), configWriteRPCTimeout)
	defer cancel()
	raw, callErr := cw.h.Call(callCtx, agent, method, params)

	var res configWriteRPCResult
	if callErr == nil && (json.Unmarshal(raw, &res) != nil || !res.OK) {
		callErr = errors.New("invalid response from agentd")
	}
	if callErr != nil {
		// A JSON-RPC error means agentd refused the change. Anything else
		// (timeout, transport failure, bad response) leaves it unknown.
		outcome := audit.OutcomeUnknown
		var ce *hub.CallError
		if errors.As(callErr, &ce) {
			outcome = audit.OutcomeFailed
		} else {
			agent.MarkConfigBaselineStale()
		}
		rec.Time, rec.Outcome, rec.Error = time.Now().UTC(), outcome, callErr.Error()
		if err := cw.store.Append(rec); err != nil {
			slog.Error("failed to write audit record", "agent", name, "action", action, "error", err)
		}
		slog.Warn("config change failed", append([]any{"agent", name, "action", action, "principal", who}, agentErrorLogAttrs(redactedErr{callErr})...)...)
		writeConfigRPCError(w, callErr, action)
		return
	}

	newCfg, _ := redact.Tree(res.Config).(map[string]any)
	agent.SetWrittenConfig(newCfg)
	diff := audit.Diff(oldCfg, newCfg)
	if submitted != nil {
		diff = audit.MergeSecretChanges(diff, audit.SecretPaths(submitted), oldCfg, newCfg)
	}
	rec.Time, rec.Outcome, rec.BackupCreated, rec.Diff = time.Now().UTC(), audit.OutcomeSucceeded, res.BackupCreated, diff
	resp := map[string]any{
		"ok":               true,
		"backup_created":   res.BackupCreated,
		"restart_required": res.RestartRequired,
		"config":           newCfg,
		"redacted_diff":    diff,
		"audit_id":         rec.ID,
	}
	if err := cw.store.Append(rec); err != nil {
		slog.Error("config changed but audit record failed", "agent", name, "action", action, "audit_id", rec.ID, "error", err)
		resp["audit_warning"] = "change applied, but its outcome could not be written to the audit log (an attempted record exists)"
	}
	slog.Info("config changed", "agent", name, "action", action, "principal", who, "forced", force, "changes", len(diff), "audit_id", rec.ID)
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Error("failed to encode config write response", "error", err)
	}
}

// redactedErr redacts secret-looking values from an error's text (for logs)
// while keeping it unwrappable, so agentErrorLogAttrs still finds the RPC code.
type redactedErr struct{ error }

func (e redactedErr) Error() string { return redact.String(e.error.Error()) }
func (e redactedErr) Unwrap() error { return e.error }

// maxClientConfigErrorLen caps agentd's config error text in responses.
const maxClientConfigErrorLen = 200

// clientConfigErrorText makes agentd's writeConfig/revertConfig error text
// fit for a response. Unlike other agent RPC errors (writeRPCError), this text
// is passed through, because a config validation message ("field X must be
// ...") is what the person editing the config needs to see. Because the agent
// controls it, it is redacted, stripped of control characters and capped.
func clientConfigErrorText(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, redact.String(s))
	if len(s) <= maxClientConfigErrorLen {
		return s
	}
	cut := maxClientConfigErrorLen
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// writeConfigRPCError maps writeConfig/revertConfig errors to HTTP. agentd's
// validation message is returned in a bounded form (clientConfigErrorText).
func writeConfigRPCError(w http.ResponseWriter, err error, action string) {
	var ce *hub.CallError
	if errors.As(err, &ce) && ce.RPCError != nil {
		msg := clientConfigErrorText(ce.RPCError.Message)
		switch ce.RPCError.Code {
		case hub.RPCErrInvalidArgument:
			writeJSONError(w, http.StatusBadRequest, msg)
		case hub.RPCErrNotFound:
			if action == audit.ActionRevert {
				// agentd's message may name the backup path; keep it generic.
				writeJSONError(w, http.StatusNotFound, "no config backup to revert to")
				return
			}
			writeJSONError(w, http.StatusNotFound, msg)
		case hub.RPCErrFailedPrecondition:
			writeJSONError(w, http.StatusConflict, msg)
		default:
			writeJSONError(w, http.StatusInternalServerError, "agentd failed to apply the config change")
		}
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		writeJSONError(w, http.StatusGatewayTimeout, "agent timeout; the change may or may not have been applied")
		return
	}
	writeJSONError(w, http.StatusBadGateway, "agent communication error; the change may or may not have been applied")
}
