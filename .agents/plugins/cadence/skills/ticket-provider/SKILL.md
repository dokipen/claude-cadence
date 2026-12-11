---
name: ticket-provider
description: "Ticket provider abstraction layer that reads CLAUDE.md configuration and dispatches to the correct backend (GitHub Issues or issues microservice). Use when performing ticket operations."
---

## Filesystem Scope

> **IMPORTANT:** See the **Filesystem Scope** section in `CLAUDE.md`.

## Overview

This skill provides a unified interface for ticket operations across different backends. It reads the consuming project's `CLAUDE.md` to determine which ticket provider to use, then dispatches operations to the appropriate backend.

## Provider Detection

Read the project's `CLAUDE.md` and look for a `## Ticket Provider` section. If `CLAUDE.md` has no real (non-fenced) one, `AGENTS.md` and then `GEMINI.md` are checked: the first file holding the section wins. See [`docs/repo-config.md`](../../docs/repo-config.md) for the full rules, which `scripts/detect-provider.sh` implements (its JSON output reports the file as `config_file`):

```markdown
## Ticket Provider
provider: issues-api
api_url: http://localhost:4000
project_id: <project-name-or-id>
```

If no `Ticket Provider` section exists, or if it specifies `provider: github`, use the **GitHub Issues** backend (default, backward compatible).

### Detection Logic

First, check if `$CADENCE_ROOT` is already set:

```bash
# Check if $CADENCE_ROOT is already set
echo "${CADENCE_ROOT:-}"
```

If empty, resolve it:

```bash
if [ -n "${PLUGIN_ROOT:-}" ] && [ -d "${PLUGIN_ROOT}/skills" ]; then
  CADENCE_ROOT="$PLUGIN_ROOT"
elif [ -d "${HOME}/.gemini/config/plugins/cadence" ]; then
  CADENCE_ROOT="${HOME}/.gemini/config/plugins/cadence"
elif [ -d ".agents/plugins/cadence" ]; then
  CADENCE_ROOT="$(pwd)/.agents/plugins/cadence"
else
  echo "ERROR: cadence plugin root not found. Set CADENCE_ROOT env var to the plugin directory." >&2
  exit 1
fi
```

```bash
case "$CADENCE_ROOT" in
  *..*)
    echo "ERROR: CADENCE_ROOT must not contain path traversal (..)." >&2
    exit 1
    ;;
esac
PROVIDER_CONFIG=$(bash "$CADENCE_ROOT/skills/ticket-provider/scripts/detect-provider.sh")
PROVIDER=$(echo "$PROVIDER_CONFIG" | jq -r '.provider')
PROJECT=$(echo "$PROVIDER_CONFIG" | jq -r '.project')
```

## Provider Dispatch

### GitHub Issues (default)

When `provider: github` (or no config), use `gh` CLI commands.

| Operation | Command |
|-----------|---------|
| List tickets | `gh issue list [filters]` |
| View ticket | `gh issue view N` |
| Create ticket | `gh issue create --title "..." --body "$(cat <<'EOF' ... EOF)"` |
| Update ticket | `gh issue edit N [options]` |
| Add label | `gh issue edit N --add-label "name"` |
| Remove label | `gh issue edit N --remove-label "name"` |
| Comment | `gh issue comment N --body "$(cat <<'EOF' ... EOF)"` |
| Close ticket | `gh issue close N` |
| Check blockers | `gh api repos/{owner}/{repo}/issues/N/dependencies/blocked_by` |
| Check labels | `gh issue view N --json labels --jq '.labels[].name'` |
| Assign to self | `gh issue edit N --add-assignee @me` |
| Check assignee | `gh issue view N --json assignees --jq '.assignees[].login'` |
| Check estimate | `gh issue view N --json labels --jq '.labels[].name \| select(startswith("estimate:"))'` |
| Check state | `gh issue view N --json state --jq '.state'` |

### Issues API

When `provider: issues-api`, prefer `call_mcp_tool cadence_issues-mcp/*` MCP tools — they require no shell escaping and no CLI install. Fall back to the `issues` CLI when MCP tools are absent. Refer to the `issues-api` skill for the full command reference for both paths.

**Important:** Under Antigravity the issues MCP tools are lazy: they are not listed individually but are always reachable through `call_mcp_tool` with ServerName `cadence_issues-mcp`. Try the MCP call first, and only use the CLI fallback if the server is unavailable.

The table below shows the CLI fallback commands. When `call_mcp_tool cadence_issues-mcp/*` tools are available, use them instead — see the `issues-api` skill for MCP tool signatures.

