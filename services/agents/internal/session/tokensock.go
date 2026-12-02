package session

// Token socket (#788).
//
// A session's messaging token must not sit in its environment: every session
// runs as the agentd user, so any session can read another's environment
// (ps eww on macOS, /proc/PID/environ on Linux). Instead agentd serves the
// token over a unix socket. The kernel tells agentd which process connected
// (peer credentials), and agentd follows that process's parent chain up to a
// session's agent process. The caller gets the token of the session it runs
// in, and no other. A process cannot make itself a descendant of another
// session's agent, so it cannot be handed that session's token.
//
// Same-uid processes can still read each other's memory with a debugger
// (ptrace, task_for_pid where allowed). That stays a documented limit: only
// separate uids would close it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/dokipen/claude-cadence/services/agents/internal/peercred"
)

const (
	// TokenSocketEnv is the env var naming the token socket in a session.
	TokenSocketEnv = "AGENTD_TOKEN_SOCKET"

	// TokenSocketPath is the HTTP path that returns the caller's token.
	TokenSocketPath = "/v1/session-token"

	// MaxTokenSocketPath is the longest socket path that fits in sun_path on
	// every supported platform (104 bytes on macOS, including the NUL).
	MaxTokenSocketPath = 103

	// maxAncestry bounds the parent chain walked from a caller to its
	// session's agent process.
	maxAncestry = 64
)

// errNotInSession is returned when a caller's parent chain reaches no live
// session agent.
var errNotInSession = errors.New("caller is not running inside an agentd session")

type connCtxKey struct{}

// tokenResponse is the JSON body returned by the token socket.
type tokenResponse struct {
	SessionID string `json:"session_id"`
	Token     string `json:"token"`
}

// ServeTokenSocket listens on the unix socket at path and serves session
// tokens until the returned stop function is called. path must be absolute
// and fit in sun_path. A stale socket left at path by an earlier agentd is
// replaced; any other file there is an error. New sessions get path in
// their environment as AGENTD_TOKEN_SOCKET. Call it before creating or
// restoring sessions.
func (m *Manager) ServeTokenSocket(path string) (stop func(), err error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("token socket path %q must be absolute", path)
	}
	if len(path) > MaxTokenSocketPath {
		return nil, fmt.Errorf("token socket path %q is longer than %d bytes", path, MaxTokenSocketPath)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("token socket dir: %w", err)
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("token socket path %q exists and is not a socket", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove stale token socket: %w", err)
		}
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("listen on token socket: %w", err)
	}
	// Owner-only. Callers are also checked by uid, so the short window
	// before the chmod admits nobody else.
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("chmod token socket: %w", err)
	}
	m.tokenSocket = path

	mux := http.NewServeMux()
	mux.HandleFunc(TokenSocketPath, m.handleSessionToken)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      10 * time.Second,
		MaxHeaderBytes:    8 << 10,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connCtxKey{}, c)
		},
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("token socket server stopped", "error", err)
		}
	}()
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = os.Remove(path)
	}, nil
}

func (m *Manager) handleSessionToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	uc, ok := r.Context().Value(connCtxKey{}).(*net.UnixConn)
	if !ok {
		http.Error(w, "not a unix socket connection", http.StatusInternalServerError)
		return
	}
	pid, uid, err := peercred.Get(uc)
	if err != nil {
		slog.Warn("token socket: cannot read peer credentials", "error", err)
		http.Error(w, "cannot identify caller", http.StatusForbidden)
		return
	}
	if uid != os.Geteuid() {
		slog.Warn("token socket: refused caller with another uid", "pid", pid, "uid", uid)
		http.Error(w, "caller runs as another user", http.StatusForbidden)
		return
	}
	sess, err := m.sessionForPID(pid)
	if err != nil {
		slog.Info("token socket: refused caller", "pid", pid, "reason", err)
		http.Error(w, errNotInSession.Error(), http.StatusForbidden)
		return
	}
	tok, err := m.SessionToken(sess.ID)
	if err != nil {
		slog.Error("token socket: cannot mint token", "id", sess.ID, "error", err)
		http.Error(w, "cannot mint session token", http.StatusInternalServerError)
		return
	}
	slog.Debug("token socket: served token", "id", sess.ID, "pid", pid)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(tokenResponse{SessionID: sess.ID, Token: tok})
}

// sessionForPID returns the live session whose agent process is pid or an
// ancestor of pid. The caller's identity (start time) is read before and
// after the walk; if pid exited or was reused meanwhile, the walk may describe
// another process, so it is refused.
func (m *Manager) sessionForPID(pid int) (*Session, error) {
	if pid <= 0 || m.procIdentity == nil || m.parentPID == nil {
		return nil, errNotInSession
	}
	before, err := m.procIdentity(pid)
	if err != nil {
		return nil, fmt.Errorf("caller identity: %w", err)
	}
	if before.Zombie || before.StartToken == "" {
		return nil, errors.New("caller has exited")
	}

	// Agent pids of live sessions. A pid claimed by two sessions (a
	// duplicate) matches neither.
	leaders := make(map[int]*Session)
	ambiguous := make(map[int]bool)
	for _, s := range m.store.List() {
		if s.AgentPID <= 0 || (s.State != StateRunning && s.State != StateCreating) {
			continue
		}
		if _, dup := leaders[s.AgentPID]; dup {
			ambiguous[s.AgentPID] = true
		}
		leaders[s.AgentPID] = s
	}

	var found *Session
	cur := pid
	for i := 0; i < maxAncestry && cur > 1; i++ {
		if s, ok := leaders[cur]; ok {
			if ambiguous[cur] {
				return nil, fmt.Errorf("agent pid %d is claimed by more than one session", cur)
			}
			if !m.agentIdentityConfirmed(s) {
				return nil, fmt.Errorf("session %s agent pid %d is not the process it spawned", s.ID, cur)
			}
			found = s
			break
		}
		ppid, err := m.parentPID(cur)
		if err != nil {
			return nil, fmt.Errorf("parent of pid %d: %w", cur, err)
		}
		if ppid == cur {
			break
		}
		cur = ppid
	}
	if found == nil {
		return nil, errNotInSession
	}

	after, err := m.procIdentity(pid)
	if err != nil || after != before {
		return nil, errors.New("caller exited during lookup")
	}
	return found, nil
}
