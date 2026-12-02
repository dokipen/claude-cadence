---
name: refine-watch
description: Start a background watcher that launches an agentd session running /refine N whenever a ticket becomes BACKLOG
disable-model-invocation: true
---

# /refine-watch

Start a detached background watcher for this repo's issues-api cadence project. Whenever a ticket becomes **BACKLOG**, it launches an agentd session that runs `/refine N`, auto-approves Claude *permission* prompts in the sessions it launched (except sensitive ones on the hold list, which it logs as `HELD` and leaves for you), and deletes each session when its work is done. Internals: see the `ticket-watcher` skill.

## Filesystem Scope

> **IMPORTANT:** See the **Filesystem Scope** section in `CLAUDE.md`.

## Start

1. `cd` to the repo root first (the watcher reads `CLAUDE.md` and the git origin from its cwd): `cd "$(git rev-parse --show-toplevel)"`. Resolve `$CADENCE_ROOT` (same steps as `/refine`).
2. Use a state dir under your session scratchpad, e.g. `BACKLOG=<scratchpad>/refine-watch`; `mkdir -p "$BACKLOG"`. The watcher creates it mode 0700 if missing.
3. If `"$BACKLOG/pid"` exists and that PID is alive, the watcher is already running — report that and stop.
4. Optional but recommended, so the watcher can see prompts in sessions whose `prompt_context` is empty (and tell a dead `stopped` session from a live one): a `websockets` venv in the state dir. Never `pip install` globally.

```bash
python3 -m venv "$BACKLOG/venv"
"$BACKLOG/venv/bin/pip" install websockets
```

5. Start it detached. Put the launch on its own line (not inside an `&&` chain) so `$!` is the watcher PID; the watcher also writes its own `"$BACKLOG/pid"`:

```bash
PY=python3; [ -x "$BACKLOG/venv/bin/python" ] && PY="$BACKLOG/venv/bin/python"
nohup "$PY" -u "$CADENCE_ROOT/skills/ticket-watcher/watcher.py" --mode refine --state-dir "$BACKLOG" $ARGS >> "$BACKLOG/watcher.log" 2>&1 &
```
```bash
echo $! > "$BACKLOG/pid"
```

Optional `$ARGS`: `--host`, `--profile`, `--max N`, `--poll SECONDS`, `--project`, `--hub`, `--refine-idle-reap MIN` (minutes a finished refine may sit idle with its ticket still BACKLOG before its session is deleted and not relaunched; default 5), `--include 733,734` (also launch these already-BACKLOG tickets) or `--include all` (launch every existing BACKLOG ticket; cap and blocker rules still apply). Pass through anything the user supplied.

**Baseline notice.** Tickets already in BACKLOG at first start are the baseline and are **not** launched unless listed in `--include`. After starting, read the first log lines and tell the user prominently: "N existing BACKLOG tickets were NOT launched; restart with `--include a,b,c` (or `--include all`) to work them." Restarting with the same `--state-dir` is safe: tracked tickets are never relaunched.

**Warnings.**
- Hub-reported `stopped` is unreliable (live sessions show as `stopped`). The watcher peeks the screen before acting; never delete or relaunch a `stopped` session yourself without peeking first (`python3 "$CADENCE_ROOT/skills/ticket-watcher/watcher.py" peek <session-id>`).
- The `issues` CLI token expires independently of the MCP tools. Fix: `gh auth token | issues auth login --pat -`.
- The watcher loses network access when the Claude Code session that started it exits or restarts (its sandbox network proxy dies with it), while its PID stays alive. **After your own session restarts, always restart the watcher**: kill it by its saved PID and relaunch it (step 5) with the same `--state-dir`:

  ```bash
  kill "$(cat "$BACKLOG/pid")" && rm "$BACKLOG/pid"
  ```

  State persists, so nothing is relaunched.

## Monitor (required after starting)

Starting the watcher is not the end of the command. Immediately arm a `Monitor` on the log so you see events as they happen (re-arm each time it expires, until the user stops the watcher):

```bash
tail -n 0 -F "$STATE/watcher.log" | awk '/launched|approved|needs human|HELD|done|deleted|AUTH|error|Traceback|stopped|giving up|waiting on blockers|NOT launched|cannot see|NETWORK DOWN|network restored/ { gsub(/[[:cntrl:]]/, " "); print substr($0, 1, 300); fflush() }'
```

Every stage must flush per line: do not add `cut`, `head`, or `sed` without `-u` to this pipeline, since they buffer when writing to a pipe and the Monitor then receives nothing. `awk` qualifies because it calls `fflush()` after each match (it also strips control characters and truncates to 300 chars). This works as-is with BSD awk (macOS) and gawk. **mawk** (the default `awk` on Debian/Ubuntu) also buffers its *input*, so there use `mawk -W interactive` or install gawk.

React to events:

- `needs human: ...` — the session is waiting on something that is not a permission prompt (question menu, free text). Tell the user what it asks and, if they answer, send it with the agent-hub input API. Never answer on their behalf.
- `#N HELD (sensitive): <command>` — a permission prompt matched the hold list (`sudo`, `rm -rf`, `--force`/force push, recursive `chmod`/`chown` outside the repo, `.claude/settings*.json`/`settings.local.json`, `launchctl`/`systemctl`, `kill`/`pkill`); the watcher will never approve it. A refine session should rarely need any of these, so do not approve it yourself: reject it (`{"text":"\x1b"}`) or tell the user what it wants to run and let them decide.
- `#N HELD (dialog top not found): <visible text>` — the watcher could not read the whole command (too long for the hub's 15-line context and no full-screen peek), so it did not approve. Peek the session (`watcher.py peek <sid>`); approve it (`{"text":"\r"}`) only if the full command is a plainly harmless read-only refine step, otherwise handle it like a sensitive `HELD`.
- `AUTH EXPIRED` — tell the user to run `gh auth token | issues auth login --pat -`; the watcher keeps polling.
- `NETWORK DOWN` — the watcher has failed 3 ticks in a row on connection errors (`fetch failed`, connection refused, …), almost always because the session that launched it is gone. Restart it from this live session: kill the saved PID and relaunch with the same `--state-dir` (see Warnings). Tell the user if a restart does not log `network restored` or new events. `network restored` on its own means the outage cleared; no action needed.
- `error` / `Traceback` — read the log, diagnose, and report. If the watcher died, restart it with the same `--state-dir` (state persists, so nothing is relaunched).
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
