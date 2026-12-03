package proxy

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
	"github.com/google/uuid"
)

// startTestHub creates a hub and HTTP server that accepts agent WebSocket
// connections and registers them. The connected agent responds to
// getTerminalEndpoint with address/port pointing at the mock ttyd server.
func startTestHub(t *testing.T, mockTtydAddr string) (*hub.Hub, string) {
	t.Helper()
	h := hub.New(30*time.Second, 5*time.Second, 15*time.Second, 5*time.Minute, 0)
	h.Start()
	t.Cleanup(h.Stop)

	srv := httptest.NewServer(agentRegistrationHandler(t, h))
	t.Cleanup(srv.Close)

	return h, srv.URL
}

// agentRegistrationHandler accepts agent WebSocket connections, runs the
// production register handshake (hub.AcceptRegistration) and serves the
// agent until it disconnects.
func agentRegistrationHandler(t *testing.T, h *hub.Hub) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if err != nil {
			t.Errorf("accept ws: %v", err)
			return
		}
		agent, err := h.AcceptRegistration(r.Context(), conn)
		if err != nil {
			return
		}
		h.HandleAgentConnection(r.Context(), agent)
	})
}

// connectAgent registers an agent that responds to getTerminalEndpoint with
// a URL whose hostname matches the advertised address.
// advertiseIP is the bare IP registered with the hub (validated by
// ValidateAdvertiseAddress). ttydAddr is the host:port used in the response URL.
//
// The mock ttyd servers listen on 127.0.0.1, which the production register
// handshake rejects as an advertise address. A loopback IP is therefore
// advertised (and used in the response URL) as the hostname "localhost",
// which passes validation and still dials the same listener.
func connectAgent(t *testing.T, url, name, advertiseIP, ttydAddr string) {
	t.Helper()
	if ip := net.ParseIP(advertiseIP); ip != nil && ip.IsLoopback() {
		advertiseIP = "localhost"
		if _, port, err := net.SplitHostPort(ttydAddr); err == nil {
			ttydAddr = net.JoinHostPort("localhost", port)
		}
	}
	respURL := "ws://" + ttydAddr + "/ws/terminal/any"
	connectAgentWithMismatch(t, url, name, advertiseIP, respURL)
}

// waitForAgent polls until the agent appears in the hub.
func waitForAgent(t *testing.T, h *hub.Hub, name string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := h.Get(name); ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("agent %q did not register in time", name)
}

func TestHandleTerminalProxy_AgentNotFound(t *testing.T) {
	h := hub.New(30*time.Second, 5*time.Second, 15*time.Second, 5*time.Minute, 0)
	h.Start()
	defer h.Stop()

	mux := http.NewServeMux()

	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}", HandleTerminalProxy(h, nil, 0, ""))

	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/ws/terminal/nonexistent/sess-1")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404, got %d", resp.StatusCode)
	}
}

func TestHandleTerminalProxy_AgentOffline(t *testing.T) {
	h := hub.New(30*time.Second, 5*time.Second, 15*time.Second, 5*time.Minute, 0)
	h.Start()
	defer h.Stop()

	// Register a fake offline agent.
	offlineConn, _, _ := websocket.Dial(context.Background(), "", nil)
	_ = offlineConn // will be nil since dial fails, need another approach

	// Use hub's internal Register with a real conn that we then mark offline.
	// Instead, we'll test this flow through the proxy: connect an agent, then disconnect it.
	// For a simpler test, just verify agent-not-found returns 404.
	// The offline case is implicitly tested when the agent goes offline.
	t.Skip("offline agent test requires live connection teardown; covered by integration tests")
}

func TestHandleTerminalProxy_Relay(t *testing.T) {
	// Start a mock ttyd WebSocket server that echoes messages.
	mockTtyd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if err != nil {
			t.Errorf("mock ttyd accept: %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")

		// Echo loop.
		for {
			msgType, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			echo := append([]byte("echo:"), data...)
			if err := conn.Write(r.Context(), msgType, echo); err != nil {
				return
			}
		}
	}))
	defer mockTtyd.Close()

	// Parse the mock ttyd address (host:port) and extract bare IP for registration.
	mockAddr := strings.TrimPrefix(mockTtyd.URL, "http://")
	mockHost := strings.SplitN(mockAddr, ":", 2)[0]

	// Start hub with agent.
	h, hubURL := startTestHub(t, mockTtyd.URL)
	connectAgent(t, hubURL, "test-agent", mockHost, mockAddr)
	waitForAgent(t, h, "test-agent")

	// Start proxy server.
	mux := http.NewServeMux()

	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}", HandleTerminalProxy(h, nil, 0, ""))

	proxySrv := httptest.NewServer(mux)
	defer proxySrv.Close()

	// Connect browser WebSocket to proxy.
	proxyWSURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http") + "/ws/terminal/test-agent/sess-1"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	browserConn, _, err := websocket.Dial(ctx, proxyWSURL, nil)
	if err != nil {
		t.Fatalf("browser dial failed: %v", err)
	}
	defer browserConn.Close(websocket.StatusNormalClosure, "done")

	// Send a message through the proxy.
	msg := []byte("hello terminal")
	if err := browserConn.Write(ctx, websocket.MessageBinary, msg); err != nil {
		t.Fatalf("browser write: %v", err)
	}

	// Read echoed response.
	_, data, err := browserConn.Read(ctx)
	if err != nil {
		t.Fatalf("browser read: %v", err)
	}

	expected := "echo:hello terminal"
	if string(data) != expected {
		t.Errorf("expected %q, got %q", expected, string(data))
	}
}

// connectAgentWithMismatch is like connectAgent but lets the caller specify a
// different URL in the getTerminalEndpoint response than what was advertised
// at registration.
func connectAgentWithMismatch(t *testing.T, url, name, advertiseAddr, respURL string) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(url, "http")
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	regReq, _ := hub.NewRequest("reg-1", "register", &hub.RegisterParams{
		Name:     name,
		Profiles: map[string]hub.ProfileInfo{"default": {Description: "test"}},
		Ttyd:     hub.TtydInfo{AdvertiseAddress: advertiseAddr, BasePort: 0},
	})
	data, _ := json.Marshal(regReq)
	conn.Write(context.Background(), websocket.MessageText, data)
	conn.Read(context.Background()) // ack

	go func() {
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var req hub.Request
			json.Unmarshal(data, &req)

			var resp *hub.Response
			switch req.Method {
			case "getTerminalEndpoint":
				result, _ := json.Marshal(hub.GetTerminalEndpointResult{
					URL: respURL,
				})
				resp = &hub.Response{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  result,
				}
			case "ping":
				result, _ := json.Marshal(hub.PongResult{Pong: true})
				resp = &hub.Response{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  result,
				}
			default:
				resp = hub.NewErrorResponse(req.ID, hub.RPCErrNotFound, "unknown method")
			}

			respData, _ := json.Marshal(resp)
			conn.Write(context.Background(), websocket.MessageText, respData)
		}
	}()
}

