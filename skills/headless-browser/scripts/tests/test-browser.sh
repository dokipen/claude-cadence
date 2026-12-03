#!/usr/bin/env bash
# Tests for browser.sh and mcp-server.sh. Chromium is a fake stub that writes
# DevToolsActivePort and sleeps; the session owner is a `sleep` pid. No real
# browser, no network.
# Run: bash skills/headless-browser/scripts/tests/test-browser.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPTS="$(cd "$HERE/.." && pwd)"
BROWSER="$SCRIPTS/browser.sh"
MCP="$SCRIPTS/mcp-server.sh"
TMP="$(mktemp -d)"
ROOT="$TMP/state"
PIDS=()

cleanup() {
    local f p
    for f in "$ROOT"/*/pid "$ROOT"/*/watchdog.pid; do
        [[ -f "$f" ]] && kill "$(cat "$f")" 2>/dev/null || true
    done
    for p in "${PIDS[@]+"${PIDS[@]}"}"; do kill "$p" 2>/dev/null || true; wait "$p" 2>/dev/null || true; done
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
exists() { if [[ -e "$1" ]]; then echo yes; else echo no; fi; }
alive() { if kill -0 "$1" 2>/dev/null; then echo yes; else echo no; fi; }
# wait_for COND-CMD...: poll up to ~8s.
wait_for() { local i; for ((i = 0; i < 80; i++)); do "$@" && return 0; sleep 0.1; done; return 1; }
gone() { ! kill -0 "$1" 2>/dev/null; }
absent() { [[ ! -e "$1" ]]; }

# --- stubs ---
STUBS="$TMP/stubs"
mkdir -p "$STUBS" "$ROOT"
# Fake Chromium: records argv, writes DevToolsActivePort, then sleeps. It stays
# a bash process (instead of exec sleep) so its command line keeps
# --user-data-dir, which browser.sh checks before killing.
cat > "$STUBS/chromium" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$@" > "$STUB_ARGV.$$"
echo launch >> "$STUB_LAUNCHES"
udd=""
for a in "$@"; do case "$a" in --user-data-dir=*) udd="${a#--user-data-dir=}" ;; esac; done
[[ -n "${STUB_EXIT:-}" ]] && { echo "fake chromium: boom (sandbox setup failed)" >&2; exit 1; }
[[ -n "${STUB_DELAY:-}" ]] && sleep "$STUB_DELAY"
printf '%s\n/devtools/browser/x\n' "${STUB_PORT:-45678}" > "$udd/DevToolsActivePort"
sleep 300 & child=$!
trap 'kill $child 2>/dev/null; exit 0' TERM INT
wait $child
EOF
cat > "$STUBS/mcp" <<'EOF'
#!/usr/bin/env bash
echo "MCP ARGS: $*"
EOF
chmod +x "$STUBS/chromium" "$STUBS/mcp"

# Canary: the browser stub is what browser.sh will run.
[[ -x "$STUBS/chromium" ]] || { echo "ABORT - chromium stub missing"; exit 1; }
hash -r
resolved="$(PATH="$STUBS:$PATH" command -v chromium)"
[[ "$resolved" == "$STUBS/chromium" ]] || { echo "ABORT - chromium stub not first on PATH ($resolved)"; exit 1; }
echo "ok   - canary: stubs resolve first"

export HB_STATE_ROOT="$ROOT" HB_CHROMIUM="$STUBS/chromium" HB_START_TIMEOUT=5 HB_WATCHDOG_INTERVAL=1
export STUB_ARGV="$TMP/argv" STUB_LAUNCHES="$TMP/launches"
unset AGENTD_SESSION_ID HB_SESSION HB_NO_SANDBOX HB_MCP_BIN 2>/dev/null || true

new_owner() { sleep 300 & OWNER=$!; PIDS+=("$OWNER"); }
argv_of() { cat "$STUB_ARGV.$1"; }

