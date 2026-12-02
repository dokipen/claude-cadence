#!/usr/bin/env bash
# Tests for uninstall.sh's live-session handling (#701): since stopping the
# service no longer ends sessions, uninstall lists them, validates their pids
# and asks whether to terminate them. Real throwaway process groups stand in for
# sessions; uname, launchctl, systemctl and sudo are stubbed on PATH (a canary
# checks this first) and HOME is a temp dir, so nothing touches a real agentd,
# binary or data directory. The sudo stub runs only kill/true/test/cat/find, as
# the invoking user, and logs everything else.
# Run: bash install/test-uninstall.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TMP="$(mktemp -d)"
PIDS=()
cleanup() {
    local p
    for p in ${PIDS[@]+"${PIDS[@]}"}; do
        # Only our own groups: the leader recorded at creation still leads its
        # group, or the group still holds our sleep children (leader gone).
        if [[ "$(ps -o pgid= -p "$p" 2>/dev/null | tr -d ' ')" == "$p" ]] \
            || pgrep -g "$p" -f '^sleep 120$' >/dev/null 2>&1; then
            kill -KILL -- "-$p" 2>/dev/null || true
        fi
    done
    rm -rf "$TMP"
}
trap cleanup EXIT

fails=0
check() { # desc expected actual
    if [[ "$2" == "$3" ]]; then echo "ok   - $1"; else echo "FAIL - $1: expected [$2] got [$3]"; fails=$((fails + 1)); fi
}
has() { # desc needle haystack
    if [[ "$3" == *"$2"* ]]; then echo "ok   - $1"; else echo "FAIL - $1: [$2] not in:"; printf '%s\n' "$3" | sed 's/^/      /'; fails=$((fails + 1)); fi
}
lacks() { # desc needle haystack
    if [[ "$3" != *"$2"* ]]; then echo "ok   - $1"; else echo "FAIL - $1: unexpected [$2]"; fails=$((fails + 1)); fi
}
alive() { if [[ -n "${1:-}" ]] && kill -0 "$1" 2>/dev/null; then echo alive; else echo dead; fi; }
# wait_dead <pid> — poll up to 3s; prints alive/dead.
wait_dead() {
    local _i
    for _i in $(seq 30); do [[ "$(alive "$1")" == dead ]] && break; sleep 0.1; done
    alive "$1"
}

command -v perl >/dev/null 2>&1 || { echo "SKIP - perl needed to create sessions"; exit 0; }

# --- stubs ---
STUBS="$TMP/stubs"
CALLS="$TMP/calls"
mkdir -p "$STUBS"
cat > "$STUBS/uname" <<'EOF'
#!/usr/bin/env bash
echo "${STUB_UNAME:-Darwin}"
EOF
cat > "$STUBS/launchctl" <<'EOF'
#!/usr/bin/env bash
# Record whether the watched session was still alive when the service stopped.
w=""; [[ -n "${WATCH_PID:-}" ]] && { kill -0 "$WATCH_PID" 2>/dev/null && w=" session-alive" || w=" session-dead"; }
echo "launchctl $*$w" >> "$CALLS"
EOF
cat > "$STUBS/systemctl" <<'EOF'
#!/usr/bin/env bash
w=""; [[ -n "${WATCH_PID:-}" ]] && { kill -0 "$WATCH_PID" 2>/dev/null && w=" session-alive" || w=" session-dead"; }
echo "systemctl $*$w" >> "$CALLS"
if [[ "$*" == "show agentd -p User --value" ]]; then printf '%s\n' "${STUB_USER:-}"; fi
exit 0
EOF
cat > "$STUBS/sudo" <<'EOF'
#!/usr/bin/env bash
echo "sudo $*" >> "$CALLS"
case "$1" in
    kill|true|test|cat|find) exec "$@" ;;   # read-only, or our own test pids