func TestHandleTerminalProxy_AddressMismatch(t *testing.T) {
	h, hubURL := startTestHub(t, "")
	connectAgentWithMismatch(t, hubURL, "mismatch-agent", "10.0.0.1", "ws://192.168.1.100:7681/ws/terminal/sess-1")
	waitForAgent(t, h, "mismatch-agent")

	mux := http.NewServeMux()

	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}", HandleTerminalProxy(h, nil, 0, ""))

	proxySrv := httptest.NewServer(mux)
	defer proxySrv.Close()

	resp, err := http.Get(proxySrv.URL + "/ws/terminal/mismatch-agent/sess-1")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("expected 502, got %d", resp.StatusCode)
	}
}

func TestHandleTerminalProxy_EmptyURL(t *testing.T) {
	h, hubURL := startTestHub(t, "")
	connectAgentWithMismatch(t, hubURL, "empty-addr-agent", "10.0.0.1", "")
	waitForAgent(t, h, "empty-addr-agent")

	mux := http.NewServeMux()

	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}", HandleTerminalProxy(h, nil, 0, ""))

	proxySrv := httptest.NewServer(mux)
	defer proxySrv.Close()

	resp, err := http.Get(proxySrv.URL + "/ws/terminal/empty-addr-agent/sess-1")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("expected 502, got %d", resp.StatusCode)
	}
}

func TestHandleTerminalProxy_BadScheme(t *testing.T) {
	h, hubURL := startTestHub(t, "")
	connectAgentWithMismatch(t, hubURL, "bad-scheme-agent", "10.0.0.1", "http://10.0.0.1:7681/ws/terminal/sess-1")
	waitForAgent(t, h, "bad-scheme-agent")

	mux := http.NewServeMux()

	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}", HandleTerminalProxy(h, nil, 0, ""))

	proxySrv := httptest.NewServer(mux)
	defer proxySrv.Close()

	resp, err := http.Get(proxySrv.URL + "/ws/terminal/bad-scheme-agent/sess-1")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("expected 502, got %d", resp.StatusCode)
	}
}

func TestHandleTerminalProxy_MalformedURL(t *testing.T) {
	h, hubURL := startTestHub(t, "")
	connectAgentWithMismatch(t, hubURL, "malformed-agent", "10.0.0.1", "://missing-scheme")
	waitForAgent(t, h, "malformed-agent")

	mux := http.NewServeMux()

	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}", HandleTerminalProxy(h, nil, 0, ""))

	proxySrv := httptest.NewServer(mux)
	defer proxySrv.Close()

	resp, err := http.Get(proxySrv.URL + "/ws/terminal/malformed-agent/sess-1")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("expected 502, got %d", resp.StatusCode)
	}
}

// TestHandleTerminalProxy_SurvivesReadTimeout verifies that WebSocket terminal
// connections survive past the HTTP server's ReadTimeout. Before the fix, the
// server's ReadTimeout (10s) set a deadline on the underlying TCP connection
// that killed idle WebSocket sessions.
func TestHandleTerminalProxy_SurvivesReadTimeout(t *testing.T) {
	// Start a mock ttyd WebSocket server that echoes messages.
	mockTtyd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if err != nil {
			t.Errorf("mock ttyd accept: %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")

		for {
			msgType, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			echo := append([]byte("echo:"), data...)
			if err := conn.Write(r.Context(), msgType, echo); err != nil {
				return
			}
		}
	}))
	defer mockTtyd.Close()

	mockAddr := strings.TrimPrefix(mockTtyd.URL, "http://")
	mockHost := strings.SplitN(mockAddr, ":", 2)[0]

	h, hubURL := startTestHub(t, mockTtyd.URL)
	connectAgent(t, hubURL, "timeout-agent", mockHost, mockAddr)
	waitForAgent(t, h, "timeout-agent")

	// Use NewUnstartedServer so we can set a short ReadTimeout that would
	// kill WebSocket connections without the fix.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}", HandleTerminalProxy(h, nil, 0, ""))
	proxySrv := httptest.NewUnstartedServer(mux)
	proxySrv.Config.ReadTimeout = 150 * time.Millisecond
	proxySrv.Config.WriteTimeout = 35 * time.Second
	proxySrv.Start()
	defer proxySrv.Close()

	// Connect browser WebSocket.
	proxyWSURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http") + "/ws/terminal/timeout-agent/sess-1"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	browserConn, _, err := websocket.Dial(ctx, proxyWSURL, nil)
	if err != nil {
		t.Fatalf("browser dial failed: %v", err)
	}
	defer browserConn.Close(websocket.StatusNormalClosure, "done")

	// Wait longer than the ReadTimeout — without the fix this kills the connection.
	time.Sleep(300 * time.Millisecond)

	// Send a message — should still work if deadlines were properly cleared.
	msg := []byte("still alive")
	if err := browserConn.Write(ctx, websocket.MessageBinary, msg); err != nil {
		t.Fatalf("browser write after ReadTimeout: %v", err)
	}

	_, data, err := browserConn.Read(ctx)
	if err != nil {
		t.Fatalf("browser read after ReadTimeout: %v (connection killed by server ReadTimeout)", err)
	}

	expected := "echo:still alive"
	if string(data) != expected {
		t.Errorf("expected %q, got %q", expected, string(data))
	}
}

