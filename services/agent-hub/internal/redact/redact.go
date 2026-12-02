// Package redact scrubs secrets from generic JSON-like trees before they leave
// the hub. It is applied to agent-reported configuration regardless of any
// redaction the agent already performed.
//
// This package is AUTHORITATIVE. services/agents/internal/config/scrub.go keeps
// a copy of the key/string rules so agentd redacts before sending; any change
// here must be mirrored there. The argv list rule (argvValue) is not mirrored:
// agentd's config report has no list-valued fields. Mirror it if one is added.
package redact

import (
	"regexp"
	"strings"
	"unicode"
)

// Placeholder replaces secret values.
const Placeholder = "[REDACTED]"

// maxDepth bounds Tree recursion; deeper subtrees are replaced wholesale.
const maxDepth = 64

// normalizeKey lowercases a key, splits camelCase and turns '-', '.' and ' '
// into '_' so accessKey, access-key and ACCESS_KEY all become access_key.
func normalizeKey(key string) string {
	var b strings.Builder
	rs := []rune(key)
	for i, r := range rs {
		if unicode.IsUpper(r) && i > 0 && (unicode.IsLower(rs[i-1]) || unicode.IsDigit(rs[i-1])) {
			b.WriteByte('_')
		}
		switch r {
		case '-', '.', ' ':
			b.WriteByte('_')
		default:
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// substrKeyRe matches secret words anywhere in a normalized key.
var substrKeyRe = regexp.MustCompile(`token|secret|passwd|password|passphrase|credential|private_?key|api_?key|access_?key|role_?id`)

// segmentKeys are secret words matched only as whole '_'-separated segments, so
// benign keys such as path, passthrough or keyboard are not redacted.
var segmentKeys = map[string]bool{
	"key": true, "pass": true, "pwd": true, "pat": true, "dsn": true,
	"auth": true, "authorization": true, "cookie": true, "cookies": true,
}

// weakSegments only mark the key secret when it is the final segment, e.g.
// "auth" or "proxy_authorization" but not "auth_mode".
var weakSegments = map[string]bool{"auth": true, "authorization": true, "cookie": true, "cookies": true}

// tailSegments mark the key secret only when they are the final segment, e.g.
// "jwt" or "wifi_psk" but not "jwt_issuer", "otp_enabled" or "sig_alg". Unlike
// weakSegments their values are always replaced, containers included.
var tailSegments = map[string]bool{
	"psk": true, "bearer": true, "jwt": true, "otp": true,
	"signature": true, "sig": true, "pw": true,
}

// shortSecretFlags are one-letter flags that carry a password or cookie in
// common tools (mysql and sshpass -p, redis-cli -a, curl -b) but mean
// something else elsewhere, most often a port or a count. Their value is
// redacted only when it does not look like a number or port spec (portLikeRe),
// so "-p 8080" and "-p 8080:80/tcp" are kept. A numeric password given with
// one of these flags is therefore not caught.
var shortSecretFlags = map[string]bool{"-p": true, "-a": true, "-b": true}

var portLikeRe = regexp.MustCompile(`^[0-9.:-]+(?:/(?:tcp|udp|sctp))?$`)

// flagIsSecret reports whether val, given as the value of flag, must be
// redacted.
func flagIsSecret(flag, val string) bool {
	if shortSecretFlags[flag] {
		return !portLikeRe.MatchString(strings.Trim(val, `"'`))
	}
	sec, _ := keyClass(strings.TrimLeft(flag, "-"))
	return sec
}

// keyClass reports whether a key names a secret and whether it is "weak"
// (container values such as an "auth" object are recursed into, not replaced).
func keyClass(key string) (secret, weak bool) {
	k := normalizeKey(key)
	if strings.HasSuffix(k, "_env_var") || strings.HasSuffix(k, "_env") {
		return false, false
	}
	if substrKeyRe.MatchString(k) {
		return true, false
	}
	segs := strings.Split(k, "_")
	if tailSegments[segs[len(segs)-1]] {
		return true, false
	}
	for i, s := range segs {
		if !segmentKeys[s] {
			continue
		}
		if weakSegments[s] {
			if i == len(segs)-1 {
				weak = true
			}
			continue
		}
		return true, false
	}
	return weak, weak
}

var (
	userinfoRe = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^\s/"'@]+(?:@[^\s/"'@]+)*@`)
	literalRe  = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|sk-[A-Za-z0-9_-]{16,}|xox[abprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+)`)
	bearerRe   = regexp.MustCompile(`(?i)\b(authorization\s*:\s*(?:bearer|basic|token)?\s*|bearer\s+)("[^"]*"|'[^']*'|[^\s"']+)`)
	headerQRe  = regexp.MustCompile(`(?i)((?:-H|--header)(?:=|\s+)["'])([a-z][a-z0-9-]*)(\s*:\s*)([^"']*)`)
	headerRe   = regexp.MustCompile(`(?i)((?:-H|--header)(?:=|\s+))([a-z][a-z0-9-]*)(\s*:\s*)(\S+)`)
	userRe     = regexp.MustCompile(`(\s|^)(-u|--user)(=|\s+)([^\s-]\S*:\S*)`)
	// flagRe matches any flag with a value; the flag name is checked in Go. The
	// value must not start with '-' so a following flag is never swallowed.
	flagRe   = regexp.MustCompile(`(\s|^)(--?[A-Za-z0-9_.-]+)(=|\s+)("[^"]*"|'[^']*'|[^\s'"-]\S*)`)
	assignRe = regexp.MustCompile(`\b([A-Za-z0-9_.]+)=("[^"]*"|'[^']*'|\S+)`)
)

var secretHeaderRe = regexp.MustCompile(`key|token|auth|secret|passw|cookie|credential`)

func scrubHeader(m []string) string {
	if !secretHeaderRe.MatchString(strings.ToLower(m[2])) || strings.Contains(m[4], Placeholder) {
		return m[0]
	}
	return m[1] + m[2] + m[3] + Placeholder
}

// String scrubs secrets embedded in a free-form string (command lines,
// arguments, env assignments, URLs, headers, well-known token formats).
func String(s string) string {
	s = userinfoRe.ReplaceAllString(s, "${1}"+Placeholder+"@")
	s = literalRe.ReplaceAllString(s, Placeholder)
	s = bearerRe.ReplaceAllString(s, "${1}"+Placeholder)
	for _, re := range []*regexp.Regexp{headerQRe, headerRe} {
		s = re.ReplaceAllStringFunc(s, func(m string) string { return scrubHeader(re.FindStringSubmatch(m)) })
	}
	s = userRe.ReplaceAllString(s, "${1}${2}${3}"+Placeholder)
	s = flagRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := flagRe.FindStringSubmatch(m)
		if !flagIsSecret(sub[2], sub[4]) || strings.Contains(sub[4], Placeholder) {
			return m
		}
		return sub[1] + sub[2] + sub[3] + Placeholder
	})
	s = assignRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := assignRe.FindStringSubmatch(m)
		if sec, _ := keyClass(sub[1]); !sec || strings.Contains(sub[2], Placeholder) {
			return m
		}
		return sub[1] + "=" + Placeholder
	})
	return s
}

