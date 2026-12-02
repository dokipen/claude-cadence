package config

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	sharedrelay "github.com/dokipen/claude-cadence/services/shared/relay"
)

// AuthConfig holds authentication settings.
type AuthConfig struct {
	Mode        string `yaml:"mode"`          // "none", "token"
	Token       string `yaml:"token"`         // shared bearer token
	TokenEnvVar string `yaml:"token_env_var"` // env var override for token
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

// VaultConfig holds HashiCorp Vault connection settings.
type VaultConfig struct {
	Address    string `yaml:"address"`     // Vault server address
	AuthMethod string `yaml:"auth_method"` // "token" or "approle"

	// Token auth fields.
	Token       string `yaml:"token"`
	TokenEnvVar string `yaml:"token_env_var"` // env var override (default: VAULT_TOKEN)

	// AppRole auth fields.
	RoleID         string `yaml:"role_id"`
	SecretID       string `yaml:"secret_id"`
	SecretIDEnvVar string `yaml:"secret_id_env_var"` // env var override for secret_id
}

// ResolveToken returns the Vault token, preferring the env var if set.
func (v *VaultConfig) ResolveToken() string {
	envVar := v.TokenEnvVar
	if envVar == "" {
		envVar = "VAULT_TOKEN"
	}
	if val := os.Getenv(envVar); val != "" {
		return val
	}
	return v.Token
}

// ResolveSecretID returns the AppRole secret ID, preferring the env var if set.
func (v *VaultConfig) ResolveSecretID() string {
	if v.SecretIDEnvVar != "" {
		if val := os.Getenv(v.SecretIDEnvVar); val != "" {
			return val
		}
	}
	return v.SecretID
}

// HubConfig holds optional hub connection settings.
type HubConfig struct {
	URL               string        `yaml:"url"`
	Name              string        `yaml:"name"`
	Token             string        `yaml:"token"`
	TokenEnvVar       string        `yaml:"token_env_var"`
	ReconnectInterval time.Duration `yaml:"-"`
	RawReconnect      string        `yaml:"reconnect_interval"`
	KeepaliveInterval time.Duration `yaml:"-"`
	RawKeepalive      string        `yaml:"keepalive_interval"`
}

// ResolveToken returns the hub token, preferring the env var if set.
func (h *HubConfig) ResolveToken() string {
	if h.TokenEnvVar != "" {
		if v := os.Getenv(h.TokenEnvVar); v != "" {
			return v
		}
	}
	return h.Token
}

// SessionConfig holds session persistence settings.
type SessionConfig struct {
	Dir string `yaml:"dir"` // directory for persisted session state; empty disables persistence
}

// Config is the top-level agentd configuration.
type Config struct {
	RootDir  string             `yaml:"root_dir"`
	Ttyd     TtydConfig         `yaml:"ttyd"` // Most fields deprecated after PTY migration; advertise_address is deprecated (direct mode, backward-compat only)
	PTY      PTYConfig          `yaml:"pty"`
	Log      LogConfig          `yaml:"log"`
	Profiles map[string]Profile `yaml:"profiles"`
	Auth     AuthConfig         `yaml:"auth"`
	Vault    *VaultConfig       `yaml:"vault"`
	Cleanup  CleanupConfig      `yaml:"cleanup"`
	Hub      *HubConfig         `yaml:"hub"`
	Session  SessionConfig      `yaml:"session"`
}

// CleanupConfig holds stale session cleanup settings.
type CleanupConfig struct {
	StaleSessionTTL       time.Duration `yaml:"-"`
	ReapInterval          time.Duration `yaml:"-"`
	CreatingSessionTTL    time.Duration `yaml:"-"`
	ErrorSessionTTL       time.Duration `yaml:"-"`
	NoPTYHold             time.Duration `yaml:"-"`
	RawTTL                string        `yaml:"stale_session_ttl"`
	RawReapInterval       string        `yaml:"session_reap_interval"`
	RawCreatingSessionTTL string        `yaml:"creating_session_ttl"`
	RawErrorSessionTTL    string        `yaml:"error_session_ttl"`
	RawNoPTYHold          string        `yaml:"no_pty_hold"`
}

// TtydConfig holds ttyd websocket terminal settings.
type TtydConfig struct {
	Enabled          bool   `yaml:"enabled"`
	BasePort         int    `yaml:"base_port"`
	MaxPorts         int    `yaml:"max_ports"`
	BindAddress      string `yaml:"bind_address"`
	AdvertiseAddress string `yaml:"advertise_address"`
}

// PTYConfig holds PTY manager settings.
type PTYConfig struct {
	BufferSize      int    `yaml:"buffer_size"`      // ring buffer size in bytes; must be < 1 MB (see #344)
	WebSocketScheme string `yaml:"websocket_scheme"` // "ws" or "wss"; defaults to "ws"
	MaxSessions     int    `yaml:"max_sessions"`     // max concurrent sessions; 0 means unlimited
}

// LogConfig holds logging settings.
type LogConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
	Path   string `yaml:"path"` // path to stderr log file; empty = use journald on Linux
}

