package hub

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestTouchIfOnline(t *testing.T) {
	a := NewConnectedAgent("a", nil, &RegisterParams{Name: "a"})
	past := time.Now().Add(-time.Hour)

	a.mu.Lock()
	a.lastSeen = past
	a.mu.Unlock()
	a.TouchIfOnline()
	if !a.LastSeen().After(past) {
		t.Fatalf("online agent: LastSeen not refreshed")
	}

	a.SetStatus(StatusOffline)
	a.mu.Lock()
	a.lastSeen = past
	a.mu.Unlock()
	a.TouchIfOnline()
	if !a.LastSeen().Equal(past) {
		t.Fatalf("offline agent: LastSeen refreshed to %v", a.LastSeen())
	}
}

func TestRegisterTerminalRelay_StaleCleanupDoesNotClobberLiveRegistration(t *testing.T) {
	sessionUUID := uuid.MustParse("12345678-1234-1234-1234-123456789abc")

	a := &ConnectedAgent{
		terminalChannels: make(map[uuid.UUID]relaySet),
	}

	// First registration (a browser that leaves).
	_, cleanup1 := a.RegisterTerminalRelay(sessionUUID)

	// Second registration for the same session (another browser).
	ch2, cleanup2 := a.RegisterTerminalRelay(sessionUUID)

	// Stale cleanup must not remove the live channel.
	cleanup1()

	// DeliverTerminalFrame must succeed and ch2 must receive the payload.
	payload := []byte("live terminal payload")
	if ok := a.DeliverTerminalFrame(sessionUUID, payload); !ok {
		t.Fatal("DeliverTerminalFrame returned false after stale cleanup: live channel was clobbered")
	}

	select {
	case got, ok := <-ch2:
		if !ok {
			t.Fatal("ch2 closed unexpectedly after stale cleanup")
		}
		if string(got) != string(payload) {
			t.Fatalf("ch2 payload mismatch: got %q, want %q", got, payload)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("timed out waiting for payload on ch2")
	}

	// cleanup2 must remove the map entry: subsequent delivery must fail.
	cleanup2()

	if ok := a.DeliverTerminalFrame(sessionUUID, payload); ok {
		t.Fatal("DeliverTerminalFrame returned true after cleanup2(): channel should be gone")
	}
}

// TestTerminalRelayCloseIsIdempotent verifies that a relay torn down by the
// hub (CloseTerminalChannels on disconnect, or CloseTerminalChannel on a
// relay-end frame) can still be cleaned up by its owner without a
// double-close panic, and vice versa.
func TestTerminalRelayCloseIsIdempotent(t *testing.T) {
	a := &ConnectedAgent{
		Name:             "test",
		terminalChannels: make(map[uuid.UUID]relaySet),
	}

	sessA := uuid.New()
	chA, cleanupA := a.RegisterTerminalRelay(sessA)
	a.CloseTerminalChannels()
	if _, open := <-chA; open {
		t.Fatal("expected chA closed after CloseTerminalChannels")
	}
	cleanupA() // must not panic
	cleanupA() // still must not panic

	sessB := uuid.New()
	chB, cleanupB := a.RegisterTerminalRelay(sessB)
	cleanupB()
	a.CloseTerminalChannel(sessB) // already removed; no-op
	a.CloseTerminalChannels()     // must not panic
	if _, open := <-chB; open {
		t.Fatal("expected chB closed after cleanupB")
	}

	sessC := uuid.New()
	chC, cleanupC := a.RegisterTerminalRelay(sessC)
	a.CloseTerminalChannel(sessC)
	cleanupC() // must not panic
	if _, open := <-chC; open {
		t.Fatal("expected chC closed after CloseTerminalChannel")
	}
}

// TestDeliverTerminalFrame_NoRaceWithClose hammers DeliverTerminalFrame from
// one goroutine while another goroutine concurrently registers, cleans up,
// and bulk-closes relays for the same session. Sends and closes are
// serialized by terminalMu, so this must never panic with
// "send on closed channel". Run under -race.
func TestDeliverTerminalFrame_NoRaceWithClose(t *testing.T) {
	sessionUUID := uuid.New()
	a := &ConnectedAgent{
		terminalChannels: make(map[uuid.UUID]relaySet),
	}

	const iterations = 2000
	payload := []byte("frame")

	var wg sync.WaitGroup
	wg.Add(2)

	// Sender: deliver frames as fast as possible.
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			a.DeliverTerminalFrame(sessionUUID, payload)
		}
	}()

	// Closer: churn registrations and closes for the same session, cycling
	// through every close path (cleanup, CloseTerminalChannel,
	// CloseTerminalChannels).
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			ch, cleanup := a.RegisterTerminalRelay(sessionUUID)
			switch i % 3 {
			case 0:
				cleanup()
			case 1:
				a.CloseTerminalChannel(sessionUUID)
				cleanup()
			case 2:
				a.CloseTerminalChannels()
				cleanup()
			}
			// Drain so a closed, non-empty channel is observed as closed.
			for range ch {
			}
		}
	}()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out: goroutines did not finish (deadlock?)")
	}

	a.terminalMu.Lock()
	n := len(a.terminalChannels)
	a.terminalMu.Unlock()
	if n != 0 {
		t.Errorf("expected no relays left registered, got %d", n)
	}
}

