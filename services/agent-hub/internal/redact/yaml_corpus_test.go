package redact

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// yamlCorpusCase is one entry of testdata/yaml_corpus.json. The same corpus is
// run against agentd's config.RedactYAML (services/agents/internal/config), so
// the two mirrored redactors must produce byte-identical output.
type yamlCorpusCase struct {
	Name string   `json:"name"`
	In   string   `json:"in"`
	Out  string   `json:"out"`
	Leak []string `json:"leak"`
}

func TestYAMLSharedCorpus(t *testing.T) {
	b, err := os.ReadFile("testdata/yaml_corpus.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []yamlCorpusCase
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("empty corpus")
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			out, err := YAML(tc.In)
			if err != nil {
				t.Fatalf("YAML: %v", err)
			}
			if out != tc.Out {
				t.Errorf("output mismatch:\n%s\n---- want ----\n%s", out, tc.Out)
			}
			for _, leak := range tc.Leak {
				if strings.Contains(out, leak) {
					t.Errorf("leaks %q:\n%s", leak, out)
				}
			}
			// The hub re-redacts what agentd already redacted: that must be
			// a fixed point.
			if again, err := YAML(out); err != nil || again != out {
				t.Errorf("not a fixed point (err=%v):\n%s", err, again)
			}
		})
	}
}
