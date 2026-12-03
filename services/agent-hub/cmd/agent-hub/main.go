package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/audit"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/config"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/identity"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/metrics"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/rest"
)

// Version is set at build time via -ldflags "-X main.Version=...".
var Version = "dev"

// CommitTime is the RFC 3339 commit time of the build, set via
// -ldflags "-X main.CommitTime=...". Empty for unstamped builds.
var CommitTime = ""

func main() {
	// Operator subcommands run before the server's flag parsing.
	if len(os.Args) > 1 && os.Args[1] == "pins" {
		os.Exit(runPins(os.Args[2:], os.Stdout, os.Stderr))
	}

	configPath := flag.String("config", "", "path to config file")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(Version)
		return
	}

	if *configPath == "" {
		*configPath = os.Getenv("AGENT_HUB_CONFIG")
	}
	if *configPath == "" {
		slog.Error("config path required: use --config flag or AGENT_HUB_CONFIG env var")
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

	// Create hub.
	h := hub.New(cfg.Heartbeat.Interval, cfg.Heartbeat.Timeout, cfg.Heartbeat.KeepaliveInterval, cfg.AgentTTL, cfg.Terminal.MaxSessions)
	h.SetMaxAgentConnections(cfg.MaxAgentConnections)
	if err := setupAgentIdentity(slog.Default(), h, cfg.AgentIdentity); err != nil {
		slog.Error("failed to set up agent identity", "error", err)
		os.Exit(1)
	}
	h.Start()

	// Open the config-write audit log when remote config writes are enabled.
	var restOpts []rest.Option
	if len(cfg.ConfigWrite.Principals) > 0 {
		store, err := audit.Open(cfg.Audit.Path, audit.WithMaxBytes(cfg.Audit.MaxBytes), audit.WithMaxFiles(cfg.Audit.MaxFiles))
		if err != nil {
			slog.Error("failed to open audit log", "path", cfg.Audit.Path, "error", err)
			os.Exit(1)
		}
		defer store.Close()
		restOpts = append(restOpts, rest.WithAuditStore(store))
	}

	// Create and start REST server.
	srv := rest.New(h, cfg, append(restOpts, rest.WithVersion(Version), rest.WithCommitTime(CommitTime))...)

	// Background goroutine to snapshot gauge metrics periodically.
	metricsCtx, metricsCancel := context.WithCancel(context.Background())
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-metricsCtx.Done():
				return
			case <-ticker.C:
				metrics.Snapshot(h.AgentCount(), h.OnlineAgentCount(), h.TerminalSessionCount())
			}
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		slog.Info("starting agent-hub", "addr", srv.Addr(), "trusted_proxies", cfg.TrustedProxies)
		warnIfAuthDisabled(slog.Default(), cfg.Auth.Mode, srv.Addr())
		errCh <- srv.Start()
	}()

	// Wait for signal or server error.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		slog.Info("received signal, shutting down", "signal", sig)
	case err := <-errCh:
		slog.Error("server error, shutting down", "error", err)
	}

	// Stop accepting new connections first, then drain the hub.
	metricsCancel()
	srv.Stop()
	h.Stop()
	slog.Info("agent-hub stopped")
}

// setupAgentIdentity applies the agent_identity config to h: it opens the pin
// file (failing on a corrupt one) or, without a pin file, keeps pins in
// memory and warns that they do not survive a restart.
func setupAgentIdentity(logger *slog.Logger, h *hub.Hub, cfg config.AgentIdentityConfig) error {
	mode := hub.IdentityMode(cfg.Mode)
	if mode == "" {
		mode = hub.IdentityModeTransitional
	}
	var pins *identity.Store
	if cfg.PinFile != "" {
		if _, err := os.Stat(cfg.PinFile); errors.Is(err, os.ErrNotExist) {
			logger.Warn("agent identity pin file does not exist; starting with no pins (expected only on first start)",
				"pin_file", cfg.PinFile)
		}
		var err error
		pins, err = identity.NewFileStore(cfg.PinFile)
		if err != nil {
			return fmt.Errorf("open agent identity pin file: %w", err)
		}
	} else {
		pins = identity.NewMemoryStore()
		logger.Warn("agent_identity.pin_file is not set: agent identity pins are kept in memory and do not survive a restart, "+
			"so after a restart any agent token holder can claim an agent name again", "mode", mode)
	}
	h.SetIdentityPolicy(mode, pins)
	logger.Info("agent identity configured", "mode", mode, "pin_file", cfg.PinFile)
	return nil
}

// warnIfAuthDisabled logs a prominent warning when the hub is running with
// auth.mode "none". It logs nothing for any other mode.
func warnIfAuthDisabled(logger *slog.Logger, mode, addr string) {
	if mode != "none" {
		return
	}
	logger.Warn("AUTHENTICATION DISABLED: auth.mode is \"none\"; /api/v1 endpoints and the terminal WebSocket are unauthenticated, "+
		"including agent messaging, which types into session terminals",
		"auth_mode", mode, "addr", addr)
}
