package hub

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/google/uuid"
)

// Tests for the per-session PTY size frame cache (#834).

func sizeFrame(cols, rows int) []byte {
	return []byte(fmt.Sprintf(`3{"columns":%d,"rows":%d}`, cols, rows))
}

func newSizeFrameAgent() *ConnectedAgent {
	return NewConnectedAgent("a", nil, &RegisterParams{Name: "a"})
}

// assertEmpty fails if ch has a frame waiting.
func assertEmpty(t *testing.T, name string, ch <-chan []byte) {
	t.Helper()
	select {
	case got := <-ch:
		t.Fatalf("%s: unexpected frame %q", name, got)
	default:
	}
}

func cachedSizeFrame(a *ConnectedAgent, id uuid.UUID) ([]byte, bool) {
	a.terminalMu.Lock()
	defer a.terminalMu.Unlock()
	f, ok := a.sizeFrames[id]
	return f, ok
}

func TestSizeFrame_CachedWithoutRelayAndReplayedFirst(t *testing.T) {
	a := newSizeFrameAgent()
	id := uuid.New()
	frame := sizeFrame(120, 40)

	if a.DeliverTerminalFrame(id, frame) {
		t.Fatal("DeliverTerminalFrame returned true with no relay registered")
	}
	// The caller may reuse its buffer: the cache must hold a copy.
	frame[1] = 'X'

	ch, cleanup := a.RegisterTerminalRelay(id)
	defer cleanup()
	if !a.DeliverTerminalFrame(id, []byte("0output")) {
		t.Fatal("DeliverTerminalFrame returned false with a relay registered")
	}
	if got := recvOrFail(t, "relay", ch); !bytes.Equal(got, sizeFrame(120, 40)) {
		t.Fatalf("first frame = %q, want cached size frame", got)
	}
	if got := recvOrFail(t, "relay", ch); string(got) != "0output" {
		t.Fatalf("second frame = %q, want %q", got, "0output")
	}
}

func TestSizeFrame_JoiningRelayGetsLatestSize(t *testing.T) {
	a := newSizeFrameAgent()
	id := uuid.New()

	first, cleanupFirst := a.RegisterTerminalRelay(id)
	defer cleanupFirst()
	assertEmpty(t, "first relay (nothing cached yet)", first)

	a.DeliverTerminalFrame(id, sizeFrame(80, 24))
	a.DeliverTerminalFrame(id, []byte("0hello"))
	if got := recvOrFail(t, "first", first); !bytes.Equal(got, sizeFrame(80, 24)) {
		t.Fatalf("first relay got %q", got)
	}
	recvOrFail(t, "first", first)

	second, cleanupSecond := a.RegisterTerminalRelay(id)
	defer cleanupSecond()
	if got := recvOrFail(t, "second", second); !bytes.Equal(got, sizeFrame(80, 24)) {
		t.Fatalf("joining relay first frame = %q, want current size", got)
	}
	assertEmpty(t, "second", second)
}

func TestSizeFrame_NonSizeFramesNotCached(t *testing.T) {
	a := newSizeFrameAgent()
	id := uuid.New()

	for _, p := range [][]byte{[]byte("0output"), []byte("1title"), []byte("2{}"), {}} {
		a.DeliverTerminalFrame(id, p)
	}
	if _, ok := cachedSizeFrame(a, id); ok {
		t.Fatal("non-size frame was cached")
	}
	ch, cleanup := a.RegisterTerminalRelay(id)
	defer cleanup()
	assertEmpty(t, "relay", ch)
}

func TestSizeFrame_LatestWins(t *testing.T) {
	a := newSizeFrameAgent()
	id := uuid.New()

	a.DeliverTerminalFrame(id, sizeFrame(80, 24))
	a.DeliverTerminalFrame(id, sizeFrame(200, 50))

	ch, cleanup := a.RegisterTerminalRelay(id)
	defer cleanup()
	if got := recvOrFail(t, "relay", ch); !bytes.Equal(got, sizeFrame(200, 50)) {
		t.Fatalf("got %q, want latest size", got)
	}
	assertEmpty(t, "relay", ch)
}

func TestSizeFrame_ClearedByCloseTerminalChannels(t *testing.T) {
	a := newSizeFrameAgent()
	id1, id2 := uuid.New(), uuid.New()
	a.DeliverTerminalFrame(id1, sizeFrame(80, 24))
	a.DeliverTerminalFrame(id2, sizeFrame(100, 30))

	a.CloseTerminalChannels()

	for _, id := range []uuid.UUID{id1, id2} {
		if _, ok := cachedSizeFrame(a, id); ok {
			t.Fatalf("size frame for %s survived CloseTerminalChannels", id)
		}
		ch, cleanup := a.RegisterTerminalRelay(id)
		assertEmpty(t, "relay after disconnect", ch)
		cleanup()
	}

	// The cache keeps working after being cleared.
	a.DeliverTerminalFrame(id1, sizeFrame(90, 25))
	if f, ok := cachedSizeFrame(a, id1); !ok || !bytes.Equal(f, sizeFrame(90, 25)) {
		t.Fatalf("cache not repopulated after clear: %q, %v", f, ok)
	}
}

func TestSizeFrame_NotClearedByCloseTerminalChannel(t *testing.T) {
	a := newSizeFrameAgent()
	id := uuid.New()

	old, cleanupOld := a.RegisterTerminalRelay(id)
	defer cleanupOld()
	a.DeliverTerminalFrame(id, sizeFrame(132, 43))
	recvOrFail(t, "old", old)

	a.CloseTerminalChannel(id)
	if _, ok := <-old; ok {
		t.Fatal("old relay not closed")
	}

	ch, cleanup := a.RegisterTerminalRelay(id)
	defer cleanup()
	if got := recvOrFail(t, "new relay", ch); !bytes.Equal(got, sizeFrame(132, 43)) {
		t.Fatalf("got %q, want size frame kept across CloseTerminalChannel", got)
	}
}

