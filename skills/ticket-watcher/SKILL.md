---
name: ticket-watcher
description: Internals of the refine/lead ticket watcher (watcher.py) used by /refine-watch and /lead-watch. Use when modifying or debugging the watcher.
---

# Ticket Watcher

`watcher.py --mode refine|lead --state-dir DIR` polls an issues-api project and launches agentd sessions through the agent-hub REST API (`$CADENCE_API_URL/api/v1`, no token). Stdlib only; the screen peek needs optional `websockets` (create a venv in the state dir; never pip install globally; the commands use `$STATE/venv/bin/python` when present).

- **refine**: BACKLOG ticket → session `<projectDbId>-refine-N` runs `/refine N` (cap 3). Done when ticket leaves BACKLOG.
- **lead**: REFINED ticket → session `<projectDbId>-lead-N` runs `/lead N` (cap 5), waits for open blockers. Done when CLOSED. A hub `stopped` within 120 s of launch is agentd bug #704: delete and relaunch, ≤3 launches.

**Orphan relaunch (lead mode, `--no-orphans` disables).** Each tick lists IN_PROGRESS tickets. One that is not tracked, not queued, has fewer than 3 launches, and has no hub session named `<prefix>-lead-N` on the host is an orphan: it goes through the normal launch path (same name, cap, blocker rules, 3-launch limit) and logs `orphan #N (IN_PROGRESS, no session): relaunching`. A session by that name, even hub-`stopped`, means NOT an orphan (`#N has session <name> (not ours), not relaunching`, logged once); hub `stopped` is never used as liveness. After the relaunch the ticket is tracked; if that session later dies, the 3-launch limit applies. An orphan that leaves IN_PROGRESS before launch is dropped.

**Idle nudge (lead mode, `--nudge-after MIN`, default 10).** A tracked session at the idle box (same classification incl. peek for stopped sessions) whose ticket is not done, idle longer than N minutes (`idle_since` is set when first seen idle, reset when not idle), gets `NUDGE_TEXT` (follow /lead to the end, check CI and run QA yourself, merge when green, stop only for product decisions, lead-watch is in charge) at most once per 10 min, logged `nudged #N`. Never nudged: permission dialogs, human questions, idle boxes with unsent text, hub-stopped sessions with a blank peek.

**Send helper.** `Watcher.send_message(host, sid, text)` POSTs `{"text": text}`, sleeps ~1 s, then POSTs `{"text":"\r"}` as a separate input. Used by nudges. Permission approvals stay a single `"\r"`.

Defaults resolve from CLAUDE.md (`project_id`, must be `issues-api`), `$CADENCE_API_URL`, `$AGENTD_SESSION_ID` (host), git origin (`<repo>-claude` profile). Flags: `--project --hub --host --profile --max --poll --include a,b,c|all`. The hub URL must be http(s). The first-start baseline is logged with `N existing <STATE> tickets NOT launched; restart with --include a,b,c`.

State dir: `state.json` (seen/queue/tracked/launches — restarts never relaunch), `watcher.log`, `pid` (the watcher writes its own). The state dir is created mode 0700.

Screen peek (main path): a tracked session that is `waiting_for_input` with empty `prompt_context`, or that the hub reports `stopped`, is peeked over `wss://<hub>/ws/terminal/<host>/<sid>` (subprotocol `tty`, sends nothing, ~3 s, frames starting `0`, max 10 peeks per tick). ANSI/OSC (incl. OSC-8) is stripped and the text fed to `is_idle_box` / `is_permission_dialog`. Without `websockets` it logs `cannot see prompts for sessions with empty prompt_context` once per session. "needs human" is only logged when the hub says `waiting_for_input`. Approvals send `\r` only (option 1), never 2/3/Tab.

Hub `stopped` is unreliable: a session is never deleted or relaunched (including the 120 s lead early-stop relaunch) unless a peek shows it dead (blank or shell prompt). Otherwise it is logged once as `stopped (unreliable), left alone`. A single hub 404 does not untrack a session (two consecutive misses required), and the session name must match before any send/delete. An idle input box with unsent text logs `needs human` and is not deleted before the 10 min timeout. Errors are isolated per ticket launch and per session; expired auth is logged once (`gh auth token | issues auth login --pat -`) and launches made earlier in the tick are still persisted.

Rules: only touch sessions this watcher launched; approve only "Do you want to … 1. Yes" permission prompts (`is_permission_dialog`); log anything else once as `needs human`; log expired auth once; never `pkill`.

`watcher.py peek <session-id> [--host H] [--hub URL]` prints the live screen read-only (sends nothing; no profile needed).

Tests: `python3 -m pytest skills/ticket-watcher`.

The `/refine-watch` and `/lead-watch` commands require the invoking agent to arm a `Monitor` on `watcher.log` and react to `needs human`, `AUTH EXPIRED` and errors; see the commands.
