package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/template"
	"time"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	sharedrelay "github.com/dokipen/claude-cadence/services/shared/relay"
)

// AuthConfig holds authentication settings.
type AuthConfig struct {
	Mode        string `yaml:"mode,omitempty"`          // "none", "token"
	Token       string `yaml:"token,omitempty"`         // shared bearer token
	TokenEnvVar string `yaml:"token_env_var,omitempty"` // env var override for token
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
	Address    string `yaml:"address,omitempty"`     // Vault server address
	AuthMethod string `yaml:"auth_method,omitempty"` // "token" or "approle"

	// Token auth fields.
	Token       string `yaml:"token,omitempty"`
	TokenEnvVar string `yaml:"token_env_var,omitempty"` // env var override (default: VAULT_TOKEN)

	// AppRole auth fields.
	RoleID         string `yaml:"role_id,omitempty"`
	SecretID       string `yaml:"secret_id,omitempty"`
	SecretIDEnvVar string `yaml:"secret_id_env_var,omitempty"` // env var override for secret_id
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
	URL               string        `yaml:"url,omitempty"`
	Name              string        `yaml:"name,omitempty"`
	Token             string        `yaml:"token,omitempty"`
	TokenEnvVar       string        `yaml:"token_env_var,omitempty"`
	ReconnectInterval time.Duration `yaml:"-"`
	RawReconnect      string        `yaml:"reconnect_interval,omitempty"`
	KeepaliveInterval time.Duration `yaml:"-"`
	RawKeepalive      string        `yaml:"keepalive_interval,omitempty"`
	// AllowConfigWrite opts this agentd in to the hub's writeConfig and
	// revertConfig RPCs, which replace this config file (and so can change the
	// commands agentd runs). Off by default; only the local operator can turn
	// it on, since a remote write can only keep or clear it.
	AllowConfigWrite bool `yaml:"allow_config_write,omitempty"`
	// APIURL is the hub's REST base URL (http(s), including /api/v1) that
	// agentd injects into sessions as AGENT_HUB_URL. Optional: when empty it
	// is derived from URL (see ResolveAPIURL).
	APIURL string `yaml:"api_url,omitempty"`
	// IdentityFile is the absolute path of this agentd's hub identity key
	// (#798), proven at register so the hub can bind the agent name to it.
	// Optional: defaults to <session.dir>/hub-identity.key (see
	// Config.HubIdentityFile). The file holds a private key; the path is not
	// secret.
	IdentityFile string `yaml:"identity_file,omitempty"`
}

// hubIdentityFileName is the default identity key file name in session.dir.
// It must not end in .json: the session persister loads every *.json there.
const hubIdentityFileName = "hub-identity.key"

// HubIdentityFile returns the hub identity key path: hub.identity_file when
// set, else hub-identity.key in session.dir, else "" (no identity: the hub
// cannot bind this agent's name to a key).
func (c *Config) HubIdentityFile() string {
	if c.Hub != nil && c.Hub.IdentityFile != "" {
		return c.Hub.IdentityFile
	}
	if c.Session.Dir != "" {
		return filepath.Join(c.Session.Dir, hubIdentityFileName)
	}
	return ""
}

// hubAgentWSPath is the agent WebSocket endpoint path on the hub; it is
// stripped from hub.url when deriving the REST base URL.
const hubAgentWSPath = "/ws/agent"

// hubAPIPath is the hub's REST API prefix.
const hubAPIPath = "/api/v1"

// ResolveAPIURL returns the hub REST base URL that sessions receive as
// AGENT_HUB_URL. An explicit api_url wins (it must be http(s) with a host and
// no credentials, query or fragment); otherwise it is derived from
// hub.url: ws -> http, wss -> https (http/https are kept), a trailing
// /ws/agent is replaced with /api/v1 (any other path is kept as a prefix),
// and userinfo, query and fragment are dropped so no credentials leak into
// the session environment. Returns an error when neither yields a usable
// http(s) URL.
func (h *HubConfig) ResolveAPIURL() (string, error) {
	if h.APIURL != "" {
		u, err := url.Parse(h.APIURL)
		if err != nil {
			return "", fmt.Errorf("hub.api_url is not a valid URL")
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return "", fmt.Errorf("hub.api_url must use http or https (got %q)", u.Scheme)
		}
		if u.Host == "" {
			return "", fmt.Errorf("hub.api_url must include a host")
		}
		if u.User != nil {
			return "", fmt.Errorf("hub.api_url must not contain credentials")
		}
		if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return "", fmt.Errorf("hub.api_url must not contain a query or fragment")
		}
		out := url.URL{Scheme: u.Scheme, Host: u.Host, Path: strings.TrimRight(u.Path, "/"), RawPath: strings.TrimRight(u.RawPath, "/")}
		return out.String(), nil
	}
	u, err := url.Parse(h.URL)
	if err != nil {
		return "", fmt.Errorf("hub.url is not a valid URL")
	}
	switch u.Scheme {
	case "ws", "http":
		u.Scheme = "http"
	case "wss", "https":
		u.Scheme = "https"
	default:
		return "", fmt.Errorf("cannot derive hub REST URL from hub.url scheme %q; set hub.api_url", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("cannot derive hub REST URL: hub.url has no host; set hub.api_url")
	}
	prefix := strings.TrimRight(u.Path, "/")
	prefix = strings.TrimSuffix(prefix, hubAgentWSPath)
	out := url.URL{Scheme: u.Scheme, Host: u.Host, Path: prefix + hubAPIPath}
	return out.String(), nil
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
	Dir string `yaml:"dir,omitempty"` // directory for persisted session state; empty disables persistence
}

