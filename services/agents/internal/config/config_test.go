package config

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	sharedrelay "github.com/dokipen/claude-cadence/services/shared/relay"
)

func validProfiles() map[string]Profile {
	return map[string]Profile{"test": {Command: "echo test"}}
}

func validCleanup() CleanupConfig {
	return CleanupConfig{
		StaleSessionTTL: time.Hour,
		ReapInterval:    30 * time.Second,
	}
}

func validPTY() PTYConfig {
	return PTYConfig{WebSocketScheme: "ws"}
}

func TestValidate_ZeroStaleSessionTTL(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup:  CleanupConfig{StaleSessionTTL: 0, ReapInterval: 30 * time.Second},
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for zero stale_session_ttl")
	}
}

func TestValidate_ValidLocalhostNoAuth(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
		PTY:      validPTY(),
	}
	if err := validate(cfg); err != nil {
		t.Errorf("expected no error, got: %v", err)
	}
}

func TestValidate_ValidLocalhostIPv6(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
		PTY:      validPTY(),
	}
	if err := validate(cfg); err != nil {
		t.Errorf("expected no error, got: %v", err)
	}
}

func TestValidate_ValidTokenAuth(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "token", Token: "mysecret"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
		PTY:      validPTY(),
	}
	if err := validate(cfg); err != nil {
		t.Errorf("expected no error, got: %v", err)
	}
}

func TestValidate_ValidTokenAuthWithEnvVar(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "token", TokenEnvVar: "AGENTD_TOKEN"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
		PTY:      validPTY(),
	}
	if err := validate(cfg); err != nil {
		t.Errorf("expected no error, got: %v", err)
	}
}

func TestValidate_TokenAuthWithoutToken(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "token"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for token auth without token value")
	}
	want := "token or token_env_var required for token authentication"
	if err.Error() != want {
		t.Errorf("expected %q, got %q", want, err.Error())
	}
}

func TestValidate_InvalidAuthMode(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "invalid"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for invalid auth mode")
	}
}

func TestResolveToken_ReturnsTokenWhenNoEnvVar(t *testing.T) {
	a := &AuthConfig{Token: "hardcoded"}
	if got := a.ResolveToken(); got != "hardcoded" {
		t.Errorf("expected %q, got %q", "hardcoded", got)
	}
}

func TestResolveToken_ReturnsEnvVarWhenSet(t *testing.T) {
	t.Setenv("TEST_AGENT_TOKEN", "fromenv")
	a := &AuthConfig{Token: "hardcoded", TokenEnvVar: "TEST_AGENT_TOKEN"}
	if got := a.ResolveToken(); got != "fromenv" {
		t.Errorf("expected %q, got %q", "fromenv", got)
	}
}

func TestResolveToken_FallsBackToTokenWhenEnvVarEmpty(t *testing.T) {
	t.Setenv("TEST_AGENT_TOKEN", "")
	_ = os.Setenv("TEST_AGENT_TOKEN", "")
	a := &AuthConfig{Token: "fallback", TokenEnvVar: "TEST_AGENT_TOKEN"}
	if got := a.ResolveToken(); got != "fallback" {
		t.Errorf("expected %q, got %q", "fallback", got)
	}
}

// --- HubConfig validation ---

func TestValidate_Hub_Valid_WithToken(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
		PTY:      validPTY(),
		Hub: &HubConfig{
			URL:               "wss://hub.example.com/ws/agent",
			Name:              "test-agent",
			Token:             "secret",
			ReconnectInterval: 5 * time.Second,
		},
	}
	if err := validate(cfg); err != nil {
		t.Errorf("expected no error, got: %v", err)
	}
}

func TestValidate_Hub_APIURL(t *testing.T) {
	for _, tt := range []struct {
		apiURL  string
		wantErr bool
	}{
		{"", false},
		{"https://hub.example.com/api/v1", false},
		{"wss://hub.example.com/api/v1", true},
		{"https://user:pw@hub.example.com/api/v1", true},
		{"https:///api/v1", true},
		{"https://hub.example.com/api/v1?token=x", true},
		{"https://hub.example.com/api/v1#frag", true},
		{"https://hub.example.com/api/v1/", false},
	} {
		tt := tt
		t.Run(tt.apiURL, func(t *testing.T) {
			cfg := &Config{
				Auth:     AuthConfig{Mode: "none"},
				Profiles: validProfiles(),
				Cleanup:  validCleanup(),
				PTY:      validPTY(),
				Hub: &HubConfig{
					URL:    "wss://hub.example.com/ws/agent",
					Name:   "test-agent",
					Token:  "secret",
					APIURL: tt.apiURL,
				},
			}
			err := validate(cfg)
			if (err != nil) != tt.wantErr {
				t.Errorf("api_url %q: validate() error = %v, wantErr %v", tt.apiURL, err, tt.wantErr)
			}
		})
	}
}

