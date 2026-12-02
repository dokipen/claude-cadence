package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// validYAML returns a minimal valid YAML config string.
func validYAML() string {
	return `
host: 127.0.0.1
port: 4200
auth:
  mode: token
  token: test-secret
hub_auth:
  token: hub-secret
heartbeat:
  interval: 30s
  timeout: 10s
agent_ttl: 5m
`
}

// writeConfig is a test helper that writes YAML content to a temp file and
// returns the file path.
func writeConfig(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}
	return path
}

// --- Load ---

func TestLoad_ValidYAML(t *testing.T) {
	path := writeConfig(t, validYAML())
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if cfg.Host != "127.0.0.1" {
		t.Errorf("expected host 127.0.0.1, got %q", cfg.Host)
	}
	if cfg.Port != 4200 {
		t.Errorf("expected port 4200, got %d", cfg.Port)
	}
	if cfg.Auth.Token != "test-secret" {
		t.Errorf("expected auth token %q, got %q", "test-secret", cfg.Auth.Token)
	}
	if cfg.Heartbeat.Interval != 30*time.Second {
		t.Errorf("expected heartbeat interval 30s, got %v", cfg.Heartbeat.Interval)
	}
	if cfg.Heartbeat.Timeout != 10*time.Second {
		t.Errorf("expected heartbeat timeout 10s, got %v", cfg.Heartbeat.Timeout)
	}
	if cfg.AgentTTL != 5*time.Minute {
		t.Errorf("expected agent_ttl 5m, got %v", cfg.AgentTTL)
	}
}

func TestLoad_MissingFile(t *testing.T) {
	_, err := Load("/nonexistent/path/config.yaml")
	if err == nil {
		t.Fatal("expected error for missing file")
	}
	if !strings.Contains(err.Error(), "reading config file") {
		t.Errorf("expected 'reading config file' in error, got %q", err.Error())
	}
}

func TestLoad_InvalidYAML(t *testing.T) {
	path := writeConfig(t, "{{invalid yaml}}")
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for invalid YAML")
	}
	if !strings.Contains(err.Error(), "parsing config file") {
		t.Errorf("expected 'parsing config file' in error, got %q", err.Error())
	}
}

// --- applyDefaults ---

func TestApplyDefaults_ZeroValueConfig(t *testing.T) {
	var cfg Config
	applyDefaults(&cfg)

	checks := []struct {
		name string
		got  any
		want any
	}{
		{"Host", cfg.Host, "127.0.0.1"},
		{"Port", cfg.Port, 4200},
		{"Auth.Mode", cfg.Auth.Mode, "token"},
		{"Heartbeat.RawInterval", cfg.Heartbeat.RawInterval, "30s"},
		{"Heartbeat.RawTimeout", cfg.Heartbeat.RawTimeout, "10s"},
		{"RawTTL", cfg.RawTTL, "5m"},
		{"RateLimit.RequestsPerSecond", cfg.RateLimit.RequestsPerSecond, 100.0},
		{"RateLimit.Burst", cfg.RateLimit.Burst, 200},
		{"Log.Level", cfg.Log.Level, "info"},
		{"Log.Format", cfg.Log.Format, "json"},
		{"Audit.MaxBytes", cfg.Audit.MaxBytes, int64(16 << 20)},
		{"Audit.MaxFiles", cfg.Audit.MaxFiles, 4},
	}

	for _, c := range checks {
		t.Run(c.name, func(t *testing.T) {
			if c.got != c.want {
				t.Errorf("expected %v, got %v", c.want, c.got)
			}
		})
	}
}

func TestApplyDefaults_DoesNotOverrideExistingValues(t *testing.T) {
	cfg := Config{
		Host: "0.0.0.0",
		Port: 9999,
		Auth: AuthConfig{Mode: "none"},
		Heartbeat: HeartbeatConfig{
			RawInterval: "1m",
			RawTimeout:  "5s",
		},
		RawTTL:    "10m",
		RateLimit: RateLimitConfig{RequestsPerSecond: 50, Burst: 25},
		Log:       LogConfig{Level: "debug", Format: "text"},
	}
	applyDefaults(&cfg)

	if cfg.Host != "0.0.0.0" {
		t.Errorf("expected host preserved as 0.0.0.0, got %q", cfg.Host)
	}
	if cfg.Port != 9999 {
		t.Errorf("expected port preserved as 9999, got %d", cfg.Port)
	}
	if cfg.Auth.Mode != "none" {
		t.Errorf("expected auth mode preserved as none, got %q", cfg.Auth.Mode)
	}
	if cfg.RateLimit.RequestsPerSecond != 50 {
		t.Errorf("expected rate limit preserved as 50, got %f", cfg.RateLimit.RequestsPerSecond)
	}
}