// recvOrFail reads one frame from ch, failing if none arrives or ch closed.
func recvOrFail(t *testing.T, name string, ch <-chan []byte) []byte {
	t.Helper()
	select {
	case got, ok := <-ch:
		if !ok {
			t.Fatalf("%s: channel closed", name)
		}
		return got
	case <-time.After(time.Second):
		t.Fatalf("%s: no frame delivered", name)
	}
	return nil
}

// TestDeliverTerminalFrame_FansOutToEveryBrowser covers #806 on the hub: every
// browser open on a session receives each frame, and one browser leaving
// (the watcher's 3 s peek) leaves the others streaming.
func TestDeliverTerminalFrame_FansOutToEveryBrowser(t *testing.T) {
	sessionUUID := uuid.New()
	a := &ConnectedAgent{terminalChannels: make(map[uuid.UUID]relaySet)}

	viewer, cleanupViewer := a.RegisterTerminalRelay(sessionUUID)
	defer cleanupViewer()
	peek, cleanupPeek := a.RegisterTerminalRelay(sessionUUID)

	if !a.DeliverTerminalFrame(sessionUUID, []byte("both")) {
		t.Fatal("DeliverTerminalFrame returned false with two browsers registered")
	}
	if got := recvOrFail(t, "viewer", viewer); string(got) != "both" {
		t.Errorf("viewer got %q, want %q", got, "both")
	}
	if got := recvOrFail(t, "peek", peek); string(got) != "both" {
		t.Errorf("peek got %q, want %q", got, "both")
	}

	cleanupPeek()
	if _, ok := <-peek; ok {
		t.Error("peek channel not closed by its cleanup")
	}

	if !a.DeliverTerminalFrame(sessionUUID, []byte("after")) {
		t.Fatal("DeliverTerminalFrame returned false after the peek left: the viewer was dropped")
	}
	if got := recvOrFail(t, "viewer", viewer); string(got) != "after" {
		t.Errorf("viewer got %q after peek left, want %q", got, "after")
	}

	cleanupViewer()
	a.terminalMu.Lock()
	n := len(a.terminalChannels)
	a.terminalMu.Unlock()
	if n != 0 {
		t.Errorf("session still registered after its last browser left (%d entries)", n)
	}
	if a.DeliverTerminalFrame(sessionUUID, []byte("nobody")) {
		t.Error("DeliverTerminalFrame returned true with no browser registered")
	}
}

