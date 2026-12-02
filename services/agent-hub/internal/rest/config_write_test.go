package rest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/audit"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/config"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/redact"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/rest"
)

const (
	cwAPIToken   = "read-tok"
	cwAgentToken = "agent-tok"
	cwAdminToken = "admin-write-token-0123456789abcdef0123"
	cwAdminEnv   = "TEST_HUB_CFGWRITE_ADMIN_TOKEN"
	rawSecret    = "RAW-HUB-SECRET-1234"
)

// fakeConfigAgent simulates an agentd with an on-disk raw config. It resolves
// [REDACTED] placeholders against the raw config like agentd does, keeps one
// backup, and returns redacted views.
type fakeConfigAgent struct {
	mu        sync.Mutex
	raw       map[string]any
	backup    map[string]any
	sessions  []map[string]any
	listErr   bool
	hangWrite bool              // never answer writeConfig (simulates a lost response)
	gotWrite  []json.RawMessage // params received by writeConfig
	writes    int
}

func (f *fakeConfigAgent) handle(req hub.Request) *hub.Response {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch req.Method {
	case "ping":
		r, _ := hub.NewResponse(req.ID, map[string]bool{"pong": true})
		return r
	case "listSessions":
		if f.listErr {
			return hub.NewErrorResponse(req.ID, hub.RPCErrInternal, "boom")
		}
		r, _ := hub.NewResponse(req.ID, map[string]any{"sessions": f.sessions})
		return r
	case "writeConfig":
		if f.hangWrite {
			f.writes++
			return nil
		}
		f.gotWrite = append(f.gotWrite, append(json.RawMessage(nil), req.Params...))
		var p struct {
			Config map[string]any `json:"config"`
		}
		_ = json.Unmarshal(req.Params, &p)
		merged, ok := resolvePlaceholders(p.Config, f.raw)
		if !ok {
			return hub.NewErrorResponse(req.ID, hub.RPCErrInvalidArgument, "[REDACTED] placeholder has no stored value")
		}
		f.backup, f.raw = f.raw, merged
		f.writes++
		r, _ := hub.NewResponse(req.ID, map[string]any{"ok": true, "backup_created": true, "restart_required": true, "config": redact.Tree(f.raw)})
		return r
	case "revertConfig":
		if f.backup == nil {
			return hub.NewErrorResponse(req.ID, hub.RPCErrNotFound, "no config backup")
		}
		f.raw, f.backup = f.backup, f.raw
		r, _ := hub.NewResponse(req.ID, map[string]any{"ok": true, "backup_created": true, "restart_required": true, "config": redact.Tree(f.raw)})
		return r
	}
	return hub.NewErrorResponse(req.ID, -32601, "method not found")
}

func (f *fakeConfigAgent) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}

func waitTick() { time.Sleep(10 * time.Millisecond) }

func resolvePlaceholders(sub, raw map[string]any) (map[string]any, bool) {
	out := map[string]any{}
	for k, v := range sub {
		switch t := v.(type) {
		case map[string]any:
			rm, _ := raw[k].(map[string]any)
			m, ok := resolvePlaceholders(t, rm)
			if !ok {
				return nil, false
			}
			out[k] = m
		case string:
			if t == redact.Placeholder {
				rv, ok := raw[k]
				if !ok {
					return nil, false
				}
				out[k] = rv
				continue
			}
			out[k] = t
		default:
			out[k] = v
		}
	}
	return out, true
}

func (f *fakeConfigAgent) connect(t *testing.T, baseURL, name string) {
	t.Helper()
	cfgJSON, _ := json.Marshal(redact.Tree(f.raw))
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/ws/agent"
	ctx := context.Background()
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + cwAgentToken}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close(websocket.StatusNormalClosure, "done") })
	req, _ := hub.NewRequest("reg-1", "register", &hub.RegisterParams{Name: name, Config: cfgJSON})
	data, _ := json.Marshal(req)
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatalf("ack: %v", err)
	}
	go func() {
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var req hub.Request
			_ = json.Unmarshal(data, &req)
			resp := f.handle(req)
			if resp == nil {
				continue
			}
			out, _ := json.Marshal(resp)
			_ = conn.Write(context.Background(), websocket.MessageText, out)
		}
	}()
}

