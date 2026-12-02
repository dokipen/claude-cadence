package config

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"strings"
	"testing"
)

// hubRedactSource is the authoritative copy that scrub.go mirrors.
const hubRedactSource = "../../../agent-hub/internal/redact/redact.go"

// mirroredDecls are the declarations scrub.go copies from the hub redactor.
// They must match exactly once RedactedPlaceholder is read as Placeholder and
// scrubString as String.
var mirroredDecls = []string{
	"normalizeKey", "substrKeyRe", "segmentKeys", "weakSegments", "qualifiedSegments",
	"benignTails", "keyClass", "userinfoRe", "literalRe", "bearerRe", "headerQRe",
	"headerRe", "userRe", "flagRe", "assignRe", "secretHeaderRe", "scrubHeader",
	"shortFlagCmds", "shortSeparators", "shortScanner", "shortScanner.reset",
	"shortScanner.scan", "shortScanner.word", "scrubShortFlags",
}

// declSources prints each top-level declaration of a file, without comments,
// keyed by name (methods as Recv.name).
func declSources(t *testing.T, path string) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0) // no comments
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	out := map[string]string{}
	print := func(n ast.Node) string {
		var b bytes.Buffer
		if err := printer.Fprint(&b, fset, n); err != nil {
			t.Fatal(err)
		}
		s := strings.ReplaceAll(b.String(), "RedactedPlaceholder", "Placeholder")
		return strings.ReplaceAll(s, "scrubString", "String")
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			if d.Recv != nil && len(d.Recv.List) == 1 {
				typ := d.Recv.List[0].Type
				if star, ok := typ.(*ast.StarExpr); ok {
					typ = star.X
				}
				if id, ok := typ.(*ast.Ident); ok {
					name = id.Name + "." + name
				}
			}
			out[name] = print(d)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.ValueSpec:
					for _, n := range s.Names {
						out[n.Name] = print(s)
					}
				case *ast.TypeSpec:
					out[s.Name.Name] = print(s)
				}
			}
		}
	}
	return out
}

// TestScrubMirrorsHubRedactor fails when scrub.go drifts from the hub's
// authoritative redactor.
func TestScrubMirrorsHubRedactor(t *testing.T) {
	hub := declSources(t, hubRedactSource)
	mine := declSources(t, "scrub.go")
	for _, name := range mirroredDecls {
		h, ok := hub[name]
		if !ok {
			t.Errorf("hub redactor has no %s; update mirroredDecls", name)
			continue
		}
		if m, ok := mine[name]; !ok {
			t.Errorf("scrub.go has no %s", name)
		} else if m != h {
			t.Errorf("%s differs from the hub redactor:\n--- hub\n%s\n--- scrub.go\n%s", name, h, m)
		}
	}
}