// TestDeliverTerminalFrame_FullBrowserDoesNotStarveOthers checks that a
// browser whose buffer is full loses frames on its own while the others
// still receive them.
func TestDeliverTerminalFrame_FullBrowserDoesNotStarveOthers(t *testing.T) {
	sessionUUID := uuid.New()
	a := &ConnectedAgent{terminalChannels: make(map[uuid.UUID]relaySet)}

	stuck, cleanupStuck := a.RegisterTerminalRelay(sessionUUID)
	defer cleanupStuck()
	live, cleanupLive := a.RegisterTerminalRelay(sessionUUID)
	defer cleanupLive()

	// Fill both buffers, then drain only the live browser.
	for i := 0; i < terminalChannelBufSize; i++ {
		a.DeliverTerminalFrame(sessionUUID, []byte("fill"))
	}
	for i := 0; i < terminalChannelBufSize; i++ {
		recvOrFail(t, "live (draining)", live)
	}

	if !a.DeliverTerminalFrame(sessionUUID, []byte("next")) {
		t.Fatal("DeliverTerminalFrame returned false although one browser had room")
	}
	if got := recvOrFail(t, "live", live); string(got) != "next" {
		t.Errorf("live browser got %q, want %q", got, "next")
	}
	if len(stuck) != terminalChannelBufSize {
		t.Errorf("stuck browser holds %d frames, want its full buffer of %d", len(stuck), terminalChannelBufSize)
	}
}

// TestCloseTerminalChannel_ClosesEveryBrowser checks that the relay-end path
// (session exited) closes every browser open on the session.
func TestCloseTerminalChannel_ClosesEveryBrowser(t *testing.T) {
	sessionUUID := uuid.New()
	a := &ConnectedAgent{terminalChannels: make(map[uuid.UUID]relaySet)}

	ch1, cleanup1 := a.RegisterTerminalRelay(sessionUUID)
	defer cleanup1()
	ch2, cleanup2 := a.RegisterTerminalRelay(sessionUUID)
	defer cleanup2()

	a.CloseTerminalChannel(sessionUUID)
	for name, ch := range map[string]<-chan []byte{"first": ch1, "second": ch2} {
		if _, ok := <-ch; ok {
			t.Errorf("%s browser's channel still open after CloseTerminalChannel", name)
		}
	}
	// The owners' cleanups run afterwards and must not panic.
	cleanup1()
	cleanup2()
}

// TestCloseTerminalChannels_ClosesEveryBrowserOfEverySession checks the
// agent-disconnect path closes every browser on every session.
func TestCloseTerminalChannels_ClosesEveryBrowserOfEverySession(t *testing.T) {
	a := &ConnectedAgent{terminalChannels: make(map[uuid.UUID]relaySet)}
	var chans []<-chan []byte
	var cleanups []func()
	for _, s := range []uuid.UUID{uuid.New(), uuid.New()} {
		for i := 0; i < 2; i++ {
			ch, cleanup := a.RegisterTerminalRelay(s)
			chans = append(chans, ch)
			cleanups = append(cleanups, cleanup)
		}
	}

	a.CloseTerminalChannels()
	for i, ch := range chans {
		if _, ok := <-ch; ok {
			t.Errorf("browser %d's channel still open after CloseTerminalChannels", i)
		}
	}
	for _, cleanup := range cleanups {
		cleanup() // must not panic after the bulk close
	}
	if n := len(a.terminalChannels); n != 0 {
		t.Errorf("sessions left registered: %d", n)
	}
}

// TestHasTerminalRelay checks the flag the proxy sends agentd as join.
func TestHasTerminalRelay(t *testing.T) {
	s := uuid.New()
	a := &ConnectedAgent{terminalChannels: make(map[uuid.UUID]relaySet)}
	if a.HasTerminalRelay(s) {
		t.Fatal("HasTerminalRelay true with no browser")
	}
	_, c1 := a.RegisterTerminalRelay(s)
	_, c2 := a.RegisterTerminalRelay(s)
	if !a.HasTerminalRelay(s) || a.TerminalRelayCount(s) != 2 {
		t.Fatalf("want 2 browsers, have %d", a.TerminalRelayCount(s))
	}
	c1()
	if !a.HasTerminalRelay(s) {
		t.Fatal("HasTerminalRelay false with one browser left")
	}
	c2()
	if a.HasTerminalRelay(s) {
		t.Fatal("HasTerminalRelay true after every browser left")
	}
}
