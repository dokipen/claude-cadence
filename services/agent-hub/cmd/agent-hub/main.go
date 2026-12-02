package main

import (
	"context"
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
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/metrics"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/rest"
)

// Version is set at build time via -ldflags "-X main.Version=...".
var Version = "dev"

func main() {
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
	srv := rest.New(h, cfg, append(restOpts, rest.WithVersion(Version))...)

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
