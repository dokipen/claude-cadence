package hub

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/identity"
)

// testIdentity is an agent identity keypair.
type testIdentity struct {
	pub  string
	priv ed25519.PrivateKey
}

func newTestIdentity(t *testing.T) *testIdentity {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return &testIdentity{pub: base64.StdEncoding.EncodeToString(pub), priv: priv}
}

// signer produces the register_proof signature for a challenge.
type signer func(name, pubB64, challengeB64 string) string

func (id *testIdentity) sign(name, pubB64, challengeB64 string) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(id.priv, IdentityProofMessage(name, pubB64, challengeB64)))
}

// regAttempt describes one fake agentd registration.
type regAttempt struct {
	name string
	addr string        // ttyd advertise address
	id   *testIdentity // nil: no identity (legacy agentd)
	// pubKey overrides id.pub on the wire when non-empty.
	pubKey string
	// sign overrides the proof signature when non-nil.
	sign signer
}

// fakeAgent is a registered fake agentd connection that answers every
// request until its connection closes.
type fakeAgent struct {
	conn   *websocket.Conn
	closed chan struct{}
}

// regResult is the outcome of a registration attempt.
type regResult struct {
	challenge string    // challenge received (identity only)
	final     *Response // final response (ack or error)
	agent     *fakeAgent
}

func (r *regResult) accepted(t *testing.T) RegisterResult {
	t.Helper()
	if r.final.Error != nil {
		t.Fatalf("registration rejected: %s", r.final.Error.Message)
	}
	var res RegisterResult
	if err := json.Unmarshal(r.final.Result, &res); err != nil {
		t.Fatalf("decode register result: %v", err)
	}
	if !res.Accepted {
		t.Fatalf("register result not accepted: %s", r.final.Result)
	}
	return res
}

func (r *regResult) rejected(t *testing.T, wantSubstr string) {
	t.Helper()
	if r.final.Error == nil {
		t.Fatalf("registration accepted, want rejection containing %q", wantSubstr)
	}
	if r.final.Error.Code != RPCErrFailedPrecondition {
		t.Errorf("rejection code = %d, want %d", r.final.Error.Code, RPCErrFailedPrecondition)
	}
	if !strings.Contains(r.final.Error.Message, wantSubstr) {
		t.Fatalf("rejection %q does not contain %q", r.final.Error.Message, wantSubstr)
	}
}

func readResponse(conn *websocket.Conn) (*Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	var resp Response
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response %s: %w", data, err)
	}
	return &resp, nil
}

func writeRequest(conn *websocket.Conn, id, method string, params any) error {
	req, err := NewRequest(id, method, params)
	if err != nil {
		return err
	}
	data, _ := json.Marshal(req)
	if err := conn.Write(context.Background(), websocket.MessageText, data); err != nil {
		return fmt.Errorf("write %s: %w", method, err)
	}
	return nil
}