func TestHandleTerminalProxy_OriginRejected(t *testing.T) {
	h := hub.New(30*time.Second, 5*time.Second, 15*time.Second, 5*time.Minute, 0)
	h.Start()
	defer h.Stop()

	mux := http.NewServeMux()

	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}", HandleTerminalProxy(h, []string{"example.com"}, 0, ""))

	proxySrv := httptest.NewServer(mux)
	defer proxySrv.Close()

	// Send a WebSocket upgrade request with a non-matching Origin header.
	// The coder/websocket library enforces OriginPatterns before upgrading,
	// so the response should not be 101 Switching Protocols.
	req, err := http.NewRequest(http.MethodGet, proxySrv.URL+"/ws/terminal/some-agent/sess-1", nil)
	if err != nil {
		t.Fatalf("creating request: %v", err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set("Origin", "https://evil.com")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusSwitchingProtocols {
		t.Errorf("expected origin to be rejected (non-101), got 101 Switching Protocols")
	}
}

// ---------------------------------------------------------------------------
// Idle-closing connection infrastructure
// ---------------------------------------------------------------------------

// idleClosingConn wraps a net.Conn and closes it if no data is transferred
// within idleTimeout. The timer is reset on every Read/Write that moves bytes.
// This simulates OS/NAT idle connection drops. reads and writes count the
// Read/Write calls that moved bytes so tests can observe keepalive traffic.
type idleClosingConn struct {
	net.Conn
	idleTimeout time.Duration
	timer       *time.Timer
	mu          sync.Mutex
	reads       atomic.Int64
	writes      atomic.Int64
}

func newIdleClosingConn(c net.Conn, idleTimeout time.Duration) *idleClosingConn {
	ic := &idleClosingConn{
		Conn:        c,
		idleTimeout: idleTimeout,
	}
	ic.timer = time.AfterFunc(idleTimeout, func() {
		c.Close()
	})
	return ic
}

func (ic *idleClosingConn) resetTimer() {
	ic.mu.Lock()
	defer ic.mu.Unlock()
	ic.timer.Reset(ic.idleTimeout)
}

func (ic *idleClosingConn) Read(b []byte) (int, error) {
	n, err := ic.Conn.Read(b)
	if n > 0 {
		ic.resetTimer()
		ic.reads.Add(1)
	}
	return n, err
}

func (ic *idleClosingConn) Write(b []byte) (int, error) {
	n, err := ic.Conn.Write(b)
	if n > 0 {
		ic.resetTimer()
		ic.writes.Add(1)
	}
	return n, err
}

func (ic *idleClosingConn) Close() error {
	ic.mu.Lock()
	ic.timer.Stop()
	ic.mu.Unlock()
	return ic.Conn.Close()
}

// idleClosingListener wraps a net.Listener and wraps every accepted connection
// in an idleClosingConn so that idle connections are dropped. It records the
// accepted connections so tests can inspect their traffic counters.
type idleClosingListener struct {
	net.Listener
	idleTimeout time.Duration

	mu       sync.Mutex
	accepted []*idleClosingConn
}

func (l *idleClosingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	ic := newIdleClosingConn(c, l.idleTimeout)
	l.mu.Lock()
	l.accepted = append(l.accepted, ic)
	l.mu.Unlock()
	return ic, nil
}

// onlyConn returns the single connection accepted so far, failing the test if
// there is not exactly one.
func (l *idleClosingListener) onlyConn(t *testing.T) *idleClosingConn {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.accepted) != 1 {
		t.Fatalf("expected exactly 1 accepted connection, got %d", len(l.accepted))
	}
	return l.accepted[0]
}

// keepaliveEvery returns a keepaliveConfig whose pong timeout equals its
// interval, matching production semantics.
func keepaliveEvery(d time.Duration) keepaliveConfig {
	return keepaliveConfig{interval: d, pongTimeout: d}
}

// waitIdleWithPings stays idle until both conditions hold: at least minIdle
// has elapsed since the call, and count has grown by at least wantPings over
// its value at the call. It fails the test, reporting the observed count and
// the elapsed time, if that has not happened within timeout.
//
// Counter assumptions: count tracks idleClosingConn Read or Write calls that
// moved bytes. While the browser is idle only ping/pong control frames flow,
// so every counted call after the baseline is keepalive traffic. The kernel
// or the WebSocket library may coalesce several frames into one call; that
// can only undercount pings, which errs toward failing the test, not passing.
func waitIdleWithPings(t *testing.T, count *atomic.Int64, wantPings int64, minIdle, timeout time.Duration, what string) {
	t.Helper()
	base := count.Load()
	start := time.Now()
	for {
		got := count.Load() - base
		elapsed := time.Since(start)
		if got >= wantPings && elapsed >= minIdle {
			return
		}
		if elapsed > timeout {
			t.Fatalf("saw %d of %d %s after %v idle (want >= %v idle within %v)",
				got, wantPings, what, elapsed.Round(time.Millisecond), minIdle, timeout)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// Keepalive test
// ---------------------------------------------------------------------------

// TestHandleTerminalProxy_KeepalivePreventsDrop verifies that the proxy sends
// periodic keepalive pings that prevent idle OS/NAT connection drops.
//
// The mock ttyd server's listener is wrapped in an idleClosingListener that
// forcibly closes any connection that is idle for longer than idleTimeout.
// Without keepalive pings from the hub to the ttyd connection the relay
// silently dies once that connection goes idle.
//
// What is asserted: after the handshake the browser stays idle for at least
// 2× idleTimeout, during which at least wantPings hub→ttyd pings are read on
// the ttyd-side conn, and then a write/echo round trip still succeeds. So the
// test fails both when the ttyd pings are missing (the ping count never
// arrives) and when pings are sent but do not keep the conn alive (the idle
// wrapper closes it and the round trip fails).
//
// The ping interval is 20ms against a 300ms idle timeout (a 15× margin), and
// the pong timeout is generous, so a loaded machine (e.g. the full suite under
// -race) cannot turn a late pong or a slipped ticker into a dropped
// connection. The wait is bounded by an overall 5s deadline.
func TestHandleTerminalProxy_KeepalivePreventsDrop(t *testing.T) {
	const (
		pingInterval = 20 * time.Millisecond
		idleTimeout  = 15 * pingInterval
		wantPings    = 5
	)
	keepalive := keepaliveConfig{interval: pingInterval, pongTimeout: 5 * time.Second}

	// Create the underlying TCP listener manually so we can wrap it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	idleLn := &idleClosingListener{Listener: ln, idleTimeout: idleTimeout}

	// Start the mock ttyd WebSocket server on the idle-closing listener.
	// handshakeDone is closed once the upgrade request has been read, so any
	// later reads on the ttyd-side conn are post-handshake frames.
	handshakeDone := make(chan struct{})
	var handshakeOnce sync.Once
	ttydSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				InsecureSkipVerify: true,
				Subprotocols:       []string{"tty"},
			})
			if err != nil {
				// Connection may have been killed by the idle wrapper — that is expected.
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "done")
			handshakeOnce.Do(func() { close(handshakeDone) })

			for {
				msgType, data, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				echo := append([]byte("echo:"), data...)
				if err := conn.Write(r.Context(), msgType, echo); err != nil {
					return
				}
			}
		}),
	}
	go ttydSrv.Serve(idleLn) //nolint:errcheck
	t.Cleanup(func() { ttydSrv.Close() })

	// Determine the address for agent registration.
	ttydAddr := idleLn.Addr().String() // host:port
	ttydHost := strings.SplitN(ttydAddr, ":", 2)[0]

	// Start hub and connect an agent that points at the mock ttyd.
	h, hubURL := startTestHub(t, "http://"+ttydAddr)
	connectAgent(t, hubURL, "keepalive-agent", ttydHost, ttydAddr)
	waitForAgent(t, h, "keepalive-agent")

	// Start the proxy server with a short ping interval and a generous pong
	// timeout.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}", handleTerminalProxy(h, nil, keepalive, 0, ""))
	proxySrv := httptest.NewServer(mux)
	defer proxySrv.Close()

	// Connect a browser WebSocket through the proxy.
	proxyWSURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http") + "/ws/terminal/keepalive-agent/sess-1"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	browserConn, _, err := websocket.Dial(ctx, proxyWSURL, nil)
	if err != nil {
		t.Fatalf("browser dial failed: %v", err)
	}
	defer browserConn.Close(websocket.StatusNormalClosure, "done")

	// The coder/websocket library requires Read to be called concurrently so
	// that it can process incoming control frames (Ping) and auto-respond with
	// Pong. Without this, the proxy's pingKeepalive targeting browserConn would
	// time out waiting for the pong and tear down the connection.
	type readResult struct {
		msgType websocket.MessageType
		data    []byte
		err     error
	}
	readCh := make(chan readResult, 1)
	go func() {
		msgType, data, err := browserConn.Read(ctx)
		readCh <- readResult{msgType, data, err}
	}()

	// Stay idle for 2× idleTimeout and until several hub→ttyd pings have been
	// observed.
	// WITHOUT keepalive on ttydConn: nothing is read on the ttyd-side conn
	// after the handshake, so the wait fails.
	// WITH pings that do not reset the idle timer: the wrapper closes the
	// ttyd-side conn after idleTimeout, so the round trip below fails.
	// WITH keepalive: each ping is a read on the ttyd-side conn and resets
	// its idle timer.
	select {
	case <-handshakeDone:
	case <-ctx.Done():
		t.Fatal("mock ttyd never completed the WebSocket handshake")
	}
	ttydSide := idleLn.onlyConn(t)
	waitIdleWithPings(t, &ttydSide.reads, wantPings, 2*idleTimeout, 5*time.Second,
		"hub→ttyd keepalive pings (ttyd pingKeepalive missing?)")

	// Try to send a message — should succeed only if the connection survived.
	msg := []byte("hello after idle")
	if err := browserConn.Write(ctx, websocket.MessageBinary, msg); err != nil {
		t.Fatalf("browser write after idle period: %v (ttyd conn was dropped — pings did not keep it alive)", err)
	}

	// Read the echo response via the background goroutine.
	result := <-readCh
	if result.err != nil {
		t.Fatalf("browser read after idle period: %v (ttyd conn was dropped — pings did not keep it alive)", result.err)
	}

	expected := "echo:hello after idle"
	if string(result.data) != expected {
		t.Errorf("expected %q, got %q", expected, string(result.data))
	}
}