func TestValidate_Hub_Valid_WithTokenEnvVar(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
		PTY:      validPTY(),
		Hub: &HubConfig{
			URL:               "wss://hub.example.com/ws/agent",
			Name:              "test-agent",
			TokenEnvVar:       "HUB_AGENT_TOKEN",
			ReconnectInterval: 5 * time.Second,
		},
	}
	if err := validate(cfg); err != nil {
		t.Errorf("expected no error, got: %v", err)
	}
}

func TestValidate_Hub_MissingURL(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
		PTY:      validPTY(),
		Hub: &HubConfig{
			Name:              "test-agent",
			Token:             "secret",
			ReconnectInterval: 5 * time.Second,
		},
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for missing hub.url")
	}
	want := "hub.url is required when hub is configured"
	if err.Error() != want {
		t.Errorf("expected %q, got %q", want, err.Error())
	}
}

func TestValidate_Hub_MissingName(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
		PTY:      validPTY(),
		Hub: &HubConfig{
			URL:               "wss://hub.example.com/ws/agent",
			Token:             "secret",
			ReconnectInterval: 5 * time.Second,
		},
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for missing hub.name")
	}
	want := "hub.name is required when hub is configured"
	if err.Error() != want {
		t.Errorf("expected %q, got %q", want, err.Error())
	}
}

// hub.name is bound into session messaging tokens; names the hub would
// refuse there are refused at config load instead (#739).
func TestValidate_Hub_Name(t *testing.T) {
	tests := []struct {
		name string
		ok   bool
	}{
		{"agent-1", true},
		{"bob's mac.lan", true},
		{strings.Repeat("a", 128), true},
		{strings.Repeat("a", 129), false},
		{"bad\x1bname", false},
		{"rtl‮name", false}, // bidi override (Cf)
		{"line sep", false}, // Zl
		{"bad\xffutf8", false},
	}
	for _, tt := range tests {
		cfg := &Config{
			Auth:     AuthConfig{Mode: "none"},
			Profiles: validProfiles(),
			Cleanup:  validCleanup(),
			PTY:      validPTY(),
			Hub: &HubConfig{
				URL:               "wss://hub.example.com/ws/agent",
				Name:              tt.name,
				Token:             "secret",
				ReconnectInterval: 5 * time.Second,
			},
		}
		if err := validate(cfg); (err == nil) != tt.ok {
			t.Errorf("hub.name %q: err = %v, want ok=%v", tt.name, err, tt.ok)
		}
	}
}

func TestValidate_Hub_MissingToken(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
		PTY:      validPTY(),
		Hub: &HubConfig{
			URL:               "wss://hub.example.com/ws/agent",
			Name:              "test-agent",
			ReconnectInterval: 5 * time.Second,
		},
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for missing hub token")
	}
	want := "hub.token or hub.token_env_var required when hub is configured"
	if err.Error() != want {
		t.Errorf("expected %q, got %q", want, err.Error())
	}
}

func TestApplyDefaults_Hub_ReconnectInterval(t *testing.T) {
	cfg := &Config{Hub: &HubConfig{}}
	applyDefaults(cfg)
	if cfg.Hub.RawReconnect != "5s" {
		t.Errorf("expected default reconnect_interval %q, got %q", "5s", cfg.Hub.RawReconnect)
	}
}

func TestHubResolveToken_ReturnsTokenWhenNoEnvVar(t *testing.T) {
	h := &HubConfig{Token: "hardcoded"}
	if got := h.ResolveToken(); got != "hardcoded" {
		t.Errorf("expected %q, got %q", "hardcoded", got)
	}
}