// bareFlagRe matches an argv element that is only a flag name, with no value.
var bareFlagRe = regexp.MustCompile(`^--?[A-Za-z0-9_.-]+$`)

// argvValue redacts v when it is the value of the bare flag element preceding
// it in an argv list, e.g. ["--password", "hunter2"]. It applies the same flag,
// header, -u/--user and short-flag rules as String. After a secret flag the
// next element is redacted unless it is a long flag ("--verbose"), so a value
// such as "-hunter2" or a numeric password is still caught. The ambiguous short
// flags (shortSecretFlags) are stricter: only a string that starts with no '-'
// and is not port-like is redacted.
func argvValue(flag string, v any) (any, bool) {
	if !bareFlagRe.MatchString(flag) || isEmpty(v) {
		return nil, false
	}
	str, isStr := v.(string)
	switch flag {
	case "-H", "--header":
		if !isStr || strings.HasPrefix(str, "-") {
			return nil, false
		}
		i := strings.IndexByte(str, ':')
		if i <= 0 || !secretHeaderRe.MatchString(strings.ToLower(strings.TrimSpace(str[:i]))) {
			return nil, false
		}
		// The header name is secret, so the whole value is replaced: a partial
		// scrub such as "Cookie: sid=abc; token=[REDACTED]" would still leak.
		rest := str[i+1:]
		ws := rest[:len(rest)-len(strings.TrimLeft(rest, " \t"))]
		return str[:i+1] + ws + Placeholder, true
	case "-u", "--user":
		if isStr && !strings.HasPrefix(str, "-") && strings.Contains(str, ":") {
			return Placeholder, true
		}
		return nil, false
	}
	if shortSecretFlags[flag] {
		if isStr && !strings.HasPrefix(str, "-") && flagIsSecret(flag, str) {
			return Placeholder, true
		}
		return nil, false
	}
	if !flagIsSecret(flag, "") {
		return nil, false
	}
	switch v.(type) {
	case map[string]any, []any:
		return nil, false // structured values are handled by tree's own rules
	}
	if isStr && strings.HasPrefix(str, "--") {
		return nil, false
	}
	return Placeholder, true
}

// IsSecretKey reports whether a value under this key must be redacted.
// Keys ending in _env_var or _env name environment variables and are kept.
func IsSecretKey(key string) bool {
	sec, _ := keyClass(key)
	return sec
}

// Tree returns a deep-copied tree (map[string]any / []any / scalars) with
// secrets redacted. The input is not modified. Empty strings and nil under a
// secret key are left as-is since there is nothing to protect. Subtrees nested
// deeper than 64 levels are replaced with the placeholder.
func Tree(v any) any { return tree(v, 0) }

func tree(v any, depth int) any {
	if depth > maxDepth {
		return Placeholder
	}
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if sec, weak := keyClass(k); sec && !isEmpty(val) {
				_, isMap := val.(map[string]any)
				_, isList := val.([]any)
				if !(weak && (isMap || isList)) {
					out[k] = Placeholder
					continue
				}
			}
			out[k] = tree(val, depth+1)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = tree(val, depth+1)
		}
		// argv-style lists split a flag and its value into separate elements,
		// which the per-string rules cannot connect.
		for i := 0; i+1 < len(t); i++ {
			flag, ok := t[i].(string)
			if !ok {
				continue
			}
			if red, hit := argvValue(flag, t[i+1]); hit {
				out[i+1] = red
			}
		}
		return out
	case []string:
		// A typed argv list gets the same rules as []any and keeps its type.
		in := make([]any, len(t))
		for i, s := range t {
			in[i] = s
		}
		red, _ := tree(in, depth).([]any)
		out := make([]string, len(red))
		for i, x := range red {
			out[i], _ = x.(string)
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
