# issues-cli

Command-line client for the [issues microservice](../issues/docs/INSTALL.md). Communicates with the GraphQL API to manage tickets, labels, assignments, blockers, and comments.

## Installation

The recommended way to install is via the service installer, which builds and links the CLI automatically:

```bash
cd services/issues
./install.sh
```

To install the CLI standalone:

```bash
cd services/issues-cli
npm install
npm run build
npm link --prefix "$HOME/.local"
```

This makes the `issues` command available in `~/.local/bin`. Ensure `~/.local/bin` is on your `PATH`. To uninstall:

```bash
rm -f "$HOME/.local/bin/issues"
```

For development without building:

```bash
cd services/issues-cli
npm install
npx tsx src/index.ts --help
```

## Configuration

### API Endpoint

The CLI needs to know where the issues GraphQL API is running. The URL is resolved in this order:

1. **Environment variable** `ISSUES_API_URL`
2. **Config file** `~/.issues-cli/config.json` (property `apiUrl`)
3. **Default** `http://localhost:4000`

To point at a remote instance:

```bash
# Option 1: environment variable
export ISSUES_API_URL=https://issues.example.com

# Option 2: config file
mkdir -p ~/.issues-cli
echo '{"apiUrl": "https://issues.example.com"}' > ~/.issues-cli/config.json
```

### Project Integration

To use the issues service as a ticket provider in a Cadence project, add to that project's `CLAUDE.md`:

```markdown
## Ticket Provider
provider: issues-api
api_url: http://localhost:4000
```

## Authentication

All commands except `auth login` require authentication. The CLI uses a two-token system (access token + refresh token) stored in `~/.issues-cli/auth.json` with `0600` permissions.

### Login

```bash
# Pass a GitHub Personal Access Token directly
issues auth login --pat ghp_abc123

# Read PAT from stdin (useful for piping secrets)
echo "$GITHUB_PAT" | issues auth login --pat -

# Interactive prompt (TTY only, input is hidden)
issues auth login

# GitHub OAuth code exchange
issues auth login --code <oauth-code>
```

### Verify Identity

```bash
issues auth whoami
issues auth whoami --json   # full profile as JSON, including your user id
```

Prints your login, display name, GitHub ID, avatar URL, and member-since date. With `--json`, prints the full user profile (including `id`) as JSON.

### Logout

```bash
issues auth logout
```

Revokes the refresh token server-side, then deletes `~/.issues-cli/auth.json`.

### Token Refresh

Access tokens expire after 15 minutes; refresh tokens last 30 days. When the CLI receives an `UNAUTHENTICATED` error, it automatically uses the refresh token to obtain a new access token and retries the request. New tokens are persisted transparently.

Refresh tokens are single-use: each refresh revokes the old one and issues a new pair. Because every `issues` process on the machine (ticket watchers, interactive shells, agent sessions) shares `auth.json`, the CLI coordinates refreshes between them:

- A refresh runs under an exclusive lock, `~/.issues-cli/auth.lock`. A process that waited for the lock and finds that another process has already rotated the tokens uses the new access token instead of refreshing again. The holder refreshes the lock's timestamp while it works, so a lock untouched for 30 seconds is treated as left by a crashed process and taken over. After 15 seconds of waiting, the CLI refreshes without the lock.
- If a refresh is still rejected (for example, it raced an older CLI that does not take the lock), the CLI re-reads `auth.json` and retries with the tokens that process stored.
- `auth.json` is written to a temp file and renamed into place, so other processes never read a half-written file. The new pair is saved as soon as the refresh response arrives, before anything else. A temp file left behind by a process killed mid-write is removed by the next write once it is a minute old.
- If the new pair cannot be saved (for example, the config dir is not writable), the CLI warns on stderr and finishes the command with the new access token. The server has already rotated the pair, so the stored refresh token is now revoked: once the stored access token expires, run `issues auth login`.
- While a refresh runs, SIGTERM, SIGINT and SIGHUP are deferred: the CLI saves the rotated pair, prints `issues: received SIGTERM during token refresh (the new tokens were saved); exiting` on stderr, then exits with 128+signo (143 for SIGTERM). A second signal, or 10 seconds passing, exits at once. Outside a refresh, signals behave as usual. This keeps a killed CLI from stranding `auth.json` with a refresh token the server has already revoked. For the same reason the refresh request itself has no timeout: aborting it after the server rotated the pair would lose the pair.
- When the stored access token expires within 60 seconds (or already has), the CLI refreshes before sending the request, so the request does not hit the expiry boundary. If that refresh fails, the request goes out with the current token anyway. If the server then refuses that token, the CLI refreshes again (the server has just answered, so a network or server problem may have cleared), except when the server rejected the early refresh's refresh token: then it reports that rejection rather than trying the same token again (unless another process has stored new tokens meanwhile). With `DEBUG` set, a failed early refresh prints one line on stderr. Not done with `ISSUES_AUTH_TOKEN` set.
- A single command recovers from an auth error at most twice and then stops.
- With `ISSUES_AUTH_TOKEN` set, the CLI never adopts a token from `auth.json` that another process wrote. The env token stays pinned.