// --- parseDurations ---

func TestParseDurations_ValidStrings(t *testing.T) {
	cfg := Config{
		Heartbeat: HeartbeatConfig{
			RawInterval: "1m",
			RawTimeout:  "15s",
		},
		RawTTL: "10m",
	}
	if err := parseDurations(&cfg); err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if cfg.Heartbeat.Interval != time.Minute {
		t.Errorf("expected interval 1m, got %v", cfg.Heartbeat.Interval)
	}
	if cfg.Heartbeat.Timeout != 15*time.Second {
		t.Errorf("expected timeout 15s, got %v", cfg.Heartbeat.Timeout)
	}
	if cfg.AgentTTL != 10*time.Minute {
		t.Errorf("expected agent_ttl 10m, got %v", cfg.AgentTTL)
	}
}

func TestParseDurations_InvalidStrings(t *testing.T) {
	tests := []struct {
		name        string
		interval    string
		timeout     string
		ttl         string
		wantContain string
	}{
		{
			name:        "invalid interval",
			interval:    "notaduration",
			timeout:     "10s",
			ttl:         "5m",
			wantContain: "heartbeat.interval",
		},
		{
			name:        "invalid timeout",
			interval:    "30s",
			timeout:     "notaduration",
			ttl:         "5m",
			wantContain: "heartbeat.timeout",
		},
		{
			name:        "invalid agent_ttl",
			interval:    "30s",
			timeout:     "10s",
			ttl:         "notaduration",
			wantContain: "agent_ttl",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Heartbeat: HeartbeatConfig{
					RawInterval: tt.interval,
					RawTimeout:  tt.timeout,
				},
				RawTTL: tt.ttl,
			}
			err := parseDurations(&cfg)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tt.wantContain) {
				t.Errorf("expected error containing %q, got %q", tt.wantContain, err.Error())
			}
		})
	}
}

// --- validate ---

func TestValidate_AuthModeNoneOnLocalhost(t *testing.T) {
	hosts := []string{"127.0.0.1", "localhost", "::1"}
	for _, host := range hosts {
		t.Run(host, func(t *testing.T) {
			cfg := &Config{
				Host:    host,
				Auth:    AuthConfig{Mode: "none"},
				HubAuth: HubAuthConfig{Token: "hub-secret"},
				Heartbeat: HeartbeatConfig{
					Interval: 30 * time.Second,
					Timeout:  10 * time.Second,
				},
				AgentTTL: 5 * time.Minute,
			}
			if err := validate(cfg); err != nil {
				t.Errorf("expected no error, got: %v", err)
			}
		})
	}
}

func TestValidate_AuthModeNoneOnNonLocalhost(t *testing.T) {
	cfg := &Config{
		Host:    "0.0.0.0",
		Auth:    AuthConfig{Mode: "none"},
		HubAuth: HubAuthConfig{Token: "hub-secret"},
		Heartbeat: HeartbeatConfig{
			Interval: 30 * time.Second,
			Timeout:  10 * time.Second,
		},
		AgentTTL: 5 * time.Minute,
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for non-localhost without auth")
	}
	want := "authentication required for non-localhost bindings"
	if err.Error() != want {
		t.Errorf("expected %q, got %q", want, err.Error())
	}
}

func TestValidate_LoopbackVariants(t *testing.T) {
	tests := []struct {
		host       string
		isLoopback bool
	}{
		// loopback hosts — auth: none should be accepted
		{"127.0.0.1", true},
		{"localhost", true},
		{"::1", true},
		{"LOCALHOST", true},
		{"::ffff:127.0.0.1", true},
		{"::ffff:7f00:1", true},
		{"0:0:0:0:0:0:0:1", true}, // expanded ::1
		{"127.0.0.2", true},       // other 127.0.0.0/8 address
		// non-loopback hosts — auth: none should be rejected
		{"0.0.0.0", false},
		{"192.168.1.1", false},
		{"10.0.0.1", false},
	}

	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			cfg := &Config{
				Host:    tt.host,
				Auth:    AuthConfig{Mode: "none"},
				HubAuth: HubAuthConfig{Token: "hub-secret"},
				Heartbeat: HeartbeatConfig{
					Interval: 30 * time.Second,
					Timeout:  10 * time.Second,
				},
				AgentTTL: 5 * time.Minute,
			}
			err := validate(cfg)
			if tt.isLoopback {
				if err != nil {
					t.Errorf("expected no auth error for loopback host %q, got: %v", tt.host, err)
				}
			} else {
				if err == nil {
					t.Fatalf("expected auth error for non-loopback host %q, got nil", tt.host)
				}
				if !strings.Contains(err.Error(), "authentication required") {
					t.Errorf("expected error containing \"authentication required\" for host %q, got %q", tt.host, err.Error())
				}
			}
		})
	}
}