# 1. start: flags, state files, status.
new_owner; O1=$OWNER
rc=0; out="$(HB_SESSION=s1 HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "start exits 0" 0 "$rc"
has "summary port" "port=45678" "$out"
has "summary cdp" "cdp=http://127.0.0.1:45678" "$out"
has "summary profile" "profile=$ROOT/s1/profile" "$out"
P1="$(cat "$ROOT/s1/pid")"
argv="$(argv_of "$P1")"
has "argv loopback address" "--remote-debugging-address=127.0.0.1" "$argv"
has "argv port 0" "--remote-debugging-port=0" "$argv"
has "argv headless=new" "--headless=new" "$argv"
has "argv per-session profile" "--user-data-dir=$ROOT/s1/profile" "$argv"
lacks "argv no --no-sandbox by default" "--no-sandbox" "$argv"
for f in pid port owner watchdog.pid chromium.log; do
    check "state file $f" yes "$(exists "$ROOT/s1/$f")"
done
check "port file" 45678 "$(cat "$ROOT/s1/port")"
check "owner file" "$O1" "$(cat "$ROOT/s1/owner")"
check "chromium alive" yes "$(alive "$P1")"
rc=0; HB_SESSION=s1 bash "$BROWSER" status > /dev/null || rc=$?
check "status 0 when running" 0 "$rc"
json="$(HB_SESSION=s1 bash "$BROWSER" status --json)"
has "status --json" '"port":45678' "$(printf '%s' "$json" | tr -d ' \n')"

# 2. start again reuses the browser.
: > "$STUB_LAUNCHES"
out2="$(HB_SESSION=s1 HB_OWNER_PID=$O1 bash "$BROWSER" start)"
check "second start: no new launch" 0 "$(wc -l < "$STUB_LAUNCHES" | tr -d ' ')"
check "second start: same pid" "$P1" "$(cat "$ROOT/s1/pid")"
has "second start prints summary" "pid=$P1" "$out2"

# 3. Two sessions get separate dirs.
HB_SESSION=s2 HB_OWNER_PID=$O1 bash "$BROWSER" start > /dev/null
P2="$(cat "$ROOT/s2/pid")"
has "s2 profile separate" "--user-data-dir=$ROOT/s2/profile" "$(argv_of "$P2")"
check "s2 distinct pid" yes "$([[ "$P1" != "$P2" ]] && echo yes || echo no)"

# 4. takeover.
out="$(HB_SESSION=s1 HB_SSH_HOST=bootsy bash "$BROWSER" takeover --reason "log in to the test site")"
has "takeover NEEDS HUMAN" "NEEDS HUMAN: log in to the test site" "$out"
has "takeover ssh tunnel" "ssh -N -L 9333:127.0.0.1:45678 bootsy" "$out"
has "takeover inspect" "chrome://inspect/#devices" "$out"
lacks "takeover never 0.0.0.0" "0.0.0.0" "$out"
out="$(HB_SESSION=s1 HB_SSH_HOST=bootsy HB_LOCAL_PORT=9444 bash "$BROWSER" takeover)"
has "takeover default reason" "NEEDS HUMAN: a step in the browser needs a human" "$out"
has "takeover HB_LOCAL_PORT" "ssh -N -L 9444:127.0.0.1:45678" "$out"

# 5. stop kills and removes; status then exits 1; stop again is a no-op.
WD1="$(cat "$ROOT/s1/watchdog.pid")"
HB_SESSION=s1 bash "$BROWSER" stop > /dev/null
wait_for gone "$P1" || true
check "stop killed chromium" no "$(alive "$P1")"
wait_for gone "$WD1" || true
check "stop killed watchdog" no "$(alive "$WD1")"
check "stop removed dir" no "$(exists "$ROOT/s1")"
rc=0; out="$(HB_SESSION=s1 bash "$BROWSER" status)" || rc=$?
check "status 1 after stop" 1 "$rc"
check "status says not running" "not running" "$out"
rc=0; HB_SESSION=s1 bash "$BROWSER" stop > /dev/null || rc=$?
check "stop with nothing running exits 0" 0 "$rc"
takeover_rc=0; HB_SESSION=s1 bash "$BROWSER" takeover > /dev/null 2>&1 || takeover_rc=$?
check "takeover needs a live browser" 1 "$takeover_rc"
HB_SESSION=s2 bash "$BROWSER" stop > /dev/null