func newFakeConfigAgent(allow bool) *fakeConfigAgent {
	return &fakeConfigAgent{raw: map[string]any{
		"hub":      map[string]any{"url": "wss://hub.example/ws/agent", "token": rawSecret, "allow_config_write": allow},
		"log":      map[string]any{"level": "info"},
		"profiles": map[string]any{"p": map[string]any{"command": "claude"}},
	}}
}

type cwEnv struct {
	h       *hub.Hub
	baseURL string
	audit   string
	store   *audit.Store
}

func startConfigWriteServer(t *testing.T, withPrincipals bool) *cwEnv {
	return startConfigWriteServerTok(t, withPrincipals, cwAdminToken)
}

func startConfigWriteServerTok(t *testing.T, withPrincipals bool, adminToken string) *cwEnv {
	return startConfigWriteServerCfg(t, withPrincipals, adminToken, nil)
}

// startConfigWriteServerCfg is startConfigWriteServerTok with a hook to
// adjust the hub config before the server starts.
func startConfigWriteServerCfg(t *testing.T, withPrincipals bool, adminToken string, mutate func(*config.Config)) *cwEnv {
	t.Helper()
	t.Setenv(cwAdminEnv, adminToken)
	cfg := testConfig(cwAPIToken, cwAgentToken)
	if mutate != nil {
		mutate(cfg)
	}
	env := &cwEnv{audit: filepath.Join(t.TempDir(), "audit", "config-writes.jsonl")}
	var opts []rest.Option
	if withPrincipals {
		cfg.ConfigWrite.Principals = []config.PrincipalConfig{{Name: "alice", TokenEnvVar: cwAdminEnv}}
		cfg.Audit.Path = env.audit
		store, err := audit.Open(env.audit)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		env.store = store
		opts = append(opts, rest.WithAuditStore(store))
	}
	h := hub.New(cfg.Heartbeat.Interval, cfg.Heartbeat.Timeout, cfg.Heartbeat.KeepaliveInterval, cfg.AgentTTL, 0)
	h.Start()
	t.Cleanup(h.Stop)
	srv := rest.New(h, cfg, opts...)
	go srv.Start()
	t.Cleanup(srv.Stop)
	env.h = h
	env.baseURL = waitForServer(t, srv)
	return env
}

func waitForServer(t *testing.T, srv *rest.Server) string {
	t.Helper()
	for i := 0; i < 200; i++ {
		if a := srv.Addr(); a != "" && !strings.HasSuffix(a, ":0") {
			if resp, err := http.Get("http://" + a + "/api/v1/agents"); err == nil {
				resp.Body.Close()
				return "http://" + a
			}
		}
		waitTick()
	}
	t.Fatal("server did not start")
	return ""
}

func doJSON(t *testing.T, method, url, token string, body any) (int, map[string]any, string) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		switch b := body.(type) {
		case string:
			rdr = strings.NewReader(b)
		default:
			buf, _ := json.Marshal(b)
			rdr = bytes.NewReader(buf)
		}
	}
	req, _ := http.NewRequest(method, url, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, string(raw)
}

// readAudit reads the change log and the denied log raw and returns their
// records merged in time order.
func readAudit(t *testing.T, path string) []audit.Record {
	t.Helper()
	var out []audit.Record
	for _, p := range []string{path, path + audit.DeniedSuffix} {
		data, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) && p != path {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte(rawSecret)) || bytes.Contains(data, []byte("NEW-ROTATED-SECRET")) {
			t.Fatalf("audit log contains raw secret: %s", data)
		}
		for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var r audit.Record
			if err := json.Unmarshal(line, &r); err != nil {
				t.Fatalf("bad audit line %q: %v", line, err)
			}
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out
}

// editedConfig is the redacted view with log.level changed: what a UI sends.
func editedConfig(level string) map[string]any {
	return map[string]any{
		"hub":      map[string]any{"url": "wss://hub.example/ws/agent", "token": redact.Placeholder, "allow_config_write": true},
		"log":      map[string]any{"level": level},
		"profiles": map[string]any{"p": map[string]any{"command": "claude"}},
	}
}