// Profile defines an agent profile with its command and repo.
type Profile struct {
	// Name is a human-readable display label for this profile. When present, the
	// UI shows Name instead of the dictionary key. The dictionary key always
	// remains the internal identifier used to select and reference the profile.
	Name        string `yaml:"name"`
	Repo        string `yaml:"repo"`
	Command     string `yaml:"command"`
	Description string `yaml:"description"`
	VaultSecret string `yaml:"vault_secret"` // Vault path for credentials (e.g. "secret/data/agentd/github/repo")
	PluginDir   string `yaml:"plugin_dir"`   // Claude Code plugin directory (available as {{.PluginDir}} in command template)
	Type        string `yaml:"type"`         // "agent" or "shell"; defaults to "agent"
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
	if cfg.Log.Level == "" {
		cfg.Log.Level = "info"
	}
	if cfg.Log.Format == "" {
		cfg.Log.Format = "json"
	}
	if cfg.Auth.Mode == "" {
		cfg.Auth.Mode = "none"
	}
	if cfg.Cleanup.RawTTL == "" {
		cfg.Cleanup.RawTTL = "1h"
	}
	if cfg.Cleanup.RawReapInterval == "" {
		cfg.Cleanup.RawReapInterval = "30s"
	}
	if cfg.Hub != nil {
		if cfg.Hub.RawReconnect == "" {
			cfg.Hub.RawReconnect = "5s"
		}
		if cfg.Hub.RawKeepalive == "" {
			cfg.Hub.RawKeepalive = "30s"
		}
	}
	if cfg.PTY.BufferSize == 0 {
		cfg.PTY.BufferSize = 1<<20 - 1 // leave 1 byte for ttyd frame prefix
	}
	if cfg.PTY.WebSocketScheme == "" {
		cfg.PTY.WebSocketScheme = "ws"
	}
	for name, p := range cfg.Profiles {
		if p.Type == "" {
			p.Type = "agent"
			cfg.Profiles[name] = p
		}
	}
}

func parseDurations(cfg *Config) error {
	ttl, err := time.ParseDuration(cfg.Cleanup.RawTTL)
	if err != nil {
		return fmt.Errorf("cleanup.stale_session_ttl: %w", err)
	}
	cfg.Cleanup.StaleSessionTTL = ttl

	reapInterval, err := time.ParseDuration(cfg.Cleanup.RawReapInterval)
	if err != nil {
		return fmt.Errorf("cleanup.session_reap_interval: %w", err)
	}
	cfg.Cleanup.ReapInterval = reapInterval

	if cfg.Hub != nil {
		reconnect, err := time.ParseDuration(cfg.Hub.RawReconnect)
		if err != nil {
			return fmt.Errorf("hub.reconnect_interval: %w", err)
		}
		cfg.Hub.ReconnectInterval = reconnect

		keepalive, err := time.ParseDuration(cfg.Hub.RawKeepalive)
		if err != nil {
			return fmt.Errorf("hub.keepalive_interval: %w", err)
		}
		cfg.Hub.KeepaliveInterval = keepalive
	}

	if cfg.Cleanup.RawCreatingSessionTTL != "" {
		creatingTTL, err := time.ParseDuration(cfg.Cleanup.RawCreatingSessionTTL)
		if err != nil {
			return fmt.Errorf("cleanup.creating_session_ttl: %w", err)
		}
		cfg.Cleanup.CreatingSessionTTL = creatingTTL
	}

	if cfg.Cleanup.RawErrorSessionTTL != "" {
		errorTTL, err := time.ParseDuration(cfg.Cleanup.RawErrorSessionTTL)
		if err != nil {
			return fmt.Errorf("cleanup.error_session_ttl: %w", err)
		}
		cfg.Cleanup.ErrorSessionTTL = errorTTL
	}

	if cfg.Cleanup.RawNoPTYHold == "" {
		cfg.Cleanup.RawNoPTYHold = "1h"
	}
	hold, err := time.ParseDuration(cfg.Cleanup.RawNoPTYHold)
	if err != nil {
		return fmt.Errorf("cleanup.no_pty_hold: %w", err)
	}
	cfg.Cleanup.NoPTYHold = hold

	return nil
}

