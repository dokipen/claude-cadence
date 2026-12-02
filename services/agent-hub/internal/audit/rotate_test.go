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

// fillRec is a completed change record (change log) used to fill files.
func fillRec(i int) Record {
	return Record{ID: fmt.Sprintf("d%d", i), Time: time.Unix(int64(1000+i), 0).UTC(), Principal: "alice",
		Agent: "a", Action: ActionWrite, Outcome: OutcomeSucceeded}
}

func deniedRec(i int) Record {
	return Record{ID: fmt.Sprintf("x%d", i), Time: time.Unix(int64(5000+i), 0).UTC(), Principal: PrincipalReadToken,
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
		if err := s.Append(fillRec(i)); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "audit.jsonl,audit.jsonl.1,audit.jsonl.2,audit.jsonl.denied" {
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
		s.Append(fillRec(i))
	}
	s.Close()
	s, _ = Open(path, WithMaxBytes(600), WithMaxFiles(1))
	defer s.Close()
	for i := 3; i < 6; i++ {
		s.Append(fillRec(i))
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
	for i := 0; i < 150; i++ {
		if err := s.Append(fillRec(i)); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := s.List("a", 0)
	if len(got) == 0 || got[0].ID != "chg" || got[0].Outcome != OutcomeAttempted || len(got[0].Diff) != 1 {
		t.Fatalf("in-flight attempted record lost: %s", ids(got))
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
	for i := 150; i < 300; i++ {
		s.Append(fillRec(i))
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
	if len(s.changes.pending) != 3 {
		t.Fatalf("pending = %d", len(s.changes.pending))
	}
	for _, id := range []string{"7", "8", "9"} {
		if _, ok := s.changes.pending[id]; !ok {
			t.Fatalf("newest pending %s evicted", id)
		}
	}
	s.Append(Record{ID: "9", Agent: "a", Outcome: OutcomeFailed})
	if _, ok := s.changes.pending["9"]; ok {
		t.Fatal("terminal record did not clear pending")
	}
}

func TestClosedStoreRefusesAppend(t *testing.T) {
	s, _ := Open(filepath.Join(t.TempDir(), "audit.jsonl"))
	s.Close()
	if err := s.Append(fillRec(0)); err == nil {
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
		// ~12 records per 2 KiB file: 400 records rotate ~30 times.
		for i := 0; i < 400; i++ {
			if err := s.Append(fillRec(i)); err != nil {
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

func TestRotationFailureKeepsAuditingAndBacksOff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	// A non-empty directory at path.1 makes rotation fail (remove/rename).
	if err := os.MkdirAll(filepath.Join(path+".1", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path, WithMaxBytes(600), WithMaxFiles(1))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < 10; i++ {
		if err := s.Append(fillRec(i)); err != nil {
			t.Fatalf("append %d after failed rotation: %v", i, err)
		}
	}
	if !s.changes.rotateRetryAt.After(time.Now()) {
		t.Fatal("failed rotation did not back off")
	}
	got, err := s.List("", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 10 {
		t.Fatalf("List after failed rotation = %s", ids(got))
	}
	// Obstruction removed and backoff over: rotation works again.
	if err := os.RemoveAll(path + ".1"); err != nil {
		t.Fatal(err)
	}
	s.changes.mu.Lock()
	s.changes.rotateRetryAt = time.Time{}
	s.changes.mu.Unlock()
	if err := s.Append(fillRec(10)); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(path + ".1"); err != nil || !st.Mode().IsRegular() {
		t.Fatalf("no rotation after recovery: %v", err)
	}
	if got, _ := s.List("", 0); len(got) != 11 {
		t.Fatalf("List after recovery = %s", ids(got))
	}
}

func TestOutcomeWriteFailureKeepsAttemptedPinned(t *testing.T) {
	s, _ := Open(filepath.Join(t.TempDir(), "audit.jsonl"))
	defer s.Close()
	s.Append(Record{ID: "chg", Agent: "a", Outcome: OutcomeAttempted})
	s.changes.mu.Lock()
	s.changes.f.Close() // the next write fails
	s.changes.mu.Unlock()
	if err := s.Append(Record{ID: "chg", Agent: "a", Outcome: OutcomeSucceeded}); err == nil {
		t.Fatal("write to closed handle should fail")
	}
	if _, ok := s.changes.pending["chg"]; !ok {
		t.Fatal("attempted record unpinned although its outcome was not written")
	}
}

func TestLargePendingDoesNotChurnHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	const maxBytes = 4096
	s, _ := Open(path, WithMaxBytes(maxBytes), WithMaxFiles(2))
	defer s.Close()
	big := []Change{{Path: []string{"k"}, Op: OpChanged, Old: strings.Repeat("o", 700), New: strings.Repeat("n", 700)}}
	for i := 0; i < 4; i++ {
		s.Append(Record{ID: fmt.Sprintf("chg%d", i), Time: time.Unix(int64(i), 0), Agent: "a", Outcome: OutcomeAttempted, Diff: big})
	}
	if s.changes.pendingBytes > maxBytes/4 && len(s.changes.pending) > 1 {
		t.Fatalf("pending not byte-capped: %d bytes in %d entries", s.changes.pendingBytes, len(s.changes.pending))
	}
	for i := 0; i < 100; i++ {
		if err := s.Append(fillRec(i)); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := s.List("", 0)
	denied := 0
	for _, r := range got {
		if r.Outcome == OutcomeSucceeded {
			denied++
		}
	}
	// ~3 files of 4 KiB minus one ~1.5 KiB carried record each, ~200 bytes
	// per denied record. Rotate-per-append churn would keep only a few.
	if denied < 25 {
		t.Fatalf("only %d denied records retained: rotation is churning", denied)
	}
}

func TestOversizedRecordIsWrittenAndBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, _ := Open(path, WithMaxBytes(300), WithMaxFiles(2))
	defer s.Close()
	for i := 0; i < 5; i++ {
		rec := fillRec(i)
		rec.Error = strings.Repeat("e", 1000)
		if err := s.Append(rec); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := s.List("", 0)
	if ids(got) != "d2:succeeded,d3:succeeded,d4:succeeded" {
		t.Fatalf("List = %s", ids(got))
	}
	if _, err := os.Stat(path + ".3"); err == nil {
		t.Fatal("more files than max_files kept")
	}
}

func TestListBudgetEndsInsideRotatedFile(t *testing.T) {
	oldScan, oldChunk := maxListScanBytes, listChunkBytes
	t.Cleanup(func() { maxListScanBytes, listChunkBytes = oldScan, oldChunk })
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, _ := Open(path, WithMaxBytes(1000), WithMaxFiles(3))
	defer s.Close()
	for i := 0; i < 40; i++ {
		s.Append(fillRec(i))
	}
	cur, _ := os.Stat(path)
	r1, _ := os.Stat(path + ".1")
	listChunkBytes = 37
	maxListScanBytes = cur.Size() + r1.Size()/2
	got, err := s.List("", 0)
	if err != nil {
		t.Fatal(err)
	}
	curLines, _ := os.ReadFile(path)
	n := strings.Count(string(curLines), "\n")
	if len(got) <= n || len(got) >= n+strings.Count(mustRead(t, path+".1"), "\n") {
		t.Fatalf("budget into .1 returned %d records (current has %d)", len(got), n)
	}
	for i, r := range got {
		if want := fmt.Sprintf("d%d", 40-len(got)+i); r.ID != want {
			t.Fatalf("record %d = %s, want %s (not a contiguous suffix)", i, r.ID, want)
		}
	}
	// Budget exactly the current file: nothing from .1.
	maxListScanBytes = cur.Size()
	if got, _ := s.List("", 0); len(got) != n {
		t.Fatalf("budget = current file returned %d records, want %d", len(got), n)
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestListSameFileAndMissingCurrent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	s, _ := Open(path)
	for i := 0; i < 5; i++ {
		s.Append(fillRec(i))
	}
	s.Close()
	// The same file visible under two names (as during a racing rotation)
	// is read once.
	if err := os.Link(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.List("", 0); len(got) != 5 {
		t.Fatalf("linked file: %s", ids(got))
	}
	// Current file missing (mid-rotation): rotated files are still listed.
	os.Remove(path)
	got, err := s.List("", 0)
	if err != nil || len(got) != 5 {
		t.Fatalf("missing current: %s %v", ids(got), err)
	}
	os.Remove(path + ".1")
	if got, err := s.List("", 0); err != nil || len(got) != 0 {
		t.Fatalf("no files: %v %v", got, err)
	}
}

func TestListLimitIgnoresCarriedCopies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	// Enough files that the original attempted record is still retained.
	s, _ := Open(path, WithMaxBytes(1024), WithMaxFiles(8))
	defer s.Close()
	s.Append(Record{ID: "chg", Time: time.Unix(1, 0), Agent: "a", Outcome: OutcomeAttempted})
	for i := 0; i < 20; i++ {
		s.Append(fillRec(i))
	}
	if !strings.Contains(mustRead(t, path), `"carried":true`) {
		t.Fatal("expected a carried copy in the current file")
	}
	got, _ := s.List("", 3)
	if ids(got) != "d17:succeeded,d18:succeeded,d19:succeeded" {
		t.Fatalf("List(limit 3) = %s", ids(got))
	}
	all, _ := s.List("", 0)
	if all[0].ID != "chg" || all[0].Carried {
		t.Fatalf("expected the original attempted record first: %+v", all[0])
	}
}