// A denied write records the resolved client IP: the forwarded address when
// the peer (127.0.0.1 here) is a trusted proxy, the peer itself otherwise.
func TestConfigWrite_DeniedAuditRecordsClientIP(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trusted []string
		want    string
	}{
		{"trusted proxy", []string{"127.0.0.1"}, "203.0.113.9"},
		{"untrusted peer", nil, "127.0.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := startConfigWriteServerCfg(t, true, cwAdminToken, func(c *config.Config) {
				nets, err := config.ParseTrustedProxies(tc.trusted)
				if err != nil {
					t.Fatal(err)
				}
				c.TrustedProxyNets = nets
			})
			buf, _ := json.Marshal(map[string]any{"config": editedConfig("debug")})
			req, _ := http.NewRequest("PUT", env.baseURL+"/api/v1/agents/a1/config", bytes.NewReader(buf))
			req.Header.Set("Authorization", "Bearer "+cwAPIToken)
			req.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.9")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status %d, want 403", resp.StatusCode)
			}
			recs := readAudit(t, env.audit)
			if len(recs) != 1 || recs[0].RemoteAddr != tc.want {
				t.Fatalf("records %+v, want one with remote_addr %q", recs, tc.want)
			}
		})
	}
}

func TestConfigWrite_Authz(t *testing.T) {
	env := startConfigWriteServer(t, true)
	fa := newFakeConfigAgent(true)
	fa.connect(t, env.baseURL, "a1")
	waitForAgent(t, env.h, "a1")
	url := env.baseURL + "/api/v1/agents/a1/config"
	body := map[string]any{"config": editedConfig("debug")}

	for _, tc := range []struct {
		name, method, url, token string
		want                     int
	}{
		{"write no token", "PUT", url, "", 401},
		{"write bad token", "PUT", url, "nope", 401},
		{"write read token", "PUT", url, cwAPIToken, 403},
		{"revert no token", "POST", url + "/revert", "", 401},
		{"revert read token", "POST", url + "/revert", cwAPIToken, 403},
	} {
		if code, _, raw := doJSON(t, tc.method, tc.url, tc.token, body); code != tc.want {
			t.Errorf("%s: got %d want %d (%s)", tc.name, code, tc.want, raw)
		}
	}
	if fa.writeCount() != 0 {
		t.Fatalf("unauthorized calls reached agentd: %d writes", fa.writes)
	}
	// The two 403s are audited as denied; the 401s are not. No body is written.
	recs := readAudit(t, env.audit)
	if len(recs) != 2 {
		t.Fatalf("want 2 denied records, got %+v", recs)
	}
	for i, action := range []string{audit.ActionWrite, audit.ActionRevert} {
		r := recs[i]
		if r.Outcome != audit.OutcomeDenied || r.Reason != audit.ReasonNotAllowed || r.Action != action ||
			r.Principal != audit.PrincipalReadToken || r.Agent != "a1" || r.RemoteAddr == "" || len(r.Diff) != 0 {
			t.Fatalf("denied record %d: %+v", i, r)
		}
	}
	// The agent name on a 403 is unvalidated URL input: capped; the remote
	// address is recorded without its port.
	if recs[0].RemoteAddr != "127.0.0.1" {
		t.Errorf("remote_addr = %q", recs[0].RemoteAddr)
	}
	long := strings.Repeat("n", 5000)
	if code, _, _ := doJSON(t, "PUT", env.baseURL+"/api/v1/agents/"+long+"/config", cwAPIToken, body); code != 403 {
		t.Fatalf("long name: %d", code)
	}
	recs = readAudit(t, env.audit)
	if len(recs) != 3 || recs[2].Agent != strings.Repeat("n", 128) {
		t.Fatalf("long agent name not capped: len=%d", len(recs[len(recs)-1].Agent))
	}
	// Denied records go to the denied log only; the change log stays empty.
	data, err := os.ReadFile(env.audit + audit.DeniedSuffix)
	if err != nil || bytes.Count(data, []byte("\n")) != 3 {
		t.Fatalf("denied log: %v %q", err, data)
	}
	if bytes.Contains(data, []byte("debug")) || bytes.Contains(data, []byte(`"`+cwAPIToken+`"`)) {
		t.Fatalf("denied record leaked request body or token: %s", data)
	}
	if chg, err := os.ReadFile(env.audit); err != nil || len(chg) != 0 {
		t.Fatalf("denied records reached the change log: %v %q", err, chg)
	}
	// Write principal tokens do not grant read access (separate tier).
	if code, _, _ := doJSON(t, "GET", url, cwAdminToken, nil); code != 401 {
		t.Errorf("write token on read endpoint: got %d want 401", code)
	}
	// Authorized principal succeeds.
	code, m, raw := doJSON(t, "PUT", url, cwAdminToken, body)
	if code != 200 || m["ok"] != true || m["restart_required"] != true {
		t.Fatalf("authorized write: %d %s", code, raw)
	}
	// Read endpoint still works with the read token.
	if code, _, _ := doJSON(t, "GET", url, cwAPIToken, nil); code != 200 {
		t.Errorf("read: %d", code)
	}
}

