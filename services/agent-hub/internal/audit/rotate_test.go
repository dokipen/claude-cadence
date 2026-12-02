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

func deniedRec(i int) Record {
	return Record{ID: fmt.Sprintf("d%d", i), Time: time.Unix(int64(1000+i), 0).UTC(), Principal: PrincipalReadToken,
		Agent: "a", Action: ActionWrite, Outcome: OutcomeDenied, Reason: ReasonNotAllowed}
}

func ids(recs []Record) string {
	var out []string
	for _, r := range recs {
		out = append(out, r.ID+":"+r.Outcome)
	}
	return strings.Join(out, ",")
}

func TestOpenRejectsBadRotationOptions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	if _, err := Open(path, WithMaxBytes(-1)); err == nil {
		t.Fatal("negative max bytes should fail")
	}
	if _, err := Open(path, WithMaxBytes(1024), WithMaxFiles(0)); err == nil {
		t.Fatal("rotation with zero files should fail")
	}
	s, err := Open(path, WithMaxBytes(0), WithMaxFiles(0))
	if err != nil {
		t.Fatalf("rotation disabled: %v", err)
	}
	s.Close()
}

func TestRotationCapsSizeKeepsNFilesAndModes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	const maxBytes = 1024
	s, err := Open(path, WithMaxBytes(maxBytes), WithMaxFiles(2))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < 200; i++ {
		if err := s.Append(deniedRec(i)); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "audit.jsonl,audit.jsonl.1,audit.jsonl.2" {
		t.Fatalf("files = %v", names)
	}
	for _, n := range names {
		st, err := os.Stat(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %v", n, st.Mode().Perm())
		}
		if st.Size() > maxBytes {
			t.Errorf("%s size %d > cap %d", n, st.Size(), maxBytes)
		}
	}

	// List spans all three files, newest records last, with no gaps.
	all, err := s.List("", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) < 10 || all[len(all)-1].ID != "d199" {
		t.Fatalf("List all = %d records, last %+v", len(all), all[len(all)-1])
	}
	first := 0
	fmt.Sscanf(all[0].ID, "d%d", &first)
	for i, r := range all {
		if want := fmt.Sprintf("d%d", first+i); r.ID != want {
			t.Fatalf("record %d = %s, want %s", i, r.ID, want)
		}
	}
	// The current file alone holds fewer records than List returned.
	cur, _ := os.ReadFile(path)
	if n := strings.Count(string(cur), "\n"); n >= len(all) {
		t.Fatalf("current file has %d lines, List %d: not reading rotated files", n, len(all))
	}

	// limit reaches across the rotation boundary.
	got, _ := s.List("a", len(all)-1)
	if len(got) != len(all)-1 || got[0].ID != all[1].ID {
		t.Fatalf("List limit = %s", ids(got))
	}
}

func TestRotationReopenExistingFileContinuesSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, _ := Open(path, WithMaxBytes(600), WithMaxFiles(1))
	for i := 0; i < 3; i++ {
		s.Append(deniedRec(i))
	}
	s.Close()
	s, _ = Open(path, WithMaxBytes(600), WithMaxFiles(1))
	defer s.Close()
	for i := 3; i < 6; i++ {
		s.Append(deniedRec(i))
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("size of the reopened file was not counted: %v", err)
	}
	if st, _ := os.Stat(path); st.Size() > 600 {
		t.Fatalf("current file %d bytes over cap", st.Size())
	}
}

func TestRotationKeepsInFlightAttempted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := Open(path, WithMaxBytes(1024), WithMaxFiles(1))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	t0 := time.Unix(500, 0).UTC()
	att := Record{ID: "chg", Time: t0, Principal: "alice", Agent: "a", Action: ActionWrite, Outcome: OutcomeAttempted,
		Diff: []Change{{Path: []string{"log", "level"}, Op: OpChanged, Old: "info", New: "debug"}}}
	if err := s.Append(att); err != nil {
		t.Fatal(err)
	}
	// A flood of denied records rotates many times over: with one rotated
	// file kept, the original attempted line is long gone.
	for i := 0; i < 500; i++ {
		if err := s.Append(deniedRec(i)); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := s.List("a", 0)
	if len(got) == 0 || got[0].ID != "chg" || got[0].Outcome != OutcomeAttempted || len(got[0].Diff) != 1 {
		t.Fatalf("in-flight attempted record lost: first = %+v", got[0])
	}
	n := 0
	for _, r := range got {
		if r.ID == "chg" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("attempted record listed %d times", n)
	}

	// Outcome recorded: the pair is visible; after further rotations the
	// attempted record is no longer carried, and ages out with its outcome.
	done := att
	done.Outcome, done.Time = OutcomeSucceeded, t0.Add(time.Second)
	if err := s.Append(done); err != nil {
		t.Fatal(err)
	}
	got, _ = s.List("a", 0)
	var pair []string
	for _, r := range got {
		if r.ID == "chg" {
			pair = append(pair, r.Outcome)
		}
	}
	if strings.Join(pair, ",") != "attempted,succeeded" {
		t.Fatalf("chg records = %v", pair)
	}
	for i := 500; i < 1000; i++ {
		s.Append(deniedRec(i))
	}
	got, _ = s.List("a", 0)
	for _, r := range got {
		if r.ID == "chg" {
			t.Fatalf("completed change still carried after rotations: %+v", r)
		}
	}
}

func TestPendingIsBounded(t *testing.T) {
	old := maxPending
	t.Cleanup(func() { maxPending = old })
	maxPending = 3
	s, _ := Open(filepath.Join(t.TempDir(), "audit.jsonl"))
	defer s.Close()
	for i := 0; i < 10; i++ {
		s.Append(Record{ID: fmt.Sprint(i), Agent: "a", Outcome: OutcomeAttempted})
	}
	if len(s.pending) != 3 {
		t.Fatalf("pending = %d", len(s.pending))
	}
	for _, id := range []string{"7", "8", "9"} {
		if _, ok := s.pending[id]; !ok {
			t.Fatalf("newest pending %s evicted", id)
		}
	}
	s.Append(Record{ID: "9", Agent: "a", Outcome: OutcomeFailed})
	if _, ok := s.pending["9"]; ok {
		t.Fatal("terminal record did not clear pending")
	}
}

func TestClosedStoreRefusesAppend(t *testing.T) {
	s, _ := Open(filepath.Join(t.TempDir(), "audit.jsonl"))
	s.Close()
	if err := s.Append(deniedRec(0)); err == nil {
		t.Fatal("append after close should fail")
	}
}

// TestConcurrentAppendListDuringRotation runs List while Appends rotate the
// file underneath it; run with -race. Every List result must be in order
// with no duplicates.
func TestConcurrentAppendListDuringRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := Open(path, WithMaxBytes(2048), WithMaxFiles(3))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(stop)
		for i := 0; i < 2000; i++ {
			if err := s.Append(deniedRec(i)); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				got, err := s.List("", 0)
				if err != nil {
					t.Error(err)
					return
				}
				seen := map[string]bool{}
				for i, rec := range got {
					if seen[rec.ID] {
						t.Errorf("duplicate %s", rec.ID)
						return
					}
					seen[rec.ID] = true
					if i > 0 && rec.Time.Before(got[i-1].Time) {
						t.Errorf("out of order at %d", i)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}