func TestHubResolveToken_ReturnsEnvVarWhenSet(t *testing.T) {
	t.Setenv("TEST_HUB_TOKEN", "fromenv")
	h := &HubConfig{Token: "hardcoded", TokenEnvVar: "TEST_HUB_TOKEN"}
	if got := h.ResolveToken(); got != "fromenv" {
		t.Errorf("expected %q, got %q", "fromenv", got)
	}
}

func TestValidate_PTY_WebSocketScheme_Invalid(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
		PTY:      PTYConfig{WebSocketScheme: "ftp"},
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for invalid websocket_scheme")
	}
}

func TestValidate_PTY_WebSocketScheme_WSS(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
		PTY:      PTYConfig{WebSocketScheme: "wss"},
	}
	if err := validate(cfg); err != nil {
		t.Errorf("expected no error for wss scheme, got: %v", err)
	}
}

func TestHubResolveToken_FallsBackToTokenWhenEnvVarEmpty(t *testing.T) {
	t.Setenv("TEST_HUB_TOKEN", "")
	h := &HubConfig{Token: "fallback", TokenEnvVar: "TEST_HUB_TOKEN"}
	if got := h.ResolveToken(); got != "fallback" {
		t.Errorf("expected %q, got %q", "fallback", got)
	}
}

// --- TtydConfig.AdvertiseAddress validation ---

func advertiseAddressCfg(addr string) *Config {
	return &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
		PTY:      validPTY(),
		Ttyd:     TtydConfig{AdvertiseAddress: addr},
	}
}

func TestValidate_AdvertiseAddressValidBareHost(t *testing.T) {
	if err := validate(advertiseAddressCfg("example.com")); err != nil {
		t.Errorf("expected no error for bare host advertise_address, got: %v", err)
	}
}

func TestValidate_AdvertiseAddressValidHostPort(t *testing.T) {
	if err := validate(advertiseAddressCfg("example.com:8080")); err != nil {
		t.Errorf("expected no error for host:port advertise_address, got: %v", err)
	}
}

func TestValidate_AdvertiseAddressPathInjection(t *testing.T) {
	err := validate(advertiseAddressCfg("example.com/path"))
	if err == nil {
		t.Fatal("expected error for advertise_address with path component")
	}
	if !strings.Contains(err.Error(), "ttyd.advertise_address") {
		t.Errorf("expected error to contain %q, got %q", "ttyd.advertise_address", err.Error())
	}
}

func TestValidate_AdvertiseAddressQueryInjection(t *testing.T) {
	err := validate(advertiseAddressCfg("example.com?query=1"))
	if err == nil {
		t.Fatal("expected error for advertise_address with query component")
	}
	if !strings.Contains(err.Error(), "ttyd.advertise_address") {
		t.Errorf("expected error to contain %q, got %q", "ttyd.advertise_address", err.Error())
	}
}

func TestValidate_AdvertiseAddressFragmentInjection(t *testing.T) {
	err := validate(advertiseAddressCfg("example.com#fragment"))
	if err == nil {
		t.Fatal("expected error for advertise_address with fragment component")
	}
	if !strings.Contains(err.Error(), "ttyd.advertise_address") {
		t.Errorf("expected error to contain %q, got %q", "ttyd.advertise_address", err.Error())
	}
}

func TestValidate_AdvertiseAddressUserinfoInjection(t *testing.T) {
	err := validate(advertiseAddressCfg("attacker.com@legit.internal:8080"))
	if err == nil {
		t.Fatal("expected error for advertise_address with userinfo component")
	}
	if !strings.Contains(err.Error(), "ttyd.advertise_address") {
		t.Errorf("expected error to contain %q, got %q", "ttyd.advertise_address", err.Error())
	}
}

func TestValidate_AdvertiseAddressEmptyAllowed(t *testing.T) {
	if err := validate(advertiseAddressCfg("")); err != nil {
		t.Errorf("expected no error for empty advertise_address, got: %v", err)
	}
}

