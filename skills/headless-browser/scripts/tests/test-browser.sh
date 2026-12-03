#!/usr/bin/env bash
# Tests for browser.sh and mcp-server.sh. Chromium is a fake stub that writes
# DevToolsActivePort and sleeps; the session owner is a `sleep` pid; ss and
# curl are PATH stubs. No real browser, no network.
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
    if [[ -f "$TMP/launches" ]]; then
        while read -r p; do kill "$p" 2>/dev/null || true; done < "$TMP/launches"
    fi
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
# GNU first: GNU `stat -f` succeeds (it prints filesystem info), BSD `stat -c` fails.
mode() { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }
exists() { if [[ -e "$1" || -L "$1" ]]; then echo yes; else echo no; fi; }
alive() { if kill -0 "$1" 2>/dev/null; then echo yes; else echo no; fi; }
# wait_for COND-CMD...: poll up to ~8s.
wait_for() { local i; for ((i = 0; i < 80; i++)); do "$@" && return 0; sleep 0.1; done; return 1; }
gone() { ! kill -0 "$1" 2>/dev/null; }
absent() { [[ ! -e "$1" ]]; }
# ts_ago SECONDS: a touch -t timestamp SECONDS ago (BSD date -r, else GNU -d).
ts_ago() {
    local t=$(( $(date +%s) - $1 ))
    date -r "$t" +%Y%m%d%H%M.%S 2>/dev/null || date -d "@$t" +%Y%m%d%H%M.%S
}
last_launch() { tail -n 1 "$STUB_LAUNCHES"; }

# --- stubs ---
STUBS="$TMP/stubs"
mkdir -p "$STUBS" "$ROOT"
# Fake Chromium: records argv and env, writes DevToolsActivePort, then sleeps.
# It stays a bash process (instead of exec sleep) so its command line keeps
# --user-data-dir, which browser.sh checks before killing.
#   STUB_EXIT=sandbox|plain  exit at once with a sandbox / generic error
#   STUB_RELEASE=FILE        wait for FILE before writing DevToolsActivePort
#   STUB_NO_PORT=1           never write DevToolsActivePort
cat > "$STUBS/chromium" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$@" > "$STUB_ARGV.$$"
printf 'HOME=%s\nXDG_CONFIG_HOME=%s\nXDG_CACHE_HOME=%s\n' "$HOME" "${XDG_CONFIG_HOME:-}" "${XDG_CACHE_HOME:-}" > "$STUB_ARGV.$$.env"
echo "$$" >> "$STUB_LAUNCHES"
udd=""
for a in "$@"; do case "$a" in --user-data-dir=*) udd="${a#--user-data-dir=}" ;; esac; done
case "${STUB_EXIT:-}" in
    sandbox) echo "FATAL:zygote_host_impl_linux.cc(128)] No usable sandbox! Update your kernel" >&2; exit 1 ;;
    plain) echo "fake chromium: boom (bad flag)" >&2; exit 1 ;;
esac
if [[ -n "${STUB_RELEASE:-}" ]]; then
    for ((i = 0; i < 300; i++)); do [[ -e "$STUB_RELEASE" ]] && break; sleep 0.1; done