func TestConfigWrite_NotEnabled(t *testing.T) {
	env := startConfigWriteServer(t, false)
	fa := newFakeConfigAgent(true)
	fa.connect(t, env.baseURL, "a1")
	waitForAgent(t, env.h, "a1")
	code, _, raw := doJSON(t, "PUT", env.baseURL+"/api/v1/agents/a1/config", cwAPIToken, map[string]any{"config": editedConfig("debug")})
	if code != 403 || !strings.Contains(raw, "not enabled") {
		t.Fatalf("got %d %s", code, raw)
	}
	if code, _, _ := doJSON(t, "PUT", env.baseURL+"/api/v1/agents/a1/config", "", nil); code != 401 {
		t.Fatalf("no token: %d", code)
	}
}

func TestConfigWrite_RedactionRoundTripAndAudit(t *testing.T) {
	env := startConfigWriteServer(t, true)
	fa := newFakeConfigAgent(true)
	fa.connect(t, env.baseURL, "a1")
	waitForAgent(t, env.h, "a1")
	url := env.baseURL + "/api/v1/agents/a1/config"

	code, m, raw := doJSON(t, "PUT", url, cwAdminToken, map[string]any{"config": editedConfig("debug")})
	if code != 200 {
		t.Fatalf("write: %d %s", code, raw)
	}
	if strings.Contains(raw, rawSecret) {
		t.Fatalf("response leaks raw secret: %s", raw)
	}
	// Unchanged secret preserved on disk; placeholder passed through for agentd
	// to resolve, never resolved or stored by the hub.
	fa.mu.Lock()
	gotTok := fa.raw["hub"].(map[string]any)["token"]
	sent := string(fa.gotWrite[0])
	fa.mu.Unlock()
	if gotTok != rawSecret {
		t.Fatalf("secret not preserved: %v", gotTok)
	}
	if strings.Contains(sent, rawSecret) {
		t.Fatalf("hub sent raw secret to agentd: %s", sent)
	}
	if !strings.Contains(sent, `"config":`) {
		t.Fatalf("unexpected params: %s", sent)
	}
	diff, _ := m["redacted_diff"].([]any)
	if len(diff) != 1 || !strings.Contains(raw, `"path":["log","level"]`) {
		t.Fatalf("diff: %s", raw)
	}

	// Rotating a secret is audited as a secret change without its value.
	rot := editedConfig("debug")
	rot["hub"].(map[string]any)["token"] = "NEW-ROTATED-SECRET"
	code, _, raw = doJSON(t, "PUT", url, cwAdminToken, map[string]any{"config": rot})
	if code != 200 || strings.Contains(raw, "NEW-ROTATED-SECRET") {
		t.Fatalf("rotate: %d %s", code, raw)
	}

	// Orphan placeholder -> 400 from agentd, audited as failed.
	orphan := editedConfig("debug")
	orphan["vault"] = map[string]any{"secret_id": redact.Placeholder}
	code, _, raw = doJSON(t, "PUT", url, cwAdminToken, map[string]any{"config": orphan})
	if code != 400 {
		t.Fatalf("orphan placeholder: %d %s", code, raw)
	}

	// Revert.
	code, m, raw = doJSON(t, "POST", url+"/revert", cwAdminToken, nil)
	if code != 200 || m["ok"] != true {
		t.Fatalf("revert: %d %s", code, raw)
	}

	recs := readAudit(t, env.audit)
	var outcomes []string
	for _, r := range recs {
		outcomes = append(outcomes, r.Action+":"+r.Outcome)
		if r.Principal != "alice" || r.Agent != "a1" || r.ID == "" || r.Time.IsZero() {
			t.Errorf("record missing identity fields: %+v", r)
		}
	}
	want := "write:attempted write:succeeded write:attempted write:succeeded write:attempted write:failed revert:attempted revert:succeeded"
	if got := strings.Join(outcomes, " "); got != want {
		t.Fatalf("audit outcomes:\n got %s\nwant %s", got, want)
	}
	if recs[0].ID != recs[1].ID {
		t.Error("attempted/succeeded records should share an ID")
	}
	if d := recs[1].Diff; len(d) != 1 || d[0].Op != audit.OpChanged || d[0].Old != "info" || d[0].New != "debug" {
		t.Errorf("write diff: %+v", d)
	}
	if d := recs[3].Diff; len(d) != 1 || !d[0].Secret || d[0].New != redact.Placeholder {
		t.Errorf("rotation diff: %+v", d)
	}
	if recs[5].Error == "" {
		t.Error("failed record should carry the error")
	}
	// Revert goes back to the pre-rotation config: only the secret differs,
	// which redacted views cannot show, so the diff is empty.
	if recs[7].Action != audit.ActionRevert {
		t.Errorf("revert record: %+v", recs[7])
	}

	// Audit file is private.
	if st, err := os.Stat(env.audit); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("audit mode: %v %v", st.Mode().Perm(), err)
	}
	// Hub-side read helper.
	got, err := env.store.List("a1", 2)
	if err != nil || len(got) != 2 || got[1].Action != audit.ActionRevert {
		t.Errorf("List: %+v %v", got, err)
	}
}