# 6. Session name validation.
rc=0; out="$(HB_SESSION=../x HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "invalid session fails" 1 "$rc"
has "invalid session message" "invalid session name" "$out"
rc=0; out="$(HB_SESSION=.. HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "session '..' fails" 1 "$rc"
rc=0; out="$(HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "missing session fails" 1 "$rc"
has "missing session message" "no session" "$out"
rc=0; out="$(AGENTD_SESSION_ID=fromenv HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "AGENTD_SESSION_ID used" 0 "$rc"
has "AGENTD_SESSION_ID dir" "profile=$ROOT/fromenv/profile" "$out"
AGENTD_SESSION_ID=fromenv bash "$BROWSER" stop > /dev/null
rc=0; out="$(HB_SESSION=deadowner HB_OWNER_PID=999999 bash "$BROWSER" start 2>&1)" || rc=$?
check "dead owner fails" 1 "$rc"

# 7. No Chromium anywhere: fails and points at install-host.sh.
mkdir -p "$TMP/empty-bin" "$TMP/empty-pw"
rc=0; out="$(env -u HB_CHROMIUM PATH="$TMP/empty-bin" PLAYWRIGHT_BROWSERS_PATH="$TMP/empty-pw" \
    HB_SESSION=nochrome HB_OWNER_PID=$O1 "$BASH" "$BROWSER" start 2>&1)" || rc=$?
check "no chromium fails" 1 "$rc"
has "no chromium points at install-host.sh" "sudo bash $SCRIPTS/install-host.sh" "$out"
check "no chromium leaves no dir" no "$(exists "$ROOT/nochrome")"

# 7b. Playwright layout is found, newest revision first.
for rev in 1100 1200; do
    mkdir -p "$TMP/pw/chromium-$rev/chrome-linux64"
    cp "$STUBS/chromium" "$TMP/pw/chromium-$rev/chrome-linux64/chrome"
done
env -u HB_CHROMIUM PLAYWRIGHT_BROWSERS_PATH="$TMP/pw" HB_SESSION=pw HB_OWNER_PID=$O1 bash "$BROWSER" start > /dev/null
check "newest playwright chromium used" "$TMP/pw/chromium-1200/chrome-linux64/chrome" \
    "$(ps -o command= -p "$(cat "$ROOT/pw/pid")" | awk '{print $2}')"
HB_SESSION=pw bash "$BROWSER" stop > /dev/null

# 8. Chromium that exits at once: fails with the log tail and the sandbox hint.
rc=0; out="$(STUB_EXIT=1 HB_SESSION=crash HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "crashing chromium fails" 1 "$rc"
has "crash shows log tail" "fake chromium: boom" "$out"
has "crash mentions HB_NO_SANDBOX" "HB_NO_SANDBOX=1" "$out"
check "crash leaves no dir" no "$(exists "$ROOT/crash")"

# 8b. HB_NO_SANDBOX=1 adds --no-sandbox.
HB_NO_SANDBOX=1 HB_SESSION=nosb HB_OWNER_PID=$O1 bash "$BROWSER" start > /dev/null
has "HB_NO_SANDBOX adds flag" "--no-sandbox" "$(argv_of "$(cat "$ROOT/nosb/pid")")"
HB_SESSION=nosb bash "$BROWSER" stop > /dev/null

# 9. Watchdog: owner exits -> Chromium killed, dir removed.
new_owner; OW=$OWNER
HB_SESSION=wd HB_OWNER_PID=$OW bash "$BROWSER" start > /dev/null
PW="$(cat "$ROOT/wd/pid")"
kill "$OW"; wait "$OW" 2>/dev/null || true
wait_for gone "$PW" || true
check "watchdog killed chromium" no "$(alive "$PW")"
wait_for absent "$ROOT/wd" || true
check "watchdog removed dir" no "$(exists "$ROOT/wd")"

