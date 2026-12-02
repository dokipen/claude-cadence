package audit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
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
	shrinkScan(t, 256, 4096) // the over-long line below need not be 4 MiB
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

// shrinkScan sets small read chunks and line bound for one test, so edge
// cases that depend only on their relative sizes run fast.
func shrinkScan(t *testing.T, chunk, line int) {
	t.Helper()
	oldChunk, oldLine := listChunkBytes, maxLineBytes
	t.Cleanup(func() { listChunkBytes, maxLineBytes = oldChunk, oldLine })
	listChunkBytes, maxLineBytes = chunk, line
}

func TestListTailEdgeCases(t *testing.T) {
	// Records span several chunks and oversized lines span many: the
	// sizes matter only relative to each other.
	shrinkScan(t, 256, 4096)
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
	s.changes.mu.Lock()
	defer s.changes.mu.Unlock()
	s.denied.mu.Lock()
	defer s.denied.mu.Unlock()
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

// naiveList is a forward reference reader mirroring List's contract.
func naiveList(data []byte, floor int64, agent string, limit int) []string {
	region := data[floor:]
	if floor > 0 {
		// The bytes before the first newline may be a fragment: dropped.
		i := bytes.IndexByte(region, '\n')
		if i < 0 {
			return nil
		}
		region = region[i+1:]
	}
	// A trailing line without its newline is ignored.
	if i := bytes.LastIndexByte(region, '\n'); i >= 0 {
		region = region[:i+1]
	} else {
		region = nil
	}
	var ids []string
	for _, line := range bytes.Split(region, []byte("\n")) {
		if len(line) == 0 || len(line) > maxLineBytes {
			continue
		}
		var r Record
		if json.Unmarshal(line, &r) != nil || (agent != "" && r.Agent != agent) {
			continue
		}
		ids = append(ids, r.ID)
	}
	if limit > 0 && len(ids) > limit {
		ids = ids[len(ids)-limit:]
	}
	return ids
}

func TestListMatchesNaiveReader(t *testing.T) {
	oldChunk, oldScan, oldLine := listChunkBytes, maxListScanBytes, maxLineBytes
	t.Cleanup(func() { listChunkBytes, maxListScanBytes, maxLineBytes = oldChunk, oldScan, oldLine })
	// Marshalled records here are ~150-210 bytes; case 1 lines sit exactly
	// at or just over the bound.
	maxLineBytes = 230

	nonEmpty := 0
	rng := rand.New(rand.NewSource(732))
	for iter := 0; iter < 1000; iter++ {
		var buf bytes.Buffer
		n := rng.Intn(30)
		for i := 0; i < n; i++ {
			switch rng.Intn(8) {
			case 0:
				buf.WriteString("not json\n")
			case 1:
				// A valid record padded to exactly the bound, or just over.
				line, _ := json.Marshal(Record{ID: fmt.Sprint(i), Agent: "a0"})
				extra := maxLineBytes - len(line) + rng.Intn(3) // 0: fits, 1-2: oversized
				rec := Record{ID: fmt.Sprint(i), Agent: "a0", Error: strings.Repeat("o", extra-len(`,"error":""`))}
				line, _ = json.Marshal(rec)
				buf.Write(line)
				buf.WriteByte('\n')
			case 2:
				buf.WriteString("\n")
			default:
				pad := strings.Repeat("p", rng.Intn(60))
				line, _ := json.Marshal(Record{ID: fmt.Sprint(i), Agent: fmt.Sprint("a", rng.Intn(3)), Error: pad})
				buf.Write(line)
				buf.WriteByte('\n')
			}
		}
		if rng.Intn(3) == 0 {
			// Append in progress: a complete record whose newline is not
			// visible yet must still be ignored.
			line, _ := json.Marshal(Record{ID: "partial", Agent: "a0"})
			buf.Write(line)
		}
		data := buf.Bytes()
		path := filepath.Join(t.TempDir(), "audit.jsonl")
		// Open first, then write: Open would terminate the trailing partial
		// line, which here stands for an append still in progress.
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		listChunkBytes = 1 + rng.Intn(100)
		maxListScanBytes = int64(len(data)) + 1
		if rng.Intn(3) == 0 && len(data) > 0 {
			maxListScanBytes = int64(rng.Intn(len(data)) + 1)
			if rng.Intn(2) == 0 {
				// Put the floor exactly at a line start: the line there
				// must still be treated as a possible fragment.
				starts := []int{}
				for i := 1; i < len(data); i++ {
					if data[i-1] == '\n' {
						starts = append(starts, i)
					}
				}
				if len(starts) > 0 {
					maxListScanBytes = int64(len(data) - starts[rng.Intn(len(starts))])
				}
			}
		}
		floor := int64(len(data)) - maxListScanBytes
		if floor < 0 {
			floor = 0
		}
		agent := []string{"", "a0", "a1", "zz"}[rng.Intn(4)]
		limit := rng.Intn(6)

		got, err := s.List(agent, limit)
		s.Close()
		if err != nil {
			t.Fatal(err)
		}
		var gotIDs []string
		for _, r := range got {
			gotIDs = append(gotIDs, r.ID)
		}
		want := naiveList(data, floor, agent, limit)
		if len(want) > 0 {
			nonEmpty++
		}
		if strings.Join(gotIDs, ",") != strings.Join(want, ",") {
			t.Fatalf("iter %d chunk=%d floor=%d agent=%q limit=%d:\n got %v\nwant %v\ndata %q",
				iter, listChunkBytes, floor, agent, limit, gotIDs, want, data)
		}
	}
	if nonEmpty < 300 {
		t.Fatalf("only %d of 1000 cases returned records: generator is not exercising List", nonEmpty)
	}
}
