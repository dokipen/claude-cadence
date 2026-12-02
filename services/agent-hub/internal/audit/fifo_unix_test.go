//go:build unix

package audit

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO planted in a rotated slot of either log must not block Open (which
// scans the change log) or List.
func TestFIFOInRotatedSlotDoesNotBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	for _, p := range []string{path + ".1", path + DeniedSuffix + ".1"} {
		if err := syscall.Mkfifo(p, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() {
		s, err := Open(path)
		if err != nil {
			done <- err
			return
		}
		defer s.Close()
		if err := s.Append(fillRec(0)); err != nil {
			done <- err
			return
		}
		got, err := s.List("", 0)
		if err == nil && ids(got) != "d0:succeeded" {
			t.Errorf("List = %s", ids(got))
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Open or List blocked on a FIFO")
	}
}