func TestValidate_AllowedOriginsUnsetOnNonLocalhost(t *testing.T) {
	cfg := &Config{
		Host:    "0.0.0.0",
		Auth:    AuthConfig{Mode: "token", Token: "secret"},
		HubAuth: HubAuthConfig{Token: "hub-secret"},
		Heartbeat: HeartbeatConfig{
			Interval: 30 * time.Second,
			Timeout:  10 * time.Second,
		},
		AgentTTL: 5 * time.Minute,
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for non-localhost without allowed_origins")
	}
	want := "allowed_origins required for non-localhost bindings (set allowed_origins or bind to loopback)"
	if err.Error() != want {
		t.Errorf("expected %q, got %q", want, err.Error())
	}
}

func TestValidate_AllowedOriginsSetOnNonLocalhost(t *testing.T) {
	cfg := &Config{
		Host:           "0.0.0.0",
		Auth:           AuthConfig{Mode: "token", Token: "secret"},
		HubAuth:        HubAuthConfig{Token: "hub-secret"},
		AllowedOrigins: []string{"https://example.com"},
		Heartbeat: HeartbeatConfig{
			Interval: 30 * time.Second,
			Timeout:  10 * time.Second,
		},
		AgentTTL: 5 * time.Minute,
	}
	if err := validate(cfg); err != nil {
		t.Errorf("expected no error for non-localhost with allowed_origins set, got: %v", err)
	}
}

func TestValidate_WildcardAllowedOriginsRejected(t *testing.T) {
	cfg := &Config{
		Host:           "0.0.0.0",
		Auth:           AuthConfig{Mode: "token", Token: "secret"},
		HubAuth:        HubAuthConfig{Token: "hub-secret"},
		AllowedOrigins: []string{"*"},
		Heartbeat: HeartbeatConfig{
			Interval: 30 * time.Second,
			Timeout:  10 * time.Second,
		},
		AgentTTL: 5 * time.Minute,
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for wildcard allowed_origins")
	}
	if !strings.Contains(err.Error(), "wildcard origins") {
		t.Errorf("expected error explaining wildcard origins are not permitted, got: %v", err)
	}
}
func TestValidate_TokenAuthWithoutTokenOrEnvVar(t *testing.T) {
	cfg := &Config{
		Host:    "127.0.0.1",
		Auth:    AuthConfig{Mode: "token"},
		HubAuth: HubAuthConfig{Token: "hub-secret"},
		Heartbeat: HeartbeatConfig{
			Interval: 30 * time.Second,
			Timeout:  10 * time.Second,
		},
		AgentTTL: 5 * time.Minute,
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for token auth without token value")
	}
	want := "auth.token or auth.token_env_var required for token authentication"
	if err.Error() != want {
		t.Errorf("expected %q, got %q", want, err.Error())
	}
}

func TestValidate_TokenAuthWithToken(t *testing.T) {
	cfg := &Config{
		Host:    "127.0.0.1",
		Auth:    AuthConfig{Mode: "token", Token: "secret"},
		HubAuth: HubAuthConfig{Token: "hub-secret"},
		Heartbeat: HeartbeatConfig{
			Interval: 30 * time.Second,
			Timeout:  10 * time.Second,
		},
		AgentTTL: 5 * time.Minute,
	}
	if err := validate(cfg); err != nil {
		t.Errorf("expected no error, got: %v", err)
	}
}

func TestValidate_TokenAuthWithEnvVar(t *testing.T) {
	cfg := &Config{
		Host:    "127.0.0.1",
		Auth:    AuthConfig{Mode: "token", TokenEnvVar: "MY_TOKEN"},
		HubAuth: HubAuthConfig{Token: "hub-secret"},
		Heartbeat: HeartbeatConfig{
			Interval: 30 * time.Second,
			Timeout:  10 * time.Second,
		},
		AgentTTL: 5 * time.Minute,
	}
	if err := validate(cfg); err != nil {
		t.Errorf("expected no error, got: %v", err)
	}
}

