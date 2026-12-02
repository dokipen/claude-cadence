package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
	"golang.org/x/time/rate"
)

// ---- pure derivation ----

func TestRepoBasename(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"https://github.com/dokipen/claude-cadence", "claude-cadence"},
		{"https://github.com/dokipen/claude-cadence.git", "claude-cadence"},
		{"https://github.com/dokipen/claude-cadence/", "claude-cadence"},
		{"git@github.com:dokipen/claude-cadence.git", "claude-cadence"},
		{"git@github.com:claude-cadence.git", "claude-cadence"},
		{"dokipen/claude-cadence", "claude-cadence"},
		{"claude-cadence", "claude-cadence"},
		{"  https://gitlab.com/a/b/Repo.git  ", "Repo"},
	}
	for _, tt := range tests {
		if got := repoBasename(tt.in); got != tt.want {
			t.Errorf("repoBasename(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestDeriveProject(t *testing.T) {
	tests := []struct {
		name, profileRepo, sessionRepo, profile, want string
	}{
		{"profile repo wins", "https://github.com/o/alpha.git", "https://github.com/o/beta", "p", "alpha"},
		{"session repo fallback", "", "git@github.com:o/beta.git", "p", "beta"},
		{"profile name fallback", "", "", "my-profile", "my-profile"},
		{"all empty", "", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := deriveProject(tt.profileRepo, tt.sessionRepo, tt.profile); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDeriveTicket(t *testing.T) {
	tests := []struct {
		name, sessionName, worktree string
		want                        int // 0 means nil
	}{
		{"lead name", "claude-cadence-lead-723", "", 723},
		{"refine name", "cadence-refine-42", "/x/.worktrees/99-other", 42},
		{"name wins over worktree", "p-lead-1", "/w/2-foo", 1},
		{"worktree fallback", "claude-cadence-abc", "/repo/.worktrees/723-agent-messaging", 723},
		{"worktree trailing slash", "", "/repo/.worktrees/12-x/", 12},
		{"worktree relative", "", "5-thing", 5},
		{"no match", "claude-cadence-0c1d", "/repo/main", 0},
		{"lead not suffix", "p-lead-12-extra", "", 0},
		{"zero ticket", "p-lead-0", "/w/0-x", 0},
		{"worktree digits only", "", "/w/123", 0},
		{"overflow", "p-lead-99999999999999999999999", "", 0},
		{"empty", "", "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := deriveTicket(tt.sessionName, tt.worktree)
			if tt.want == 0 {
				if got != nil {
					t.Errorf("got %d, want nil", *got)
				}
				return
			}
			if got == nil || *got != tt.want {
				t.Errorf("got %v, want %d", got, tt.want)
			}
		})
	}
}

func TestSanitizeMessageText(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"plain", "hello world", "hello world"},
		{"newline and CR", "a\nb\r\nc", "a b  c"},
		{"tab", "a\tb", "a b"},
		{"ESC sequence", "x\x1b[2Jy", "x [2Jy"},
		{"DEL", "a\x7fb", "a b"},
		{"C1 CSI", "a\u009bb", "a b"},
		{"bidi override", "a\u202eb\u2066c", "a b c"},
		{"zero width", "a\u200bb\ufeffc", "a b c"},
		{"line separator", "a\u2028b\u2029c", "a b c"},
		{"unicode kept", "héllo ✓ 日本", "héllo ✓ 日本"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sanitizeMessageText(tt.in); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestKeyedLimiter_BurstRefillAndBound(t *testing.T) {
	k := newKeyedLimiter(rate.Every(time.Minute/10), 5, 3)
	now := time.Unix(1000, 0)
	for i := 0; i < 5; i++ {
		if !k.allow("a", now) {
			t.Fatalf("request %d within burst denied", i)
		}
	}
	if k.allow("a", now) {
		t.Fatal("expected deny after burst")
	}
	if !k.allow("a", now.Add(6*time.Second)) {
		t.Fatal("expected allow after one refill interval")
	}
	for _, key := range []string{"b", "c", "d", "e"} {
		k.allow(key, now)
	}
	if n := k.len(); n != 3 {
		t.Fatalf("expected map bounded at 3, got %d", n)
	}
}

func TestKeyedLimiter_EvictsLeastRecentlyUsed(t *testing.T) {
	k := newKeyedLimiter(rate.Every(time.Hour), 1, 3)
	now := time.Unix(1000, 0)
	for _, key := range []string{"a", "b", "c"} {
		if !k.allow(key, now) {
			t.Fatalf("first use of %s denied", key)
		}
	}
	// Touch "a" so "b" becomes least recently used, then add "d".
	if k.allow("a", now) {
		t.Fatal("a should be exhausted")
	}
	k.allow("d", now)
	// "a" survived (still exhausted); "b" was evicted (fresh bucket).
	if k.allow("a", now) {
		t.Error("a was evicted, but it was recently used")
	}
	if !k.allow("b", now) {
		t.Error("b kept its exhausted bucket, but it was least recently used")
	}
}

// ---- fake agents ----

type rpcCall struct {
	Method string
	Params map[string]any
}

// fakeAgentHandler answers one RPC. Return a non-nil *hub.RPCError to fail.
type fakeAgentHandler func(method string, params json.RawMessage) (any, *hub.RPCError)

// newMessagingTestHub starts a hub with an in-process agent WebSocket endpoint
// and returns the hub and the endpoint URL.
func newMessagingTestHub(t *testing.T) (*hub.Hub, string) {
	t.Helper()
	h := hub.New(30*time.Second, 5*time.Second, 0, 5*time.Minute, 0)
	h.Start()
	t.Cleanup(h.Stop)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/agent", handleAgentWebSocket(h, "test-agent-token"))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return h, "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/agent"
}

// connectFakeAgent registers an agent whose RPCs are answered by handler.
// Calls (other than ping) are recorded and returned via the getter.
func connectFakeAgent(t *testing.T, h *hub.Hub, wsURL, name string, profiles map[string]hub.ProfileInfo, handler fakeAgentHandler) (*websocket.Conn, func() []rpcCall) {
	t.Helper()
	conn, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer test-agent-token"}},
	})
	if err != nil {
		t.Fatalf("dial agent ws: %v", err)
	}
	t.Cleanup(func() { conn.Close(websocket.StatusNormalClosure, "test done") })

	regReq, _ := hub.NewRequest("reg-1", "register", &hub.RegisterParams{Name: name, Profiles: profiles})
	data, _ := json.Marshal(regReq)
	if err := conn.Write(context.Background(), websocket.MessageText, data); err != nil {
		t.Fatalf("write register: %v", err)
	}
	if _, _, err := conn.Read(context.Background()); err != nil {
		t.Fatalf("read register ack: %v", err)
	}

	var (
		mu    sync.Mutex
		calls []rpcCall
	)
	go func() {
		for {
			_, msg, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var req hub.Request
			if json.Unmarshal(msg, &req) != nil {
				continue
			}
			var resp *hub.Response
			if req.Method == "ping" {
				resp, _ = hub.NewResponse(req.ID, map[string]bool{"pong": true})
			} else {
				var p map[string]any
				json.Unmarshal(req.Params, &p)
				mu.Lock()
				calls = append(calls, rpcCall{Method: req.Method, Params: p})
				mu.Unlock()
				result, rpcErr := handler(req.Method, req.Params)
				if rpcErr != nil {
					resp = hub.NewErrorResponse(req.ID, rpcErr.Code, rpcErr.Message)
				} else {
					resp, _ = hub.NewResponse(req.ID, result)
				}
			}
			out, _ := json.Marshal(resp)
			conn.Write(context.Background(), websocket.MessageText, out)
		}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if a, ok := h.Get(name); ok && a.Status() == hub.StatusOnline {
			return conn, func() []rpcCall {
				mu.Lock()
				defer mu.Unlock()
				return append([]rpcCall(nil), calls...)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("agent %q did not register in time", name)
	return nil, nil
}

// sessionsHandler serves listSessions from a fixed list and acks sendInput
// (or fails it with sendErr when non-nil).
func sessionsHandler(sessions []wireSession, sendErr *hub.RPCError) fakeAgentHandler {
	return func(method string, _ json.RawMessage) (any, *hub.RPCError) {
		switch method {
		case "listSessions":
			return map[string]any{"sessions": sessions}, nil
		case "sendInput":
			if sendErr != nil {
				return nil, sendErr
			}
			return map[string]bool{"ok": true}, nil
		}
		return nil, &hub.RPCError{Code: hub.RPCErrInternal, Message: "unexpected method " + method}
	}
}

// waitFor polls cond until it is true, failing the test after 2s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// sendInputs returns the recorded sendInput calls.
func sendInputs(calls func() []rpcCall) []rpcCall {
	var out []rpcCall
	for _, c := range calls() {
		if c.Method == "sendInput" {
			out = append(out, c)
		}
	}
	return out
}

func messagingMux(h *hub.Hub, limits *messageLimiter) *http.ServeMux {
	mux := http.NewServeMux()
	dir := newSessionDirectory(h)
	mux.HandleFunc("GET /api/v1/agent-sessions", handleListAgentSessions(dir))
	mux.HandleFunc("POST /api/v1/sessions/{id}/messages", handleSendAgentMessage(h, dir, limits))
	return mux
}

// generousLimiter never throttles in practice.
func generousLimiter() *messageLimiter {
	return &messageLimiter{
		ip:     newKeyedLimiter(rate.Inf, 1, 100),
		sender: newKeyedLimiter(rate.Inf, 1, 100),
		target: newKeyedLimiter(rate.Inf, 1, 100),
		now:    time.Now,
	}
}

type discoveryResponse struct {
	Sessions []agentSessionView `json:"sessions"`
	Errors   []agentFanOutError `json:"errors"`
}

func doDiscovery(t *testing.T, mux http.Handler, query string) (int, discoveryResponse) {
	t.Helper()
	rw := httptest.NewRecorder()
	mux.ServeHTTP(rw, httptest.NewRequest("GET", "/api/v1/agent-sessions"+query, nil))
	var out discoveryResponse
	if rw.Code == http.StatusOK {
		if err := json.Unmarshal(rw.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v (%s)", err, rw.Body.String())
		}
	}
	return rw.Code, out
}

func doMessage(t *testing.T, mux http.Handler, id, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doMessageFromIP(t, mux, "192.0.2.1", id, body)
}

func doMessageFromIP(t *testing.T, mux http.Handler, ip, id, body string) *httptest.ResponseRecorder {
	t.Helper()
	rw := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/sessions/"+id+"/messages", strings.NewReader(body))
	req.RemoteAddr = ip + ":1234"
	mux.ServeHTTP(rw, req)
	return rw
}

// errorText decodes a JSON error body.
func errorText(t *testing.T, rw *httptest.ResponseRecorder) string {
	t.Helper()
	var e map[string]string
	if err := json.Unmarshal(rw.Body.Bytes(), &e); err != nil || e["error"] == "" {
		t.Fatalf("expected JSON error body, got %q", rw.Body.String())
	}
	return e["error"]
}

var (
	cadenceProfiles = map[string]hub.ProfileInfo{
		"cadence": {Repo: "https://github.com/dokipen/claude-cadence.git", Type: "agent"},
	}
	otherProfiles = map[string]hub.ProfileInfo{
		"other": {Repo: ""},
	}
	cadenceSessions = []wireSession{
		{ID: "s-lead", Name: "cadence-lead-723", AgentProfile: "cadence", State: "running", WaitingForInput: true},
		{ID: "s-wt", Name: "cadence-abcd", AgentProfile: "cadence", State: "running", WorktreePath: "/r/.worktrees/42-foo"},
		{ID: "s-stopped", Name: "cadence-refine-723", AgentProfile: "cadence", State: "stopped"},
	}
	otherSessions = []wireSession{
		{ID: "s-other", Name: "other-1", AgentProfile: "other", State: "running", RepoURL: "git@github.com:o/Widget.git"},
	}
)

func setupTwoAgents(t *testing.T, sendErr *hub.RPCError) (*hub.Hub, func() []rpcCall) {
	t.Helper()
	h, wsURL := newMessagingTestHub(t)
	_, calls := connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, sessionsHandler(cadenceSessions, sendErr))
	connectFakeAgent(t, h, wsURL, "agent-b", otherProfiles, sessionsHandler(otherSessions, nil))
	return h, calls
}

// ---- discovery ----

func TestListAgentSessions_Filters(t *testing.T) {
	h, _ := setupTwoAgents(t, nil)
	mux := messagingMux(h, generousLimiter())

	ids := func(r discoveryResponse) map[string]agentSessionView {
		m := map[string]agentSessionView{}
		for _, s := range r.Sessions {
			m[s.SessionID] = s
		}
		return m
	}

	tests := []struct {
		query string
		want  []string
	}{
		{"", []string{"s-lead", "s-wt", "s-stopped", "s-other"}},
		{"?project=CLAUDE-cadence", []string{"s-lead", "s-wt", "s-stopped"}},
		{"?project=widget", []string{"s-other"}},
		{"?ticket=723", []string{"s-lead", "s-stopped"}},
		{"?ticket=42", []string{"s-wt"}},
		{"?state=stopped", []string{"s-stopped"}},
		{"?project=claude-cadence&ticket=723&state=running", []string{"s-lead"}},
		{"?project=nope", nil},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			code, resp := doDiscovery(t, mux, tt.query)
			if code != http.StatusOK {
				t.Fatalf("status %d", code)
			}
			if resp.Sessions == nil {
				t.Fatal("sessions must be [] not null")
			}
			got := ids(resp)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for _, id := range tt.want {
				if _, ok := got[id]; !ok {
					t.Errorf("missing %s in %v", id, got)
				}
			}
			if len(resp.Errors) != 0 {
				t.Errorf("unexpected errors: %v", resp.Errors)
			}
		})
	}

	// Field shape check.
	_, resp := doDiscovery(t, mux, "?ticket=723&state=running")
	s := resp.Sessions[0]
	if s.AgentName != "agent-a" || s.SessionName != "cadence-lead-723" || s.Profile != "cadence" ||
		s.Project != "claude-cadence" || s.Ticket == nil || *s.Ticket != 723 || s.State != "running" || !s.WaitingForInput {
		t.Errorf("unexpected view: %+v", s)
	}
	_, resp = doDiscovery(t, mux, "?project=widget")
	if resp.Sessions[0].Ticket != nil {
		t.Errorf("expected null ticket, got %d", *resp.Sessions[0].Ticket)
	}
}

func TestListAgentSessions_BadTicket(t *testing.T) {
	h, _ := newMessagingTestHub(t)
	mux := messagingMux(h, generousLimiter())
	for _, q := range []string{"?ticket=abc", "?ticket=0", "?ticket=-3", "?ticket=1.5"} {
		if code, _ := doDiscovery(t, mux, q); code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", q, code)
		}
	}
}

func TestListAgentSessions_NoAgents(t *testing.T) {
	h, _ := newMessagingTestHub(t)
	code, resp := doDiscovery(t, messagingMux(h, generousLimiter()), "")
	if code != http.StatusOK || len(resp.Sessions) != 0 || len(resp.Errors) != 0 {
		t.Fatalf("got %d %+v", code, resp)
	}
}

func TestListAgentSessions_AgentErrorsReported(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, sessionsHandler(cadenceSessions, nil))
	connectFakeAgent(t, h, wsURL, "agent-broken", otherProfiles, func(string, json.RawMessage) (any, *hub.RPCError) {
		return nil, &hub.RPCError{Code: hub.RPCErrInternal, Message: "boom"}
	})
	offConn, _ := connectFakeAgent(t, h, wsURL, "agent-off", otherProfiles, sessionsHandler(otherSessions, nil))
	offConn.Close(websocket.StatusNormalClosure, "going offline")
	waitFor(t, "agent-off to go offline", func() bool {
		a, ok := h.Get("agent-off")
		return ok && a.Status() != hub.StatusOnline
	})

	code, resp := doDiscovery(t, messagingMux(h, generousLimiter()), "")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if len(resp.Sessions) != len(cadenceSessions) {
		t.Errorf("expected %d sessions from healthy agent, got %d", len(cadenceSessions), len(resp.Sessions))
	}
	errs := map[string]string{}
	for _, e := range resp.Errors {
		errs[e.AgentName] = e.Error
	}
	if errs["agent-broken"] != "agent request failed" {
		t.Errorf("expected generic agent-broken error, got %v", errs)
	}
	for name, msg := range errs {
		if strings.Contains(msg, "boom") {
			t.Errorf("error for %s leaks agent RPC text: %q", name, msg)
		}
	}
	if errs["agent-off"] != "agent offline" {
		t.Errorf("expected agent-off offline error, got %v", errs)
	}
}

// ---- messaging ----

func TestSendAgentMessage_Delivers(t *testing.T) {
	h, calls := setupTwoAgents(t, nil)
	mux := messagingMux(h, generousLimiter())

	rw := doMessage(t, mux, "s-lead", `{"from":"s-other","text":"hi\nthere\u001b[31m"}`)
	if rw.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rw.Code, rw.Body.String())
	}
	var resp map[string]string
	json.Unmarshal(rw.Body.Bytes(), &resp)
	if resp["status"] != "delivered" || resp["session_id"] != "s-lead" || resp["agent_name"] != "agent-a" {
		t.Errorf("unexpected response %v", resp)
	}

	var sends []rpcCall
	for _, c := range calls() {
		if c.Method == "sendInput" {
			sends = append(sends, c)
		}
	}
	if len(sends) != 2 {
		t.Fatalf("expected 2 sendInput calls, got %d: %+v", len(sends), sends)
	}
	if sends[0].Params["session_id"] != "s-lead" || sends[1].Params["session_id"] != "s-lead" {
		t.Errorf("wrong session ids: %+v", sends)
	}
	if want := "[agent message from s-other] hi there [31m"; sends[0].Params["text"] != want {
		t.Errorf("framed text = %q, want %q", sends[0].Params["text"], want)
	}
	if sends[1].Params["text"] != "\r" {
		t.Errorf("second send = %q, want \\r", sends[1].Params["text"])
	}
}

