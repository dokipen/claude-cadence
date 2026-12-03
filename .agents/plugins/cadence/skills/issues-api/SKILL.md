---
name: issues-api
description: "MCP tools for the issues microservice backend. Use when the project's ticket provider is configured as issues-api."
---

## Filesystem Scope

> **IMPORTANT:** See the **Filesystem Scope** section in `CLAUDE.md`.

## Overview

This skill documents how to interact with the issues microservice using MCP tools (`call_mcp_tool cadence_issues-mcp/*`). Use this skill only when the project's `CLAUDE.md` configures `provider: issues-api`.

**Server URL.** The MCP server resolves the issues server URL itself, so no env setup is needed. It uses the first that is set: `ISSUES_API_URL` (used verbatim), then `apiUrl` in `~/.issues-cli/config.json`, then `api_url` in the `CLAUDE.md` `## Ticket Provider` section (read from `CLAUDE_PROJECT_DIR`, or the working directory), then `http://localhost:4000/graphql`. A file-sourced URL with no path gets `/graphql` appended; one that is not `http`/`https` is skipped. `~/.claude/cadence.json` is not consulted. The URL is resolved once and pinned for the life of the MCP server process: restart it to pick up a change. Errors name the URL (scheme, host and path only) and its source; "did not answer as an issues API" means the URL points at something other than the issues GraphQL endpoint.

**Trust gate.** A `CLAUDE.md` `api_url` is used only if its host is loopback (`localhost`, `127.0.0.0/8`, `[::1]`; not `*.localhost`). Any other `CLAUDE.md` URL fails closed: no request or credential is sent, nothing falls back to localhost, and every tool call fails with "issues-mcp will not send credentials to <url> (from CLAUDE.md api_url) ...". To trust that server, set `{"apiUrl": "<url>"}` in `~/.issues-cli/config.json` (no `issues` CLI command writes it) or set `ISSUES_API_URL`, then restart the MCP server. Surface this error to the user; do not work around it. issues-mcp also never follows an HTTP redirect from the server; an error saying the server "answered with an HTTP redirect" means the configured URL must be changed to the final endpoint.

**MCP tools are required.** If `call_mcp_tool` cannot reach the `cadence_issues-mcp` MCP server, surface an error — do not attempt to fall back to the `issues` CLI.

---

## State Machine

Valid transitions:
- `BACKLOG` → `REFINED`, `CLOSED`
- `REFINED` → `IN_PROGRESS`, `BACKLOG`, `CLOSED`
- `IN_PROGRESS` → `CLOSED`, `REFINED`
- `CLOSED` → `BACKLOG`

Blocked tickets cannot transition to `IN_PROGRESS`.

```
           ┌────────────────────────┐
           ↓                        │
BACKLOG ──→ REFINED ──→ IN_PROGRESS │
  ↑  │       │  ↑           │       │
  │  │       │  └───────────┘       │
  │  └───────┴──────────────────→ CLOSED
  │                                 │
  └─────────────────────────────────┘
                (reopen)
```

> **IMPORTANT:** Always check the ticket's current state before transitioning. Transitioning to the current state or skipping states is an error (e.g., `BACKLOG` → `IN_PROGRESS` is invalid — must go through `REFINED`).

---

## MCP Tools

These tools require no shell escaping and work with structured input/output.

### Ticket Operations

#### Get a ticket

```
call_mcp_tool cadence_issues-mcp/ticket_get
  id: "<TICKET_CUID>"           # Use id OR number, not both
  number: 42                    # Ticket number (integer)
  projectId: "<PROJECT_CUID>"   # Optional with number: falls back to projectName or ISSUES_PROJECT_ID env var; ignored when id is used
  projectName: "claude-cadence" # Optional with number: resolved to CUID if projectId not provided; ignored when id is used
```

#### List tickets

```
call_mcp_tool cadence_issues-mcp/ticket_list
  projectId: "<PROJECT_CUID>"         # Falls back to ISSUES_PROJECT_ID env var
  projectName: "claude-cadence"       # Alternative to projectId
  state: "REFINED"                    # BACKLOG | REFINED | IN_PROGRESS | CLOSED
  labelNames: ["bug", "enhancement"]  # OR filter: matches either label
  isBlocked: true                     # Filter to only blocked tickets
  priority: "HIGH"                    # HIGHEST | HIGH | MEDIUM | LOW | LOWEST
  limit: 50                           # Default: 20, max: 100
```

#### Create a ticket

```
call_mcp_tool cadence_issues-mcp/ticket_create
  title: "Brief descriptive title"   # Required
  projectId: "<PROJECT_CUID>"        # Falls back to ISSUES_PROJECT_ID env var
  projectName: "claude-cadence"      # Alternative to projectId
  description: "Detailed description"
  acceptanceCriteria: "- [ ] Criterion 1\n- [ ] Criterion 2"
  labelIds: ["<LABEL_CUID_1>"]       # Use call_mcp_tool cadence_issues-mcp/label_list to resolve names → IDs
  priority: "MEDIUM"                 # HIGHEST | HIGH | MEDIUM | LOW | LOWEST
  storyPoints: 3                     # Fibonacci: 1, 2, 3, 5, 8, 13
```

