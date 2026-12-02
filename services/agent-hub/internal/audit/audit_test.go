package audit

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
			Diff:  []Change{{Path: []string{"hub"}, Op: OpAdded, New: map[string]any{"token": "RAWSECRET"}}}}
		if err := s.Append(rec); err != nil {
			t.Fatal(err)
		}
	}
	// Garbage and an over-long line are skipped by List.
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("not json\n" + strings.Repeat("x", maxLineBytes+10) + "\n")
	f.Close()

	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "RAWSECRET") || strings.Contains(string(data), "ghp_abc") {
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

func TestListTailEdgeCases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, err := s.List("", 0); err != nil || len(got) != 0 {
		t.Fatalf("empty file: %v %v", got, err)
	}
	// Records large enough to span several read chunks, interleaved with
	// oversized lines (also spanning chunks) that must be skipped.
	pad := strings.Repeat("p", listChunkBytes+123)
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(strings.Repeat("y", maxLineBytes+listChunkBytes) + "\n")
	f.Close()
	for i := 0; i < 5; i++ {
		if err := s.Append(Record{ID: fmt.Sprint(i), Agent: "a", Error: pad}); err != nil {
			t.Fatal(err)
		}
		if i == 2 {
			f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			f.WriteString(strings.Repeat("z", maxLineBytes+1) + "\n\n")
			f.Close()
		}
	}
	// A trailing partial line (append in progress) is ignored.
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"id":"partial","agent":"a"`)
	f.Close()

	all, err := s.List("", 0)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range all {
		ids = append(ids, r.ID)
	}
	if strings.Join(ids, ",") != "0,1,2,3,4" {
		t.Fatalf("ids = %v", ids)
	}
	if got, _ := s.List("a", 2); len(got) != 2 || got[0].ID != "3" || got[1].ID != "4" {
		t.Fatalf("List(a,2) = %d records", len(got))
	}
	if got, _ := s.List("other", 0); len(got) != 0 {
		t.Fatalf("filter: %d", len(got))
	}
}

func TestListFirstLineWithoutLeadingNewline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Append(Record{ID: "only", Agent: "a"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.List("", 1); len(got) != 1 || got[0].ID != "only" {
		t.Fatalf("got %+v", got)
	}
}

// List must not wait on the append mutex.
func TestListDoesNotTakeAppendLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Append(Record{ID: "1"}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	done := make(chan []Record, 1)
	go func() {
		got, _ := s.List("", 0)
		done <- got
	}()
	select {
	case got := <-done:
		if len(got) != 1 {
			t.Fatalf("got %d", len(got))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("List blocked on the append mutex")
	}
}

func TestConcurrentListAndAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const writers, perWriter = 4, 50
	var wg sync.WaitGroup
	stop := make(chan struct{})
	listErr := make(chan error, 1)
	go func() {
		defer close(listErr)
		prev := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			got, err := s.List("", 0)
			if err != nil {
				listErr <- err
				return
			}
			if len(got) < prev {
				listErr <- fmt.Errorf("record count went backwards: %d < %d", len(got), prev)
				return
			}
			for _, r := range got {
				if r.ID == "" || r.Agent == "" {
					listErr <- fmt.Errorf("torn record: %+v", r)
					return
				}
			}
			prev = len(got)
		}
	}()
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				if err := s.Append(Record{ID: fmt.Sprintf("%d-%d", w, i), Agent: fmt.Sprint("agent", w), Error: strings.Repeat("e", 3000)}); err != nil {
					t.Error(err)
				}
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	if err := <-listErr; err != nil {
		t.Fatal(err)
	}
	if got, _ := s.List("", 0); len(got) != writers*perWriter {
		t.Fatalf("final count %d", len(got))
	}
}
