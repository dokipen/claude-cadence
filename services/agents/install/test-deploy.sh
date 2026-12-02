#!/usr/bin/env bash
# Tests for deploy.sh's --detach path and self-kill guard. launchctl,
# systemd-run, systemctl and ssh are stubbed on PATH, and every path is
# sandboxed under a temp dir, so nothing touches a real agentd.
# Run: bash install/test-deploy.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

fails=0
check() { # desc expected actual
    if [[ "$2" == "$3" ]]; then echo "ok   - $1"; else echo "FAIL - $1: expected [$2] got [$3]"; fails=$((fails + 1)); fi
}
has() { # desc needle haystack
    if [[ "$3" == *"$2"* ]]; then echo "ok   - $1"; else echo "FAIL - $1: [$2] not in output:"; printf '%s\n' "$3" | sed 's/^/      /'; fails=$((fails + 1)); fi
}
lacks() { # desc needle haystack
    if [[ "$3" != *"$2"* ]]; then echo "ok   - $1"; else echo "FAIL - $1: unexpected [$2]"; fails=$((fails + 1)); fi
}

# --- stubs ---
STUBS="$TMP/stubs"
CALLS="$TMP/calls"
mkdir -p "$STUBS"
cat > "$STUBS/launchctl" <<'EOF'
#!/usr/bin/env bash
echo "launchctl $*" >> "$CALLS"
case "$1" in
    print) [[ -n "${STUB_PRINT:-}" ]] || exit 113; printf '%s\n' "$STUB_PRINT" ;;
    bootstrap) cp "$3" "$CALLS.plist" ;;