esac
exit 0
EOF
chmod +x "$STUBS"/*
for c in uname launchctl systemctl sudo; do
    resolved="$(PATH="$STUBS:$PATH" command -v "$c")"
    if [[ "$resolved" != "$STUBS/$c" ]]; then
        echo "ABORT - stub for $c not first on PATH ($resolved)"; exit 1
    fi
done
echo "ok   - canary: all stubs resolve first"

ME="$(id -un)"
H="$TMP/home"
SESS="$TMP/sessions"
CFG="$H/.config/agentd/config.yaml"
mkdir -p "$H/.config/agentd" "$H/Library/LaunchAgents" "$SESS"
printf 'root_dir: "%s"\nsession:\n  dir: "%s"\n' "$TMP/root" "$SESS" > "$CFG"

# start_session <name> [mode] — a new session + process group, like a
# creack/pty child: leader sh with a background grandchild. Sets LEADER.
#   ignore-term: the leader ignores TERM (needs the KILL escalation)
#   child-ignores-term: the leader dies on TERM, its grandchild ignores it
start_session() {
    local name="$1" script="sleep 120 & wait"
    case "${2:-}" in
        ignore-term) script="trap '' TERM; sleep 120 & wait" ;;
        child-ignores-term) script="(trap '' TERM; sleep 120) & wait" ;;
    esac
    perl -MPOSIX -e 'POSIX::setsid() or die; exec @ARGV' sh -c "$script" \
        > /dev/null 2>&1 < /dev/null &
    LEADER=$!
    disown "$LEADER" 2>/dev/null || true   # no "Killed: 9" job notices
    PIDS+=("$LEADER")
    record "$name" "$LEADER"
    # Wait until the leader has its own group and the grandchild exists.
    local _i
    for _i in $(seq 30); do
        [[ "$(ps -o pgid= -p "$LEADER" 2>/dev/null | tr -d ' ')" == "$LEADER" && -n "$(grandchild "$LEADER")" ]] && break
        sleep 0.1
    done
}
record() { printf '{"id":"id-%s","name":"%s","state":2,"agent_pid":%s}' "$1" "$1" "$2" > "$SESS/$1.json"; }
grandchild() { pgrep -g "$1" sleep 2>/dev/null | head -1 || true; }
reset() { rm -f "$CALLS" "$SESS"/*.json "$H/Library/LaunchAgents"/*.plist; unset WATCH_PID; }

# run <stdin> [env...] — sets rc and out
run() {
    local input="$1"; shift
    rc=0
    out="$(printf '%b' "$input" | env HOME="$H" PATH="$STUBS:$PATH" CALLS="$CALLS" \
        WATCH_PID="${WATCH_PID:-}" "$@" bash "$HERE/uninstall.sh" 2>&1)" || rc=$?
}

# --- pid validation (sourced, no main) ---
# shellcheck source=uninstall.sh
source "$HERE/uninstall.sh"
start_session v1
v1="$LEADER"; v1g="$(grandchild "$v1")"
vok() { if valid_session_pid "$1" "$2"; then echo valid; else echo invalid; fi; }
check "valid: group leader owned by agentd user" valid "$(vok "$v1" "$ME")"
check "invalid: pid 1" invalid "$(vok 1 root)"
check "invalid: pid 0" invalid "$(vok 0 "$ME")"
check "invalid: non-numeric" invalid "$(vok '-1' "$ME")"
check "invalid: overlong digits" invalid "$(vok 12345678901 "$ME")"
check "invalid: not a group leader (grandchild)" invalid "$(vok "$v1g" "$ME")"
check "invalid: owned by another user" invalid "$(vok "$v1" "not-$ME")"
check "invalid: empty expected user" invalid "$(vok "$v1" "")"
check "invalid: no such pid" invalid "$(vok 999999 "$ME")"
check "invalid: unknown user" invalid "$(vok "$v1" "no-such-user-701")"
# Re-validated at signal time: a pid that no longer qualifies is not signalled.
tout="$(terminate_sessions "" "$ME" "$v1g" 2>&1)"
has "terminate re-validates: refuses non-leader" "changed since it was listed; not signalling" "$tout"
check "terminate re-validates: non-leader untouched" alive "$(alive "$v1g")"
kill -KILL -- "-$v1" 2>/dev/null || true

# 1. No live sessions: no prompt about sessions, uninstall completes.
reset
run 'n\n'
check "no sessions: exit 0" 0 "$rc"
lacks "no sessions: no session prompt" "Terminate the" "$out"
has "no sessions: completes" "Uninstall complete." "$out"

# 2. Live sessions, answer yes: whole process groups terminated, before the
#    service is booted out.
reset
start_session one; p1="$LEADER"; g1="$(grandchild "$p1")"
start_session two; p2="$LEADER"
touch "$H/Library/LaunchAgents/com.cadence.agentd.plist"
WATCH_PID="$p1"
run 'y\nn\n'
check "terminate: exit 0" 0 "$rc"
has "terminate: lists session one" "one (id-one, pid $p1)" "$out"
has "terminate: lists session two" "two (id-two, pid $p2)" "$out"
has "terminate: says stopping does not end them" "Stopping the service does not end them" "$out"
has "terminate: prompt names the pids" "pid(s) " "$out"
has "terminate: confirms" "Sessions terminated." "$out"
check "terminate: leader one dead" dead "$(wait_dead "$p1")"
check "terminate: leader two dead" dead "$(wait_dead "$p2")"
check "terminate: grandchild existed" yes "$([[ -n "$g1" ]] && echo yes || echo no)"
check "terminate: grandchild in group dead" dead "$(wait_dead "$g1")"
has "terminate: sessions ended before bootout" "launchctl bootout gui/$(id -u)/com.cadence.agentd session-dead" "$(cat "$CALLS")"

# 3. Live session, answer no: left running with a hint; service still removed.
reset
start_session three; p3="$LEADER"
touch "$H/Library/LaunchAgents/com.cadence.agentd.plist"
run 'n\nn\n'
check "decline: exit 0" 0 "$rc"
has "decline: warns they keep running" "Leaving the sessions running" "$out"
has "decline: kill hint" "kill -TERM -- -<pid>" "$out"
check "decline: session alive" alive "$(alive "$p3")"
has "decline: service still booted out" "launchctl bootout gui/$(id -u)/com.cadence.agentd" "$(cat "$CALLS")"

# 4. Non-interactive (no stdin): treated as no, never kills.
reset
start_session four; p4="$LEADER"
rc=0
out="$(env HOME="$H" PATH="$STUBS:$PATH" CALLS="$CALLS" bash "$HERE/uninstall.sh" 2>&1 < /dev/null)" || rc=$?
check "non-interactive: exit 0" 0 "$rc"
has "non-interactive: leaves running" "Leaving the sessions running" "$out"
check "non-interactive: session alive" alive "$(alive "$p4")"
kill -KILL -- "-$p3" 2>/dev/null || true
kill -KILL -- "-$p4" 2>/dev/null || true

# 5. A session leader that ignores TERM gets KILL after the grace period.
reset
start_session stubborn ignore-term; p5="$LEADER"
run 'y\nn\n'
check "stubborn leader: exit 0" 0 "$rc"
has "stubborn leader: escalates" "ignored SIGTERM; sending SIGKILL" "$out"
check "stubborn leader: dead" dead "$(wait_dead "$p5")"

# 6. Leader dies on TERM but a grandchild ignores it: the group is polled, so
#    the grandchild still gets KILL.
reset
start_session orphaned child-ignores-term; p6="$LEADER"; g6="$(grandchild "$p6")"
run 'y\nn\n'
check "stubborn grandchild: exit 0" 0 "$rc"
check "stubborn grandchild: existed" yes "$([[ -n "$g6" ]] && echo yes || echo no)"
has "stubborn grandchild: escalates" "group $p6 ignored SIGTERM; sending SIGKILL" "$out"
check "stubborn grandchild: dead" dead "$(wait_dead "$g6")"

# 7. A record naming a non-leader pid (stale record, reused pid) is reported
#    and never signalled; nothing to confirm.
reset
start_session host7; p7="$LEADER"; g7="$(grandchild "$p7")"
rm -f "$SESS/host7.json"
record stale "$g7"
run 'y\nn\n'
check "non-leader: exit 0" 0 "$rc"
has "non-leader: reported" "Not signalling pid(s) $g7" "$out"
lacks "non-leader: no terminate prompt" "Terminate the" "$out"
check "non-leader: process untouched" alive "$(alive "$g7")"
check "non-leader: its leader untouched" alive "$(alive "$p7")"
kill -KILL -- "-$p7" 2>/dev/null || true

# 8. Linux: config via AGENTD_CONFIG, agentd user from the unit, signals via
#    sudo, sessions ended before systemctl stop.
reset
start_session lx; p8="$LEADER"
WATCH_PID="$p8"
run 'y\nn\n' STUB_UNAME=Linux STUB_USER="$ME" AGENTD_CONFIG="$CFG"
check "linux: exit 0" 0 "$rc"
has "linux: lists session" "lx (id-lx, pid $p8)" "$out"
c="$(cat "$CALLS")"
has "linux: reads session files via sudo" "sudo find $SESS -maxdepth 1 -type f -name *.json" "$c"
has "linux: agentd user from the unit" "systemctl show agentd -p User --value" "$c"
has "linux: group TERM via sudo" "sudo kill -TERM -- -$p8" "$c"
check "linux: session dead" dead "$(wait_dead "$p8")"
if grep -q 'systemctl stop agentd' <<< "$c"; then
    has "linux: sessions ended before systemctl stop" "systemctl stop agentd session-dead" "$c"
fi

# 9. Linux: session owned by someone other than the unit's User= is skipped.
reset
start_session lx2; p9="$LEADER"
run 'y\nn\n' STUB_UNAME=Linux STUB_USER="agentd-not-$ME" AGENTD_CONFIG="$CFG"
check "linux wrong owner: exit 0" 0 "$rc"
has "linux wrong owner: reported" "Not signalling pid(s) $p9" "$out"
lacks "linux wrong owner: no kill" "sudo kill -TERM" "$(cat "$CALLS")"
check "linux wrong owner: session alive" alive "$(alive "$p9")"
kill -KILL -- "-$p9" 2>/dev/null || true

# 10. Missing config: warns, does not fail the uninstall.
reset
mv "$CFG" "$CFG.off"
run 'n\n'
check "no config: exit 0" 0 "$rc"
has "no config: warns" "Could not check for live agent sessions" "$out"
mv "$CFG.off" "$CFG"

if [[ $fails -eq 0 ]]; then echo "all passed"; else echo "$fails failed"; exit 1; fi