// Config is the top-level agentd configuration.
//
// The omitempty yaml options only affect marshaling, which Write uses to
// produce a minimal config file; decoding is unaffected.
type Config struct {
	RootDir  string             `yaml:"root_dir,omitempty"`
	Ttyd     TtydConfig         `yaml:"ttyd,omitempty"` // Most fields deprecated after PTY migration; advertise_address is deprecated (direct mode, backward-compat only)
	PTY      PTYConfig          `yaml:"pty,omitempty"`
	Log      LogConfig          `yaml:"log,omitempty"`
	Profiles map[string]Profile `yaml:"profiles,omitempty"`
	Auth     AuthConfig         `yaml:"auth,omitempty"`
	Vault    *VaultConfig       `yaml:"vault,omitempty"`
	Cleanup  CleanupConfig      `yaml:"cleanup,omitempty"`
	Hub      *HubConfig         `yaml:"hub,omitempty"`
	Session  SessionConfig      `yaml:"session,omitempty"`
	// PluginSync controls how often agentd fast-forwards the git checkouts
	// that profiles load as plugins (plugin_dir).
	PluginSync PluginSyncConfig `yaml:"plugin_sync,omitempty"`
}

// DefaultPluginSyncInterval is how often plugin_dir checkouts are
// fast-forwarded when plugin_sync.interval is not set.
const DefaultPluginSyncInterval = 5 * time.Minute

// MinPluginSyncInterval is the shortest non-zero plugin_sync.interval, so a
// typo cannot make agentd fetch in a tight loop.
const MinPluginSyncInterval = 5 * time.Second

// PluginSyncConfig holds plugin checkout update settings. Each profile's
// plugin_dir that is a git checkout is fast-forwarded to its upstream at
// startup and then every Interval; a dirty, ahead or diverged checkout is
// reported and left alone. plugin_dir must be a checkout used only as the
// plugin, never a repo agents edit (see the agent-service skill).
type PluginSyncConfig struct {
	Interval    time.Duration `yaml:"-"`                  // 0 disables updates
	RawInterval string        `yaml:"interval,omitempty"` // default 5m; "0" disables
}

// CleanupConfig holds stale session cleanup settings.
type CleanupConfig struct {
	StaleSessionTTL       time.Duration `yaml:"-"`
	ReapInterval          time.Duration `yaml:"-"`
	CreatingSessionTTL    time.Duration `yaml:"-"`
	ErrorSessionTTL       time.Duration `yaml:"-"`
	NoPTYHold             time.Duration `yaml:"-"`
	RawTTL                string        `yaml:"stale_session_ttl,omitempty"`
	RawReapInterval       string        `yaml:"session_reap_interval,omitempty"`
	RawCreatingSessionTTL string        `yaml:"creating_session_ttl,omitempty"`
	RawErrorSessionTTL    string        `yaml:"error_session_ttl,omitempty"`
	RawNoPTYHold          string        `yaml:"no_pty_hold,omitempty"`
}

// TtydConfig holds ttyd websocket terminal settings.
type TtydConfig struct {
	Enabled          bool   `yaml:"enabled,omitempty"`
	BasePort         int    `yaml:"base_port,omitempty"`
	MaxPorts         int    `yaml:"max_ports,omitempty"`
	BindAddress      string `yaml:"bind_address,omitempty"`
	AdvertiseAddress string `yaml:"advertise_address,omitempty"`
}

// PTYConfig holds PTY manager settings.
type PTYConfig struct {
	BufferSize      int    `yaml:"buffer_size,omitempty"`      // ring buffer size in bytes; must be < 1 MB (see #344)
	WebSocketScheme string `yaml:"websocket_scheme,omitempty"` // "ws" or "wss"; defaults to "ws"
	MaxSessions     int    `yaml:"max_sessions,omitempty"`     // max concurrent sessions; 0 means unlimited
	// HolderDir is where per-session PTY holder sockets live. Defaults to
	// <session.dir>/holders. Set it when that path is too long for a unix
	// socket (sockets need a path under 104 bytes).
	HolderDir string `yaml:"holder_dir,omitempty"`
}