func TestValidate_InvalidAuthMode(t *testing.T) {
	cfg := &Config{
		Host:    "127.0.0.1",
		Auth:    AuthConfig{Mode: "invalid"},
		HubAuth: HubAuthConfig{Token: "hub-secret"},
		Heartbeat: HeartbeatConfig{
			Interval: 30 * time.Second,
			Timeout:  10 * time.Second,
		},
		AgentTTL: 5 * time.Minute,
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for invalid auth mode")
	}
	if !strings.Contains(err.Error(), "invalid auth mode") {
		t.Errorf("expected error containing 'invalid auth mode', got %q", err.Error())
	}
}

func TestValidate_MissingHubAuthToken(t *testing.T) {
	cfg := &Config{
		Host:    "127.0.0.1",
		Auth:    AuthConfig{Mode: "token", Token: "secret"},
		HubAuth: HubAuthConfig{},
		Heartbeat: HeartbeatConfig{
			Interval: 30 * time.Second,
			Timeout:  10 * time.Second,
		},
		AgentTTL: 5 * time.Minute,
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for missing hub_auth token")
	}
	want := "hub_auth.token or hub_auth.token_env_var required"
	if err.Error() != want {
		t.Errorf("expected %q, got %q", want, err.Error())
	}
}

func TestValidate_ZeroDurations(t *testing.T) {
	tests := []struct {
		name        string
		interval    time.Duration
		timeout     time.Duration
		ttl         time.Duration
		wantContain string
	}{
		{
			name:        "zero heartbeat interval",
			interval:    0,
			timeout:     10 * time.Second,
			ttl:         5 * time.Minute,
			wantContain: "heartbeat.interval must be positive",
		},
		{
			name:        "zero heartbeat timeout",
			interval:    30 * time.Second,
			timeout:     0,
			ttl:         5 * time.Minute,
			wantContain: "heartbeat.timeout must be positive",
		},
		{
			name:        "zero agent TTL",
			interval:    30 * time.Second,
			timeout:     10 * time.Second,
			ttl:         0,
			wantContain: "agent_ttl must be positive",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{
				Host:    "127.0.0.1",
				Auth:    AuthConfig{Mode: "token", Token: "secret"},
				HubAuth: HubAuthConfig{Token: "hub-secret"},
				Heartbeat: HeartbeatConfig{
					Interval: tt.interval,
					Timeout:  tt.timeout,
				},
				AgentTTL: tt.ttl,
			}
			err := validate(cfg)
			if err == nil {
				t.Fatal("expected error")
			}
			if err.Error() != tt.wantContain {
				t.Errorf("expected %q, got %q", tt.wantContain, err.Error())
			}
		})
	}
}

func TestValidate_NegativeRateLimitFields(t *testing.T) {
	base := func() *Config {
		return &Config{
			Host:    "127.0.0.1",
			Auth:    AuthConfig{Mode: "token", Token: "secret"},
			HubAuth: HubAuthConfig{Token: "hub-secret"},
			Heartbeat: HeartbeatConfig{
				Interval: 30 * time.Second,
				Timeout:  10 * time.Second,
			},
			AgentTTL: 5 * time.Minute,
		}
	}

	t.Run("negative requests_per_second", func(t *testing.T) {
		cfg := base()
		cfg.RateLimit = RateLimitConfig{RequestsPerSecond: -1, Burst: 10}
		err := validate(cfg)
		if err == nil {
			t.Fatal("expected error for negative requests_per_second")
		}
		want := "rate_limit.requests_per_second must not be negative"
		if err.Error() != want {
			t.Errorf("expected %q, got %q", want, err.Error())
		}
	})

	t.Run("negative burst", func(t *testing.T) {
		cfg := base()
		cfg.RateLimit = RateLimitConfig{RequestsPerSecond: 10, Burst: -1}
		err := validate(cfg)
		if err == nil {
			t.Fatal("expected error for negative burst")
		}
		want := "rate_limit.burst must not be negative"
		if err.Error() != want {
			t.Errorf("expected %q, got %q", want, err.Error())
		}
	})
}