**N** = ticket number (requires `--project`), **TICKET_ID** = CUID (no `--project` needed). Use `ticket view` to look up a ticket's CUID from its number.

| Operation | MCP tool (preferred) | CLI fallback |
|-----------|----------------------|-------------|
| List tickets | `call_mcp_tool cadence_issues-mcp/ticket_list` | `issues ticket list --project "$PROJECT" [filters] --json` |
| View ticket | `call_mcp_tool cadence_issues-mcp/ticket_get` | `issues ticket view N --project "$PROJECT" --json` |
| Create ticket | `call_mcp_tool cadence_issues-mcp/ticket_create` | `issues ticket create --project "$PROJECT" --title "..." [options] --json` |
| Update ticket | `call_mcp_tool cadence_issues-mcp/ticket_update` | `issues ticket update TICKET_ID [options] --json` |
| Add label | `call_mcp_tool cadence_issues-mcp/label_add` | `issues label add TICKET_ID --label LABEL_ID --json` |
| Remove label | `call_mcp_tool cadence_issues-mcp/label_remove` | `issues label remove TICKET_ID --label LABEL_ID --json` |
| Comment | `call_mcp_tool cadence_issues-mcp/comment_add` | `issues comment add TICKET_ID --body "$(cat <<'EOF' ... EOF)" --json` |
| Close ticket | `call_mcp_tool cadence_issues-mcp/ticket_transition` | `issues ticket transition TICKET_ID --to CLOSED --json` |
| Check blockers | `call_mcp_tool cadence_issues-mcp/ticket_get` (read `isBlocked`, `blockedBy` and `blockedUntil`) | `issues ticket view N --project "$PROJECT" --json` (read `isBlocked`, the `blockedBy` array and `blockedUntil`) |
| Time block | `call_mcp_tool cadence_issues-mcp/ticket_block_until` / `call_mcp_tool cadence_issues-mcp/ticket_block_clear` | `issues ticket block N --until "..." --reason "..." --project "$PROJECT"` / `issues ticket block N --clear --project "$PROJECT"` |
| Check state | `call_mcp_tool cadence_issues-mcp/ticket_get` (read `state`) | `issues ticket view N --project "$PROJECT" --json` (read `state` field) |
| Assign to self | `call_mcp_tool cadence_issues-mcp/ticket_assign` (`userId` from `issues auth whoami --json`) | `issues assign N --project "$PROJECT" --user me --json` |
| Who am I | — | `issues auth whoami --json` (read `id`, `login`) |
| Check assignee | `call_mcp_tool cadence_issues-mcp/ticket_get` (read `assignee`) | `issues ticket view N --project "$PROJECT" --json` (read `assignee` field) |
| Check estimate | `call_mcp_tool cadence_issues-mcp/ticket_get` (read `storyPoints`) | `issues ticket view N --project "$PROJECT" --json` (read `storyPoints` field) |

**Important:** Always use `--json` on `issues` CLI commands. This outputs structured JSON instead of chalk-formatted text, making output reliable for programmatic parsing. See the `issues-api` skill for details.

## Concept Mapping

The two providers use different terminology in some areas:

| Concept | GitHub Issues | Issues API |
|---------|--------------|------------|
| Ticket identifier | Issue number (`#42`) | Display number (`#42`) for lookups; CUID (e.g. `cmn…`) required for mutations |
| State | `open` / `closed` | `BACKLOG` / `REFINED` / `IN_PROGRESS` / `CLOSED` |
| Estimate | Label (`estimate:5`) | Story points field (`--points 5`) |
| Priority | Not native (use labels) | Native field (`--priority HIGH`) |
| Labels | By name | By ID (use `issues label list --json` to resolve) |
| Claim/start work | Assign `@me` + add `in-progress` label | Assign self + transition to `IN_PROGRESS` |
| Mark refined | Add `refined` label | Transition to `REFINED` |
| Blocking | GitHub dependencies API | `issues block add/remove --blocker X --blocked Y --json` |
| Blocked until a time | Not supported (use a waiting-on-human label or a comment) | `issues ticket block N --until "..."` (see **Time Block**) |

## Important Notes