// LogConfig holds logging settings.
type LogConfig struct {
	Level  string `yaml:"level,omitempty"`
	Format string `yaml:"format,omitempty"`
	Path   string `yaml:"path,omitempty"` // path to stderr log file; empty = use journald on Linux
}

// Profile defines an agent profile with its command and repo.
type Profile struct {
	// Name is a human-readable display label for this profile. When present, the
	// UI shows Name instead of the dictionary key. The dictionary key always
	// remains the internal identifier used to select and reference the profile.
	Name        string `yaml:"name,omitempty"`
	Repo        string `yaml:"repo,omitempty"`
	Command     string `yaml:"command,omitempty"`
	Description string `yaml:"description,omitempty"`
	VaultSecret string `yaml:"vault_secret,omitempty"` // Vault path for credentials (e.g. "secret/data/agentd/github/repo")
	PluginDir   string `yaml:"plugin_dir,omitempty"`   // Claude Code plugin directory (available as {{.PluginDir}} in command template)
	Type        string `yaml:"type,omitempty"`         // "agent" or "shell"; defaults to "agent"
	// Harness names the agent CLI this profile runs ("claude", "agy",
	// "codex", "gemini", ...), reported to the hub so the ticket watcher
	// can read the session's screen with the right rules. Optional: when
	// unset, EffectiveHarness infers it from the command's binary. Set it
	// when the command starts with a wrapper (bwrap, a script).
	Harness string `yaml:"harness,omitempty"`
	// InheritEnv names credential env vars (see Config.CredentialEnvVars) that
	// this profile's sessions may still inherit from agentd's environment.
	// agentd strips them from every other session.
	InheritEnv []string `yaml:"inherit_env,omitempty"`
}

// envVarNameRe matches a valid environment variable name.
var envVarNameRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// CredentialEnvVars returns the names of the environment variables agentd
// reads its own credentials from: auth.token_env_var, the Vault token env var
// (vault.token_env_var, else VAULT_TOKEN, which agentd always consults),
// vault.secret_id_env_var and hub.token_env_var. agentd removes these from
// the environment sessions inherit, unless a profile lists them in
// inherit_env. The result is sorted and has no duplicates or empty names.
func (c *Config) CredentialEnvVars() []string {
	names := []string{"VAULT_TOKEN", c.Auth.TokenEnvVar}
	if c.Vault != nil {
		names = append(names, c.Vault.TokenEnvVar, c.Vault.SecretIDEnvVar)
	}
	if c.Hub != nil {
		names = append(names, c.Hub.TokenEnvVar)
	}
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Load reads and validates a YAML config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file: %w", err)
	}
	return Parse(data)
}

// Parse decodes and validates a YAML config document. It applies the same
// defaults, duration parsing and validation as Load, without touching disk.
// Unknown keys are ignored so existing configs keep loading.
func Parse(data []byte) (*Config, error) {
	return parse(data, false)
}

// parse is Parse; sanitize strips value excerpts from YAML errors, for errors
// returned over RPC rather than logged locally at startup.
func parse(data []byte, sanitize bool) (*Config, error) {
	var cfg Config
	if err := decode(data, &cfg, false, sanitize); err != nil {
		return nil, err
	}
	if err := finalize(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ParseStrict is Parse for configs submitted for writing (see Write). In
// addition to Parse's checks it rejects unknown keys and runs writeChecks,
// which verify profile command templates and paths on this host. Those checks
// are not applied at startup so existing configs keep loading. YAML errors
// are sanitized so they never echo submitted values.
func ParseStrict(data []byte) (*Config, error) {
	var cfg Config
	if err := decode(data, &cfg, true, true); err != nil {
		return nil, err
	}
	if err := finalize(&cfg); err != nil {
		return nil, err
	}
	if err := writeChecks(&cfg); err != nil {
		return nil, fmt.Errorf("validating config: %w", err)
	}
	return &cfg, nil
}

// yamlSnippetRe matches the backquoted source excerpts yaml.v3 embeds in type
// errors (e.g. "cannot unmarshal !!str `abc` into int"); they may echo a
// value. Excerpts may contain backquotes and newlines, so everything from the
// first to the last backquote in the message (or to its end) is removed. Line
// numbers before the first excerpt are kept.
var yamlSnippetRe = regexp.MustCompile("(?s)`.*`|`.*")

// decode unmarshals one YAML document into cfg. strict rejects unknown keys;
// sanitize strips value excerpts from errors. An empty document decodes to
// the zero Config (validation then reports what is missing).
func decode(data []byte, cfg *Config, strict, sanitize bool) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(strict)
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		msg := err.Error()
		if sanitize {
			msg = yamlSnippetRe.ReplaceAllString(msg, "<value>")
		}
		return fmt.Errorf("parsing config file: %s", msg)
	}
	return nil
}

