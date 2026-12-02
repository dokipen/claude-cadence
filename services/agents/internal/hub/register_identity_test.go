package hub

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/identity"
)

// identityHubSeen is what the fake identity hub observed.
type identityHubSeen struct {
	reg1Params map[string]json.RawMessage
	proofSent  bool
	verified   bool
}

// startIdentityHub runs a fake hub. reg1 is the result sent for reg-1 (a
// "challenge" value of "" is replaced by a fresh 32-byte challenge); reg2 is
// the reply to register_proof: a result map, or an error when reg2Err is set.
// It verifies the proof against the public key from reg-1 over the exact
// message format and reports what it saw.
func startIdentityHub(t *testing.T, reg1 map[string]any, reg2 map[string]any, reg2Err string) (string, <-chan identityHubSeen) {
	t.Helper()
	seen := make(chan identityHubSeen, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		var s identityHubSeen
		defer func() {
			select {
			case seen <- s:
			default:
			}
		}()
		ctx := r.Context()
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var req request
		_ = json.Unmarshal(data, &req)
		if req.ID != "reg-1" || req.Method != "register" {
			t.Errorf("first frame = %s %s, want reg-1 register", req.ID, req.Method)
			return
		}
		_ = json.Unmarshal(req.Params, &s.reg1Params)

		result := map[string]any{}
		for k, v := range reg1 {
			result[k] = v
		}
		challenge := ""
		if c, ok := result["challenge"]; ok && c == "" {
			challenge = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x5A}, 32))
			result["challenge"] = challenge
		} else if c, ok := c.(string); ok {
			challenge = c
		}
		ack, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		if conn.Write(ctx, websocket.MessageText, ack) != nil {
			return
		}
		if challenge == "" {
			select {
			case seen <- s:
			default:
			}
			<-ctx.Done()
			return
		}

		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, data, err = conn.Read(readCtx)
		cancel()
		if err != nil {
			return
		}
		s.proofSent = true
		var proof request
		_ = json.Unmarshal(data, &proof)
		if proof.ID != "reg-2" || proof.Method != "register_proof" {
			t.Errorf("proof frame = %s %s, want reg-2 register_proof", proof.ID, proof.Method)
		}
		var pp struct {
			Signature string `json:"signature"`
		}
		_ = json.Unmarshal(proof.Params, &pp)
		var ident struct {
			PublicKey string `json:"public_key"`
		}
		_ = json.Unmarshal(s.reg1Params["identity"], &ident)
		var name string
		_ = json.Unmarshal(s.reg1Params["name"], &name)
		pub, _ := base64.StdEncoding.DecodeString(ident.PublicKey)
		sig, _ := base64.StdEncoding.DecodeString(pp.Signature)
		msg := "agent-hub-register-v1\n" + name + "\n" + ident.PublicKey + "\n" + challenge
		s.verified = len(pub) == ed25519.PublicKeySize && ed25519.Verify(pub, []byte(msg), sig)

		var reply map[string]any
		if reg2Err != "" {
			reply = map[string]any{"jsonrpc": "2.0", "id": proof.ID, "error": map[string]any{"code": -32001, "message": reg2Err}}
		} else {
			reply = map[string]any{"jsonrpc": "2.0", "id": proof.ID, "result": reg2}
		}
		b, _ := json.Marshal(reply)
		if conn.Write(ctx, websocket.MessageText, b) != nil {
			return
		}
		select {
		case seen <- s:
		default:
		}
		if reg2Err != "" {
			// Like the hub, drop a connection whose registration failed.
			conn.Close(websocket.StatusPolicyViolation, "register rejected")
			return
		}
		<-ctx.Done()
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http"), seen
}

func newIdentityClient(t *testing.T, url string, withKey bool) (*Client, *identity.Key) {
	t.Helper()
	c := NewClient(config.HubConfig{URL: url, Name: "id-agent", Token: "tok"}, nil, config.TtydConfig{}, &stubDispatcher{})
	if !withKey {
		return c, nil
	}
	k, err := identity.LoadOrCreate(filepath.Join(t.TempDir(), "hub-identity.key"))
	if err != nil {
		t.Fatal(err)
	}
	c.SetIdentity(k)
	return c, k
}

// registerOnce dials url and runs register on the connection.
func registerOnce(t *testing.T, c *Client, url string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return c.register(ctx, conn)
}

func waitSeen(t *testing.T, ch <-chan identityHubSeen) identityHubSeen {
	t.Helper()
	select {
	case s := <-ch:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("fake hub reported nothing")
		return identityHubSeen{}
	}
}