- **PR operations always use `gh` CLI** regardless of ticket provider — PRs are a GitHub concept
- **Default is `github`** — existing projects work without any configuration changes
- When using `issues-api`, the API URL from `CLAUDE.md` must be reachable
- When using `issues-api`, `project_id` is required for `ticket list`, `ticket create`, and `ticket view` (when using ticket numbers). Other commands take a CUID ticket ID and don't need `--project`.
- **Issues API identifier two-step**: The display number (`#42`) can only be used with lookup operations (`ticket view N --project "$PROJECT"` or `call_mcp_tool cadence_issues-mcp/ticket_get` with `number`). Mutation operations — update, transition, label add/remove, comment — require the CUID from the response. Always call `ticket view` (or `call_mcp_tool cadence_issues-mcp/ticket_get`) first to obtain the CUID, then pass it to subsequent mutations.
- The `issues` CLI must be installed and authenticated (`gh auth token | issues auth login --pat -`)
- **Global default via `~/.claude/cadence.json`**: Set top-level `provider`, `project_id`, and/or `api_url` fields in `~/.claude/cadence.json` to define a machine-wide default. These apply when none of the project's `CLAUDE.md`, `AGENTS.md` or `GEMINI.md` has a `## Ticket Provider` section. This is useful for users who work across many repos all using the same provider. CLAUDE.md always takes precedence over global defaults.
- **Per-repo machine-local overrides**: Set `provider` and/or `project_id` for a specific repo in `~/.claude/cadence.json` (keyed by `owner/repo`). Values there take precedence over `CLAUDE.md` and apply across all clones and worktrees of that repo on the machine. See `README.md` for the file format.
- **QA/local override** (`issues-api` only): Set `ISSUES_API_URL` to target a local or QA instance without modifying `CLAUDE.md`. This takes precedence over the `api_url` in `CLAUDE.md`. Has no effect when provider is `github`.
  ```bash
  ISSUES_API_URL=http://192.168.1.100:5173/graphql /lead 123
  ```

## Operation Reference

Full command examples for each supported operation, organized by type. Workflow files reference these by name rather than repeating the three-variant syntax inline.

### Search / List Tickets

**GitHub (default):**
```bash
gh issue list --search "[relevant keywords]" --state open
```

**Issues API (MCP preferred):**
```
call_mcp_tool cadence_issues-mcp/ticket_list
  projectName: "$PROJECT"
  labelNames: ["[relevant label]"]
```

**Issues API (CLI fallback):**
```bash
issues ticket list --project "$PROJECT" --label "[relevant label]" --json
```

### View Ticket

Retrieve full ticket details. Save the output as `$TICKET_JSON` to reuse for label/state inspection without additional API calls.

**GitHub (default):**
```bash
gh issue view [NUMBER]
```

**Issues API (MCP preferred):**
```
call_mcp_tool cadence_issues-mcp/ticket_get
  number: [NUMBER]
  projectName: "$PROJECT"
```

**Issues API (CLI fallback):**
```bash
TICKET_JSON=$(issues ticket view [NUMBER] --project "$PROJECT" --json)
echo "$TICKET_JSON"
```

### Create Ticket

**Shell safety:** The `--title` argument is inline — avoid backticks in the title.

**GitHub (default):**
```bash
gh issue create \
  --title "Descriptive title" \
  --label "enhancement" \
  --body "$(cat <<'EOF'
## Description
[Clear explanation of the work]

## Notes
[Any additional context]
EOF
)"
```

**Issues API (MCP preferred):**
Use `call_mcp_tool cadence_issues-mcp/label_list` to resolve label names to IDs first, then:
```
call_mcp_tool cadence_issues-mcp/ticket_create
  title: "Descriptive title"
  projectName: "$PROJECT"
  description: "## Description\n[Clear explanation of the work]\n\n## Notes\n[Any additional context]"
  labelIds: ["<LABEL_CUID>"]
```

**Issues API (CLI fallback):**
```bash
issues ticket create \
  --project "$PROJECT" \
  --title "Descriptive title" \
  --labels "LABEL_ID" \
  --description "$(cat <<'EOF'
## Description
[Clear explanation of the work]

## Notes
[Any additional context]
EOF
)" \
  --json
```

### Claim Ticket (assign + transition to IN_PROGRESS)

Claiming a ticket takes **both** steps: assign it to yourself, then move it to `IN_PROGRESS`. Do not skip the assign step: the Claude Code lead watcher only skips tickets assigned to someone other than its own user, so an unassigned ticket looks free and can get a second session launched on the same ticket and branch.

1. **Assign** the ticket to the current user (always, even if it is already `IN_PROGRESS`). Check the assignee in the ticket view first: if it is already assigned to someone else, **stop and escalate** instead of reassigning it.
2. **Transition** to `IN_PROGRESS`. Check the ticket's current state first, then go through the required intermediate states:
   - If `BACKLOG`: transition BACKLOG → REFINED → IN_PROGRESS
   - If `REFINED`: transition → IN_PROGRESS
   - If already `IN_PROGRESS`: skip
   - If `CLOSED`: transition CLOSED → BACKLOG → REFINED → IN_PROGRESS