func TestValidate_NegativeIdleTimeout(t *testing.T) {
	cfg := &Config{
		Host:    "127.0.0.1",
		Auth:    AuthConfig{Mode: "token", Token: "secret"},
		HubAuth: HubAuthConfig{Token: "hub-secret"},
		Heartbeat: HeartbeatConfig{
			Interval: 30 * time.Second,
			Timeout:  10 * time.Second,
		},
		AgentTTL: 5 * time.Minute,
		Terminal: TerminalConfig{IdleTimeout: -1 * time.Second},
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for negative idle_timeout")
	}
	want := "terminal.idle_timeout must not be negative"
	if err.Error() != want {
		t.Errorf("expected %q, got %q", want, err.Error())
	}
}

// --- AuthConfig.ResolveToken ---

func TestAuthConfig_ResolveToken_InlineToken(t *testing.T) {
	a := &AuthConfig{Token: "hardcoded"}
	if got := a.ResolveToken(); got != "hardcoded" {
		t.Errorf("expected %q, got %q", "hardcoded", got)
	}
}

func TestAuthConfig_ResolveToken_EnvVarOverride(t *testing.T) {
	t.Setenv("TEST_AUTH_TOKEN", "fromenv")
	a := &AuthConfig{Token: "hardcoded", TokenEnvVar: "TEST_AUTH_TOKEN"}
	if got := a.ResolveToken(); got != "fromenv" {
		t.Errorf("expected %q, got %q", "fromenv", got)
	}
}

func TestAuthConfig_ResolveToken_EmptyEnvVarFallback(t *testing.T) {
	t.Setenv("TEST_AUTH_TOKEN", "")
	a := &AuthConfig{Token: "fallback", TokenEnvVar: "TEST_AUTH_TOKEN"}
	if got := a.ResolveToken(); got != "fallback" {
		t.Errorf("expected %q, got %q", "fallback", got)
	}
}

// --- HubAuthConfig.ResolveToken ---

func TestHubAuthConfig_ResolveToken_InlineToken(t *testing.T) {
	h := &HubAuthConfig{Token: "hub-hardcoded"}
	if got := h.ResolveToken(); got != "hub-hardcoded" {
		t.Errorf("expected %q, got %q", "hub-hardcoded", got)
	}
}

func TestHubAuthConfig_ResolveToken_EnvVarOverride(t *testing.T) {
	t.Setenv("TEST_HUB_TOKEN", "hub-fromenv")
	h := &HubAuthConfig{Token: "hub-hardcoded", TokenEnvVar: "TEST_HUB_TOKEN"}
	if got := h.ResolveToken(); got != "hub-fromenv" {
		t.Errorf("expected %q, got %q", "hub-fromenv", got)
	}
}

func TestHubAuthConfig_ResolveToken_EmptyEnvVarFallback(t *testing.T) {
	t.Setenv("TEST_HUB_TOKEN", "")
	h := &HubAuthConfig{Token: "hub-fallback", TokenEnvVar: "TEST_HUB_TOKEN"}
	if got := h.ResolveToken(); got != "hub-fallback" {
		t.Errorf("expected %q, got %q", "hub-fallback", got)
	}
}