func TestRegister_IdentityChallengeFlow(t *testing.T) {
	url, seen := startIdentityHub(t,
		map[string]any{"accepted": false, "challenge": ""},
		map[string]any{"accepted": true, "max_message_bytes": 8 << 20, "identity_verified": true}, "")
	c, k := newIdentityClient(t, url, true)

	if err := registerOnce(t, c, url); err != nil {
		t.Fatalf("register: %v", err)
	}
	s := waitSeen(t, seen)
	var ident registerIdentity
	if err := json.Unmarshal(s.reg1Params["identity"], &ident); err != nil || ident.PublicKey != k.PublicKeyB64() {
		t.Fatalf("reg-1 identity = %s, want public key %s", s.reg1Params["identity"], k.PublicKeyB64())
	}
	if !s.proofSent || !s.verified {
		t.Fatalf("proof sent=%v verified=%v, want a valid signature", s.proofSent, s.verified)
	}
	// The limit comes from the response that completed registration (reg-2).
	if got := c.MaxMessageBytes(); got != 8<<20 {
		t.Errorf("MaxMessageBytes = %d, want %d from reg-2", got, 8<<20)
	}
}

func TestRegister_OldHubAcceptsWithoutChallenge(t *testing.T) {
	logs := captureLogs(t)
	url, seen := startIdentityHub(t, map[string]any{"accepted": true, "max_message_bytes": 2 << 20}, nil, "")
	c, _ := newIdentityClient(t, url, true)

	if err := registerOnce(t, c, url); err != nil {
		t.Fatalf("register: %v", err)
	}
	if got := c.MaxMessageBytes(); got != 2<<20 {
		t.Errorf("MaxMessageBytes = %d, want %d from reg-1", got, 2<<20)
	}
	if strings.Count(logs.String(), "hub does not verify agent identity") != 1 {
		t.Errorf("want one identity warning, logs:\n%s", logs.String())
	}
	if s := waitSeen(t, seen); s.proofSent {
		t.Error("client sent a proof to a hub that did not challenge")
	}
}

func TestRegister_ProofRejected(t *testing.T) {
	logs := captureLogs(t)
	const hubMsg = "registration rejected: agent name id-agent is bound to a different identity key; an operator must release or re-pin it (agent-hub pins release id-agent)"
	url, seen := startIdentityHub(t, map[string]any{"accepted": false, "challenge": ""}, nil, hubMsg)
	c, _ := newIdentityClient(t, url, true)
	c.cfg.ReconnectInterval = 50 * time.Millisecond

	errCh := make(chan error, 1)
	go func() {
		_, err := c.connect(context.Background())
		errCh <- err
	}()
	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), hubMsg) {
			t.Fatalf("connect() = %v, want the hub message", err)
		}
		if strings.Contains(err.Error(), "register rejected: registration rejected") {
			t.Errorf("connect() = %v, want the hub's rejection prefix not doubled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("connect() did not return")
	}
	if s := waitSeen(t, seen); !s.verified {
		t.Error("client sent an invalid proof")
	}
	for _, hint := range []string{"agent-hub pins release", "agentd identity --config"} {
		if !strings.Contains(logs.String(), hint) {
			t.Errorf("log lacks operator hint %q:\n%s", hint, logs.String())
		}
	}
}

func TestIsNameBoundElsewhere(t *testing.T) {
	tests := []struct {
		msg  string
		want bool
	}{
		{"agent name a is bound to a different identity key; an operator must release or re-pin it (agent-hub pins release a)", true},
		{"agent name a is bound to an identity key and this agentd sent no identity; upgrade agentd or release the pin (agent-hub pins release a)", true},
		{"identity pin store unavailable", false},
		{"identity proof failed", false},
		{"invalid token", false},
	}
	for _, tt := range tests {
		if got := isNameBoundElsewhere(tt.msg); got != tt.want {
			t.Errorf("isNameBoundElsewhere(%q) = %v, want %v", tt.msg, got, tt.want)
		}
	}
}