// register runs the agentd side of the register handshake against url and
// fails the test on a protocol error.
func register(t *testing.T, url string, a regAttempt) *regResult {
	t.Helper()
	res, err := tryRegister(t, url, a)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// tryRegister is register returning protocol errors instead of failing the
// test, so it can run on goroutines other than the test's.
func tryRegister(t *testing.T, url string, a regAttempt) (*regResult, error) {
	wsURL := "ws" + strings.TrimPrefix(url, "http")
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}
	t.Cleanup(func() { conn.Close(websocket.StatusNormalClosure, "test done") })

	addr := a.addr
	if addr == "" {
		addr = "10.0.0.1:7681"
	}
	params := &RegisterParams{
		Name:     a.name,
		Profiles: map[string]ProfileInfo{"default": {Description: "test", Repo: "https://github.com/test/repo"}},
		Ttyd:     TtydInfo{AdvertiseAddress: addr},
	}
	pub := ""
	if a.id != nil {
		pub = a.id.pub
		if a.pubKey != "" {
			pub = a.pubKey
		}
		params.Identity = &RegisterIdentity{PublicKey: pub}
	}
	if err := writeRequest(conn, "reg-1", RegisterMethod, params); err != nil {
		return nil, err
	}

	res := &regResult{}
	first, err := readResponse(conn)
	if err != nil {
		return nil, err
	}
	if first.ID != "reg-1" {
		return nil, fmt.Errorf("first response id = %q, want reg-1", first.ID)
	}
	if a.id == nil || first.Error != nil {
		res.final = first
	} else {
		var ch RegisterResult
		if err := json.Unmarshal(first.Result, &ch); err != nil {
			return nil, fmt.Errorf("decode challenge: %w", err)
		}
		if ch.Accepted || ch.Challenge == "" {
			return nil, fmt.Errorf("expected challenge with accepted=false, got %s", first.Result)
		}
		if raw, err := base64.StdEncoding.DecodeString(ch.Challenge); err != nil || len(raw) != IdentityChallengeSize {
			return nil, fmt.Errorf("challenge %q is not %d base64 bytes", ch.Challenge, IdentityChallengeSize)
		}
		res.challenge = ch.Challenge
		sign := a.sign
		if sign == nil {
			sign = a.id.sign
		}
		if err := writeRequest(conn, "reg-2", RegisterProofMethod, &RegisterProofParams{Signature: sign(a.name, pub, ch.Challenge)}); err != nil {
			return nil, err
		}
		if res.final, err = readResponse(conn); err != nil {
			return nil, err
		}
		if res.final.ID != "reg-2" {
			return nil, fmt.Errorf("final response id = %q, want reg-2", res.final.ID)
		}
	}

	if res.final.Error == nil {
		fa := &fakeAgent{conn: conn, closed: make(chan struct{})}
		go func() {
			defer close(fa.closed)
			for {
				_, data, err := conn.Read(context.Background())
				if err != nil {
					return
				}
				var req Request
				json.Unmarshal(data, &req)
				resp, _ := NewResponse(req.ID, map[string]string{"echo": req.Method})
				out, _ := json.Marshal(resp)
				conn.Write(context.Background(), websocket.MessageText, out)
			}
		}()
		res.agent = fa
	}
	return res, nil
}

func newIdentityHub(t *testing.T, ttl time.Duration, mode IdentityMode, pins *identity.Store) (*Hub, string) {
	t.Helper()
	return newIdentityHubWith(t, ttl, mode, pins, nil)
}

// newIdentityHubWith is newIdentityHub with a configure hook that runs
// before the hub serves any connection (so test-only fields can be set
// without racing the handler goroutines).
func newIdentityHubWith(t *testing.T, ttl time.Duration, mode IdentityMode, pins *identity.Store, configure func(*Hub)) (*Hub, string) {
	t.Helper()
	h := New(30*time.Second, 5*time.Second, 0, ttl, 0)
	h.SetIdentityPolicy(mode, pins)
	if configure != nil {
		configure(h)
	}
	h.Start()
	t.Cleanup(h.Stop)
	return h, serveAgents(t, h)
}

func assertOpen(t *testing.T, h *Hub, name string, want *ConnectedAgent, fa *fakeAgent) {
	t.Helper()
	got, ok := h.Get(name)
	if !ok || got != want {
		t.Fatalf("hub entry for %q was replaced or removed", name)
	}
	if got.Status() != StatusOnline {
		t.Fatalf("holder status = %s, want online", got.Status())
	}
	select {
	case <-fa.closed:
		t.Fatal("holder connection was closed")
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := h.Call(ctx, got, "probe", nil); err != nil {
		t.Fatalf("holder connection unusable: %v", err)
	}
}

func TestIdentityProofMessage(t *testing.T) {
	got := string(IdentityProofMessage("bob", "PUB", "CH"))
	if want := "agent-hub-register-v1\nbob\nPUB\nCH"; got != want {
		t.Fatalf("IdentityProofMessage = %q, want %q", got, want)
	}
}

func TestRegistration_IdentityPinsOnFirstUse(t *testing.T) {
	pins := identity.NewMemoryStore()
	h, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, pins)
	k := newTestIdentity(t)

	res := register(t, url, regAttempt{name: "a", id: k}).accepted(t)
	if !res.IdentityVerified || res.MaxMessageBytes != AgentMaxMessageSize {
		t.Fatalf("ack = %+v, want identity_verified and max_message_bytes", res)
	}
	if key, ok, _ := pins.Lookup("a"); !ok || key != k.pub {
		t.Fatalf("pin = (%q, %v), want key pinned", key, ok)
	}
	waitForAgent(t, h, "a")
}

