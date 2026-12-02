package config

import (
	"regexp"
	"strings"
	"unicode"
)

// Mirror of services/agent-hub/internal/redact (the authoritative copy). Keep
// the key rules, string rules and the _env/_env_var carve-out in sync. The hub's
// argv list rule (redact.argvValue) is not mirrored because this report has no
// list-valued fields; mirror it if one is added.

// RedactedPlaceholder replaces secret values in the config report.
const RedactedPlaceholder = "[REDACTED]"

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
	if !secretHeaderRe.MatchString(strings.ToLower(m[2])) || strings.Contains(m[4], RedactedPlaceholder) {
		return m[0]
	}
	return m[1] + m[2] + m[3] + RedactedPlaceholder
}

// scrubString scrubs secrets embedded in a free-form string (command lines,
// arguments, env assignments, URLs, headers, well-known token formats).
func scrubString(s string) string {
	s = userinfoRe.ReplaceAllString(s, "${1}"+RedactedPlaceholder+"@")
	s = literalRe.ReplaceAllString(s, RedactedPlaceholder)
	s = bearerRe.ReplaceAllString(s, "${1}"+RedactedPlaceholder)
	for _, re := range []*regexp.Regexp{headerQRe, headerRe} {
		s = re.ReplaceAllStringFunc(s, func(m string) string { return scrubHeader(re.FindStringSubmatch(m)) })
	}
	s = userRe.ReplaceAllString(s, "${1}${2}${3}"+RedactedPlaceholder)
	s = flagRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := flagRe.FindStringSubmatch(m)
		if !flagIsSecret(sub[2], sub[4]) || strings.Contains(sub[4], RedactedPlaceholder) {
			return m
		}
		return sub[1] + sub[2] + sub[3] + RedactedPlaceholder
	})
	s = assignRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := assignRe.FindStringSubmatch(m)
		if sec, _ := keyClass(sub[1]); !sec || strings.Contains(sub[2], RedactedPlaceholder) {
			return m
		}
		return sub[1] + "=" + RedactedPlaceholder
	})
	return s
}
