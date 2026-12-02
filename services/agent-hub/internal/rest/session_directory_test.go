package rest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
)

// mutableAgent serves listSessions from a session list that tests can change,
// counts listSessions calls and acks sendInput.
type mutableAgent struct {
	mu       sync.Mutex
	sessions []wireSession
	lists    atomic.Int32
	delay    time.Duration
}

func (m *mutableAgent) set(sessions []wireSession) {
	m.mu.Lock()
	m.sessions = sessions
	m.mu.Unlock()
}

func (m *mutableAgent) handler() fakeAgentHandler {
	return func(method string, _ json.RawMessage) (any, *hub.RPCError) {
		switch method {
		case "listSessions":
			m.lists.Add(1)
			if m.delay > 0 {
				time.Sleep(m.delay)
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			return map[string]any{"sessions": m.sessions}, nil
		case "sendInput":
			return map[string]bool{"ok": true}, nil
		}
		return nil, &hub.RPCError{Code: hub.RPCErrInternal, Message: "unexpected method " + method}
	}
}

func directoryMux(h *hub.Hub, dir *sessionDirectory) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/agent-sessions", handleListAgentSessions(dir))
	mux.HandleFunc("POST /api/v1/sessions/{id}/messages", handleSendAgentMessage(h, dir, generousLimiter()))
	return mux
}

func waitOffline(t *testing.T, h *hub.Hub, name string) {
	t.Helper()
	waitFor(t, name+" to go offline", func() bool {
		a, ok := h.Get(name)
		return !ok || a.Status() != hub.StatusOnline
	})
}

// ---- discovery cache ----

func TestSessionDirectory_DiscoveryCacheHit(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	a := &mutableAgent{sessions: cadenceSessions}
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	mux := directoryMux(h, newSessionDirectory(h))

	for i := 0; i < 3; i++ {
		code, resp := doDiscovery(t, mux, "")
		if code != http.StatusOK || len(resp.Sessions) != len(cadenceSessions) {
			t.Fatalf("call %d: got %d %+v", i, code, resp)
		}
	}
	// Different filters are served from the same cached fan-out.
	if code, resp := doDiscovery(t, mux, "?state=stopped"); code != http.StatusOK || len(resp.Sessions) != 1 {
		t.Fatalf("filtered: got %d %+v", code, resp)
	}
	if n := a.lists.Load(); n != 1 {
		t.Errorf("expected 1 listSessions call within the TTL, got %d", n)
	}
}

func TestSessionDirectory_ConcurrentDiscoveryShareOneFanOut(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	a := &mutableAgent{sessions: cadenceSessions, delay: 200 * time.Millisecond}
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	dir := newSessionDirectory(h)
	dir.ttl = 0 // no cache: only singleflight can collapse the calls

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results, _ := dir.discover(context.Background())
			if len(results) != 1 || len(results[0].sessions) != len(cadenceSessions) {
				t.Errorf("unexpected results %+v", results)
			}
		}()
	}
	wg.Wait()
	if n := a.lists.Load(); n != 1 {
		t.Errorf("expected concurrent callers to share 1 listSessions call, got %d", n)
	}
}

func TestSessionDirectory_DiscoveryCallerCancelDoesNotFailOthers(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	a := &mutableAgent{sessions: cadenceSessions, delay: 200 * time.Millisecond}
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	dir := newSessionDirectory(h)

	ctx, cancel := context.WithCancel(context.Background())
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		dir.discover(ctx)
	}()
	waitFor(t, "fan-out to start", func() bool { return a.lists.Load() == 1 })
	cancel()
	<-leaderDone

	results, errs := dir.discover(context.Background())
	if len(errs) != 0 || len(results) != 1 || len(results[0].sessions) != len(cadenceSessions) {
		t.Fatalf("follower got results=%+v errs=%+v", results, errs)
	}
	if n := a.lists.Load(); n != 1 {
		t.Errorf("expected the follower to share the leader's fan-out, got %d calls", n)
	}
}

func TestSessionDirectory_DiscoveryCacheExpires(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	a := &mutableAgent{sessions: cadenceSessions}
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	dir := newSessionDirectory(h)
	var clock atomic.Int64
	base := time.Now()
	dir.now = func() time.Time { return base.Add(time.Duration(clock.Load())) }
	mux := directoryMux(h, dir)

	doDiscovery(t, mux, "")
	clock.Store(int64(agentSessionsCacheTTL - time.Millisecond))
	doDiscovery(t, mux, "")
	if n := a.lists.Load(); n != 1 {
		t.Fatalf("expected cache hit just inside the TTL, got %d calls", n)
	}

	a.set(cadenceSessions[:1])
	clock.Store(int64(agentSessionsCacheTTL))
	_, resp := doDiscovery(t, mux, "")
	if n := a.lists.Load(); n != 2 {
		t.Fatalf("expected a new fan-out once the TTL elapsed, got %d calls", n)
	}
	if len(resp.Sessions) != 1 {
		t.Errorf("expected the refreshed session list, got %+v", resp.Sessions)
	}
}

