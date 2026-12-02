# issues-mcp

An MCP (Model Context Protocol) server that exposes the issues microservice API as tools for Claude Code and other MCP-compatible agents.

## Overview

`issues-mcp` lets agents interact with the issues tracker directly via MCP tools, without needing the `issues` CLI binary in PATH. This is especially useful in sandboxed or containerized environments where installing the CLI is inconvenient, or when you want agents to have structured, typed access to ticket operations.

The server communicates over stdio. It is registered in the Cadence plugin manifests (`.claude-plugin/plugin.json`, `.codex-plugin/plugin.json`), so plugin users get it automatically. You can also add it to a project's `.mcp.json` yourself (see [Claude Code Integration](#claude-code-integration)).

## Prerequisites

- Node.js 20 or later
- npm

## Installation & Build

```bash
cd services/issues-mcp
npm ci
npm run build
```

`npm run build` bundles the server and its dependencies with esbuild into a single ESM file, `dist/index.js`, for Node.js 20 or later. That file is committed because it is what the installed plugin runs, so an installed plugin needs no `npm install` or build step. **After changing `src/` or dependencies, run `npm run build` and commit `dist/index.js`.**

- CI fails if the committed bundle does not match a fresh build, or if `npm audit --omit=dev` finds a moderate or higher advisory in the bundled dependencies. The audit reads the live advisory database, so a newly published advisory fails the job even on an unrelated change; fix it with `npm audit fix`, `npm run build`, and commit both.
- `.github/scripts/check-plugin-mcp-servers.sh` checks that the plugin manifest starts the server from an installed copy.
- When reviewing, read the `src/` and `package-lock.json` diffs, not the bundle: CI proves the bundle is built from them.

Run the tests with `npm test` and the type check with `npm run typecheck`.

## Configuration

All configuration is via environment variables passed through `.mcp.json`.

| Variable | Required | Default | Description |
|---|---|---|---|
| `ISSUES_AUTH_TOKEN` | no | — | Bearer token for authenticating with the issues API. If omitted, auto-obtained via `gh auth token` |
| `ISSUES_API_URL` | no | `http://localhost:4000/graphql` | GraphQL API endpoint |
| `ISSUES_PROJECT_ID` | no | — | Default project CUID; used when tools are called without an explicit `projectId` |
| `ISSUES_PROJECT_NAME` | no | — | Default project name; resolved to a CUID at startup (alternative to `ISSUES_PROJECT_ID`) |

If both `ISSUES_PROJECT_NAME` and `ISSUES_PROJECT_ID` are set, the ID takes precedence and the name is ignored.

## Claude Code Integration

Add the server to your project's `.mcp.json`:

```json
{
  "mcpServers": {
    "issues": {
      "command": "node",
      "args": ["/path/to/services/issues-mcp/dist/index.js"],
      "env": {
        "ISSUES_API_URL": "https://your-api-url/graphql",
        "ISSUES_PROJECT_NAME": "your-project"
      }
    }
  }
}
```

Replace `/path/to/services/issues-mcp` with the absolute path on your machine.

## Available Tools

| Tool | Description |
|---|---|
| `ticket_create` | Create a new ticket (title required; optional description, acceptance criteria, labels, priority, story points, projectId) |
| `ticket_get` | Get a ticket by CUID or by ticket number (number lookup requires projectId) |
| `ticket_list` | List and filter tickets by state, label names, priority, blocked status, or projectId |
| `ticket_update` | Update ticket fields (title, description, acceptance criteria, priority, story points) |
| `ticket_transition` | Transition a ticket to a new state (`BACKLOG`, `REFINED`, `IN_PROGRESS`, `CLOSED`) |
| `label_list` | List all available labels |
| `label_add` | Add a label to a ticket by CUID |
| `label_remove` | Remove a label from a ticket by CUID |
| `comment_add` | Add a comment to a ticket |
| `ticket_block_add` | Record that one ticket blocks another (by CUID or ticket number; number lookup requires projectId/projectName) |
| `ticket_block_remove` | Remove a blocking relationship (same inputs as `ticket_block_add`) |

## Getting a Token

If you have `gh` authenticated on your machine, no manual token setup is required. The server bootstraps automatically by running `gh auth token` at startup and caching the result for the session.

**Manual token (optional):** You can still set `ISSUES_AUTH_TOKEN` explicitly in `.mcp.json` to bypass the auto-auth flow. To obtain a token manually, use `issues-cli` (in `services/issues-cli`):

```bash
issues auth login --pat <your-personal-access-token>
```

The token is stored in `~/.issues-cli/auth.json`. Copy the `token` field value into `ISSUES_AUTH_TOKEN`.

**Development:** Set `AUTH_BYPASS=1` on the issues server to skip authentication entirely.