// TestHandleTerminalProxy_RelayKeepalivePreventsBrowserDrop verifies that the
// relay path sends periodic keepalive pings to browserConn so that idle
// OS/NAT firewalls do not drop the browser→hub TCP connection.
//
// The proxy server's listener is wrapped in an idleClosingListener that closes
// any connection idle for longer than idleTimeout.
//
// What is asserted: after the browser dials it stays idle for at least
// 2× idleTimeout, during which at least wantPings proxy→browser pings are
// written on the proxy-side accepted conn, and then a write/echo round trip
// still succeeds. So the test fails both when the relay path sends no pings to
// browserConn (the ping count never arrives) and when pings are sent but do
// not keep the conn alive (the idle wrapper closes it and the round trip
// fails).
//
// The ping interval is 20ms against a 300ms idle timeout (a 15× margin), and
// the pong timeout is generous, so a loaded machine (e.g. the full suite under
// -race) cannot turn a late pong or a slipped ticker into a dropped
// connection. The wait is bounded by an overall 5s deadline.
func TestHandleTerminalProxy_RelayKeepalivePreventsBrowserDrop(t *testing.T) {
	const (
		pingInterval = 20 * time.Millisecond
		idleTimeout  = 15 * pingInterval
		wantPings    = 5
	)
	keepalive := keepaliveConfig{interval: pingInterval, pongTimeout: 5 * time.Second}

	// Start hub and connect a relay-mode agent.
	h, hubURL := startTestHub(t, "")
	connectRelayAgent(t, hubURL, "relay-keepalive-agent")
	waitForAgent(t, h, "relay-keepalive-agent")

	// Create the proxy server's TCP listener manually so we can wrap it in
	// an idleClosingListener. This simulates a NAT/OS that drops the
	// browser→hub connection when no data flows for idleTimeout.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	idleLn := &idleClosingListener{Listener: ln, idleTimeout: idleTimeout}

	// Register the proxy handler with a short ping interval and a generous
	// pong timeout.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}",
		handleTerminalProxy(h, nil, keepalive, 0, ""))

	proxySrv := httptest.NewUnstartedServer(mux)
	proxySrv.Listener = idleLn
	proxySrv.Start()
	defer proxySrv.Close()

	sessionID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	proxyWSURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http") + "/ws/terminal/relay-keepalive-agent/" + sessionID

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	browserConn, _, err := websocket.Dial(ctx, proxyWSURL, nil)
	if err != nil {
		t.Fatalf("browser dial failed: %v", err)
	}
	defer browserConn.Close(websocket.StatusNormalClosure, "done")

	// The coder/websocket library requires Read to be called concurrently so
	// that it can process incoming Ping control frames and auto-respond with
	// Pong. Without this, a pingKeepalive targeting browserConn would time out
	// waiting for the pong and tear down the connection.
	type readResult struct {
		msgType websocket.MessageType
		data    []byte
		err     error
	}
	readCh := make(chan readResult, 1)
	go func() {
		msgType, data, err := browserConn.Read(ctx)
		readCh <- readResult{msgType, data, err}
	}()

	// Stay idle for 2× idleTimeout and until several proxy→browser pings have
	// been observed. The upgrade response was written before Dial returned, so
	// every write after the baseline is a ping.
	// WITHOUT keepalive on browserConn: no writes happen and the wait fails.
	// WITH pings that do not reset the idle timer: the wrapper closes the
	// browser conn after idleTimeout, so the round trip below fails.
	// WITH keepalive: each ping is a write that resets the idle timer.
	proxySide := idleLn.onlyConn(t)
	waitIdleWithPings(t, &proxySide.writes, wantPings, 2*idleTimeout, 5*time.Second,
		"proxy→browser keepalive pings (relay path missing pingKeepalive?)")

	// Try to send a message through the (hopefully still-alive) browser conn.
	msg := []byte("relay after idle")
	if err := browserConn.Write(ctx, websocket.MessageBinary, msg); err != nil {
		t.Fatalf("browser write after idle period: %v (browserConn was dropped — pings did not keep it alive)", err)
	}

	// Collect the echo via the background reader.
	result := <-readCh
	if result.err != nil {
		t.Fatalf("browser read after idle period: %v (browserConn was dropped — pings did not keep it alive)", result.err)
	}

	expected := "echo:relay after idle"
	if string(result.data) != expected {
		t.Errorf("expected %q, got %q", expected, string(result.data))
	}
}