func TestSendAgentMessage_DefaultSender(t *testing.T) {
	h, calls := setupTwoAgents(t, nil)
	rw := doMessage(t, messagingMux(h, generousLimiter()), "s-wt", `{"text":"yo"}`)
	if rw.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rw.Code, rw.Body.String())
	}
	for _, c := range calls() {
		if c.Method == "sendInput" {
			if c.Params["text"] != "[agent message from unknown] yo" {
				t.Errorf("got %q", c.Params["text"])
			}
			return
		}
	}
	t.Fatal("no sendInput call")
}

func TestSendAgentMessage_Errors(t *testing.T) {
	h, calls := setupTwoAgents(t, nil)
	mux := messagingMux(h, generousLimiter())

	tests := []struct {
		name, id, body string
		want           int
		msg            string
	}{
		{"unknown session", "s-missing", `{"from":"s-other","text":"hi"}`, http.StatusNotFound, "session not found"},
		{"stopped session", "s-stopped", `{"from":"s-other","text":"hi"}`, http.StatusConflict, "not running (state: stopped)"},
		{"unknown sender", "s-lead", `{"from":"x","text":"hi"}`, http.StatusForbidden, "from must be the id of a session"},
		{"oversize text", "s-lead", `{"from":"s-other","text":"` + strings.Repeat("a", MaxAgentMessageTextSize+1) + `"}`, http.StatusRequestEntityTooLarge, "text exceeds 4096"},
		{"oversize body", "s-lead", `{"text":"` + strings.Repeat("a", maxAgentMessageBodySize) + `"}`, http.StatusRequestEntityTooLarge, "body too large"},
		{"empty text", "s-lead", `{"from":"s-other","text":""}`, http.StatusBadRequest, "must not be empty"},
		{"whitespace text", "s-lead", `{"from":"s-other","text":" \n\t\u200b "}`, http.StatusBadRequest, "must not be empty"},
		{"self send", "s-lead", `{"from":"s-lead","text":"hi"}`, http.StatusBadRequest, "cannot message itself"},
		{"bad from chars", "s-lead", `{"from":"x y","text":"hi"}`, http.StatusBadRequest, "invalid from"},
		{"bad from escape", "s-lead", `{"from":"x\u001b","text":"hi"}`, http.StatusBadRequest, "invalid from"},
		{"from too long", "s-lead", `{"from":"` + strings.Repeat("a", 129) + `","text":"hi"}`, http.StatusBadRequest, "invalid from"},
		{"bad json", "s-lead", `{"text":`, http.StatusBadRequest, "invalid JSON"},
		{"bad session id", "bad%20id", `{"text":"hi"}`, http.StatusBadRequest, "invalid session id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rw := doMessage(t, mux, tt.id, tt.body)
			if rw.Code != tt.want {
				t.Errorf("expected %d, got %d: %s", tt.want, rw.Code, rw.Body.String())
			}
			if msg := errorText(t, rw); !strings.Contains(msg, tt.msg) {
				t.Errorf("error %q does not contain %q", msg, tt.msg)
			}
		})
	}
	for _, c := range calls() {
		if c.Method == "sendInput" {
			t.Fatalf("no message should have been delivered, got %+v", c)
		}
	}
}