func TestSizeFrame_CacheCapEnforced(t *testing.T) {
	a := newSizeFrameAgent()
	ids := make([]uuid.UUID, maxCachedSizeFrames+10)
	for i := range ids {
		ids[i] = uuid.New()
		a.DeliverTerminalFrame(ids[i], sizeFrame(80, 24))

		a.terminalMu.Lock()
		n := len(a.sizeFrames)
		a.terminalMu.Unlock()
		if n > maxCachedSizeFrames {
			t.Fatalf("cache holds %d entries, cap is %d", n, maxCachedSizeFrames)
		}
	}
	// The newest session is always cached despite the cache being full.
	last := ids[len(ids)-1]
	if _, ok := cachedSizeFrame(a, last); !ok {
		t.Fatal("newest size frame was not cached when the cache was full")
	}
	// Updating an already-cached session does not evict anything.
	a.terminalMu.Lock()
	before := len(a.sizeFrames)
	a.terminalMu.Unlock()
	a.DeliverTerminalFrame(last, sizeFrame(81, 25))
	a.terminalMu.Lock()
	after := len(a.sizeFrames)
	a.terminalMu.Unlock()
	if after != before {
		t.Fatalf("updating a cached session changed size %d -> %d", before, after)
	}
}

func TestSizeFrame_OversizedNotCachedButDelivered(t *testing.T) {
	a := newSizeFrameAgent()
	id := uuid.New()
	big := append([]byte{'3'}, bytes.Repeat([]byte("x"), maxSizeFrameBytes)...)

	a.DeliverTerminalFrame(id, big)
	if _, ok := cachedSizeFrame(a, id); ok {
		t.Fatal("oversized size frame was cached")
	}

	ch, cleanup := a.RegisterTerminalRelay(id)
	defer cleanup()
	assertEmpty(t, "relay", ch)
	if !a.DeliverTerminalFrame(id, big) {
		t.Fatal("oversized size frame not delivered to a registered relay")
	}
	if got := recvOrFail(t, "relay", ch); !bytes.Equal(got, big) {
		t.Fatal("oversized frame delivered with wrong content")
	}
	if _, ok := cachedSizeFrame(a, id); ok {
		t.Fatal("oversized size frame was cached on delivery")
	}
}

// A literal ConnectedAgent without sizeFrames (as older tests build) must not
// panic when a size frame arrives.
func TestSizeFrame_LazyMapInit(t *testing.T) {
	a := &ConnectedAgent{terminalChannels: make(map[uuid.UUID]relaySet)}
	id := uuid.New()
	a.DeliverTerminalFrame(id, sizeFrame(80, 24))
	ch, cleanup := a.RegisterTerminalRelay(id)
	defer cleanup()
	if got := recvOrFail(t, "relay", ch); !bytes.Equal(got, sizeFrame(80, 24)) {
		t.Fatalf("got %q", got)
	}
}

// When the cache is full, eviction prefers sessions with no registered relay,
// so a live session's size frame survives.
func TestSizeFrame_EvictionPrefersRelaylessSessions(t *testing.T) {
	a := newSizeFrameAgent()
	live := uuid.New()
	ch, cleanup := a.RegisterTerminalRelay(live)
	defer cleanup()
	a.DeliverTerminalFrame(live, sizeFrame(120, 40))
	recvOrFail(t, "live", ch)

	idle := make([]uuid.UUID, maxCachedSizeFrames-1)
	for i := range idle {
		idle[i] = uuid.New()
		a.DeliverTerminalFrame(idle[i], sizeFrame(80, 24))
	}

	// The cache is full. Each new session must evict a relay-less entry. An
	// arbitrary pick would hit the live entry in most runs over this many
	// inserts.
	for i := 0; i < maxCachedSizeFrames; i++ {
		a.DeliverTerminalFrame(uuid.New(), sizeFrame(80, 24))
		if _, ok := cachedSizeFrame(a, live); !ok {
			t.Fatalf("live session's size frame evicted after %d inserts", i+1)
		}
	}
	// The cache stayed at its cap, so relay-less entries made the room.
	stillCached := 0
	for _, id := range idle {
		if _, ok := cachedSizeFrame(a, id); ok {
			stillCached++
		}
	}
	if stillCached == len(idle) {
		t.Fatal("no relay-less entries were evicted")
	}
	a.terminalMu.Lock()
	n := len(a.sizeFrames)
	a.terminalMu.Unlock()
	if n != maxCachedSizeFrames {
		t.Fatalf("cache holds %d entries, want %d", n, maxCachedSizeFrames)
	}
}

// With every cached session holding a relay, eviction still makes room.
func TestSizeFrame_EvictionFallsBackWhenAllHaveRelays(t *testing.T) {
	a := newSizeFrameAgent()
	for i := 0; i < maxCachedSizeFrames; i++ {
		id := uuid.New()
		_, cleanup := a.RegisterTerminalRelay(id)
		defer cleanup()
		a.terminalMu.Lock()
		a.cacheSizeFrameLocked(id, sizeFrame(80, 24))
		a.terminalMu.Unlock()
	}
	newID := uuid.New()
	a.DeliverTerminalFrame(newID, sizeFrame(90, 30))
	if _, ok := cachedSizeFrame(a, newID); !ok {
		t.Fatal("new session not cached when every cached session has a relay")
	}
	a.terminalMu.Lock()
	n := len(a.sizeFrames)
	a.terminalMu.Unlock()
	if n != maxCachedSizeFrames {
		t.Fatalf("cache holds %d entries, want %d", n, maxCachedSizeFrames)
	}
}
