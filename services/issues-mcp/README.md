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

Configuration comes from environment variables passed through `.mcp.json`. The server URL can also come from files, so the Claude Cadence plugin needs no env setup.

| Variable | Required | Default | Description |
|---|---|---|---|
| `ISSUES_AUTH_TOKEN` | no | — | Bearer token for authenticating with the issues API. If omitted, auto-obtained via `gh auth token` |
| `ISSUES_API_URL` | no | resolved, see below | GraphQL API endpoint. Overrides every other source |
| `ISSUES_PROJECT_ID` | no | — | Default project CUID; used when tools are called without an explicit `projectId` |
| `ISSUES_PROJECT_NAME` | no | — | Default project name; resolved to a CUID at startup (alternative to `ISSUES_PROJECT_ID`) |

If both `ISSUES_PROJECT_NAME` and `ISSUES_PROJECT_ID` are set, the ID takes precedence and the name is ignored.

### Server URL resolution

The server URL is resolved once per process, on first use, from the first of these that is set:

1. `ISSUES_API_URL`, when non-empty. Used verbatim: not trimmed, normalized or trust-checked.
2. `apiUrl` in `~/.issues-cli/config.json`. No `issues` CLI command writes it; edit the file by hand. A missing or malformed file, or an `apiUrl` that is empty or not a string, is skipped.
3. `api_url` in the `## Ticket Provider` section of the project's `CLAUDE.md`, else `AGENTS.md`, else `GEMINI.md` (the first file holding a real, non-fenced section wins, and that section is used whole). Parsing is shared with `skills/ticket-provider/scripts/detect-provider.sh` and the other cadence parsers: see [`docs/repo-config.md`](../../docs/repo-config.md). The heading must be exactly `## Ticket Provider`. Skipped when that section sets a `provider` other than `issues-api`. The project directory is `CLAUDE_PROJECT_DIR` when set, otherwise the server's working directory. Subject to the trust gate below.
4. `http://localhost:4000/graphql`.

For sources 2 and 3, the value is trimmed, and a URL with no path (`https://host`, `https://host/` or `https://host///`) gets `/graphql` appended, keeping any query string. The server answers 405 at its root, so a bare host would otherwise fail. A value that does not parse as a URL, whose scheme is not `http` or `https`, or that carries userinfo (`https://user:pass@host`), is skipped and the next source is tried.

`~/.claude/cadence.json` is not consulted.

**Pinned per process.** The resolved URL is kept for the life of the MCP server process, so cached tokens are never sent to a URL that changed mid-session. Restart the MCP server (or Claude Code) to pick up a change to any source.

**Trust gate for `CLAUDE.md`, `AGENTS.md` and `GEMINI.md`.** These files are part of whatever repository you opened, so an `api_url` from any of them is used only when its host is loopback: `localhost`, `127.0.0.0/8` or `[::1]`. Subdomains of `localhost` (`api.localhost`) are not trusted, because how they resolve depends on the system resolver. Any other URL from these files fails closed: issues-mcp sends no request and no credential (no `gh` PAT exchange, no token) and every tool call fails with this error, naming the file the URL came from:

```
issues-mcp will not send credentials to https://host/graphql (from CLAUDE.md api_url): it is not a loopback address. To use it, set apiUrl in ~/.issues-cli/config.json or set ISSUES_API_URL.
```

It does not fall back to localhost, and no "using issues server" announce line is printed for it. To trust a remote server, put it in `~/.issues-cli/config.json` as `{"apiUrl": "https://host"}` (that source wins over the repo files), or set `ISSUES_API_URL`.

On the first tool call the server logs the URL it uses and where it came from to stderr, e.g. `issues-mcp: using issues server https://host/graphql (from CLAUDE.md api_url)`. Messages show only the scheme, host, port and path: userinfo, query string and fragment are never printed. Authentication errors name the same URL and source. Redirects are never followed, so a server cannot forward a credential-carrying request (the `gh` PAT exchange or a token refresh) to another host. A URL that answers with a redirect is reported as an error naming the URL that "answered with an HTTP redirect": set the final GraphQL endpoint instead. A URL that answers with a 4xx other than 401, 403, 408 or 429, without a GraphQL `errors` body (a 404 or an HTML page), is reported as "did not answer as an issues API". A 5xx is not: it may be a transient failure of the right server.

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

Replace `/path/to/services/issues-mcp` with the absolute path on your machine. `ISSUES_API_URL` is optional: leave it out to use `~/.issues-cli/config.json` or the `CLAUDE.md` `api_url` (see [Server URL resolution](#server-url-resolution)).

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
