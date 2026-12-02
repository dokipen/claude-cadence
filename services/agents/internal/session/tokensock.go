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
// Pids can be reused, so every link is checked twice. The caller's identity
// (start time) is read when its connection is accepted and must still match
// when the request is handled, and each hop's parent pid and identity are
// read again after the walk: a process that exited mid-walk, and whose pid
// now names a process in another session, breaks the chain and is refused.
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

	// maxTokenLookups bounds concurrent lookups. On macOS each one forks
	// ps(1) a few times per ancestor; callers past the limit get 503.
	maxTokenLookups = 8
)

var (
	// errNotInSession is returned when a caller's parent chain reaches no
	// live session agent.
	errNotInSession = errors.New("caller is not running inside an agentd session")
	// errAgentMismatch marks a session whose recorded agent process cannot
	// be confirmed (pid reused, no start token, or another boot).
	errAgentMismatch = errors.New("session agent process cannot be confirmed")
)

type connCtxKey struct{}

// tokenConn is what the token socket learns about a connection when it is
// accepted: the connecting process and its identity at that moment.
type tokenConn struct {
	pid, uid int
	id       ProcIdentity
	err      error
}

// tokenResponse is the JSON body returned by the token socket.
type tokenResponse struct {
	SessionID string `json:"session_id"`
	Token     string `json:"token"`
}

// ServeTokenSocket listens on the unix socket at path and serves session
// tokens until the returned stop function is called. path must be absolute
// and fit in sun_path. A stale socket left at path by an earlier agentd is
// replaced; a socket another process still serves, or any other file, is
// an error. New sessions get path in their environment as
// AGENTD_TOKEN_SOCKET. Call it before creating or restoring sessions.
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
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			_ = c.Close()
			return nil, fmt.Errorf("token socket %q is served by another process (another agentd using the same session dir?)", path)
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
	m.tokenSem = make(chan struct{}, maxTokenLookups)

	mux := http.NewServeMux()
	mux.HandleFunc(TokenSocketPath, m.handleSessionToken)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      10 * time.Second,
		MaxHeaderBytes:    8 << 10,
		// Pin the caller when its connection is accepted, so a request sent
		// later (after the caller exited and its pid was reused) is refused.
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connCtxKey{}, m.identifyConn(c))
		},
	}
	// One request per connection: the pinned caller must be fresh.
	srv.SetKeepAlivesEnabled(false)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("token socket server stopped", "error", err)
		}
	}()
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			_ = srv.Close()
		}
		_ = os.Remove(path)
	}, nil
}

// identifyConn reads the peer credentials of c and the identity of the
// connecting process.
func (m *Manager) identifyConn(c net.Conn) tokenConn {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return tokenConn{err: errors.New("not a unix socket connection")}
	}
	pid, uid, err := peercred.Get(uc)
	if err != nil {
		return tokenConn{err: fmt.Errorf("peer credentials: %w", err)}
	}
	tc := tokenConn{pid: pid, uid: uid}
	if uid != os.Geteuid() || m.procParent == nil {
		return tc
	}
	if _, tc.id, err = m.procParent(pid); err != nil {
		tc.err = fmt.Errorf("caller identity: %w", err)
	}
	return tc
}

func (m *Manager) handleSessionToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tc, ok := r.Context().Value(connCtxKey{}).(tokenConn)
	if !ok || tc.err != nil {
		slog.Warn("token socket: cannot identify caller", "error", tc.err)
		http.Error(w, "cannot identify caller", http.StatusForbidden)
		return
	}
	if tc.uid != os.Geteuid() {
		slog.Warn("token socket: refused caller with another uid", "pid", tc.pid, "uid", tc.uid)
		http.Error(w, "caller runs as another user", http.StatusForbidden)
		return
	}
	select {
	case m.tokenSem <- struct{}{}:
		defer func() { <-m.tokenSem }()
	default:
		http.Error(w, "agentd is busy; retry", http.StatusServiceUnavailable)
		return
	}
	sess, err := m.sessionForPID(tc.pid, &tc.id)
	if err != nil {
		if errors.Is(err, errAgentMismatch) {
			slog.Warn("token socket: refused caller", "pid", tc.pid, "reason", err)
		} else {
			slog.Info("token socket: refused caller", "pid", tc.pid, "reason", err)
		}
		http.Error(w, errNotInSession.Error(), http.StatusForbidden)
		return
	}
	tok, err := m.SessionToken(sess.ID)
	if err != nil {
		slog.Error("token socket: cannot mint token", "id", sess.ID, "error", err)
		http.Error(w, "cannot mint session token", http.StatusInternalServerError)
		return
	}
	slog.Debug("token socket: served token", "id", sess.ID, "pid", tc.pid)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(tokenResponse{SessionID: sess.ID, Token: tok})
}

// procHop is one link of a caller's parent chain.
type procHop struct {
	pid, ppid int
	id        ProcIdentity
}

// sessionForPID returns the live session whose agent process is pid or an
// ancestor of pid. pinned, when non-nil, is pid's identity when it
// connected; a different process now holding pid is refused. After the walk
// every hop's parent pid and identity are read again; if any changed (a
// process exited and its pid was reused mid-walk) the chain may lead into
// another session, so it is refused.
func (m *Manager) sessionForPID(pid int, pinned *ProcIdentity) (*Session, error) {
	if pid <= 1 || m.procParent == nil || m.procIdentity == nil {
		return nil, errNotInSession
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
	var hops []procHop
	cur := pid
	for i := 0; i < maxAncestry && found == nil; i++ {
		if s, ok := leaders[cur]; ok {
			if ambiguous[cur] {
				return nil, fmt.Errorf("agent pid %d is claimed by more than one session", cur)
			}
			if !m.agentIdentityConfirmed(s) {
				return nil, fmt.Errorf("session %s agent pid %d: %w", s.ID, cur, errAgentMismatch)
			}
			if cur == pid && pinned != nil && pinned.StartToken != s.AgentStartToken {
				return nil, errors.New("caller exited before its request was handled")
			}
			found = s
			break
		}
		ppid, id, err := m.procParent(cur)
		if err != nil {
			return nil, fmt.Errorf("pid %d: %w", cur, err)
		}
		if id.Zombie || id.StartToken == "" {
			return nil, fmt.Errorf("pid %d has exited", cur)
		}
		if cur == pid && pinned != nil && id != *pinned {
			return nil, errors.New("caller exited before its request was handled")
		}
		hops = append(hops, procHop{pid: cur, ppid: ppid, id: id})
		if ppid <= 1 || ppid == cur {
			break
		}
		cur = ppid
	}
	if found == nil {
		return nil, errNotInSession
	}

	for _, h := range hops {
		ppid, id, err := m.procParent(h.pid)
		if err != nil || ppid != h.ppid || id != h.id {
			return nil, fmt.Errorf("parent chain changed at pid %d during lookup", h.pid)
		}
	}
	if !m.agentIdentityConfirmed(found) {
		return nil, fmt.Errorf("session %s agent pid %d: %w", found.ID, found.AgentPID, errAgentMismatch)
	}
	return found, nil
}