So "Your session has expired" now means the server rejected the refresh token itself, and the `Refresh token rejected:` line above it says why: you logged out, it is more than 30 days old, or your login was removed from the server's allowlist. It does not mean the 15-minute access token ran out. Log in again with `gh auth token | issues auth login --pat -`.

A refresh that fails for any other reason (network error, timeout, HTTP 5xx, rate limiting, or a bare HTTP 403, which the issues server never sends and so comes from a proxy or captive portal) prints `Error: refresh failed: <cause>`, for example `refresh failed: fetch failed (ECONNRESET 10.0.0.1:443)` or `refresh failed: HTTP 502`. That is not an expired login: the stored session is kept, so try again once the network or server is back. Text from the server in these messages is stripped of escape and control characters and shortened to 200 characters.

Other errors follow the same rules. A request error is described from its parts (the GraphQL messages and codes, `HTTP <status>`, or the network cause), never from the raw request, whose variables can hold a token. A response that is not GraphQL at all (a captive portal's page, say) prints `Error: unexpected response from the server (not a GraphQL result): <first 80 characters>`. The CLI's own messages are printed on one line, without escape or control characters, and capped at 500 characters.

### Environment Variable Overrides

For CI or scripting, you can bypass file-based auth entirely:

| Variable | Overrides |
|----------|-----------|
| `ISSUES_AUTH_TOKEN` | Access token from `auth.json` |
| `ISSUES_REFRESH_TOKEN` | Refresh token from `auth.json` |

```bash
export ISSUES_AUTH_TOKEN=eyJhbG...
issues ticket list
```

## JSON Output

All commands (except `auth login` and `auth logout`) support a `--json` flag that outputs structured JSON instead of formatted text:

```bash
issues ticket view 42 --project my-project --json
issues ticket list --project my-project --json
issues label list --json
```

When `--json` is used, output is valid JSON written to stdout with no spinner text or ANSI escape codes. The JSON structure matches the GraphQL API response. Errors still go to stderr (may include ANSI color codes).

## Commands

> **Note:** Examples below show commands without `--json` for readability. Append `--json` to any command for structured JSON output (see [JSON Output](#json-output) above).

### Tickets

```bash
# Create
# Create (--title is required)
issues ticket create --title "Fix login bug" \
  --description "Users cannot log in with SSO" \
  --acceptance-criteria "SSO login works" \
  --labels <labelId1>,<labelId2> \
  --assignee <userId> \
  --points 3 \
  --priority MEDIUM

# View
issues ticket view <id>

# List (with optional filters)
issues ticket list \
  --state BACKLOG|REFINED|IN_PROGRESS|CLOSED \
  --label <name> \
  --assignee <login> \
  --blocked \
  --priority HIGHEST|HIGH|MEDIUM|LOW|LOWEST \
  --limit <n> \       # default: 100 (alias: -l)
  --after <cursor>

# Update
issues ticket update <id> \
  --title "New title" \
  --description "Updated desc" \
  --acceptance-criteria "New AC" \
  --points 5 \
  --priority HIGH

# Transition state
issues ticket transition <id> --to BACKLOG|REFINED|IN_PROGRESS|CLOSED
```

**Ticket states** follow a finite state machine:

```
BACKLOG → REFINED → IN_PROGRESS → CLOSED
                  ← (demote)    ← (demote)
CLOSED → BACKLOG (reopen)
```

A ticket cannot transition to `IN_PROGRESS` if it has unresolved blockers or an active time block (see [Time-based blocks](#time-based-blocks)).

**Note:** `--labels` on `ticket create` takes comma-separated label **IDs**. The `--label` filter on `ticket list` takes a label **name**.

### Labels

```bash
issues label list
issues label create --name "urgent" --color "#ff0000"  # both --name and --color are required
issues label add <ticketId> --label <labelId>
issues label remove <ticketId> --label <labelId>
```

### Assignment

```bash
issues assign <ticketId> --user <user>   # user: "me", your own login, or a user CUID
issues assign <number> --project <id> --user me
issues unassign <ticketId>
```

`--user` accepts a user ID, the keyword `me`, or your own login. Other users' logins are not resolved; assign them by user ID.

### Blockers

```bash
issues block add --blocker <ticketId> --blocked <ticketId>
issues block remove --blocker <ticketId> --blocked <ticketId>
```

#### Time-based blocks

A ticket can also be blocked until a point in time, for example while waiting on an external review:

```bash
issues ticket block <id> --until "2026-12-10 10:00 America/New_York" [--reason "waiting on Google review"] [--project P] [--json]
issues ticket block <id> --clear
```

Exactly one of `--until` or `--clear` is required, and `--reason` goes only with `--until`. Quote the time when it contains spaces. The CLI sends it as written and the server parses it. It must include a zone. Accepted forms:

- ISO 8601 with `Z` or an offset: `2026-12-10T15:00:00Z`, `2026-12-10T10:00-05:00`
- `YYYY-MM-DD HH:MM[:SS] <ZONE>`, where the zone is an IANA name (`America/New_York`), `UTC`/`GMT`/`Z`, an offset (`+02:00`), or `ET`/`CT`/`MT`/`PT` (also `EST`, `EDT` and the like)

`EST`/`EDT`, `CST`/`CDT`, `MST`/`MDT` and `PST`/`PDT` map to the region's IANA zone, not a fixed offset, so `10:00 EST` in July means 10:00 New York wall time (EDT). For a fixed offset, write it, e.g. `-05:00`. The zone is stored normalized: `ET` becomes `America/New_York`, `Z` and `GMT` become `UTC`, and that is the `blockedUntilZone` that `--json` and `ticket view` show.

A time with no zone, an unknown zone, a local time skipped by a DST change, or a time not in the future is rejected. Setting a new time replaces the earlier block, and the server records each set or clear as a ticket comment.

While the time is in the future, the ticket shows as `BLOCKED` in `ticket list`, matches `ticket list --blocked`, and cannot move to `IN_PROGRESS`. It unblocks on its own once the time passes. `ticket view` prints the block in your local zone, along with the time as it was set:

```
  Blocked until: Thu Dec 10 2026 10:00 EST (set as 10:00 America/New_York) — waiting on Google review
```

After the time passes, `ticket view` shows `Time block expired …` until the block is cleared or replaced. `ticket view --json` and `ticket list --json` include `blockedUntil` (UTC), `blockedUntilZone`, `blockedUntilReason`, `isTimeBlocked` and `isBlocked`, where `isBlocked` means an open blocker ticket or an active time block.

### Comments

```bash
issues comment add <ticketId> --body "Looking into this"
issues comment edit <commentId> --body "Updated comment"
issues comment delete <commentId>
```

## Environment Variables Summary

| Variable | Purpose | Default |
|----------|---------|---------|
| `ISSUES_API_URL` | GraphQL API endpoint | `http://localhost:4000` |
| `ISSUES_AUTH_TOKEN` | Access token override | _(from auth.json)_ |
| `ISSUES_REFRESH_TOKEN` | Refresh token override | _(from auth.json)_ |

## File Locations

| Path | Purpose |
|------|---------|
| `~/.issues-cli/config.json` | Persisted API URL (`{"apiUrl": "..."}`) |
| `~/.issues-cli/auth.json` | JWT access + refresh tokens (mode `0600`) |
| `~/.issues-cli/auth.lock` | Held only while a token refresh is running; serializes refreshes across `issues` processes |