func TestConfigWrite_LiveSessionGuard(t *testing.T) {
	env := startConfigWriteServer(t, true)
	fa := newFakeConfigAgent(true)
	fa.sessions = []map[string]any{
		{"id": "s1", "name": "lead-1", "state": "running"},
		{"id": "s2", "name": "lead-2", "state": "creating"},
		{"id": "s3", "name": "old", "state": "stopped"},
	}
	fa.connect(t, env.baseURL, "a1")
	waitForAgent(t, env.h, "a1")
	url := env.baseURL + "/api/v1/agents/a1/config"
	body := map[string]any{"config": editedConfig("debug")}

	// Blocked.
	code, m, raw := doJSON(t, "PUT", url, cwAdminToken, body)
	if code != 409 || m["live_sessions"] != float64(2) || !strings.Contains(raw, "lead-1") || strings.Contains(raw, `"old"`) {
		t.Fatalf("blocked: %d %s", code, raw)
	}
	if code, _, _ := doJSON(t, "POST", url+"/revert", cwAdminToken, nil); code != 409 {
		t.Fatalf("revert blocked: %d", code)
	}
	if fa.writeCount() != 0 {
		t.Fatal("write reached agentd despite live sessions")
	}
	recs := readAudit(t, env.audit)
	if len(recs) != 2 {
		t.Fatalf("refusals should be audited as denied (and only that): %+v", recs)
	}
	for i, action := range []string{audit.ActionWrite, audit.ActionRevert} {
		r := recs[i]
		if r.Outcome != audit.OutcomeDenied || r.Reason != audit.ReasonLiveSessions || r.Action != action ||
			r.Principal != "alice" || r.Agent != "a1" || r.LiveSessions != 2 || r.RemoteAddr == "" || r.Forced {
			t.Fatalf("denied record %d: %+v", i, r)
		}
	}

	// Forced via body and via query.
	body["force"] = true
	if code, _, raw := doJSON(t, "PUT", url, cwAdminToken, body); code != 200 {
		t.Fatalf("forced: %d %s", code, raw)
	}
	if code, _, raw := doJSON(t, "POST", url+"/revert?force=true", cwAdminToken, nil); code != 200 {
		t.Fatalf("forced revert: %d %s", code, raw)
	}
	recs = readAudit(t, env.audit)[2:]
	if len(recs) != 4 || !recs[1].Forced || recs[1].LiveSessions != 2 {
		t.Fatalf("forced audit: %+v", recs)
	}

	// No live sessions.
	fa.mu.Lock()
	fa.sessions = []map[string]any{{"id": "s3", "name": "old", "state": "stopped"}}
	fa.mu.Unlock()
	if code, _, raw := doJSON(t, "PUT", url, cwAdminToken, map[string]any{"config": editedConfig("warn")}); code != 200 {
		t.Fatalf("no sessions: %d %s", code, raw)
	}

	// Probe failure refuses unless forced.
	fa.mu.Lock()
	fa.listErr = true
	fa.mu.Unlock()
	if code, _, raw := doJSON(t, "PUT", url, cwAdminToken, map[string]any{"config": editedConfig("info")}); code != 503 || !strings.Contains(raw, "could not verify") {
		t.Fatalf("probe failure: %d %s", code, raw)
	}
	if code, _, raw := doJSON(t, "PUT", url+"?force=1", cwAdminToken, map[string]any{"config": editedConfig("info")}); code != 200 {
		t.Fatalf("probe failure forced: %d %s", code, raw)
	}
	recs = readAudit(t, env.audit)
	if last := recs[len(recs)-1]; !last.LiveSessionsUnverified || !last.Forced {
		t.Fatalf("forced-through probe failure should be flagged: %+v", last)
	}
	if recs[len(recs)-3].LiveSessionsUnverified {
		t.Fatal("verified probe should not be flagged")
	}
}

