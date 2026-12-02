package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
)

const (
	cfgSecretToken = "hub-secret-token-9999"
	cfgStoredYAML  = `profiles:
  dev:
    command: echo dev
auth:
  mode: token
  token: ` + cfgSecretToken + `
`
)

// captureLogs routes slog to a buffer at debug level for the test's duration.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func newConfigDispatcher(t *testing.T) (*Dispatcher, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agentd.yaml")
	if err := os.WriteFile(path, []byte(cfgStoredYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	d := newTestDispatcher()
	d.SetConfigPath(path)
	return d, path
}

// redactedParams builds writeConfig params from the redacted view of the
// stored config, as the hub would, applying mutate first.
func redactedParams(t *testing.T, path string, mutate func(m map[string]any)) json.RawMessage {
	t.Helper()
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	m := cfg.Redacted()
	if mutate != nil {
		mutate(m)
	}
	b, err := json.Marshal(map[string]any{"config": m})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestWriteConfig_Success(t *testing.T) {
	logs := captureLogs(t)
	d, path := newConfigDispatcher(t)

	params := redactedParams(t, path, func(m map[string]any) {
		m["log"].(map[string]any)["level"] = "debug"
	})
	raw, rpcErr := d.WriteConfig(params)
	if rpcErr != nil {
		t.Fatalf("WriteConfig: %+v", rpcErr)
	}
	var res configWriteResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK || !res.BackupCreated || !res.RestartRequired {
		t.Errorf("result = %+v", res)
	}
	if res.Config["log"].(map[string]any)["level"] != "debug" {
		t.Errorf("result config not updated: %v", res.Config["log"])
	}
	if strings.Contains(string(raw), cfgSecretToken) {
		t.Error("result leaks secret")
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.Token != cfgSecretToken {
		t.Error("secret not preserved")
	}
	if strings.Contains(logs.String(), cfgSecretToken) || strings.Contains(logs.String(), "echo dev") {
		t.Errorf("logs leak config:\n%s", logs)
	}
}

func TestWriteConfig_InvalidConfigWritesNothing(t *testing.T) {
	logs := captureLogs(t)
	d, path := newConfigDispatcher(t)

	params := redactedParams(t, path, func(m map[string]any) {
		m["auth"].(map[string]any)["token"] = "new-" + cfgSecretToken // a new secret, logged nowhere
		m["profiles"] = map[string]any{}
	})
	_, rpcErr := d.WriteConfig(params)
	if rpcErr == nil || rpcErr.Code != rpcErrInvalidArgument {
		t.Fatalf("rpcErr = %+v, want InvalidArgument", rpcErr)
	}
	if !strings.Contains(rpcErr.Message, "at least one profile") {
		t.Errorf("message = %q, want a clear validation error", rpcErr.Message)
	}
	if b, _ := os.ReadFile(path); string(b) != cfgStoredYAML {
		t.Error("config modified on rejection")
	}
	if _, err := os.Stat(path + config.BackupSuffix); !os.IsNotExist(err) {
		t.Error("backup created on rejection")
	}
	if strings.Contains(logs.String(), cfgSecretToken) {
		t.Errorf("logs leak secret:\n%s", logs)
	}
}

func TestWriteConfig_InvalidParams(t *testing.T) {
	d, path := newConfigDispatcher(t)
	for _, p := range []string{`{invalid`, `{}`, `{"config":null}`, `{"config":"yaml: text"}`, `{"config":[1]}`} {
		_, rpcErr := d.WriteConfig(json.RawMessage(p))
		if rpcErr == nil || rpcErr.Code != rpcErrInvalidArgument {
			t.Errorf("params %s: rpcErr = %+v, want InvalidArgument", p, rpcErr)
		}
	}
	if b, _ := os.ReadFile(path); string(b) != cfgStoredYAML {
		t.Error("config modified")
	}
}

func TestWriteConfig_NoConfigPath(t *testing.T) {
	d := newTestDispatcher()
	if _, rpcErr := d.WriteConfig(json.RawMessage(`{"config":{}}`)); rpcErr == nil || rpcErr.Code != rpcErrFailedPrecondition {
		t.Errorf("WriteConfig rpcErr = %+v, want FailedPrecondition", rpcErr)
	}
	if _, rpcErr := d.RevertConfig(nil); rpcErr == nil || rpcErr.Code != rpcErrFailedPrecondition {
		t.Errorf("RevertConfig rpcErr = %+v, want FailedPrecondition", rpcErr)
	}
}

func TestRevertConfig(t *testing.T) {
	d, path := newConfigDispatcher(t)

	if _, rpcErr := d.RevertConfig(nil); rpcErr == nil || rpcErr.Code != rpcErrNotFound {
		t.Fatalf("revert without backup: rpcErr = %+v, want NotFound", rpcErr)
	}

	params := redactedParams(t, path, func(m map[string]any) {
		m["log"].(map[string]any)["level"] = "debug"
	})
	if _, rpcErr := d.WriteConfig(params); rpcErr != nil {
		t.Fatalf("WriteConfig: %+v", rpcErr)
	}
	raw, rpcErr := d.RevertConfig(json.RawMessage(`{}`))
	if rpcErr != nil {
		t.Fatalf("RevertConfig: %+v", rpcErr)
	}
	var res configWriteResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK || !res.RestartRequired || res.Config["log"].(map[string]any)["level"] != "info" {
		t.Errorf("result = %+v", res)
	}
	if b, _ := os.ReadFile(path); string(b) != cfgStoredYAML {
		t.Error("revert did not restore original config")
	}
}

// TestClient_RoutesConfigMethods drives writeConfig and revertConfig through
// the real hub client read loop, as the hub would send them.
func TestClient_RoutesConfigMethods(t *testing.T) {
	logs := captureLogs(t)
	d, path := newConfigDispatcher(t)
	writeParams := redactedParams(t, path, func(m map[string]any) {
		m["log"].(map[string]any)["level"] = "warn"
	})

	responses := make(chan response, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		_, data, err := conn.Read(ctx) // register
		if err != nil {
			return
		}
		var reg request
		_ = json.Unmarshal(data, &reg)
		ack, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": reg.ID, "result": map[string]any{"accepted": true}})
		_ = conn.Write(ctx, websocket.MessageText, ack)

		send := func(id, method string, params json.RawMessage) bool {
			b, _ := json.Marshal(request{JSONRPC: "2.0", ID: id, Method: method, Params: params})
			if conn.Write(ctx, websocket.MessageText, b) != nil {
				return false
			}
			for {
				_, data, err := conn.Read(ctx)
				if err != nil {
					return false
				}
				var resp response
				if json.Unmarshal(data, &resp) == nil && resp.ID == id {
					responses <- resp
					return true
				}
			}
		}
		if send("w1", "writeConfig", writeParams) {
			send("r1", "revertConfig", nil)
		}
		<-ctx.Done()
	}))
	t.Cleanup(srv.Close)

	hcfg := config.HubConfig{
		URL:               "ws" + strings.TrimPrefix(srv.URL, "http"),
		Name:              "cfg-agent",
		Token:             "t",
		ReconnectInterval: 50 * time.Millisecond,
	}
	client := NewClient(hcfg, map[string]config.Profile{"dev": {Command: "echo dev"}}, config.TtydConfig{}, d)
	client.Start()
	t.Cleanup(client.Stop)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, want := range []string{"w1", "r1"} {
		select {
		case resp := <-responses:
			if resp.ID != want || resp.Error != nil {
				t.Fatalf("response %s = %+v (error %+v)", want, resp, resp.Error)
			}
			if !strings.Contains(string(resp.Result), `"restart_required":true`) {
				t.Errorf("%s result = %s", want, resp.Result)
			}
		case <-ctx.Done():
			t.Fatalf("no %s response", want)
		}
	}
	if b, _ := os.ReadFile(path); string(b) != cfgStoredYAML {
		t.Error("write+revert did not leave the original config")
	}
	if strings.Contains(logs.String(), cfgSecretToken) {
		t.Errorf("logs leak secret:\n%s", logs)
	}
}