func validate(cfg *Config) error {
	if len(cfg.Profiles) == 0 {
		return fmt.Errorf("at least one profile must be defined")
	}
	for name, p := range cfg.Profiles {
		if p.Command == "" {
			return fmt.Errorf("profile %q: command is required", name)
		}
		if p.Type != "" && p.Type != "agent" && p.Type != "shell" {
			return fmt.Errorf("profile %q: type must be \"shell\" or \"agent\", got %q", name, p.Type)
		}
	}

	// Validate ttyd.advertise_address format to prevent URL injection.
	if addr := cfg.Ttyd.AdvertiseAddress; addr != "" && strings.ContainsAny(addr, "/?#@") {
		return fmt.Errorf("ttyd.advertise_address: %q is not a valid host or host:port value", addr)
	}

	// Cleanup validation.
	if cfg.Cleanup.ReapInterval <= 0 {
		return fmt.Errorf("cleanup.session_reap_interval must be positive")
	}
	if cfg.Cleanup.StaleSessionTTL <= 0 {
		return fmt.Errorf("cleanup.stale_session_ttl must be positive")
	}

	switch cfg.Auth.Mode {
	case "none":
		// ok
	case "token":
		if cfg.Auth.Token == "" && cfg.Auth.TokenEnvVar == "" {
			return fmt.Errorf("token or token_env_var required for token authentication")
		}
	default:
		return fmt.Errorf("invalid auth mode %q: must be \"none\" or \"token\"", cfg.Auth.Mode)
	}

	// Vault config validation.
	if cfg.Vault != nil {
		if cfg.Vault.Address == "" {
			return fmt.Errorf("vault.address is required when vault is configured")
		}
		switch cfg.Vault.AuthMethod {
		case "token":
			// Token is resolved at runtime from env var.
		case "approle":
			if cfg.Vault.RoleID == "" {
				return fmt.Errorf("vault.role_id is required for approle auth")
			}
		default:
			return fmt.Errorf("invalid vault.auth_method %q: must be \"token\" or \"approle\"", cfg.Vault.AuthMethod)
		}
	}

	// Validate profiles with vault_secret have vault configured.
	for name, p := range cfg.Profiles {
		if p.VaultSecret != "" && cfg.Vault == nil {
			return fmt.Errorf("profile %q has vault_secret but no vault config", name)
		}
	}

	// Validate PTY config. A full-buffer snapshot replay is relayed to the hub
	// as ttyd prefix (1) + buffer + relay header (17) =
	// sharedrelay.MaxSnapshotFrameSize, which the hub's agent-connection read
	// limit (sharedrelay.AgentMaxMessageSize) is sized to exceed. Capping the
	// buffer here keeps that frame bound valid regardless of config.
	const maxBufferSize = sharedrelay.MaxPTYBufferSize
	if cfg.PTY.BufferSize > maxBufferSize {
		return fmt.Errorf("pty.buffer_size (%d) must be <= %d so a full snapshot relay frame stays within the hub message limit", cfg.PTY.BufferSize, maxBufferSize)
	}
	if cfg.PTY.MaxSessions < 0 {
		return fmt.Errorf("pty.max_sessions must be >= 0 (0 means unlimited)")
	}
	if cfg.Cleanup.CreatingSessionTTL < 0 {
		return fmt.Errorf("cleanup.creating_session_ttl must be >= 0 (0 means disabled)")
	}
	if cfg.Cleanup.NoPTYHold < 0 {
		return fmt.Errorf("cleanup.no_pty_hold must be >= 0 (0 means unlimited)")
	}
	if cfg.Cleanup.ErrorSessionTTL < 0 {
		return fmt.Errorf("cleanup.error_session_ttl must be >= 0 (0 means disabled)")
	}
	switch cfg.PTY.WebSocketScheme {
	case "ws", "wss":
		// ok
	default:
		return fmt.Errorf("invalid pty.websocket_scheme %q: must be \"ws\" or \"wss\"", cfg.PTY.WebSocketScheme)
	}

	// Validate hub config.
	if cfg.Hub != nil {
		if cfg.Hub.URL == "" {
			return fmt.Errorf("hub.url is required when hub is configured")
		}
		if cfg.Hub.Name == "" {
			return fmt.Errorf("hub.name is required when hub is configured")
		}
		if cfg.Hub.Token == "" && cfg.Hub.TokenEnvVar == "" {
			return fmt.Errorf("hub.token or hub.token_env_var required when hub is configured")
		}
		if cfg.Hub.KeepaliveInterval != 0 && cfg.Hub.KeepaliveInterval < time.Second {
			return fmt.Errorf("hub.keepalive_interval must be >= 1s or 0 (disabled), got %v", cfg.Hub.KeepaliveInterval)
		}
	}

	return nil
}

// LogDeprecations logs warnings for any deprecated config fields that are set
// to non-default values. Call this after the logger is fully configured.
func (c *Config) LogDeprecations(log *slog.Logger) {
	if c.Ttyd.Enabled {
		log.Warn("config key ttyd.enabled is deprecated and has no effect; remove it from your config")
	}
	if c.Ttyd.BasePort != 0 {
		log.Warn("config key ttyd.base_port is deprecated and has no effect; remove it from your config")
	}
	if c.Ttyd.MaxPorts != 0 {
		log.Warn("config key ttyd.max_ports is deprecated and has no effect; remove it from your config")
	}
	if c.Ttyd.BindAddress != "" {
		log.Warn("config key ttyd.bind_address is deprecated and has no effect; remove it from your config")
	}
	if c.Ttyd.AdvertiseAddress != "" {
		log.Warn("config key ttyd.advertise_address is deprecated; terminal connections use the hub relay by default. Remove it from your config")
	}
}
