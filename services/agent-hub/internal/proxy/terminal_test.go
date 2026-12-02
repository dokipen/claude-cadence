package proxy

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
)

// startTestHub creates a hub and HTTP server that accepts agent WebSocket
// connections and registers them. The connected agent responds to
// getTerminalEndpoint with address/port pointing at the mock ttyd server.
func startTestHub(t *testing.T, mockTtydAddr string) (*hub.Hub, string) {
	t.Helper()
	h := hub.New(30*time.Second, 5*time.Second, 15*time.Second, 5*time.Minute, 0)
	h.Start()
	t.Cleanup(h.Stop)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if err != nil {
			t.Errorf("accept ws: %v", err)
			return
		}

		// Read register.
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var req hub.Request
		json.Unmarshal(data, &req)
		var params hub.RegisterParams
		json.Unmarshal(req.Params, &params)

		resp, _ := hub.NewResponse(req.ID, &hub.RegisterResult{Accepted: true})
		respData, _ := json.Marshal(resp)
		conn.Write(r.Context(), websocket.MessageText, respData)

		agent, err := h.Register(params.Name, conn, &params)
		if err != nil {
			conn.Close(websocket.StatusPolicyViolation, err.Error())
			return
		}
		h.HandleAgentConnection(r.Context(), agent)
	}))
	t.Cleanup(srv.Close)

	return h, srv.URL
}

// connectAgent registers an agent that responds to getTerminalEndpoint with
// a URL whose hostname matches the advertised address.
// advertiseIP is the bare IP registered with the hub (validated by
// ValidateAdvertiseAddress). ttydAddr is the host:port used in the response URL.
func connectAgent(t *testing.T, url, name, advertiseIP, ttydAddr string) {
	t.Helper()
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
// This simulates OS/NAT idle connection drops.
type idleClosingConn struct {
	net.Conn
	idleTimeout time.Duration
	timer       *time.Timer
	mu          sync.Mutex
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
	}
	return n, err
}