#### Update a ticket

```
call_mcp_tool cadence_issues-mcp/ticket_update
  id: "<TICKET_CUID>"          # Required
  title: "New title"
  description: "New description"
  acceptanceCriteria: "- [ ] Updated criterion"
  priority: "HIGH"
  storyPoints: 5
```

#### Transition a ticket (state changes)

```
call_mcp_tool cadence_issues-mcp/ticket_transition
  id: "<TICKET_CUID>"   # Required
  to: "IN_PROGRESS"     # BACKLOG | REFINED | IN_PROGRESS | CLOSED
```

See [State Machine](#state-machine) above for valid transitions, the state diagram, and the blocked-ticket constraint.

**Common multi-step transitions:**

```
# Start work on a BACKLOG ticket (must pass through REFINED):
call_mcp_tool cadence_issues-mcp/ticket_transition  id: "<ID>"  to: "REFINED"
call_mcp_tool cadence_issues-mcp/ticket_transition  id: "<ID>"  to: "IN_PROGRESS"

# Reopen a CLOSED ticket and start work:
call_mcp_tool cadence_issues-mcp/ticket_transition  id: "<ID>"  to: "BACKLOG"
call_mcp_tool cadence_issues-mcp/ticket_transition  id: "<ID>"  to: "REFINED"
call_mcp_tool cadence_issues-mcp/ticket_transition  id: "<ID>"  to: "IN_PROGRESS"
```

### Label Operations

#### List all labels

```
call_mcp_tool cadence_issues-mcp/label_list
  (no parameters)
```

Use this to resolve label names to CUIDs before calling `ticket_create` or `label_add`.

#### Add a label to a ticket

```
call_mcp_tool cadence_issues-mcp/label_add
  ticketId: "<TICKET_CUID>"   # Required
  labelId: "<LABEL_CUID>"     # Required; use call_mcp_tool cadence_issues-mcp/label_list to resolve name → ID
```

#### Remove a label from a ticket

```
call_mcp_tool cadence_issues-mcp/label_remove
  ticketId: "<TICKET_CUID>"   # Required
  labelId: "<LABEL_CUID>"     # Required
```

### Assignment Operations

#### Assign a ticket

```
call_mcp_tool cadence_issues-mcp/ticket_assign
  ticketId: "<TICKET_CUID>"   # Required
  userId: "<USER_ID>"          # Required
```

The MCP tool needs a user CUID. To assign yourself (the **Claim Before Implementing** step), get your own CUID with `issues auth whoami --json | jq -r '.id'`. The CLI fallback resolves it for you:

```bash
issues assign <N> --project <PROJECT> --user me --json   # or a ticket CUID, without --project
```

`--user` takes `me`, your own login, or a user CUID.

#### Unassign a ticket

```
call_mcp_tool cadence_issues-mcp/ticket_unassign
  ticketId: "<TICKET_CUID>"   # Required
```

### Blocking Operations

Identify each ticket by CUID (`blockerId`/`blockedId`) or by project-scoped number (`blockerNumber`/`blockedNumber`, resolved against `projectId`, `projectName`, or `ISSUES_PROJECT_ID`). Both tools return the blocked ticket with its updated `blockedBy` and `blocks` lists.

#### Add a blocker

```
call_mcp_tool cadence_issues-mcp/ticket_block_add
  blockerNumber: 147           # Ticket that blocks (or blockerId: "<CUID>")
  blockedNumber: 148           # Ticket being blocked (or blockedId: "<CUID>")
  projectName: "PROJECT"       # Needed when using numbers, unless ISSUES_PROJECT_ID is set
```

#### Remove a blocker

```
call_mcp_tool cadence_issues-mcp/ticket_block_remove
  blockerNumber: 147
  blockedNumber: 148
  projectName: "PROJECT"
```

### Comment Operations

#### Add a comment

```
call_mcp_tool cadence_issues-mcp/comment_add
  ticketId: "<TICKET_CUID>"   # Required
  body: "Comment text"         # Required; no shell escaping needed
```

---

## Data Model Notes

### States

| State | Description |
|-------|-------------|
| `BACKLOG` | New/unrefined ticket |
| `REFINED` | Ready for implementation |
| `IN_PROGRESS` | Actively being worked on |
| `CLOSED` | Completed |

### Priorities

`HIGHEST`, `HIGH`, `MEDIUM` (default), `LOW`, `LOWEST`

### Story Points

Positive integers. Convention: Fibonacci scale (1, 2, 3, 5, 8, 13).

<!-- Generated by scripts/sync-agy.py from skills/issues-api/SKILL.md. Do not edit by hand. -->
