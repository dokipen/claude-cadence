package config

import (
	"bytes"
	"errors"
	"io"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// maxYAMLDepth bounds recursion when redacting a YAML document. Deeper
// subtrees are replaced with the placeholder (mirrors the hub's redact.Tree).
const maxYAMLDepth = 64

// RedactYAML re-renders the config file source as YAML with comments and key
// order preserved and secrets replaced by RedactedPlaceholder. It applies the
// same rules as Redacted: values under secret keys (see keyClass) are
// replaced, every string scalar is scrubbed with scrubString, and comments are
// scrubbed too, including commented-out "key: value" entries. All documents of
// a multi-document stream are kept. Invalid YAML returns an error, which
// may quote the input: callers must not log or send it.
//
// Mirrored by services/agent-hub/internal/redact/yaml.go (YAML); keep the two
// in sync. Both run the shared corpus in
// services/agent-hub/internal/redact/testdata/yaml_corpus.json.
func RedactYAML(src []byte) (out string, err error) {
	defer func() {
		// yaml.v3 can panic on pathological input; never let that crash
		// agentd or leak the panic message, which may quote the input.
		if r := recover(); r != nil {
			out, err = "", errors.New("config: yaml redaction failed")
		}
	}()
	if len(bytes.TrimSpace(src)) == 0 {
		return "", nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(src))
	var docs []*yaml.Node
	for {
		var n yaml.Node
		if err := dec.Decode(&n); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", err
		}
		docs = append(docs, &n)
	}
	if len(docs) == 0 {
		// yaml.v3 yields no document for a stream holding only comments,
		// blank lines and document markers; scrub it line by line.
		return scrubYAMLComment(string(src)), nil
	}
	parts := make([]string, 0, len(docs))
	for _, d := range docs {
		redactYAMLNode(d, 0)
		out, err := encodeYAMLDoc(d)
		if err != nil {
			return "", err
		}
		parts = append(parts, out)
	}
	return strings.Join(parts, "---\n"), nil
}

