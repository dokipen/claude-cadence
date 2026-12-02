# Agent Hub: Centralized Agent Management

## Problem

agentd instances run independently with static YAML config and a local gRPC API. There is no way to manage multiple agentd instances from a single control plane. As the number of agent machines grows, we need centralized management accessible from `cadence.whatisbackdoor.com` and eventually the web frontend.

## Solution

A new Go service (**agent-hub**) that:
- Accepts outbound WebSocket connections from agentd instances (no firewall changes on agent machines)
- Exposes a REST API for clients to perform CRUD operations on sessions across any registered agentd
- Proxies terminal WebSocket connections from the browser to agentd ttyd instances

## Architecture

```
Browser (REST / WS terminal)
        |
      Caddy (cadence.whatisbackdoor.com)
        |
   +---------+--------+----------+
   |         |        |          |
 /graphql  /api/v1  /ws/term  (frontend)
   |         |        |
 issues   agent-hub  agent-hub
 (4000)   (4200)     (4200)
                |
     +----------+----------+
     |          |          |
   agentd-A  agentd-B  agentd-C
   (mac-1)   (mac-2)   (mac-3)
```

## Key Design Decisions

- **WebSocket** for agentd → hub persistent connection (simpler than gRPC streaming, works through Caddy/proxies)
- **JSON-RPC 2.0** over the WebSocket for structured request/response with correlation IDs
- **agentd initiates** the outbound connection (no inbound firewall changes on agent machines)
- **agentd keeps local gRPC server** running alongside the hub client (both transports active)
- **Hub proxies** terminal WebSocket connections (browser → hub → agentd ttyd)
- **Two separate auth tokens**: REST client → hub (API token) and agentd → hub (agent token)
- **`github.com/coder/websocket`** for WebSocket (modern Go lib, successor to nhooyr.io/websocket)
- **Standard `net/http` ServeMux** (Go 1.22+) for REST routing

---

## Phase 1: Hub Skeleton + agentd Registration

### 1a. New Service: `services/agent-hub/`

```
services/agent-hub/
  cmd/agent-hub/main.go
  internal/
    config/config.go          # Hub config (port, auth, timeouts)
    hub/
      hub.go                  # Core hub: agent registry, routing
      agent.go                # Connected agent state + WS conn
      messages.go             # JSON-RPC message types
    rest/
      server.go               # HTTP server
      handlers.go             # REST endpoint handlers
      middleware.go            # Auth middleware
    proxy/
      terminal.go             # WS terminal relay (Phase 3)
  go.mod
  go.sum
  config.example.yaml
```

Hub config (`config.example.yaml`):

```yaml
host: "127.0.0.1"
port: 4200

auth:
  mode: "token"
  token_env_var: "HUB_API_TOKEN"

hub_auth:
  token_env_var: "HUB_AGENT_TOKEN"

agent_identity:              # see "Agent Identity" below
  mode: transitional         # or "required"
  pin_file: "/var/lib/agent-hub/agent-pins.json"

heartbeat:
  interval: "30s"
  timeout: "10s"

agent_ttl: "5m"

log:
  level: "info"
  format: "json"
```

Core types:

```go
type Hub struct {
    mu     sync.RWMutex
    agents map[string]*ConnectedAgent  // keyed by agent name
}

type ConnectedAgent struct {
    Name       string
    Profiles   map[string]Profile
    Status     AgentStatus  // online, offline
    Conn       *websocket.Conn
    TtydConfig TtydInfo
    pending    map[string]chan json.RawMessage  // req ID -> response chan
    LastSeen   time.Time
}
```

WebSocket accept endpoint: `GET /ws/agent?name=<name>` with `Authorization: Bearer <token>` header

REST endpoint: `GET /api/v1/agents` — list registered agents with status

### 1b. agentd Hub Client

Add optional `hub` config section to agentd (`services/agents/internal/config/config.go`):

```yaml
hub:
  url: "wss://cadence.whatisbackdoor.com/ws/agent"
  name: "mac-mini-1"
  token: ""
  token_env_var: "HUB_AGENT_TOKEN"
  reconnect_interval: "5s"
```

New package: `services/agents/internal/hub/client.go`

- Dials hub WebSocket, sends `register` message (name, profiles, ttyd info)
- Handles heartbeat pong responses
- Reconnects with exponential backoff (1s → 30s max, with jitter)
- Dispatches incoming JSON-RPC requests to the existing `AgentService`

In `cmd/agentd/main.go`: if `cfg.Hub` is set, start hub client goroutine alongside the gRPC server.

### 1c. Caddy Changes

Add to `infrastructure/Caddyfile`:

```
handle /api/v1/* {
    reverse_proxy localhost:4200
}
handle /ws/agent {
    reverse_proxy localhost:4200
}
handle /ws/terminal/* {
    reverse_proxy localhost:4200
}
```

