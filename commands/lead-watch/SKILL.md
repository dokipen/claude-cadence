---
name: lead-watch
description: Start a background watcher that launches an agentd session running /lead N whenever a ticket becomes REFINED
disable-model-invocation: true
---

# /lead-watch

Start a detached background watcher for this repo's issues-api cadence project. Whenever a ticket becomes **REFINED**, it launches an agentd session that runs `/lead N`, auto-approves Claude *permission* prompts in the sessions it launched, and deletes each session when its work is done. Internals: see the `ticket-watcher` skill.

## Filesystem Scope

> **IMPORTANT:** See the **Filesystem Scope** section in `CLAUDE.md`.

## Start

1. `cd` to the repo root first (the watcher reads `CLAUDE.md` and the git origin from its cwd): `cd "$(git rev-parse --show-toplevel)"`. Resolve `$CADENCE_ROOT` (same steps as `/refine`).
2. Use a state dir under your session scratchpad, e.g. `REFINED=<scratchpad>/lead-watch`; `mkdir -p "$REFINED"`. The watcher creates it mode 0700 if missing.
3. If `"$REFINED/pid"` exists and that PID is alive, the watcher is already running — report that and stop.
4. Optional but recommended, so the watcher can see prompts in sessions whose `prompt_context` is empty (and tell a dead `stopped` session from a live one): a `websockets` venv in the state dir. Never `pip install` globally.

```bash
python3 -m venv "$REFINED/venv"
"$REFINED/venv/bin/pip" install websockets
```

5. Start it detached. Put the launch on its own line (not inside an `&&` chain) so `$!` is the watcher PID; the watcher also writes its own `"$REFINED/pid"`:

```bash
PY=python3; [ -x "$REFINED/venv/bin/python" ] && PY="$REFINED/venv/bin/python"
nohup "$PY" -u "$CADENCE_ROOT/skills/ticket-watcher/watcher.py" --mode lead --state-dir "$REFINED" $ARGS >> "$REFINED/watcher.log" 2>&1 &
```
```bash
echo $! > "$REFINED/pid"
```

Optional `$ARGS`: `--host`, `--profile`, `--max N`, `--poll SECONDS`, `--project`, `--hub`, `--include 733,734` (also launch these already-REFINED tickets) or `--include all` (launch every existing REFINED ticket; cap and blocker rules still apply). Pass through anything the user supplied.

**Orphans and nudges.** Besides REFINED tickets, the watcher relaunches an IN_PROGRESS ticket that has no session (no hub session named `<prefix>-lead-N`, not tracked; max 3 launches; only after it is seen as an orphan on 2 consecutive ticks (logs `orphan candidate #N`, then `orphan #N ... relaunching`); the scan is skipped, never treated as "no sessions", when the hub session list is unavailable (404) or empty while sessions are tracked; a startup note says it is enabled; a session renamed by a human is never replaced; a lead must keep its `<prefix>-lead-N` name, so a human working a ticket in a differently named session should run the watcher with `--no-orphans`) and nudges a tracked lead sitting idle for more than `--nudge-after` minutes (default 10; at most once per 10 min; logs `nudged #N`). Nudges are sent as text, then a separate Enter input one second later. Prompt suggestions (dim ghost text) are never submitted or treated as human input. Hub `stopped` is never treated as liveness.

**Baseline notice.** Tickets already in REFINED at first start are the baseline and are **not** launched unless listed in `--include`. After starting, read the first log lines and tell the user prominently: "N existing REFINED tickets were NOT launched; restart with `--include a,b,c` (or `--include all`) to work them." Restarting with the same `--state-dir` is safe: tracked tickets are never relaunched.

**Warnings.**
- Hub-reported `stopped` is unreliable (live sessions show as `stopped`). The watcher peeks the screen before acting; never delete or relaunch a `stopped` session yourself without peeking first (`python3 "$CADENCE_ROOT/skills/ticket-watcher/watcher.py" peek <session-id>`).
- The `issues` CLI token expires independently of the MCP tools. Fix: `gh auth token | issues auth login --pat -`.
- The watcher loses network access when the Claude Code session that started it exits or restarts (its sandbox network proxy dies with it), while its PID stays alive. **After your own session restarts, always restart the watcher**: kill it by its saved PID and relaunch it (step 5) with the same `--state-dir`:

  ```bash
  kill "$(cat "$REFINED/pid")" && rm "$REFINED/pid"
  ```

  State persists, so nothing is relaunched.

## Monitor (required after starting)

Starting the watcher is not the end of the command. Immediately arm a `Monitor` on the log so you see events as they happen (re-arm each time it expires, until the user stops the watcher):

```bash
tail -n 0 -F "$STATE/watcher.log" | cut -c1-300 | grep --line-buffered -E "launched|approved|needs human|done|deleted|AUTH|error|Traceback|stopped|giving up|waiting on blockers|NOT launched|cannot see|NETWORK DOWN|network restored|orphan|nudged"
```

React to events:

- `needs human: ...` — the session is waiting on something that is not a permission prompt (question menu, free text). Tell the user what it asks and, if they answer, send it with the agent-hub input API. Never answer on their behalf.
- `AUTH EXPIRED` — tell the user to run `gh auth token | issues auth login --pat -`; the watcher keeps polling.
- `NETWORK DOWN` — the watcher has failed 3 ticks in a row on connection errors (`fetch failed`, connection refused, …), almost always because the session that launched it is gone. Restart it from this live session: kill the saved PID and relaunch with the same `--state-dir` (see Warnings). Tell the user if a restart does not log `network restored` or new events. `network restored` on its own means the outage cleared; no action needed.
- `error` / `Traceback` — read the log, diagnose, and report. If the watcher died, restart it with the same `--state-dir` (state persists, so nothing is relaunched).
- `orphan ...` / `nudged #N` — informational. You (the monitoring agent) are in charge of stalled leads: if a lead keeps stalling after nudges, nudge it yourself or investigate. Never hand QA, CI checks, or merging back to the user; those belong to the lead sessions and to you. Escalate to the user only genuine product decisions.
- A launched ticket with no `done` after a long time — check its session and ticket state and say what is blocking it.

Silence is not success: also confirm the PID in `"$STATE/pid"` is still alive when you report status.

## Check

```bash
tail -n 30 "$STATE/watcher.log"
```

Startup errors (non-issues-api provider, unknown profile, ambiguous host) appear here. `AUTH EXPIRED: run "gh auth token | issues auth login --pat -"` means the user must log in; the watcher keeps polling.

## Stop

Stop by the saved PID only — never `pkill`/`killall`:

```bash
kill "$(cat "$STATE/pid")" && rm "$STATE/pid"
```
