package session

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"text/template"
	"time"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/git"
	"github.com/dokipen/claude-cadence/services/agents/internal/pty"
	"github.com/dokipen/claude-cadence/services/agents/internal/vault"
	"github.com/google/uuid"
)

var (
	envKeyRe      = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	sessionNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._~-]*$`)
)

// Manager orchestrates session lifecycle using Store and pty.PTYManager.
type Manager struct {
	store         *Store
	pty           *pty.PTYManager
	git           *git.Client
	vault         *vault.Client
	profiles      map[string]config.Profile
	maxSessions   int
	hubAPIURL     string // injected into sessions as AGENT_HUB_URL when non-empty
	hubAgentName  string // this agentd's hub name, bound into messaging tokens (#739)
	tokenSocket   string // token socket path, injected into sessions as AGENTD_TOKEN_SOCKET (#788)
	tokenMu       sync.Mutex
	msgTokens     map[string]string          // session ID -> messaging token, in memory only (#788)
	procParent    func(pid int) (int, ProcIdentity, error) // parent pid + identity; injectable; nil makes the token socket refuse every caller
	tokenSem      chan struct{}                            // bounds concurrent token socket lookups
	credentialEnv map[string]bool            // agentd's own credential env vars, stripped from inherited session env
	ptyHasSession func(id string) bool       // injectable for tests; defaults to checking pty.PID
	processAlive  func(pid int) bool
	procIdentity  func(pid int) (ProcIdentity, error) // injectable; nil disables identity/zombie checks
	// bootID identifies the current boot (read once by NewManager; it cannot
	// change while agentd runs). Empty when unavailable.
	bootID string
	// startedAt is when this agentd process created the manager (its start
	// time, for StaleNetwork). Live sessions created earlier survived a
	// restart through their pty-holder.
	startedAt  time.Time
	noPTYHold  time.Duration // max time a live-PID session may lack a PTY handle; 0 = unlimited
	noPTYMu    sync.Mutex
	noPTYSince map[string]time.Time // session ID -> first time seen live without a PTY handle
	// identCacheTTL is how long a procIdentity result is reused per PID
	// (0 disables caching; NewManager sets defaultIdentCacheTTL).
	identCacheTTL time.Duration
	identMu       sync.Mutex
	identCache    map[int]identCacheEntry
	identWarned   map[string]struct{} // session ID + PID already warned about a lookup failure
	// killProcessGroup SIGKILLs the process group led by pid (injectable for
	// tests; defaults to killProcessGroupDefault). Callers must confirm the
	// process identity (agentIdentityConfirmed) first. nil disables killing.
	killProcessGroup func(pid int) error
	// listSessionMembers, sessionMarker and killVerified back
	// reapSessionJobs (injectable for tests; NewManager sets the platform
	// defaults). Any of them nil disables the session-job scan.
	listSessionMembers func(leader int) ([]sessionMember, error)
	sessionMarker      func(pid int, sessionID string) (bool, error)
	killVerified       func(pid int, verify func() bool) error
	// Job anchors identify session jobs where their environment cannot be
	// read (macOS, see jobanchors_unix.go). anchorMu guards jobAnchors and
	// anchorsRefreshed. jobAnchors maps session ID to its anchor snapshot;
	// nil disables anchors. listMembersOf lists the members of several
	// sessions in one scan; nil falls back to listSessionMembers per leader.
	anchorMu         sync.Mutex
	jobAnchors       map[string]*jobAnchorSet
	anchorsRefreshed time.Time
	anchorRefreshing atomic.Bool // a refreshJobAnchorsAsync goroutine is running
	listMembersOf    func(leaders []int) (map[int][]sessionMember, error)
	ptyReconnect     func(id, holderSocket string, pid, holderPID int) error // injectable for tests; defaults to m.pty.Reconnect
	// reconnectTried rate-limits holder reconnect retries from reconcile for
	// restored sessions whose first reconnect failed.
	reconnectMu       sync.Mutex
	reconnectTried    map[string]time.Time
	reconnectInFlight map[string]bool       // a background retry is running for the session
	ptyDestroy        func(id string) error // injectable for tests; defaults to m.pty.Destroy
	ptyRelease        func(id string) error // injectable for tests; defaults to m.pty.Release
	// ptyOwnsProcess reports whether the PTY handle for id spawned its process
	// in this agentd run (injectable for tests; defaults to
	// m.pty.OwnsProcess, or false without a PTY manager or when nil).
	ptyOwnsProcess func(id string) bool
}

// reservedEnvKeys are set by agentd itself and cannot be supplied via request
// env (matched case-insensitively). AGENT_HUB_URL is reserved even without a
// hub, so a request can never point agent-hub-mcp at another host.
// CADENCE_API_URL is reserved for the same reason: agent-hub-mcp falls back to
// it when AGENT_HUB_URL is absent (#759). agentd never sets it; an inherited
// or Vault-provided value still reaches the session.
var reservedEnvKeys = map[string]bool{
	"AGENTD_SESSION_ID":    true,
	"AGENT_HUB_URL":        true,
	"CADENCE_API_URL":      true,
	"AGENTD_SESSION_TOKEN": true, // SessionTokenEnv (#739); no longer set, still reserved and stripped (#788)
	"AGENTD_TOKEN_SOCKET":  true, // TokenSocketEnv (#788)
}

// dropEnvKeys returns env without entries whose key is one of keys.
func dropEnvKeys(env []string, keys ...string) []string {
	out := env[:0:0]
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		drop := false
		for _, d := range keys {
			if k == d {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, e)
		}
	}
	return out
}

// SetHubAPIURL sets the hub REST base URL injected into new sessions as
// AGENT_HUB_URL. An empty string disables injection.
func (m *Manager) SetHubAPIURL(u string) {
	m.hubAPIURL = u
}

// SetHubAgentName sets the name this agentd registers with the hub under.
// It is bound into each messaging token minted from now on so the hub asks
// only this agent to verify it (#739). Tokens are minted in memory, so after
// a restart under a new name sessions get tokens naming the new one (#788).
func (m *Manager) SetHubAgentName(name string) {
	m.hubAgentName = name
}

// SetCredentialEnvVars sets the names of agentd's own credential env vars
// (config.Config.CredentialEnvVars). New sessions do not inherit them from
// agentd's environment unless their profile lists them in inherit_env. Vault
// secrets and request env may still set them explicitly. Names match exactly.
func (m *Manager) SetCredentialEnvVars(names []string) {
	set := make(map[string]bool, len(names))
	for _, n := range names {
		if n != "" {
			set[n] = true
		}
	}
	m.credentialEnv = set
}

// inheritedEnv returns environ minus the credential env vars the profile has
// not opted into via inherit_env.
func (m *Manager) inheritedEnv(environ []string, profile config.Profile) []string {
	if len(m.credentialEnv) == 0 {
		return environ
	}
	allowed := make(map[string]bool, len(profile.InheritEnv))
	for _, k := range profile.InheritEnv {
		allowed[k] = true
	}
	out := make([]string, 0, len(environ))
	for _, e := range environ {
		k, _, _ := strings.Cut(e, "=")
		if m.credentialEnv[k] && !allowed[k] {
			continue
		}
		out = append(out, e)
	}
	return out
}

// NewManager creates a new session Manager.
// gitClient may be nil if no profiles use repos.
// vaultClient may be nil if no profiles use vault secrets.
// maxSessions is the maximum number of concurrent sessions; 0 means unlimited.
func NewManager(store *Store, ptyManager *pty.PTYManager, gitClient *git.Client, vaultClient *vault.Client, profiles map[string]config.Profile, maxSessions int) *Manager {
	m := &Manager{
		store:       store,
		pty:         ptyManager,
		git:         gitClient,
		vault:       vaultClient,
		profiles:    profiles,
		maxSessions: maxSessions,
		startedAt:   time.Now(),
	}
	if ptyManager != nil {
		m.ptyHasSession = func(id string) bool {
			_, err := ptyManager.PID(id)
			return err == nil
		}
		m.ptyOwnsProcess = ptyManager.OwnsProcess
	} else {
		m.ptyHasSession = func(id string) bool { return false }
		m.ptyOwnsProcess = func(id string) bool { return false }
	}
	m.processAlive = isProcessAlive
	m.procIdentity = readProcIdentity
	m.procParent = readProcParent
	m.bootID = currentBootID()
	m.noPTYSince = make(map[string]time.Time)
	m.identCacheTTL = defaultIdentCacheTTL
	m.killProcessGroup = killProcessGroupDefault
	m.listSessionMembers = listSessionMembersDefault
	m.sessionMarker = hasSessionMarkerDefault
	m.killVerified = killVerifiedDefault
	if useJobAnchors {
		m.jobAnchors = make(map[string]*jobAnchorSet)
		m.sessionMarker = m.anchoredSessionJob
		m.listMembersOf = listMembersOfDefault
	}
	if ptyManager != nil {
		m.ptyReconnect = func(id, holderSocket string, pid, holderPID int) error {
			return m.pty.Reconnect(id, holderSocket, pid, holderPID)
		}
	} else {
		m.ptyReconnect = func(id, holderSocket string, pid, holderPID int) error {
			return fmt.Errorf("pty manager not configured")
		}
	}
	if ptyManager != nil {
		m.ptyDestroy = func(id string) error {
			return m.pty.Destroy(id)
		}
	} else {
		m.ptyDestroy = func(id string) error { return nil }
	}
	if ptyManager != nil {
		m.ptyRelease = ptyManager.Release
	} else {
		m.ptyRelease = func(id string) error { return nil }
	}
	return m
}

// CreateRequest holds the parameters for creating a session.
type CreateRequest struct {
	AgentProfile string
	SessionName  string
	BaseRef      string
	Env          map[string]string
	ExtraArgs    []string
}

const (
	maxExtraArgs      = 64
	maxExtraArgLen    = 4096
	maxSessionNameLen = 255
	maxEnvVarValueLen = 4096
	maxEnvVarCount    = 64
)

// Create validates inputs, creates PTY session, starts command, returns Session.
func (m *Manager) Create(req CreateRequest) (*Session, error) {
	// Validate ExtraArgs limits and content.
	if len(req.ExtraArgs) > maxExtraArgs {
		return nil, &Error{Code: ErrInvalidArgument, Message: fmt.Sprintf("too many extra_args: %d (max %d)", len(req.ExtraArgs), maxExtraArgs)}
	}
	for i, arg := range req.ExtraArgs {
		if len(arg) > maxExtraArgLen {
			return nil, &Error{Code: ErrInvalidArgument, Message: fmt.Sprintf("extra_args[%d] too long: %d bytes (max %d)", i, len(arg), maxExtraArgLen)}
		}
		if strings.ContainsRune(arg, '\x00') {
			return nil, &Error{Code: ErrInvalidArgument, Message: fmt.Sprintf("extra_args[%d] contains null byte", i)}
		}
	}

	// Validate env var count.
	if len(req.Env) > maxEnvVarCount {
		return nil, &Error{Code: ErrInvalidArgument, Message: fmt.Sprintf("too many env vars: %d (max %d)", len(req.Env), maxEnvVarCount)}
	}

	// Validate profile exists.
	profile, ok := m.profiles[req.AgentProfile]
	if !ok {
		return nil, &Error{Code: ErrNotFound, Message: fmt.Sprintf("profile %q not found", req.AgentProfile)}
	}

	// Validate name characters (URL path-safe) for caller-supplied names.
	// Auto-generated names ("<profile>-<uuid>") are always URL-path-safe.
	if req.SessionName != "" && !sessionNameRe.MatchString(req.SessionName) {
		return nil, &Error{Code: ErrInvalidArgument, Message: "session name contains invalid characters: must match [a-zA-Z0-9._~-]+"}
	}

	// Auto-generate name if empty.
	sessionName := req.SessionName
	if sessionName == "" {
		sessionName = fmt.Sprintf("%s-%s", req.AgentProfile, uuid.New().String())
	}

	// Validate name length.
	if len(sessionName) > maxSessionNameLen {
		return nil, &Error{Code: ErrInvalidArgument, Message: "session name must be 255 characters or fewer"}
	}

	// Validate baseRef before any state changes.
	if err := git.ValidateRef(req.BaseRef); err != nil {
		return nil, &Error{Code: ErrInvalidArgument, Message: fmt.Sprintf("invalid base_ref: %v", err)}
	}

	sessionID := uuid.New().String()
	profileType := profile.Type
	if profileType == "" {
		profileType = "agent"
	}
	// The session's messaging token (#739) is minted later, when a process
	// in the session first asks the token socket for it (#788).
	sess := &Session{
		ID:           sessionID,
		Name:         sessionName,
		AgentProfile: req.AgentProfile,
		ProfileType:  profileType,
		State:        StateCreating,
		CreatedAt:    time.Now(),
	}
	if err := m.store.TryAdd(sess, m.maxSessions); err != nil {
		return nil, err
	}

	// Fetch Vault secrets if the profile has a vault_secret path.
	var gitCreds *git.Credentials
	var vaultSecrets map[string]interface{}
	if profile.VaultSecret != "" {
		if m.vault == nil {
			errMsg := "vault client not configured but profile requires vault_secret"
			_ = m.store.Transition(sessionID, StateError, func(s *Session) {
				s.ErrorMessage = errMsg
			})
			sess, getErr := m.mustGet(sessionID)
			if getErr != nil {
				return nil, fmt.Errorf("%s; %w", errMsg, getErr)
			}
			return sess, &Error{Code: ErrInternal, Message: errMsg}
		}

		secrets, err := m.vault.GetSecret(profile.VaultSecret)
		if err != nil {
			errMsg := fmt.Sprintf("failed to fetch vault secret: %v", err)
			_ = m.store.Transition(sessionID, StateError, func(s *Session) {
				s.ErrorMessage = errMsg
			})
			sess, getErr := m.mustGet(sessionID)
			if getErr != nil {
				return nil, fmt.Errorf("%s; %w", errMsg, getErr)
			}
			return sess, &Error{Code: ErrInternal, Message: errMsg}
		}
		vaultSecrets = secrets

		// Extract git credentials from the secret data.
		gitCreds = &git.Credentials{}
		if token, ok := secrets["token"].(string); ok {
			gitCreds.Token = token
		}
		if sshKey, ok := secrets["ssh_key"].(string); ok {
			gitCreds.SSHKey = sshKey
		}
	}

	// If the profile has a repo, clone/pull and start the session in the clone root.
	// Agents create their own worktrees via /new-work.
	workdir := "/"
	if profile.Repo != "" {
		if m.git == nil {
			errMsg := "git client not configured but profile requires a repo"
			_ = m.store.Transition(sessionID, StateError, func(s *Session) {
				s.ErrorMessage = errMsg
			})
			sess, getErr := m.mustGet(sessionID)
			if getErr != nil {
				return nil, fmt.Errorf("%s; %w", errMsg, getErr)
			}
			return sess, &Error{Code: ErrInternal, Message: errMsg}
		}

		cloneDir, err := m.git.EnsureClone(profile.Repo, gitCreds)
		if err != nil {
			errMsg := fmt.Sprintf("failed to clone repo: %v", err)
			_ = m.store.Transition(sessionID, StateError, func(s *Session) {
				s.ErrorMessage = errMsg
			})
			sess, getErr := m.mustGet(sessionID)
			if getErr != nil {
				return nil, fmt.Errorf("%s; %w", errMsg, getErr)
			}
			return sess, &Error{Code: ErrInternal, Message: errMsg}
		}

		workdir = cloneDir
		_, _ = m.store.Update(sessionID, func(s *Session) {
			s.RepoURL = profile.Repo
		})
	}

	// Render command template.
	cmdStr, err := m.renderCommand(profile.Command, sess, req.ExtraArgs, profile.PluginDir)
	if err != nil {
		errMsg := fmt.Sprintf("failed to render command: %v", err)
		_ = m.store.Transition(sessionID, StateError, func(s *Session) {
			s.ErrorMessage = errMsg
		})
		retSess, getErr := m.mustGet(sessionID)
		if getErr != nil {
			return nil, fmt.Errorf("%s; %w", errMsg, getErr)
		}
		return retSess, &Error{Code: ErrInternal, Message: errMsg}
	}

	// Build env slice for PTY (format: "KEY=VALUE").
	// Start from the daemon's own environment so PATH, HOME, etc. are
	// inherited. Vault secrets and request env vars override anything inherited.
	// TERM is defaulted to xterm-256color below if not already present.
	// agentd's own credential env vars (hub/auth/vault tokens) are dropped
	// unless the profile opts in with inherit_env (#759).
	envSlice := m.inheritedEnv(os.Environ(), profile)

	// Vault secrets as env vars.
	if vaultSecrets != nil {
		for k, v := range vaultSecrets {
			envKey := strings.ToUpper(k)
			if !envKeyRe.MatchString(envKey) {
				slog.Warn("skipping vault secret with invalid env key", "key", k)
				continue
			}
			strVal := fmt.Sprintf("%v", v)
			if len(strVal) > maxEnvVarValueLen {
				slog.Warn("skipping vault secret with over-length value", "key", k, "len", len(strVal), "max", maxEnvVarValueLen)
				continue
			}
			if strings.ContainsRune(strVal, '\x00') {
				slog.Warn("skipping vault secret with null byte in value", "key", k)
				continue
			}
			envSlice = append(envSlice, fmt.Sprintf("%s=%s", envKey, strVal))
		}
	}

	// Request env vars (validate keys before creating session).
	for k, v := range req.Env {
		if reservedEnvKeys[strings.ToUpper(k)] {
			errMsg := fmt.Sprintf("env var key %q is reserved and cannot be set via request env", k)
			_ = m.store.Transition(sessionID, StateError, func(s *Session) {
				s.ErrorMessage = errMsg
			})
			retSess, getErr := m.mustGet(sessionID)
			if getErr != nil {
				return nil, fmt.Errorf("%s; %w", errMsg, getErr)
			}
			return retSess, &Error{Code: ErrInvalidArgument, Message: errMsg}
		}
		if !envKeyRe.MatchString(k) {
			errMsg := fmt.Sprintf("invalid env var key: %q", k)
			_ = m.store.Transition(sessionID, StateError, func(s *Session) {
				s.ErrorMessage = errMsg
			})
			retSess, getErr := m.mustGet(sessionID)
			if getErr != nil {
				return nil, fmt.Errorf("%s; %w", errMsg, getErr)
			}
			return retSess, &Error{Code: ErrInvalidArgument, Message: errMsg}
		}
		if len(v) > maxEnvVarValueLen {
			errMsg := fmt.Sprintf("env var value for key %q too long: %d bytes (max %d)", k, len(v), maxEnvVarValueLen)
			_ = m.store.Transition(sessionID, StateError, func(s *Session) {
				s.ErrorMessage = errMsg
			})
			retSess, getErr := m.mustGet(sessionID)
			if getErr != nil {
				return nil, fmt.Errorf("%s; %w", errMsg, getErr)
			}
			return retSess, &Error{Code: ErrInvalidArgument, Message: errMsg}
		}
		if strings.ContainsRune(v, '\x00') {
			errMsg := fmt.Sprintf("env var value for key %q contains invalid character", k)
			_ = m.store.Transition(sessionID, StateError, func(s *Session) {
				s.ErrorMessage = errMsg
			})
			retSess, getErr := m.mustGet(sessionID)
			if getErr != nil {
				return nil, fmt.Errorf("%s; %w", errMsg, getErr)
			}
			return retSess, &Error{Code: ErrInvalidArgument, Message: errMsg}
		}
		envSlice = append(envSlice, fmt.Sprintf("%s=%s", k, v))
	}

	// Default TERM to xterm-256color if not set — agentd runs as a systemd
	// service with no TERM in its environment, and terminal programs like vim
	// require a valid TERM to function.
	hasTERM := false
	for _, e := range envSlice {
		if strings.HasPrefix(e, "TERM=") {
			hasTERM = true
			break
		}
	}
	if !hasTERM {
		envSlice = append(envSlice, "TERM=xterm-256color")
	}

	// Inject AGENTD_SESSION_ID so agents running inside the session can reference
	// their own session ID for traceability and resumption via `claude --resume`.
	// Background jobs inherit it; reapSessionJobs relies on that to find a
	// session's jobs once its leader has exited.
	envSlice = append(envSlice, sessionMarkerEnv+"="+sessionID)

	// The messaging token is never put in the env, where other sessions of
	// the same uid could read it (#788). Drop any inherited or vault value
	// of it, and point the session at the token socket instead. Appended
	// last, like AGENTD_SESSION_ID, so nothing can override it.
	envSlice = dropEnvKeys(envSlice, SessionTokenEnv, TokenSocketEnv)
	if m.tokenSocket != "" {
		envSlice = append(envSlice, TokenSocketEnv+"="+m.tokenSocket)
	}

	// Inject AGENT_HUB_URL (hub REST base) so agent-hub-mcp can reach the hub
	// without per-profile config. Appended last so it overrides inherited and
	// vault values. HUB_API_TOKEN is deliberately not injected.
	if m.hubAPIURL != "" {
		envSlice = append(envSlice, fmt.Sprintf("AGENT_HUB_URL=%s", m.hubAPIURL))
	}

	// Build PTY command: wrap the shell command string via bash -c so that
	// the rendered cmdStr (which may include shell operators) is interpreted
	// correctly. Prepend `trap '' HUP` so the wrapper ignores SIGHUP. This does
	// not keep Node-based agents alive when the master closes (Node resets
	// inherited dispositions and exits on EOF/EIO from a hung-up tty); sessions
	// survive agentd restarts because a PTY holder keeps the master open (#700).
	command := []string{"bash", "-c", "trap '' HUP; " + cmdStr}

	slog.Debug("launching session command", "session", sessionID, "name", req.SessionName, "command", cmdStr, "cwd", workdir)

	// Create PTY session. Use sessionID (UUID) as the PTY key so all
	// subsequent lookups (Destroy, PID, Has) resolve to the same entry.
	if err := m.pty.Create(sessionID, workdir, command, envSlice, 0, 0); err != nil {
		// Remove the session from the store immediately so the cap slot is
		// freed. The session was never fully created, so leaving it as
		// StateError would permanently occupy a cap slot (TTL=0 means no
		// cleanup) and reintroduce the DoS surface.
		m.store.Delete(sessionID)
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("failed to create PTY session: %v", err)}
	}

	// Capture the slave PTY path so it can be persisted and used to reconnect
	// the PTY on daemon restart if the process is still alive.
	ptySlavePath := m.pty.GetSlavePath(sessionID)
	holderSocket, holderPID := m.pty.HolderInfo(sessionID)

	// Get PID of the child process.
	// If the command exited immediately (e.g., fast-exit profile), the PTY
	// session may already be gone. Mark as stopped in that case.
	pid, err := m.pty.PID(sessionID)
	if err != nil {
		slog.Debug("session command exited immediately after launch", "session", sessionID, "name", req.SessionName, "command", cmdStr, "cwd", workdir)
		slog.Info("session command exited immediately", "session", sessionID, "error", err)
		_ = m.pty.Destroy(sessionID)
		_ = m.store.Transition(sessionID, StateStopped, func(s *Session) {
			s.StoppedAt = time.Now()
		})
		sess, getErr := m.mustGet(sessionID)
		if getErr != nil {
			return nil, &Error{Code: ErrInternal, Message: getErr.Error()}
		}
		return sess, nil
	}

	slog.Debug("session command running", "session", sessionID, "name", req.SessionName, "pid", pid)

	// Capture the start token and persist it together with the PID while the
	// session is still Creating, so a daemon crash before the Running
	// transition leaves a record that RestoreFromPersister can positively
	// identify before killing the orphan.
	startToken := m.captureStartToken(sessionID, pid)
	bootID := ""
	if startToken != "" {
		bootID = m.bootID
	}
	_, _ = m.store.Update(sessionID, func(s *Session) {
		s.AgentPID = pid
		s.AgentStartToken = startToken
		s.AgentBootID = bootID
		s.PTYSlavePath = ptySlavePath
		s.HolderSocket = holderSocket
		s.HolderPID = holderPID
	})
	if err := m.store.Transition(sessionID, StateRunning, func(s *Session) {
		s.AgentPID = pid
		s.AgentStartToken = startToken
		s.AgentBootID = bootID
		s.WebsocketURL = ""
		s.PTYSlavePath = ptySlavePath
		s.HolderSocket = holderSocket
		s.HolderPID = holderPID
	}); err != nil {
		// Something else (Destroy, Cleaner) took ownership of the session; it
		// is responsible for store cleanup. Never return a nil-error stopped
		// session while the PTY process is alive.
		slog.Error("create: failed to transition session to running",
			"id", sessionID, "name", req.SessionName, "pid", pid, "error", err)
		_ = m.pty.Destroy(sessionID)
		return nil, &Error{Code: ErrInternal, Message: fmt.Sprintf("session %s failed to reach running state: %v", sessionID, err)}
	}

	sess, getErr := m.mustGet(sessionID)
	if getErr != nil {
		return nil, &Error{Code: ErrInternal, Message: getErr.Error()}
	}
	return sess, nil
}

// Get returns a session by ID, reconciling state with PTY reality.
func (m *Manager) Get(id string) (*Session, error) {
	sess, ok := m.store.Get(id)
	if !ok {
		return nil, &Error{Code: ErrNotFound, Message: fmt.Sprintf("session %q not found", id)}
	}

	m.reconcile(sess)
	return sess, nil
}

// List returns all sessions, optionally filtered by profile. Reconciles each.
func (m *Manager) List(profileFilter string) ([]*Session, error) {
	all := m.store.List()
	var result []*Session
	for _, sess := range all {
		if profileFilter != "" && sess.AgentProfile != profileFilter {
			continue
		}
		m.reconcile(sess)
		result = append(result, sess)
	}
	return result, nil
}

// Destroy kills the PTY session and removes from store.
func (m *Manager) Destroy(id string, force bool) error {
	sess, ok := m.store.Get(id)
	if !ok {
		return &Error{Code: ErrNotFound, Message: fmt.Sprintf("session %q not found", id)}
	}

	// Reconcile first.
	m.reconcile(sess)

	if sess.State == StateRunning && !force {
		return &Error{Code: ErrFailedPrecondition, Message: fmt.Sprintf(
			"session %q is running; stop it first, or retry with force=true (DELETE ...?force=true) to kill its process group and remove it",
			sess.ID)}
	}

	if err := m.store.Transition(id, StateDestroying); err != nil {
		var sessErr *Error
		if errors.As(err, &sessErr) && sessErr.Code == ErrNotFound {
			// Concurrent cleaner already removed the session; postcondition satisfied.
			return nil
		}
		var transErr *InvalidTransitionError
		if errors.As(err, &transErr) && transErr.To == StateDestroying {
			// A concurrent Destroy() already claimed this session; postcondition satisfied.
			return nil
		}
		return err
	}

	// Kill the agent's whole process group and tear down the PTY. The order
	// depends on who owns the process:
	//
	//   - Handle spawned by this agentd run (ptyOwnsProcess): ptyDestroy first.
	//     The PTY manager's killGroup is race-safe (guarded by reapMu/reaping,
	//     it never signals a PID that has already been reaped) and it reaps
	//     the leader, so the reapAgentGroup that follows is a no-op backstop:
	//     its identity check finds no matching process.
	//   - Handle reattached to a PTY holder after a restart (agentd is not the
	//     child's parent) or no handle at all: reapAgentGroup first, while the leader is still alive and its
	//     identity can be confirmed. Closing the PTY master first would SIGHUP
	//     the leader; it could exit and be reaped by init, the identity check
	//     would then fail, and children ignoring SIGHUP would survive.
	//
	// This also applies to forced destroys of Error/Stopped records whose
	// process lingers: once the record is gone the process must not outlive it.
	//
	// Where jobs are identified by anchors (macOS), take a fresh snapshot
	// first, while the leader may still be alive: jobs started since the last
	// periodic snapshot are then covered too.
	m.recordJobAnchors(sess)
	ownsProcess := m.ptyOwnsProcess != nil && m.ptyOwnsProcess(sess.ID)
	if !ownsProcess {
		m.reapAgentGroup(sess, "destroy")
	}
	if m.ptyDestroy != nil {
		if err := m.ptyDestroy(sess.ID); err != nil {
			if errors.Is(err, pty.ErrSessionNotFound) && sess.HolderSocket != "" && m.pty != nil {
				// Restored session whose holder never reconnected: the holder
				// may still be running the agent. Stop it so it is not orphaned.
				m.pty.KillHolder(sess.HolderSocket)
			} else {
				slog.Warn("failed to destroy PTY session", "session", sess.ID, "error", err)
			}
		}
	}
	if ownsProcess {
		m.reapAgentGroup(sess, "destroy")
	}

	if sess.WorktreePath != "" && m.git != nil {
		if err := m.git.RemoveWorktree(sess.WorktreePath); err != nil {
			slog.Warn("failed to remove worktree on session destroy", "session", sess.ID, "worktree", sess.WorktreePath, "error", err)
		}
	}

	m.store.Delete(id)
	m.forgetSession(sess)
	return nil
}

// SetWorktreePath sets the WorktreePath field on a session. It is used in
// tests and by external callers (e.g. the /new-work skill) that need to
// record a worktree path after the session has been created so that Destroy
// can clean it up.
func (m *Manager) SetWorktreePath(id, path string) error {
	found, err := m.store.Update(id, func(s *Session) {
		s.WorktreePath = path
	})
	if err != nil {
		return err
	}
	if !found {
		return &Error{Code: ErrNotFound, Message: fmt.Sprintf("session %q not found", id)}
	}
	return nil
}

func (m *Manager) reconcile(sess *Session) {
	if sess.State != StateRunning && sess.State != StateCreating {
		return
	}

	// A StateCreating session with no PID yet is exclusively owned by the
	// in-flight Create goroutine (it has not reached pty.Create). Reconciling
	// it would move it to StateStopped and make Create's Creating -> Running
	// transition fail. Stuck creates are handled by the Cleaner via
	// creating_session_ttl.
	if sess.State == StateCreating && sess.AgentPID == 0 {
		return
	}

	now := time.Now()

	// Check if PTY session still exists.
	ptyExists := m.ptyHasSession(sess.ID)
	if !ptyExists {
		m.retryHolderReconnect(sess, now)
		// A missing PTY handle does not mean the agent exited: after a daemon
		// restart (restoredFromDisk) or a lost handle the agent process may
		// still be alive. Only mark Stopped when the process is dead or has no
		// PID (AgentPID == 0 means the process never started).
		if m.agentAlive(sess) {
			if !m.noPTYHoldExpired(sess, now) {
				return
			}
			// Hold expired: move to Error (not Stopped) so recoverIfAlive,
			// which only resurrects Stopped sessions, cannot flip it back to
			// Running on the next tick. The process is deliberately not
			// killed; the cleaner reaps the record under error_session_ttl.
			slog.Warn("session held live without a PTY handle beyond max hold; marking error",
				"id", sess.ID, "name", sess.Name, "pid", sess.AgentPID, "hold", m.noPTYHold)
			m.clearNoPTY(sess.ID)
			errMsg := fmt.Sprintf("agent process alive but no PTY handle for longer than %s", m.noPTYHold)
			if err := m.store.Transition(sess.ID, StateError, func(s *Session) {
				s.StoppedAt = now
				s.ErrorMessage = errMsg
			}); err == nil {
				sess.State = StateError
				sess.StoppedAt = now
				sess.ErrorMessage = errMsg
			} else {
				slog.Warn("reconcile: unexpected transition rejection", "id", sess.ID, "error", err)
			}
			return
		}
		m.clearNoPTY(sess.ID)
		if err := m.store.Transition(sess.ID, StateStopped, func(s *Session) {
			s.StoppedAt = now
		}); err == nil {
			sess.State = StateStopped
			sess.StoppedAt = now
		} else {
			slog.Warn("reconcile: unexpected transition rejection", "id", sess.ID, "error", err)
		}
		return
	}

	m.clearNoPTY(sess.ID)
	if sess.AgentPID > 0 && !m.agentAlive(sess) {
		if err := m.store.Transition(sess.ID, StateStopped, func(s *Session) {
			s.StoppedAt = now
		}); err == nil {
			sess.State = StateStopped
			sess.StoppedAt = now
		} else {
			slog.Warn("reconcile: unexpected transition rejection", "id", sess.ID, "error", err)
		}
		return
	}
}

// holderReconnectRetry is the minimum gap between reconnect attempts that
// reconcile makes for a live session whose holder is not attached.
const holderReconnectRetry = 30 * time.Second

// retryHolderReconnect starts a new holder reconnect attempt, in the
// background, for a live session that has a holder socket but no PTY handle
// (its reconnect at restore failed, e.g. a slow holder). Attempts are
// rate-limited per session and at most one runs at a time. A dial can take
// up to the holder dial timeout, and reconcile runs inside Get, List and
// Destroy, so it never waits for the attempt; a later reconcile sees the
// handle. Until then the session is covered by the no-PTY hold.
func (m *Manager) retryHolderReconnect(sess *Session, now time.Time) {
	if sess.HolderSocket == "" || sess.State != StateRunning || m.ptyReconnect == nil || !m.agentAlive(sess) {
		return
	}
	m.reconnectMu.Lock()
	if m.reconnectTried == nil {
		m.reconnectTried = make(map[string]time.Time)
		m.reconnectInFlight = make(map[string]bool)
	}
	if m.reconnectInFlight[sess.ID] {
		m.reconnectMu.Unlock()
		return
	}
	if last, ok := m.reconnectTried[sess.ID]; ok && now.Sub(last) < holderReconnectRetry {
		m.reconnectMu.Unlock()
		return
	}
	m.reconnectTried[sess.ID] = now
	m.reconnectInFlight[sess.ID] = true
	m.reconnectMu.Unlock()

	id, name, socket, pid, holderPID := sess.ID, sess.Name, sess.HolderSocket, sess.AgentPID, sess.HolderPID
	go func() {
		err := m.ptyReconnect(id, socket, pid, holderPID)
		m.reconnectMu.Lock()
		delete(m.reconnectInFlight, id)
		if err == nil {
			delete(m.reconnectTried, id)
		} else if _, ok := m.store.Get(id); ok {
			// Measure the gap from the end of a failed attempt, so a slow
			// dial is not followed straight away by the next one. (Not for a
			// session removed meanwhile: nothing would delete the entry.)
			m.reconnectTried[id] = time.Now()
		}
		m.reconnectMu.Unlock()
		if err != nil {
			slog.Debug("holder reconnect retry failed", "id", id, "error", err)
			return
		}
		// The session may have been stopped or destroyed while the attempt
		// ran. Then the fresh handle belongs to nobody: tear it down, as
		// Destroy would have.
		if cur, ok := m.store.Get(id); !ok || cur.State != StateRunning {
			slog.Info("session left running state during holder reconnect; destroying the new handle", "id", id)
			if m.ptyDestroy != nil {
				_ = m.ptyDestroy(id)
			}
			return
		}
		slog.Info("reconnected to PTY holder on retry", "id", id, "name", name, "pid", pid)
	}()
}

// recoverIfAlive re-checks a Stopped session whose agent process may still be
// alive (e.g. a spurious Stopped transition). If so it transitions the session
// back to Running, clears StoppedAt and updates sess in place. Returns true if
// the session was recovered.
func (m *Manager) recoverIfAlive(sess *Session) bool {
	if sess.State != StateStopped || !m.agentAlive(sess) {
		return false
	}
	if err := m.store.Transition(sess.ID, StateRunning, func(s *Session) {
		s.StoppedAt = time.Time{}
	}); err != nil {
		var sessErr *Error
		var transErr *InvalidTransitionError
		if errors.As(err, &transErr) || (errors.As(err, &sessErr) && sessErr.Code == ErrNotFound) {
			// Raced with another transition/removal; expected, not noteworthy.
			slog.Debug("recoverIfAlive: session no longer stopped", "id", sess.ID, "error", err)
		} else {
			slog.Warn("recoverIfAlive: transition rejected", "id", sess.ID, "error", err)
		}
		return false
	}
	sess.State = StateRunning
	sess.StoppedAt = time.Time{}
	if sess.HolderSocket != "" && m.ptyReconnect != nil && !m.ptyHasSession(sess.ID) {
		if err := m.ptyReconnect(sess.ID, sess.HolderSocket, sess.AgentPID, sess.HolderPID); err != nil {
			slog.Warn("recoverIfAlive: PTY holder reconnect failed; keeping session running",
				"id", sess.ID, "holderSocket", sess.HolderSocket, "error", err)
		}
	}
	slog.Warn("recovered stopped session: agent process still alive",
		"id", sess.ID, "name", sess.Name, "pid", sess.AgentPID)
	return true
}

func (m *Manager) mustGet(id string) (*Session, error) {
	sess, ok := m.store.Get(id)
	if !ok {
		return nil, fmt.Errorf("session not found after create: internal error")
	}
	return sess, nil
}

type templateData struct {
	SessionID    string // Shell-escaped in renderCommand.
	SessionName  string // Safe without escaping: validated to [a-zA-Z0-9][a-zA-Z0-9._~-]* by sessionNameRe.
	ExtraArgs    string // Shell-escaped via shellJoinArgs in renderCommand.
	WorktreePath string // Shell-escaped in renderCommand when non-empty; empty string when unset.
	PluginDir    string // Shell-escaped in renderCommand when non-empty; empty string when unset.
}

func (m *Manager) renderCommand(cmdTemplate string, sess *Session, extraArgs []string, pluginDir string) (string, error) {
	tmpl, err := template.New("cmd").Parse(cmdTemplate)
	if err != nil {
		return "", fmt.Errorf("parsing command template: %w", err)
	}

	// Leave WorktreePath and PluginDir as empty string (not shell-escaped '')
	// when unset, so template conditionals like {{if .WorktreePath}} work
	// correctly and commands don't receive a spurious empty-string argument.
	worktreePath := ""
	if sess.WorktreePath != "" {
		worktreePath = shellEscapeArg(sess.WorktreePath)
	}

	escapedPluginDir := ""
	if pluginDir != "" {
		escapedPluginDir = shellEscapeArg(pluginDir)
	}

	data := templateData{
		SessionID:    shellEscapeArg(sess.ID),
		SessionName:  sess.Name,
		ExtraArgs:    shellJoinArgs(extraArgs),
		WorktreePath: worktreePath,
		PluginDir:    escapedPluginDir,
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("executing command template: %w", err)
	}
	return buf.String(), nil
}

// shellEscapeArg wraps a single argument in single quotes, escaping any
// embedded single quotes. This is the safest quoting method for POSIX shells:
// within single quotes, no characters are special except ' itself.
func shellEscapeArg(arg string) string {
	// Replace each ' with '\'' (end quote, escaped quote, start quote)
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// shellJoinArgs escapes each argument and joins them with spaces.
// Returns empty string for empty/nil slices.
func shellJoinArgs(args []string) string {
	if len(args) == 0 {
		return ""
	}
	escaped := make([]string, len(args))
	for i, arg := range args {
		escaped[i] = shellEscapeArg(arg)
	}
	return strings.Join(escaped, " ")
}

// noPTYHoldExpired records the first time a live-PID session was seen without a
// PTY handle and reports whether it has been held longer than noPTYHold.
//
// The hold timer is in-memory only: a daemon restart resets it, so a session
// may be held for up to noPTYHold after each restart.
func (m *Manager) noPTYHoldExpired(sess *Session, now time.Time) bool {
	m.noPTYMu.Lock()
	defer m.noPTYMu.Unlock()
	if m.noPTYSince == nil {
		m.noPTYSince = make(map[string]time.Time)
	}
	since, ok := m.noPTYSince[sess.ID]
	if !ok {
		m.noPTYSince[sess.ID] = now
		return false
	}
	return m.noPTYHold > 0 && now.Sub(since) >= m.noPTYHold
}

func (m *Manager) clearNoPTY(id string) {
	m.noPTYMu.Lock()
	delete(m.noPTYSince, id)
	m.noPTYMu.Unlock()
}

// SetNoPTYHold sets how long a Running session whose agent PID is alive but
// which has no PTY handle may be kept before reconcile marks it Error
// (0 = unlimited). The hold timer is not persisted and restarts on daemon restart.
func (m *Manager) SetNoPTYHold(d time.Duration) { m.noPTYHold = d }

func isProcessAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// reapAgentGroup SIGKILLs the process group of sess's agent process, but only
// when the recorded PID is positively confirmed to be the process agentd
// spawned (agentIdentityConfirmed: matching start token, not a zombie). Any
// doubt means no group signal: the PID may have been recycled.
//
// Some jobs are outside the group: jobs started under job control run in
// their own groups within the leader's session. Others outlive the leader
// itself (exited, reaped, or a zombie). reapSessionJobs then kills only the
// processes it can verify as this session's. It runs after a confirmed group
// kill, and on its own when the leader cannot be confirmed. reason is used
// for logging only.
func (m *Manager) reapAgentGroup(sess *Session, reason string) {
	if sess.AgentPID <= 0 || m.killProcessGroup == nil {
		return
	}
	if m.agentIdentityConfirmed(sess) {
		// Snapshot anchors before the group kill: afterwards the leader is
		// gone and can no longer vouch for the session. Destroy has usually
		// just taken one, but the restore paths reach here without one.
		m.recordJobAnchors(sess)
		if err := m.killProcessGroup(sess.AgentPID); err != nil {
			slog.Warn("failed to kill agent process group",
				"id", sess.ID, "pid", sess.AgentPID, "reason", reason, "error", err)
		}
		m.reapSessionJobs(sess, reason, true)
		return
	}
	if m.processAlive != nil && m.processAlive(sess.AgentPID) {
		slog.Warn("not killing agent process: identity not confirmed",
			"id", sess.ID, "pid", sess.AgentPID, "reason", reason)
	}
	m.reapSessionJobs(sess, reason, false)
}

// skippedRestore is a record RestoreFromPersister skipped (invalid, too-long
// or duplicate name). reattached is true only when ptyReconnect succeeded for
// this exact record, i.e. the PTY handle under sess.ID was created for it.
type skippedRestore struct {
	sess       *Session
	reattached bool
}

// reapSkippedOnRestore kills the process of a record RestoreFromPersister
// skipped. The record never reaches the store, so nothing could stop or
// destroy its process later. A PTY handle reattached for it earlier in the
// same restore is released too.
//
// It runs after every record has been restored, so the store holds every
// live session regardless of directory order. A skipped record that aliases a
// restored session (a copied or backup .json) must not touch it:
//   - Same ID: the PTY handle under that ID belongs to (or is shared with)
//     the restored session, so neither kill nor release it. Persister.LoadAll
//     returns each ID once, so this is a safeguard: a same-ID copy is
//     dropped before restore and never gets here.
//   - Same AgentPID and AgentStartToken: same process, so do not kill it.
//     A handle reattached for this record under its own distinct ID is still
//     released. Releasing detaches from the PTY holder without killing
//     anything (the holder may serve the live alias); whether the process
//     dies is decided only by the identity-checked reapAgentGroup above.
func (m *Manager) reapSkippedOnRestore(sk skippedRestore) {
	sess := sk.sess
	if _, ok := m.store.Get(sess.ID); ok {
		slog.Warn("not reaping skipped restore record: ID belongs to a restored session",
			"id", sess.ID, "name", sess.Name, "pid", sess.AgentPID)
		return
	}
	if owner := m.liveSessionWithProcess(sess); owner != nil {
		slog.Warn("not reaping skipped restore record: process belongs to a restored session",
			"id", sess.ID, "name", sess.Name, "pid", sess.AgentPID, "owner", owner.ID)
	} else {
		m.reapAgentGroup(sess, "restore: skipped record")
	}
	if sk.reattached && m.ptyRelease != nil {
		// The handle was created for this record and nothing else can have
		// claimed its ID, so only a not-found error (handle already gone) is
		// expected; there is nothing further to do about it.
		_ = m.ptyRelease(sess.ID)
	}
	m.clearNoPTY(sess.ID)
}

// liveSessionWithProcess returns a session in the store that records the same
// agent process (AgentPID and non-empty AgentStartToken) as sess, or nil.
// Records whose boot ids are both set and differ are different processes; a
// missing boot id on either side still counts as the same process, since
// this answer only ever prevents a kill.
func (m *Manager) liveSessionWithProcess(sess *Session) *Session {
	if sess.AgentPID <= 0 || sess.AgentStartToken == "" {
		return nil
	}
	for _, other := range m.store.List() {
		if other.ID != sess.ID && other.AgentPID == sess.AgentPID &&
			other.AgentStartToken == sess.AgentStartToken &&
			!bootIDsDiffer(other.AgentBootID, sess.AgentBootID) {
			return other
		}
	}
	return nil
}

// SweepHolders cleans up PTY holder sockets that no live session claims
// (orphaned holders are killed, stale sockets removed). Call once after
// RestoreFromPersister.
func (m *Manager) SweepHolders() {
	if m.pty == nil {
		return
	}
	keep := make(map[string]bool)
	for _, sess := range m.store.List() {
		if sess.HolderSocket != "" && (sess.State == StateRunning || sess.State == StateCreating) {
			keep[sess.HolderSocket] = true
		}
	}
	m.pty.SweepHolders(keep)
}

// RestoreFromPersister loads persisted sessions from disk into the store and
// reconciles them against live process state. Call once at startup before
// starting the Cleaner and Monitor.
func (m *Manager) RestoreFromPersister(p *Persister) error {
	if p == nil {
		return nil
	}

	sessions, err := p.LoadAll()
	if err != nil {
		return err
	}

	var skipped []skippedRestore
	for _, sess := range sessions {
		m.clearNoPTY(sess.ID)
		needsPersist := false
		reattached := false
		// Tokens live only in agentd's memory (#788), so none issued before
		// this start can be served again. Drop the old hash so a token that
		// may sit in a pre-#788 session's environment stops verifying; the
		// session's next token request mints a new one.
		if sess.MessageTokenHash != "" {
			sess.MessageTokenHash = ""
			needsPersist = true
		}
		switch sess.State {
		case StateDestroying:
			// Daemon died mid-destroy. Clean up the file directly (not via the
			// queue) since RestoreFromPersister runs before the write loop has
			// received any ops — no ordering concern exists at this point.
			m.reapAgentGroup(sess, "restore: mid-destroy")
			if sess.WorktreePath != "" && m.git != nil {
				if err := m.git.RemoveWorktree(sess.WorktreePath); err != nil {
					slog.Warn("failed to remove worktree for mid-destroy session on restore", "id", sess.ID, "worktree", sess.WorktreePath, "error", err)
				}
			}
			p.deleteFile(sess.ID)
			slog.Info("cleaned up mid-destroy session on restore", "id", sess.ID)
			continue

		case StateCreating:
			// Daemon died during Create(). Two sub-cases:
			//   AgentPID == 0: crashed before pty.Create — no process exists.
			//   AgentPID != 0: crashed between pty.Create and the Running update.
			//                  The process may or may not still be running, but
			//                  we have no PTY handle to reconnect to it, so treat
			//                  it as an error in both cases.
			//
			// Only kill when the PID is positively confirmed to be the process
			// we spawned (recorded start token matches, not a zombie). Any
			// doubt (no token, legacy token, lookup failure) must not kill:
			// the PID may have been recycled by an unrelated process.
			m.reapAgentGroup(sess, "restore: mid-create orphan")
			sess.State = StateError
			sess.ErrorMessage = "session interrupted during creation (daemon restart)"
			needsPersist = true
			slog.Info("marking mid-create session as error on restore", "id", sess.ID, "pid", sess.AgentPID)

		case StateRunning:
			if !m.agentAlive(sess) {
				sess.State = StateStopped
				if sess.StoppedAt.IsZero() {
					sess.StoppedAt = time.Now()
				}
				needsPersist = true
			} else if sess.HolderSocket != "" {
				// Process is alive and a PTY holder owns its terminal — reconnect
				// so the session is fully live again. Reconnect succeeds only if
				// the holder answers with the same child pid and a working master.
				if err := m.ptyReconnect(sess.ID, sess.HolderSocket, sess.AgentPID, sess.HolderPID); err == nil {
					// PTY reconnected — session is fully live, no fallback guard needed.
					needsPersist = false
					reattached = true
				} else {
					// Reconnect failed — fall back to restoredFromDisk guard so
					// reconcile() does not incorrectly stop the session.
					slog.Warn("PTY holder reconnect failed on restore, falling back to restoredFromDisk guard",
						"id", sess.ID, "holderSocket", sess.HolderSocket, "error", err)
					sess.restoredFromDisk = true
				}
			} else {
				// No holder (created before holders, or without session.dir):
				// its terminal did not survive the restart. Do not reopen the
				// slave path — that reports a hung-up terminal as reconnected.
				// Use the existing no-PTY fallback.
				sess.restoredFromDisk = true
			}
			slog.Info("restored session", "id", sess.ID, "state", sess.State, "pid", sess.AgentPID)

		default:
			// StateStopped, StateError: add as-is.
			slog.Info("restored session", "id", sess.ID, "state", sess.State, "pid", sess.AgentPID)
		}

		if sess.Name != "" && !sessionNameRe.MatchString(sess.Name) {
			slog.Warn("skipping session with invalid name on restore",
				"id", sess.ID, "name", sess.Name)
			skipped = append(skipped, skippedRestore{sess, reattached})
			continue
		}
		if len(sess.Name) > maxSessionNameLen {
			truncated := sess.Name[:64] + "..."
			slog.Warn("skipping session with name exceeding length limit on restore",
				"id", sess.ID, "name", truncated)
			skipped = append(skipped, skippedRestore{sess, reattached})
			continue
		}

		if err := m.store.TryAdd(sess, 0); err != nil {
			var sessErr *Error
			if errors.As(err, &sessErr) && sessErr.Code == ErrAlreadyExists {
				slog.Warn("skipping duplicate session name on restore",
					"id", sess.ID, "name", sess.Name)
				skipped = append(skipped, skippedRestore{sess, reattached})
				continue
			}
			// Startup is fatal on this error, so skipping the deferred reap below is fine.
			return fmt.Errorf("restore session %s: %w", sess.ID, err)
		}
		// If reconciliation changed the state (StateCreating→StateError or
		// StateRunning→StateStopped), persist the new state to disk.
		// TryAdd bypasses the persister, so we must call Update explicitly.
		if needsPersist {
			finalState := sess.State
			finalStopped := sess.StoppedAt
			finalErrMsg := sess.ErrorMessage
			// Use Update (not Transition) here: the session was added via TryAdd
			// with the already-reconciled state, so from-state == to-state.
			// This call's sole purpose is to trigger the persister so the
			// reconciled state is written to disk. TryAdd bypasses the persister.
			_, _ = m.store.Update(sess.ID, func(s *Session) {
				s.State = finalState
				s.StoppedAt = finalStopped
				s.ErrorMessage = finalErrMsg
			})
		}
	}

	// Reap skipped records only once every record is in the store, so a
	// skipped copy is checked against all restored sessions, not just the
	// ones that happened to sort before it.
	for _, sk := range skipped {
		m.reapSkippedOnRestore(sk)
	}

	slog.Info("restored persisted sessions", "count", len(sessions))
	return nil
}
