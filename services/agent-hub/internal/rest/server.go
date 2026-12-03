package rest

import (
	"context"
	"expvar"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/audit"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/config"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/proxy"
)

// Server is the HTTP server for the agent-hub REST API.
type Server struct {
	httpServer *http.Server
	addr       atomic.Value // stores string; set in New() and updated in Start() after bind, read by Addr()
}

// Option configures optional Server settings and dependencies.
type Option func(*options)

type options struct {
	version    string
	commitTime string
	auditStore *audit.Store
}

// WithVersion sets the build version reported by GET /api/v1/version.
func WithVersion(v string) Option {
	return func(o *options) { o.version = v }
}

// WithCommitTime sets the build's RFC 3339 commit time reported by
// GET /api/v1/version, so the UI can tell an older hub from a newer one (#809).
func WithCommitTime(t string) Option {
	return func(o *options) { o.commitTime = t }
}

// WithAuditStore sets the audit store for agentd config writes. Without one,
// the config write endpoints refuse every request.
func WithAuditStore(s *audit.Store) Option {
	return func(o *options) { o.auditStore = s }
}

// New creates a new REST server.
func New(h *hub.Hub, cfg *config.Config, opts ...Option) *Server {
	o := options{version: "dev"}
	for _, opt := range opts {
		opt(&o)
	}
	mux := http.NewServeMux()

	// Agent WebSocket endpoint — uses separate agent token auth, protected by rate limiter.
	agentToken := cfg.HubAuth.ResolveToken()
	mux.Handle("GET /ws/agent", rateLimiter(cfg.RateLimit)(http.HandlerFunc(handleAgentWebSocket(h, agentToken))))

	// REST API endpoints — protected by API token auth, with body-read deadline.
	apiMux := http.NewServeMux()
	apiMux.HandleFunc("GET /api/v1/agents", handleListAgents(h))
	apiMux.HandleFunc("GET /api/v1/agents/{name}", handleGetAgent(h))
	apiMux.HandleFunc("GET /api/v1/agents/{name}/config", handleGetAgentConfig(h))
	apiMux.HandleFunc("GET /api/v1/sessions", handleListAllSessions(h, listAllSessionsDeadline))
	apiMux.HandleFunc("GET /api/v1/diagnostics", handleGetDiagnostics(h, cfg.Log.Path, diagnosticsDeadline))
	apiMux.HandleFunc("POST /api/v1/agents/{name}/sessions", handleCreateSession(h))
	apiMux.HandleFunc("GET /api/v1/agents/{name}/sessions", handleListSessions(h))
	apiMux.HandleFunc("GET /api/v1/agents/{name}/sessions/{id}", handleGetSession(h))
	apiMux.HandleFunc("DELETE /api/v1/agents/{name}/sessions/{id}", handleDestroySession(h))
	apiMux.HandleFunc("POST /api/v1/agents/{name}/sessions/{id}/input", handleSendInput(h))
	// Agent-to-agent discovery and messaging (#723).
	// sessionDir caches discovery and indexes session -> agent (#741).
	sessionDir := newSessionDirectory(h)
	apiMux.HandleFunc("GET /api/v1/agent-sessions", handleListAgentSessions(sessionDir))
	apiMux.HandleFunc("POST /api/v1/sessions/{id}/messages", handleSendAgentMessage(h, sessionDir, newMessageLimiter()))

	var apiHandler http.Handler = apiMux
	if cfg.Auth.Mode == "token" {
		apiToken := cfg.Auth.ResolveToken()
		apiHandler = tokenAuth(apiToken)(apiMux)
	}
	apiHandler = maxBodyMiddleware(apiHandler)
	apiHandler = bodyReadDeadlineMiddleware(BodyReadTimeout)(apiHandler)
	apiHandler = rateLimiter(cfg.RateLimit)(apiHandler)
	apiHandler = metricsMiddleware(apiHandler)
	mux.Handle("/api/v1/", apiHandler)

	// Build version — unauthenticated so a stale deploy is visible without a
	// token. Registered on the outer mux: the more specific pattern takes
	// precedence over the auth-protected "/api/v1/" subtree.
	var versionHandler http.Handler = http.HandlerFunc(handleVersion(o.version, o.commitTime))
	versionHandler = rateLimiter(cfg.RateLimit)(versionHandler)
	versionHandler = metricsMiddleware(versionHandler)
	mux.Handle("GET /api/v1/version", versionHandler)

	// agentd config write endpoints — registered on the outer mux (more
	// specific than /api/v1/) because they use their own principal-token
	// authorization instead of the shared read token.
	cw := newConfigWriter(h, cfg, o.auditStore)
	writeMux := http.NewServeMux()
	writeMux.HandleFunc("PUT /api/v1/agents/{name}/config", cw.handleWrite)
	writeMux.HandleFunc("POST /api/v1/agents/{name}/config/revert", cw.handleRevert)
	var writeHandler http.Handler = cw.auth(writeMux)
	writeHandler = maxBodyMiddleware(writeHandler)
	writeHandler = bodyReadDeadlineMiddleware(BodyReadTimeout)(writeHandler)
	writeHandler = rateLimiter(cfg.RateLimit)(writeHandler)
	writeHandler = metricsMiddleware(writeHandler)
	mux.Handle("PUT /api/v1/agents/{name}/config", writeHandler)
	mux.Handle("POST /api/v1/agents/{name}/config/revert", writeHandler)

	// Terminal WebSocket — rate limited and auth-protected, but no body-read
	// deadline: setting a connection-level read deadline would kill live sessions.
	var terminalHandler http.Handler = http.HandlerFunc(proxy.HandleTerminalProxy(h, cfg.AllowedOrigins, cfg.Terminal.IdleTimeout, cfg.Terminal.ResolveToken()))
	if cfg.Auth.Mode == "token" {
		apiToken := cfg.Auth.ResolveToken()
		terminalHandler = tokenAuth(apiToken)(terminalHandler)
	}
	terminalHandler = rateLimiter(cfg.RateLimit)(terminalHandler)
	terminalHandler = metricsMiddleware(terminalHandler)
	mux.Handle("GET /ws/terminal/{agent_name}/{session_id}", terminalHandler)

	// Metrics endpoint — protected by API token auth when auth is enabled.
	var metricsHandler http.Handler = expvar.Handler()
	if cfg.Auth.Mode == "token" {
		apiToken := cfg.Auth.ResolveToken()
		metricsHandler = tokenAuth(apiToken)(metricsHandler)
	}
	mux.Handle("GET /debug/vars", metricsHandler)

	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)

	s := &Server{
		httpServer: &http.Server{
			Addr:              addr,
			Handler:           clientIPMiddleware(cfg.TrustedProxyNets)(mux),
			ReadHeaderTimeout: 10 * time.Second,
			// ReadTimeout is intentionally not set. Go's ReadTimeout applies to
			// the full net.Conn lifetime: setting it would kill long-lived
			// WebSocket connections (agent WS, terminal WS) once the timeout
			// fires. The same protection is achieved per-request for REST
			// endpoints via bodyReadDeadlineMiddleware (30 s), and the
			// ReadHeaderTimeout (10 s) covers the pre-body window.
			WriteTimeout: 35 * time.Second, // Must exceed rpcCallTimeout (30s)
		},
	}
	s.addr.Store(addr)
	return s
}

// Addr returns the server's listen address.
func (s *Server) Addr() string {
	if v := s.addr.Load(); v != nil {
		return v.(string)
	}
	return ""
}

// Start begins listening and serving.
func (s *Server) Start() error {
	ln, err := net.Listen("tcp", s.Addr())
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	addr := ln.Addr().String()
	s.addr.Store(addr)
	slog.Info("REST server listening", "addr", addr)
	return s.httpServer.Serve(ln)
}

// Stop gracefully shuts down the server.
func (s *Server) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.httpServer.Shutdown(ctx); err != nil {
		slog.Error("server shutdown error", "error", err)
	}
}
