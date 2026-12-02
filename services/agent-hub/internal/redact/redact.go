// Package redact scrubs secrets from generic JSON-like trees before they leave
// the hub. It is applied to agent-reported configuration regardless of any
// redaction the agent already performed.
//
// This package is AUTHORITATIVE. services/agents/internal/config/scrub.go keeps
// a copy of the key/string rules so agentd redacts before sending; any change
// here must be mirrored there; scrub_parity_test.go in agentd fails when the
// two drift. The argv list rules (argvValue, shortScanner.element and tree's
// []any branch) are not mirrored: agentd's config report has no list-valued
// fields. Mirror them if one is added.
package redact

import (
	"path"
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
	"dir": true, "name": true,
	// file, path, url and uri are deliberately absent: "pw_file" or "sig_url"
	// may hold inline key material or a token-bearing URL, as "password_file"
	// already would.
}

// shortFlagCmds maps the ambiguous one-letter flags to the commands in which
// they carry a secret: -p is a password for mysql and sshpass but a port, a
// prompt or a parent-dirs switch elsewhere (ssh, docker, claude, mkdir); -a is
// the redis-cli password; -b is the curl cookie. The value is redacted only
// when one of these commands appears earlier in the same command segment, so
// "ssh -p 2222", "claude -p prompt" and "git checkout -b x" are kept, while a
// numeric or attached password ("mysql -p1234") is still caught.
//
// Command names are matched on the lowercased base name with any ".exe"
// stripped. Combined flag clusters ("mysql -sphunter2", "curl -vb c") are not
// recognised.
var shortFlagCmds = map[string]map[string]bool{
	"-p": {
		"mysql": true, "mysqldump": true, "mysqladmin": true, "mysqlimport": true, "mysqlshow": true,
		"mysqlcheck": true, "mysqlbinlog": true, "mysqlpump": true, "mycli": true,
		"mariadb": true, "mariadb-dump": true, "mariadb-admin": true, "mariabackup": true, "sshpass": true,
	},
	"-a": {"redis-cli": true, "valkey-cli": true, "keydb-cli": true, "redict-cli": true, "redis-benchmark": true},
	"-b": {"curl": true},
}

// shortSeparators end a command segment when unquoted.
const shortSeparators = ";&|()`\n"

// shortScanner redacts the values of the short flags in shortFlagCmds in one
// linear pass. It splits its input into shell-like words, honouring quotes,
// backslash escapes and line continuations, and tracks which known commands
// appeared in the current command segment. State carries across scan calls, so
// an argv list can be fed element by element.
//
// A quoted word that holds whitespace ("sh -c 'mysql -p x'") is scanned again
// as a command line of its own, up to maxShortDepth levels. A quote that is
// never closed is read as a literal character so that it cannot hide the rest
// of the input ("echo it's done; mysql -p x"). After one, the segment bounds
// are unreliable, so separators no longer forget the commands seen ("mysql -e
// "select 1; -p x" stays redacted). ANSI-C $'...' quoting is read as plain
// single quotes.
type shortScanner struct {
	seen     map[string]bool // short flags whose command is in the segment
	pending  bool            // the previous word was a bare secret short flag
	depth    int             // nesting level of quoted command lines
	unclosed bool            // an unclosed quote was seen
}

const maxShortDepth = 4

func (sc *shortScanner) reset() {
	if !sc.unclosed {
		sc.seen = nil
	}
	sc.pending = false
}

// continuation returns the length of a backslash line continuation ("\\\n"
// or "\\\r\n") at s[i], or 0.
func continuation(s string, i int) int {
	switch {
	case s[i] != '\\' || i+1 >= len(s):
		return 0
	case s[i+1] == '\n':
		return 2
	case s[i+1] == '\r' && i+2 < len(s) && s[i+2] == '\n':
		return 3
	}
	return 0
}