// connectRelayAgent registers an agent that responds to getTerminalEndpoint
// with {relay: true}. After sending that response it echoes every binary
// frame it receives back to the hub as a binary frame using the same session
// UUID — simulating a PTY that echoes its input. If joins is given, the join
// flag of each getTerminalEndpoint request is sent on it.
func connectRelayAgent(t *testing.T, hubURL, name string, joins ...chan<- bool) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(hubURL, "http")
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("connectRelayAgent dial: %v", err)
	}

	regReq, _ := hub.NewRequest("reg-1", "register", &hub.RegisterParams{
		Name:     name,
		Profiles: map[string]hub.ProfileInfo{"default": {Description: "relay-test"}},
		Ttyd:     hub.TtydInfo{AdvertiseAddress: ""},
	})
	data, _ := json.Marshal(regReq)
	conn.Write(context.Background(), websocket.MessageText, data)
	conn.Read(context.Background()) // consume ack

	go func() {
		for {
			msgType, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}

			// Binary frames are browser→PTY relay frames: decode, echo back.
			if msgType == websocket.MessageBinary {
				sessionID, payload, err := hub.DecodeTerminalFrame(data)
				if err != nil {
					continue
				}
				echoed := hub.EncodeTerminalFrame(sessionID, append([]byte("echo:"), payload...))
				conn.Write(context.Background(), websocket.MessageBinary, echoed)
				continue
			}

			// Text frames are JSON-RPC requests from the hub.
			var req hub.Request
			if err := json.Unmarshal(data, &req); err != nil {
				continue
			}

			var resp *hub.Response
			switch req.Method {
			case "getTerminalEndpoint":
				if len(joins) > 0 {
					var p hub.GetTerminalEndpointParams
					_ = json.Unmarshal(req.Params, &p)
					joins[0] <- p.Join
				}
				result, _ := json.Marshal(hub.GetTerminalEndpointResult{Relay: true})
				resp = &hub.Response{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  result,
				}
			case "ping":
				result, _ := json.Marshal(hub.PongResult{Pong: true})
				resp = &hub.Response{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  result,
				}
			default:
				resp = hub.NewErrorResponse(req.ID, hub.RPCErrNotFound, "unknown method")
			}

			respData, _ := json.Marshal(resp)
			conn.Write(context.Background(), websocket.MessageText, respData)
		}
	}()
}

// TestHandleTerminalProxy_RelayMode verifies the hub relay path end-to-end:
// the agent responds with {relay: true}, the browser sends a binary frame,
// the hub forwards it to the agent as a binary relay frame, the mock agent
// echoes it back, and the browser receives the echoed data.
func TestHandleTerminalProxy_RelayMode(t *testing.T) {
	// startTestHub already handles the register + HandleAgentConnection lifecycle.
	h, hubURL := startTestHub(t, "")
	connectRelayAgent(t, hubURL, "relay-agent")
	waitForAgent(t, h, "relay-agent")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}", HandleTerminalProxy(h, nil, 0, ""))
	proxySrv := httptest.NewServer(mux)
	defer proxySrv.Close()

	sessionID := "11111111-2222-3333-4444-555555555555"
	proxyWSURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http") + "/ws/terminal/relay-agent/" + sessionID

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	browserConn, _, err := websocket.Dial(ctx, proxyWSURL, nil)
	if err != nil {
		t.Fatalf("browser dial: %v", err)
	}
	defer browserConn.Close(websocket.StatusNormalClosure, "done")

	msg := []byte("relay input")
	if err := browserConn.Write(ctx, websocket.MessageBinary, msg); err != nil {
		t.Fatalf("browser write: %v", err)
	}

	_, data, err := browserConn.Read(ctx)
	if err != nil {
		t.Fatalf("browser read: %v", err)
	}

	expected := "echo:relay input"
	if string(data) != expected {
		t.Errorf("expected %q, got %q", expected, string(data))
	}
}

// TestHandleTerminalProxy_BackwardCompat_DirectDial verifies that the legacy
// direct-dial path still works when the agent returns a URL instead of
// {relay: true}. This exercises the same code path as the existing
// TestHandleTerminalProxy_Relay test (which is confusingly named).
func TestHandleTerminalProxy_BackwardCompat_DirectDial(t *testing.T) {
	// Mock ttyd that echoes messages.
	mockTtyd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("mock ttyd accept: %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		for {
			msgType, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			_ = conn.Write(r.Context(), msgType, append([]byte("direct:"), data...))
		}
	}))
	defer mockTtyd.Close()

	mockAddr := strings.TrimPrefix(mockTtyd.URL, "http://")
	mockHost := strings.SplitN(mockAddr, ":", 2)[0]

	h, hubURL := startTestHub(t, mockTtyd.URL)
	connectAgent(t, hubURL, "direct-agent", mockHost, mockAddr)
	waitForAgent(t, h, "direct-agent")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}", HandleTerminalProxy(h, nil, 0, ""))
	proxySrv := httptest.NewServer(mux)
	defer proxySrv.Close()

	proxyWSURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http") + "/ws/terminal/direct-agent/sess-direct"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	browserConn, _, err := websocket.Dial(ctx, proxyWSURL, nil)
	if err != nil {
		t.Fatalf("browser dial: %v", err)
	}
	defer browserConn.Close(websocket.StatusNormalClosure, "done")

	msg := []byte("direct input")
	if err := browserConn.Write(ctx, websocket.MessageBinary, msg); err != nil {
		t.Fatalf("browser write: %v", err)
	}

	_, data, err := browserConn.Read(ctx)
	if err != nil {
		t.Fatalf("browser read: %v", err)
	}

	expected := "direct:direct input"
	if string(data) != expected {
		t.Errorf("expected %q, got %q", expected, string(data))
	}
}