func finalize(cfg *Config) error {
	applyDefaults(cfg)

	if err := parseDurations(cfg); err != nil {
		return fmt.Errorf("parsing config: %w", err)
	}

	if err := validate(cfg); err != nil {
		return fmt.Errorf("validating config: %w", err)
	}
	return nil
}

// writeChecks are extra validations applied only to configs submitted for
// writing: they check the profile command template and filesystem paths on
// this host, which a long-running agentd's on-disk config was never held to.
func writeChecks(cfg *Config) error {
	if cfg.RootDir != "" && !filepath.IsAbs(cfg.RootDir) {
		return fmt.Errorf("root_dir must be an absolute path")
	}
	names := make([]string, 0, len(cfg.Profiles))
	for name := range cfg.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p := cfg.Profiles[name]
		if _, err := template.New("cmd").Parse(p.Command); err != nil {
			return fmt.Errorf("profile %q: command is not a valid template", name)
		}
		if p.Repo != "" && cfg.RootDir == "" {
			return fmt.Errorf("profile %q: repo requires root_dir to be set", name)
		}
		if p.PluginDir != "" {
			if !filepath.IsAbs(p.PluginDir) {
				return fmt.Errorf("profile %q: plugin_dir must be an absolute path", name)
			}
			fi, err := os.Stat(p.PluginDir)
			if err != nil || !fi.IsDir() {
				return fmt.Errorf("profile %q: plugin_dir %q is not an existing directory", name, p.PluginDir)
			}
		}
	}
	return nil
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

	// The default is applied here rather than to RawInterval, so Write does
	// not add plugin_sync to configs that never set it.
	cfg.PluginSync.Interval = DefaultPluginSyncInterval
	if cfg.PluginSync.RawInterval != "" {
		interval, err := time.ParseDuration(cfg.PluginSync.RawInterval)
		if err != nil {
			return fmt.Errorf("plugin_sync.interval: %w", err)
		}
		if interval != 0 && interval < MinPluginSyncInterval {
			return fmt.Errorf("plugin_sync.interval must be 0 (off) or at least %s", MinPluginSyncInterval)
		}
		cfg.PluginSync.Interval = interval
	}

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
		if p.Harness != "" && !harnessRe.MatchString(p.Harness) {
			return fmt.Errorf("profile %q: harness %q must be a lowercase name (letters, digits, '-' or '_', at most 32 characters)", name, p.Harness)
		}
		for _, k := range p.InheritEnv {
			if !envVarNameRe.MatchString(k) {
				return fmt.Errorf("profile %q: inherit_env entry %q is not a valid env var name", name, k)
			}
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
	if cfg.PTY.HolderDir != "" && !filepath.IsAbs(cfg.PTY.HolderDir) {
		return fmt.Errorf("pty.holder_dir %q must be an absolute path", cfg.PTY.HolderDir)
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
		if err := validateHubName(cfg.Hub.Name); err != nil {
			return err
		}
		if cfg.Hub.Token == "" && cfg.Hub.TokenEnvVar == "" {
			return fmt.Errorf("hub.token or hub.token_env_var required when hub is configured")
		}
		if cfg.Hub.KeepaliveInterval != 0 && cfg.Hub.KeepaliveInterval < time.Second {
			return fmt.Errorf("hub.keepalive_interval must be >= 1s or 0 (disabled), got %v", cfg.Hub.KeepaliveInterval)
		}
		if cfg.Hub.APIURL != "" {
			if _, err := cfg.Hub.ResolveAPIURL(); err != nil {
				return err
			}
		}
		if cfg.Hub.IdentityFile != "" && !filepath.IsAbs(cfg.Hub.IdentityFile) {
			return fmt.Errorf("hub.identity_file %q must be an absolute path", cfg.Hub.IdentityFile)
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

// maxHubNameLen matches the agent-hub's limit on the agent name carried in a
// session messaging token (maxAgentNameLen in agent-hub internal/rest).
const maxHubNameLen = 128

// validateHubName refuses a hub.name the hub would reject inside a session
// messaging token (#739), which would otherwise surface only as a 401
// "malformed" on every message the sessions send. Keep in step with
// parseSessionToken and unsafeNameRune in agent-hub internal/rest.
func validateHubName(name string) error {
	if len(name) > maxHubNameLen {
		return fmt.Errorf("hub.name must be at most %d bytes, got %d", maxHubNameLen, len(name))
	}
	if !utf8.ValidString(name) {
		return fmt.Errorf("hub.name must be valid UTF-8")
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return fmt.Errorf("hub.name %q contains a control, format or separator character", name)
		}
	}
	return nil
}