# 10. sweep: removes the dead-owner session, keeps the live one.
new_owner; OD=$OWNER
new_owner; OL=$OWNER
HB_WATCHDOG_INTERVAL=300 HB_SESSION=dead HB_OWNER_PID=$OD bash "$BROWSER" start > /dev/null
HB_WATCHDOG_INTERVAL=300 HB_SESSION=live HB_OWNER_PID=$OL bash "$BROWSER" start > /dev/null
PD="$(cat "$ROOT/dead/pid")"; PL="$(cat "$ROOT/live/pid")"
kill "$OD"; wait "$OD" 2>/dev/null || true
mkdir -p "$ROOT/noowner" "$ROOT/young"
touch -t 202001010000 "$ROOT/noowner"   # older than the 60s grace
out="$(bash "$BROWSER" sweep)"
has "sweep reports dead session" "removed dead" "$out"
has "sweep reports old ownerless dir" "removed noowner" "$out"
lacks "sweep keeps young ownerless dir" "removed young" "$out"
check "young ownerless dir kept" yes "$(exists "$ROOT/young")"
rm -rf "$ROOT/young"
lacks "sweep keeps live session" "removed live" "$out"
wait_for gone "$PD" || true
check "sweep killed dead-owner chromium" no "$(alive "$PD")"
check "sweep removed dead dir" no "$(exists "$ROOT/dead")"
check "sweep kept live chromium" yes "$(alive "$PL")"
check "sweep kept live dir" yes "$(exists "$ROOT/live")"
HB_SESSION=live bash "$BROWSER" stop > /dev/null

# 10b. Sweep during a slow start: the owner file is written before Chromium
# launches, so sweep leaves a starting browser alone.
new_owner; OS=$OWNER
STUB_DELAY=2 HB_SESSION=slow HB_OWNER_PID=$OS bash "$BROWSER" start > /dev/null 2>&1 &
SLOWSTART=$!
wait_for test -f "$ROOT/slow/pid" || true
check "owner written while starting" "$OS" "$(cat "$ROOT/slow/owner" 2>/dev/null)"
check "port not yet known" no "$(exists "$ROOT/slow/port")"
out="$(bash "$BROWSER" sweep)"
lacks "sweep skips a starting browser" "removed slow" "$out"
rc=0; wait "$SLOWSTART" || rc=$?
check "slow start completes" 0 "$rc"
check "slow start live" yes "$(exists "$ROOT/slow/port")"
HB_SESSION=slow bash "$BROWSER" stop > /dev/null

# 11. stop never kills an unrelated process named in the pid file.
sleep 300 & UNREL=$!; PIDS+=("$UNREL")
mkdir -p "$ROOT/imposter/profile"
echo "$UNREL" > "$ROOT/imposter/pid"; echo 45678 > "$ROOT/imposter/port"
echo "$UNREL" > "$ROOT/imposter/watchdog.pid"
rc=0; HB_SESSION=imposter bash "$BROWSER" status > /dev/null || rc=$?
check "imposter is not live" 1 "$rc"
HB_SESSION=imposter bash "$BROWSER" stop > /dev/null
sleep 0.3
check "unrelated pid survives stop" yes "$(alive "$UNREL")"
check "imposter dir removed" no "$(exists "$ROOT/imposter")"

# 12. mcp-server.sh: starts the browser, execs the MCP with the CDP endpoint,
# and only the MCP's output reaches stdout.
new_owner; OM=$OWNER
out="$(HB_MCP_BIN="$STUBS/mcp" HB_SESSION=mcp HB_OWNER_PID=$OM bash "$MCP" --extra 2> "$TMP/mcp.err")"
check "mcp stdout is only the MCP output" "MCP ARGS: --cdp-endpoint http://127.0.0.1:45678 --extra" "$out"
has "mcp logs went to stderr" "port=45678" "$(cat "$TMP/mcp.err")"
check "mcp started the browser" yes "$(exists "$ROOT/mcp/pid")"
HB_SESSION=mcp bash "$BROWSER" stop > /dev/null

check "no state dirs left" "" "$(ls "$ROOT")"

echo
if ((fails)); then echo "$fails test(s) failed"; exit 1; fi
echo "all tests passed"
