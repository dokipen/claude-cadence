# agent-hub-mcp

An MCP (Model Context Protocol) server that lets an agent running in an agentd session find other agentd sessions and send them short text messages, through the agent-hub REST API.

## Overview

`agent-hub-mcp` exposes two tools:

| Tool | Hub endpoint | Purpose |
|---|---|---|
| `agent_session_find` | `GET /agent-sessions?project=&ticket=&state=` | List sessions across all online agents, optionally filtered |
| `agent_session_send` | `POST /sessions/{id}/messages` | Type a one-line message into another running session's terminal |

The server communicates over stdio. It is registered in the Cadence plugin manifests (`.claude-plugin/plugin.json`, `.codex-plugin/plugin.json`), so plugin users get it automatically.

## Prerequisites

- Node.js 20 or later
- npm

## Installation & Build

```bash
cd services/agent-hub-mcp
npm ci
npm run build
```

`npm run build` bundles the server and its dependencies with esbuild into a single ESM file, `dist/index.js`, for Node.js 20 or later. That file is committed because it is what the installed plugin runs, so an installed plugin needs no `npm install` or build step. **After changing `src/` or dependencies, run `npm run build` and commit `dist/index.js`.**

- CI fails if the committed bundle does not match a fresh build, or if `npm audit --omit=dev` finds a moderate or higher advisory in the bundled dependencies. The audit reads the live advisory database, so a newly published advisory fails the job even on an unrelated change; fix it with `npm audit fix`, `npm run build`, and commit both.
- `.github/scripts/check-plugin-mcp-servers.sh` checks that the plugin manifest starts the server from an installed copy.
- When reviewing, read the `src/` and `package-lock.json` diffs, not the bundle: CI proves the bundle is built from them.

Run the tests with `npm test` and the type check with `npm run typecheck`.

## Configuration

All configuration comes from environment variables. The server reads them on each tool call rather than at startup, so a missing URL never blocks the MCP handshake: the tool call returns an error that says which variable to set.

| Variable | Required | Description |
|---|---|---|
| `AGENT_HUB_URL` | one of these two | agent-hub REST base, including `/api/v1` (e.g. `https://cadence.example.com/api/v1`). Takes precedence. Set automatically by agentd when it has a hub configured. |
| `CADENCE_API_URL` | one of these two | Cadence base URL (e.g. `https://cadence.example.com`); `/api/v1` is appended. |
| `HUB_API_TOKEN` | no | Sent as `Authorization: Bearer <token>` when set. Never logged. Not injected by agentd. |
| `AGENTD_TOKEN_SOCKET` | to send | Path of agentd's token socket, set by agentd in every session. Before each send the server fetches the caller's messaging token from it and sends it as `X-Agent-Session-Token`; the hub derives and verifies the sender from it. `agent_session_send` refuses to run without it. The token is never logged or cached. |

The messaging token is not in the environment: every session runs as the same user, so any session could read another's environment. agentd identifies the process asking on its token socket by the socket's peer pid and answers only with the token of the session that process runs in.

URLs must use `http` or `https`; trailing slashes are stripped. Requests time out after 30 seconds.

## Claude Code Integration

Plugin users need no extra setup beyond building. To register the server by hand, add it to a project's `.mcp.json`:

```json
{
  "mcpServers": {
    "agent-hub": {
      "command": "node",
      "args": ["/path/to/services/agent-hub-mcp/dist/index.js"],
      "env": {
        "AGENT_HUB_URL": "https://your-hub/api/v1"
      }
    }
  }
}
```

## Available Tools

### `agent_session_find`

| Input | Type | Description |
|---|---|---|
| `project` | string, optional | Project name (profile repo basename or profile name), case-insensitive |
| `ticket` | positive integer, optional | Ticket number the session works on |
| `state` | string, optional | Session state, e.g. `running` |

Returns the hub's JSON: `{ "sessions": [{ session_id, agent_name, session_name, profile, project, ticket, state, waiting_for_input }], "errors": [{ agent_name, error }] }`. `errors` lists agents that could not be queried.

### `agent_session_send`

| Input | Type | Description |
|---|---|---|
| `session_id` | string, required | Target session id (from `agent_session_find`) |
| `text` | string, required | Non-empty, at most 4096 bytes UTF-8 |

The recipient sees `[agent message from <sender>] <text>`, submitted as a prompt. `<sender>` is your session id as verified by the hub from your session token. The hub flattens newlines and control characters to spaces. Delivery is fire-and-forget; no reply comes back.

The server checks input before calling the hub: empty text, text over 4096 bytes, a non-positive ticket, and sending to your own session are all refused.

### Errors

Failed hub calls return a tool result with `isError: true` and a message that includes the HTTP status and the hub's `error` field, for example:

| Status | Meaning |
|---|---|
| 401 | Unauthenticated: set `HUB_API_TOKEN`, or the session token header is missing/malformed |
| 403 | Target is not an agent session (e.g. a shell), or the hub could not verify your session token (after an agentd restart agentd issues a new one; send again) |
| 404 | Session not found |
| 409 | Session not running; the target's session id is reported by more than one agent; or an agent other than the target's pinned owner reports it |
| 413 | Text over the hub's 4 KiB limit |
| 429 | Rate limited, per client IP, per sender or per target |
| 502 | An agent was unreachable, the agent named in your token is offline (or was renamed: restart the session), the sender's agentd could not verify the token (if it never answers, it predates verified messaging and must be upgraded), the RPC failed, or the message was only partially delivered (typed but not submitted; do not resend) |
| 504 | The agent timed out; the message may or may not have arrived |
