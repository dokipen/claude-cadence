package rest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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
	return func(method string, params json.RawMessage) (any, *hub.RPCError) {
		switch method {
		case "verifySessionToken":
			m.mu.Lock()
			defer m.mu.Unlock()
			return verifyResult(m.sessions, params), nil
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
	dir := newSessionDirectory(h)
	dir.ttl = time.Hour // independent of wall-clock speed
	mux := directoryMux(h, dir)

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
	_, bCalls := connectFakeAgent(t, h, wsURL, "agent-b", otherProfiles, b.handler())
	dir := newSessionDirectory(h)
	mux := directoryMux(h, dir)

	doDiscovery(t, mux, "") // populates the index
	if dir.indexLen() != len(cadenceSessions)+len(otherSessions) {
		t.Fatalf("index has %d entries", dir.indexLen())
	}
	aBefore, bBefore := a.lists.Load(), b.lists.Load()

	// Sender s-wt is on the target's agent too.
	for i := 0; i < 3; i++ {
		if rw := doMessage(t, mux, "s-lead", `{"from":"s-wt","text":"hi"}`); rw.Code != http.StatusAccepted {
			t.Fatalf("expected 202, got %d: %s", rw.Code, rw.Body.String())
		}
	}
	if got := b.lists.Load() - bBefore; got != 0 {
		t.Errorf("index hit must not list sessions on other agents; agent-b got %d calls", got)
	}
	if got := a.lists.Load() - aBefore; got != 3 {
		t.Errorf("expected one live listSessions on agent-a per message, got %d", got)
	}

	// A sender on another agent adds exactly one verify call on the agent
	// its token names, and no listSessions there.
	bBefore = b.lists.Load()
	verifiesBefore := countMethod(bCalls, "verifySessionToken")
	if rw := doMessage(t, mux, "s-lead", `{"from":"s-other","text":"hi"}`); rw.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rw.Code, rw.Body.String())
	}
	if got := b.lists.Load() - bBefore; got != 0 {
		t.Errorf("the sender's agent must not be listed, got %d listSessions", got)
	}
	if got := countMethod(bCalls, "verifySessionToken") - verifiesBefore; got != 1 {
		t.Errorf("expected agent-b to be asked once to verify the sender, got %d", got)
	}
}