func TestSessionDirectory_DiscoveryCacheInvalidatedOnDisconnect(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	a := &mutableAgent{sessions: cadenceSessions}
	b := &mutableAgent{sessions: otherSessions}
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	bConn, _ := connectFakeAgent(t, h, wsURL, "agent-b", otherProfiles, b.handler())
	mux := directoryMux(h, newSessionDirectory(h))

	if _, resp := doDiscovery(t, mux, ""); len(resp.Sessions) != len(cadenceSessions)+len(otherSessions) {
		t.Fatalf("unexpected sessions %+v", resp.Sessions)
	}

	bConn.Close(websocket.StatusNormalClosure, "going offline")
	waitOffline(t, h, "agent-b")

	_, resp := doDiscovery(t, mux, "")
	if a.lists.Load() != 2 {
		t.Errorf("expected a fresh fan-out after agent-b disconnected, got %d calls", a.lists.Load())
	}
	for _, s := range resp.Sessions {
		if s.AgentName == "agent-b" {
			t.Errorf("session %s served from a disconnected agent", s.SessionID)
		}
	}
	if len(resp.Errors) != 1 || resp.Errors[0].AgentName != "agent-b" || resp.Errors[0].Error != "agent offline" {
		t.Errorf("expected agent-b offline error, got %+v", resp.Errors)
	}
}

// ---- session index ----

func TestSessionDirectory_MessageIndexHitAsksOnlyTargetAgent(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	a := &mutableAgent{sessions: cadenceSessions}
	b := &mutableAgent{sessions: otherSessions}
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	connectFakeAgent(t, h, wsURL, "agent-b", otherProfiles, b.handler())
	dir := newSessionDirectory(h)
	mux := directoryMux(h, dir)

	doDiscovery(t, mux, "") // populates the index
	if dir.indexLen() != len(cadenceSessions)+len(otherSessions) {
		t.Fatalf("index has %d entries", dir.indexLen())
	}
	aBefore, bBefore := a.lists.Load(), b.lists.Load()

	for i := 0; i < 3; i++ {
		if rw := doMessage(t, mux, "s-lead", `{"text":"hi"}`); rw.Code != http.StatusAccepted {
			t.Fatalf("expected 202, got %d: %s", rw.Code, rw.Body.String())
		}
	}
	if got := b.lists.Load() - bBefore; got != 0 {
		t.Errorf("index hit must not list sessions on other agents; agent-b got %d calls", got)
	}
	if got := a.lists.Load() - aBefore; got != 3 {
		t.Errorf("expected one live listSessions on agent-a per message, got %d", got)
	}

	// A declared sender on another agent adds exactly that agent.
	bBefore = b.lists.Load()
	if rw := doMessage(t, mux, "s-lead", `{"from":"s-other","text":"hi"}`); rw.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rw.Code, rw.Body.String())
	}
	if got := b.lists.Load() - bBefore; got != 1 {
		t.Errorf("expected agent-b to be asked once to verify the sender, got %d", got)
	}
}

func TestSessionDirectory_MessageIndexMissPopulatesIndex(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	a := &mutableAgent{sessions: cadenceSessions}
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	dir := newSessionDirectory(h)
	mux := directoryMux(h, dir)

	if _, ok := dir.lookup([]string{"s-lead"}); ok {
		t.Fatal("index should start empty")
	}
	if rw := doMessage(t, mux, "s-lead", `{"text":"hi"}`); rw.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rw.Code, rw.Body.String())
	}
	agents, ok := dir.lookup([]string{"s-lead"})
	if !ok || len(agents) != 1 || agents[0] != "agent-a" {
		t.Errorf("expected s-lead indexed on agent-a after the fallback fan-out, got %v %v", agents, ok)
	}
}

func TestSessionDirectory_MessageStaleIndexFallsBack(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	a := &mutableAgent{sessions: cadenceSessions}
	b := &mutableAgent{sessions: otherSessions}
	_, aCalls := connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	_, bCalls := connectFakeAgent(t, h, wsURL, "agent-b", cadenceProfiles, b.handler())
	dir := newSessionDirectory(h)
	mux := directoryMux(h, dir)

	doDiscovery(t, mux, "") // s-lead indexed on agent-a

	// s-lead now lives on agent-b instead.
	a.set(cadenceSessions[1:])
	b.set(append([]wireSession{cadenceSessions[0]}, otherSessions...))

	rw := doMessage(t, mux, "s-lead", `{"text":"hi"}`)
	if rw.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rw.Code, rw.Body.String())
	}
	var resp map[string]string
	json.Unmarshal(rw.Body.Bytes(), &resp)
	if resp["agent_name"] != "agent-b" {
		t.Errorf("expected delivery via agent-b, got %v", resp)
	}
	if n := len(sendInputs(aCalls)); n != 0 {
		t.Errorf("stale index entry delivered %d sendInput calls to agent-a", n)
	}
	if n := len(sendInputs(bCalls)); n != 2 {
		t.Errorf("expected 2 sendInput calls on agent-b, got %d", n)
	}
	if agents, ok := dir.lookup([]string{"s-lead"}); !ok || agents[0] != "agent-b" {
		t.Errorf("expected the index refreshed to agent-b, got %v %v", agents, ok)
	}
}