---

## Phase 2: Session CRUD via Hub

### REST API

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/v1/agents` | List registered agentd instances |
| GET | `/api/v1/agents/:name` | Get agentd info (profiles, status) |
| POST | `/api/v1/agents/:name/sessions` | CreateSession |
| GET | `/api/v1/agents/:name/sessions` | ListSessions |
| GET | `/api/v1/agents/:name/sessions/:id` | GetSession |
| DELETE | `/api/v1/agents/:name/sessions/:id` | DestroySession (`?force=true` for running sessions) |

Query parameters for filtering: `?profile=code-reviewer&state=running`

`DELETE /api/v1/agents/:name/sessions/:id` on a running session returns
`409 Conflict` with an `error` message explaining that the session must be
stopped first or the request retried with `?force=true`. With `force=true`
agentd SIGKILLs the session's whole process group (the agent and any
background jobs it started) and removes the record.

### Request Flow

1. REST request arrives at hub
2. Hub looks up target agentd by name
3. Serializes request as JSON-RPC message
4. Sends over WebSocket to agentd
5. Waits for response (with timeout)
6. Returns REST response

### Error Mapping

| Condition | HTTP Status |
|-----------|-------------|
| agentd not found | 404 |
| agentd offline | 502 |
| agentd timeout | 504 |
| Session not found | 404 |
| Invalid request | 400 |
| Domain errors | 4xx |

### JSON-RPC Protocol

Messages over the agentd ↔ hub WebSocket:

```json
// Hub → agentd (request)
{"jsonrpc": "2.0", "id": "req-1", "method": "createSession", "params": {"agent_profile": "code-reviewer", "session_name": "review-42"}}
{"jsonrpc": "2.0", "id": "req-2", "method": "getSession", "params": {"session_id": "abc-123"}}
{"jsonrpc": "2.0", "id": "req-3", "method": "listSessions", "params": {"agent_profile": "", "state": 0}}
{"jsonrpc": "2.0", "id": "req-4", "method": "destroySession", "params": {"session_id": "abc-123", "force": true}}
{"jsonrpc": "2.0", "id": "ping-1", "method": "ping", "params": {}}

// agentd → hub (response)
{"jsonrpc": "2.0", "id": "req-1", "result": {"session": {...}}}
{"jsonrpc": "2.0", "id": "req-2", "error": {"code": -32001, "message": "session not found"}}
{"jsonrpc": "2.0", "id": "ping-1", "result": {"pong": true}}

// agentd → hub (request — hub must acknowledge registration)
{"jsonrpc": "2.0", "id": "reg-1", "method": "register", "params": {"name": "mac-1", "profiles": {...}, "ttyd": {"advertise_address": "192.168.1.50", "base_port": 7681}}}

// hub → agentd (registration acknowledgment)
{"jsonrpc": "2.0", "id": "reg-1", "result": {"accepted": true}}
```

---

## Phase 3: Terminal WebSocket Proxying

### agentd Config Additions

```yaml
ttyd:
  bind_address: "127.0.0.1"    # New field, defaults to 127.0.0.1
  advertise_address: ""         # Address the hub uses to reach ttyd. Defaults to bind_address.
```

### New JSON-RPC Method

`getTerminalEndpoint(session_id)` — hub asks agentd for the ttyd host:port for a given session.

### Hub Proxy Endpoint

`GET /ws/terminal/:agent_name/:session_id`

Flow:
1. Browser connects to hub's terminal proxy endpoint
2. Hub authenticates the request (same REST auth middleware)
3. Hub sends `getTerminalEndpoint` JSON-RPC to the target agentd
4. agentd responds with its ttyd address:port for that session
5. Hub establishes outbound WebSocket to agentd's ttyd
6. Hub relays bytes bidirectionally (transparent WebSocket-to-WebSocket proxy)

The browser never needs direct network access to agent machines.

---

## Phase 4: Hardening

- Graceful shutdown (drain WebSocket connections)
- Integration tests (hub + agentd end-to-end)
- Rate limiting on REST API
- Metrics (connected agents count, request latency, active sessions)

---

## Files to Modify

| File | Change |
|------|--------|
| `services/agents/internal/config/config.go` | Add `HubConfig` struct, validation, defaults |
| `services/agents/cmd/agentd/main.go` | Start hub client goroutine when hub config present |
| `services/agents/internal/ttyd/ttyd.go` | Add `bind_address` and `advertise_address` (Phase 3); update `Start()` signature to accept bind address instead of hardcoded `127.0.0.1` |
| `infrastructure/Caddyfile` | Add routes for hub REST, agent WS, terminal WS |

## Files to Create

| File | Purpose |
|------|---------|
| `services/agent-hub/` | Entire new service (see directory structure above) |
| `services/agents/internal/hub/client.go` | Hub WebSocket client for agentd |

## Dependencies

| Package | Purpose |
|---------|---------|
| `github.com/coder/websocket` | WebSocket client + server (both services) |
| `gopkg.in/yaml.v3` | Config parsing (already used in agentd) |
| `net/http` (stdlib) | REST server with Go 1.22+ ServeMux |

---

## Security

- **Two separate tokens**: REST client → hub (`auth.token`) and agentd → hub (`hub_auth.token`). Rotatable independently. The agent token is shared by every agentd, so on its own it does not prove which agent is connecting; per-agent identity keys do (see below).
- **Per-agent identity**: each agentd proves an Ed25519 key at registration and the hub pins the agent name to it. See [Agent Identity](#agent-identity).
- **agentd initiates outbound**: No inbound ports needed on agent machines (except ttyd for terminal proxying, restrictable to hub IP via firewall).
- **TLS via Caddy**: All external connections use `wss://` and `https://`.
- **Terminal auth**: Browser terminal WebSocket goes through hub's REST auth middleware. No unauthenticated terminal access in `auth.mode: token`; with `auth.mode: none` the terminal WebSocket is unauthenticated, and the hub logs a startup warning saying so.
- **Constant-time token comparison**: Same pattern as existing agentd auth.