func TestSendAgentMessage_RPCFailureReturns502(t *testing.T) {
	h, _ := setupTwoAgents(t, &hub.RPCError{Code: hub.RPCErrInternal, Message: "pty write failed"})
	rw := doMessage(t, messagingMux(h, generousLimiter()), "s-lead", `{"from":"s-other","text":"hi"}`)
	if rw.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d: %s", rw.Code, rw.Body.String())
	}
	if msg := errorText(t, rw); msg != "agent failed to deliver message" {
		t.Errorf("expected generic delivery error, got %q", msg)
	}
}

// Agent-reported errors keep their status code but never their text.
func TestSendAgentMessage_RPCErrorTextNotLeaked(t *testing.T) {
	const secret = "secret-agent-detail /home/someone/.config"
	cases := []struct {
		code   int
		status int
		msg    string
	}{
		{hub.RPCErrNotFound, http.StatusNotFound, "session not found by agent"},
		{hub.RPCErrFailedPrecondition, http.StatusConflict, "session cannot accept input"},
		{hub.RPCErrInvalidArgument, http.StatusBadRequest, "agent rejected the message"},
		{hub.RPCErrInternal, http.StatusBadGateway, "agent failed to deliver message"},
	}
	for _, tc := range cases {
		h, _ := setupTwoAgents(t, &hub.RPCError{Code: tc.code, Message: secret})
		rw := doMessage(t, messagingMux(h, generousLimiter()), "s-lead", `{"from":"s-other","text":"hi"}`)
		if rw.Code != tc.status {
			t.Errorf("rpc code %d: expected %d, got %d: %s", tc.code, tc.status, rw.Code, rw.Body.String())
		}
		if strings.Contains(rw.Body.String(), secret) {
			t.Errorf("rpc code %d: response leaks agent error text: %s", tc.code, rw.Body.String())
		}
		if msg := errorText(t, rw); msg != tc.msg {
			t.Errorf("rpc code %d: expected message %q, got %q", tc.code, tc.msg, msg)
		}
	}
}