**GitHub (default):**
```bash
gh issue edit [NUMBER] --add-assignee @me --add-label "in-progress"
```

**Issues API (MCP preferred):**
Assign first, then chain `call_mcp_tool cadence_issues-mcp/ticket_transition` calls as needed. `ticket_assign` needs your user CUID, which the `issues` CLI prints:
```bash
issues auth whoami --json | jq -r '.id'
```
If this prints nothing or `null` (CLI not authenticated, or `jq` missing), stop and report it rather than calling `ticket_assign` with an empty `userId`.
```
# Step 1 — assign to yourself:
call_mcp_tool cadence_issues-mcp/ticket_assign
  ticketId: "<TICKET_CUID>"   # Required: CUID from ticket view (e.g. "cmn…")
  userId: "<USER_CUID>"       # Required: from `issues auth whoami --json | jq -r '.id'`

# Step 2 — only if currently BACKLOG (skip if already REFINED):
call_mcp_tool cadence_issues-mcp/ticket_transition
  id: "<TICKET_CUID>"   # Required: CUID from ticket view (e.g. "cmn…")
  to: "REFINED"         # Required: BACKLOG | REFINED | IN_PROGRESS | CLOSED

# Step 3:
call_mcp_tool cadence_issues-mcp/ticket_transition
  id: "<TICKET_CUID>"   # Required: CUID from ticket view (e.g. "cmn…")
  to: "IN_PROGRESS"     # Required: BACKLOG | REFINED | IN_PROGRESS | CLOSED
```

**Issues API (CLI fallback):**
```bash
issues assign TICKET_ID --project "$PROJECT" --user me --json
issues ticket transition TICKET_ID --to REFINED --json          # if currently BACKLOG
issues ticket transition TICKET_ID --to IN_PROGRESS --json
```

### Comment

Add a comment to a ticket.

**GitHub (default):**
```bash
gh issue comment [N] --body "$(cat <<'EOF'
[message body]
EOF
)"
```

**Issues API (MCP preferred):**
```
call_mcp_tool cadence_issues-mcp/comment_add
  ticketId: "<TICKET_CUID>"
  body: "[message body]"
```

**Issues API (CLI fallback):**
```bash
issues comment add TICKET_ID --body "$(cat <<'EOF'
[message body]
EOF
)" --json
```

### Link PR to Ticket

Every PR links its ticket in the PR body. The form depends on the provider:

| Provider | PR resolves the ticket | Partial work |
|----------|------------------------|--------------|
| `github` (default) | `Fixes #N` (or `Closes #N` / `Resolves #N`) | `Ref #N` |
| `issues-api` | `Closes ticket N (<project>)` | `Refs ticket N (<project>)` |

`<project>` is the `project_id` from the Ticket Provider config (`$PROJECT`), e.g. `Closes ticket 846 (claude-cadence)`.

**Never write `#N` for an issues-api ticket** (not with `Fixes`/`Closes`/`Resolves`, and not bare). issues-api ticket numbers and GitHub issue/PR numbers are separate number spaces that overlap. GitHub reads `#N` as its own issue or PR N, so merging a PR whose body says `Fixes #784` closes whatever unrelated GitHub PR or issue is #784 (this closed an open PR in another lead's session). The `ticket N` form has no `#`, so GitHub links nothing and closes nothing; the issues-api ticket is closed by the lead in Phase 7 instead. Do not "fix" it back to `Fixes #N`. The lead watcher recognises a merged PR for ticket N by its `N-…` branch or by `Closes ticket N` (also `Fixes`/`Resolves`), not by `#N`.

A commit or PR title like `fix(#N): …` is fine: GitHub never closes anything from a title or a `#N` that does not follow a closing keyword. Keep `#N` out of closing-keyword positions in the body and in commit messages.

### Close Ticket

**GitHub (default):**
```bash
gh issue close [NUMBER]
```
> **Note (GitHub only):** When closing after a PR merge (Phase 7), the PR's `Fixes #N` auto-closes the issue. Also remove the `in-progress` label if present: `gh issue edit [NUMBER] --remove-label "in-progress"`