func TestConfigWrite_WeakOrReusedTokenDisabled(t *testing.T) {
	// A disabled principal's token is just an unknown token (401), except the
	// read token, which stays a valid read credential (403).
	for name, tc := range map[string]struct {
		tok  string
		want int
	}{
		"short":            {"short-token", 401},
		"equals read":      {cwAPIToken, 403},
		"equals agent tok": {cwAgentToken, 401},
	} {
		tok := tc.tok
		t.Run(name, func(t *testing.T) {
			env := startConfigWriteServerTok(t, true, tok)
			fa := newFakeConfigAgent(true)
			fa.connect(t, env.baseURL, "a1")
			waitForAgent(t, env.h, "a1")
			code, _, raw := doJSON(t, "PUT", env.baseURL+"/api/v1/agents/a1/config", tok, map[string]any{"config": editedConfig("debug")})
			if code != tc.want || fa.writeCount() != 0 {
				t.Fatalf("got %d %s", code, raw)
			}
			recs := readAudit(t, env.audit)
			if tc.want == 401 {
				if len(recs) != 0 {
					t.Fatalf("401 must not be audited: %+v", recs)
				}
				return
			}
			if len(recs) != 1 || recs[0].Outcome != audit.OutcomeDenied || recs[0].Reason != audit.ReasonWritesNotEnabled ||
				recs[0].Principal != audit.PrincipalReadToken || recs[0].Agent != "a1" {
				t.Fatalf("writes-not-enabled should be audited as denied: %+v", recs)
			}
		})
	}
}

func TestConfigWrite_UnknownOutcomeOnTimeout(t *testing.T) {
	defer rest.SetConfigWriteRPCTimeout(300 * time.Millisecond)()
	env := startConfigWriteServer(t, true)
	fa := newFakeConfigAgent(true)
	fa.hangWrite = true
	fa.connect(t, env.baseURL, "a1")
	waitForAgent(t, env.h, "a1")
	url := env.baseURL + "/api/v1/agents/a1/config"
	code, _, raw := doJSON(t, "PUT", url, cwAdminToken, map[string]any{"config": editedConfig("debug")})
	if code != 504 || !strings.Contains(raw, "may or may not") {
		t.Fatalf("timeout: %d %s", code, raw)
	}
	recs := readAudit(t, env.audit)
	if len(recs) != 2 || recs[1].Outcome != audit.OutcomeUnknown {
		t.Fatalf("want attempted+unknown, got %+v", recs)
	}
	// The next change is flagged as diffed against a possibly stale baseline.
	fa.mu.Lock()
	fa.hangWrite = false
	fa.mu.Unlock()
	if code, _, raw := doJSON(t, "PUT", url, cwAdminToken, map[string]any{"config": editedConfig("warn")}); code != 200 {
		t.Fatalf("follow-up: %d %s", code, raw)
	}
	recs = readAudit(t, env.audit)
	if last := recs[len(recs)-1]; last.Outcome != audit.OutcomeSucceeded || !last.BaselineStale {
		t.Fatalf("follow-up record: %+v", last)
	}
}