func TestPTYConfig_Validate_BufferSize(t *testing.T) {
	tests := []struct {
		name       string
		bufferSize int
		wantErr    bool
	}{
		{name: "at shared max", bufferSize: sharedrelay.MaxPTYBufferSize, wantErr: false},
		{name: "one over shared max", bufferSize: sharedrelay.MaxPTYBufferSize + 1, wantErr: true},
		{name: "zero uses default", bufferSize: 0, wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{
				Auth:     AuthConfig{Mode: "none"},
				Profiles: validProfiles(),
				Cleanup:  validCleanup(),
				PTY:      PTYConfig{WebSocketScheme: "ws", BufferSize: tt.bufferSize},
			}
			err := validate(cfg)
			if tt.wantErr && err == nil {
				t.Fatalf("expected error for buffer_size %d", tt.bufferSize)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error for buffer_size %d: %v", tt.bufferSize, err)
			}
		})
	}
}

func TestPTYConfig_Validate_NegativeMaxSessions(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
		PTY:      PTYConfig{WebSocketScheme: "ws", MaxSessions: -1},
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for negative MaxSessions")
	}
	want := "pty.max_sessions must be >= 0 (0 means unlimited)"
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
}

func TestCleanupConfig_Validate_NegativeCreatingSessionTTL(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup: CleanupConfig{
			StaleSessionTTL:    time.Hour,
			ReapInterval:       30 * time.Second,
			CreatingSessionTTL: -1,
		},
		PTY: validPTY(),
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for negative CreatingSessionTTL")
	}
	want := "cleanup.creating_session_ttl must be >= 0 (0 means disabled)"
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
}

func TestCleanupConfig_Validate_NegativeErrorSessionTTL(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup: CleanupConfig{
			StaleSessionTTL: time.Hour,
			ReapInterval:    30 * time.Second,
			ErrorSessionTTL: -1,
		},
		PTY: validPTY(),
	}
	err := validate(cfg)
	if err == nil {
		t.Fatal("expected error for negative ErrorSessionTTL")
	}
	want := "cleanup.error_session_ttl must be >= 0 (0 means disabled)"
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
}

func TestPTYConfig_Validate_ZeroMaxSessions(t *testing.T) {
	cfg := &Config{
		Auth:     AuthConfig{Mode: "none"},
		Profiles: validProfiles(),
		Cleanup:  validCleanup(),
		PTY:      PTYConfig{WebSocketScheme: "ws", MaxSessions: 0},
	}
	if err := validate(cfg); err != nil {
		t.Errorf("expected no error for MaxSessions=0 (unlimited), got: %v", err)
	}
}

// --- Profile.Type tests ---

func writeConfigFile(t *testing.T, content string) string {
	t.Helper()
	f, err := os.CreateTemp("", "agentd-config-*.yaml")
	if err != nil {
		t.Fatalf("creating temp config file: %v", err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatalf("writing temp config file: %v", err)
	}
	f.Close()
	t.Cleanup(func() { os.Remove(f.Name()) })
	return f.Name()
}

func TestProfileType_DefaultsToAgent(t *testing.T) {
	yaml := `
profiles:
  myprofile:
    command: echo test
auth:
  mode: none
cleanup:
  stale_session_ttl: 1h
  session_reap_interval: 30s
pty:
  websocket_scheme: ws
`
	path := writeConfigFile(t, yaml)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if got := cfg.Profiles["myprofile"].Type; got != "agent" {
		t.Errorf("expected default Type %q, got %q", "agent", got)
	}
}

func TestProfileType_ShellIsValid(t *testing.T) {
	yaml := `
profiles:
  shellprofile:
    command: echo test
    type: shell
auth:
  mode: none
cleanup:
  stale_session_ttl: 1h
  session_reap_interval: 30s
pty:
  websocket_scheme: ws
`
	path := writeConfigFile(t, yaml)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if got := cfg.Profiles["shellprofile"].Type; got != "shell" {
		t.Errorf("expected Type %q, got %q", "shell", got)
	}
}

func TestProfileType_AgentIsExplicit(t *testing.T) {
	yaml := `
profiles:
  agentprofile:
    command: echo test
    type: agent
auth:
  mode: none
cleanup:
  stale_session_ttl: 1h
  session_reap_interval: 30s
pty:
  websocket_scheme: ws
`
	path := writeConfigFile(t, yaml)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if got := cfg.Profiles["agentprofile"].Type; got != "agent" {
		t.Errorf("expected Type %q, got %q", "agent", got)
	}
}

func TestProfileName_LoadsFromYAML(t *testing.T) {
	yaml := `
profiles:
  myprofile:
    command: echo test
    name: My Display Name
auth:
  mode: none
cleanup:
  stale_session_ttl: 1h
  session_reap_interval: 30s
pty:
  websocket_scheme: ws
`
	path := writeConfigFile(t, yaml)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if got := cfg.Profiles["myprofile"].Name; got != "My Display Name" {
		t.Errorf("expected Name %q, got %q", "My Display Name", got)
	}
}

func TestProfileName_AbsentIsEmpty(t *testing.T) {
	yaml := `
profiles:
  myprofile:
    command: echo test
auth:
  mode: none
cleanup:
  stale_session_ttl: 1h
  session_reap_interval: 30s
pty:
  websocket_scheme: ws
`
	path := writeConfigFile(t, yaml)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if got := cfg.Profiles["myprofile"].Name; got != "" {
		t.Errorf("expected empty Name for profile without name field, got %q", got)
	}
}

func TestProfileType_InvalidTypeRejected(t *testing.T) {
	yaml := `
profiles:
  badprofile:
    command: echo test
    type: invalid
auth:
  mode: none
cleanup:
  stale_session_ttl: 1h
  session_reap_interval: 30s
pty:
  websocket_scheme: ws
`
	path := writeConfigFile(t, yaml)
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for invalid profile type")
	}
	if !strings.Contains(err.Error(), "badprofile") {
		t.Errorf("expected error to mention profile name %q, got %q", "badprofile", err.Error())
	}
	if !strings.Contains(err.Error(), "invalid") {
		t.Errorf("expected error to mention invalid value, got %q", err.Error())
	}
}

