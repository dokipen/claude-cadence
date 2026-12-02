#!/usr/bin/env bash
# Tests for uninstall.sh's live-session handling (#701): since stopping the
# service no longer ends sessions, uninstall lists them and asks whether to
# terminate them. Real throwaway process groups stand in for sessions; uname,
# launchctl, systemctl and sudo are stubbed on PATH (a canary checks this first)
# so nothing touches a real agentd, binary or data directory.
# Run: bash install/test-uninstall.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TMP="$(mktemp -d)"
PIDS=()
cleanup() {
    local p
    for p in ${PIDS[@]+"${PIDS[@]}"}; do kill -KILL -- "-$p" 2>/dev/null || true; done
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
alive() { if kill -0 "$1" 2>/dev/null; then echo alive; else echo dead; fi; }

command -v perl >/dev/null 2>&1 || { echo "SKIP - perl needed to create sessions"; exit 0; }

# --- stubs ---
STUBS="$TMP/stubs"
CALLS="$TMP/calls"
mkdir -p "$STUBS"
cat > "$STUBS/uname" <<'EOF'
#!/usr/bin/env bash
echo Darwin
EOF
for c in launchctl systemctl sudo; do
    # shellcheck disable=SC2016  # $* and $CALLS expand in the stub, not here
    printf '#!/usr/bin/env bash\necho "%s $*" >> "$CALLS"\n' "$c" > "$STUBS/$c"
done
chmod +x "$STUBS"/*
for c in uname launchctl systemctl sudo; do
    resolved="$(PATH="$STUBS:$PATH" command -v "$c")"
    if [[ "$resolved" != "$STUBS/$c" ]]; then
        echo "ABORT - stub for $c not first on PATH ($resolved)"; exit 1
    fi
done
echo "ok   - canary: all stubs resolve first"

H="$TMP/home"
SESS="$TMP/sessions"
mkdir -p "$H/.config/agentd" "$SESS"
printf 'root_dir: "%s"\nsession:\n  dir: "%s"\n' "$TMP/root" "$SESS" > "$H/.config/agentd/config.yaml"

# start_session <name> [ignore-term] — a new session + process group, like a
# creack/pty child: leader sh with a background grandchild. Prints the leader pid.
start_session() {
    local name="$1" trap_cmd=""
    [[ "${2:-}" == "ignore-term" ]] && trap_cmd="trap '' TERM;"
    perl -MPOSIX -e 'POSIX::setsid() or die; exec @ARGV' sh -c "$trap_cmd sleep 120 & wait" \
        > /dev/null 2>&1 < /dev/null &
    local pid=$!
    PIDS+=("$pid")
    printf '{"id":"id-%s","name":"%s","state":2,"agent_pid":%s}' "$name" "$name" "$pid" > "$SESS/$name.json"
    printf '%s' "$pid"
}
grandchild() { pgrep -g "$1" sleep 2>/dev/null | head -1 || true; }
reset() { rm -f "$CALLS" "$SESS"/*.json; }

# run <stdin> — sets rc and out
run() {
    rc=0
    out="$(printf '%b' "$1" | env HOME="$H" PATH="$STUBS:$PATH" CALLS="$CALLS" \
        bash "$HERE/uninstall.sh" 2>&1)" || rc=$?
}

# 1. No live sessions: no prompt about sessions, uninstall completes.
reset
run 'n\n'
check "no sessions: exit 0" 0 "$rc"
lacks "no sessions: no session prompt" "Terminate these sessions" "$out"
has "no sessions: completes" "Uninstall complete." "$out"

# 2. Live sessions, answer yes: whole process groups terminated.
reset
p1="$(start_session one)"; p2="$(start_session two)"
sleep 0.5
g1="$(grandchild "$p1")"
run 'y\nn\n'
check "terminate: exit 0" 0 "$rc"
has "terminate: lists session one" "one (id-one, pid $p1)" "$out"
has "terminate: lists session two" "two (id-two, pid $p2)" "$out"
has "terminate: says stopping does not end them" "Stopping the service does not end them" "$out"
has "terminate: confirms" "Sessions terminated." "$out"
sleep 0.3
check "terminate: leader one dead" dead "$(alive "$p1")"
check "terminate: leader two dead" dead "$(alive "$p2")"
check "terminate: grandchild in group dead" dead "$(alive "${g1:-0}")"
has "terminate: service still removed after" "Uninstall complete." "$out"

# 3. Live session, answer no: left running with a hint.
reset
p3="$(start_session three)"
sleep 0.3
run 'n\nn\n'
check "decline: exit 0" 0 "$rc"
has "decline: warns they keep running" "Leaving the sessions running" "$out"
has "decline: kill hint" "kill -TERM -- -<pid>" "$out"
check "decline: session alive" alive "$(alive "$p3")"

# 4. Non-interactive (no stdin): treated as no, never kills.
reset
p4="$(start_session four)"
sleep 0.3
rc=0
out="$(env HOME="$H" PATH="$STUBS:$PATH" CALLS="$CALLS" bash "$HERE/uninstall.sh" 2>&1 < /dev/null)" || rc=$?
check "non-interactive: exit 0" 0 "$rc"
has "non-interactive: leaves running" "Leaving the sessions running" "$out"
check "non-interactive: session alive" alive "$(alive "$p4")"
kill -KILL -- "-$p3" "-$p4" 2>/dev/null || true

# 5. A session leader that ignores TERM gets KILL after the grace period.
reset
p5="$(start_session stubborn ignore-term)"
sleep 0.3
run 'y\nn\n'
check "stubborn: exit 0" 0 "$rc"
has "stubborn: escalates" "ignored SIGTERM; sending SIGKILL" "$out"
sleep 0.3
check "stubborn: leader dead" dead "$(alive "$p5")"

# 6. Missing config: warns, does not fail the uninstall.
reset
mv "$H/.config/agentd/config.yaml" "$H/.config/agentd/config.yaml.off"
run 'n\n'
check "no config: exit 0" 0 "$rc"
has "no config: warns" "Could not check for live agent sessions" "$out"
mv "$H/.config/agentd/config.yaml.off" "$H/.config/agentd/config.yaml"

if [[ $fails -eq 0 ]]; then echo "all passed"; else echo "$fails failed"; exit 1; fi
