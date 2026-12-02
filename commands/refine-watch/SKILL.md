---
name: refine-watch
description: Start a background watcher that launches an agentd session running /refine N whenever a ticket becomes BACKLOG
disable-model-invocation: true
---

# /refine-watch

Start a detached background watcher for this repo's issues-api cadence project. Whenever a ticket becomes **BACKLOG**, it launches an agentd session that runs `/refine N`, auto-approves Claude *permission* prompts in the sessions it launched, and deletes each session when its work is done. Internals: see the `ticket-watcher` skill.

## Filesystem Scope

> **IMPORTANT:** See the **Filesystem Scope** section in `CLAUDE.md`.

## Start

1. Resolve `$CADENCE_ROOT` (same steps as `/refine`).
2. Use a state dir under your session scratchpad, e.g. `STATE=<scratchpad>/refine-watch`; `mkdir -p "$STATE"`.
3. If `"$STATE/pid"` exists and that PID is alive, the watcher is already running — report that and stop.
4. Start it detached and save the PID:

```bash
nohup python3 -u "$CADENCE_ROOT/skills/ticket-watcher/watcher.py" --mode refine --state-dir "$STATE" $ARGS >> "$STATE/watcher.log" 2>&1 &
echo $! > "$STATE/pid"
```

Optional `$ARGS`: `--host`, `--profile`, `--max N`, `--poll SECONDS`, `--project`, `--hub`, `--include 733,734` (also launch these already-BACKLOG tickets). Pass through anything the user supplied.

Tickets already in BACKLOG at first start are the baseline and are **not** launched unless listed in `--include`.

## Monitor (required after starting)

Starting the watcher is not the end of the command. Immediately arm a `Monitor` on the log so you see events as they happen (re-arm each time it expires, until the user stops the watcher):

```bash
tail -n 0 -F "$STATE/watcher.log" | cut -c1-300 | grep --line-buffered -E "launched|approved|needs human|done|deleted|AUTH|error|Traceback|stopped|giving up"
```

React to events:

- `needs human: ...` — the session is waiting on something that is not a permission prompt (question menu, free text). Tell the user what it asks and, if they answer, send it with the agent-hub input API. Never answer on their behalf.
- `AUTH EXPIRED` — tell the user to run `issues auth login`; the watcher keeps polling.
- `error` / `Traceback` — read the log, diagnose, and report. If the watcher died, restart it with the same `--state-dir` (state persists, so nothing is relaunched).
- A launched ticket with no `done` after a long time — check its session and ticket state and say what is blocking it.

Silence is not success: also confirm the PID in `"$STATE/pid"` is still alive when you report status.

## Check

```bash
tail -n 30 "$STATE/watcher.log"
```

Startup errors (non-issues-api provider, unknown profile, ambiguous host) appear here. `AUTH EXPIRED: run "issues auth login"` means the user must log in; the watcher keeps polling.

## Stop

Stop by the saved PID only — never `pkill`/`killall`:

```bash
kill "$(cat "$STATE/pid")" && rm "$STATE/pid"
```
