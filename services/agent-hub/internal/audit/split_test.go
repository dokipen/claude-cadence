package audit

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A flood of denied records rotates only the denied log: completed change
// records are never evicted by it.
func TestDeniedFloodDoesNotEvictChangeHistory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	s, err := Open(path, WithMaxBytes(1024), WithMaxFiles(1))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	chg := Record{ID: "chg", Time: time.Unix(10, 0).UTC(), Principal: "alice", Agent: "a", Action: ActionWrite,
		Outcome: OutcomeSucceeded, Diff: []Change{{Path: []string{"log", "level"}, Op: OpChanged, Old: "info", New: "debug"}}}
	if err := s.Append(chg); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if err := s.Append(deniedRec(i)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.List("a", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) < 2 || got[0].ID != "chg" || len(got[0].Diff) != 1 {
		t.Fatalf("change record evicted by denied flood: %s", ids(got))
	}
	if got[len(got)-1].ID != "x199" {
		t.Fatalf("newest denied record missing: %s", ids(got))
	}
	// The change log holds only the change; the denied log rotated and is
	// capped, all files 0600.
	if data := mustRead(t, path); strings.Count(data, "\n") != 1 {
		t.Fatalf("change log = %q", data)
	}
	if _, err := os.Stat(path + ".1"); err == nil {
		t.Fatal("change log rotated by denied records")
	}
	for _, p := range []string{path, path + DeniedSuffix, path + DeniedSuffix + ".1"} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 || st.Size() > 1024 {
			t.Errorf("%s: mode %v size %d", filepath.Base(p), st.Mode().Perm(), st.Size())
		}
	}
	if _, err := os.Stat(path + DeniedSuffix + ".2"); err == nil {
		t.Fatal("denied log kept more than max_files")
	}
}

func TestListMergesLogsInTimeOrderWithLimit(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Interleave by time: change records at even seconds, denied at odd.
	for i := 0; i < 6; i++ {
		rec := Record{ID: fmt.Sprintf("c%d", i), Time: time.Unix(int64(i), 0), Agent: "a", Outcome: OutcomeSucceeded}
		if i%2 == 1 {
			rec.ID, rec.Outcome = fmt.Sprintf("x%d", i), OutcomeDenied
		}
		if err := s.Append(rec); err != nil {
			t.Fatal(err)
		}
	}
	// Equal times: change records first, then denied (stable merge).
	for _, rec := range []Record{{ID: "x7", Outcome: OutcomeDenied}, {ID: "c7", Outcome: OutcomeSucceeded}} {
		rec.Time, rec.Agent = time.Unix(7, 0), "a"
		if err := s.Append(rec); err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.List("", 0)
	if err != nil {
		t.Fatal(err)
	}
	if ids(all) != "c0:succeeded,x1:denied,c2:succeeded,x3:denied,c4:succeeded,x5:denied,c7:succeeded,x7:denied" {
		t.Fatalf("List = %s", ids(all))
	}
	got, err := s.List("a", 3)
	if err != nil {
		t.Fatal(err)
	}
	if ids(got) != "x5:denied,c7:succeeded,x7:denied" {
		t.Fatalf("List(limit 3) = %s", ids(got))
	}
}

// An attempted record left without an outcome by a hub restart gets exactly
// one unknown outcome when the store is reopened.
func TestOpenResolvesInterruptedChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, _ := Open(path)
	s.Append(Record{ID: "done", Time: time.Unix(1, 0), Principal: "alice", Agent: "a", Action: ActionWrite, Outcome: OutcomeAttempted})
	s.Append(Record{ID: "done", Time: time.Unix(2, 0), Principal: "alice", Agent: "a", Action: ActionWrite, Outcome: OutcomeSucceeded})
	s.Append(Record{ID: "cut", Time: time.Unix(3, 0), Principal: "bob", Agent: "b", Action: ActionRevert, Outcome: OutcomeAttempted, Forced: true})
	s.Close()

	for round := 0; round < 2; round++ {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := s.List("", 0)
		s.Close()
		var outcomes []string
		var unknown Record
		for _, r := range got {
			if r.ID == "cut" {
				outcomes = append(outcomes, r.Outcome)
				if r.Outcome == OutcomeUnknown {
					unknown = r
				}
			}
			if r.ID == "done" && r.Outcome == OutcomeUnknown {
				t.Fatal("completed change given an unknown outcome")
			}
		}
		if strings.Join(outcomes, ",") != "attempted,unknown" {
			t.Fatalf("round %d: cut outcomes = %v", round, outcomes)
		}
		if unknown.Error != interruptedError || unknown.Principal != "bob" || unknown.Agent != "b" ||
			unknown.Action != ActionRevert || !unknown.Forced {
			t.Fatalf("unknown record = %+v", unknown)
		}
	}
}

func TestOpenPrunesFilesBeyondMaxFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	s, _ := Open(path, WithMaxBytes(300), WithMaxFiles(4))
	for i := 0; i < 20; i++ {
		s.Append(fillRec(i))
	}
	s.Close()
	for i := 1; i <= 4; i++ {
		if _, err := os.Stat(path + "." + string(rune('0'+i))); err != nil {
			t.Fatalf("setup: .%d missing", i)
		}
	}
	// A symlink beyond max_files is left alone and not followed.
	target := filepath.Join(dir, "keep.txt")
	os.WriteFile(target, []byte("keep"), 0o600)
	os.Remove(path + ".4")
	if err := os.Symlink(target, path+".4"); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path, WithMaxBytes(300), WithMaxFiles(2))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := os.Stat(path + ".3"); err == nil {
		t.Fatal(".3 beyond max_files not removed")
	}
	for _, p := range []string{path + ".1", path + ".2"} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s within max_files removed", p)
		}
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "keep" {
		t.Fatal("symlink target touched")
	}
}

// A rotation that fails part-way never deletes a file that should be kept:
// there is no separate remove step, only renames.
func TestFailedShiftKeepsHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, _ := Open(path, WithMaxBytes(300), WithMaxFiles(3))
	defer s.Close()
	for i := 0; i < 10; i++ { // ~2 records per file: current, .1, .2, .3
		s.Append(fillRec(i))
	}
	three := mustRead(t, path+".3")
	one := mustRead(t, path+".1")
	if three == "" || one == "" {
		t.Fatal("setup: .1 and .3 must hold records")
	}
	// A non-empty directory squats on .2: shifting it onto .3 fails. A
	// remove-oldest-first rotation would already have deleted .3 by then.
	os.Remove(path + ".2")
	if err := os.MkdirAll(filepath.Join(path+".2", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 10; i < 13; i++ { // enough to force a rotation attempt
		if err := s.Append(fillRec(i)); err != nil {
			t.Fatal(err)
		}
	}
	if mustRead(t, path+".3") != three || mustRead(t, path+".1") != one {
		t.Fatal("history changed by a failed rotation")
	}
	after, _ := s.List("", 0)
	have := map[string]bool{}
	for _, r := range after {
		have[r.ID] = true
	}
	if !have["d12"] || s.changes.rotateRetryAt.IsZero() {
		t.Fatalf("new record not written after failed rotation: %s", ids(after))
	}
}