// logCapture is a mutex-guarded log sink. Hub and fake-agent goroutines may
// still be logging while a test reads it, so all access goes through the lock.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// String returns a snapshot of everything logged so far.
func (c *logCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// captureSlog routes slog.Default to a JSON log capture for the rest of the
// test. Tests using it must not be parallel: slog.Default is process-global.
func captureSlog(t *testing.T) *logCapture {
	t.Helper()
	c := &logCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(c, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return c
}

// findLogRecord returns the first JSON log record with the given message.
func findLogRecord(t *testing.T, logs *logCapture, msg string) map[string]any {
	t.Helper()
	snapshot := logs.String()
	for _, line := range strings.Split(strings.TrimSpace(snapshot), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if rec["msg"] == msg {
			return rec
		}
	}
	t.Fatalf("no log record %q in:\n%s", msg, snapshot)
	return nil
}

// The agent's error text is withheld from clients but logged, with the RPC code.
func TestSendAgentMessage_DeliveryFailureLogged(t *testing.T) {
	logs := captureSlog(t)
	const detail = "pty write failed: secret-agent-detail"
	h, _ := setupTwoAgents(t, &hub.RPCError{Code: hub.RPCErrFailedPrecondition, Message: detail})
	rw := doMessage(t, messagingMux(h, generousLimiter()), "s-lead", `{"from":"s-other","text":"hi"}`)
	if rw.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rw.Code, rw.Body.String())
	}

	rec := findLogRecord(t, logs, "agent message delivery failed")
	if rec["agent"] != "agent-a" {
		t.Errorf("agent = %v, want agent-a", rec["agent"])
	}
	if rec["session_id"] != "s-lead" {
		t.Errorf("session_id = %v, want s-lead", rec["session_id"])
	}
	if code, _ := rec["rpc_code"].(float64); int(code) != hub.RPCErrFailedPrecondition {
		t.Errorf("rpc_code = %v, want %d", rec["rpc_code"], hub.RPCErrFailedPrecondition)
	}
	if rec["error"] != detail {
		t.Errorf("error = %v, want %q", rec["error"], detail)
	}
	if _, ok := rec["error_truncated"]; ok {
		t.Errorf("short error should not be marked truncated: %v", rec)
	}
}

