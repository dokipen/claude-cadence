---
name: ticket-watcher
description: Internals of the refine/lead ticket watcher (watcher.py) used by /refine-watch and /lead-watch. Use when modifying or debugging the watcher.
---

# Ticket Watcher

`watcher.py --mode refine|lead --state-dir DIR` polls an issues-api project and launches agentd sessions through the agent-hub REST API (`$CADENCE_API_URL/api/v1`, no token). Stdlib only; `peek` needs optional `websockets`.

- **refine**: BACKLOG ticket → session `<projectDbId>-refine-N` runs `/refine N` (cap 3). Done when ticket leaves BACKLOG.
- **lead**: REFINED ticket → session `<projectDbId>-lead-N` runs `/lead N` (cap 5), waits for open blockers. Done when CLOSED. A hub `stopped` within 120 s of launch is agentd bug #704: delete and relaunch, ≤3 launches.

Defaults resolve from CLAUDE.md (`project_id`, must be `issues-api`), `$CADENCE_API_URL`, `$AGENTD_SESSION_ID` (host), git origin (`<repo>-claude` profile). Flags: `--project --hub --host --profile --max --poll --include`.

State dir: `state.json` (seen/queue/tracked/launches — restarts never relaunch), `watcher.log`, `pid`.

Rules: only touch sessions this watcher launched; approve only "Do you want to … 1. Yes" permission prompts (`is_permission_dialog`); log anything else once as `needs human`; log expired auth once; never `pkill`.

`watcher.py peek <session-id> [--host H]` prints the live screen read-only (sends nothing).

Tests: `python3 -m pytest skills/ticket-watcher`.

The `/refine-watch` and `/lead-watch` commands require the invoking agent to arm a `Monitor` on `watcher.log` and react to `needs human`, `AUTH EXPIRED` and errors; see the commands.