func noPTYHoldConfig(extra string) string {
	return `
profiles:
  p:
    command: echo test
auth:
  mode: none
cleanup:
  stale_session_ttl: 1h
  session_reap_interval: 30s
` + extra + `
pty:
  websocket_scheme: ws
`
}

func TestCleanup_NoPTYHold(t *testing.T) {
	tests := []struct {
		name    string
		extra   string
		want    time.Duration
		wantErr string
	}{
		{"default", "", time.Hour, ""},
		{"explicit", "  no_pty_hold: 15m", 15 * time.Minute, ""},
		{"zero unlimited", "  no_pty_hold: \"0\"", 0, ""},
		{"negative", "  no_pty_hold: -5m", 0, "no_pty_hold"},
		{"invalid", "  no_pty_hold: banana", 0, "no_pty_hold"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(writeConfigFile(t, noPTYHoldConfig(tt.extra)))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.Cleanup.NoPTYHold != tt.want {
				t.Errorf("NoPTYHold = %v, want %v", cfg.Cleanup.NoPTYHold, tt.want)
			}
		})
	}
}

func TestPluginSyncInterval(t *testing.T) {
	tests := []struct {
		name    string
		extra   string
		want    time.Duration
		wantErr string
	}{
		{"default", "", DefaultPluginSyncInterval, ""},
		{"explicit", "plugin_sync:\n  interval: 1m", time.Minute, ""},
		{"zero disables", "plugin_sync:\n  interval: \"0\"", 0, ""},
		{"minimum", "plugin_sync:\n  interval: 5s", MinPluginSyncInterval, ""},
		{"negative", "plugin_sync:\n  interval: -1m", 0, "plugin_sync.interval"},
		{"too short", "plugin_sync:\n  interval: 1ms", 0, "at least 5s"},
		{"invalid", "plugin_sync:\n  interval: often", 0, "plugin_sync.interval"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(writeConfigFile(t, noPTYHoldConfig(tt.extra)))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.PluginSync.Interval != tt.want {
				t.Errorf("Interval = %v, want %v", cfg.PluginSync.Interval, tt.want)
			}
			if got := cfg.Redacted()["plugin_sync"].(map[string]any)["interval"]; got != tt.want.String() {
				t.Errorf("redacted interval = %v, want %v", got, tt.want.String())
			}
		})
	}
}