// ---------------------------------------------------------------------------
// Idle timeout test
// ---------------------------------------------------------------------------

// TestHandleTerminalProxy_IdleTimeout verifies that a terminal session with
// no activity is closed after the idle timeout fires.
//
// Uses the direct-dial path (agent returns a URL). The idle timer calls
// ctxCancel which tears down the relay goroutines and closes the browser
// WebSocket connection.
//
// Also verifies the positive case: when messages keep flowing the connection
// survives well past the idle timeout.
//
// Neither part depends on tight wall-clock timing: the idle case blocks on a
// Read until the proxy closes the connection (with a deadline far beyond the
// idle timeout), after an initial round trip that has a 500ms idle window to
// finish in; the active case sends messages at a tenth of its idle timeout, so
// a slow scheduler cannot fire the timer early.
func TestHandleTerminalProxy_IdleTimeout(t *testing.T) {
	const (
		// Part 1: long enough that the initial write+echo round trip cannot race
		// the idle close on a starved machine.
		idleTimeout       = 500 * time.Millisecond
		activeIdleTimeout = 500 * time.Millisecond
	)

	// Mock ttyd echo server.
	mockTtyd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
			Subprotocols:       []string{"tty"},
		})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		for {
			msgType, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if err := conn.Write(r.Context(), msgType, append([]byte("echo:"), data...)); err != nil {
				return
			}
		}
	}))
	defer mockTtyd.Close()

	mockAddr := strings.TrimPrefix(mockTtyd.URL, "http://")
	mockHost := strings.SplitN(mockAddr, ":", 2)[0]

	// Part 1: idle connection is closed after idleTimeout.
	t.Run("closes after idle", func(t *testing.T) {
		h, hubURL := startTestHub(t, mockTtyd.URL)
		connectAgent(t, hubURL, "idle-agent", mockHost, mockAddr)
		waitForAgent(t, h, "idle-agent")

		mux := http.NewServeMux()
		mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}",
			handleTerminalProxy(h, nil, keepaliveEvery(5*time.Second), idleTimeout, ""))
		proxySrv := httptest.NewServer(mux)
		defer proxySrv.Close()

		proxyWSURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http") + "/ws/terminal/idle-agent/idle-sess-1"
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		browserConn, _, err := websocket.Dial(ctx, proxyWSURL, nil)
		if err != nil {
			t.Fatalf("browser dial failed: %v", err)
		}
		defer browserConn.Close(websocket.StatusNormalClosure, "done")

		// Send one message to confirm the connection is working.
		if err := browserConn.Write(ctx, websocket.MessageBinary, []byte("ping")); err != nil {
			t.Fatalf("initial write failed: %v", err)
		}
		// Read the echo so we know the message round-tripped.
		if _, _, err := browserConn.Read(ctx); err != nil {
			t.Fatalf("initial read failed: %v", err)
		}

		// Now go idle and block on a Read. The browser sends nothing, so the
		// only thing that can end this Read is the proxy closing the
		// connection when the idle timer fires. The read deadline is far
		// beyond idleTimeout so a slow timer under load still passes, while
		// a proxy that never enforces the idle timeout fails clearly.
		readCtx, readCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer readCancel()
		_, data, readErr := browserConn.Read(readCtx)
		switch {
		case readErr == nil:
			t.Errorf("expected connection to be closed after idle timeout, but read returned %q", data)
		case readCtx.Err() != nil:
			t.Errorf("connection not closed within 5s of going idle (idleTimeout %v): %v", idleTimeout, readErr)
		}
	})

	// Part 2: active connection survives past the idle timeout.
	t.Run("stays open while active", func(t *testing.T) {
		h2, hubURL2 := startTestHub(t, mockTtyd.URL)
		connectAgent(t, hubURL2, "active-agent", mockHost, mockAddr)
		waitForAgent(t, h2, "active-agent")

		mux2 := http.NewServeMux()
		mux2.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}",
			handleTerminalProxy(h2, nil, keepaliveEvery(5*time.Second), activeIdleTimeout, ""))
		proxySrv2 := httptest.NewServer(mux2)
		defer proxySrv2.Close()

		proxyWSURL2 := "ws" + strings.TrimPrefix(proxySrv2.URL, "http") + "/ws/terminal/active-agent/active-sess-1"
		ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel2()

		browserConn2, _, err := websocket.Dial(ctx2, proxyWSURL2, nil)
		if err != nil {
			t.Fatalf("browser dial failed: %v", err)
		}
		defer browserConn2.Close(websocket.StatusNormalClosure, "done")

		// Keep sending messages at a tenth of the idle timeout to reset it
		// repeatedly, until 2× activeIdleTimeout has elapsed — well past a
		// single timeout window. The 10× margin between message gap and idle
		// timeout absorbs scheduler delays and slow round trips under load.
		tickInterval := activeIdleTimeout / 10
		start := time.Now()
		for i := 0; time.Since(start) < 2*activeIdleTimeout; i++ {
			time.Sleep(tickInterval)
			msg := []byte("keepalive")
			if err := browserConn2.Write(ctx2, websocket.MessageBinary, msg); err != nil {
				t.Fatalf("write at round %d failed: %v", i, err)
			}
			_, data, err := browserConn2.Read(ctx2)
			if err != nil {
				t.Fatalf("read at round %d failed: %v (connection closed despite activity)", i, err)
			}
			if string(data) != "echo:keepalive" {
				t.Errorf("round %d: expected echo:keepalive, got %q", i, data)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Session limit test
// ---------------------------------------------------------------------------

// TestHandleTerminalProxy_SessionLimit verifies that the hub enforces a
// concurrent terminal session cap. The direct-dial path checks the limit
// before the WebSocket upgrade, so the rejected request gets HTTP 503.
func TestHandleTerminalProxy_SessionLimit(t *testing.T) {
	const maxSessions = 2

	// Mock ttyd echo server — keeps connections open indefinitely.
	mockTtyd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
			Subprotocols:       []string{"tty"},
		})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		// Block until context cancelled (connection held open).
		for {
			msgType, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if err := conn.Write(r.Context(), msgType, append([]byte("echo:"), data...)); err != nil {
				return
			}
		}
	}))
	defer mockTtyd.Close()

	mockAddr := strings.TrimPrefix(mockTtyd.URL, "http://")
	mockHost := strings.SplitN(mockAddr, ":", 2)[0]

	// Build a hub with the session limit.
	h := hub.New(30*time.Second, 5*time.Second, 15*time.Second, 5*time.Minute, maxSessions)
	h.Start()
	t.Cleanup(h.Stop)

	// Reuse the agent-registration HTTP server from startTestHub.
	agentSrv := httptest.NewServer(agentRegistrationHandler(t, h))
	t.Cleanup(agentSrv.Close)

	// Register the agent.
	connectAgent(t, agentSrv.URL, "limit-agent", mockHost, mockAddr)
	waitForAgent(t, h, "limit-agent")

	// Start the proxy server.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}",
		handleTerminalProxy(h, nil, keepaliveEvery(time.Second), 0, ""))
	proxySrv := httptest.NewServer(mux)
	defer proxySrv.Close()

	baseURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http") + "/ws/terminal/limit-agent/"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Open maxSessions connections — all should succeed.
	conns := make([]*websocket.Conn, maxSessions)
	for i := range maxSessions {
		url := baseURL + "sess-limit-" + string(rune('1'+i))
		conn, _, err := websocket.Dial(ctx, url, nil)
		if err != nil {
			t.Fatalf("connection %d failed: %v", i+1, err)
		}
		conns[i] = conn
	}
	t.Cleanup(func() {
		for _, c := range conns {
			if c != nil {
				c.Close(websocket.StatusNormalClosure, "test done")
			}
		}
	})

	// Verify the hub tracks exactly maxSessions sessions.
	if got := h.TerminalSessionCount(); got != maxSessions {
		t.Errorf("expected %d active sessions, got %d", maxSessions, got)
	}

	// A 3rd connection must be rejected with 503.
	resp, err := http.Get(proxySrv.URL + "/ws/terminal/limit-agent/sess-limit-extra")
	if err != nil {
		t.Fatalf("3rd connection request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("expected 503 for 3rd connection, got %d", resp.StatusCode)
	}

	// Close one of the open sessions.
	conns[0].Close(websocket.StatusNormalClosure, "releasing slot")
	conns[0] = nil

	// Poll until the hub unregisters the session (UntrackTerminalSession runs
	// in a defer inside the handler goroutine).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.TerminalSessionCount() < maxSessions {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := h.TerminalSessionCount(); got >= maxSessions {
		t.Fatalf("session count did not drop after close: still %d", got)
	}

	// A new connection should now succeed.
	newConn, _, err := websocket.Dial(ctx, baseURL+"sess-limit-new", nil)
	if err != nil {
		t.Fatalf("new connection after slot freed failed: %v", err)
	}
	defer newConn.Close(websocket.StatusNormalClosure, "done")
}

