package redact

import (
	"bytes"
	"errors"
	"io"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// errInvalidYAML is returned for any decode/encode failure. Parser messages
// are never returned since they may quote the (unredacted) input.
var errInvalidYAML = errors.New("redact: invalid yaml")

// YAML re-renders YAML source with comments and key order preserved and
// secrets replaced by Placeholder. It applies the same rules as Tree: values
// under secret keys are replaced, every string scalar is scrubbed with String,
// and comments are scrubbed too, including commented-out "key: value"
// entries. All documents of a multi-document stream are kept. The result is
// idempotent: redacting it again yields the same text.
//
// Mirror of services/agents/internal/config/yamlview.go (RedactYAML); keep the
// two in sync.
func YAML(src string) (out string, err error) {
	defer func() {
		// yaml.v3 can panic on pathological input; never let that (or its
		// message, which may quote the input) escape.
		if r := recover(); r != nil {
			out, err = "", errInvalidYAML
		}
	}()
	if strings.TrimSpace(src) == "" {
		return "", nil
	}
	dec := yaml.NewDecoder(strings.NewReader(src))
	var docs []*yaml.Node
	for {
		var n yaml.Node
		if err := dec.Decode(&n); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", errInvalidYAML
		}
		docs = append(docs, &n)
	}
	if len(docs) == 0 {
		// yaml.v3 yields no document for a stream holding only comments,
		// blank lines and document markers; scrub it line by line.
		return scrubComment(src), nil
	}
	parts := make([]string, 0, len(docs))
	for _, d := range docs {
		scrubNode(d, 0)
		s, err := encodeDoc(d)
		if err != nil {
			return "", errInvalidYAML
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "---\n"), nil
}

// MarshalYAML renders an already-redacted tree as YAML (map keys sorted).
func MarshalYAML(v any) (string, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		return "", errInvalidYAML
	}
	if err := enc.Close(); err != nil {
		return "", errInvalidYAML
	}
	return buf.String(), nil
}

// encodeDoc renders one (already redacted) document. A document without
// content cannot be encoded by yaml.v3, so its comments are written directly.
func encodeDoc(d *yaml.Node) (string, error) {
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

// scrubNode scrubs n and its children in place. Aliases are not walked: their
// targets are anchored nodes elsewhere in the tree and get scrubbed when the
// walk reaches them, so every node is visited once.
func scrubNode(n *yaml.Node, depth int) {
	scrubComments(n)
	if depth > maxDepth {
		setPlaceholder(n)
		return
	}
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, c := range n.Content {
			scrubNode(c, depth+1)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, val := n.Content[i], n.Content[i+1]
			var sec, weak bool
			if key.Kind == yaml.ScalarNode {
				sec, weak = keyClass(key.Value)
			}
			scrubNode(key, depth+1)
			switch {
			case !sec || nodeEmpty(val):
				scrubNode(val, depth+1)
			case weak && (val.Kind == yaml.MappingNode || val.Kind == yaml.SequenceNode):
				scrubNode(val, depth+1)
			default:
				// A secret-keyed alias: its anchored target holds the secret
				// too (possibly under a benign key), so redact it as well.
				if t := val.Alias; val.Kind == yaml.AliasNode && t != nil && (!weak || t.Kind == yaml.ScalarNode) {
					scrubComments(t)
					setPlaceholder(t)
				}
				scrubComments(val)
				setPlaceholder(val)
			}
		}
	case yaml.ScalarNode:
		if n.Tag == "!!merge" {
			// yaml.v3 would otherwise emit "!!merge <<:"; "<<" resolves to a
			// merge key implicitly.
			n.Tag = ""
		}
		if n.ShortTag() == "!!str" {
			n.Value = String(n.Value)
		}
	}
}

// nodeEmpty reports whether a value is unset (empty string or null), which is
// left as is under a secret key, matching Tree.
func nodeEmpty(n *yaml.Node) bool {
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

// setPlaceholder turns n into a "[REDACTED]" string scalar in place. The
// anchor is kept so aliases referring to n stay valid and resolve to the
// placeholder too.
func setPlaceholder(n *yaml.Node) {
	n.Kind = yaml.ScalarNode
	n.Tag = "!!str"
	n.Style = 0
	n.Value = Placeholder
	n.Content = nil
	n.Alias = nil
}

func scrubComments(n *yaml.Node) {
	n.HeadComment = scrubComment(n.HeadComment)
	n.LineComment = scrubComment(n.LineComment)
	n.FootComment = scrubComment(n.FootComment)
}

// commentEntryRe matches a commented-out block mapping entry such as
// "# token: abc" or "#  - secret_id: xyz", and also prose ending in a key,
// such as "# previous token: abc" or "# old hub token: abc". It captures
// prefix (including any leading words), key, separator and value (the rest of
// the line). Matching prose may over-redact a comment; that is the safe side.
var commentEntryRe = regexp.MustCompile(`^(\s*#+\s*(?:-\s+)?(?:[^:#]*\s)?)("[^"]*"|'[^']*'|[A-Za-z0-9_.\-]+)(\s*:\s+)(.*)$`)

// commentFlowRe matches "key: value" pairs inside commented-out flow
// collections, e.g. "# hub: {name: a, token: abc}".
var commentFlowRe = regexp.MustCompile(`([{,]\s*)("[^"]*"|'[^']*'|[A-Za-z0-9_.\-]+)(\s*:\s+)("[^"]*"|'[^']*'|[^\s,{}\[\]][^,{}\[\]]*)`)

// scrubComment scrubs secrets from a (possibly multi-line) YAML comment:
// values of commented-out secret entries are replaced, then each line goes
// through String.
func scrubComment(c string) string {
	if c == "" {
		return c
	}
	lines := strings.Split(c, "\n")
	for i, line := range lines {
		if m := commentEntryRe.FindStringSubmatch(line); m != nil {
			val := strings.TrimSpace(m[4])
			inline := strings.HasPrefix(val, "{") || strings.HasPrefix(val, "[")
			if !inline && secretCommentValue(m[2], val) {
				line = m[1] + m[2] + m[3] + Placeholder
			}
		}
		line = commentFlowRe.ReplaceAllStringFunc(line, func(s string) string {
			m := commentFlowRe.FindStringSubmatch(s)
			if !secretCommentValue(m[2], strings.TrimSpace(m[4])) {
				return s
			}
			return m[1] + m[2] + m[3] + Placeholder
		})
		lines[i] = String(line)
	}
	return strings.Join(lines, "\n")
}

// secretCommentValue reports whether a commented-out value under key must be
// redacted: the key is secret and the value is set and not yet redacted.
func secretCommentValue(key, val string) bool {
	sec, _ := keyClass(strings.Trim(key, `"'`))
	return sec && !commentValueEmpty(val) && !strings.HasPrefix(val, Placeholder)
}

func commentValueEmpty(v string) bool {
	switch v {
	case "", `""`, "''", "~", "null", "Null", "NULL":
		return true
	}
	return false
}
