package session

import (
	"reflect"
	"testing"
)

func TestLiveSessions(t *testing.T) {
	in := []*Session{
		{ID: "a", Name: "one", State: StateRunning},
		{ID: "b", State: StateCreating},
		{ID: "c", Name: "gone", State: StateStopped},
		{ID: "d", State: StateError},
		{ID: "e", Name: "held", State: StateRunning, HolderSocket: "/s/e.sock", HolderPID: 42},
		{ID: "f", State: StateCreating, HolderSocket: "/s/f.sock"},
		{ID: "g", Name: "held-gone", State: StateStopped, HolderSocket: "/s/g.sock"},
		nil,
	}
	detached, terminated := LiveSessions(in)
	if want := []string{"held (e)", "f"}; !reflect.DeepEqual(detached, want) {
		t.Fatalf("detached: got %v, want %v", detached, want)
	}
	if want := []string{"one (a)", "b"}; !reflect.DeepEqual(terminated, want) {
		t.Fatalf("terminated: got %v, want %v", terminated, want)
	}
	if d, tm := LiveSessions(nil); len(d) != 0 || len(tm) != 0 {
		t.Fatalf("expected none, got %v %v", d, tm)
	}
}
