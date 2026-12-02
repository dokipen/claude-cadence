package config

import (
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the top-level agent-hub configuration.
type Config struct {
	Host           string          `yaml:"host"`
	Port           int             `yaml:"port"`
	Auth           AuthConfig      `yaml:"auth"`
	HubAuth        HubAuthConfig   `yaml:"hub_auth"`
	AllowedOrigins []string        `yaml:"allowed_origins"`
	Heartbeat      HeartbeatConfig `yaml:"heartbeat"`
	AgentTTL       time.Duration   `yaml:"-"`
	RawTTL         string          `yaml:"agent_ttl"`
	RateLimit      RateLimitConfig `yaml:"rate_limit"`
	Log            LogConfig       `yaml:"log"`
	Terminal       TerminalConfig  `yaml:"terminal"`
	// MaxAgentConnections caps concurrently online agent connections. Each may
	// hold up to 16 MiB of transient read buffer. Default 32.
	MaxAgentConnections int `yaml:"max_agent_connections"`
	// ConfigWrite enables the agentd config write/revert endpoints for an
	// allow-list of named principals. Empty disables remote config writes.
	ConfigWrite ConfigWriteConfig `yaml:"config_write"`
	// Audit configures the persistent audit log for config writes.
	Audit AuditConfig `yaml:"audit"`
	// AgentIdentity configures per-agent identity pinning (issue #798).
	AgentIdentity AgentIdentityConfig `yaml:"agent_identity"`
	// TrustedProxies lists reverse proxy addresses (bare IPs or CIDRs) whose
	// X-Forwarded-For / X-Real-IP headers are honoured when resolving the
	// client IP for rate limiting and audit records. Empty: headers are
	// ignored and the TCP peer address is the client IP.
	TrustedProxies []string `yaml:"trusted_proxies"`
	// TrustedProxyNets is TrustedProxies parsed by Load.
	TrustedProxyNets []*net.IPNet `yaml:"-"`
}

// Agent identity modes.
const (
	// AgentIdentityModeTransitional accepts agentds without an identity unless
	// their name is pinned.
	AgentIdentityModeTransitional = "transitional"
	// AgentIdentityModeRequired refuses agentds without an identity.
	AgentIdentityModeRequired = "required"
)

// AgentIdentityConfig holds per-agent identity settings.
type AgentIdentityConfig struct {
	// Mode is "transitional" (default) or "required".
	Mode string `yaml:"mode"`
	// PinFile is the JSON file holding agent name -> public key pins. Empty
	// keeps pins in memory only (lost on restart). Required in required mode.
	PinFile string `yaml:"pin_file"`
}

// ParseTrustedProxies parses bare IPs and CIDRs into networks. A bare IP
// becomes a single-address network (/32 or /128). A /0 prefix is refused:
// it would trust every peer, letting any caller spoof its client IP.
func ParseTrustedProxies(entries []string) ([]*net.IPNet, error) {
	nets := make([]*net.IPNet, 0, len(entries))
	for i, e := range entries {
		e = strings.TrimSpace(e)
		if strings.Contains(e, "/") {
			_, n, err := net.ParseCIDR(e)
			if err != nil {
				return nil, fmt.Errorf("trusted_proxies[%d]: invalid CIDR %q", i, e)
			}
			if ones, _ := n.Mask.Size(); ones == 0 {
				return nil, fmt.Errorf("trusted_proxies[%d]: %q trusts every address", i, e)
			}
			nets = append(nets, n)
			continue
		}
		ip := net.ParseIP(e)
		if ip == nil {
			return nil, fmt.Errorf("trusted_proxies[%d]: invalid IP %q", i, e)
		}
		if v4 := ip.To4(); v4 != nil {
			nets = append(nets, &net.IPNet{IP: v4, Mask: net.CIDRMask(32, 32)})
		} else {
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(128, 128)})
		}
	}
	return nets, nil
}

// ConfigWriteConfig is the allow-list for agentd config writes.
type ConfigWriteConfig struct {
	Principals []PrincipalConfig `yaml:"principals"`
}