func TestLoad_MaxAgentConnections(t *testing.T) {
	cfg, err := Load(writeConfig(t, validYAML()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.MaxAgentConnections != 32 {
		t.Errorf("default max_agent_connections = %d, want 32", cfg.MaxAgentConnections)
	}

	cfg, err = Load(writeConfig(t, validYAML()+"max_agent_connections: 5\n"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.MaxAgentConnections != 5 {
		t.Errorf("max_agent_connections = %d, want 5", cfg.MaxAgentConnections)
	}

	if _, err := Load(writeConfig(t, validYAML()+"max_agent_connections: -1\n")); err == nil {
		t.Error("expected error for negative max_agent_connections")
	}
}

func TestValidateConfigWrite(t *testing.T) {
	base := func() *Config {
		c := &Config{Host: "127.0.0.1", Auth: AuthConfig{Mode: "token", Token: "t"}, HubAuth: HubAuthConfig{Token: "h"}}
		applyDefaults(c)
		if err := parseDurations(c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	ok := base()
	ok.ConfigWrite.Principals = []PrincipalConfig{{Name: "alice", TokenEnvVar: "A"}, {Name: "ops-bot", TokenEnvVar: "B"}}
	ok.Audit.Path = "/var/lib/agent-hub/audit.jsonl"
	if err := validate(ok); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for name, mutate := range map[string]func(*Config){
		"no audit path":  func(c *Config) { c.Audit.Path = "" },
		"empty name":     func(c *Config) { c.ConfigWrite.Principals[0].Name = "" },
		"bad name":       func(c *Config) { c.ConfigWrite.Principals[0].Name = "a b" },
		"duplicate name": func(c *Config) { c.ConfigWrite.Principals[1].Name = "alice" },
		"no env var":     func(c *Config) { c.ConfigWrite.Principals[0].TokenEnvVar = "" },
	} {
		c := base()
		c.ConfigWrite.Principals = []PrincipalConfig{{Name: "alice", TokenEnvVar: "A"}, {Name: "ops-bot", TokenEnvVar: "B"}}
		c.Audit.Path = "/x"
		mutate(c)
		if err := validate(c); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	// No principals: audit path not required.
	if err := validate(base()); err != nil {
		t.Fatalf("default config: %v", err)
	}
}

func TestLoad_TrustedProxies(t *testing.T) {
	path := writeConfig(t, validYAML()+`
trusted_proxies:
  - 127.0.0.1
  - " 10.0.0.0/8 "
  - "::1"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []string{"127.0.0.1/32", "10.0.0.0/8", "::1/128"}
	if len(cfg.TrustedProxyNets) != len(want) {
		t.Fatalf("TrustedProxyNets = %v, want %v", cfg.TrustedProxyNets, want)
	}
	for i, n := range cfg.TrustedProxyNets {
		if n.String() != want[i] {
			t.Errorf("TrustedProxyNets[%d] = %s, want %s", i, n, want[i])
		}
	}
}

func TestLoad_TrustedProxiesDefaultEmpty(t *testing.T) {
	cfg, err := Load(writeConfig(t, validYAML()))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.TrustedProxyNets) != 0 {
		t.Errorf("TrustedProxyNets = %v, want empty", cfg.TrustedProxyNets)
	}
}

func TestLoad_TrustedProxiesInvalid(t *testing.T) {
	for _, entry := range []string{"not-an-ip", "10.0.0.0/33", "caddy", `""`, "0.0.0.0/0", `"::/0"`} {
		_, err := Load(writeConfig(t, validYAML()+"trusted_proxies:\n  - "+entry+"\n"))
		if err == nil || !strings.Contains(err.Error(), "trusted_proxies[0]") {
			t.Errorf("entry %s: err = %v, want trusted_proxies[0] error", entry, err)
		}
	}
}

func TestLoad_AuditRotation(t *testing.T) {
	cfg, err := Load(writeConfig(t, validYAML()+"audit:\n  path: /x/audit.jsonl\n  max_bytes: 1048576\n  max_files: 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Audit.MaxBytes != 1<<20 || cfg.Audit.MaxFiles != 2 {
		t.Fatalf("audit = %+v", cfg.Audit)
	}
	for _, bad := range []string{"max_bytes: 1024", "max_bytes: -1", "max_files: -1", "max_files: 101"} {
		_, err := Load(writeConfig(t, validYAML()+"audit:\n  path: /x/audit.jsonl\n  "+bad+"\n"))
		if err == nil || !strings.Contains(err.Error(), "audit.max_") {
			t.Errorf("%s: err = %v", bad, err)
		}
	}
}

func TestLoad_AgentIdentity(t *testing.T) {
	cfg, err := Load(writeConfig(t, validYAML()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AgentIdentity.Mode != AgentIdentityModeTransitional || cfg.AgentIdentity.PinFile != "" {
		t.Fatalf("default agent_identity = %+v, want transitional with no pin file", cfg.AgentIdentity)
	}

	cases := []struct {
		name    string
		yaml    string
		wantErr string
		mode    string
		pinFile string
	}{
		{name: "transitional with pin file", yaml: "agent_identity:\n  mode: transitional\n  pin_file: /var/lib/agent-hub/agent-pins.json\n",
			mode: "transitional", pinFile: "/var/lib/agent-hub/agent-pins.json"},
		{name: "transitional without pin file", yaml: "agent_identity:\n  mode: transitional\n", mode: "transitional"},
		{name: "required with pin file", yaml: "agent_identity:\n  mode: required\n  pin_file: /x/pins.json\n",
			mode: "required", pinFile: "/x/pins.json"},
		{name: "required without pin file", yaml: "agent_identity:\n  mode: required\n", wantErr: "agent_identity.pin_file required"},
		{name: "unknown mode", yaml: "agent_identity:\n  mode: strict\n", wantErr: "invalid agent_identity.mode"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, validYAML()+tc.yaml))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.AgentIdentity.Mode != tc.mode || cfg.AgentIdentity.PinFile != tc.pinFile {
				t.Fatalf("agent_identity = %+v", cfg.AgentIdentity)
			}
		})
	}
}
