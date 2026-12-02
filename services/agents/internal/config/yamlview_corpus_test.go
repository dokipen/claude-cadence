package config

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The corpus is shared with the hub's redact.YAML so the two mirrored
// redactors stay byte-identical; see
// services/agent-hub/internal/redact/yaml_corpus_test.go.
const yamlCorpusPath = "../../../agent-hub/internal/redact/testdata/yaml_corpus.json"

func TestRedactYAMLSharedCorpus(t *testing.T) {
	b, err := os.ReadFile(yamlCorpusPath)
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name string   `json:"name"`
		In   string   `json:"in"`
		Out  string   `json:"out"`
		Leak []string `json:"leak"`
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("empty corpus")
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			out, err := RedactYAML([]byte(tc.In))
			if err != nil {
				t.Fatalf("RedactYAML: %v", err)
			}
			if out != tc.Out {
				t.Errorf("output differs from the hub's:\n%s\n---- want ----\n%s", out, tc.Out)
			}
			for _, leak := range tc.Leak {
				if strings.Contains(out, leak) {
					t.Errorf("leaks %q:\n%s", leak, out)
				}
			}
		})
	}
}