func TestSendAgentMessage_LongDeliveryErrorTruncatedInLog(t *testing.T) {
	logs := captureSlog(t)
	long := strings.Repeat("x", 10*maxLoggedAgentErrorLen)
	h, _ := setupTwoAgents(t, &hub.RPCError{Code: hub.RPCErrInternal, Message: long})
	rw := doMessage(t, messagingMux(h, generousLimiter()), "s-lead", `{"from":"s-other","text":"hi"}`)
	if rw.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d: %s", rw.Code, rw.Body.String())
	}

	rec := findLogRecord(t, logs, "agent message delivery failed")
	got, _ := rec["error"].(string)
	if got != long[:maxLoggedAgentErrorLen] {
		t.Errorf("logged error has %d bytes, want first %d bytes of the agent text", len(got), maxLoggedAgentErrorLen)
	}
	if rec["error_truncated"] != true {
		t.Errorf("error_truncated = %v, want true", rec["error_truncated"])
	}
	if code, _ := rec["rpc_code"].(float64); int(code) != hub.RPCErrInternal {
		t.Errorf("rpc_code = %v, want %d", rec["rpc_code"], hub.RPCErrInternal)
	}
}

func TestAgentErrorLogAttrs_TruncatesOnRuneBoundary(t *testing.T) {
	// 255 ASCII bytes then a 3-byte rune straddling the 256-byte cap.
	msg := strings.Repeat("a", maxLoggedAgentErrorLen-1) + "€" + "tail"
	attrs := agentErrorLogAttrs(errors.New(msg))
	if len(attrs) < 2 || attrs[0] != "error" {
		t.Fatalf("unexpected attrs %v", attrs)
	}
	got := attrs[1].(string)
	if got != strings.Repeat("a", maxLoggedAgentErrorLen-1) {
		t.Errorf("expected cut before the split rune, got %d bytes", len(got))
	}
	for i := 0; i < len(attrs); i += 2 {
		if attrs[i] == "rpc_code" {
			t.Errorf("plain error must not carry rpc_code: %v", attrs)
		}
	}
}

