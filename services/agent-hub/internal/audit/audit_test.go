package audit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpenCreatesPrivateFileAndTightensMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "audit.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	if _, err := Open(""); err == nil {
		t.Fatal("empty path should fail")
	}
}

func TestAppendRedactsAndListFilters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC()
	for i, agent := range []string{"a", "b", "a", "a"} {
		rec := Record{ID: string(rune('0' + i)), Time: now, Principal: "p", Agent: agent, Action: ActionWrite, Outcome: OutcomeSucceeded,
			Error: "failed: --token ghp_abcdefghijklmnopqrstuvwxyz0123",
			Diff: []Change{{Path: []string{"hub"}, Op: OpAdded, New: map[string]any{"token": "RAWSECRET"}},
				{Path: []string{"profiles", "p", "args"}, Op: OpChanged, Old: []any{"--password", "OLDARGV"}, New: []any{"--password", "NEWARGV"}}}}
		if err := s.Append(rec); err != nil {
			t.Fatal(err)
		}
	}
	// Garbage and an over-long line are skipped by List.
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("not json\n" + strings.Repeat("x", maxLineBytes+10) + "\n")
	f.Close()

	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "RAWSECRET") || strings.Contains(string(data), "ghp_abc") ||
		strings.Contains(string(data), "OLDARGV") || strings.Contains(string(data), "NEWARGV") {
		t.Fatalf("raw secret in audit file")
	}
	got, err := s.List("a", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "2" || got[1].ID != "3" {
		t.Fatalf("List(a,2) = %+v", got)
	}
	all, _ := s.List("", 0)
	if len(all) != 4 {
		t.Fatalf("List all = %d", len(all))
	}
}

func TestDiff(t *testing.T) {
	oldCfg := map[string]any{
		"log":  map[string]any{"level": "info", "format": "json"},
		"gone": "x",
		"list": []any{"a"},
	}
	newCfg := map[string]any{
		"log":  map[string]any{"level": "debug", "format": "json"},
		"list": []any{"a", "b"},
		"new":  map[string]any{"k": 1.0},
	}
	d := Diff(oldCfg, newCfg)
	var got []string
	for _, c := range d {
		got = append(got, strings.Join(c.Path, ".")+":"+c.Op)
	}
	want := "gone:removed list:changed log.level:changed new:added"
	if strings.Join(got, " ") != want {
		t.Fatalf("got %v want %s", got, want)
	}
	if len(Diff(oldCfg, oldCfg)) != 0 {
		t.Fatal("identical configs should not differ")
	}
}

func TestSecretPathsAndMerge(t *testing.T) {
	submitted := map[string]any{
		"hub":      map[string]any{"token": "NEWSECRET", "url": "wss://h"},
		"vault":    map[string]any{"secret_id": "[REDACTED]"},
		"profiles": map[string]any{"p": map[string]any{"command": "claude --api-key sk-abcdefghijklmnopqrstuv"}},
		"other":    map[string]any{"cmd": "claude --token [REDACTED]"},
	}
	sp := SecretPaths(submitted)
	var got []string
	for _, p := range sp {
		got = append(got, strings.Join(p, "."))
	}
	if strings.Join(got, " ") != "hub.token profiles.p.command" {
		t.Fatalf("secret paths %v", got)
	}

	redOld := map[string]any{"hub": map[string]any{"token": "[REDACTED]"}}
	redNew := map[string]any{"hub": map[string]any{"token": "[REDACTED]"}, "profiles": map[string]any{"p": map[string]any{"command": "claude --api-key [REDACTED]"}}}
	d := MergeSecretChanges(Diff(redOld, redNew), sp, redOld, redNew)
	if len(d) != 2 {
		t.Fatalf("merged %+v", d)
	}
	if strings.Join(d[0].Path, ".") != "hub.token" || !d[0].Secret || d[0].Op != OpChanged {
		t.Errorf("rotation entry %+v", d[0])
	}
	// profiles was added as a whole: covered by the parent change, marked by path only if equal.
	if strings.Join(d[1].Path, ".") != "profiles" || d[1].Op != OpAdded {
		t.Errorf("parent entry %+v", d[1])
	}
}