// encodeYAMLDoc renders one (already redacted) document. A document without
// content (e.g. a comment-only file) cannot be encoded by yaml.v3, so its
// comments are written out directly.
func encodeYAMLDoc(d *yaml.Node) (string, error) {
	if len(d.Content) == 0 {
		var b strings.Builder
		for _, c := range []string{d.HeadComment, d.LineComment, d.FootComment} {
			if c != "" {
				b.WriteString(c)
				b.WriteByte('\n')
			}
		}
		return b.String(), nil
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(d); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// redactYAMLNode scrubs n and its children in place. Aliases are not followed:
// their targets are anchored nodes elsewhere in the tree and get scrubbed when
// the walk reaches them, so every node is visited once.
func redactYAMLNode(n *yaml.Node, depth int) {
	scrubYAMLComments(n)
	if depth > maxYAMLDepth {
		setYAMLPlaceholder(n)
		return
	}
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, c := range n.Content {
			redactYAMLNode(c, depth+1)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, val := n.Content[i], n.Content[i+1]
			var sec, weak bool
			if key.Kind == yaml.ScalarNode {
				sec, weak = keyClass(key.Value)
			}
			redactYAMLNode(key, depth+1)
			switch {
			case !sec || yamlEmpty(val):
				redactYAMLNode(val, depth+1)
			case weak && (val.Kind == yaml.MappingNode || val.Kind == yaml.SequenceNode):
				redactYAMLNode(val, depth+1)
			default:
				// A secret-keyed alias: its anchored target holds the secret
				// too (possibly under a benign key), so redact it as well.
				if t := val.Alias; val.Kind == yaml.AliasNode && t != nil && (!weak || t.Kind == yaml.ScalarNode) {
					scrubYAMLComments(t)
					setYAMLPlaceholder(t)
				}
				scrubYAMLComments(val)
				setYAMLPlaceholder(val)
			}
		}
	case yaml.ScalarNode:
		if n.Tag == "!!merge" {
			// yaml.v3 would otherwise emit "!!merge <<:"; "<<" resolves to
			// a merge key implicitly.
			n.Tag = ""
		}
		if scrubbableScalar(n) {
			n.Value = scrubString(n.Value)
		}
	}
}

// scrubbableScalar reports whether a scalar's value is scrubbed with
// scrubString: every scalar except plain numbers, booleans, nulls and
// timestamps, so strings with a custom or binary tag ("!vault abc",
// "!!binary ...") are scrubbed too.
func scrubbableScalar(n *yaml.Node) bool {
	switch n.ShortTag() {
	case "!!int", "!!float", "!!bool", "!!null", "!!timestamp":
		return false
	}
	return true
}

// yamlEmpty reports whether a value is unset (empty string or null), which is
// left as is under a secret key, matching secret().
func yamlEmpty(n *yaml.Node) bool {
	if n.Kind != yaml.ScalarNode {
		return false
	}
	switch n.ShortTag() {
	case "!!null":
		return true
	case "!!str":
		return n.Value == ""
	}
	return false
}

// setYAMLPlaceholder turns n into a plain "[REDACTED]" string scalar in place.
// Comments are kept (callers scrub them first). The anchor is kept so aliases
// referring to n stay valid and resolve to the placeholder too.
func setYAMLPlaceholder(n *yaml.Node) {
	n.Kind = yaml.ScalarNode
	n.Tag = "!!str"
	n.Style = 0
	n.Value = RedactedPlaceholder
	n.Content = nil
	n.Alias = nil
}

func scrubYAMLComments(n *yaml.Node) {
	n.HeadComment = scrubYAMLComment(n.HeadComment)
	n.LineComment = scrubYAMLComment(n.LineComment)
	n.FootComment = scrubYAMLComment(n.FootComment)
}

// commentEntryRe matches a commented-out entry whose value runs to the end of
// the line: "# token: abc", "#token:abc", "# password = abc",
// "#  - secret_id: xyz", and prose ending in a key such as
// "# previous token: abc". It captures prefix (including any leading words),
// key, separator and value. Matching prose may over-redact a comment; that is
// the safe side.
var commentEntryRe = regexp.MustCompile(`^(\s*#+\s*(?:-\s+)?(?:[^:=#]*\s)?)("[^"]*"|'[^']*'|[A-Za-z0-9_.\-]+)(\s*[:=]\s*)(.*)$`)

// commentKeyRe finds every "key<sep>" in a comment line, where sep is ':' or
// '=' (any spacing) or plain whitespace. It never consumes a value, so the
// scan in scrubCommentPairs sees every key, including ones inside flow
// collections ("# a: [token: x]", "# a: {b: 1, token:x}").
var commentKeyRe = regexp.MustCompile(`(["']?)([A-Za-z0-9_.\-]+)(["']?)(\s*[:=]\s*|\s+)`)

// commentValueRe reads one value: a quoted string or a run up to whitespace or
// a flow delimiter.
var commentValueRe = regexp.MustCompile(`^(?:"[^"]*"|'[^']*'|[^\s,{}\[\]]+)`)

// scrubYAMLComment scrubs secrets from a (possibly multi-line) YAML comment:
// values of commented-out secret entries are replaced, then each line goes
// through scrubString.
func scrubYAMLComment(c string) string {
	if c == "" {
		return c
	}
	lines := strings.Split(c, "\n")
	for i, line := range lines {
		if m := commentEntryRe.FindStringSubmatch(line); m != nil {
			// The whole rest of the line goes, including a flow collection
			// ("# token: [a, b]"), as a secret-keyed value does in the tree.
			if secretCommentValue(m[2], strings.TrimSpace(m[4]), true) {
				line = m[1] + m[2] + m[3] + RedactedPlaceholder
			}
		}
		lines[i] = scrubString(scrubCommentPairs(line))
	}
	return strings.Join(lines, "\n")
}

// scrubCommentPairs replaces the value after every secret key in line. After a
// ':' or '=' separator any set value is replaced; a flow collection value
// ("{token: [a, b]}") is replaced up to its closing bracket. After plain
// whitespace ("# secret abc123") only a secret-looking value is, so prose such
// as "# token for the hub" stays readable. The trade-off: an unassigned,
// digit-free short word after a secret key ("# password hunter") is kept.
func scrubCommentPairs(line string) string {
	var b strings.Builder
	last := 0
	for _, m := range commentKeyRe.FindAllStringSubmatchIndex(line, -1) {
		if m[0] < last {
			continue // inside a value already replaced
		}
		key := line[m[4]:m[5]]
		sep := line[m[8]:m[9]]
		assigned := strings.ContainsAny(sep, ":=")
		v := commentValueRe.FindString(line[m[1]:])
		if assigned && v == "" {
			v = flowValue(line[m[1]:])
		}
		if v == "" || !secretCommentValue(key, v, assigned) {
			continue
		}
		b.WriteString(line[last:m[1]])
		b.WriteString(RedactedPlaceholder)
		last = m[1] + len(v)
	}
	if last == 0 {
		return line
	}
	b.WriteString(line[last:])
	return b.String()
}

// flowValue returns the flow collection at the start of s, up to and
// including its matching closing bracket, or the rest of s when it is not
// closed. It returns "" when s does not start with '[' or '{'.
func flowValue(s string) string {
	if s == "" || (s[0] != '[' && s[0] != '{') {
		return ""
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[', '{':
			depth++
		case ']', '}':
			depth--
			if depth == 0 {
				return s[:i+1]
			}
		}
	}
	return s
}

// secretCommentValue reports whether a commented-out value under key must be
// redacted: the key is secret and the value is set and not yet redacted. When
// the value was not assigned with ':' or '=', it must also look like a secret.
func secretCommentValue(key, val string, assigned bool) bool {
	sec, _ := keyClass(strings.Trim(key, `"'`))
	if !sec || commentValueEmpty(val) || strings.HasPrefix(val, RedactedPlaceholder) {
		return false
	}
	return assigned || secretLooking(val)
}

// secretLooking reports whether an unassigned word in a comment could be a
// secret: it contains a digit or is at least 16 characters long.
func secretLooking(v string) bool {
	return len(v) >= 16 || strings.ContainsAny(v, "0123456789")
}

func commentValueEmpty(v string) bool {
	switch v {
	case "", `""`, "''", "~", "null", "Null", "NULL":
		return true
	}
	return false
}