func TestRegister_RePinHintOnlyForBoundName(t *testing.T) {
	tests := []struct {
		name     string
		hubMsg   string
		wantErr  string
		wantHint bool
	}{
		{"pin store unavailable", "registration rejected: identity pin store unavailable", "registration rejected: identity pin store unavailable", false},
		{"bound to a different key", "registration rejected: agent name id-agent is bound to a different identity key; an operator must release or re-pin it (agent-hub pins release id-agent)", "registration rejected: agent name id-agent is bound to a different identity key; an operator must release or re-pin it (agent-hub pins release id-agent)", true},
		{"bound, no identity sent", "registration rejected: agent name id-agent is bound to an identity key and this agentd sent no identity; upgrade agentd or release the pin (agent-hub pins release id-agent)", "registration rejected: agent name id-agent is bound to an identity key and this agentd sent no identity; upgrade agentd or release the pin (agent-hub pins release id-agent)", true},
		{"unprefixed hub message", "invalid token", "register rejected: invalid token", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLogs(t)
			url, seen := startIdentityHub(t, map[string]any{"accepted": false, "challenge": ""}, nil, tt.hubMsg)
			c, _ := newIdentityClient(t, url, true)
			err := registerOnce(t, c, url)
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("register = %v, want %q", err, tt.wantErr)
			}
			waitSeen(t, seen)
			if got := strings.Contains(logs.String(), "agent-hub pins release NAME"); got != tt.wantHint {
				t.Errorf("re-pin hint logged = %v, want %v; logs:\n%s", got, tt.wantHint, logs.String())
			}
		})
	}
}

// TestRegister_RestartKeepsIdentity runs an agentd restart on the client side:
// the key file survives, so the second registration presents the same public
// key and a valid proof.
func TestRegister_RestartKeepsIdentity(t *testing.T) {
	url, seen := startIdentityHub(t,
		map[string]any{"accepted": false, "challenge": ""},
		map[string]any{"accepted": true, "identity_verified": true}, "")
	keyPath := filepath.Join(t.TempDir(), "state", "hub-identity.key")

	var pubs []string
	for run := 1; run <= 2; run++ {
		k, err := identity.LoadOrCreate(keyPath)
		if err != nil {
			t.Fatalf("run %d: LoadOrCreate: %v", run, err)
		}
		c := NewClient(config.HubConfig{URL: url, Name: "id-agent", Token: "tok"}, nil, config.TtydConfig{}, &stubDispatcher{})
		c.SetIdentity(k)
		if err := registerOnce(t, c, url); err != nil {
			t.Fatalf("run %d: register: %v", run, err)
		}
		s := waitSeen(t, seen)
		if !s.verified {
			t.Fatalf("run %d: hub did not verify the proof", run)
		}
		var ident registerIdentity
		if err := json.Unmarshal(s.reg1Params["identity"], &ident); err != nil {
			t.Fatalf("run %d: identity params: %v", run, err)
		}
		pubs = append(pubs, ident.PublicKey)
	}
	if pubs[0] == "" || pubs[0] != pubs[1] {
		t.Errorf("hub saw public keys %q then %q, want the same key across the restart", pubs[0], pubs[1])
	}
}

func TestRegister_NoIdentityConfigured(t *testing.T) {
	logs := captureLogs(t)
	url, seen := startIdentityHub(t, map[string]any{"accepted": true}, nil, "")
	c, _ := newIdentityClient(t, url, false)
	if err := registerOnce(t, c, url); err != nil {
		t.Fatalf("register: %v", err)
	}
	if s := waitSeen(t, seen); s.reg1Params == nil {
		t.Fatal("hub saw no register params")
	} else if _, ok := s.reg1Params["identity"]; ok {
		t.Errorf("reg-1 carries identity without a key: %s", s.reg1Params["identity"])
	}
	if strings.Contains(logs.String(), "does not verify agent identity") {
		t.Error("identity warning logged although no identity was sent")
	}
}

func TestRegister_RefusesBadResults(t *testing.T) {
	tests := []struct {
		name    string
		reg1    map[string]any
		withKey bool
		wantErr string
	}{
		{"accepted false without challenge", map[string]any{"accepted": false}, true, "did not accept"},
		{"challenge too short", map[string]any{"accepted": false, "challenge": base64.StdEncoding.EncodeToString([]byte("short"))}, true, "challenge"},
		{"challenge not base64", map[string]any{"accepted": false, "challenge": "%%%"}, true, "challenge"},
		{"challenge without a key", map[string]any{"accepted": false, "challenge": ""}, false, "no identity key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url, _ := startIdentityHub(t, tt.reg1, map[string]any{"accepted": true}, "")
			c, _ := newIdentityClient(t, url, tt.withKey)
			err := registerOnce(t, c, url)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("register = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestRegister_ProofNotAccepted(t *testing.T) {
	url, _ := startIdentityHub(t, map[string]any{"accepted": false, "challenge": ""}, map[string]any{"accepted": false}, "")
	c, _ := newIdentityClient(t, url, true)
	if err := registerOnce(t, c, url); err == nil || !strings.Contains(err.Error(), "identity proof") {
		t.Fatalf("register = %v, want identity proof rejection", err)
	}
}