func TestHubIdentityFile(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want string
	}{
		{"explicit wins", Config{Hub: &HubConfig{IdentityFile: "/etc/agentd/id.key"}, Session: SessionConfig{Dir: "/var/lib/agentd"}}, "/etc/agentd/id.key"},
		{"default from session.dir", Config{Hub: &HubConfig{}, Session: SessionConfig{Dir: "/var/lib/agentd"}}, "/var/lib/agentd/hub-identity.key"},
		{"no hub section uses session.dir", Config{Session: SessionConfig{Dir: "/var/lib/agentd"}}, "/var/lib/agentd/hub-identity.key"},
		{"neither set", Config{Hub: &HubConfig{}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.HubIdentityFile(); got != tt.want {
				t.Errorf("HubIdentityFile() = %q, want %q", got, tt.want)
			}
		})
	}
	// The default must never be picked up as a session record.
	if strings.HasSuffix(hubIdentityFileName, ".json") {
		t.Errorf("default identity file name %q ends in .json", hubIdentityFileName)
	}
}

func TestParse_HubIdentityFile(t *testing.T) {
	base := "hub:\n  url: wss://hub.example.com/ws/agent\n  name: a\n  token: t\n  identity_file: %s\nprofiles:\n  p:\n    command: claude\n"
	cfg, err := Parse([]byte(fmt.Sprintf(base, "/etc/agentd/hub-identity.key")))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Hub.IdentityFile != "/etc/agentd/hub-identity.key" {
		t.Errorf("identity_file = %q", cfg.Hub.IdentityFile)
	}
	if _, err := Parse([]byte(fmt.Sprintf(base, "rel/hub-identity.key"))); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("relative identity_file: err = %v, want absolute path error", err)
	}
}

// Derivation lives in HubConfig.ResolveAPIURL; these cases pin the
// values sessions actually receive.
func TestHubAPIURLDerivation(t *testing.T) {
	tests := []struct {
		name    string
		hub     HubConfig
		want    string
		wantErr bool
	}{
		{"wss", HubConfig{URL: "wss://hub.example.com/ws/agent"}, "https://hub.example.com/api/v1", false},
		{"ws with port", HubConfig{URL: "ws://127.0.0.1:4200/ws/agent"}, "http://127.0.0.1:4200/api/v1", false},
		{"https", HubConfig{URL: "https://hub.example.com/ws/agent"}, "https://hub.example.com/api/v1", false},
		{"http", HubConfig{URL: "http://hub.example.com/ws/agent"}, "http://hub.example.com/api/v1", false},
		{"path prefix kept", HubConfig{URL: "wss://hub.example.com/cadence/ws/agent/"}, "https://hub.example.com/cadence/api/v1", false},
		{"no path", HubConfig{URL: "wss://hub.example.com"}, "https://hub.example.com/api/v1", false},
		{"credentials and query dropped", HubConfig{URL: "wss://user:pw@hub.example.com/ws/agent?token=s#f"}, "https://hub.example.com/api/v1", false},
		{"explicit api_url wins", HubConfig{URL: "wss://hub.example.com/ws/agent", APIURL: "https://api.example.com/api/v1/"}, "https://api.example.com/api/v1", false},
		{"ipv6 host", HubConfig{URL: "ws://[::1]:4200/ws/agent"}, "http://[::1]:4200/api/v1", false},
		{"similar suffix not stripped", HubConfig{URL: "wss://h/ws/agentx"}, "https://h/ws/agentx/api/v1", false},
		{"explicit query rejected", HubConfig{URL: "wss://h/ws/agent", APIURL: "https://h/api/v1?token=x"}, "", true},
		{"explicit fragment rejected", HubConfig{URL: "wss://h/ws/agent", APIURL: "https://h/api/v1#f"}, "", true},
		{"explicit unparseable rejected", HubConfig{URL: "wss://h/ws/agent", APIURL: "https://h/%zz"}, "", true},
		{"bad derived scheme", HubConfig{URL: "ftp://hub.example.com/ws/agent"}, "", true},
		{"no host", HubConfig{URL: "wss:///ws/agent"}, "", true},
		{"explicit ws scheme rejected", HubConfig{URL: "wss://h/ws/agent", APIURL: "wss://h/api/v1"}, "", true},
		{"explicit credentials rejected", HubConfig{URL: "wss://h/ws/agent", APIURL: "https://u:p@h/api/v1"}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.hub.ResolveAPIURL()
			if (err != nil) != tt.wantErr {
				t.Fatalf("ResolveAPIURL() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("ResolveAPIURL() = %q, want %q", got, tt.want)
			}
		})
	}
}