// A listSessions call that outlives its timeout is reported as "agent timeout".
// The per-call timeout (listAllSessionsTimeout, 5s) is a shared const, so the
// call is bounded here by a 1s fan-out deadline instead (long enough for the
// healthy agent on a loaded runner): the per-call context derives from it and
// expires with context.DeadlineExceeded. The elapsed bound stays under 5s so
// the fan-out deadline, not listAllSessionsTimeout, must be what cut the call.
func TestFanOutListSessions_TimeoutReported(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, sessionsHandler(cadenceSessions, nil))
	release := make(chan struct{})
	connectFakeAgent(t, h, wsURL, "agent-slow", otherProfiles, func(string, json.RawMessage) (any, *hub.RPCError) {
		<-release
		return map[string]any{"sessions": []wireSession{}}, nil
	})
	t.Cleanup(func() { close(release) })

	start := time.Now()
	out := fanOutListSessions(context.Background(), h, fanOutOptions{deadline: time.Second})
	results, errs := out.results, out.errs
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("fan-out took %v, expected it to stop at the deadline", elapsed)
	}
	if len(results) != 1 || results[0].agentName != "agent-a" {
		t.Errorf("expected results from agent-a only, got %+v", results)
	}
	want := []agentFanOutError{{AgentName: "agent-slow", Error: "agent timeout"}}
	if len(errs) != 1 || errs[0] != want[0] {
		t.Errorf("errs = %+v, want %+v", errs, want)
	}
}

func TestFanOutCallError(t *testing.T) {
	tests := []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "agent timeout"},
		{fmt.Errorf("write request: %w", context.DeadlineExceeded), "agent timeout"},
		{context.Canceled, "agent request failed"},
		{&hub.CallError{RPCError: &hub.RPCError{Code: hub.RPCErrInternal, Message: "boom"}}, "agent request failed"},
		{errors.New("agent offline"), "agent request failed"},
	}
	for _, tt := range tests {
		if got := fanOutCallError(tt.err); got != tt.want {
			t.Errorf("fanOutCallError(%v) = %q, want %q", tt.err, got, tt.want)
		}
	}
}

func TestSendAgentMessage_PTYNotFoundReturns404(t *testing.T) {
	h, _ := setupTwoAgents(t, &hub.RPCError{Code: hub.RPCErrNotFound, Message: "pty session not found"})
	rw := doMessage(t, messagingMux(h, generousLimiter()), "s-lead", `{"from":"s-other","text":"hi"}`)
	if rw.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rw.Code, rw.Body.String())
	}
}

func TestSendAgentMessage_SenderRateLimit(t *testing.T) {
	h, _ := setupTwoAgents(t, nil)
	limits := newMessageLimiter()
	now := time.Unix(1000, 0)
	limits.now = func() time.Time { return now }
	mux := messagingMux(h, limits)

	// Alternate targets so only the sender bucket (burst 5) is exhausted.
	targets := []string{"s-lead", "s-wt"}
	for i := 0; i < 5; i++ {
		if rw := doMessage(t, mux, targets[i%2], `{"from":"s-other","text":"hi"}`); rw.Code != http.StatusAccepted {
			t.Fatalf("message %d: expected 202, got %d: %s", i, rw.Code, rw.Body.String())
		}
	}
	rw := doMessage(t, mux, "s-lead", `{"from":"s-other","text":"hi"}`)
	if rw.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rw.Code)
	}
	// A different sender is unaffected.
	if rw := doMessage(t, mux, "s-lead", `{"from":"s-wt","text":"hi"}`); rw.Code != http.StatusAccepted {
		t.Fatalf("other sender: expected 202, got %d", rw.Code)
	}
	// Refill: one token every 6s.
	now = now.Add(6 * time.Second)
	if rw := doMessage(t, mux, "s-lead", `{"from":"s-other","text":"hi"}`); rw.Code != http.StatusAccepted {
		t.Fatalf("after refill: expected 202, got %d", rw.Code)
	}
}