func countMethod(calls func() []rpcCall, method string) int {
	n := 0
	for _, c := range calls() {
		if c.Method == method {
			n++
		}
	}
	return n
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
	if rw := doMessage(t, mux, "s-lead", `{"from":"s-wt","text":"hi"}`); rw.Code != http.StatusAccepted {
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

	if rw := doMessage(t, mux, "s-lead", `{"from":"s-wt","text":"hi"}`); rw.Code != http.StatusNotFound {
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
	if rw := doMessage(t, mux, "s-lead", `{"from":"s-wt","text":"hi"}`); rw.Code != http.StatusAccepted {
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

// ---- review follow-ups ----

// flakyAgent fails the first failFirst listSessions calls, then serves sessions.
func flakyAgent(sessions []wireSession, failFirst int32, lists *atomic.Int32) fakeAgentHandler {
	return func(method string, params json.RawMessage) (any, *hub.RPCError) {
		switch method {
		case "verifySessionToken":
			return verifyResult(sessions, params), nil
		case "listSessions":
			if lists.Add(1) <= failFirst {
				return nil, &hub.RPCError{Code: hub.RPCErrInternal, Message: "transient"}
			}
			return map[string]any{"sessions": sessions}, nil
		case "sendInput":
			return map[string]bool{"ok": true}, nil
		}
		return nil, &hub.RPCError{Code: hub.RPCErrInternal, Message: "unexpected method " + method}
	}
}

func TestSessionDirectory_LocateFallbackSkipsAgentsAlreadyAsked(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	a := &mutableAgent{sessions: cadenceSessions}
	b := &mutableAgent{sessions: otherSessions}
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	_, bCalls := connectFakeAgent(t, h, wsURL, "agent-b", cadenceProfiles, b.handler())
	dir := newSessionDirectory(h)
	mux := directoryMux(h, dir)
	doDiscovery(t, mux, "")

	a.set(cadenceSessions[1:])
	b.set(append([]wireSession{cadenceSessions[0]}, otherSessions...))
	aBefore := a.lists.Load()

	if rw := doMessage(t, mux, "s-lead", `{"text":"hi"}`); rw.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rw.Code, rw.Body.String())
	}
	if got := a.lists.Load() - aBefore; got != 1 {
		t.Errorf("fallback must not re-ask the indexed agent; agent-a got %d listSessions", got)
	}
	if n := len(sendInputs(bCalls)); n != 2 {
		t.Errorf("expected delivery on agent-b, got %d sendInput calls", n)
	}
}

func TestSessionDirectory_LocateTargetedFailureIsNotRetriedThenRecovers(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	var aLists atomic.Int32
	// agent-a's first listSessions (the targeted call) fails, later ones succeed.
	_, aCalls := connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, flakyAgent(cadenceSessions, 1, &aLists))
	b := &mutableAgent{sessions: otherSessions}
	connectFakeAgent(t, h, wsURL, "agent-b", otherProfiles, b.handler())
	dir := newSessionDirectory(h)
	mux := directoryMux(h, dir)

	// Index s-lead (agent-a) and s-other (agent-b) without spending agent-a's
	// failure on discovery.
	aConn, _ := h.Get("agent-a")
	bConn, _ := h.Get("agent-b")
	dir.record([]agentSessionsResult{
		{agentName: "agent-a", agent: aConn, sessions: cadenceSessions},
		{agentName: "agent-b", agent: bConn, sessions: otherSessions},
	}, true)

	// Target s-lead is indexed on agent-a, whose targeted call fails; the
	// fallback asks only agent-b, which does not host it. agent-a is not
	// re-asked, so the answer is 502 (not 404: agent-a may host it).
	rw := doMessage(t, mux, "s-lead", `{"text":"hi"}`) // sender s-other, verified by agent-b
	if rw.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when the target's agent fails, got %d: %s", rw.Code, rw.Body.String())
	}
	if n := aLists.Load(); n != 1 {
		t.Errorf("expected exactly one (failed) listSessions on agent-a, got %d", n)
	}
	// The failure is transient: the next message is delivered.
	if rw := doMessage(t, mux, "s-lead", `{"text":"hi"}`); rw.Code != http.StatusAccepted {
		t.Fatalf("expected 202 after recovery, got %d: %s", rw.Code, rw.Body.String())
	}
	if n := len(sendInputs(aCalls)); n != 2 {
		t.Errorf("expected delivery on agent-a after recovery, got %d sendInput calls", n)
	}
}

func TestSessionDirectory_DuplicateSessionIDIsAmbiguous(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	dup := wireSession{ID: "s-dup", Name: "dup", AgentProfile: "cadence", State: "running"}
	sender := cadenceSessions[1] // s-wt, the verified sender, only on agent-a
	a := &mutableAgent{sessions: []wireSession{dup, sender}}
	b := &mutableAgent{sessions: []wireSession{dup}}
	_, aCalls := connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	bConn, bCalls := connectFakeAgent(t, h, wsURL, "agent-b", cadenceProfiles, b.handler())
	dir := newSessionDirectory(h)
	mux := directoryMux(h, dir)

	doDiscovery(t, mux, "")
	if _, ok := dir.lookup([]string{"s-dup"}); ok {
		t.Fatal("an ID reported by two agents must not resolve from the index")
	}
	if dir.indexLen() != 2 {
		t.Errorf("expected 2 indexed IDs, got %d", dir.indexLen())
	}

	results := []agentSessionsResult{
		{agentName: "agent-a", sessions: []wireSession{dup}},
		{agentName: "agent-b", sessions: []wireSession{dup}},
	}
	if countSession(results, "s-dup") != 2 {
		t.Fatal("countSession should see both agents")
	}

	// Dropping one owner leaves the other as the sole reporter. agent-b is
	// still registered (offline), so the fan-out is incomplete: s-dup is
	// not pinned and does not resolve from the index, but a message still
	// reaches it through the full fan-out.
	bConn.Close(websocket.StatusNormalClosure, "going offline")
	waitOffline(t, h, "agent-b")
	doDiscovery(t, mux, "") // stamp changed: fresh fan-out and record
	if agents, ok := dir.lookup([]string{"s-dup"}); ok {
		t.Fatalf("unpinned s-dup resolved from the index to %v", agents)
	}
	if rw := doMessage(t, mux, "s-dup", `{"from":"s-wt","text":"hi"}`); rw.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rw.Code, rw.Body.String())
	}
	if len(sendInputs(aCalls)) != 2 || len(sendInputs(bCalls)) != 0 {
		t.Errorf("expected delivery to agent-a only")
	}
}

