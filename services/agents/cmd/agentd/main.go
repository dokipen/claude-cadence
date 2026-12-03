package main

import (
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/git"
	"github.com/dokipen/claude-cadence/services/agents/internal/hub"
	"github.com/dokipen/claude-cadence/services/agents/internal/pluginsync"
	"github.com/dokipen/claude-cadence/services/agents/internal/pty"
	"github.com/dokipen/claude-cadence/services/agents/internal/session"
	"github.com/dokipen/claude-cadence/services/agents/internal/vault"
	"github.com/dokipen/claude-cadence/services/agents/internal/wsauth"
)

// directTerminalWriteTimeout bounds each write to a client of the direct
// terminal server. Output is fanned out to every viewer of a session in turn,
// so a client that stops reading must not hold the others up for long.
const directTerminalWriteTimeout = 10 * time.Second

func main() {
	// A PTY holder is this binary re-executed by agentd (see pty.HolderMain).
	// Dispatch before any daemon setup: the holder takes no flags or config.
	if len(os.Args) > 1 && os.Args[1] == pty.HolderArg {
		os.Exit(pty.HolderMain())
	}
	if len(os.Args) > 1 && os.Args[1] == identityCmd {
		os.Exit(runIdentity(os.Args[2:], os.Stdout, os.Stderr))
	}

	configPath := flag.String("config", "", "path to config file")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(hub.Version)
		return
	}

	// Fall back to env var.
	if *configPath == "" {
		*configPath = os.Getenv("AGENTD_CONFIG")
	}
	if *configPath == "" {
		slog.Error("config path required: use --config flag or AGENTD_CONFIG env var")
		os.Exit(1)
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	// Set up structured logging.
	var logLevel slog.Level
	switch cfg.Log.Level {
	case "debug":
		logLevel = slog.LevelDebug
	case "warn":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	default:
		logLevel = slog.LevelInfo
	}

	var handler slog.Handler
	opts := &slog.HandlerOptions{Level: logLevel}
	if cfg.Log.Format == "text" {
		handler = slog.NewTextHandler(os.Stderr, opts)
	} else {
		handler = slog.NewJSONHandler(os.Stderr, opts)
	}
	slog.SetDefault(slog.New(handler))

	// Warn about deprecated config fields.
	cfg.LogDeprecations(slog.Default())

	// Set up session persistence if configured.
	var persister *session.Persister
	if cfg.Session.Dir != "" {
		p, err := session.NewPersister(cfg.Session.Dir)
		if err != nil {
			slog.Error("failed to create session persister", "error", err, "dir", cfg.Session.Dir)
			os.Exit(1)
		}
		persister = p
		slog.Info("session persistence enabled", "dir", cfg.Session.Dir)
	} else {
		slog.Info("session persistence disabled: set session.dir in config to enable")
	}

	// Create components.
	// With persistence on, run each session under a PTY holder process so it
	// survives an agentd restart (#700). Without persistence there is nothing
	// to reconnect from, so keep the in-process PTY.
	holderDir := cfg.PTY.HolderDir
	if holderDir == "" && cfg.Session.Dir != "" {
		holderDir = filepath.Join(cfg.Session.Dir, "holders")
	}
	if holderDir != "" {
		// Holders run with cwd "/", so the socket path must be absolute.
		abs, err := filepath.Abs(holderDir)
		if err != nil {
			slog.Error("cannot resolve PTY holder dir", "dir", holderDir, "error", err)
			os.Exit(1)
		}
		holderDir = abs
		if !pty.HolderDirFits(holderDir) {
			// Without holders, sessions work as before but do not survive a restart.
			slog.Error("PTY holder dir is too long for unix socket paths; sessions will not survive agentd restarts. Set pty.holder_dir to a shorter absolute path",
				"dir", holderDir)
			holderDir = ""
		} else {
			slog.Info("PTY holders enabled: sessions survive agentd restarts", "holder_dir", holderDir)
		}
	}
	// Remember every holder dir used with this session dir, so changing
	// pty.holder_dir does not strand holders in the old one: they are still
	// reconnected or swept. (Holders under a previous session.dir are not
	// tracked: their sessions are not restored either. Stop them by hand.)
	var previousHolderDirs []string
	if holderDir != "" && cfg.Session.Dir != "" {
		// Not .json: the persister loads every *.json in session.dir as a session.
		prev, err := pty.RecordHolderDir(filepath.Join(cfg.Session.Dir, "holder-dirs.state"), holderDir)
		if err != nil {
			slog.Warn("could not update the PTY holder dir record", "error", err)
		}
		if len(prev) > 0 {
			slog.Info("PTY holder dirs from earlier runs will be swept", "dirs", prev)
		}
		previousHolderDirs = prev
	}
	ptyManager := pty.NewPTYManager(pty.PTYConfig{
		BufferSize:         cfg.PTY.BufferSize,
		MaxSessions:        cfg.PTY.MaxSessions,
		HolderDir:          holderDir,
		PreviousHolderDirs: previousHolderDirs,
	})
	var store *session.Store
	if persister != nil {
		store = session.NewStoreWithPersister(persister)
	} else {
		store = session.NewStore()
	}
	var gitClient *git.Client
	if cfg.RootDir != "" {
		gitClient = git.NewClient(cfg.RootDir)
		gitClient.SetStripEnv(cfg.CredentialEnvVars())
	}
	var vaultClient *vault.Client
	if cfg.Vault != nil {
		vc, err := vault.NewClient(cfg.Vault)
		if err != nil {
			slog.Error("failed to create vault client", "error", err)
			os.Exit(1)
		}
		vaultClient = vc
	}
	manager := session.NewManager(store, ptyManager, gitClient, vaultClient, cfg.Profiles, cfg.PTY.MaxSessions)
	manager.SetNoPTYHold(cfg.Cleanup.NoPTYHold)
	manager.SetCredentialEnvVars(cfg.CredentialEnvVars())
	if cfg.Hub != nil {
		manager.SetHubAgentName(cfg.Hub.Name)
		if hubAPIURL, err := cfg.Hub.ResolveAPIURL(); err != nil {
			slog.Warn("not injecting AGENT_HUB_URL into sessions", "error", err)
		} else {
			manager.SetHubAPIURL(hubAPIURL)
		}
	}

	// Serve session messaging tokens over a unix socket rather than the
	// session env, where other sessions could read them (#788). Started
	// before restore and the hub client, so no session asks before it exists.
	var stopTokenSocket func()
	if cfg.Hub != nil {
		path, tmpDir, err := tokenSocketPath(cfg.Session.Dir, holderDir)
		if err == nil {
			stopTokenSocket, err = manager.ServeTokenSocket(path)
		}
		if err != nil {
			slog.Error("token socket disabled: sessions cannot send agent messages", "error", err)
			if tmpDir != "" {
				_ = os.RemoveAll(tmpDir)
			}
		} else {
			slog.Info("serving session messaging tokens", "socket", path)
			if tmpDir != "" {
				stop := stopTokenSocket
				stopTokenSocket = func() { stop(); _ = os.RemoveAll(tmpDir) }
			}
		}
	}

	// Restore persisted sessions from disk before starting background workers.
	if persister != nil {
		if err := manager.RestoreFromPersister(persister); err != nil {
			slog.Warn("failed to restore persisted sessions", "error", err)
			// non-fatal: continue without restored sessions
		}
	}
	// On macOS, restored live sessions have lost Local Network access for
	// node (issue #835). StaleNetworkSessions is empty on other platforms.
	for _, s := range manager.StaleNetworkSessions() {
		slog.Warn("session predates agentd restart; on macOS it has lost Local Network access for node — recreate it",
			"id", s.ID, "name", s.Name, "created_at", s.CreatedAt)
	}
	// Clean up holders no restored session claims (orphans, stale sockets).
	manager.SweepHolders()

	// Start background stale session cleaner.
	cleaner := session.NewCleaner(manager, cfg.Cleanup.StaleSessionTTL, cfg.Cleanup.ReapInterval, cfg.Cleanup.CreatingSessionTTL, cfg.Cleanup.ErrorSessionTTL)
	cleaner.Start()

	// Start background idle input monitor.
	monitor := session.NewMonitor(manager, ptyManager, 5*time.Second)
	monitor.Start()

	// Keep plugin_dir checkouts current with their upstream.
	pluginSyncer := startPluginSync(cfg)

	// Bind the legacy direct-terminal listener (if configured) before the hub
	// client starts, so a failed bind falls back to relay mode instead of
	// advertising an endpoint nothing serves.
	terminalLn, advertiseAddr := bindTerminalListener(cfg.Ttyd.AdvertiseAddress)
	ttydCfg := cfg.Ttyd
	ttydCfg.AdvertiseAddress = advertiseAddr

	// Start hub client if configured.
	var hubClient *hub.Client
	if cfg.Hub != nil {
		hubIdentity, err := startupHubIdentity(cfg)
		if err != nil {
			slog.Error("cannot load the hub identity key", "error", err)
			os.Exit(1)
		}
		dispatcher := hub.NewDispatcher(manager, advertiseAddr, cfg.PTY.WebSocketScheme, cfg.Log.Path, ptyManager)
		if cfg.Hub.AllowConfigWrite {
			dispatcher.SetConfigPath(*configPath)
			slog.Warn("remote config writes enabled (hub.allow_config_write): the hub can replace this agentd's config")
		}
		hubClient = hub.NewClient(*cfg.Hub, cfg.Profiles, ttydCfg, dispatcher, ptyManager)
		hubClient.SetConfigReport(*configPath, cfg)
		hubClient.SetIdentity(hubIdentity)
		hubClient.Start()
		slog.Info("hub client started", "url", cfg.Hub.URL, "name", cfg.Hub.Name)
	}

	// Serve the HTTP terminal only when the listener bound successfully.
	// Otherwise agentd uses the relay path through the existing hub
	// WebSocket connection instead.
	if terminalLn != nil {
		var expectedToken string
		if cfg.Auth.Mode == "token" {
			expectedToken = cfg.Auth.ResolveToken()
			if expectedToken == "" {
				slog.Error("auth.mode is \"token\" but no token is configured; set auth.token or auth.token_env_var")
				os.Exit(1)
			}
		}
		mux := http.NewServeMux()
		mux.Handle("/ws/terminal/", wsauth.TokenAuth(expectedToken, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Strip prefix and validate the session ID is a bare UUID with no
			// path components, preventing path traversal.
			sessionID := strings.TrimPrefix(r.URL.Path, "/ws/terminal/")
			if sessionID == "" || strings.ContainsAny(sessionID, "/?#") {
				http.Error(w, "missing or invalid session ID", http.StatusBadRequest)
				return
			}
			// agentd sits behind the issues-ui reverse proxy; allow all origins.
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				OriginPatterns: []string{"*"},
			})
			if err != nil {
				slog.Warn("websocket accept failed", "error", err)
				return
			}
			skipReplay := true // default: TUI sessions skip ring buffer replay
			if sess, lookupErr := manager.Get(sessionID); lookupErr == nil {
				skipReplay = sess.ProfileType != "shell"
			}
			// A client that stops reading is dropped after directTerminalWriteTimeout
			// rather than freezing the session for its other viewers (#806).
			if err := ptyManager.ServeTerminalTimeout(r.Context(), sessionID, conn, skipReplay, directTerminalWriteTimeout); err != nil {
				slog.Warn("terminal session ended with error", "session_id", sessionID, "error", err)
			}
		})))
		go func() {
			slog.Info("starting HTTP terminal server", "addr", terminalLn.Addr().String())
			if httpErr := http.Serve(terminalLn, mux); httpErr != nil {
				slog.Warn("HTTP terminal server stopped", "error", httpErr)
			}
		}()
	}

	// Wait for signal.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	slog.Info("received signal, shutting down", "signal", sig)

	if sessions, err := manager.List(""); err != nil {
		slog.Debug("could not list sessions during shutdown", "error", err)
	} else {
		detached, terminated := session.LiveSessions(sessions)
		if len(detached) > 0 {
			slog.Info("detaching from live sessions; their PTY holders keep them running", "count", len(detached), "sessions", detached)
		}
		if len(terminated) > 0 {
			slog.Warn("shutting down with live sessions that have no PTY holder; their terminal closes (Claude Code exits; other processes are orphaned)", "count", len(terminated), "sessions", terminated)
		}
	}

	if hubClient != nil {
		hubClient.Stop()
	}
	monitor.Stop()
	cleaner.Stop()
	if pluginSyncer != nil {
		pluginSyncer.Stop()
	}
	if stopTokenSocket != nil {
		stopTokenSocket()
	}
	// Let go of holder-backed sessions; they keep running for the next start.
	ptyManager.Detach()
	if persister != nil {
		persister.Stop()
	}
	slog.Info("agentd stopped")
}