// PrincipalConfig maps a named identity to a write token held in an env var.
// The name is recorded as the actor in the audit log. Tokens are only read
// from the environment so they never live in the config file.
type PrincipalConfig struct {
	Name        string `yaml:"name"`
	TokenEnvVar string `yaml:"token_env_var"`
}

// AuditConfig holds audit log settings.
type AuditConfig struct {
	// Path is the append-only JSONL audit file for change records (created
	// with mode 0600); denied records go to Path+".denied". Required when
	// config_write.principals is non-empty.
	Path string `yaml:"path"`
	// MaxBytes is the size at which each audit log is rotated to <name>.1.
	// Default 16 MiB.
	MaxBytes int64 `yaml:"max_bytes"`
	// MaxFiles is how many rotated files (<name>.1 .. <name>.N) each log
	// keeps; older ones are removed. Default 4.
	MaxFiles int `yaml:"max_files"`
}

// minAuditMaxBytes keeps rotation from churning on every record.
const minAuditMaxBytes = 64 << 10

// maxAuditMaxFiles matches audit.MaxMaxFiles: <path>.1 .. <path>.100 are the
// names the hub manages (and prunes beyond max_files).
const maxAuditMaxFiles = 100

// principalNameRe restricts principal names to a safe, log-friendly charset.
var principalNameRe = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,64}$`)

// TerminalConfig holds terminal proxy settings.
type TerminalConfig struct {
	MaxSessions    int           `yaml:"max_sessions"`
	IdleTimeout    time.Duration `yaml:"-"`
	RawIdleTimeout string        `yaml:"idle_timeout"`
	// TokenEnvVar is the environment variable containing the Bearer token
	// to send when dialing agentd's terminal WebSocket endpoint. Required
	// when agentd uses token auth (non-localhost bindings).
	TokenEnvVar string `yaml:"token_env_var"`
}

// ResolveToken returns the terminal proxy token from the env var, or empty string.
func (t *TerminalConfig) ResolveToken() string {
	if t.TokenEnvVar != "" {
		return os.Getenv(t.TokenEnvVar)
	}
	return ""
}

// RateLimitConfig holds rate limiting settings for the REST API.
type RateLimitConfig struct {
	RequestsPerSecond float64 `yaml:"requests_per_second"`
	Burst             int     `yaml:"burst"`
}

// AuthConfig holds REST API authentication settings.
type AuthConfig struct {
	Mode        string `yaml:"mode"`
	Token       string `yaml:"token"`
	TokenEnvVar string `yaml:"token_env_var"`
}

// ResolveToken returns the token, preferring the env var if set.
func (a *AuthConfig) ResolveToken() string {
	if a.TokenEnvVar != "" {
		if v := os.Getenv(a.TokenEnvVar); v != "" {
			return v
		}
	}
	return a.Token
}

// HubAuthConfig holds agent-to-hub authentication settings.
type HubAuthConfig struct {
	Token       string `yaml:"token"`
	TokenEnvVar string `yaml:"token_env_var"`
}

// ResolveToken returns the hub agent token, preferring the env var if set.
func (h *HubAuthConfig) ResolveToken() string {
	if h.TokenEnvVar != "" {
		if v := os.Getenv(h.TokenEnvVar); v != "" {
			return v
		}
	}
	return h.Token
}

// HeartbeatConfig holds heartbeat timing settings.
type HeartbeatConfig struct {
	Interval             time.Duration `yaml:"-"`
	Timeout              time.Duration `yaml:"-"`
	KeepaliveInterval    time.Duration `yaml:"-"`
	RawInterval          string        `yaml:"interval"`
	RawTimeout           string        `yaml:"timeout"`
	RawKeepaliveInterval string        `yaml:"keepalive_interval"`
}

// LogConfig holds logging settings.
type LogConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
	Path   string `yaml:"path"` // path to stderr log file; empty = use journald on Linux
}

// Load reads and validates a YAML config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file: %w", err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config file: %w", err)
	}

	applyDefaults(&cfg)

	if err := parseDurations(&cfg); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}

	if err := validate(&cfg); err != nil {
		return nil, fmt.Errorf("validating config: %w", err)
	}

	return &cfg, nil
}

func applyDefaults(cfg *Config) {
	if cfg.Host == "" {
		cfg.Host = "127.0.0.1"
	}
	if cfg.Port == 0 {
		cfg.Port = 4200
	}
	if cfg.Auth.Mode == "" {
		cfg.Auth.Mode = "token"
	}
	if cfg.Heartbeat.RawInterval == "" {
		cfg.Heartbeat.RawInterval = "30s"
	}
	if cfg.Heartbeat.RawTimeout == "" {
		cfg.Heartbeat.RawTimeout = "10s"
	}
	if cfg.Heartbeat.RawKeepaliveInterval == "" {
		cfg.Heartbeat.RawKeepaliveInterval = "15s"
	}
	if cfg.RawTTL == "" {
		cfg.RawTTL = "5m"
	}
	if cfg.RateLimit.RequestsPerSecond == 0 {
		cfg.RateLimit.RequestsPerSecond = 100
	}
	if cfg.RateLimit.Burst == 0 {
		cfg.RateLimit.Burst = 200
	}
	if cfg.MaxAgentConnections == 0 {
		cfg.MaxAgentConnections = 32
	}
	if cfg.Log.Level == "" {
		cfg.Log.Level = "info"
	}
	if cfg.Log.Format == "" {
		cfg.Log.Format = "json"
	}
	if cfg.Audit.MaxBytes == 0 {
		cfg.Audit.MaxBytes = 16 << 20
	}
	if cfg.Audit.MaxFiles == 0 {
		cfg.Audit.MaxFiles = 4
	}
	if cfg.AgentIdentity.Mode == "" {
		cfg.AgentIdentity.Mode = AgentIdentityModeTransitional
	}
}

func parseDurations(cfg *Config) error {
	interval, err := time.ParseDuration(cfg.Heartbeat.RawInterval)
	if err != nil {
		return fmt.Errorf("heartbeat.interval: %w", err)
	}
	cfg.Heartbeat.Interval = interval

	timeout, err := time.ParseDuration(cfg.Heartbeat.RawTimeout)
	if err != nil {
		return fmt.Errorf("heartbeat.timeout: %w", err)
	}
	cfg.Heartbeat.Timeout = timeout

	if cfg.Heartbeat.RawKeepaliveInterval != "" {
		keepalive, err := time.ParseDuration(cfg.Heartbeat.RawKeepaliveInterval)
		if err != nil {
			return fmt.Errorf("heartbeat.keepalive_interval: %w", err)
		}
		cfg.Heartbeat.KeepaliveInterval = keepalive
	}

	ttl, err := time.ParseDuration(cfg.RawTTL)
	if err != nil {
		return fmt.Errorf("agent_ttl: %w", err)
	}
	cfg.AgentTTL = ttl

	if cfg.Terminal.RawIdleTimeout != "" {
		idleTimeout, err := time.ParseDuration(cfg.Terminal.RawIdleTimeout)
		if err != nil {
			return fmt.Errorf("terminal.idle_timeout: %w", err)
		}
		cfg.Terminal.IdleTimeout = idleTimeout
	}

	return nil
}

// isLoopbackHost reports whether host is a loopback address.
// It handles symbolic "localhost", all 127.0.0.0/8 IPv4 addresses,
// ::1, and IPv4-mapped loopback forms like ::ffff:127.0.0.1.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validate(cfg *Config) error {
	if cfg.MaxAgentConnections < 0 {
		return fmt.Errorf("max_agent_connections must not be negative")
	}
	// Require authentication for non-loopback bindings.
	if !isLoopbackHost(cfg.Host) {
		if cfg.Auth.Mode == "none" {
			return fmt.Errorf("authentication required for non-localhost bindings")
		}
		if len(cfg.AllowedOrigins) == 0 {
			return fmt.Errorf("allowed_origins required for non-localhost bindings (set allowed_origins or bind to loopback)")
		}
	}

	for _, origin := range cfg.AllowedOrigins {
		if origin == "*" {
			return fmt.Errorf("wildcard origins are not permitted in allowed_origins (specify explicit origins)")
		}
	}
	switch cfg.Auth.Mode {
	case "none":
		// ok — only allowed on localhost
	case "token":
		if cfg.Auth.Token == "" && cfg.Auth.TokenEnvVar == "" {
			return fmt.Errorf("auth.token or auth.token_env_var required for token authentication")
		}
	default:
		return fmt.Errorf("invalid auth mode %q: must be \"none\" or \"token\"", cfg.Auth.Mode)
	}

	if cfg.HubAuth.Token == "" && cfg.HubAuth.TokenEnvVar == "" {
		return fmt.Errorf("hub_auth.token or hub_auth.token_env_var required")
	}

	if cfg.Heartbeat.Interval <= 0 {
		return fmt.Errorf("heartbeat.interval must be positive")
	}
	if cfg.Heartbeat.Timeout <= 0 {
		return fmt.Errorf("heartbeat.timeout must be positive")
	}
	if cfg.AgentTTL <= 0 {
		return fmt.Errorf("agent_ttl must be positive")
	}
	if cfg.Heartbeat.KeepaliveInterval < 0 {
		return fmt.Errorf("heartbeat.keepalive_interval must not be negative (set to 0 to disable)")
	}
	// Note: zero values are already replaced by applyDefaults, so a negative
	// value here means the user explicitly set a nonsensical config.
	if cfg.RateLimit.RequestsPerSecond < 0 {
		return fmt.Errorf("rate_limit.requests_per_second must not be negative")
	}
	if cfg.RateLimit.Burst < 0 {
		return fmt.Errorf("rate_limit.burst must not be negative")
	}
	if cfg.Terminal.IdleTimeout < 0 {
		return fmt.Errorf("terminal.idle_timeout must not be negative")
	}

	seen := make(map[string]bool)
	for i, p := range cfg.ConfigWrite.Principals {
		if !principalNameRe.MatchString(p.Name) {
			return fmt.Errorf("config_write.principals[%d].name must match %s", i, principalNameRe.String())
		}
		if seen[p.Name] {
			return fmt.Errorf("config_write.principals: duplicate name %q", p.Name)
		}
		seen[p.Name] = true
		if p.TokenEnvVar == "" {
			return fmt.Errorf("config_write.principals[%d].token_env_var required", i)
		}
	}
	if len(cfg.ConfigWrite.Principals) > 0 && cfg.Audit.Path == "" {
		return fmt.Errorf("audit.path required when config_write.principals is set")
	}
	// Zero values are replaced by applyDefaults.
	if cfg.Audit.MaxBytes != 0 && cfg.Audit.MaxBytes < minAuditMaxBytes {
		return fmt.Errorf("audit.max_bytes must be at least %d", minAuditMaxBytes)
	}
	if cfg.Audit.MaxFiles < 0 {
		return fmt.Errorf("audit.max_files must be at least 1")
	}
	if cfg.Audit.MaxFiles > maxAuditMaxFiles {
		return fmt.Errorf("audit.max_files must be at most %d", maxAuditMaxFiles)
	}

	switch cfg.AgentIdentity.Mode {
	case "", AgentIdentityModeTransitional: // "" is defaulted to transitional
	case AgentIdentityModeRequired:
		if cfg.AgentIdentity.PinFile == "" {
			return fmt.Errorf("agent_identity.pin_file required when agent_identity.mode is %q", AgentIdentityModeRequired)
		}
	default:
		return fmt.Errorf("invalid agent_identity.mode %q: must be %q or %q",
			cfg.AgentIdentity.Mode, AgentIdentityModeTransitional, AgentIdentityModeRequired)
	}

	nets, err := ParseTrustedProxies(cfg.TrustedProxies)
	if err != nil {
		return err
	}
	cfg.TrustedProxyNets = nets

	return nil
}