// A target pinned to its owner cannot be claimed by another agent, even
// while the owner is offline (but still registered) and the claimant is the
// only one answering (#739). The owner works again when it reconnects under
// its name.
func TestSessionDirectory_PinnedTargetRefusesForeignClaimant(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	a := &mutableAgent{sessions: cadenceSessions}
	b := &mutableAgent{sessions: otherSessions}
	aConn, _ := connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	connectFakeAgent(t, h, wsURL, "agent-b", otherProfiles, b.handler())
	dir := newSessionDirectory(h)
	mux := directoryMux(h, dir)
	doDiscovery(t, mux, "") // complete batch: pins s-lead to agent-a

	// The owner goes offline and a rogue starts reporting s-lead.
	aConn.Close(websocket.StatusNormalClosure, "going offline")
	waitOffline(t, h, "agent-a")
	rogue := &mutableAgent{sessions: cadenceSessions}
	rogueConn, rogueCalls := connectFakeAgent(t, h, wsURL, "agent-rogue", cadenceProfiles, rogue.handler())

	// Twice: the second attempt would be an index hit on the rogue if the
	// first had indexed it.
	for i := 0; i < 2; i++ {
		rw := doMessage(t, mux, "s-lead", `{"text":"hi"}`) // sender s-other, verified by agent-b
		if rw.Code != http.StatusConflict {
			t.Fatalf("attempt %d: expected 409 for a foreign claim, got %d: %s", i, rw.Code, rw.Body.String())
		}
		if msg := errorText(t, rw); !strings.Contains(msg, `belongs to agent "agent-a"`) {
			t.Errorf("unexpected error %q", msg)
		}
	}
	if agents, ok := dir.lookup([]string{"s-lead"}); ok {
		t.Fatalf("the rogue's claim was indexed: %v", agents)
	}
	for _, c := range rogueCalls() {
		if c.Method == "verifySessionToken" || c.Method == "sendInput" {
			t.Fatalf("foreign claimant was asked to %s", c.Method)
		}
	}

	// The rogue leaves and the owner reconnects under the same name.
	rogueConn.Close(websocket.StatusNormalClosure, "going offline")
	waitOffline(t, h, "agent-rogue")
	_, aCalls := connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	if rw := doMessage(t, mux, "s-lead", `{"text":"hi"}`); rw.Code != http.StatusAccepted {
		t.Fatalf("owner after reconnect: expected 202, got %d: %s", rw.Code, rw.Body.String())
	}
	if n := len(sendInputs(aCalls)); n != 2 {
		t.Fatalf("expected delivery on the reconnected owner, got %d sendInput calls", n)
	}
}

// A fan-out in which some registered agent did not answer must not set
// pins: the real owner may be the one not heard from, and the only reporter
// a rogue. Once a complete fan-out pins the real owner, the rogue is refused.
func TestSessionDirectory_PartialFanOutDoesNotPin(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	connectFakeAgent(t, h, wsURL, "agent-b", otherProfiles, sessionsHandler(otherSessions, nil)) // the sender
	// The real owner of s-lead is registered but offline.
	aConn, _ := connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, sessionsHandler(cadenceSessions, nil))
	aConn.Close(websocket.StatusNormalClosure, "going offline")
	waitOffline(t, h, "agent-a")
	rogue := &mutableAgent{sessions: cadenceSessions}
	connectFakeAgent(t, h, wsURL, "agent-rogue", cadenceProfiles, rogue.handler())
	dir := newSessionDirectory(h)
	mux := directoryMux(h, dir)

	doDiscovery(t, mux, "") // agent-a offline: incomplete
	dir.mu.Lock()
	pinned, has := dir.pins["s-lead"]
	dir.mu.Unlock()
	if has {
		t.Fatalf("an incomplete fan-out pinned s-lead to %q", pinned)
	}

	// With no pin and the owner unheard, the rogue is the sole reporter and
	// the hub cannot know better: it delivers. This residual (a rogue
	// holding the hub agent token can receive messages for a session whose
	// owner the hub has not yet seen) is documented in the agent-service
	// skill. The sender side is unaffected: it is verified by token.
	if rw := doMessage(t, mux, "s-lead", `{"text":"hi"}`); rw.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rw.Code, rw.Body.String())
	}

	// The owner comes back: every agent now reports, s-lead is reported by
	// two agents and is refused as ambiguous, and no pin goes to either.
	_, aCalls := connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, sessionsHandler(cadenceSessions, nil))
	if rw := doMessage(t, mux, "s-lead", `{"text":"hi"}`); rw.Code != http.StatusConflict {
		t.Fatalf("expected 409 while two agents report s-lead, got %d: %s", rw.Code, rw.Body.String())
	}
	if n := len(sendInputs(aCalls)); n != 0 {
		t.Fatalf("ambiguous target was delivered to (%d sendInput calls)", n)
	}
}

