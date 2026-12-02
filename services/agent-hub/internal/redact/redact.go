// Package redact scrubs secrets from generic JSON-like trees before they leave
// the hub. It is applied to agent-reported configuration regardless of any
// redaction the agent already performed.
package redact

import (
	"regexp"
	"strings"
)

// Placeholder replaces secret values.
const Placeholder = "[REDACTED]"

// keyRe matches object keys whose values are secrets.
var keyRe = regexp.MustCompile(`(?i)(token|secret|password|passwd|credential|api[_-]?key|private[_-]?key|role[_-]?id|(^|_)key($|_))`)

var (
	flagRe   = regexp.MustCompile(`(?i)(\s|^)(--?[a-z0-9_.-]*(?:token|secret|password|passwd|credential|api[_-]?key|private[_-]?key)[a-z0-9_.-]*)(=|\s+)("[^"]*"|'[^']*'|\S+)`)
	assignRe = regexp.MustCompile(`(?i)\b([a-z0-9_.]*(?:token|secret|password|passwd|credential|api_?key|private_?key|_key)[a-z0-9_.]*)=("[^"]*"|'[^']*'|\S+)`)
	bearerRe = regexp.MustCompile(`(?i)\b(authorization\s*:\s*(?:bearer|basic|token)?\s*|bearer\s+)("[^"]*"|'[^']*'|[^\s"']+)`)
)

// IsSecretKey reports whether a value under this key must be redacted.
// Keys ending in _env_var or _env name environment variables and are kept.
func IsSecretKey(key string) bool {
	k := strings.ToLower(key)
	if strings.HasSuffix(k, "_env_var") || strings.HasSuffix(k, "_env") {
		return false
	}
	return keyRe.MatchString(k)
}

// String scrubs secrets embedded in a free-form string (command lines,
// arguments, env assignments, Authorization headers).
func String(s string) string {
	s = bearerRe.ReplaceAllString(s, "${1}"+Placeholder)
	s = flagRe.ReplaceAllString(s, "${1}${2}${3}"+Placeholder)
	s = assignRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := assignRe.FindStringSubmatch(m)
		name := strings.ToLower(sub[1])
		if strings.HasSuffix(name, "_env_var") || strings.HasSuffix(name, "_env") {
			return m
		}
		if strings.Contains(sub[2], Placeholder) {
			return m
		}
		return sub[1] + "=" + Placeholder
	})
	return s
}

// Tree returns a deep-copied tree (map[string]any / []any / scalars) with
// secrets redacted. The input is not modified. Empty strings and nil under a
// secret key are left as-is since there is nothing to protect.
func Tree(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if IsSecretKey(k) && !isEmpty(val) {
				out[k] = Placeholder
				continue
			}
			out[k] = Tree(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = Tree(val)
		}
		return out
	case string:
		return String(t)
	default:
		return v
	}
}

func isEmpty(v any) bool {
	if v == nil {
		return true
	}
	s, ok := v.(string)
	return ok && s == ""
}
