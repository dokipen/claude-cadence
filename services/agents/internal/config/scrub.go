package config

import (
	"path"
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

// qualifiedSegments mark the key secret wherever they appear as a segment
// ("jwt", "wifi_psk", "otp_code", "pw_hash") unless the key ends in a
// benignTails segment that names metadata about the secret ("jwt_issuer",
// "otp_enabled", "sig_alg"). Unlike weakSegments their values are always
// replaced, containers included.
var qualifiedSegments = map[string]bool{
	"psk": true, "bearer": true, "jwt": true, "otp": true,
	"signature": true, "sig": true, "pw": true,
}

var benignTails = map[string]bool{
	"enabled": true, "enable": true, "disabled": true, "required": true,
	"issuer": true, "audience": true, "aud": true, "iss": true,
	"alg": true, "algorithm": true, "algo": true, "method": true, "scheme": true,
	"mode": true, "type": true, "kind": true, "format": true, "header": true,
	"ttl": true, "expiry": true, "lifetime": true, "timeout": true,
	"length": true, "len": true, "digits": true, "period": true, "window": true,
	"file": true, "path": true, "dir": true, "url": true, "uri": true, "name": true,
}

// shortFlagCmds maps the ambiguous one-letter flags to the commands in which
// they carry a secret: -p is a password for mysql and sshpass but a port, a
// prompt or a parent-dirs switch elsewhere (ssh, docker, claude, mkdir); -a is
// the redis-cli password; -b is the curl cookie. The value is redacted only
// when one of these commands appears earlier in the same command segment, so
// "ssh -p 2222", "claude -p prompt" and "git checkout -b x" are kept, while a
// numeric or attached password ("mysql -p1234") is still caught.
var shortFlagCmds = map[string]map[string]bool{
	"-p": {"mysql": true, "mysqldump": true, "mysqladmin": true, "mysqlimport": true, "mysqlshow": true, "mysqlcheck": true, "mariadb": true, "mariadb-dump": true, "mariadb-admin": true, "sshpass": true},
	"-a": {"redis-cli": true, "valkey-cli": true},
	"-b": {"curl": true},
}

// shortFlagRe matches -p/-a/-b with a separate, '='-joined or attached value.
// The value must not start with '-' so a following flag is never swallowed, and
// an unquoted value stops at ';', '&' and '|' so the command separator stays.
var shortFlagRe = regexp.MustCompile(`(\s|^)(-[pab])(=|\s*)("[^"]*"|'[^']*'|[^\s'";&|-][^\s;&|]*)`)

// shortFlagCommand reports whether prefix, the text before a short flag,
// names a command in which that flag carries a secret within its last command
// segment (after the last ';', '&' or '|').
func shortFlagCommand(prefix, flag string) bool {
	if i := strings.LastIndexAny(prefix, ";&|\n"); i >= 0 {
		prefix = prefix[i+1:]
	}
	for _, w := range strings.Fields(prefix) {
		if shortFlagCmds[flag][path.Base(strings.Trim(w, `"'`))] {
			return true
		}
	}
	return false
}

// scrubShortFlags redacts the value of -p/-a/-b where shortFlagCommand holds.
func scrubShortFlags(s string) string {
	idx := shortFlagRe.FindAllStringSubmatchIndex(s, -1)
	var b strings.Builder
	last := 0
	for _, m := range idx {
		val := s[m[8]:m[9]]
		if strings.Contains(val, RedactedPlaceholder) || !shortFlagCommand(s[:m[0]], s[m[4]:m[5]]) {
			continue
		}
		b.WriteString(s[last:m[8]])
		b.WriteString(RedactedPlaceholder)
		last = m[9]
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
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
	if !benignTails[segs[len(segs)-1]] {
		for _, s := range segs {
			if qualifiedSegments[s] {
				return true, false
			}
		}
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
	// Short flags first: later rules can consume a ';' or '&' that
	// shortFlagCommand needs to find command boundaries.
	s = scrubShortFlags(s)
	s = userinfoRe.ReplaceAllString(s, "${1}"+RedactedPlaceholder+"@")
	s = literalRe.ReplaceAllString(s, RedactedPlaceholder)
	s = bearerRe.ReplaceAllString(s, "${1}"+RedactedPlaceholder)
	for _, re := range []*regexp.Regexp{headerQRe, headerRe} {
		s = re.ReplaceAllStringFunc(s, func(m string) string { return scrubHeader(re.FindStringSubmatch(m)) })
	}
	s = userRe.ReplaceAllString(s, "${1}${2}${3}"+RedactedPlaceholder)
	s = flagRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := flagRe.FindStringSubmatch(m)
		if sec, _ := keyClass(strings.TrimLeft(sub[2], "-")); !sec || strings.Contains(sub[4], RedactedPlaceholder) {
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