## Agent Identity

Every agentd shares the `hub_auth` token, so the token alone does not say which agent is connecting. Per-agent identity (#798) binds each agent name to an Ed25519 key, so once a name is pinned no other token holder can register under it.

### Protocol

1. agentd loads (or creates on first start) its key at `hub.identity_file` (default `<session.dir>/hub-identity.key`, mode 0600) and sends the public key in its `register` request: `params.identity.public_key` (standard base64, 32 bytes).
2. The hub answers with `accepted: false` and a `challenge` (random bytes, standard base64).
3. agentd sends `register_proof` with `signature`: an Ed25519 signature over `"agent-hub-register-v1\n" + name + "\n" + public_key + "\n" + challenge`.
4. The hub verifies the signature, then checks the pin for the name: no pin → pins this key (trust on first use); same key → accepted; different key → refused. The final acknowledgment carries `identity_verified: true`.

A mismatched key is refused whether the name's current holder is online, offline, reaped, or the hub restarted since. A refused registration never disturbs the live holder's connection and never changes a pin: the hub takes a first-use pin only after the registration itself has succeeded (advertise-address and `max_agent_connections` checks included), and undoes the registration if the pin cannot be written. If the pin store cannot be read or written, the registration is refused ("identity pin store unavailable"). An agentd that sends no identity skips steps 2-4 and is handled by the mode below.

Each handshake read (the `register` request, the `register_proof`) and write is bounded by a 10s timeout; a client that connects and sends nothing is disconnected. Public keys must be canonical standard base64 (padded, no embedded whitespace).

Agent names (`params.name`, agentd's `hub.name`) must be at most 128 bytes of valid UTF-8 with no control, format (bidi, zero-width) or line/paragraph separator characters; the name is a line of the signed message. agentd validates `hub.name` with the same rules. Other names are refused ("invalid agent name").

### Modes

| `agent_identity.mode` | Agent sends identity | Agent sends no identity (older agentd) |
|---|---|---|
| `transitional` (default) | Verified and pinned as above | Accepted, with a warning, only if the name is not pinned |
| `required` | Verified and pinned as above | Refused ("this hub requires agent identity; upgrade agentd") |

A pinned name always needs its key, in either mode. `required` mode refuses to start without a `pin_file`.

### Pin file

`agent_identity.pin_file` is a JSON file of name → public key pins (file 0600, directory 0700). The systemd unit provides `/var/lib/agent-hub` via `StateDirectory=agent-hub`, so `/var/lib/agent-hub/agent-pins.json` works out of the box. The hub and the `agent-hub pins` CLI share the file, so CLI changes take effect on the running hub without a restart. An empty `pin_file` keeps pins in memory only: they are lost on restart, and the hub logs a startup warning. A configured `pin_file` that does not exist yet is created on the first pin; the hub logs a warning at startup ("pin file does not exist; starting with no pins"), which is expected only on the first start.

- **Reads** (every registration's pin check, `pins list`) use a copy of the parsed file that is reloaded only when the file's device, inode, size or mtime changes, and take no lock.
- **Writes** (a first-use pin, `pins release`, `pins pin`) take an exclusive `flock` on `<pin_file>.lock` (opened with `O_NOFOLLOW`; a symlinked lock file is refused), re-read the file, and replace it atomically (temp file, fsync, rename, directory fsync). A write waits at most 5s for the lock, then fails; a registration that needed the pin is then refused ("identity pin store unavailable").
- **Limits**: a pin file larger than 4 MiB is refused (fail closed, as for a corrupt file), and new pins beyond 10000 are refused.

### Operator CLI

Run `release` and `pin` as the hub's service user, so the pin file and lock file keep an owner and mode the hub can use:

```bash
sudo -u agent-hub agent-hub pins --config /etc/agent-hub/config.yaml list                 # NAME, PUBLIC_KEY, PINNED_AT
sudo -u agent-hub agent-hub pins --config /etc/agent-hub/config.yaml release NAME         # next registration with an identity pins anew
sudo -u agent-hub agent-hub pins --config /etc/agent-hub/config.yaml pin NAME PUBKEY_B64  # pin (or replace) NAME's key
sudo -u agent-hub agent-hub pins --pin-file /var/lib/agent-hub/agent-pins.json list      # without a config file
```

- `list` is read-only: it creates no file, directory or lock file. A missing pin file lists as empty, with a note on stderr.
- `release` and `pin` refuse to run when the effective uid is not the owner of the pin file (or, before it exists, of its nearest existing parent directory), and say to run as the hub service user. `--force` (before the command: `agent-hub pins --force ... pin NAME KEY`) overrides the check.
- `pin` that replaces a different key prints the old and new key fingerprints on stderr.
- A write waits up to 5s for the pin file lock, then fails with "pin file is locked by another process".

`--config` falls back to `AGENT_HUB_CONFIG`. On an agentd host, `agentd identity [--config PATH]` prints that agent's public key on stdout (and the key file's path on stderr), creating the key if it does not exist yet. Releasing or re-pinning a name does not disconnect an agent that is already connected; the change applies at its next registration.

### Upgrade path

In `transitional` mode any holder of the shared agent token can claim a name that is not yet pinned, by registering it first with its own key. Pre-pin each agent before (or alongside) upgrading so that window never opens:

1. Deploy the hub with `mode: transitional` and `pin_file` set. Existing agentds keep working (warning in the hub log for each one without identity).
2. For each agent, before upgrading its agentd: run `agentd identity --config <path>` on the host (prints the public key, creating the key file if needed; the installed agentd version needs the `identity` subcommand, so install the new binary first but restart agentd only after pinning) and `sudo -u agent-hub agent-hub pins --config <path> pin NAME KEY` on the hub.
3. Restart each upgraded agentd. It registers with the pre-pinned key. (A new agentd against an old hub still works; it logs that the hub does not verify identity.)
4. Check that `agent-hub pins list` shows every agent.
5. Set `mode: required` and restart the hub.

Skipping step 2 falls back to trust on first use: each agentd pins its key on its first connect, and whoever registers a name first wins it. Until `required` mode, a holder of the agent token can still register any name that is not yet pinned (without an identity in `transitional` mode).

### Re-keying a rebuilt host

A host that lost its key file (rebuilt, or the session dir was wiped) generates a new key and is refused with "agent name NAME is bound to a different identity key". To let it back in:

- run `agentd identity --config <path>` on the host and `agent-hub pins pin NAME KEY` on the hub; or
- `agent-hub pins release NAME` and let its next registration pin the new key (anyone with the agent token who registers NAME first wins that pin, so prefer `pin`).

### Scope

Identity binds agent names to keys. Session-owner pins used by agent messaging (session id → agent) are separate and still live in hub memory. See the agent-service skill's "Trust roots" for what the shared agent token still grants.

## Disconnect/Reconnect Behavior

1. Hub detects disconnect (WebSocket close or heartbeat timeout) → marks agent `offline`
2. In-flight requests to that agent get HTTP 502
3. `GET /api/v1/agents` shows the agent with `status: offline`
4. agentd reconnects with exponential backoff (1s → 30s, with jitter), re-sends `register`
5. Hub matches by name (a pinned name must prove its identity key again), transitions back to `online`
6. PTY sessions survive the disconnect — queryable again after reconnection
7. If agent stays offline past `agent_ttl` (default 5m), hub removes its entry

## Verification

1. Start agent-hub with config, verify it listens on port 4200
2. Start agentd with hub config, verify WebSocket connection and registration
3. `curl GET /api/v1/agents` — verify agentd appears with `status: online`
4. `curl POST /api/v1/agents/<name>/sessions` — verify session created on remote agentd
5. `curl GET /api/v1/agents/<name>/sessions` — verify sessions listed
6. `curl DELETE /api/v1/agents/<name>/sessions/<id>` — verify session destroyed
7. Kill agentd, verify hub marks it offline; restart, verify reconnection
8. Connect browser to `/ws/terminal/<agent>/<session>` — verify terminal access
9. Run existing agentd e2e tests to confirm no regressions in local-only mode