**Issues API (MCP preferred):**
```
call_mcp_tool cadence_issues-mcp/ticket_transition
  id: "<TICKET_CUID>"   # Required: CUID from ticket view (e.g. "cmn…")
  to: "CLOSED"          # Required: BACKLOG | REFINED | IN_PROGRESS | CLOSED
```

**Issues API (CLI fallback):**
```bash
issues ticket transition TICKET_ID --to CLOSED --json
```

### Add Label

**GitHub (default):**
```bash
gh issue edit [NUMBER] --add-label "label-name"
```

**Issues API (MCP preferred):**
Use `call_mcp_tool cadence_issues-mcp/label_list` to resolve label name to CUID first, then:
```
call_mcp_tool cadence_issues-mcp/label_add
  ticketId: "<TICKET_CUID>"   # Required: CUID from ticket view (e.g. "cmn…")
  labelId: "<LABEL_CUID>"     # Required: CUID from call_mcp_tool cadence_issues-mcp/label_list
```

**Issues API (CLI fallback):**
```bash
issues label add TICKET_ID --label LABEL_ID --json
```

### Wire Blocker

Wire a blocking relationship between two tickets.

**GitHub (default):**
GitHub has no native blocker API via `gh`. Fetch the existing body first to avoid double-expansion, then add a Dependencies section:
```bash
CURRENT_BODY=$(gh issue view [BLOCKED-NUMBER] --json body --jq '.body')
gh issue edit [BLOCKED-NUMBER] --body "$CURRENT_BODY

## Dependencies
Blocked by: #[BLOCKER-NUMBER]"
```

**Issues API (MCP preferred):**
```
call_mcp_tool cadence_issues-mcp/ticket_block_add
  blockerNumber: [BLOCKER-NUMBER]   # Or blockerId: "<CUID>"
  blockedNumber: [BLOCKED-NUMBER]   # Or blockedId: "<CUID>"
  projectName: "$PROJECT"
```
`call_mcp_tool cadence_issues-mcp/ticket_block_remove` takes the same arguments.

**Issues API (CLI fallback):**
```bash
issues block add --blocker [BLOCKER-NUMBER] --blocked [BLOCKED-NUMBER] --project "$PROJECT" --json
```

### Check Blockers

**GitHub (default):** `gh api repos/{owner}/{repo}/issues/N/dependencies/blocked_by` (open dependencies only; GitHub has no time blocks).

**Issues API:** read the ticket (`call_mcp_tool cadence_issues-mcp/ticket_get`, or `issues ticket view N --project "$PROJECT" --json`). It is blocked when `isBlocked` is true: any `blockedBy` ticket that is not `CLOSED`, or a time block (`blockedUntil`) still in the future (`isTimeBlocked`). A `blockedUntil` in the past is history, not a block. `blockedUntilReason` and `blockedUntilZone` say why and in which zone it was set.

### Time Block

Block a ticket until a point in time, when the work is waiting on something external with a known end (a store review, a release cycle). While the block lasts the ticket cannot move to `IN_PROGRESS`, and the Claude Code lead watcher neither launches it nor relaunches it as an orphan; after the time passes it launches normally.

**GitHub (default):** Not supported. Add a waiting-on-human label (e.g. `waiting`) or a comment saying what you are waiting for and until when, and remove the label when the wait is over.

**Issues API (MCP preferred):**
```
call_mcp_tool cadence_issues-mcp/ticket_block_until
  number: N                          # Or ticketId: "<CUID>"
  projectName: "$PROJECT"
  until: "2026-12-10 10:00 ET"
  reason: "waiting on Google review" # Optional

call_mcp_tool cadence_issues-mcp/ticket_block_clear
  number: N
  projectName: "$PROJECT"
```

**Issues API (CLI fallback):**
```bash
issues ticket block N --until "2026-12-10 10:00 ET" --reason "waiting on Google review" --project "$PROJECT"
issues ticket block N --clear --project "$PROJECT"
```

`until` must name a zone and be in the future: ISO 8601 with `Z` or an offset, or `YYYY-MM-DD HH:MM <ZONE>` with an IANA name, `UTC`, an offset or `ET`/`CT`/`MT`/`PT` (and their `S`/`D` forms). An abbreviation means its region's IANA zone, not a fixed offset: `10:00 EST` in July is 10:00 New York wall time (EDT). `blockedUntilZone` is stored normalized (`ET` → `America/New_York`, `Z` → `UTC`). See the `issues-api` skill for the full rules. Setting a block replaces an earlier one; both setting and clearing add a ticket comment.

<!-- Generated by scripts/sync-agy.py from skills/ticket-provider/SKILL.md. Do not edit by hand. -->