// ---------------------------------------------------------------------------
// Relay path idle timeout test
// ---------------------------------------------------------------------------

// TestHandleTerminalProxy_RelayIdleTimeout verifies idle timeout enforcement on
// the relay path (endpoint.Relay=true). Mirrors TestHandleTerminalProxy_IdleTimeout
// but uses connectRelayAgent instead of a direct-dial agent.
func TestHandleTerminalProxy_RelayIdleTimeout(t *testing.T) {
	const (
		// Part 1: long enough that the initial write+echo round trip cannot race
		// the idle close on a starved machine.
		idleTimeout       = 500 * time.Millisecond
		activeIdleTimeout = 500 * time.Millisecond
	)

	// Part 1: idle connection is closed after idleTimeout.
	t.Run("closes after idle", func(t *testing.T) {
		h, hubURL := startTestHub(t, "")
		connectRelayAgent(t, hubURL, "relay-idle-agent")
		waitForAgent(t, h, "relay-idle-agent")

		mux := http.NewServeMux()
		mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}",
			handleTerminalProxy(h, nil, keepaliveEvery(5*time.Second), idleTimeout, ""))
		proxySrv := httptest.NewServer(mux)
		defer proxySrv.Close()

		sessionID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		proxyWSURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http") + "/ws/terminal/relay-idle-agent/" + sessionID
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		browserConn, _, err := websocket.Dial(ctx, proxyWSURL, nil)
		if err != nil {
			t.Fatalf("browser dial failed: %v", err)
		}
		defer browserConn.Close(websocket.StatusNormalClosure, "done")

		// Send one message to confirm the connection is working.
		if err := browserConn.Write(ctx, websocket.MessageBinary, []byte("ping")); err != nil {
			t.Fatalf("initial write failed: %v", err)
		}
		// Read the echo to confirm message round-tripped.
		if _, _, err := browserConn.Read(ctx); err != nil {
			t.Fatalf("initial read failed: %v", err)
		}

		// Go idle and block on a Read; only the proxy closing the connection
		// when the idle timer fires can end it. See
		// TestHandleTerminalProxy_IdleTimeout for the rationale.
		readCtx, readCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer readCancel()
		_, data, readErr := browserConn.Read(readCtx)
		switch {
		case readErr == nil:
			t.Errorf("expected connection to be closed after idle timeout, but read returned %q", data)
		case readCtx.Err() != nil:
			t.Errorf("connection not closed within 5s of going idle (idleTimeout %v): %v", idleTimeout, readErr)
		}
	})

	// Part 2: active connection survives past the idle timeout.
	t.Run("stays open while active", func(t *testing.T) {
		h2, hubURL2 := startTestHub(t, "")
		connectRelayAgent(t, hubURL2, "relay-active-agent")
		waitForAgent(t, h2, "relay-active-agent")

		mux2 := http.NewServeMux()
		mux2.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}",
			handleTerminalProxy(h2, nil, keepaliveEvery(5*time.Second), activeIdleTimeout, ""))
		proxySrv2 := httptest.NewServer(mux2)
		defer proxySrv2.Close()

		sessionID := "11111111-2222-3333-4444-aaaaaaaaaaaa"
		proxyWSURL2 := "ws" + strings.TrimPrefix(proxySrv2.URL, "http") + "/ws/terminal/relay-active-agent/" + sessionID
		ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel2()

		browserConn2, _, err := websocket.Dial(ctx2, proxyWSURL2, nil)
		if err != nil {
			t.Fatalf("browser dial failed: %v", err)
		}
		defer browserConn2.Close(websocket.StatusNormalClosure, "done")

		// Keep sending messages at a tenth of the idle timeout to reset it
		// repeatedly, until 2× activeIdleTimeout has elapsed — well past a
		// single timeout window. The 10× margin between message gap and idle
		// timeout absorbs scheduler delays and slow round trips under load.
		tickInterval := activeIdleTimeout / 10
		start := time.Now()
		for i := 0; time.Since(start) < 2*activeIdleTimeout; i++ {
			time.Sleep(tickInterval)
			msg := []byte("keepalive")
			if err := browserConn2.Write(ctx2, websocket.MessageBinary, msg); err != nil {
				t.Fatalf("write at round %d failed: %v", i, err)
			}
			_, data, err := browserConn2.Read(ctx2)
			if err != nil {
				t.Fatalf("read at round %d failed: %v (connection closed despite activity)", i, err)
			}
			if string(data) != "echo:keepalive" {
				t.Errorf("round %d: expected echo:keepalive, got %q", i, data)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Relay path session limit test
// ---------------------------------------------------------------------------

// TestHandleTerminalProxy_RelaySessionLimit verifies that the hub enforces a
// concurrent terminal session cap on the relay path (endpoint.Relay=true).
// Mirrors TestHandleTerminalProxy_SessionLimit but uses connectRelayAgent.
func TestHandleTerminalProxy_RelaySessionLimit(t *testing.T) {
	const maxSessions = 2

	// Build a hub with the session limit.
	h := hub.New(30*time.Second, 5*time.Second, 15*time.Second, 5*time.Minute, maxSessions)
	h.Start()
	t.Cleanup(h.Stop)

	// Start the agent registration server backed by our hub.
	agentSrv := httptest.NewServer(agentRegistrationHandler(t, h))
	t.Cleanup(agentSrv.Close)

	// Register a relay agent.
	connectRelayAgent(t, agentSrv.URL, "relay-limit-agent")
	waitForAgent(t, h, "relay-limit-agent")

	// Start the proxy server.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}",
		handleTerminalProxy(h, nil, keepaliveEvery(time.Second), 0, ""))
	proxySrv := httptest.NewServer(mux)
	defer proxySrv.Close()

	baseURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http") + "/ws/terminal/relay-limit-agent/"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Session IDs must be valid UUIDs for the relay path.
	sessionIDs := []string{
		"00000001-0000-0000-0000-000000000001",
		"00000001-0000-0000-0000-000000000002",
	}

	// Open maxSessions connections — all should succeed.
	conns := make([]*websocket.Conn, maxSessions)
	for i := range maxSessions {
		url := baseURL + sessionIDs[i]
		conn, _, err := websocket.Dial(ctx, url, nil)
		if err != nil {
			t.Fatalf("connection %d failed: %v", i+1, err)
		}
		conns[i] = conn
	}
	t.Cleanup(func() {
		for _, c := range conns {
			if c != nil {
				c.Close(websocket.StatusNormalClosure, "test done")
			}
		}
	})

	// Verify the hub tracks exactly maxSessions sessions.
	if got := h.TerminalSessionCount(); got != maxSessions {
		t.Errorf("expected %d active sessions, got %d", maxSessions, got)
	}

	// A 3rd connection must be rejected with 503.
	resp, err := http.Get(proxySrv.URL + "/ws/terminal/relay-limit-agent/00000001-0000-0000-0000-000000000003")
	if err != nil {
		t.Fatalf("3rd connection request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("expected 503 for 3rd connection, got %d", resp.StatusCode)
	}

	// Close one of the open sessions.
	conns[0].Close(websocket.StatusNormalClosure, "releasing slot")
	conns[0] = nil

	// Poll until the hub unregisters the session.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.TerminalSessionCount() < maxSessions {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := h.TerminalSessionCount(); got >= maxSessions {
		t.Fatalf("session count did not drop after close: still %d", got)
	}

	// A new connection should now succeed.
	newConn, _, err := websocket.Dial(ctx, baseURL+"00000001-0000-0000-0000-000000000004", nil)
	if err != nil {
		t.Fatalf("new connection after slot freed failed: %v", err)
	}
	defer newConn.Close(websocket.StatusNormalClosure, "done")
}

// TestHandleTerminalProxy_RelayFanOut covers #806 end to end through the hub
// proxy: two browsers on one session both receive the session's output,
// either one closing leaves the other streaming, and agentd is told whether
// a browser joins a session already open (reuse its relay) or opens it
// afresh (start a new relay that replays or repaints for it).
func TestHandleTerminalProxy_RelayFanOut(t *testing.T) {
	h, hubURL := startTestHub(t, "")
	joins := make(chan bool, 8)
	connectRelayAgent(t, hubURL, "fanout-agent", joins)
	waitForAgent(t, h, "fanout-agent")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}", HandleTerminalProxy(h, nil, 0, ""))
	proxySrv := httptest.NewServer(mux)
	defer proxySrv.Close()

	sessionID := "66666666-7777-8888-9999-000000000000"
	sessionUUID := uuid.MustParse(sessionID)
	proxyWSURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http") + "/ws/terminal/fanout-agent/" + sessionID

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	agent, _ := h.Get("fanout-agent")
	dial := func(name string, wantJoin bool) *websocket.Conn {
		t.Helper()
		c, _, err := websocket.Dial(ctx, proxyWSURL, nil)
		if err != nil {
			t.Fatalf("%s: dial: %v", name, err)
		}
		select {
		case got := <-joins:
			if got != wantJoin {
				t.Fatalf("%s: agentd got join=%v, want %v", name, got, wantJoin)
			}
		case <-ctx.Done():
			t.Fatalf("%s: agentd never got getTerminalEndpoint", name)
		}
		return c
	}
	// The browser's relay registers after the dial returns; wait for it so
	// frames sent next are not dropped for want of a listener.
	waitRelays := func(n int) {
		t.Helper()
		for ctx.Err() == nil {
			if agent.TerminalRelayCount(sessionUUID) == n {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("want %d browser relays on the session, have %d", n, agent.TerminalRelayCount(sessionUUID))
	}
	read := func(name string, c *websocket.Conn, want string) {
		t.Helper()
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("%s: read: %v", name, err)
		}
		if string(data) != want {
			t.Fatalf("%s: got %q, want %q", name, data, want)
		}
	}

	viewer := dial("viewer", false)
	defer viewer.CloseNow()
	waitRelays(1)
	peek := dial("peek", true)
	waitRelays(2)

	// The mock agent echoes input as session output, which the hub must fan
	// out to both browsers.
	if err := viewer.Write(ctx, websocket.MessageBinary, []byte("both")); err != nil {
		t.Fatalf("viewer write: %v", err)
	}
	read("viewer", viewer, "echo:both")
	read("peek", peek, "echo:both")

	peek.Close(websocket.StatusNormalClosure, "peek done")
	waitRelays(1)
	if err := viewer.Write(ctx, websocket.MessageBinary, []byte("after")); err != nil {
		t.Fatalf("viewer write: %v", err)
	}
	read("viewer after peek left", viewer, "echo:after")

	viewer.Close(websocket.StatusNormalClosure, "done")
	waitRelays(0)
	again := dial("reopened viewer", false)
	again.CloseNow()
}