func TestSendAgentMessage_TargetRateLimit(t *testing.T) {
	h, _ := setupTwoAgents(t, nil)
	limits := newMessageLimiter()
	now := time.Unix(1000, 0)
	limits.now = func() time.Time { return now }
	mux := messagingMux(h, limits)

	// Distinct anonymous senders (one per IP) so only the target bucket
	// (burst 10) is exhausted.
	for i := 0; i < 10; i++ {
		ip := "192.0.2." + strconv.Itoa(10+i)
		if rw := doMessageFromIP(t, mux, ip, "s-lead", `{"text":"hi"}`); rw.Code != http.StatusAccepted {
			t.Fatalf("message %d: expected 202, got %d", i, rw.Code)
		}
	}
	rw := doMessageFromIP(t, mux, "192.0.2.99", "s-lead", `{"text":"hi"}`)
	if rw.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rw.Code)
	}
	if !strings.Contains(rw.Body.String(), "target") {
		t.Errorf("expected target limit message, got %s", rw.Body.String())
	}
}

func TestSendAgentMessage_RotatingFromHitsIPLimit(t *testing.T) {
	h, _ := setupTwoAgents(t, nil)
	limits := generousLimiter()
	limits.ip = newKeyedLimiter(rate.Every(time.Hour), 3, 100)
	mux := messagingMux(h, limits)

	// Three different declared senders from one IP: the IP bucket (burst 3)
	// is shared, so a fourth sender is throttled.
	for i, from := range []string{"s-other", "s-wt", "s-stopped"} {
		if rw := doMessage(t, mux, "s-lead", `{"from":"`+from+`","text":"hi"}`); rw.Code != http.StatusAccepted {
			t.Fatalf("message %d: expected 202, got %d: %s", i, rw.Code, rw.Body.String())
		}
	}
	if rw := doMessage(t, mux, "s-wt", `{"from":"s-lead","text":"hi"}`); rw.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rw.Code)
	}
	// Another IP is unaffected.
	if rw := doMessageFromIP(t, mux, "198.51.100.7", "s-wt", `{"from":"s-lead","text":"hi"}`); rw.Code != http.StatusAccepted {
		t.Fatalf("other IP: expected 202, got %d", rw.Code)
	}
}

func TestSendAgentMessage_ExactlyMaxTextAccepted(t *testing.T) {
	h, calls := setupTwoAgents(t, nil)
	text := strings.Repeat("a", MaxAgentMessageTextSize)
	rw := doMessage(t, messagingMux(h, generousLimiter()), "s-lead", `{"from":"s-other","text":"`+text+`"}`)
	if rw.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rw.Code, rw.Body.String())
	}
	if sends := sendInputs(calls); len(sends) != 2 || sends[0].Params["text"] != "[agent message from s-other] "+text {
		t.Fatalf("unexpected sends: %d", len(sends))
	}
}

func TestSendAgentMessage_RefusesShellSession(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	_, calls := connectFakeAgent(t, h, wsURL, "agent-a", map[string]hub.ProfileInfo{
		"cadence": {Type: "agent"},
		"sh":      {Type: "shell"},
	}, sessionsHandler([]wireSession{
		{ID: "s-agent", Name: "a", AgentProfile: "cadence", State: "running"},
		{ID: "s-shell", Name: "b", AgentProfile: "sh", State: "running"},
		{ID: "s-orphan", Name: "c", AgentProfile: "unregistered", State: "running"},
	}, nil))

	rw := doMessage(t, messagingMux(h, generousLimiter()), "s-shell", `{"from":"s-agent","text":"hi; rm -rf /"}`)
	if rw.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rw.Code, rw.Body.String())
	}
	if msg := errorText(t, rw); !strings.Contains(msg, "shell session") {
		t.Errorf("unexpected error %q", msg)
	}

	// A profile the agent never registered fails closed.
	rw = doMessage(t, messagingMux(h, generousLimiter()), "s-orphan", `{"from":"s-agent","text":"hi"}`)
	if rw.Code != http.StatusForbidden {
		t.Fatalf("unregistered profile: expected 403, got %d: %s", rw.Code, rw.Body.String())
	}
	if msg := errorText(t, rw); !strings.Contains(msg, "cannot determine session type") {
		t.Errorf("unexpected error %q", msg)
	}
	if sends := sendInputs(calls); len(sends) != 0 {
		t.Fatalf("shell/unknown sessions must not receive input, got %+v", sends)
	}
}

// Agent-supplied listSessions metadata (profile name, state) must not be
// reflected into 403/409 messages; unknown states become "unknown". (Profile
// types are already validated at registration; knownLabel guards them too.)
func TestSendAgentMessage_AgentMetadataNotReflected(t *testing.T) {
	const inj = "INJECTED-secret-agent-detail"
	h, wsURL := newMessagingTestHub(t)
	_, calls := connectFakeAgent(t, h, wsURL, "agent-a", map[string]hub.ProfileInfo{
		"cadence": {Type: "agent"},
	}, sessionsHandler([]wireSession{
		{ID: "s-from", Name: "a", AgentProfile: "cadence", State: "running"},
		{ID: "s-unreg", Name: "c", AgentProfile: inj, State: "running"},
		{ID: "s-odd-state", Name: "d", AgentProfile: "cadence", State: inj},
		{ID: "s-stopped", Name: "e", AgentProfile: "cadence", State: "stopped"},
	}, nil))
	mux := messagingMux(h, generousLimiter())

	cases := []struct {
		id     string
		status int
		msg    string
	}{
		{"s-unreg", http.StatusForbidden, "cannot determine session type: the session's profile is not registered by agent agent-a"},
		{"s-odd-state", http.StatusConflict, "session is not running (state: unknown)"},
		{"s-stopped", http.StatusConflict, "session is not running (state: stopped)"},
	}
	for _, tc := range cases {
		rw := doMessage(t, mux, tc.id, `{"from":"s-from","text":"hi"}`)
		if rw.Code != tc.status {
			t.Errorf("%s: expected %d, got %d: %s", tc.id, tc.status, rw.Code, rw.Body.String())
		}
		if strings.Contains(rw.Body.String(), "INJECTED") {
			t.Errorf("%s: response reflects agent-supplied text: %s", tc.id, rw.Body.String())
		}
		if msg := errorText(t, rw); msg != tc.msg {
			t.Errorf("%s: expected %q, got %q", tc.id, tc.msg, msg)
		}
	}
	if sends := sendInputs(calls); len(sends) != 0 {
		t.Fatalf("refused sessions must not receive input, got %+v", sends)
	}
}

