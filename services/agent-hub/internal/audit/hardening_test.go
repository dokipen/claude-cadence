package audit

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// A rotation retried after a partly done shift fills the gap that shift
// left, instead of shifting again over files that were already moved.
func TestRotationFillsGapLeftByPartialShift(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := Open(path, WithMaxBytes(300), WithMaxFiles(4))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		if err := s.Append(fillRec(i)); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	for i := 1; i <= 4; i++ {
		if mustRead(t, fmt.Sprintf("%s.%d", path, i)) == "" {
			t.Fatalf("setup: .%d empty", i)
		}
	}
	// What a failed 1->2 rename leaves behind: 3->4 and 2->3 done, .2 free.
	if err := os.Rename(path+".3", path+".4"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".2", path+".3"); err != nil {
		t.Fatal(err)
	}
	a, b, c := mustRead(t, path+".1"), mustRead(t, path+".3"), mustRead(t, path+".4")

	s, err = Open(path, WithMaxBytes(300), WithMaxFiles(4))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 12; i < 20; i++ {
		if _, err := os.Stat(path + ".2"); err == nil {
			break
		}
		if err := s.Append(fillRec(i)); err != nil {
			t.Fatal(err)
		}
	}
	if mustRead(t, path+".2") != a || mustRead(t, path+".3") != b || mustRead(t, path+".4") != c {
		t.Fatal("retried rotation shifted kept files instead of filling the gap")
	}
}

// An attempted record that survives only in a rotated file (no longer
// carried) still gets its unknown outcome at Open; one whose outcome was
// written in a newer file does not.
func TestOpenResolvesInterruptedChangeInRotatedFile(t *testing.T) {
	old := maxPending
	maxPending = 1 // B's attempted record evicts A's from the carried set
	t.Cleanup(func() { maxPending = old })
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := Open(path, WithMaxBytes(400), WithMaxFiles(4))
	if err != nil {
		t.Fatal(err)
	}
	att := func(id string, sec int64) Record {
		return Record{ID: id, Time: time.Unix(sec, 0).UTC(), Principal: "alice", Agent: "a", Action: ActionWrite, Outcome: OutcomeAttempted}
	}
	for _, r := range []Record{att("A", 1), att("C", 2), att("B", 3)} {
		if err := s.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 8 && strings.Contains(mustRead(t, path), `"id":"A"`); i++ {
		if err := s.Append(fillRec(i)); err != nil {
			t.Fatal(err)
		}
	}
	done := att("C", 100)
	done.Outcome = OutcomeSucceeded
	if err := s.Append(done); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if strings.Contains(mustRead(t, path), `"id":"A"`) || strings.Contains(mustRead(t, path), `"id":"C","time":"1970-01-01T00:00:02Z"`) {
		t.Fatal("setup: A and C's attempted record must be only in rotated files")
	}

	for round := 0; round < 2; round++ {
		s, err := Open(path, WithMaxBytes(400), WithMaxFiles(4))
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.List("", 0)
		s.Close()
		if err != nil {
			t.Fatal(err)
		}
		unknown := map[string]int{}
		for _, r := range got {
			if r.Outcome == OutcomeUnknown {
				unknown[r.ID]++
			}
		}
		if unknown["A"] != 1 || unknown["B"] != 1 || unknown["C"] != 0 {
			t.Fatalf("round %d: unknown outcomes %v in %s", round, unknown, ids(got))
		}
	}
}

// A torn last line (a crash mid-write) is terminated at Open, so the unknown
// outcome written then does not land on it and become unreadable.
func TestOpenTerminatesTornLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(Record{ID: "cut", Agent: "a", Outcome: OutcomeAttempted}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"id":"cut","outcome":"succ`) // the outcome write was cut short
	f.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.List("", 0)
	if err != nil {
		t.Fatal(err)
	}
	if ids(got) != "cut:attempted,cut:unknown" {
		t.Fatalf("List = %s", ids(got))
	}
}

func TestOpenRefusesSymlinkedCurrentFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	target := filepath.Join(dir, "elsewhere")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path+DeniedSuffix); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(path); err == nil {
		s.Close()
		t.Fatal("Open followed a symlinked denied log")
	}
	st, err := os.Stat(target)
	if err != nil || st.Mode().Perm() != 0o644 || st.Size() != 4 {
		t.Fatalf("symlink target touched: %v %v", err, st)
	}

	// A symlinked rotated file is not chmodded through.
	os.Remove(path + DeniedSuffix)
	if err := os.Symlink(target, path+".1"); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if st, err := os.Stat(target); err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("chmod followed a symlinked rotated file: %v %v", err, st)
	}
}