func (ic *idleClosingConn) Write(b []byte) (int, error) {
	n, err := ic.Conn.Write(b)
	if n > 0 {
		ic.resetTimer()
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
// in an idleClosingConn so that idle connections are dropped.
type idleClosingListener struct {
	net.Listener
	idleTimeout time.Duration
}

func (l *idleClosingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return newIdleClosingConn(c, l.idleTimeout), nil
}

// ---------------------------------------------------------------------------
// Keepalive test
// ---------------------------------------------------------------------------

// TestHandleTerminalProxy_KeepalivePreventsDrop verifies that the proxy sends
// periodic keepalive pings that prevent idle OS/NAT connection drops.
//
// The mock ttyd server's listener is wrapped in an idleClosingListener that
// forcibly closes any connection that is idle for more than 300ms. Without
// keepalive pings from the hub to the ttyd connection the relay silently dies
// and the browser sees an error when it tries to send after the idle period.
//
// pingInterval (100ms) is chosen to be well within the idle timeout (300ms) so
// that pings reliably reset the idle timer on localhost. The pong must arrive
// within pingInterval; 100ms is ample for loopback.
func TestHandleTerminalProxy_KeepalivePreventsDrop(t *testing.T) {
	const idleTimeout = 300 * time.Millisecond

	// Use a ping interval well within the idle timeout.

	// Create the underlying TCP listener manually so we can wrap it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	idleLn := &idleClosingListener{Listener: ln, idleTimeout: idleTimeout}

	// Start the mock ttyd WebSocket server on the idle-closing listener.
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

	// Start the proxy server with a 100ms ping interval — well within the 300ms
	// idle timeout and long enough for loopback pong roundtrips.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}", handleTerminalProxy(h, nil, 100*time.Millisecond, 0, ""))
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

	// Hold idle for longer than the idle timeout.
	// WITHOUT keepalive: the idle timer fires at 300ms, drops the hub→ttyd TCP
	// connection, and the relay goroutine terminates. When the browser sends a
	// message it either gets a write error or reads a close frame.
	// WITH keepalive: pings every 100ms reset the idle timer, so the connection
	// survives the 600ms idle period.
	time.Sleep(600 * time.Millisecond)

	// Try to send a message — should succeed only if the connection survived.
	msg := []byte("hello after idle")
	if err := browserConn.Write(ctx, websocket.MessageBinary, msg); err != nil {
		t.Fatalf("browser write after idle period: %v (connection was dropped — keepalive missing)", err)
	}

	// Read the echo response via the background goroutine.
	result := <-readCh
	if result.err != nil {
		t.Fatalf("browser read after idle period: %v (connection was dropped — keepalive missing)", result.err)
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
// any connection idle for 600ms. With pingInterval = 150ms the pings must keep
// the browser connection alive through a 1.5s idle period. (At 80ms/30ms the
// 30ms pong deadline flaked under a loaded -race run, #784.)
//
// Before the fix: the relay path in handleTerminalProxy has no pingKeepalive
// for browserConn, so the idle timer fires, the TCP connection is closed, and
// the browser's Write/Read after the sleep fails.
// After the fix: pings reset the idle timer and the round-trip succeeds.
func TestHandleTerminalProxy_RelayKeepalivePreventsBrowserDrop(t *testing.T) {
	const (
		idleTimeout  = 600 * time.Millisecond
		pingInterval = 150 * time.Millisecond
		sleepTime    = 1500 * time.Millisecond // 2.5x the idle timeout
	)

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

	// Register the proxy handler with a short ping interval.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}",
		handleTerminalProxy(h, nil, pingInterval, 0, ""))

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

	// Sleep for 2.5× the idle timeout without sending any data.
	// WITHOUT keepalive on browserConn: the idleClosingListener fires at
	// idleTimeout, drops the TCP connection, and the subsequent Write/Read fail.
	// WITH keepalive: pings every pingInterval reset the idle timer so the
	// browser connection survives the full sleepTime idle period.
	time.Sleep(sleepTime)

	// Try to send a message through the (hopefully still-alive) browser conn.
	msg := []byte("relay after idle")
	if err := browserConn.Write(ctx, websocket.MessageBinary, msg); err != nil {
		t.Fatalf("browser write after idle period: %v (browserConn was dropped — relay path missing pingKeepalive)", err)
	}

	// Collect the echo via the background reader.
	result := <-readCh
	if result.err != nil {
		t.Fatalf("browser read after idle period: %v (browserConn was dropped — relay path missing pingKeepalive)", result.err)
	}

	expected := "echo:relay after idle"
	if string(result.data) != expected {
		t.Errorf("expected %q, got %q", expected, string(result.data))
	}
}


// connectRelayAgent registers an agent that responds to getTerminalEndpoint
// with {relay: true}. After sending that response it echoes every binary
// frame it receives back to the hub as a binary frame using the same session
// UUID — simulating a PTY that echoes its input.
func connectRelayAgent(t *testing.T, hubURL, name string) {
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
func TestHandleTerminalProxy_IdleTimeout(t *testing.T) {
	const idleTimeout = 150 * time.Millisecond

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
			handleTerminalProxy(h, nil, 5*time.Second, idleTimeout, ""))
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

		// Now go idle — wait for idleTimeout + a comfortable margin.
		time.Sleep(idleTimeout * 2)

		// The proxy should have cancelled the session context and closed the
		// browser connection. Any further interaction should fail.
		if err := browserConn.Write(ctx, websocket.MessageBinary, []byte("after idle")); err == nil {
			// Write may succeed (data buffered); confirm with a Read.
			readCtx, readCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer readCancel()
			_, _, readErr := browserConn.Read(readCtx)
			if readErr == nil {
				t.Error("expected connection to be closed after idle timeout, but read succeeded")
			}
		}
		// If write returned an error the connection is already closed — that is the expected outcome.
	})

	// Part 2: active connection survives past the idle timeout.
	t.Run("stays open while active", func(t *testing.T) {
		h2, hubURL2 := startTestHub(t, mockTtyd.URL)
		connectAgent(t, hubURL2, "active-agent", mockHost, mockAddr)
		waitForAgent(t, h2, "active-agent")

		mux2 := http.NewServeMux()
		mux2.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}",
			handleTerminalProxy(h2, nil, 5*time.Second, idleTimeout, ""))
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

		// Keep sending messages at half the idle timeout to reset it repeatedly.
		// Total duration is 4× idleTimeout — well past a single timeout window.
		const rounds = 8
		tickInterval := idleTimeout / 2
		for i := range rounds {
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

	// Reuse the agent-registration HTTP server pattern from startTestHub.
	agentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if err != nil {
			t.Errorf("accept ws: %v", err)
			return
		}
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var req hub.Request
		json.Unmarshal(data, &req)
		var params hub.RegisterParams
		json.Unmarshal(req.Params, &params)

		resp, _ := hub.NewResponse(req.ID, &hub.RegisterResult{Accepted: true})
		respData, _ := json.Marshal(resp)
		conn.Write(r.Context(), websocket.MessageText, respData)

		agent, err := h.Register(params.Name, conn, &params)
		if err != nil {
			conn.Close(websocket.StatusPolicyViolation, err.Error())
			return
		}
		h.HandleAgentConnection(r.Context(), agent)
	}))
	t.Cleanup(agentSrv.Close)

	// Register the agent.
	connectAgent(t, agentSrv.URL, "limit-agent", mockHost, mockAddr)
	waitForAgent(t, h, "limit-agent")

	// Start the proxy server.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}",
		handleTerminalProxy(h, nil, time.Second, 0, ""))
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
	const idleTimeout = 150 * time.Millisecond

	// Part 1: idle connection is closed after idleTimeout.
	t.Run("closes after idle", func(t *testing.T) {
		h, hubURL := startTestHub(t, "")
		connectRelayAgent(t, hubURL, "relay-idle-agent")
		waitForAgent(t, h, "relay-idle-agent")

		mux := http.NewServeMux()
		mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}",
			handleTerminalProxy(h, nil, 5*time.Second, idleTimeout, ""))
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

		// Go idle — wait for idleTimeout + comfortable margin.
		time.Sleep(idleTimeout * 2)

		// The proxy should have cancelled the session context and closed the
		// browser connection. Any further interaction should fail.
		if err := browserConn.Write(ctx, websocket.MessageBinary, []byte("after idle")); err == nil {
			// Write may succeed (data buffered); confirm with a Read.
			readCtx, readCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer readCancel()
			_, _, readErr := browserConn.Read(readCtx)
			if readErr == nil {
				t.Error("expected connection to be closed after idle timeout, but read succeeded")
			}
		}
		// If write returned an error the connection is already closed — expected outcome.
	})

	// Part 2: active connection survives past the idle timeout.
	t.Run("stays open while active", func(t *testing.T) {
		h2, hubURL2 := startTestHub(t, "")
		connectRelayAgent(t, hubURL2, "relay-active-agent")
		waitForAgent(t, h2, "relay-active-agent")

		mux2 := http.NewServeMux()
		mux2.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}",
			handleTerminalProxy(h2, nil, 5*time.Second, idleTimeout, ""))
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

		// Keep sending messages at half the idle timeout to reset it repeatedly.
		// Total duration is 4× idleTimeout — well past a single timeout window.
		const rounds = 8
		tickInterval := idleTimeout / 2
		for i := range rounds {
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
	agentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if err != nil {
			t.Errorf("accept ws: %v", err)
			return
		}
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var req hub.Request
		json.Unmarshal(data, &req)
		var params hub.RegisterParams
		json.Unmarshal(req.Params, &params)

		resp, _ := hub.NewResponse(req.ID, &hub.RegisterResult{Accepted: true})
		respData, _ := json.Marshal(resp)
		conn.Write(r.Context(), websocket.MessageText, respData)

		agent, err := h.Register(params.Name, conn, &params)
		if err != nil {
			conn.Close(websocket.StatusPolicyViolation, err.Error())
			return
		}
		h.HandleAgentConnection(r.Context(), agent)
	}))
	t.Cleanup(agentSrv.Close)

	// Register a relay agent.
	connectRelayAgent(t, agentSrv.URL, "relay-limit-agent")
	waitForAgent(t, h, "relay-limit-agent")

	// Start the proxy server.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/terminal/{agent_name}/{session_id}",
		handleTerminalProxy(h, nil, time.Second, 0, ""))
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