// tokenSocketPath picks where the token socket lives. Sessions keep the path
// in their env across agentd restarts, so it must be stable whenever
// sessions can survive one: <session.dir>/token.sock, or token.sock in the
// holder dir (which always fits sun_path) when session.dir is too long.
// Without either, sessions do not survive a restart, and a fresh temporary
// dir is used; it is returned as tmpDir for removal at shutdown.
func tokenSocketPath(sessionDir, holderDir string) (path, tmpDir string, err error) {
	for _, dir := range []string{sessionDir, holderDir} {
		if dir == "" {
			continue
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", "", err
		}
		if p := filepath.Join(abs, "token.sock"); len(p) <= session.MaxTokenSocketPath {
			return p, "", nil
		}
	}
	tmpDir, err = os.MkdirTemp("", "agentd-")
	if err != nil {
		return "", "", err
	}
	p := filepath.Join(tmpDir, "token.sock")
	if len(p) > session.MaxTokenSocketPath {
		return "", tmpDir, fmt.Errorf("token socket path %q is too long; set session.dir to a shorter path", p)
	}
	return p, tmpDir, nil
}

// startPluginSync warns about profiles whose plugin_dir is inside
// root_dir/repos (a repo agents edit: auto mode then blocks their edits as
// edits to their own plugin) and starts fast-forwarding the other plugin
// checkouts. Returns nil when there is nothing to update or updates are off.
func startPluginSync(cfg *config.Config) *pluginsync.Syncer {
	reposDir := ""
	if cfg.RootDir != "" {
		reposDir = filepath.Join(cfg.RootDir, "repos")
	}
	dirs, inRepos := pluginsync.Dirs(cfg.Profiles, reposDir)
	for dir, profiles := range inRepos {
		slog.Warn("plugin_dir is inside root_dir/repos, a repo agents edit: auto mode will block their edits there as edits to their own plugin. Point plugin_dir at a separate clone used only as the plugin; agentd does not update this one",
			"plugin_dir", dir, "profiles", profiles)
	}
	if len(dirs) == 0 {
		return nil
	}
	if cfg.PluginSync.Interval == 0 {
		slog.Info("plugin checkout updates disabled (plugin_sync.interval is 0)", "plugin_dirs", dirs)
		return nil
	}
	slog.Info("plugin checkout updates enabled", "plugin_dirs", dirs, "interval", cfg.PluginSync.Interval)
	s := pluginsync.New(dirs, reposDir, cfg.PluginSync.Interval)
	s.Start()
	return s
}

// bindTerminalListener binds the legacy direct-terminal listener on addr.
// It returns the listener and the address that should be advertised to the
// hub. If addr is empty, or the bind fails, it returns (nil, "") so the
// caller uses relay mode; a failed bind is logged at ERROR.
func bindTerminalListener(addr string) (net.Listener, string) {
	if addr == "" {
		return nil, ""
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		slog.Error("cannot bind ttyd.advertise_address; falling back to relay mode (remove the deprecated ttyd.advertise_address from your config)",
			"addr", addr, "error", err)
		return nil, ""
	}
	return ln, addr
}