esac
exit 0
EOF
cat > "$STUBS/systemd-run" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "systemd-run" "$@" >> "$CALLS"
EOF
cat > "$STUBS/systemctl" <<'EOF'
#!/usr/bin/env bash
echo "systemctl $*" >> "$CALLS"
printf '%s' "${STUB_ACTIVE_UNITS:-}"
EOF
cat > "$STUBS/ssh" <<'EOF'
#!/usr/bin/env bash
echo "ssh $*" >> "$CALLS"
exit 255
EOF
chmod +x "$STUBS"/*

CALLER="11111111-2222-3333-4444-555555555555"
SB="$TMP/sandbox"
mkdir -p "$SB/config" "$SB/sessions"
printf 'root_dir: "%s"\nsession:\n  dir: "%s"\n' "$SB/root" "$SB/sessions" > "$SB/config/config.yaml"

reset() { rm -f "$CALLS" "$CALLS.plist" "$SB/sessions"/*.json; rm -rf "$SB/logs"; }
live_caller() { printf '{"id":"%s","name":"lead-722","state":2,"agent_pid":%s}' "$CALLER" "$$" > "$SB/sessions/caller.json"; }

# run <env assignments...> -- <deploy args...>; sets rc and out
run() {
    local -a envs=()
    while [[ "$1" != "--" ]]; do envs+=("$1"); shift; done
    shift
    rc=0
    out="$(env -u AGENTD_SESSION_ID -u AGENTD_DEPLOY_CALLER_SESSION -u HUB_AGENT_TOKEN \
        PATH="$STUBS:$PATH" CALLS="$CALLS" \
        AGENTD_LABEL=com.cadence.agentd-test AGENTD_DEPLOY_LABEL=com.cadence.agentd-deploy-test \
        AGENTD_BIN_DIR="$SB/bin" AGENTD_CONFIG_DIR="$SB/config" AGENTD_ROOT_DIR="$SB/root" \
        AGENTD_PLIST_DIR="$SB/plists" AGENTD_DEPLOY_LOG_DIR="$SB/logs" \
        ${envs[@]+"${envs[@]}"} bash "$HERE/deploy.sh" --name test "$@" 2>&1)" || rc=$?
}
calls() { cat "$CALLS" 2>/dev/null || true; }

# 1. Inside a session without --detach: refuse before doing anything.
reset
run AGENTD_SESSION_ID="$CALLER" -- --force
check "in-session foreground deploy refused" 1 "$rc"
has "refusal explains --detach" "--detach" "$out"
has "refusal names the session" "$CALLER" "$out"
check "refusal runs no commands" "" "$(calls)"

# 2. --detach on macOS: one-shot launchd job, no KeepAlive, never submit.
reset
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_OS=Darwin -- --detach
check "detach (darwin) exit" 0 "$rc"
has "prints log path" "DEPLOY_LOG=$SB/logs/deploy-" "$out"
log="$(printf '%s\n' "$out" | sed -n 's/^DEPLOY_LOG=//p')"
check "log file created" "yes" "$([[ -f "$log" ]] && echo yes || echo no)"
plist="$(cat "$CALLS.plist" 2>/dev/null || true)"
has "bootstrap called" "launchctl bootstrap gui/" "$(calls)"
lacks "never launchctl submit" "launchctl submit" "$(calls)"
has "plist label" "<string>com.cadence.agentd-deploy-test</string>" "$plist"
has "plist KeepAlive false" "<key>KeepAlive</key>
  <false/>" "$plist"
has "plist LaunchOnlyOnce" "<key>LaunchOnlyOnce</key>" "$plist"
has "plist logs to log path" "<string>$log</string>" "$plist"
has "child runs deploy.sh" "<string>$HERE/deploy.sh</string>" "$plist"
lacks "child not re-detached" "<string>--detach</string>" "$plist"
lacks "child has no --force when not given" "<string>--force</string>" "$plist"
has "caller session forwarded" "<key>AGENTD_DEPLOY_CALLER_SESSION</key>
    <string>$CALLER</string>" "$plist"
lacks "AGENTD_SESSION_ID not forwarded" "<key>AGENTD_SESSION_ID</key>" "$plist"
has "sandbox overrides forwarded" "<key>AGENTD_BIN_DIR</key>" "$plist"
check "plist file removed after bootstrap" "no" "$([[ -f "$SB/logs/com.cadence.agentd-deploy-test.plist" ]] && echo yes || echo no)"

# 3. --detach, caller's session live, no --force: refuse in the caller.
reset; live_caller
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_OS=Darwin -- --detach
check "detach with live sessions and no --force refused" 1 "$rc"
has "caller marked in listing" "($CALLER, pid $$)  <-- caller" "$out"
lacks "nothing launched" "bootstrap" "$(calls)"

# 4. Same with --force: proceeds and warns the caller will die.
reset; live_caller
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_OS=Darwin -- --detach --force
check "detach --force exit" 0 "$rc"
has "--force listing marks caller" "<-- caller" "$out"
has "warns caller session will die" "calling session $CALLER: it will die" "$out"
has "child gets --force" "<string>--force</string>" "$(cat "$CALLS.plist")"

# 5. A previous detached deploy still running: refuse.
reset
run AGENTD_DEPLOY_OS=Darwin STUB_PRINT="	pid = 4242" -- --detach
check "running detached deploy refused" 1 "$rc"
has "explains still running" "still running" "$out"
lacks "no second bootstrap" "bootstrap" "$(calls)"

# 6. A finished previous job is booted out, then replaced.
reset
run AGENTD_DEPLOY_OS=Darwin STUB_PRINT="	state = not running" -- --detach
check "finished job replaced" 0 "$rc"
has "old job booted out" "launchctl bootout gui/$(id -u)/com.cadence.agentd-deploy-test" "$(calls)"

# 7. Linux: transient systemd user unit, collected, logging to file.
reset
run AGENTD_SESSION_ID="$CALLER" AGENTD_DEPLOY_OS=Linux -- --detach
check "detach (linux) exit" 0 "$rc"
c="$(calls)"
log="$(printf '%s\n' "$out" | sed -n 's/^DEPLOY_LOG=//p')"
has "systemd-run --user" "--user" "$c"
has "systemd-run --collect" "--collect" "$c"
has "unit name" "--unit=com.cadence.agentd-deploy-test-" "$c"
has "stdout to log" "--property=StandardOutput=append:$log" "$c"
has "caller env" "--setenv=AGENTD_DEPLOY_CALLER_SESSION=$CALLER" "$c"
lacks "no session id env" "--setenv=AGENTD_SESSION_ID" "$c"
lacks "child not re-detached" "--detach" "$(printf '%s\n' "$c" | grep -v '^systemctl')"

# 8. Linux: refuse while a previous unit is active.
reset
run AGENTD_DEPLOY_OS=Linux STUB_ACTIVE_UNITS="com.cadence.agentd-deploy-test-1.service loaded active running" -- --detach
check "linux running deploy refused" 1 "$rc"
lacks "no second systemd-run" "systemd-run" "$(calls)"

# 9. Unsupported OS.
reset
run AGENTD_DEPLOY_OS=Plan9 -- --detach
check "unsupported OS refused" 1 "$rc"

if [[ $fails -eq 0 ]]; then echo "all passed"; else echo "$fails failed"; exit 1; fi
