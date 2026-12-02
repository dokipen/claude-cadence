#!/usr/bin/env bash
# Tests for lib-sessions.sh. Run: bash install/test-lib-sessions.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

WARNINGS=""
warn() { WARNINGS="$WARNINGS$*"$'\n'; }
error() { echo "ERROR: $*" >&2; return 1; }
# shellcheck source=lib-sessions.sh
source "$HERE/lib-sessions.sh"

fails=0
check() { # desc expected actual
    if [[ "$2" == "$3" ]]; then echo "ok   - $1"; else echo "FAIL - $1: expected [$2] got [$3]"; fails=$((fails + 1)); fi
}

mkdir -p "$TMP/sessions"
printf 'server:\n  port: 1\nsession:\n  dir: "%s"  # comment\n' "$TMP/sessions" > "$TMP/config.yaml"
printf '{"id":"live-1","name":"alive\001one","state":2,"agent_pid":%s}' "$$" > "$TMP/sessions/a.json"
printf '{"id":"dead-1","name":"dead","state":2,"agent_pid":999999}' > "$TMP/sessions/b.json"
printf '{"id":"stop-1","name":"stopped","state":3,"agent_pid":%s}' "$$" > "$TMP/sessions/c.json"

rc=0; out="$(live_sessions "$TMP/config.yaml")" || rc=$?
check "live_sessions exit" 0 "$rc"
check "live_sessions output" "aliveone (live-1, pid $$)" "$out"

# PTY holder (#700): tagged only while the holder pid is alive, runs
# `agentd __pty-holder`, and its socket exists.
bash -c 'exec -a "agentd __pty-holder" sleep 300' & HOLDER=$!
sleep 300 & IMPOSTOR=$!
trap 'kill "$HOLDER" "$IMPOSTOR" 2>/dev/null; rm -rf "$TMP"' EXIT
python3 -c 'import socket, sys; socket.socket(socket.AF_UNIX).bind(sys.argv[1])' "$TMP/h.sock"
for _ in 1 2 3 4 5 6 7 8 9 10; do  # wait for the exec -a to take effect
    [[ "$(ps -o command= -p "$HOLDER" 2>/dev/null)" == *"agentd __pty-holder"* ]] && break
    sleep 0.1
done
printf '{"id":"held-1","name":"held","state":2,"agent_pid":%s,"holder_socket":"%s","holder_pid":%s}' "$$" "$TMP/h.sock" "$HOLDER" > "$TMP/sessions/d.json"
printf '{"id":"held-2","name":"orphan","state":2,"agent_pid":%s,"holder_socket":"%s","holder_pid":999999}' "$$" "$TMP/h.sock" > "$TMP/sessions/e.json"
printf '{"id":"held-3","name":"nosock","state":2,"agent_pid":%s,"holder_socket":"%s","holder_pid":%s}' "$$" "$TMP/gone.sock" "$HOLDER" > "$TMP/sessions/f.json"
printf '{"id":"held-4","name":"reused","state":2,"agent_pid":%s,"holder_socket":"%s","holder_pid":%s}' "$$" "$TMP/h.sock" "$IMPOSTOR" > "$TMP/sessions/g.json"
rc=0; out="$(live_sessions "$TMP/config.yaml" | sort)" || rc=$?
check "live_sessions with holders exit" 0 "$rc"
check "live_sessions tags only a live, real holder with a socket" \
    "$(printf '%s\n' "aliveone (live-1, pid $$)" "held (held-1, holder $HOLDER, pid $$)" \
        "orphan (held-2, pid $$)" "nosock (held-3, pid $$)" "reused (held-4, pid $$)" | sort)" "$out"
rm -f "$TMP/sessions/d.json" "$TMP/sessions/e.json" "$TMP/sessions/f.json" "$TMP/sessions/g.json"

rc=0; out="$(live_sessions "$TMP/missing.yaml")" || rc=$?
check "missing config -> 2" 2 "$rc"

printf 'server:\n  port: 1\n' > "$TMP/nodir.yaml"
rc=0; out="$(live_sessions "$TMP/nodir.yaml")" || rc=$?
check "no session.dir -> 2" 2 "$rc"

printf 'session:\n  dir: ~/x\n' > "$TMP/tilde.yaml"
rc=0; out="$(live_sessions "$TMP/tilde.yaml" sudo 2>/dev/null)" || rc=$?
check "tilde with sudo -> 2 or 3" 1 "$([[ $rc -eq 2 || $rc -eq 3 ]] && echo 1 || echo 0)"

live="aliveone (live-1, pid $$)"
rc=0; (guard_live_sessions false host "$live" 0) 2>/dev/null || rc=$?
check "guard errors without force" 1 "$rc"
rc=0; (guard_live_sessions true host "$live" 0) 2>/dev/null || rc=$?
check "guard passes with force" 0 "$rc"
rc=0; (guard_live_sessions false host "" 0) 2>/dev/null || rc=$?
check "guard passes when empty" 0 "$rc"
rc=0; (guard_live_sessions false host "" 2) 2>/dev/null || rc=$?
check "guard passes when not configured" 0 "$rc"
rc=0; (guard_live_sessions false host "" 3) 2>/dev/null || rc=$?
check "guard fails closed on probe failure" 1 "$rc"
rc=0; (guard_live_sessions false host "" 255) 2>/dev/null || rc=$?
check "guard fails closed on ssh 255" 1 "$rc"
rc=0; (guard_live_sessions true host "" 255) 2>/dev/null || rc=$?
check "guard passes probe failure with force" 0 "$rc"

held="held (held-1, holder 77, pid 78)"
rc=0; (guard_live_sessions false host "$held" 0) 2>/dev/null || rc=$?
check "guard passes when every session has a holder" 0 "$rc"
WARNINGS=""; guard_live_sessions false host "$held" 0 2>/dev/null
check "guard lists holder sessions as surviving" 1 "$([[ "$WARNINGS" == *"keep running"* ]] && echo 1 || echo 0)"
rc=0; (guard_live_sessions false host "$held  <-- caller: the session running this deploy" 0) 2>/dev/null || rc=$?
check "guard passes caller-marked holder session" 0 "$rc"
rc=0; (guard_live_sessions false host "$held"$'\n'"$live" 0) 2>/dev/null || rc=$?
check "guard errors on mixed holder/no-holder" 1 "$rc"
rc=0; (guard_live_sessions true host "$held"$'\n'"$live" 0) 2>/dev/null || rc=$?
check "guard passes mixed with force" 0 "$rc"
spoof="x (y, holder 1, pid 2)  <-- caller: z (live-9, pid 3)"
rc=0; (guard_live_sessions false host "$spoof" 0) 2>/dev/null || rc=$?
check "holder text inside a name does not pass the guard" 1 "$rc"

if [[ $fails -eq 0 ]]; then echo "all passed"; else echo "$fails failed"; exit 1; fi