func TestSessionDirectory_MessageStaleIndexEndedSessionIs404(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	a := &mutableAgent{sessions: cadenceSessions}
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	mux := directoryMux(h, newSessionDirectory(h))

	doDiscovery(t, mux, "")
	a.set(cadenceSessions[1:]) // s-lead ended

	if rw := doMessage(t, mux, "s-lead", `{"text":"hi"}`); rw.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rw.Code, rw.Body.String())
	}
}

func TestSessionDirectory_IndexInvalidatedOnDisconnect(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	a := &mutableAgent{sessions: cadenceSessions}
	b := &mutableAgent{sessions: otherSessions}
	aConn, aCalls := connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	connectFakeAgent(t, h, wsURL, "agent-b", otherProfiles, b.handler())
	dir := newSessionDirectory(h)
	mux := directoryMux(h, dir)

	doDiscovery(t, mux, "")
	aConn.Close(websocket.StatusNormalClosure, "going offline")
	waitOffline(t, h, "agent-a")

	if _, ok := dir.lookup([]string{"s-lead"}); ok {
		t.Fatal("index must not resolve to a disconnected agent")
	}
	if rw := doMessage(t, mux, "s-lead", `{"text":"hi"}`); rw.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 for a session on an offline agent, got %d: %s", rw.Code, rw.Body.String())
	}
	if n := len(sendInputs(aCalls)); n != 0 {
		t.Errorf("delivered %d sendInput calls to a disconnected agent", n)
	}
	if got := dir.indexLen(); got != len(otherSessions) {
		t.Errorf("expected only agent-b's %d sessions indexed, got %d", len(otherSessions), got)
	}
}

func TestSessionDirectory_IndexIgnoresReplacedConnection(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	old := &mutableAgent{sessions: cadenceSessions}
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, old.handler())
	dir := newSessionDirectory(h)
	mux := directoryMux(h, dir)
	doDiscovery(t, mux, "")

	// agent-a reconnects under the same name: a new connection replaces it.
	fresh := &mutableAgent{sessions: cadenceSessions}
	_, freshCalls := connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, fresh.handler())

	if _, ok := dir.lookup([]string{"s-lead"}); ok {
		t.Fatal("index must not resolve through a replaced connection")
	}
	if rw := doMessage(t, mux, "s-lead", `{"text":"hi"}`); rw.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rw.Code, rw.Body.String())
	}
	if n := len(sendInputs(freshCalls)); n != 2 {
		t.Errorf("expected delivery over the new connection, got %d sendInput calls", n)
	}
	// The discovery cache was filled from the old connection, so it is stale too.
	before := fresh.lists.Load()
	doDiscovery(t, mux, "")
	if fresh.lists.Load() == before {
		t.Error("discovery served a cache filled from a replaced connection")
	}
}

// ---- GET /api/v1/sessions on the shared fan-out ----

func TestListAllSessions_SharedFanOut(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	_, aCalls := connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, sessionsHandler(cadenceSessions, nil))
	connectFakeAgent(t, h, wsURL, "agent-broken", otherProfiles, func(string, json.RawMessage) (any, *hub.RPCError) {
		return nil, &hub.RPCError{Code: hub.RPCErrInternal, Message: "boom"}
	})

	rw := httptest.NewRecorder()
	handleListAllSessions(h, listAllSessionsDeadline)(rw, httptest.NewRequest("GET", "/api/v1/sessions?waiting_for_input=true", nil))
	if rw.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rw.Code, rw.Body.String())
	}
	var out struct {
		Agents []struct {
			AgentName string          `json:"agent_name"`
			Sessions  json.RawMessage `json:"sessions"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(rw.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Agents) != 1 || out.Agents[0].AgentName != "agent-a" {
		t.Fatalf("expected only agent-a (failed agents omitted), got %+v", out.Agents)
	}
	var sessions []wireSession
	if err := json.Unmarshal(out.Agents[0].Sessions, &sessions); err != nil || len(sessions) != len(cadenceSessions) {
		t.Errorf("sessions not passed through: %s (%v)", out.Agents[0].Sessions, err)
	}
	calls := aCalls()
	if len(calls) != 1 || calls[0].Method != "listSessions" || calls[0].Params["waiting_for_input"] != true {
		t.Errorf("expected waiting_for_input forwarded to listSessions, got %+v", calls)
	}
}

func TestListAllSessions_DeadlineIs504(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	slow := &mutableAgent{sessions: cadenceSessions, delay: 300 * time.Millisecond}
	connectFakeAgent(t, h, wsURL, "agent-slow", cadenceProfiles, slow.handler())

	rw := httptest.NewRecorder()
	handleListAllSessions(h, 50*time.Millisecond)(rw, httptest.NewRequest("GET", "/api/v1/sessions", nil))
	if rw.Code != http.StatusGatewayTimeout {
		t.Fatalf("expected 504, got %d: %s", rw.Code, rw.Body.String())
	}
}