func TestRegistration_OtherKeyRefusedWhileOnline(t *testing.T) {
	h, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, nil)
	k1, k2 := newTestIdentity(t), newTestIdentity(t)

	first := register(t, url, regAttempt{name: "a", id: k1})
	first.accepted(t)
	holder := waitForAgent(t, h, "a")

	// Same advertise address: without identity this would replace the live conn.
	register(t, url, regAttempt{name: "a", id: k2}).rejected(t, "bound to a different identity key")
	assertOpen(t, h, "a", holder, first.agent)

	// A legacy (no identity) agentd is refused for a pinned name as well.
	register(t, url, regAttempt{name: "a"}).rejected(t, "sent no identity")
	assertOpen(t, h, "a", holder, first.agent)
}

func TestRegistration_OtherKeyRefusedWhileOffline(t *testing.T) {
	h, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, nil)
	k1, k2 := newTestIdentity(t), newTestIdentity(t)

	register(t, url, regAttempt{name: "a", id: k1}).accepted(t)
	holder := waitForAgent(t, h, "a")
	h.MarkOffline("a")

	register(t, url, regAttempt{name: "a", id: k2, addr: "10.0.0.2:7681"}).rejected(t, "bound to a different identity key")
	if got, _ := h.Get("a"); got != holder {
		t.Fatal("offline entry was replaced by an impostor")
	}
}

func TestRegistration_OtherKeyRefusedAfterReap(t *testing.T) {
	h, url := newIdentityHub(t, 50*time.Millisecond, IdentityModeTransitional, nil)
	k1, k2 := newTestIdentity(t), newTestIdentity(t)

	first := register(t, url, regAttempt{name: "a", id: k1})
	first.accepted(t)
	waitForAgent(t, h, "a")
	first.agent.conn.Close(websocket.StatusNormalClosure, "bye")

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, ok := h.Get("a"); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("agent was not reaped")
		}
		time.Sleep(10 * time.Millisecond)
	}

	register(t, url, regAttempt{name: "a", id: k2}).rejected(t, "bound to a different identity key")
	if _, ok := h.Get("a"); ok {
		t.Fatal("impostor registered after reap")
	}
	// The rightful key still registers.
	register(t, url, regAttempt{name: "a", id: k1}).accepted(t)
}

func TestRegistration_OtherKeyRefusedAfterHubRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent-pins.json")
	k1, k2 := newTestIdentity(t), newTestIdentity(t)

	store1, err := identity.NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	h1, url1 := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, store1)
	register(t, url1, regAttempt{name: "a", id: k1}).accepted(t)
	waitForAgent(t, h1, "a")
	// Stop h1 now to simulate the restart. newIdentityHub's cleanup calls
	// Stop again at the end of the test; Stop is idempotent (sync.Once).
	h1.Stop()

	store2, err := identity.NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	h2, url2 := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, store2)
	register(t, url2, regAttempt{name: "a", id: k2}).rejected(t, "bound to a different identity key")
	register(t, url2, regAttempt{name: "a"}).rejected(t, "sent no identity")
	if _, ok := h2.Get("a"); ok {
		t.Fatal("impostor registered after restart")
	}
	register(t, url2, regAttempt{name: "a", id: k1}).accepted(t)
}

func TestRegistration_WrongSignatureRefused(t *testing.T) {
	pins := identity.NewMemoryStore()
	h, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, pins)
	k, other := newTestIdentity(t), newTestIdentity(t)

	// Claims k's public key but signs with another private key.
	register(t, url, regAttempt{name: "a", id: k, sign: other.sign}).rejected(t, "identity proof verification failed")
	// Garbage signature.
	register(t, url, regAttempt{name: "a", id: k, sign: func(string, string, string) string { return "!!" }}).
		rejected(t, "identity proof verification failed")
	// Valid signature over a different name.
	register(t, url, regAttempt{name: "a", id: k, sign: func(_, pub, ch string) string { return k.sign("b", pub, ch) }}).
		rejected(t, "identity proof verification failed")

	if _, ok := h.Get("a"); ok {
		t.Fatal("agent registered with a bad proof")
	}
	if _, ok, _ := pins.Lookup("a"); ok {
		t.Fatal("a bad proof pinned a key")
	}
}