func TestConfigWrite_AgentStates(t *testing.T) {
	env := startConfigWriteServer(t, true)
	body := map[string]any{"config": editedConfig("debug")}

	// Unknown agent.
	if code, _, _ := doJSON(t, "PUT", env.baseURL+"/api/v1/agents/ghost/config", cwAdminToken, body); code != 404 {
		t.Errorf("unknown: %d", code)
	}

	// Writes disabled on the agentd: refused before any RPC.
	off := newFakeConfigAgent(false)
	off.connect(t, env.baseURL, "locked")
	waitForAgent(t, env.h, "locked")
	code, _, raw := doJSON(t, "PUT", env.baseURL+"/api/v1/agents/locked/config", cwAdminToken, body)
	if code != 409 || !strings.Contains(raw, "allow_config_write") {
		t.Errorf("disabled: %d %s", code, raw)
	}
	if code, _, _ := doJSON(t, "POST", env.baseURL+"/api/v1/agents/locked/config/revert", cwAdminToken, nil); code != 409 {
		t.Errorf("disabled revert: %d", code)
	}
	recs := readAudit(t, env.audit)
	if len(recs) != 2 {
		t.Fatalf("disabled write+revert should be audited as denied: %+v", recs)
	}
	for i, action := range []string{audit.ActionWrite, audit.ActionRevert} {
		if r := recs[i]; r.Outcome != audit.OutcomeDenied || r.Reason != audit.ReasonAgentWritesOff ||
			r.Action != action || r.Agent != "locked" || r.Principal != "alice" {
			t.Errorf("denied record %d: %+v", i, r)
		}
	}

	// Revert with no backup -> 404.
	fresh := newFakeConfigAgent(true)
	fresh.connect(t, env.baseURL, "fresh")
	waitForAgent(t, env.h, "fresh")
	code, _, raw = doJSON(t, "POST", env.baseURL+"/api/v1/agents/fresh/config/revert", cwAdminToken, nil)
	if code != 404 || raw != "{\"error\":\"no config backup to revert to\"}\n" {
		t.Errorf("no backup: %d %s", code, raw)
	}

	// Bad bodies.
	for _, b := range []string{`{"config": [1]}`, `{"config": {}, "bogus": 1}`, `not json`, `{}`} {
		if code, _, raw := doJSON(t, "PUT", env.baseURL+"/api/v1/agents/fresh/config", cwAdminToken, b); code != 400 {
			t.Errorf("body %s: %d %s", b, code, raw)
		}
	}

	// Offline agent: clear error.
	gone := newFakeConfigAgent(true)
	gone.connect(t, env.baseURL, "gone")
	waitForAgent(t, env.h, "gone")
	env.h.MarkOffline("gone")
	code, _, raw = doJSON(t, "PUT", env.baseURL+"/api/v1/agents/gone/config", cwAdminToken, body)
	if code != 503 || !strings.Contains(raw, "offline") {
		t.Errorf("offline: %d %s", code, raw)
	}
}

func TestConfigWrite_AuditUnavailableRefuses(t *testing.T) {
	env := startConfigWriteServer(t, true)
	fa := newFakeConfigAgent(true)
	fa.connect(t, env.baseURL, "a1")
	waitForAgent(t, env.h, "a1")
	env.store.Close() // appends now fail
	code, _, raw := doJSON(t, "PUT", env.baseURL+"/api/v1/agents/a1/config", cwAdminToken, map[string]any{"config": editedConfig("debug")})
	if code != 503 || !strings.Contains(raw, "audit") {
		t.Fatalf("got %d %s", code, raw)
	}
	if fa.writeCount() != 0 {
		t.Fatal("write proceeded without audit")
	}
}

// With auth mode "none" any caller reaches the write tier's 403; those
// refusals are logged but not audited, so anonymous callers cannot grow the
// audit file.
func TestConfigWrite_AuthNoneRefusalsNotAudited(t *testing.T) {
	t.Setenv(cwAdminEnv, cwAdminToken)
	cfg := testConfig(cwAPIToken, cwAgentToken)
	cfg.Auth.Mode = "none"
	cfg.ConfigWrite.Principals = []config.PrincipalConfig{{Name: "alice", TokenEnvVar: cwAdminEnv}}
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	store, err := audit.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	h := hub.New(cfg.Heartbeat.Interval, cfg.Heartbeat.Timeout, cfg.Heartbeat.KeepaliveInterval, cfg.AgentTTL, 0)
	h.Start()
	t.Cleanup(h.Stop)
	srv := rest.New(h, cfg, rest.WithAuditStore(store))
	go srv.Start()
	t.Cleanup(srv.Stop)
	base := waitForServer(t, srv)

	if code, _, raw := doJSON(t, "PUT", base+"/api/v1/agents/a1/config", "anything", map[string]any{"config": editedConfig("debug")}); code != 403 {
		t.Fatalf("got %d %s", code, raw)
	}
	if recs := readAudit(t, path); len(recs) != 0 {
		t.Fatalf("unauthenticated refusal was audited: %+v", recs)
	}
}
