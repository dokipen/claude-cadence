package config

import (
	"reflect"
	"strings"
	"testing"
)

func TestCredentialEnvVars(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want []string
	}{
		{"VAULT_TOKEN always", Config{}, []string{"VAULT_TOKEN"}},
		{
			"all sources, deduplicated and sorted",
			Config{
				Auth:  AuthConfig{TokenEnvVar: "AGENTD_TOKEN"},
				Vault: &VaultConfig{TokenEnvVar: "MY_VAULT_TOKEN", SecretIDEnvVar: "VAULT_SECRET_ID"},
				Hub:   &HubConfig{TokenEnvVar: "HUB_AGENT_TOKEN"},
			},
			[]string{"AGENTD_TOKEN", "HUB_AGENT_TOKEN", "MY_VAULT_TOKEN", "VAULT_SECRET_ID", "VAULT_TOKEN"},
		},
		{
			"duplicates collapse",
			Config{Vault: &VaultConfig{TokenEnvVar: "VAULT_TOKEN"}, Hub: &HubConfig{TokenEnvVar: "VAULT_TOKEN"}},
			[]string{"VAULT_TOKEN"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.CredentialEnvVars(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("CredentialEnvVars() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidate_InheritEnv(t *testing.T) {
	base := func(inherit []string) *Config {
		return &Config{
			Auth:     AuthConfig{Mode: "none"},
			Profiles: map[string]Profile{"p": {Command: "true", InheritEnv: inherit}},
			Cleanup:  validCleanup(),
			PTY:      validPTY(),
		}
	}
	if err := validate(base([]string{"HUB_AGENT_TOKEN", "_x1"})); err != nil {
		t.Errorf("valid inherit_env rejected: %v", err)
	}
	for _, bad := range []string{"", "1ABC", "A-B", "A=B"} {
		err := validate(base([]string{bad}))
		if err == nil || !strings.Contains(err.Error(), "inherit_env") {
			t.Errorf("inherit_env %q: err = %v, want inherit_env validation error", bad, err)
		}
	}
}

func TestParse_InheritEnv(t *testing.T) {
	cfg, err := Parse([]byte("profiles:\n  p:\n    command: \"true\"\n    inherit_env: [HUB_AGENT_TOKEN]\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := cfg.Profiles["p"].InheritEnv; !reflect.DeepEqual(got, []string{"HUB_AGENT_TOKEN"}) {
		t.Errorf("InheritEnv = %v", got)
	}
}