func TestRegistration_ReplayedProofRefused(t *testing.T) {
	_, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, nil)
	k := newTestIdentity(t)

	var captured string
	first := register(t, url, regAttempt{name: "a", id: k, sign: func(name, pub, ch string) string {
		captured = k.sign(name, pub, ch)
		return captured
	}})
	first.accepted(t)
	first.agent.conn.Close(websocket.StatusNormalClosure, "bye")

	// An attacker who recorded the proof (but has no private key) replays it
	// against a fresh challenge.
	second := register(t, url, regAttempt{name: "a", id: k, sign: func(string, string, string) string { return captured }})
	if second.challenge == first.challenge {
		t.Fatal("hub reused a challenge")
	}
	second.rejected(t, "identity proof verification failed")
}

func TestRegistration_InvalidPublicKeyRefused(t *testing.T) {
	_, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, nil)
	k := newTestIdentity(t)
	short := base64.StdEncoding.EncodeToString(make([]byte, 31))

	res := register(t, url, regAttempt{name: "a", id: k, pubKey: short})
	if res.challenge != "" {
		t.Fatal("hub issued a challenge for an invalid key")
	}
	res.rejected(t, "invalid identity public key")
}

func TestRegistration_TransitionalNoIdentity(t *testing.T) {
	pins := identity.NewMemoryStore()
	h, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, pins)

	res := register(t, url, regAttempt{name: "legacy"}).accepted(t)
	if res.IdentityVerified {
		t.Fatal("identity_verified set for a legacy registration")
	}
	if res.MaxMessageBytes != AgentMaxMessageSize {
		t.Fatalf("max_message_bytes = %d", res.MaxMessageBytes)
	}
	waitForAgent(t, h, "legacy")

	if err := pins.Set("pinned", newTestIdentity(t).pub); err != nil {
		t.Fatal(err)
	}
	register(t, url, regAttempt{name: "pinned"}).rejected(t, "agentd sent no identity")
	if _, ok := h.Get("pinned"); ok {
		t.Fatal("pinned name registered without identity")
	}
}

func TestRegistration_RequiredMode(t *testing.T) {
	h, url := newIdentityHub(t, 5*time.Minute, IdentityModeRequired, nil)

	register(t, url, regAttempt{name: "legacy"}).rejected(t, "this hub requires agent identity; upgrade agentd")
	if _, ok := h.Get("legacy"); ok {
		t.Fatal("legacy agent registered in required mode")
	}
	register(t, url, regAttempt{name: "modern", id: newTestIdentity(t)}).accepted(t)
}

func TestRegistration_SameKeyReconnectReplaces(t *testing.T) {
	h, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, nil)
	k := newTestIdentity(t)

	first := register(t, url, regAttempt{name: "a", id: k})
	first.accepted(t)
	old := waitForAgent(t, h, "a")

	second := register(t, url, regAttempt{name: "a", id: k})
	second.accepted(t)
	if got, _ := h.Get("a"); got == old {
		t.Fatal("same-key reconnect did not replace the entry")
	}
	select {
	case <-first.agent.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("replaced connection was not closed")
	}

	// Advertise-address rule still applies to an online same-key holder.
	register(t, url, regAttempt{name: "a", id: k, addr: "10.0.0.9:7681"}).rejected(t, "advertise address changed")
}

func TestRegistration_RekeyViaReleaseAndPin(t *testing.T) {
	pins := identity.NewMemoryStore()
	_, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, pins)
	k1, k2, k3 := newTestIdentity(t), newTestIdentity(t), newTestIdentity(t)

	register(t, url, regAttempt{name: "a", id: k1}).accepted(t)
	register(t, url, regAttempt{name: "a", id: k2}).rejected(t, "agent-hub pins release a")

	if err := pins.Release("a"); err != nil {
		t.Fatal(err)
	}
	register(t, url, regAttempt{name: "a", id: k2}).accepted(t)
	if key, _, _ := pins.Lookup("a"); key != k2.pub {
		t.Fatal("release did not let the new key pin")
	}

	if err := pins.Set("a", k3.pub); err != nil {
		t.Fatal(err)
	}
	register(t, url, regAttempt{name: "a", id: k2}).rejected(t, "bound to a different identity key")
	register(t, url, regAttempt{name: "a", id: k3}).accepted(t)
}

