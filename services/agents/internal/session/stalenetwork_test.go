package session

import (
	"testing"
	"time"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
)

// setStaleNetworkPlatform swaps StaleNetworkPlatform for the test.
func setStaleNetworkPlatform(t *testing.T, affected bool) {
	t.Helper()
	orig := StaleNetworkPlatform
	t.Cleanup(func() { StaleNetworkPlatform = orig })
	StaleNetworkPlatform = func() bool { return affected }
}

func TestNewManager_RecordsStartTime(t *testing.T) {
	before := time.Now()
	m := NewManager(NewStore(), nil, nil, nil, map[string]config.Profile{}, 0)
	after := time.Now()
	if m.startedAt.Before(before) || m.startedAt.After(after) {
		t.Errorf("startedAt = %v, want between %v and %v", m.startedAt, before, after)
	}
}

func TestManager_StaleNetwork(t *testing.T) {
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	before := start.Add(-time.Hour)
	after := start.Add(time.Hour)

	for _, tt := range []struct {
		name     string
		platform bool
		state    SessionState
		created  time.Time
		want     bool
	}{
		{"darwin running predates start", true, StateRunning, before, true},
		{"darwin running created after start", true, StateRunning, after, false},
		{"darwin running created at start", true, StateRunning, start, false},
		{"darwin stopped predates start", true, StateStopped, before, false},
		{"darwin error predates start", true, StateError, before, false},
		{"darwin creating predates start", true, StateCreating, before, false},
		{"linux running predates start", false, StateRunning, before, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setStaleNetworkPlatform(t, tt.platform)
			m := &Manager{store: NewStore(), startedAt: start}
			s := &Session{ID: "s1", State: tt.state, CreatedAt: tt.created}
			if got := m.StaleNetwork(s); got != tt.want {
				t.Errorf("StaleNetwork() = %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("nil session", func(t *testing.T) {
		setStaleNetworkPlatform(t, true)
		m := &Manager{store: NewStore(), startedAt: start}
		if m.StaleNetwork(nil) {
			t.Error("StaleNetwork(nil) = true, want false")
		}
	})
}

func TestManager_StaleNetworkSessions(t *testing.T) {
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	newMgr := func() *Manager {
		store := NewStore()
		store.Add(&Session{ID: "old-running", Name: "old", State: StateRunning, CreatedAt: start.Add(-time.Hour)})
		store.Add(&Session{ID: "new-running", Name: "new", State: StateRunning, CreatedAt: start.Add(time.Hour)})
		store.Add(&Session{ID: "old-stopped", Name: "stopped", State: StateStopped, CreatedAt: start.Add(-time.Hour)})
		return &Manager{store: store, startedAt: start}
	}

	t.Run("darwin", func(t *testing.T) {
		setStaleNetworkPlatform(t, true)
		got := newMgr().StaleNetworkSessions()
		if len(got) != 1 || got[0].ID != "old-running" {
			ids := make([]string, len(got))
			for i, s := range got {
				ids[i] = s.ID
			}
			t.Errorf("StaleNetworkSessions() = %v, want [old-running]", ids)
		}
	})

	t.Run("linux", func(t *testing.T) {
		setStaleNetworkPlatform(t, false)
		if got := newMgr().StaleNetworkSessions(); len(got) != 0 {
			t.Errorf("StaleNetworkSessions() on linux returned %d sessions, want 0", len(got))
		}
	})
}