func TestSessionDirectory_Pins(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, sessionsHandler(nil, nil))
	connectFakeAgent(t, h, wsURL, "agent-b", cadenceProfiles, sessionsHandler(nil, nil))
	aConn, _ := h.Get("agent-a")
	bConn, _ := h.Get("agent-b")
	dup := wireSession{ID: "s-dup"}
	solo := wireSession{ID: "s-solo"}
	dir := newSessionDirectory(h)
	pin := func(id string) string {
		dir.mu.Lock()
		defer dir.mu.Unlock()
		return dir.pins[id]
	}

	// An incomplete batch sets no pins.
	dir.record([]agentSessionsResult{
		{agentName: "agent-a", agent: aConn, sessions: []wireSession{solo}},
	}, false)
	if got := pin("s-solo"); got != "" {
		t.Errorf("incomplete batch pinned s-solo to %q", got)
	}

	// A result from a stale connection (the agent reconnected since) is not
	// counted, so the batch is not complete and sets no pins.
	staleConn := &hub.ConnectedAgent{}
	dir.record([]agentSessionsResult{
		{agentName: "agent-a", agent: staleConn, sessions: []wireSession{solo}},
		{agentName: "agent-b", agent: bConn},
	}, true)
	if got := pin("s-solo"); got != "" {
		t.Errorf("stale-connection result pinned s-solo to %q", got)
	}

	// Reported by two agents in one complete batch: pinned to neither.
	dir.record([]agentSessionsResult{
		{agentName: "agent-a", agent: aConn, sessions: []wireSession{dup, solo}},
		{agentName: "agent-b", agent: bConn, sessions: []wireSession{dup}},
	}, true)
	if got := pin("s-dup"); got != "" {
		t.Errorf("s-dup pinned to %q; an ID first seen on two agents must not be pinned", got)
	}
	if got := pin("s-solo"); got != "agent-a" {
		t.Errorf("s-solo pinned to %q, want agent-a", got)
	}

	// The owner answering without the session releases it, and in the same
	// batch another agent may take it over (the session moved).
	dir.record([]agentSessionsResult{
		{agentName: "agent-b", agent: bConn, sessions: []wireSession{solo}},
		{agentName: "agent-a", agent: aConn, sessions: nil},
	}, true)
	if got := pin("s-solo"); got != "agent-b" {
		t.Errorf("after the move s-solo is pinned to %q, want agent-b", got)
	}

	// The owner answering without the session in an incomplete batch still
	// releases the pin, but nothing new is pinned in that batch.
	dir.record([]agentSessionsResult{
		{agentName: "agent-b", agent: bConn, sessions: nil},
		{agentName: "agent-a", agent: aConn, sessions: []wireSession{solo}},
	}, false)
	if got := pin("s-solo"); got != "" {
		t.Errorf("incomplete batch re-pinned s-solo to %q", got)
	}
	dir.record([]agentSessionsResult{
		{agentName: "agent-b", agent: bConn, sessions: []wireSession{solo}},
		{agentName: "agent-a", agent: aConn, sessions: nil},
	}, true)

	// An owner no longer registered with the hub loses its pins.
	dir.prune(agentStamp{"agent-a": aConn})
	if got := pin("s-solo"); got != "" {
		t.Errorf("pin of an unregistered agent survived: %q", got)
	}
}