func (sc *shortScanner) scan(s string) string {
	var out strings.Builder
	last := 0
	for i := 0; i < len(s); {
		c := s[i]
		if n := continuation(s, i); n > 0 {
			i += n
			continue
		}
		switch {
		case c == ' ' || c == '\t' || c == '\r':
			i++
			continue
		case strings.IndexByte(shortSeparators, c) >= 0:
			sc.reset()
			i++
			continue
		}
		start := i
		var w []byte
		var quote byte
		quoted := false
		qStart, qLen := 0, 0 // where the open quote began, and len(w) then
	word:
		for {
			if i >= len(s) {
				if quote == 0 {
					break
				}
				// Unclosed quote: take it as a literal and rescan after it.
				w = append(w[:qLen], quote)
				i, quote, sc.unclosed = qStart+1, 0, true
				continue
			}
			c := s[i]
			switch {
			case quote != 0:
				if c == quote {
					quote = 0
				} else if c == '\\' && quote == '"' && i+1 < len(s) {
					i++
					w = append(w, s[i])
				} else {
					w = append(w, c)
				}
			case c == '\'' || c == '"':
				quote, quoted, qStart, qLen = c, true, i, len(w)
			case continuation(s, i) > 0:
				break word
			case c == '\\' && i+1 < len(s):
				i++
				w = append(w, s[i])
			case c == ' ' || c == '\t' || c == '\r' || strings.IndexByte(shortSeparators, c) >= 0:
				break word
			default:
				w = append(w, c)
			}
			i++
		}
		red, ok := sc.word(string(w))
		if !ok && quoted {
			red, ok = sc.nested(string(w), s[start:i])
		}
		if ok {
			out.WriteString(s[last:start])
			out.WriteString(red)
			last = i
		}
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}

// word processes one unquoted word and returns its replacement, if any.
func (sc *shortScanner) word(w string) (string, bool) {
	if sc.pending {
		sc.pending = false
		if w != "" && !strings.HasPrefix(w, "-") {
			return Placeholder, true
		}
	}
	if len(w) >= 2 && w[0] == '-' && strings.IndexByte("pab", w[1]) >= 0 && sc.seen[w[:2]] {
		switch rest := w[2:]; {
		case rest == "":
			sc.pending = true
			return "", false
		case rest == "=":
			return "", false
		case rest[0] == '=':
			return w[:3] + Placeholder, true
		default: // attached value, which may itself start with '-'
			return w[:2] + Placeholder, true
		}
	}
	name := strings.TrimSuffix(strings.ToLower(path.Base(strings.TrimLeft(w, "{$"))), ".exe")
	for flag, cmds := range shortFlagCmds {
		if cmds[name] {
			if sc.seen == nil {
				sc.seen = map[string]bool{}
			}
			sc.seen[flag] = true
		}
	}
	return "", false
}

// nested scans w, the unquoted text of the quoted word raw, as a command line
// of its own and returns raw rewritten if that redacted anything.
func (sc *shortScanner) nested(w, raw string) (string, bool) {
	if sc.depth >= maxShortDepth || !strings.ContainsAny(w, " \t\n") {
		return "", false
	}
	inner := shortScanner{depth: sc.depth + 1}
	res := inner.scan(w)
	if res == w {
		return "", false
	}
	if q := raw[0]; (q == '\'' || q == '"') && len(raw) > 1 && raw[len(raw)-1] == q {
		return string(q) + res + string(q), true
	}
	return res, true
}

// scrubShortFlags redacts the value of -p/-a/-b after a command that uses it
// for a secret (see shortFlagCmds).
func scrubShortFlags(s string) string {
	var sc shortScanner
	return sc.scan(s)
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
	if !secretHeaderRe.MatchString(strings.ToLower(m[2])) || strings.Contains(m[4], Placeholder) {
		return m[0]
	}
	return m[1] + m[2] + m[3] + Placeholder
}

// String scrubs secrets embedded in a free-form string (command lines,
// arguments, env assignments, URLs, headers, well-known token formats).
func String(s string) string {
	// Short flags first: later rules can consume a ';' or '&' that
	// shortScanner needs to find command boundaries.
	s = scrubShortFlags(s)
	s = userinfoRe.ReplaceAllString(s, "${1}"+Placeholder+"@")
	s = literalRe.ReplaceAllString(s, Placeholder)
	s = bearerRe.ReplaceAllString(s, "${1}"+Placeholder)
	for _, re := range []*regexp.Regexp{headerQRe, headerRe} {
		s = re.ReplaceAllStringFunc(s, func(m string) string { return scrubHeader(re.FindStringSubmatch(m)) })
	}
	s = userRe.ReplaceAllString(s, "${1}${2}${3}"+Placeholder)
	s = flagRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := flagRe.FindStringSubmatch(m)
		if sec, _ := keyClass(strings.TrimLeft(sub[2], "-")); !sec || strings.Contains(sub[4], Placeholder) {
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

// element handles one argv element, which is a single word however many
// spaces or shell metacharacters it holds: the value after a bare secret short
// flag, or an attached value, is replaced whole. Any other element is scanned
// as shell text, so "mysql -u root" in one element arms "-p" in a later one.
func (sc *shortScanner) element(v string) string {
	if sc.pending {
		sc.pending = false
		if v != "" && !strings.HasPrefix(v, "-") {
			return Placeholder
		}
	}
	if len(v) >= 2 && v[0] == '-' && strings.IndexByte("pab", v[1]) >= 0 && sc.seen[v[:2]] {
		if red, ok := sc.word(v); ok {
			return red
		}
		return v
	}
	return sc.scan(v)
}

// bareFlagRe matches an argv element that is only a flag name, with no value.
var bareFlagRe = regexp.MustCompile(`^--?[A-Za-z0-9_.-]+$`)

// argvValue redacts v when it is the value of the bare flag element preceding
// it in an argv list, e.g. ["--password", "hunter2"]. It applies the same flag,
// header, -u/--user and short-flag rules as String. After a secret flag the
// next element is redacted unless it is a long flag ("--verbose"), so a value
// such as "-hunter2" or a numeric password is still caught. The ambiguous short
// flags (shortFlagCmds) are handled by tree's shortScanner instead.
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
	if sec, _ := keyClass(strings.TrimLeft(flag, "-")); !sec {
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
		// argv-style lists split a flag and its value into separate elements,
		// which the per-string rules cannot connect. One shortScanner runs
		// across the list so "mysql" in one element arms "-p" in a later one.
		var sc shortScanner
		for i, val := range t {
			switch v := val.(type) {
			case string:
				if v == "" {
					sc.pending = false
					out[i] = v
					continue
				}
				out[i] = String(sc.element(v))
			case map[string]any, []any, []string, nil:
				sc.pending = false
				out[i] = tree(val, depth+1)
			default: // a number or bool after a secret short flag
				if sc.pending {
					out[i] = Placeholder
				} else {
					out[i] = tree(val, depth+1)
				}
				sc.pending = false
			}
		}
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
		if t == nil {
			return t
		}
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