func TestKnownLabel(t *testing.T) {
	if got := knownLabel("shell", knownProfileTypes); got != "shell" {
		t.Errorf("known type: got %q", got)
	}
	if got := knownLabel("rm -rf /", knownProfileTypes); got != "unknown" {
		t.Errorf("unknown type: got %q", got)
	}
	if got := knownLabel("", knownSessionStates); got != "unknown" {
		t.Errorf("empty state: got %q", got)
	}
}

func TestSendAgentMessage_UnreachableAgentReturns502(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, sessionsHandler(cadenceSessions, nil))
	connectFakeAgent(t, h, wsURL, "agent-broken", otherProfiles, func(string, json.RawMessage) (any, *hub.RPCError) {
		return nil, &hub.RPCError{Code: hub.RPCErrInternal, Message: "boom"}
	})

	rw := doMessage(t, messagingMux(h, generousLimiter()), "s-elsewhere", `{"text":"hi"}`)
	if rw.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d: %s", rw.Code, rw.Body.String())
	}
	if msg := errorText(t, rw); !strings.Contains(msg, "agent-broken") {
		t.Errorf("error should name the unreachable agent, got %q", msg)
	} else if strings.Contains(msg, "boom") {
		t.Errorf("error leaks agent RPC text: %q", msg)
	}

	// An unverifiable sender is also a 502, not a 403.
	rw = doMessage(t, messagingMux(h, generousLimiter()), "s-lead", `{"from":"s-elsewhere","text":"hi"}`)
	if rw.Code != http.StatusBadGateway {
		t.Fatalf("sender: expected 502, got %d: %s", rw.Code, rw.Body.String())
	}
}

func TestSendAgentMessage_InvalidListSessionsPayload(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	connectFakeAgent(t, h, wsURL, "agent-bad", otherProfiles, func(method string, _ json.RawMessage) (any, *hub.RPCError) {
		return map[string]any{"sessions": "not-a-list"}, nil
	})
	code, resp := doDiscovery(t, messagingMux(h, generousLimiter()), "")
	if code != http.StatusOK || len(resp.Errors) != 1 || resp.Errors[0].Error != "invalid listSessions response" {
		t.Fatalf("got %d %+v", code, resp)
	}
	rw := doMessage(t, messagingMux(h, generousLimiter()), "s-any", `{"text":"hi"}`)
	if rw.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d: %s", rw.Code, rw.Body.String())
	}
}

func TestSendAgentMessage_SubmitFailureIsPartialDelivery(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	base := sessionsHandler(cadenceSessions, nil)
	_, calls := connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, func(method string, params json.RawMessage) (any, *hub.RPCError) {
		if method == "sendInput" {
			var p struct {
				Text string `json:"text"`
			}
			json.Unmarshal(params, &p)
			if p.Text == "\r" {
				return nil, &hub.RPCError{Code: hub.RPCErrInternal, Message: "pty write failed"}
			}
		}
		return base(method, params)
	})

	rw := doMessage(t, messagingMux(h, generousLimiter()), "s-lead", `{"from":"s-wt","text":"hi"}`)
	if rw.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d: %s", rw.Code, rw.Body.String())
	}
	if msg := errorText(t, rw); !strings.Contains(msg, "partially delivered") {
		t.Errorf("unexpected error %q", msg)
	}
	if n := len(sendInputs(calls)); n != 2 {
		t.Fatalf("expected text then submit attempt, got %d sendInput calls", n)
	}
}

func TestSendAgentMessage_StopsFanOutOnceFound(t *testing.T) {
	h, wsURL := newMessagingTestHub(t)
	connectFakeAgent(t, h, wsURL, "agent-a", cadenceProfiles, sessionsHandler(cadenceSessions, nil))
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	connectFakeAgent(t, h, wsURL, "agent-slow", otherProfiles, func(method string, _ json.RawMessage) (any, *hub.RPCError) {
		<-release // never answers during the test
		return nil, nil
	})

	start := time.Now()
	rw := doMessage(t, messagingMux(h, generousLimiter()), "s-lead", `{"from":"s-wt","text":"hi"}`)
	if rw.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rw.Code, rw.Body.String())
	}
	// Without the early stop this would wait for the 5s per-agent timeout.
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("send took %v; fan-out should stop once target and sender are found", d)
	}
}