func TestSendAgentMessage_DuplicateTargetIs409(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	dup := wireSession{ID: "s-dup", Name: "dup", AgentProfile: "cadence", State: "running"}
	a := &mutableAgent{sessions: []wireSession{dup, cadenceSessions[1]}} // plus the sender, s-wt
	b := &mutableAgent{sessions: []wireSession{dup}}
	_, aCalls := connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	_, bCalls := connectFakeAgent(t, h, wsURL, "agent-b", cadenceProfiles, b.handler())
	dir := newSessionDirectory(h)
	mux := directoryMux(h, dir)

	doDiscovery(t, mux, "") // both agents report s-dup: ambiguous in the index
	dir.mu.Lock()
	owners := len(dir.bySession["s-dup"])
	dir.mu.Unlock()
	if owners != 2 {
		t.Fatalf("expected s-dup indexed on 2 agents (ambiguous), got %d", owners)
	}

	// The fallback waits for every agent, so both claims are always seen
	// (answer ordering is covered by TestSendAgentMessage_DuplicateTargetHostsRefused).
	if rw := doMessage(t, mux, "s-dup", `{"from":"s-wt","text":"hi"}`); rw.Code != http.StatusConflict {
		t.Fatalf("expected 409 for a duplicate target, got %d: %s", rw.Code, rw.Body.String())
	}
	if len(sendInputs(aCalls))+len(sendInputs(bCalls)) != 0 {
		t.Error("nothing may be delivered for an ambiguous target")
	}
}

func TestSessionDirectory_RecordDropOwnerKeepsOther(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, sessionsHandler(nil, nil))
	connectFakeAgent(t, h, wsURL, "agent-b", cadenceProfiles, sessionsHandler(nil, nil))
	aConn, _ := h.Get("agent-a")
	bConn, _ := h.Get("agent-b")
	dir := newSessionDirectory(h)
	dup := wireSession{ID: "s-dup"}

	dir.record([]agentSessionsResult{
		{agentName: "agent-a", agent: aConn, sessions: []wireSession{dup}},
		{agentName: "agent-b", agent: bConn, sessions: []wireSession{dup}},
	}, true)
	if _, ok := dir.lookup([]string{"s-dup"}); ok {
		t.Fatal("ambiguous ID resolved")
	}
	// agent-b stops reporting it: agent-a's index entry must survive, but
	// it is unpinned, so it does not resolve until a complete batch pins it.
	dir.record([]agentSessionsResult{{agentName: "agent-b", agent: bConn}}, false)
	dir.mu.Lock()
	_, kept := dir.bySession["s-dup"]["agent-a"]
	dir.mu.Unlock()
	if !kept {
		t.Fatal("agent-a's index entry was dropped")
	}
	if agents, ok := dir.lookup([]string{"s-dup"}); ok {
		t.Fatalf("unpinned s-dup resolved to %v", agents)
	}
	dir.record([]agentSessionsResult{
		{agentName: "agent-a", agent: aConn, sessions: []wireSession{dup}},
		{agentName: "agent-b", agent: bConn},
	}, true)
	if agents, ok := dir.lookup([]string{"s-dup"}); !ok || agents[0] != "agent-a" {
		t.Fatalf("expected agent-a to be the pinned owner, got %v %v", agents, ok)
	}
}

func TestSessionDirectory_NewAgentInvalidatesCache_StableOfflineDoesNot(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	a := &mutableAgent{sessions: cadenceSessions}
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, a.handler())
	offConn, _ := connectFakeAgent(t, h, wsURL, "agent-off", otherProfiles, sessionsHandler(otherSessions, nil))
	offConn.Close(websocket.StatusNormalClosure, "offline")
	waitOffline(t, h, "agent-off")
	dir := newSessionDirectory(h)
	dir.ttl = time.Hour
	mux := directoryMux(h, dir)

	doDiscovery(t, mux, "")
	doDiscovery(t, mux, "")
	if n := a.lists.Load(); n != 1 {
		t.Fatalf("an agent that stays offline must not invalidate the cache; got %d calls", n)
	}

	b := &mutableAgent{sessions: otherSessions}
	connectFakeAgent(t, h, wsURL, "agent-b", otherProfiles, b.handler())
	_, resp := doDiscovery(t, mux, "")
	if a.lists.Load() != 2 || b.lists.Load() != 1 {
		t.Errorf("a newly connected agent must invalidate the cache (a=%d b=%d)", a.lists.Load(), b.lists.Load())
	}
	if len(resp.Sessions) != len(cadenceSessions)+len(otherSessions) {
		t.Errorf("expected agent-b's sessions, got %+v", resp.Sessions)
	}
}