func TestRegistration_EmptyNameRefused(t *testing.T) {
	h, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, nil)

	register(t, url, regAttempt{name: ""}).rejected(t, "agent name is required")
	register(t, url, regAttempt{name: "", id: newTestIdentity(t)}).rejected(t, "agent name is required")
	if h.AgentCount() != 0 {
		t.Fatal("agent with empty name registered")
	}
}

// Golden vector for the register proof (issue #798). The agentd side
// (services/agents/internal/identity) asserts the same vector; keep the two
// in lockstep.
//
//	seed (private key) = bytes 0x01..0x20
//	name               = "golden-agent"
//	challenge          = base64(bytes 0x00..0x1f)
//	                   = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
//	public key         = "ebVWLo/mVPlAeLES6KmLp5AfhTrmlb7X4OORC60ElmQ="
//	signature          = "6XCV6Zg941zRTeaaixxHZkXI4oOysHUaNXaNPUFja1r+s7QR1jJQNOo7jnC8Jh01sN4tD9O3ea5LzwnRlmxOBQ=="
const (
	goldenName      = "golden-agent"
	goldenChallenge = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	goldenPublicKey = "ebVWLo/mVPlAeLES6KmLp5AfhTrmlb7X4OORC60ElmQ="
	goldenSignature = "6XCV6Zg941zRTeaaixxHZkXI4oOysHUaNXaNPUFja1r+s7QR1jJQNOo7jnC8Jh01sN4tD9O3ea5LzwnRlmxOBQ=="
)

func TestIdentityProofMessage_GoldenVector(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	challenge := make([]byte, IdentityChallengeSize)
	for i := range seed {
		seed[i] = byte(i + 1)
		challenge[i] = byte(i)
	}
	if got := base64.StdEncoding.EncodeToString(challenge); got != goldenChallenge {
		t.Fatalf("challenge = %q, want %q", got, goldenChallenge)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	if got := base64.StdEncoding.EncodeToString(pub); got != goldenPublicKey {
		t.Fatalf("public key = %q, want %q", got, goldenPublicKey)
	}
	if _, err := identity.ValidatePublicKey(goldenPublicKey); err != nil {
		t.Fatalf("golden public key invalid: %v", err)
	}

	msg := IdentityProofMessage(goldenName, goldenPublicKey, goldenChallenge)
	if got := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, msg)); got != goldenSignature {
		t.Fatalf("signature = %q, want %q", got, goldenSignature)
	}
	sig, err := base64.StdEncoding.DecodeString(goldenSignature)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(pub, msg, sig) {
		t.Fatal("golden signature does not verify against IdentityProofMessage")
	}
}

func TestRegistration_RefusedRegisterLeavesNoPin(t *testing.T) {
	t.Run("advertise address changed", func(t *testing.T) {
		pins := identity.NewMemoryStore()
		h, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, pins)
		legacy := register(t, url, regAttempt{name: "a", addr: "10.0.0.1:7681"})
		legacy.accepted(t)
		holder := waitForAgent(t, h, "a")

		register(t, url, regAttempt{name: "a", id: newTestIdentity(t), addr: "10.0.0.2:7681"}).
			rejected(t, "advertise address changed")
		if _, ok, _ := pins.Lookup("a"); ok {
			t.Fatal("a refused registration pinned the name")
		}
		assertOpen(t, h, "a", holder, legacy.agent)
	})

	t.Run("max agent connections", func(t *testing.T) {
		pins := identity.NewMemoryStore()
		h, url := newIdentityHubWith(t, 5*time.Minute, IdentityModeTransitional, pins, func(h *Hub) {
			h.SetMaxAgentConnections(1)
		})
		register(t, url, regAttempt{name: "x"}).accepted(t)
		waitForAgent(t, h, "x")

		register(t, url, regAttempt{name: "b", id: newTestIdentity(t)}).rejected(t, "maximum agent connections")
		if _, ok, _ := pins.Lookup("b"); ok {
			t.Fatal("a registration refused at the connection cap pinned the name")
		}
		if list, _ := pins.List(); len(list) != 0 {
			t.Fatalf("pins after refused registrations = %v, want none", list)
		}
	})
}