fi
[[ -n "${STUB_NO_PORT:-}" ]] || printf '%s\n/devtools/browser/x\n' "${STUB_PORT:-45678}" > "$udd/DevToolsActivePort"
sleep 300 & child=$!
trap 'kill $child 2>/dev/null; exit 0' TERM INT
wait $child
EOF
# ss -ltnp: header plus STUB_SS_LINE (default: a loopback listener).
cat > "$STUBS/ss" <<'EOF'
#!/usr/bin/env bash
echo "State Recv-Q Send-Q Local Address:Port Peer Address:Port Process"
echo "${STUB_SS_LINE:-LISTEN 0 10 127.0.0.1:45678 *:* users:((\"chrome\",pid=1,fd=3))}"
EOF
# curl: prints STUB_CURL_JSON, or fails like a refused connection.
cat > "$STUBS/curl" <<'EOF'
#!/usr/bin/env bash
[[ -n "${STUB_CURL_JSON:-}" ]] || exit 7
printf '%s' "$STUB_CURL_JSON"
EOF
cat > "$STUBS/mcp" <<'EOF'
#!/usr/bin/env bash
echo "MCP ARGS: $*"
EOF
chmod +x "$STUBS"/*

# Canary: the stubs are what browser.sh will run.
export PATH="$STUBS:$PATH"
hash -r
for c in chromium ss curl; do
    resolved="$(command -v "$c")"
    if [[ "$resolved" != "$STUBS/$c" ]]; then echo "ABORT - stub for $c not first on PATH ($resolved)"; exit 1; fi
done
echo "ok   - canary: stubs resolve first"

export HB_STATE_ROOT="$ROOT" HB_CHROMIUM="$STUBS/chromium" HB_START_TIMEOUT=5 HB_WATCHDOG_INTERVAL=1
export HB_FORCE_SS_CHECK=1
export STUB_ARGV="$TMP/argv" STUB_LAUNCHES="$TMP/launches"
: > "$STUB_LAUNCHES"
unset AGENTD_SESSION_ID HB_SESSION HB_NO_SANDBOX HB_MCP_BIN HB_OWNER_PID HB_SSH_HOST HB_LOCAL_PORT 2>/dev/null || true

new_owner() { sleep 300 & OWNER=$!; PIDS+=("$OWNER"); }
argv_of() { cat "$STUB_ARGV.$1"; }

# 1. start: flags, env, state files, status.
new_owner; O1=$OWNER
rc=0; out="$(HB_SESSION=s1 HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "start exits 0" 0 "$rc"
has "summary port" "port=45678" "$out"
has "summary cdp" "cdp=http://127.0.0.1:45678" "$out"
has "summary profile" "profile=$ROOT/s1/profile" "$out"
check "state root marker created" yes "$(exists "$ROOT/.hb-root")"
P1="$(cat "$ROOT/s1/pid")"
argv="$(argv_of "$P1")"
has "argv loopback address" "--remote-debugging-address=127.0.0.1" "$argv"
has "argv port 0" "--remote-debugging-port=0" "$argv"
has "argv headless=new" "--headless=new" "$argv"
has "argv per-session profile" "--user-data-dir=$ROOT/s1/profile" "$argv"
has "argv no crash reporter" "--disable-crash-reporter" "$argv"
lacks "argv no --no-sandbox by default" "--no-sandbox" "$argv"
env_out="$(cat "$STUB_ARGV.$P1.env")"
has "HOME is per-session" "HOME=$ROOT/s1/home" "$env_out"
has "XDG_CONFIG_HOME per-session" "XDG_CONFIG_HOME=$ROOT/s1/home/.config" "$env_out"
has "XDG_CACHE_HOME per-session" "XDG_CACHE_HOME=$ROOT/s1/home/.cache" "$env_out"
check "session dir mode 700" 700 "$(mode "$ROOT/s1")"
check "home dir mode 700" 700 "$(mode "$ROOT/s1/home")"
for f in pid port owner watchdog.pid chromium.log; do
    check "state file $f" yes "$(exists "$ROOT/s1/$f")"
done
check "port file" 45678 "$(cat "$ROOT/s1/port")"
check "owner file" "$O1" "$(cat "$ROOT/s1/owner")"
check "chromium alive" yes "$(alive "$P1")"
rc=0; HB_SESSION=s1 bash "$BROWSER" status > /dev/null || rc=$?
check "status 0 when running" 0 "$rc"
json="$(HB_SESSION=s1 bash "$BROWSER" status --json)"
check "status --json port" 45678 "$(printf '%s' "$json" | jq -r .port)"

# 2. start again reuses the browser; start --json.
: > "$STUB_LAUNCHES"
out2="$(HB_SESSION=s1 HB_OWNER_PID=$O1 bash "$BROWSER" start)"
check "second start: no new launch" 0 "$(wc -l < "$STUB_LAUNCHES" | tr -d ' ')"
check "second start: same pid" "$P1" "$(cat "$ROOT/s1/pid")"
has "second start prints summary" "pid=$P1" "$out2"
json="$(HB_SESSION=s1 HB_OWNER_PID=$O1 bash "$BROWSER" start --json)"
check "start --json pid" "$P1" "$(printf '%s' "$json" | jq -r .pid)"
check "start --json cdp" "http://127.0.0.1:45678" "$(printf '%s' "$json" | jq -r .cdp)"
check "start --json session" s1 "$(printf '%s' "$json" | jq -r .session)"

# 3. Two sessions get separate dirs.
HB_SESSION=s2 HB_OWNER_PID=$O1 bash "$BROWSER" start > /dev/null
P2="$(cat "$ROOT/s2/pid")"
has "s2 profile separate" "--user-data-dir=$ROOT/s2/profile" "$(argv_of "$P2")"
check "s2 distinct pid" yes "$([[ "$P1" != "$P2" ]] && echo yes || echo no)"

# 4. takeover.
out="$(HB_SESSION=s1 HB_SSH_HOST=bootsy bash "$BROWSER" takeover --reason "click Authorize on the test IdP")"
has "takeover NEEDS HUMAN" "NEEDS HUMAN: click Authorize on the test IdP" "$out"
has "takeover ssh tunnel" "ssh -N -L 127.0.0.1:9333:127.0.0.1:45678 -- bootsy" "$out"
has "takeover inspect" "chrome://inspect/#devices" "$out"
has "takeover step 5" "5. When done, close the tunnel (Ctrl-C" "$out"
lacks "takeover never 0.0.0.0" "0.0.0.0" "$out"
has "takeover without URL" 'click "inspect" on the page'$'\n' "$out"
out="$(HB_SESSION=s1 HB_SSH_HOST=user@bootsy.lan HB_LOCAL_PORT=9444 bash "$BROWSER" takeover)"
has "takeover default reason" "NEEDS HUMAN: a step in the browser needs a human" "$out"
has "takeover HB_LOCAL_PORT and user@host" "ssh -N -L 127.0.0.1:9444:127.0.0.1:45678 -- user@bootsy.lan" "$out"
out="$(HB_SESSION=s1 HB_SSH_HOST=bootsy bash "$BROWSER" takeover --reason $'log in\x1b[31m now\r\nplease')"
lacks "reason has no ESC" $'\x1b' "$out"
lacks "reason has no CR" $'\r' "$out"
has "reason stripped of control chars" "NEEDS HUMAN: log in[31m nowplease" "$out"
out="$(STUB_CURL_JSON='[{"type":"other","url":"chrome://x"},{"type":"page","url":"https://u:pw@idp.example.com/cb?code=secret#frag"}]' \
    HB_SESSION=s1 HB_SSH_HOST=bootsy bash "$BROWSER" takeover)"
has "takeover URL is scheme://host" 'click "inspect" on the page (https://idp.example.com)'$'\n' "$out"
lacks "takeover URL drops path" "/cb" "$out"
lacks "takeover URL drops query" "secret" "$out"
lacks "takeover URL drops fragment" "frag" "$out"
lacks "takeover URL drops userinfo" "pw@" "$out"
takeover_url() { # json -> takeover output
    STUB_CURL_JSON="$1" HB_SESSION=s1 HB_SSH_HOST=bootsy bash "$BROWSER" takeover
}
out="$(takeover_url '[{"type":"page","url":"HTTP://app.example.com/reset/tok123SECRET"}]')"
has "path token: host only" "(http://app.example.com)" "$out"
lacks "path token dropped" "tok123SECRET" "$out"
out="$(takeover_url '[{"type":"page","url":"data:text/html,<b>dataSECRET</b>"}]')"
has "data: URL is non-http" "on the page (non-http page)" "$out"
lacks "data: payload dropped" "dataSECRET" "$out"
lacks "no doubled parentheses" "((" "$out"
out="$(takeover_url '[{"type":"page","url":"javascript:alert(jsSECRET)"}]')"
has "javascript: URL is non-http" "on the page (non-http page)" "$out"
lacks "javascript: payload dropped" "jsSECRET" "$out"
long="https://$(printf 'a%.0s' $(seq 1 300)).example.com/x"
out="$(takeover_url "[{\"type\":\"page\",\"url\":\"$long\"}]")"
line3="$(grep '^3\.' <<< "$out")"
url3="${line3#*(}"; url3="${url3%)}"
check "takeover URL capped at 200 chars" 200 "${#url3}"
# shellcheck disable=SC2016  # '$(id)' is a literal hostile value
for bad in "-oProxyCommand=x" "bad host" "host;rm" '$(id)'; do
    rc=0; out="$(HB_SESSION=s1 HB_SSH_HOST="$bad" bash "$BROWSER" takeover 2>&1)" || rc=$?
    check "HB_SSH_HOST '$bad' rejected" 1 "$rc"
    lacks "HB_SSH_HOST '$bad': no recipe" "ssh -N" "$out"
done
for bad in 80 1023 65536 abc 9333x; do
    rc=0; out="$(HB_SESSION=s1 HB_SSH_HOST=bootsy HB_LOCAL_PORT="$bad" bash "$BROWSER" takeover 2>&1)" || rc=$?
    check "HB_LOCAL_PORT '$bad' rejected" 1 "$rc"
    lacks "HB_LOCAL_PORT '$bad': no recipe" "ssh -N" "$out"
done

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
rc=0; HB_SESSION=s1 bash "$BROWSER" takeover > /dev/null 2>&1 || rc=$?
check "takeover needs a live browser" 1 "$rc"
HB_SESSION=s2 bash "$BROWSER" stop > /dev/null

# 6. Session and owner validation.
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
has "dead owner message" "owner pid 999999 is not running" "$out"
rc=0; out="$(HB_SESSION=badowner HB_OWNER_PID=abc bash "$BROWSER" start 2>&1)" || rc=$?
check "non-numeric owner fails" 1 "$rc"
has "non-numeric owner message" "owner pid 'abc' is not a positive integer" "$out"
check "owner errors leave no dir" "no no" "$(exists "$ROOT/deadowner") $(exists "$ROOT/badowner")"

# 6b. Default owner: the session leader on Linux, else the caller ($PPID).
# The trailing `cat` keeps bash -c from exec'ing browser.sh in its own place.
res="$(HB_SESSION=ppid bash -c 'echo "caller=$$"; echo "sid=$(ps -o sid= -p "$$" 2>/dev/null | tr -d " ")"
    bash "$0" start > /dev/null; echo "owner=$(cat "$1")"' "$BROWSER" "$ROOT/ppid/owner")"
caller="$(sed -n 's/^caller=//p' <<< "$res")"; sid="$(sed -n 's/^sid=//p' <<< "$res")"
got="$(sed -n 's/^owner=//p' <<< "$res")"
if [[ "$OSTYPE" == linux* ]]; then
    check "default owner is the session leader (Linux)" "$sid" "$got"
else
    check "default owner is \$PPID (non-Linux)" "$caller" "$got"
fi
HB_SESSION=ppid bash "$BROWSER" stop > /dev/null

# 6c. An owner of another uid (pid 1) is alive, not dead (EPERM).
rc=0; HB_SESSION=root-owner HB_OWNER_PID=1 HB_WATCHDOG_INTERVAL=300 bash "$BROWSER" start > /dev/null 2>&1 || rc=$?
check "pid 1 accepted as live owner" 0 "$rc"
out="$(bash "$BROWSER" sweep)"
lacks "sweep keeps session owned by pid 1" "removed root-owner" "$out"
HB_SESSION=root-owner bash "$BROWSER" stop > /dev/null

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

# 8. Startup failures.
rc=0; out="$(STUB_EXIT=sandbox HB_SESSION=crash HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "sandbox crash fails" 1 "$rc"
has "crash shows log tail" "No usable sandbox" "$out"
has "sandbox crash hints HB_NO_SANDBOX" "HB_NO_SANDBOX=1 is a last resort" "$out"
check "crash leaves no dir" no "$(exists "$ROOT/crash")"
rc=0; out="$(STUB_EXIT=plain HB_SESSION=crash HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "plain crash fails" 1 "$rc"
has "plain crash shows log tail" "fake chromium: boom" "$out"
lacks "plain crash: no sandbox hint" "HB_NO_SANDBOX" "$out"
rc=0; out="$(STUB_NO_PORT=1 HB_START_TIMEOUT=1 HB_SESSION=slowport HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
PT="$(last_launch)"
check "DevToolsActivePort timeout fails" 1 "$rc"
has "timeout message" "did not write DevToolsActivePort within 1s" "$out"
wait_for gone "$PT" || true
check "timeout killed chromium" no "$(alive "$PT")"
check "timeout leaves no dir" no "$(exists "$ROOT/slowport")"

# 8b. HB_NO_SANDBOX=1 adds --no-sandbox and warns.
out="$(HB_NO_SANDBOX=1 HB_SESSION=nosb HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1 > /dev/null)"
has "HB_NO_SANDBOX adds flag" "--no-sandbox" "$(argv_of "$(cat "$ROOT/nosb/pid")")"
has "HB_NO_SANDBOX warns on stderr" "WARNING: HB_NO_SANDBOX=1" "$out"
HB_SESSION=nosb bash "$BROWSER" stop > /dev/null

# 8c. Loopback check: a 0.0.0.0 listener is fatal; 127.0.0.1 passes (case 1).
rc=0; out="$(STUB_SS_LINE='LISTEN 0 10 0.0.0.0:45678 0.0.0.0:* users:(("chrome",pid=1,fd=3))' \
    HB_SESSION=exposed HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
PE="$(last_launch)"
check "non-loopback listener fails" 1 "$rc"
has "non-loopback message" "not loopback-only" "$out"
wait_for gone "$PE" || true
check "non-loopback chromium killed" no "$(alive "$PE")"
check "non-loopback leaves no dir" no "$(exists "$ROOT/exposed")"

# 9. Watchdog: owner exits -> Chromium killed, dir removed.
new_owner; OW=$OWNER
HB_SESSION=wd HB_OWNER_PID=$OW bash "$BROWSER" start > /dev/null
PW="$(cat "$ROOT/wd/pid")"
kill "$OW"; wait "$OW" 2>/dev/null || true
wait_for gone "$PW" || true
check "watchdog killed chromium" no "$(alive "$PW")"
wait_for absent "$ROOT/wd" || true
check "watchdog removed dir" no "$(exists "$ROOT/wd")"

# 10. sweep: removes the dead-owner session, keeps the live one, keeps young
# ownerless dirs, skips symlinks.
new_owner; OD=$OWNER
new_owner; OL=$OWNER
HB_WATCHDOG_INTERVAL=300 HB_SESSION=dead HB_OWNER_PID=$OD bash "$BROWSER" start > /dev/null
HB_WATCHDOG_INTERVAL=300 HB_SESSION=live HB_OWNER_PID=$OL bash "$BROWSER" start > /dev/null
PD="$(cat "$ROOT/dead/pid")"; PL="$(cat "$ROOT/live/pid")"
kill "$OD"; wait "$OD" 2>/dev/null || true
mkdir -p "$ROOT/noowner" "$ROOT/young" "$TMP/victim"
touch -t 202001010000 "$ROOT/noowner"   # older than the 60s grace
echo 999999 > "$TMP/victim/owner"
ln -s "$TMP/victim" "$ROOT/link"
out="$(bash "$BROWSER" sweep)"
has "sweep reports dead session" "removed dead" "$out"
has "sweep reports old ownerless dir" "removed noowner" "$out"
lacks "sweep keeps live session" "removed live" "$out"
lacks "sweep keeps young ownerless dir" "removed young" "$out"
lacks "sweep skips symlinked dir" "removed link" "$out"
check "symlink target untouched" yes "$(exists "$TMP/victim/owner")"
check "young ownerless dir kept" yes "$(exists "$ROOT/young")"
wait_for gone "$PD" || true
check "sweep killed dead-owner chromium" no "$(alive "$PD")"
check "sweep removed dead dir" no "$(exists "$ROOT/dead")"
check "sweep kept live chromium" yes "$(alive "$PL")"
check "sweep kept live dir" yes "$(exists "$ROOT/live")"
rm -rf "$ROOT/young" "$ROOT/link"
HB_SESSION=live bash "$BROWSER" stop > /dev/null

# 10a. start sweeps leftovers first (agentd's Destroy SIGKILLs everything, so
# nothing else removes the dir).
mkdir -p "$ROOT/killed/profile"; echo 999999 > "$ROOT/killed/owner"
out="$(HB_SESSION=sweeper HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1 > /dev/null)"
has "start sweeps on stderr" "removed killed" "$out"
check "start removed leftover dir" no "$(exists "$ROOT/killed")"
HB_SESSION=sweeper bash "$BROWSER" stop > /dev/null

# 10b. Sweep during a slow start: the owner file is written before Chromium
# launches, so sweep leaves a starting browser alone.
new_owner; OS=$OWNER
REL="$TMP/release-slow"
STUB_RELEASE="$REL" HB_SESSION=slow HB_OWNER_PID=$OS bash "$BROWSER" start > /dev/null 2>&1 &
SLOWSTART=$!
wait_for test -f "$ROOT/slow/pid" || true
check "owner written while starting" "$OS" "$(cat "$ROOT/slow/owner" 2>/dev/null)"
check "port not yet known" no "$(exists "$ROOT/slow/port")"
out="$(bash "$BROWSER" sweep)"
lacks "sweep skips a starting browser" "removed slow" "$out"
touch "$REL"
rc=0; wait "$SLOWSTART" || rc=$?
check "slow start completes" 0 "$rc"
check "slow start live" yes "$(exists "$ROOT/slow/port")"
HB_SESSION=slow bash "$BROWSER" stop > /dev/null

# 10c. Concurrent starts of one session: one launch, both succeed.
REL="$TMP/release-race"
: > "$STUB_LAUNCHES"
STUB_RELEASE="$REL" HB_SESSION=race HB_OWNER_PID=$O1 bash "$BROWSER" start > "$TMP/race1" 2>&1 &
R1=$!
wait_for test -f "$ROOT/race/pid" || true
STUB_RELEASE="$REL" HB_SESSION=race HB_OWNER_PID=$O1 bash "$BROWSER" start > "$TMP/race2" 2>&1 &
R2=$!
# Release only once start 2 is observably waiting on the lock.
wait_for grep -q "waiting for lock" "$TMP/race2" || true
has "start 2 waited on the lock" "waiting for lock" "$(cat "$TMP/race2")"
touch "$REL"
rc1=0; wait "$R1" || rc1=$?
rc2=0; wait "$R2" || rc2=$?
check "concurrent start 1 succeeds" 0 "$rc1"
check "concurrent start 2 succeeds" 0 "$rc2"
check "concurrent starts: one launch" 1 "$(wc -l < "$STUB_LAUNCHES" | tr -d ' ')"
PR="$(cat "$ROOT/race/pid")"
has "start 2 reports the same browser" "pid=$PR" "$(cat "$TMP/race2")"
check "lock released" no "$(exists "$ROOT/.race.lock")"
HB_SESSION=race bash "$BROWSER" stop > /dev/null

# 10d. A stale lock (older than HB_START_TIMEOUT+10s, younger than the +30s
# that sweep cleans up) is stolen by start.
mkdir "$ROOT/.stale.lock"; touch -t "$(ts_ago 20)" "$ROOT/.stale.lock"
rc=0; out="$(HB_SESSION=stale HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "start past a stale lock" 0 "$rc"
has "stale lock reported" "removed stale lock" "$out"
check "stale lock gone" no "$(exists "$ROOT/.stale.lock")"
HB_SESSION=stale bash "$BROWSER" stop > /dev/null

# 10e. A fresh lock held past the deadline (HB_START_TIMEOUT+HB_LOCK_GRACE)
# makes start give up. The lock is dated in the future so it never turns stale.
mkdir "$ROOT/.held.lock"; touch -t 209901010000 "$ROOT/.held.lock"
rc=0; out="$(HB_START_TIMEOUT=1 HB_LOCK_GRACE=1 HB_SESSION=held HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "held lock: start times out" 1 "$rc"
has "held lock: deadline message" "timed out after 2s waiting for lock" "$out"
check "held lock: no launch dir" no "$(exists "$ROOT/held")"
rmdir "$ROOT/.held.lock"

# 10f. sweep removes old start locks and stolen ones, keeps fresh ones.
mkdir "$ROOT/.oldlock.lock" "$ROOT/.freshlock.lock" "$ROOT/.x.lock.stale.123"
touch -t 202001010000 "$ROOT/.oldlock.lock"
out="$(bash "$BROWSER" sweep)"
has "sweep removes old lock" "removed lock .oldlock.lock" "$out"
has "sweep removes stolen lock" "removed lock .x.lock.stale.123" "$out"
check "sweep keeps fresh lock" yes "$(exists "$ROOT/.freshlock.lock")"
rmdir "$ROOT/.freshlock.lock"

# 10g. Unwritable state root: start fails at once instead of waiting.
# Root ignores directory permissions, so this case cannot fail as root.
if [[ "$(id -u)" == 0 ]]; then
    echo "ok   - unwritable root: skipped (running as root)"
else
    UW="$TMP/unwritable"
    mkdir -p "$UW"; : > "$UW/.hb-root"; chmod 500 "$UW"
    rc=0; out="$(HB_STATE_ROOT="$UW" HB_SESSION=uw HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
    chmod 700 "$UW"
    check "unwritable root: start fails" 1 "$rc"
    has "unwritable root: lock message" "cannot create lock" "$out"
    lacks "unwritable root: did not wait" "waiting for lock" "$out"
fi

# 10h. Lock released between a failed mkdir and the existence check: start
# retries instead of dying. A mkdir stub makes the first mkdir of a .lock path
# fail with no lock left behind, which is exactly that window. In "always"
# mode every .lock mkdir fails, so start must still die.
MK="$TMP/mkdir-stub"
mkdir -p "$MK"
cat > "$MK/mkdir" <<'EOF'
#!/usr/bin/env bash
if [[ "${*: -1}" == *.lock ]]; then
    case "${STUB_MKDIR_MODE:-}" in
        always) exit 1 ;;
        once) if [[ ! -e "$STUB_MKDIR_SEEN" ]]; then : > "$STUB_MKDIR_SEEN"; exit 1; fi ;;
    esac
fi
exec /bin/mkdir "$@"
EOF
chmod +x "$MK/mkdir"
check "mkdir stub resolves first" "$MK/mkdir" "$(PATH="$MK:$PATH" bash -c 'command -v mkdir')"
rc=0; out="$(PATH="$MK:$PATH" STUB_MKDIR_MODE=once STUB_MKDIR_SEEN="$TMP/mkdir-seen" \
    HB_SESSION=retry HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "released lock: stub failed the first mkdir" yes "$(exists "$TMP/mkdir-seen")"
check "released lock: start retries and succeeds" 0 "$rc"
lacks "released lock: no lock error" "cannot create lock" "$out"
HB_SESSION=retry bash "$BROWSER" stop > /dev/null
rc=0; out="$(PATH="$MK:$PATH" STUB_MKDIR_MODE=always HB_SESSION=retry2 HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "lock never creatable: start fails" 1 "$rc"
has "lock never creatable: message" "cannot create lock" "$out"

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

# 11b. ... nor one whose profile path only shares a prefix (profile2).
mkdir -p "$ROOT/prefix/profile2"
"$STUBS/chromium" "--user-data-dir=$ROOT/prefix/profile2" > /dev/null 2>&1 &
PFX=$!; PIDS+=("$PFX")
wait_for test -f "$ROOT/prefix/profile2/DevToolsActivePort" || true
echo "$PFX" > "$ROOT/prefix/pid"; echo 45678 > "$ROOT/prefix/port"
rc=0; HB_SESSION=prefix bash "$BROWSER" status > /dev/null || rc=$?
check "profile2 process is not live for the session" 1 "$rc"
HB_SESSION=prefix bash "$BROWSER" stop > /dev/null
sleep 0.3
check "profile2 process survives stop" yes "$(alive "$PFX")"

# 12. State root marker.
FOREIGN="$TMP/foreign"
mkdir -p "$FOREIGN/data"; echo 999999 > "$FOREIGN/data/owner"; touch -t 202001010000 "$FOREIGN/data"
rc=0; out="$(HB_STATE_ROOT="$FOREIGN" HB_SESSION=f1 HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "start refuses unmarked non-empty root" 1 "$rc"
has "unmarked root message" "has no .hb-root marker" "$out"
rc=0; out="$(HB_STATE_ROOT="$FOREIGN" bash "$BROWSER" sweep 2>&1)" || rc=$?
check "sweep refuses unmarked root" 1 "$rc"
rc=0; HB_STATE_ROOT="$FOREIGN" HB_SESSION=data bash "$BROWSER" stop > /dev/null 2>&1 || rc=$?
check "stop refuses unmarked root" 1 "$rc"
check "unmarked root untouched" yes "$(exists "$FOREIGN/data/owner")"
check "no marker planted" no "$(exists "$FOREIGN/.hb-root")"
mkdir -p "$TMP/emptyroot"
HB_STATE_ROOT="$TMP/emptyroot" HB_SESSION=e1 HB_OWNER_PID=$O1 bash "$BROWSER" start > /dev/null
check "empty root gets marker" yes "$(exists "$TMP/emptyroot/.hb-root")"
HB_STATE_ROOT="$TMP/emptyroot" HB_SESSION=e1 bash "$BROWSER" stop > /dev/null

# 12b. The state root must be ours and not group/other-writable.
chmod 770 "$TMP/emptyroot"
rc=0; out="$(HB_STATE_ROOT="$TMP/emptyroot" HB_SESSION=e1 HB_OWNER_PID=$O1 bash "$BROWSER" start 2>&1)" || rc=$?
check "group-writable root refused by start" 1 "$rc"
has "group-writable root message" "group- or other-writable" "$out"
rc=0; HB_STATE_ROOT="$TMP/emptyroot" bash "$BROWSER" sweep > /dev/null 2>&1 || rc=$?
check "group-writable root refused by sweep" 1 "$rc"
chmod 700 "$TMP/emptyroot"

# 13. mcp-server.sh.
new_owner; OM=$OWNER
out="$(HB_MCP_BIN="$STUBS/mcp" HB_SESSION=mcp HB_OWNER_PID=$OM bash "$MCP" --extra 2> "$TMP/mcp.err")"
check "mcp stdout is only the MCP output" "MCP ARGS: --cdp-endpoint http://127.0.0.1:45678 --extra" "$out"
has "mcp logs went to stderr" "port=45678" "$(cat "$TMP/mcp.err")"
check "mcp started the browser" yes "$(exists "$ROOT/mcp/pid")"
mkdir -p "$TMP/tools/node_modules/.bin"
cp "$STUBS/mcp" "$TMP/tools/node_modules/.bin/playwright-mcp"
out="$(HB_TOOLS_DIR="$TMP/tools" HB_SESSION=mcp HB_OWNER_PID=$OM bash "$MCP" 2>/dev/null)"
check "mcp uses tools dir playwright-mcp" "MCP ARGS: --cdp-endpoint http://127.0.0.1:45678" "$out"
HB_SESSION=mcp bash "$BROWSER" stop > /dev/null
mkdir -p "$TMP/no-tools"
rc=0; out="$(HB_TOOLS_DIR="$TMP/no-tools" HB_SESSION=mcp2 HB_OWNER_PID=$OM bash "$MCP" 2> "$TMP/mcp.err")" || rc=$?
check "mcp without binary fails closed" 1 "$rc"
check "mcp without binary: empty stdout" "" "$out"
has "mcp without binary points at install-host.sh" "install-host.sh" "$(cat "$TMP/mcp.err")"
check "mcp without binary starts no browser" no "$(exists "$ROOT/mcp2")"
rc=0; out="$(HB_MCP_BIN="$STUBS/mcp" HB_SESSION=../bad bash "$MCP" 2> "$TMP/mcp.err")" || rc=$?
check "mcp with failing start exits 1" 1 "$rc"
check "mcp with failing start: empty stdout" "" "$out"
has "mcp with failing start explains" "browser.sh start failed" "$(cat "$TMP/mcp.err")"

rm -rf "$ROOT/prefix"
check "no state dirs left" "" "$(ls "$ROOT")"

echo
if ((fails)); then echo "$fails test(s) failed"; exit 1; fi
echo "all tests passed"