func TestFanOutListSessions_AgentSubsetAndExclude(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	for _, n := range []string{"a", "b", "c"} {
		connectFakeAgent(t, h, wsURL, n, cadenceProfiles, sessionsHandler(nil, nil))
	}
	offConn, _ := connectFakeAgent(t, h, wsURL, "off", cadenceProfiles, sessionsHandler(nil, nil))
	offConn.Close(websocket.StatusNormalClosure, "offline")
	waitOffline(t, h, "off")

	names := func(fo fanOutResult) map[string]bool {
		m := map[string]bool{}
		for _, r := range fo.results {
			m[r.agentName] = true
		}
		return m
	}
	tests := []struct {
		name    string
		opts    fanOutOptions
		want    []string
		offline bool
	}{
		{"nil means all", fanOutOptions{}, []string{"a", "b", "c"}, true},
		{"subset", fanOutOptions{agents: []string{"a"}}, []string{"a"}, false},
		{"subset two", fanOutOptions{agents: []string{"a", "c"}}, []string{"a", "c"}, false},
		{"empty subset means none", fanOutOptions{agents: []string{}}, nil, false},
		{"unknown name", fanOutOptions{agents: []string{"nope"}}, nil, false},
		{"offline in subset", fanOutOptions{agents: []string{"off", "b"}}, []string{"b"}, true},
		{"exclude", fanOutOptions{exclude: []string{"a", "off"}}, []string{"b", "c"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.opts.deadline = 5 * time.Second
			fo := fanOutListSessions(context.Background(), h, tt.opts)
			got := names(fo)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for _, n := range tt.want {
				if !got[n] {
					t.Errorf("missing %s in %v", n, got)
				}
			}
			sawOffline := false
			for _, e := range fo.errs {
				if e.AgentName == "off" && e.Error == "agent offline" {
					sawOffline = true
				}
			}
			if sawOffline != tt.offline {
				t.Errorf("offline error reported = %v, want %v (%+v)", sawOffline, tt.offline, fo.errs)
			}
		})
	}
	if len(h.List()) != 4 {
		t.Errorf("filtering corrupted the hub listing: %d agents", len(h.List()))
	}
}

func TestListAllSessions_PassesThroughNonStandardSessions(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	// A shape wireSession cannot decode (state is a number): /api/v1/sessions
	// passes it through untouched, as before the shared fan-out.
	connectFakeAgent(t, h, wsURL, "agent-odd", cadenceProfiles, func(method string, _ json.RawMessage) (any, *hub.RPCError) {
		return map[string]any{"sessions": []map[string]any{{"id": "x", "state": 3}}}, nil
	})
	rw := httptest.NewRecorder()
	handleListAllSessions(h, listAllSessionsDeadline)(rw, httptest.NewRequest("GET", "/api/v1/sessions", nil))
	if rw.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rw.Code)
	}
	var out struct {
		Agents []struct {
			AgentName string          `json:"agent_name"`
			Sessions  json.RawMessage `json:"sessions"`
		} `json:"agents"`
	}
	json.Unmarshal(rw.Body.Bytes(), &out)
	if len(out.Agents) != 1 || string(out.Agents[0].Sessions) != `[{"id":"x","state":3}]` {
		t.Errorf("expected raw passthrough, got %s", rw.Body.String())
	}
}

func TestSessionDirectory_TimedOutDiscoveryNotCached(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	slow := &mutableAgent{sessions: cadenceSessions, delay: 300 * time.Millisecond}
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, slow.handler())
	dir := newSessionDirectory(h)
	dir.ttl = time.Hour
	dir.deadline = 50 * time.Millisecond

	_, errs := dir.discover(context.Background())
	if len(errs) != 1 || errs[0].AgentName != "agent-a" {
		t.Fatalf("expected agent-a to be reported as timed out, got %+v", errs)
	}
	dir.mu.Lock()
	cached := dir.cached
	dir.mu.Unlock()
	if cached != nil {
		t.Fatal("a timed-out fan-out must not be cached")
	}
	// A second call fans out again (the fake agent serves requests one at a
	// time, so the second call is only seen once the first one's sleep ends).
	dir.discover(context.Background())
	waitFor(t, "a second listSessions call", func() bool { return slow.lists.Load() == 2 })
}