// Pruning finds files beyond max_files across gaps in the numbering, in both
// logs, and leaves names the hub cannot have written alone: non-canonical
// numbers, date suffixes, numbers above MaxMaxFiles. With rotation disabled
// nothing is pruned.
func TestPruneGapsDeniedLogAndDisabledRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	names := []string{".1", ".6", ".100", ".101", ".007", ".20260101", ".notes", ".3x", DeniedSuffix + ".2", DeniedSuffix + ".9"}
	for _, n := range names {
		if err := os.WriteFile(path+n, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Open(path, WithMaxBytes(1024), WithMaxFiles(2))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	for n, want := range map[string]bool{".1": true, ".6": false, ".100": false, ".101": true, ".007": true,
		".20260101": true, ".notes": true, ".3x": true, DeniedSuffix + ".2": true, DeniedSuffix + ".9": false} {
		if _, err := os.Stat(path + n); (err == nil) != want {
			t.Errorf("%s: exists=%v, want %v", n, err == nil, want)
		}
	}

	stray := filepath.Join(dir, "norot.jsonl.5")
	if err := os.WriteFile(stray, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err = Open(filepath.Join(dir, "norot.jsonl"), WithMaxBytes(0), WithMaxFiles(0))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := os.Stat(stray); err != nil {
		t.Fatal("pruned with rotation disabled")
	}
}

func TestOpenCreatesNestedDirAndBothLogs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	path := filepath.Join(dir, "audit.jsonl")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("dir: %v %v", err, st)
	}
	for _, p := range []string{path, path + DeniedSuffix} {
		if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", p, err, st)
		}
	}
}

// While its rotation is failing, the denied log stops growing at twice its
// cap; the drop count is reset once rotation works again.
func TestDeniedLogStopsGrowingWhileRotationFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	// A non-empty directory at .denied.1 makes the denied log's rotation fail.
	if err := os.MkdirAll(filepath.Join(path+DeniedSuffix+".1", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path, WithMaxBytes(1024), WithMaxFiles(1))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < 100; i++ {
		if err := s.Append(deniedRec(i)); err != nil {
			t.Fatal(err)
		}
	}
	st, err := os.Stat(path + DeniedSuffix)
	if err != nil || st.Size() > hardCapFactor*1024 {
		t.Fatalf("denied log grew past its hard cap: %v %d", err, st.Size())
	}
	if s.denied.dropped == 0 {
		t.Fatal("no denied records counted as dropped")
	}
	// Change records are never dropped, and stay in their own log.
	if err := s.Append(fillRec(0)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mustRead(t, path), `"id":"d0"`) {
		t.Fatal("change record dropped")
	}
	if err := os.RemoveAll(path + DeniedSuffix + ".1"); err != nil {
		t.Fatal(err)
	}
	s.denied.mu.Lock()
	s.denied.rotateRetryAt = time.Time{}
	s.denied.mu.Unlock()
	if err := s.Append(deniedRec(100)); err != nil {
		t.Fatal(err)
	}
	if s.denied.dropped != 0 {
		t.Fatal("drop count not reset after rotation recovered")
	}
	if got, _ := s.List("", 1); ids(got) != "x100:denied" {
		t.Fatalf("newest denied record = %s", ids(got))
	}
}

// Caller-controlled fields of a denied record are scrubbed like the rest.
func TestDeniedRecordFieldsAreRedacted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rec := deniedRec(0)
	rec.Agent = "a --token ghp_abcdefghijklmnopqrstuvwxyz0123"
	if err := s.Append(rec); err != nil {
		t.Fatal(err)
	}
	// A secret straddling the cap is redacted before the cap cuts it.
	rec = deniedRec(1)
	rec.Agent = strings.Repeat("n", maxDeniedFieldBytes-20) + " --token ghp_abcdefghijklmnopqrstuvwxyz0123"
	rec.RemoteAddr = strings.Repeat("r", 1000)
	if err := s.Append(rec); err != nil {
		t.Fatal(err)
	}
	data := mustRead(t, path+DeniedSuffix)
	if strings.Contains(data, "ghp_abc") || strings.Contains(data, "abcdefghij") {
		t.Fatal("secret in denied agent field reached the log")
	}
	got, err := s.List("", 0)
	if err != nil || len(got) != 2 || len(got[1].Agent) > maxDeniedFieldBytes || len(got[1].RemoteAddr) != maxDeniedFieldBytes {
		t.Fatalf("denied fields not capped: %v %+v", err, got)
	}
}

func TestOpenRejectsTooManyMaxFiles(t *testing.T) {
	if s, err := Open(filepath.Join(t.TempDir(), "audit.jsonl"), WithMaxFiles(MaxMaxFiles+1)); err == nil {
		s.Close()
		t.Fatal("max files above MaxMaxFiles accepted")
	}
}

// List merges both logs while each rotates under concurrent appends.
func TestConcurrentMixedAppendListDuringRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := Open(path, WithMaxBytes(1024), WithMaxFiles(2))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var writers, readers sync.WaitGroup
	stop := make(chan struct{})
	for _, mk := range []func(int) Record{fillRec, deniedRec} {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := 0; i < 150; i++ {
				if err := s.Append(mk(i)); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for r := 0; r < 3; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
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
	writers.Wait()
	close(stop)
	readers.Wait()
	for _, p := range []string{path + ".1", path + DeniedSuffix + ".1"} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("setup: %s did not rotate", filepath.Base(p))
		}
	}
}