func TestRegistration_PinStoreFailureAfterRegisterUndoes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	pins, err := identity.NewFileStore(filepath.Join(dir, "agent-pins.json"))
	if err != nil {
		t.Fatal(err)
	}
	h, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, pins)

	legacy := register(t, url, regAttempt{name: "a"})
	legacy.accepted(t)
	holder := waitForAgent(t, h, "a")

	// Lookups still work (the directory is searchable) but taking a pin
	// cannot create the lock file.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })

	// Replacing the legacy holder: refused, holder restored untouched.
	res := register(t, url, regAttempt{name: "a", id: newTestIdentity(t)})
	res.rejected(t, "identity pin store unavailable")
	assertOpen(t, h, "a", holder, legacy.agent)

	// A new name: refused and no entry left behind, online or not.
	register(t, url, regAttempt{name: "b", id: newTestIdentity(t)}).rejected(t, "identity pin store unavailable")
	if a, ok := h.Get("b"); ok {
		t.Fatalf("refused registration left an entry (status %s)", a.Status())
	}
	if h.OnlineAgentCount() != 1 {
		t.Fatalf("online agents = %d, want only the legacy holder", h.OnlineAgentCount())
	}

	os.Chmod(dir, 0o700)
	if list, err := pins.List(); err != nil || len(list) != 0 {
		t.Fatalf("pins = (%v, %v), want none", list, err)
	}
}

func TestRegistration_PinRaceAfterRegisterUndoes(t *testing.T) {
	pins := identity.NewMemoryStore()
	other := newTestIdentity(t)
	h, url := newIdentityHubWith(t, 5*time.Minute, IdentityModeTransitional, pins, func(h *Hub) {
		// An operator pins another key between Register and the pin.
		h.beforePinHook = func(name string) {
			if err := pins.Set(name, other.pub); err != nil {
				panic(err)
			}
		}
	})

	register(t, url, regAttempt{name: "a", id: newTestIdentity(t)}).rejected(t, "bound to a different identity key")
	if _, ok := h.Get("a"); ok {
		t.Fatal("registration that lost the pin race left an entry")
	}
	if key, _, _ := pins.Lookup("a"); key != other.pub {
		t.Fatal("operator's pin was overwritten")
	}
}

func TestRegistration_ConcurrentSameNameDifferentKeys(t *testing.T) {
	pins := identity.NewMemoryStore()
	h, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, pins)

	for round := 0; round < 5; round++ {
		name := fmt.Sprintf("race-%d", round)
		ids := []*testIdentity{newTestIdentity(t), newTestIdentity(t)}
		results := make([]*regResult, len(ids))
		var wg sync.WaitGroup
		for i, id := range ids {
			wg.Add(1)
			go func(i int, id *testIdentity) {
				defer wg.Done()
				res, err := tryRegister(t, url, regAttempt{name: name, id: id})
				if err != nil {
					t.Errorf("%s attempt %d: %v", name, i, err)
					return
				}
				results[i] = res
			}(i, id)
		}
		wg.Wait()
		if t.Failed() {
			t.FailNow()
		}

		winner := -1
		for i, res := range results {
			if res.final.Error == nil {
				if winner != -1 {
					t.Fatalf("%s: both registrations accepted", name)
				}
				winner = i
			} else {
				res.rejected(t, "bound to a different identity key")
			}
		}
		if winner == -1 {
			t.Fatalf("%s: both registrations refused", name)
		}
		if key, ok, _ := pins.Lookup(name); !ok || key != ids[winner].pub {
			t.Fatalf("%s: pin = (%q, %v), want the winner's key", name, key, ok)
		}
		waitForAgent(t, h, name)
	}
}

func TestRegistration_PinStoreErrorFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent-pins.json")
	pins, err := identity.NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	h, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, pins)
	if err := os.WriteFile(path, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}

	register(t, url, regAttempt{name: "a", id: newTestIdentity(t)}).rejected(t, "identity pin store unavailable")
	register(t, url, regAttempt{name: "b"}).rejected(t, "identity pin store unavailable")
	if h.AgentCount() != 0 {
		t.Fatal("agent registered while the pin store was unreadable")
	}

	// The returned error wraps ErrIdentityStore on both paths.
	params := &RegisterParams{Name: "c", Ttyd: TtydInfo{AdvertiseAddress: "10.0.0.1:7681"},
		Identity: &RegisterIdentity{PublicKey: newTestIdentity(t).pub}}
	for _, verified := range []bool{true, false} {
		if _, _, _, err := h.decideAndRegister(nil, params, verified); !errors.Is(err, ErrIdentityStore) {
			t.Errorf("decideAndRegister(verified=%v) err = %v, want ErrIdentityStore", verified, err)
		}
	}
}

