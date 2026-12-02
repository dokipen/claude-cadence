package config

import (
	"regexp"
	"time"
)

// RedactedPlaceholder replaces secret values in the config report.
const RedactedPlaceholder = "[REDACTED]"

var (
	// scrubFlagRe matches secret-bearing CLI flags: --token=x, --api-key x.
	scrubFlagRe = regexp.MustCompile(`(?i)(\s|^)(--?[a-z0-9_.-]*(?:token|secret|password|passwd|credential|api[_-]?key|private[_-]?key)[a-z0-9_.-]*)(=|\s+)("[^"]*"|'[^']*'|\S+)`)
	// scrubAssignRe matches NAME_TOKEN=value style assignments.
	scrubAssignRe = regexp.MustCompile(`(?i)\b([a-z0-9_.]*(?:token|secret|password|passwd|credential|api_?key|private_?key|_key)[a-z0-9_.]*)=("[^"]*"|'[^']*'|\S+)`)
	// scrubBearerRe matches Authorization headers and bearer tokens.
	scrubBearerRe = regexp.MustCompile(`(?i)\b(authorization\s*:\s*(?:bearer|basic|token)?\s*|bearer\s+)("[^"]*"|'[^']*'|[^\s"']+)`)
)

// scrubString replaces secret portions of free-form command strings.
func scrubString(s string) string {
	s = scrubBearerRe.ReplaceAllString(s, "${1}"+RedactedPlaceholder)
	s = scrubFlagRe.ReplaceAllString(s, "${1}${2}${3}"+RedactedPlaceholder)
	s = scrubAssignRe.ReplaceAllString(s, "${1}="+RedactedPlaceholder)
	return s
}

// secret returns the redaction placeholder for a non-empty secret, or the
// empty string when the secret is unset (nothing to protect).
func secret(v string) string {
	if v == "" {
		return ""
	}
	return RedactedPlaceholder
}

func dur(d time.Duration) string { return d.String() }

// Redacted returns a JSON-serializable view of the effective configuration
// for reporting to the hub. Keys match the yaml tags. Literal secrets (tokens,
// secret IDs, role IDs, Vault secret paths) are replaced with "[REDACTED]";
// *_env_var names are kept since they name environment variables, not secrets.
func (c *Config) Redacted() map[string]any {
	profiles := make(map[string]any, len(c.Profiles))
	for name, p := range c.Profiles {
		profiles[name] = map[string]any{
			"name":         p.Name,
			"repo":         p.Repo,
			"command":      scrubString(p.Command),
			"description":  p.Description,
			"vault_secret": secret(p.VaultSecret),
			"plugin_dir":   p.PluginDir,
			"type":         p.Type,
		}
	}

	out := map[string]any{
		"root_dir": c.RootDir,
		"ttyd": map[string]any{
			"enabled":           c.Ttyd.Enabled,
			"base_port":         c.Ttyd.BasePort,
			"max_ports":         c.Ttyd.MaxPorts,
			"bind_address":      c.Ttyd.BindAddress,
			"advertise_address": c.Ttyd.AdvertiseAddress,
		},
		"pty": map[string]any{
			"buffer_size":      c.PTY.BufferSize,
			"websocket_scheme": c.PTY.WebSocketScheme,
			"max_sessions":     c.PTY.MaxSessions,
		},
		"log": map[string]any{
			"level":  c.Log.Level,
			"format": c.Log.Format,
			"path":   c.Log.Path,
		},
		"profiles": profiles,
		"auth": map[string]any{
			"mode":          c.Auth.Mode,
			"token":         secret(c.Auth.Token),
			"token_env_var": c.Auth.TokenEnvVar,
		},
		"cleanup": map[string]any{
			"stale_session_ttl":     dur(c.Cleanup.StaleSessionTTL),
			"session_reap_interval": dur(c.Cleanup.ReapInterval),
			"creating_session_ttl":  dur(c.Cleanup.CreatingSessionTTL),
			"error_session_ttl":     dur(c.Cleanup.ErrorSessionTTL),
		},
		"session": map[string]any{
			"dir": c.Session.Dir,
		},
	}

	if c.Vault != nil {
		out["vault"] = map[string]any{
			"address":           c.Vault.Address,
			"auth_method":       c.Vault.AuthMethod,
			"token":             secret(c.Vault.Token),
			"token_env_var":     c.Vault.TokenEnvVar,
			"role_id":           secret(c.Vault.RoleID),
			"secret_id":         secret(c.Vault.SecretID),
			"secret_id_env_var": c.Vault.SecretIDEnvVar,
		}
	}
	if c.Hub != nil {
		out["hub"] = map[string]any{
			"url":                c.Hub.URL,
			"name":               c.Hub.Name,
			"token":              secret(c.Hub.Token),
			"token_env_var":      c.Hub.TokenEnvVar,
			"reconnect_interval": dur(c.Hub.ReconnectInterval),
			"keepalive_interval": dur(c.Hub.KeepaliveInterval),
		}
	}
	return out
}