func TestRegistration_RequiredModePinnedCorrectKey(t *testing.T) {
	pins := identity.NewMemoryStore()
	k := newTestIdentity(t)
	if err := pins.Set("a", k.pub); err != nil {
		t.Fatal(err)
	}
	h, url := newIdentityHub(t, 5*time.Minute, IdentityModeRequired, pins)

	register(t, url, regAttempt{name: "a", id: newTestIdentity(t)}).rejected(t, "bound to a different identity key")
	register(t, url, regAttempt{name: "a"}).rejected(t, "requires agent identity")
	if res := register(t, url, regAttempt{name: "a", id: k}).accepted(t); !res.IdentityVerified {
		t.Fatal("identity_verified not set")
	}
	waitForAgent(t, h, "a")
}

func TestRegistration_InvalidAgentNameRefused(t *testing.T) {
	h, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, nil)

	for _, name := range []string{"a\nb", "a\x00", strings.Repeat("n", identity.MaxAgentNameLen+1), "evil‮name"} {
		register(t, url, regAttempt{name: name}).rejected(t, "invalid agent name")
		register(t, url, regAttempt{name: name, id: newTestIdentity(t)}).rejected(t, "invalid agent name")
	}
	if h.AgentCount() != 0 {
		t.Fatal("agent with an invalid name registered")
	}
	long := strings.Repeat("n", identity.MaxAgentNameLen)
	register(t, url, regAttempt{name: long, id: newTestIdentity(t)}).accepted(t)
}

func TestRegistration_HandshakeTimeout(t *testing.T) {
	h, url := newIdentityHubWith(t, 5*time.Minute, IdentityModeTransitional, nil, func(h *Hub) {
		h.handshakeTimeout = 200 * time.Millisecond
	})
	wsURL := "ws" + strings.TrimPrefix(url, "http")

	expectClosed := func(t *testing.T, conn *websocket.Conn) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		_, _, err := conn.Read(ctx)
		if err == nil {
			t.Fatal("hub sent a message instead of closing")
		}
		if ctx.Err() != nil {
			t.Fatalf("hub did not close the silent connection (waited %s)", time.Since(start))
		}
	}

	t.Run("no register message", func(t *testing.T) {
		conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		expectClosed(t, conn)
	})

	t.Run("no register_proof", func(t *testing.T) {
		conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		params := &RegisterParams{Name: "silent", Ttyd: TtydInfo{AdvertiseAddress: "10.0.0.1:7681"},
			Identity: &RegisterIdentity{PublicKey: newTestIdentity(t).pub}}
		if err := writeRequest(conn, "reg-1", RegisterMethod, params); err != nil {
			t.Fatal(err)
		}
		if resp, err := readResponse(conn); err != nil || resp.Error != nil {
			t.Fatalf("challenge = (%+v, %v)", resp, err)
		}
		expectClosed(t, conn)
	})

	if h.AgentCount() != 0 {
		t.Fatal("silent client registered")
	}
}

func TestRegistration_ReplaceDoesNotWaitForStalledPeer(t *testing.T) {
	h, url := newIdentityHub(t, 5*time.Minute, IdentityModeTransitional, nil)

	// A legacy agent that registers and then never reads again, so it
	// never answers the hub's close handshake.
	conn, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(url, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	params := &RegisterParams{Name: "a", Ttyd: TtydInfo{AdvertiseAddress: "10.0.0.1:7681"}}
	if err := writeRequest(conn, "reg-1", RegisterMethod, params); err != nil {
		t.Fatal(err)
	}
	if resp, err := readResponse(conn); err != nil || resp.Error != nil {
		t.Fatalf("register = (%+v, %v)", resp, err)
	}
	stalled := waitForAgent(t, h, "a")

	start := time.Now()
	register(t, url, regAttempt{name: "a"}).accepted(t)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("replacing registration took %s; it waited for the stalled peer's close", d)
	}
	if got, _ := h.Get("a"); got == stalled {
		t.Fatal("entry was not replaced")
	}
	// Other registrations are not blocked either.
	start = time.Now()
	register(t, url, regAttempt{name: "b"}).accepted(t)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("unrelated registration took %s", d)
	}
}
