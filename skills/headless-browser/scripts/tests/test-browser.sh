#!/usr/bin/env bash
# Tests for browser.sh and mcp-server.sh. Chromium is a fake stub that writes
# DevToolsActivePort and sleeps; the session owner is a `sleep` pid; ss and
# curl are PATH stubs. Headed mode adds fake Xvfb, xauth, openbox, x11vnc and
# websockify
# (HB_* overrides) that record argv, keep their arguments in their command line
# and "listen" through files that the ss stub reports. No real browser, no
# network, no X server.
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
    for f in "$TMP"/hd/*.pids "$TMP"/hd/archive.list; do
        [[ -f "$f" ]] || continue
        while read -r p; do kill "$p" 2>/dev/null || true; done < "$f"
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
printf 'HOME=%s\nXDG_CONFIG_HOME=%s\nXDG_CACHE_HOME=%s\nDISPLAY=%s\nXAUTHORITY=%s\n' "$HOME" "${XDG_CONFIG_HOME:-}" "${XDG_CACHE_HOME:-}" "${DISPLAY:-}" "${XAUTHORITY:-}" > "$STUB_ARGV.$$.env"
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
# Headed-mode stubs "listen" by writing ADDR:PORT to $STUB_LISTEN/<pid>.
if [[ -n "${STUB_LISTEN:-}" ]]; then
    for f in "$STUB_LISTEN"/*; do
        [[ -f "$f" ]] || continue
        p="${f##*/}"
        kill -0 "$p" 2>/dev/null || continue
        echo "LISTEN 0 10 $(cat "$f") 0.0.0.0:* users:((\"stub\",pid=$p,fd=3))"
    done
fi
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

# Headed-mode stubs (reached through HB_XVFB etc., not PATH). Each records its
# argv in $STUB_HDIR/<name>.<pid> and its pid in $STUB_HDIR/<name>.pids, and
# stays a bash process so its command line keeps the args browser.sh checks.
HSTUBS="$TMP/hstubs"
mkdir -p "$HSTUBS"
# Like real Xvfb it takes the lock file exclusively, reclaims a lock naming a
# dead or garbage pid, and refuses one naming a live pid.
#   STUB_XVFB_FAIL="99 100"   exit 1 at once on those displays
#   STUB_XVFB_RACE="99"       on those displays, leave a foreign lock and socket, exit 1
#   STUB_XVFB_TCP=6000        also listen on 0.0.0.0:6000 (a violation)
#   STUB_XVFB_HANG=1          stay alive but never become ready (no lock, no socket)
#   STUB_XVFB_NOSOCK=1        no socket file; list the abstract socket in
#                             $HB_PROC_NET_UNIX instead (a private /tmp)
cat > "$HSTUBS/Xvfb" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$@" > "$STUB_HDIR/Xvfb.$$"
echo "$$" >> "$STUB_HDIR/Xvfb.pids"
disp="${1#:}"
lock="$HB_X_LOCK_DIR/.X$disp-lock"; sock="$HB_X11_DIR/X$disp"
case " ${STUB_XVFB_FAIL:-} " in *" $disp "*) echo "Fatal server error: display $disp busy" >&2; exit 1 ;; esac
case " ${STUB_XVFB_RACE:-} " in
    *" $disp "*) printf '%10d\n' 1 > "$lock"; : > "$sock"; echo "Server is already active for display $disp" >&2; exit 1 ;;
esac
if [[ -n "${STUB_XVFB_HANG:-}" ]]; then
    sleep 300 & child=$!
    trap 'kill $child 2>/dev/null; exit 0' TERM INT
    wait $child; exit 0
fi
claim() { ( set -C; printf '%10d\n' "$$" > "$lock" ) 2> /dev/null; }
if ! claim; then
    old="$(tr -d ' \n' < "$lock" 2> /dev/null || true)"
    if [[ "$old" =~ ^[0-9]+$ ]] && ps -p "$old" > /dev/null 2>&1; then
        echo "Server is already active for display $disp" >&2; exit 1
    fi
    rm -f "$lock"
    claim || { echo "Server is already active for display $disp" >&2; exit 1; }
fi
mkdir -p "$HB_X11_DIR" "$STUB_LISTEN"
if [[ -n "${STUB_XVFB_NOSOCK:-}" ]]; then
    rm -f "$sock"
    echo "0000000000000000: 00000002 00000000 00010000 0001 01 4242 @/tmp/.X11-unix/X$disp" >> "$HB_PROC_NET_UNIX"
else
    : > "$sock"
fi
[[ -z "${STUB_XVFB_TCP:-}" ]] || echo "0.0.0.0:$STUB_XVFB_TCP" > "$STUB_LISTEN/$$"
sleep 300 & child=$!
trap 'kill $child 2>/dev/null; rm -f "$lock" "$sock" "$STUB_LISTEN/$$"; exit 0' TERM INT
wait $child
EOF
# xauth -q -f FILE add :N . COOKIE: creates FILE, logs the call.
#   STUB_XAUTH_FAIL=1   fail without creating FILE
cat > "$HSTUBS/xauth" <<'EOF'
#!/usr/bin/env bash
echo "$*" >> "$STUB_HDIR/xauth.calls"
if [[ -n "${STUB_XAUTH_FAIL:-}" ]]; then echo "xauth: timeout in locking authority file" >&2; exit 1; fi
prev=""
for a in "$@"; do [[ "$prev" == -f ]] && : > "$a"; prev="$a"; done
EOF
#   STUB_VNC_FAIL_PORTS="5900"  exit 1 at once on those ports
#   STUB_VNC_ADDR=0.0.0.0       listen on that address instead of 127.0.0.1
cat > "$HSTUBS/x11vnc" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$@" > "$STUB_HDIR/x11vnc.$$"
echo "$$" >> "$STUB_HDIR/x11vnc.pids"
port=""; prev=""
for a in "$@"; do [[ "$prev" == -rfbport ]] && port="$a"; prev="$a"; done
case " ${STUB_VNC_FAIL_PORTS:-} " in *" $port "*) echo "bind failed" >&2; exit 1 ;; esac
mkdir -p "$STUB_LISTEN"
echo "${STUB_VNC_ADDR:-127.0.0.1}:$port" > "$STUB_LISTEN/$$"
sleep 300 & child=$!
trap 'kill $child 2>/dev/null; rm -f "$STUB_LISTEN/$$"; exit 0' TERM INT
wait $child
EOF
#   STUB_WS_FAIL_PORTS="6080"   exit 1 at once on those ports
#   STUB_WS_ADDR=0.0.0.0        listen on that address instead of 127.0.0.1
cat > "$HSTUBS/websockify" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$@" > "$STUB_HDIR/websockify.$$"
echo "$$" >> "$STUB_HDIR/websockify.pids"
port=""
for a in "$@"; do
    if [[ -z "$port" && "$a" =~ ^127\.0\.0\.1:([0-9]+)$ ]]; then port="${BASH_REMATCH[1]}"; fi
done
case " ${STUB_WS_FAIL_PORTS:-} " in *" $port "*) echo "bind failed" >&2; exit 1 ;; esac
mkdir -p "$STUB_LISTEN"
echo "${STUB_WS_ADDR:-127.0.0.1}:$port" > "$STUB_LISTEN/$$"
sleep 300 & child=$!
trap 'kill $child 2>/dev/null; rm -f "$STUB_LISTEN/$$"; exit 0' TERM INT
wait $child
EOF
#   STUB_WM_FAIL=1              exit 1 at once ("cannot open display")
#   STUB_WM_TCP=PORT            also "listen" on 0.0.0.0:PORT
cat > "$HSTUBS/openbox" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$@" > "$STUB_HDIR/openbox.$$"
echo "$$" >> "$STUB_HDIR/openbox.pids"
printf 'DISPLAY=%s XAUTHORITY=%s XDG_CONFIG_DIRS=%s XDG_DATA_DIRS=%s SESSION_MANAGER=%s DBUS=%s\n' "${DISPLAY:-}" "${XAUTHORITY:-}" \
    "${XDG_CONFIG_DIRS:-}" "${XDG_DATA_DIRS:-}" "${SESSION_MANAGER:-}" "${DBUS_SESSION_BUS_ADDRESS:-}" > "$STUB_HDIR/openbox.env.$$"
if [[ -n "${STUB_WM_FAIL:-}" ]]; then echo "openbox: cannot open display" >&2; exit 1; fi
mkdir -p "$STUB_LISTEN"
[[ -z "${STUB_WM_TCP:-}" ]] || echo "0.0.0.0:$STUB_WM_TCP" > "$STUB_LISTEN/$$"
sleep 300 & child=$!
trap 'kill $child 2>/dev/null; rm -f "$STUB_LISTEN/$$"; exit 0' TERM INT
wait $child
EOF
#   STUB_XPROP_NONE=1           the root window names no WM
cat > "$HSTUBS/xprop" <<'EOF'
#!/usr/bin/env bash
if [[ -n "${STUB_XPROP_NONE:-}" ]]; then echo "_NET_SUPPORTING_WM_CHECK:  not found."; exit 0; fi
echo "_NET_SUPPORTING_WM_CHECK(WINDOW): window id # 0x200001"
EOF
chmod +x "$HSTUBS"/*
mkdir -p "$TMP/novnc" "$TMP/novnc-empty"
: > "$TMP/novnc/vnc.html"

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
export STUB_HDIR="$TMP/hd" STUB_LISTEN="$TMP/listen" HB_X11_DIR="$TMP/x11" HB_X_LOCK_DIR="$TMP/xlock"
export HB_XVFB="$HSTUBS/Xvfb" HB_XAUTH="$HSTUBS/xauth" HB_OPENBOX="$HSTUBS/openbox" HB_XPROP="" HB_X11VNC="$HSTUBS/x11vnc" HB_WEBSOCKIFY="$HSTUBS/websockify"
export HB_NOVNC_DIR="$TMP/novnc"
# Abstract X sockets come from this fixture, never the host's /proc/net/unix.
export HB_PROC_NET_UNIX="$TMP/net_unix"
mkdir -p "$STUB_HDIR" "$STUB_LISTEN" "$HB_X11_DIR" "$HB_X_LOCK_DIR"
: > "$STUB_LAUNCHES"
: > "$HB_PROC_NET_UNIX"
unset AGENTD_SESSION_ID HB_SESSION HB_HEADED HB_NO_SANDBOX HB_MCP_BIN HB_OWNER_PID HB_SSH_HOST HB_LOCAL_PORT 2>/dev/null || true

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

# 14. Headed mode (Xvfb + x11vnc + websockify/noVNC). The stubs above stand in
# for the real tools; each test starts with hreset.
yn() { if "$@"; then echo yes; else echo no; fi; }
re() { [[ "$1" =~ $2 ]]; }
contains() { [[ "$1" == *"$2"* ]]; }
hreset() { # archive recorded helper pids (cleanup still kills them), clear the logs
    local f
    for f in "$STUB_HDIR"/*.pids; do
        [[ -f "$f" ]] || continue
        cat "$f" >> "$STUB_HDIR/archive.list"; : > "$f"
    done
    : > "$STUB_HDIR/xauth.calls"
    : > "$STUB_LAUNCHES"
}
hpid() { tail -n 1 "$STUB_HDIR/$1.pids" 2>/dev/null || true; }
hcount() { if [[ -s "$STUB_HDIR/$1.pids" ]]; then wc -l < "$STUB_HDIR/$1.pids" | tr -d ' '; else echo 0; fi; }
hflat() { tr '\n' ' ' < "$STUB_HDIR/$1.$(hpid "$1")"; } # a helper's argv on one line
cflat() { tr '\n' ' ' < "$STUB_ARGV.$1"; }
nlaunch() { wc -l < "$STUB_LAUNCHES" | tr -d ' '; }
all_gone() { local p; for p in "$@"; do gone "$p" || return 1; done; }
# load4 SESSION: CP XP OP VP WP WD = chromium, Xvfb, openbox, x11vnc, websockify,
# watchdog pids.
load4() {
    CP="$(cat "$ROOT/$1/pid")"; XP="$(cat "$ROOT/$1/xvfb.pid")"; OP="$(cat "$ROOT/$1/openbox.pid")"
    VP="$(cat "$ROOT/$1/x11vnc.pid")"; WP="$(cat "$ROOT/$1/websockify.pid")"
    WD="$(cat "$ROOT/$1/watchdog.pid" 2>/dev/null || true)"
}
four() { # desc yes|no: all four processes alive (yes) or none (no)
    check "$1: chromium" "$2" "$(alive "$CP")"
    check "$1: Xvfb" "$2" "$(alive "$XP")"
    check "$1: openbox" "$2" "$(alive "$OP")"
    check "$1: x11vnc" "$2" "$(alive "$VP")"
    check "$1: websockify" "$2" "$(alive "$WP")"
}
# xfiles: X sockets, X lock files and fake listeners still around.
xfiles() { local d; for d in "$HB_X11_DIR" "$HB_X_LOCK_DIR" "$STUB_LISTEN"; do ls -A "$d"; done | tr '\n' ' '; }

new_owner; OH=$OWNER
hreset

# 14a. Headless start now reports its mode and starts no helpers.
out="$(HB_SESSION=hl HB_OWNER_PID=$OH bash "$BROWSER" start 2>&1)"
has "headless summary mode" "mode=headless" "$out"
lacks "headless summary: no display" "display=" "$out"
check "headless mode file" headless "$(cat "$ROOT/hl/mode")"
check "headless: no Xvfb" 0 "$(hcount Xvfb)"
check "headless: no x11vnc" 0 "$(hcount x11vnc)"
check "headless: no vncpass" no "$(exists "$ROOT/hl/vncpass")"
check "headless start --json mode" headless "$(HB_SESSION=hl bash "$BROWSER" start --json | jq -r .mode)"
check "headless json has no display" null "$(HB_SESSION=hl bash "$BROWSER" start --json | jq -r .display)"

# 14b. Headed start, happy path.
rc=0; out="$(HB_SESSION=h1 HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
check "headed start exits 0" 0 "$rc"
has "headed summary mode" "mode=headed" "$out"
has "headed summary display" "display=:99" "$out"
has "headed summary vnc_port" "vnc_port=5900" "$out"
has "headed summary ws_port" "ws_port=6080" "$out"
has "headed summary cdp" "cdp=http://127.0.0.1:45678" "$out"
load4 h1
four "headed start" yes
check "Xvfb launched once" 1 "$(hcount Xvfb)"
check "openbox launched once" 1 "$(hcount openbox)"
check "x11vnc launched once" 1 "$(hcount x11vnc)"
check "websockify launched once" 1 "$(hcount websockify)"
check "state pid files match launches" "$XP $OP $VP $WP" "$(hpid Xvfb) $(hpid openbox) $(hpid x11vnc) $(hpid websockify)"
check "openbox argv" "--sm-disable --config-file $ROOT/h1/openbox-rc.xml " "$(hflat openbox)"
check "openbox env: session display, session XDG dirs, no session manager or D-Bus" \
    "DISPLAY=:99 XAUTHORITY=$ROOT/h1/xauth XDG_CONFIG_DIRS=$ROOT/h1/home/.config XDG_DATA_DIRS=$ROOT/h1/home/.local/share:/usr/local/share:/usr/share SESSION_MANAGER= DBUS=" \
    "$(cat "$STUB_HDIR/openbox.env.$OP")"
has "openbox config is an openbox_config" "<openbox_config" "$(cat "$ROOT/h1/openbox-rc.xml")"
has "openbox config points at the session menu" "<menu><file>$ROOT/h1/openbox-menu.xml</file></menu>" "$(cat "$ROOT/h1/openbox-rc.xml")"
has "openbox root menu is empty" '<menu id="root-menu" label=""/></openbox_menu>' "$(cat "$ROOT/h1/openbox-menu.xml")"
check "openbox rc mode 600" 600 "$(mode "$ROOT/h1/openbox-rc.xml")"
check "openbox menu mode 600" 600 "$(mode "$ROOT/h1/openbox-menu.xml")"
PW="$(cat "$ROOT/h1/vncpass")"
check "vncpass is 8 alphanumerics" yes "$(yn re "$PW" '^[A-Za-z0-9]{8}$')"
check "vncpass mode 600" 600 "$(mode "$ROOT/h1/vncpass")"
check "xauth mode 600" 600 "$(mode "$ROOT/h1/xauth")"
check "mode file" headed "$(cat "$ROOT/h1/mode")"
check "display file" 99 "$(cat "$ROOT/h1/display")"
check "vnc_port file" 5900 "$(cat "$ROOT/h1/vnc_port")"
check "ws_port file" 6080 "$(cat "$ROOT/h1/ws_port")"
for f in xvfb.pid openbox.pid x11vnc.pid websockify.pid xvfb.log openbox.log x11vnc.log websockify.log; do
    check "headed state file $f" yes "$(exists "$ROOT/h1/$f")"
done
check "Xvfb argv" ":99 -screen 0 1280x800x24 -nolisten tcp -auth $ROOT/h1/xauth " "$(hflat Xvfb)"
check "x11vnc argv" "-display :99 -auth $ROOT/h1/xauth -localhost -noipv6 -rfbportv6 0 -rfbport 5900 -passwdfile $ROOT/h1/vncpass -forever -shared -quiet " "$(hflat x11vnc)"
check "websockify argv" "--web $TMP/novnc --log-file $ROOT/h1/websockify.log 127.0.0.1:6080 127.0.0.1:5900 " "$(hflat websockify)"
xcall="$(cat "$STUB_HDIR/xauth.calls")"
check "xauth argv" yes "$(yn re "$xcall" "^-q -f $ROOT/h1/xauth add :99 \\. [0-9a-f]{32}\$")"
check "xauth file created" yes "$(exists "$ROOT/h1/xauth")"
cargv="$(cflat "$CP")"
lacks "headed chromium: no --headless" "--headless" "$cargv"
has "headed chromium: ozone x11" "--ozone-platform=x11" "$cargv"
has "headed chromium: window position" "--window-position=0,0" "$cargv"
has "headed chromium: window size" "--window-size=1280,800" "$cargv"
has "headed chromium: loopback CDP" "--remote-debugging-address=127.0.0.1" "$cargv"
has "headed chromium: profile" "--user-data-dir=$ROOT/h1/profile" "$cargv"
cenv="$(cat "$STUB_ARGV.$CP.env")"
has "chromium DISPLAY" "DISPLAY=:99" "$cenv"
has "chromium XAUTHORITY" "XAUTHORITY=$ROOT/h1/xauth" "$cenv"
has "chromium keeps the per-session HOME" "HOME=$ROOT/h1/home" "$cenv"
lacks "password not in start output" "$PW" "$out"
st="$(HB_SESSION=h1 bash "$BROWSER" status)"
has "status mode" "mode=headed" "$st"
has "status helpers=ok" "helpers=ok" "$st"
has "status ws_port" "ws_port=6080" "$st"
lacks "password not in status" "$PW" "$st"
stj="$(HB_SESSION=h1 bash "$BROWSER" status --json)"
check "status json mode" headed "$(printf '%s' "$stj" | jq -r .mode)"
check "status json display is a string" ":99 string" "$(printf '%s' "$stj" | jq -r '"\(.display) \(.display | type)"')"
check "status json vnc_port is a number" "5900 number" "$(printf '%s' "$stj" | jq -r '"\(.vnc_port) \(.vnc_port | type)"')"
check "status json ws_port is a number" "6080 number" "$(printf '%s' "$stj" | jq -r '"\(.ws_port) \(.ws_port | type)"')"
check "status json helpers" ok "$(printf '%s' "$stj" | jq -r .helpers)"
lacks "password not in status json" "$PW" "$stj"
sj="$(HB_SESSION=h1 HB_OWNER_PID=$OH bash "$BROWSER" start --json)"
lacks "password not in start --json" "$PW" "$sj"

# 14c. Reuse and mode mismatch.
hreset
out="$(HB_SESSION=h1 HB_OWNER_PID=$OH bash "$BROWSER" start 2>&1)"
has "plain start reuses a headed browser" "mode=headed" "$out"
out="$(HB_SESSION=h1 HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)"
has "--headed reuses a headed browser" "pid=$CP" "$out"
out="$(HB_HEADED=1 HB_SESSION=h1 HB_OWNER_PID=$OH bash "$BROWSER" start 2>&1)"
has "HB_HEADED=1 reuses a headed browser" "pid=$CP" "$out"
check "reuse launched nothing" "0 0" "$(nlaunch) $(hcount Xvfb)"
rc=0; out="$(HB_HEADED=0 HB_SESSION=h1 HB_OWNER_PID=$OH bash "$BROWSER" start 2>&1)" || rc=$?
check "HB_HEADED=0 against headed fails" 1 "$rc"
has "mismatch message (headed, wanted headless)" "already runs a headed browser, not headless. Run browser.sh stop first" "$out"
has "mismatch hint sets HB_HEADED=0" "HB_HEADED=0" "$out"
four "mismatch left the browser alone" yes
rc=0; out="$(HB_SESSION=hl HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
check "--headed against headless fails" 1 "$rc"
has "mismatch message (headless, wanted headed)" "already runs a headless browser, not headed. Run browser.sh stop first" "$out"
has "mismatch hint sets HB_HEADED=1" "HB_HEADED=1" "$out"
rc=0; out="$(HB_HEADED=1 HB_SESSION=hl HB_OWNER_PID=$OH bash "$BROWSER" start 2>&1)" || rc=$?
check "HB_HEADED=1 against headless fails" 1 "$rc"
check "mismatch against headless launched nothing" "0 0" "$(nlaunch) $(hcount Xvfb)"
out="$(HB_SESSION=hl HB_OWNER_PID=$OH bash "$BROWSER" start 2>&1)"
has "plain start reuses a headless browser" "mode=headless" "$out"
out="$(HB_HEADED=0 HB_SESSION=hl HB_OWNER_PID=$OH bash "$BROWSER" start 2>&1)"
has "HB_HEADED=0 reuses a headless browser" "mode=headless" "$out"
HB_SESSION=hl bash "$BROWSER" stop > /dev/null

# 14d. Headed takeover.
out="$(HB_SESSION=h1 HB_SSH_HOST=bootsy bash "$BROWSER" takeover --reason "pick a file")"
has "headed takeover reason" "NEEDS HUMAN: pick a file" "$out"
has "headed takeover tunnel (default 6080)" "1. On your Mac: ssh -N -L 127.0.0.1:6080:127.0.0.1:6080 -- bootsy" "$out"
has "headed takeover noVNC URL" "2. Open http://localhost:6080/vnc.html?autoconnect=1&resize=scale and enter the VNC password when asked:" "$out"
has "headed takeover password on its own line" $'\n'"   VNC password: $PW"$'\n' "$out"
lacks "headed takeover: no password in the URL" "password=" "$out"
has "headed takeover step 3 mentions the window" "3. Do the step in the browser window; file pickers, popups and dialogs show there." "$out"
lacks "headed takeover: no chrome://inspect" "chrome://inspect" "$out"
lacks "headed takeover never 0.0.0.0" "0.0.0.0" "$out"
out="$(HB_SESSION=h1 HB_SSH_HOST=user@bootsy.lan HB_LOCAL_PORT=7000 bash "$BROWSER" takeover)"
has "headed takeover HB_LOCAL_PORT tunnel" "ssh -N -L 127.0.0.1:7000:127.0.0.1:6080 -- user@bootsy.lan" "$out"
has "headed takeover HB_LOCAL_PORT URL" "http://localhost:7000/vnc.html?autoconnect=1" "$out"
out="$(STUB_CURL_JSON='[{"type":"page","url":"https://idp.example.com/cb?code=secret"}]' HB_SESSION=h1 HB_SSH_HOST=bootsy bash "$BROWSER" takeover)"
has "headed takeover shows the page host" "browser window (https://idp.example.com);" "$out"
lacks "headed takeover drops the URL query" "secret" "$out"
rc=0; out="$(HB_SESSION=h1 HB_SSH_HOST=bootsy HB_LOCAL_PORT=80 bash "$BROWSER" takeover 2>&1)" || rc=$?
check "headed takeover validates HB_LOCAL_PORT" 1 "$rc"
# Every helper must be ours: a pid file naming a bystander makes takeover die,
# status say helpers=down, and a reusing start warn (but still reuse).
sleep 300 & UNREL=$!; PIDS+=("$UNREL")
echo "$UNREL" > "$ROOT/h1/websockify.pid"
rc=0; out="$(HB_SESSION=h1 HB_SSH_HOST=bootsy bash "$BROWSER" takeover 2>&1)" || rc=$?
check "takeover dies when websockify is not ours" 1 "$rc"
has "takeover helpers-not-running message" "headed-mode helpers (Xvfb, openbox, x11vnc, websockify) are not running" "$out"
has "takeover helpers message: stop then start --headed" "run browser.sh stop, then browser.sh start --headed" "$out"
lacks "takeover without noVNC prints no recipe" "ssh -N" "$out"
echo "$WP" > "$ROOT/h1/websockify.pid"
echo "$UNREL" > "$ROOT/h1/x11vnc.pid"
rc=0; out="$(HB_SESSION=h1 HB_SSH_HOST=bootsy bash "$BROWSER" takeover 2>&1)" || rc=$?
check "takeover dies when x11vnc is not ours" 1 "$rc"
has "takeover x11vnc down message" "helpers (Xvfb, openbox, x11vnc, websockify) are not running" "$out"
lacks "takeover with x11vnc down prints no password" "$PW" "$out"
rc=0; st="$(HB_SESSION=h1 bash "$BROWSER" status)" || rc=$?
check "status with helpers down still exits 0" 0 "$rc"
has "status helpers=down" "helpers=down" "$st"
check "status json helpers down" down "$(HB_SESSION=h1 bash "$BROWSER" status --json | jq -r .helpers)"
hreset
rc=0; out="$(HB_SESSION=h1 HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2> "$TMP/reuse.err")" || rc=$?
check "reuse with helpers down exits 0" 0 "$rc"
has "reuse with helpers down: same browser" "pid=$CP" "$out"
has "reuse with helpers down: warning on stderr" "WARNING: headed-mode helpers" "$(cat "$TMP/reuse.err")"
check "reuse with helpers down launched nothing" "0 0" "$(nlaunch) $(hcount Xvfb)"
echo "$VP" > "$ROOT/h1/x11vnc.pid"
rc=0; HB_SESSION=h1 HB_SSH_HOST=bootsy bash "$BROWSER" takeover > /dev/null 2>&1 || rc=$?
check "takeover works again with the real pids" 0 "$rc"
check "reuse with helpers ok: no warning" "" "$(HB_SESSION=h1 HB_OWNER_PID=$OH bash "$BROWSER" start 2>&1 > /dev/null)"

# 14e. stop kills all four and removes the dir; the X files go with Xvfb.
HB_SESSION=h1 bash "$BROWSER" stop > /dev/null
wait_for all_gone "$CP" "$XP" "$VP" "$WP" "$WD" || true
four "stop" no
check "stop killed the watchdog" no "$(alive "$WD")"
check "stop removed the dir" no "$(exists "$ROOT/h1")"
check "stop left no X socket, lock or listener" "" "$(xfiles)"

# 14f. HB_HEADED env path equals --headed; invalid values are rejected.
hreset
out="$(HB_HEADED=1 HB_SESSION=he HB_OWNER_PID=$OH bash "$BROWSER" start 2>&1)"
has "HB_HEADED=1 starts headed" "mode=headed" "$out"
has "HB_HEADED=1 summary display" "display=:99" "$out"
load4 he
four "HB_HEADED=1" yes
lacks "HB_HEADED=1: no --headless" "--headless" "$(cflat "$CP")"
check "HB_HEADED=1: same x11vnc argv" "-display :99 -auth $ROOT/he/xauth -localhost -noipv6 -rfbportv6 0 -rfbport 5900 -passwdfile $ROOT/he/vncpass -forever -shared -quiet " "$(hflat x11vnc)"
HB_SESSION=he bash "$BROWSER" stop > /dev/null
wait_for all_gone "$CP" "$XP" "$VP" "$WP" || true
hreset
out="$(HB_HEADED=0 HB_SESSION=he0 HB_OWNER_PID=$OH bash "$BROWSER" start 2>&1)"
has "HB_HEADED=0 starts headless" "mode=headless" "$out"
check "HB_HEADED=0 starts no Xvfb" 0 "$(hcount Xvfb)"
HB_SESSION=he0 bash "$BROWSER" stop > /dev/null
check "--headed beats HB_HEADED=0" headed "$(HB_HEADED=0 HB_SESSION=he1 HB_OWNER_PID=$OH bash "$BROWSER" start --headed --json | jq -r .mode)"
HB_SESSION=he1 bash "$BROWSER" stop > /dev/null
for bad in yes true 2 10 " "; do
    hreset
    rc=0; out="$(HB_HEADED="$bad" HB_SESSION=hbad HB_OWNER_PID=$OH bash "$BROWSER" start 2>&1)" || rc=$?
    check "HB_HEADED '$bad' rejected" 1 "$rc"
    has "HB_HEADED '$bad' message" "HB_HEADED must be 1 (headed) or 0 (headless)" "$out"
    check "HB_HEADED '$bad' starts nothing" "0 0 no" "$(nlaunch) $(hcount Xvfb) $(exists "$ROOT/hbad")"
done
rc=0; out="$(HB_SESSION=hbad HB_OWNER_PID=$OH bash "$BROWSER" start --bogus 2>&1)" || rc=$?
check "unknown start option still rejected" 1 "$rc"
has "unknown start option message" "start: unknown option '--bogus'" "$out"

# 14g. Sweep with a dead owner kills all four.
hreset
new_owner; OD2=$OWNER
HB_WATCHDOG_INTERVAL=300 HB_SESSION=hs HB_OWNER_PID=$OD2 bash "$BROWSER" start --headed > /dev/null 2>&1
load4 hs
four "before sweep" yes
out="$(bash "$BROWSER" sweep)"
lacks "sweep keeps the live-owner session" "removed hs" "$out"
four "sweep with a live owner" yes
kill "$OD2"; wait "$OD2" 2>/dev/null || true
out="$(bash "$BROWSER" sweep)"
has "sweep reports the headed session" "removed hs" "$out"
wait_for all_gone "$CP" "$XP" "$VP" "$WP" || true
four "sweep" no
check "sweep removed the dir" no "$(exists "$ROOT/hs")"
check "sweep left no X files" "" "$(xfiles)"

# 14h. Watchdog: Chromium dies -> helpers stop, dir stays; owner dies -> all gone.
hreset
new_owner; OW1=$OWNER
HB_SESSION=hw HB_OWNER_PID=$OW1 bash "$BROWSER" start --headed > /dev/null 2>&1
load4 hw
four "watchdog start" yes
kill -TERM "$CP"
wait_for all_gone "$CP" "$XP" "$VP" "$WP" || true
four "chromium died" no
check "chromium death keeps the dir" yes "$(exists "$ROOT/hw")"
check "chromium death keeps the owner" yes "$(alive "$OW1")"
wait_for gone "$WD" || true
check "watchdog exits after chromium death" no "$(alive "$WD")"
rc=0; out="$(HB_SESSION=hw bash "$BROWSER" status)" || rc=$?
check "status 1 after chromium death" 1 "$rc"
HB_SESSION=hw bash "$BROWSER" stop > /dev/null
check "stop cleans the dead session" no "$(exists "$ROOT/hw")"
hreset
HB_SESSION=hw2 HB_OWNER_PID=$OW1 bash "$BROWSER" start --headed > /dev/null 2>&1
load4 hw2
four "owner watchdog start" yes
kill "$OW1"; wait "$OW1" 2>/dev/null || true
wait_for all_gone "$CP" "$XP" "$VP" "$WP" || true
four "owner died" no
wait_for absent "$ROOT/hw2" || true
check "owner death removed the dir" no "$(exists "$ROOT/hw2")"
check "owner death left no X files" "" "$(xfiles)"

# 14i. Loopback violations kill everything and remove the dir.
for v in "x11vnc:STUB_VNC_ADDR=0.0.0.0:0.0.0.0:5900" "websockify:STUB_WS_ADDR=0.0.0.0:0.0.0.0:6080" "Xvfb:STUB_XVFB_TCP=6000:0.0.0.0:6000" "openbox:STUB_WM_TCP=7000:0.0.0.0:7000"; do
    name="${v%%:*}"; rest="${v#*:}"; assign="${rest%%:*}"; want="${rest#*:}"
    hreset
    rc=0; out="$(env "$assign" HB_SESSION=lb HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
    check "$name on a public address fails start" 1 "$rc"
    has "$name violation: message" "not loopback-only (listening on $want)" "$out"
    has "$name violation: killed helpers" "killed the browser and its helpers" "$out"
    wait_for all_gone "$(hpid Xvfb)" "$(hpid openbox)" "$(hpid x11vnc)" "$(hpid websockify)" "$(last_launch)" || true
    check "$name violation: Xvfb gone" no "$(alive "$(hpid Xvfb)")"
    check "$name violation: openbox gone" no "$(alive "$(hpid openbox)")"
    check "$name violation: x11vnc gone" no "$(alive "$(hpid x11vnc)")"
    check "$name violation: websockify gone" no "$(alive "$(hpid websockify)")"
    check "$name violation: chromium gone" no "$(alive "$(last_launch)")"
    check "$name violation: no dir" no "$(exists "$ROOT/lb")"
    check "$name violation: no X files" "" "$(xfiles)"
done

# 14j. Display choice: skip a live lock and a bound abstract socket; reclaim
# stale locks and leftover sockets; retry past a racer.
hreset
printf '%10d\n' "$OH" > "$HB_X_LOCK_DIR/.X99-lock"
echo "0000000000000000: 00000002 00000000 00010000 0001 01 4242 @/tmp/.X11-unix/X100" > "$HB_PROC_NET_UNIX"
out="$(HB_SESSION=dsp HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)"
has "live lock on :99 and abstract socket on :100 -> :101" "display=:101" "$out"
check "Xvfb started on :101 only" ":101 -screen 0 1280x800x24 -nolisten tcp -auth $ROOT/dsp/xauth " "$(hflat Xvfb)"
check "Xvfb launched once" 1 "$(hcount Xvfb)"
check "cookie is for :101" yes "$(yn contains "$(cat "$STUB_HDIR/xauth.calls")" " add :101 . ")"
check "chromium DISPLAY :101" yes "$(yn contains "$(cat "$STUB_ARGV.$(cat "$ROOT/dsp/pid").env")" "DISPLAY=:101")"
HB_SESSION=dsp bash "$BROWSER" stop > /dev/null
rm -f "${HB_X_LOCK_DIR:?}/.X99-lock"; : > "$HB_PROC_NET_UNIX"
for stale in 999999 garbage ""; do
    hreset
    printf '%10s\n' "$stale" > "$HB_X_LOCK_DIR/.X99-lock"; : > "$HB_X11_DIR/X99"
    rc=0; out="$(HB_SESSION=stl HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
    check "stale lock '$stale' + leftover socket: start ok" 0 "$rc"
    has "stale lock '$stale' + leftover socket: :99 reused" "display=:99" "$out"
    check "stale lock '$stale': Xvfb owns the lock" "$(hpid Xvfb)" "$(tr -d ' \n' < "$HB_X_LOCK_DIR/.X99-lock")"
    HB_SESSION=stl bash "$BROWSER" stop > /dev/null
    check "stale lock '$stale': lock and socket gone after stop" "" "$(xfiles)"
done
# A socket file alone (no lock) is free too.
hreset
: > "$HB_X11_DIR/X99"
out="$(HB_SESSION=stl HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)"
has "socket file without a lock: :99 used" "display=:99" "$out"
HB_SESSION=stl bash "$BROWSER" stop > /dev/null
# Private /tmp: no socket file, only the abstract socket. Still ready.
hreset
rc=0; out="$(STUB_XVFB_NOSOCK=1 HB_SESSION=nosock HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
check "abstract socket only: start ok" 0 "$rc"
has "abstract socket only: display :99" "display=:99" "$out"
check "abstract socket only: no socket file" no "$(exists "$HB_X11_DIR/X99")"
check "abstract socket only: X socket made nowhere else" "" "$(ls -A "$HB_X11_DIR")"
HB_SESSION=nosock bash "$BROWSER" stop > /dev/null
: > "$HB_PROC_NET_UNIX"
hreset
out="$(STUB_XVFB_RACE=99 HB_SESSION=race2 HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)"
has "racer on :99 -> :100" "display=:100" "$out"
check "racer: Xvfb launched twice" 2 "$(hcount Xvfb)"
check "racer: a cookie per display" ":99 :100" "$(sed -n 's/.* add \(:[0-9]*\) .*/\1/p' "$STUB_HDIR/xauth.calls" | tr '\n' ' ' | sed 's/ $//')"
load4 race2
four "racer" yes
HB_SESSION=race2 bash "$BROWSER" stop > /dev/null
rm -f "${HB_X_LOCK_DIR:?}/.X99-lock" "${HB_X11_DIR:?}/X99"
hreset
rc=0; out="$(STUB_XVFB_FAIL="99 100 101 102 103 104 105 106 107 108" HB_SESSION=nox HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
check "Xvfb failing on 10 displays fails start" 1 "$rc"
has "Xvfb exhaustion message" "failed on 10 displays" "$out"
check "Xvfb tried 10 times" 10 "$(hcount Xvfb)"
check "Xvfb exhaustion: chromium never launched" 0 "$(nlaunch)"
check "Xvfb exhaustion: no dir" no "$(exists "$ROOT/nox")"

# 14k. Port choice: listened ports are skipped; a lost port is retried higher.
hreset
echo "127.0.0.1:5900" > "$STUB_LISTEN/$UNREL"
out="$(STUB_WS_FAIL_PORTS=6080 HB_SESSION=prt HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)"
has "5900 taken -> vnc_port 5901" "vnc_port=5901" "$out"
has "6080 lost to a racer -> ws_port 6081" "ws_port=6081" "$out"
check "x11vnc launched once (5900 skipped, not tried)" 1 "$(hcount x11vnc)"
check "websockify retried once" 2 "$(hcount websockify)"
check "websockify tunnels to the vnc port" "--web $TMP/novnc --log-file $ROOT/prt/websockify.log 127.0.0.1:6081 127.0.0.1:5901 " "$(hflat websockify)"
check "ws_port file follows the retry" 6081 "$(cat "$ROOT/prt/ws_port")"
rm -f "${STUB_LISTEN:?}/${UNREL:?}"
HB_SESSION=prt bash "$BROWSER" stop > /dev/null
hreset
rc=0; out="$(STUB_VNC_FAIL_PORTS="5900 5901 5902 5903 5904 5905" HB_SESSION=prt2 HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
check "x11vnc losing 5 ports fails start" 1 "$rc"
has "x11vnc exhaustion message" "x11vnc exited on 5 ports" "$out"
check "x11vnc tried 5 times" 5 "$(hcount x11vnc)"
wait_for gone "$(hpid Xvfb)" || true
check "x11vnc exhaustion: Xvfb stopped" no "$(alive "$(hpid Xvfb)")"
check "x11vnc exhaustion: no dir" no "$(exists "$ROOT/prt2")"

# 14l. Missing tools: one error before anything starts.
hreset
rc=0; out="$(HB_NOVNC_DIR="$TMP/novnc-empty" HB_SESSION=miss HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
check "HB_NOVNC_DIR without vnc.html fails" 1 "$rc"
has "novnc dir message" "has no vnc.html" "$out"
rc=0; out="$(HB_X11VNC="$TMP/novnc/vnc.html" HB_SESSION=miss HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
check "non-executable HB_X11VNC fails" 1 "$rc"
has "non-executable message" "HB_X11VNC=$TMP/novnc/vnc.html is not executable" "$out"
for bad in relative/novnc / // "$TMP/novnc/../novnc" "$TMP/x/.."; do
    rc=0; out="$(HB_NOVNC_DIR="$bad" HB_SESSION=miss HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
    check "HB_NOVNC_DIR '$bad' rejected" 1 "$rc"
    has "HB_NOVNC_DIR '$bad' message" "must be an absolute path other than /, with no '..'" "$out"
done
# Restricted PATH: the stubs plus symlinks to the real tools browser.sh needs
# up to the headed-tool check, and never x11vnc or websockify, so the
# missing-tool list is tested even on a host that has them installed.
RB="$TMP/restricted-bin"
mkdir -p "$RB"
ln -s "$STUBS/ss" "$RB/ss"
for c in bash env stat id mkdir rmdir date ps tr find sleep rm mv touch cat head tail grep awk od sed; do
    ln -sf "$(command -v "$c")" "$RB/$c"
done
for c in openbox x11vnc websockify; do
    if PATH="$RB" command -v "$c" > /dev/null 2>&1; then echo "ABORT - $c resolves on the restricted PATH"; exit 1; fi
done
check "restricted PATH: ss is the stub" "$RB/ss" "$(PATH="$RB" command -v ss)"
rc=0; out="$(env -u HB_OPENBOX -u HB_X11VNC -u HB_WEBSOCKIFY PATH="$RB" HB_SESSION=miss HB_OWNER_PID=$OH "$BASH" "$BROWSER" start --headed 2>&1)" || rc=$?
check "missing tools fail start" 1 "$rc"
has "missing tools are all listed" "headed mode needs: openbox x11vnc websockify." "$out"
has "missing tools point at install-host.sh" "sudo bash $SCRIPTS/install-host.sh" "$out"
rc=0; out="$(env -u HB_OPENBOX -u HB_X11VNC -u HB_WEBSOCKIFY PATH="$RB" HB_HEADED=1 HB_SESSION=miss HB_OWNER_PID=$OH "$BASH" "$BROWSER" start 2>&1)" || rc=$?
check "missing tools fail an HB_HEADED=1 start too" 1 "$rc"
has "HB_HEADED=1: missing tools listed" "headed mode needs: openbox x11vnc websockify." "$out"
check "missing tools: nothing launched" "0 0 0 0 0" "$(nlaunch) $(hcount Xvfb) $(hcount openbox) $(hcount x11vnc) $(hcount websockify)"
check "missing tools: no dir" no "$(exists "$ROOT/miss")"
check "missing tools: no xauth call" "" "$(cat "$STUB_HDIR/xauth.calls")"
# A healthy headed browser is reused even if a tool has vanished since.
hreset
HB_SESSION=vanish HB_OWNER_PID=$OH bash "$BROWSER" start --headed > /dev/null 2>&1
CP_VANISH="$(cat "$ROOT/vanish/pid")"
hreset
rc=0; out="$(env -u HB_OPENBOX -u HB_X11VNC -u HB_WEBSOCKIFY PATH="$RB" HB_SESSION=vanish HB_OWNER_PID=$OH "$BASH" "$BROWSER" start --headed 2>&1)" || rc=$?
check "tool vanished: headed session still reused" 0 "$rc"
has "tool vanished: same browser" "pid=$CP_VANISH" "$out"
check "tool vanished: nothing launched" "0 0" "$(nlaunch) $(hcount Xvfb)"
HB_SESSION=vanish bash "$BROWSER" stop > /dev/null
hreset
# A headless start never needs the headed tools.
rc=0; out="$(env -u HB_OPENBOX -u HB_X11VNC -u HB_WEBSOCKIFY -u HB_NOVNC_DIR HB_SESSION=miss HB_OWNER_PID=$OH bash "$BROWSER" start 2>&1)" || rc=$?
check "headless start needs no headed tools" 0 "$rc"
HB_SESSION=miss bash "$BROWSER" stop > /dev/null

# 14m. Kill safety: helper pid files naming bystanders are never killed.
hreset
HB_SESSION=ks HB_OWNER_PID=$OH bash "$BROWSER" start --headed > /dev/null 2>&1
load4 ks
sleep 300 & BY1=$!; PIDS+=("$BY1")
sleep 300 & BY2=$!; PIDS+=("$BY2")
sleep 300 & BY3=$!; PIDS+=("$BY3")
echo "$BY1" > "$ROOT/ks/xvfb.pid"; echo "$BY2" > "$ROOT/ks/x11vnc.pid"; echo "$BY3" > "$ROOT/ks/websockify.pid"
HB_SESSION=ks bash "$BROWSER" stop > /dev/null
wait_for gone "$CP" || true
check "ks: chromium stopped" no "$(alive "$CP")"
# Settle: stop is synchronous; the watchdog is the only thing that could still
# act on this session, so wait for it to be gone too.
wait_for gone "$WD" || true
check "ks: watchdog gone" no "$(alive "$WD")"
check "ks: bystander named as Xvfb survives stop" yes "$(alive "$BY1")"
check "ks: bystander named as x11vnc survives stop" yes "$(alive "$BY2")"
check "ks: bystander named as websockify survives stop" yes "$(alive "$BY3")"
check "ks: dir removed anyway" no "$(exists "$ROOT/ks")"
# The swapped pid files orphaned the real helpers; reap them here.
kill "$XP" "$VP" "$WP" 2>/dev/null || true
wait_for all_gone "$XP" "$VP" "$WP" || true
# A live process that is not this helper (wrong marker) is not killed either.
hreset
HB_SESSION=ks2 HB_OWNER_PID=$OH bash "$BROWSER" start --headed > /dev/null 2>&1
load4 ks2
echo "$XP" > "$ROOT/ks2/x11vnc.pid"   # Xvfb's pid: its command line has no vncpass marker
HB_SESSION=ks2 bash "$BROWSER" stop > /dev/null
wait_for all_gone "$CP" "$XP" "$WP" || true
check "ks2: Xvfb stopped through its own pid file" no "$(alive "$XP")"
check "ks2: x11vnc not stopped through a foreign pid file" yes "$(alive "$VP")"
kill "$VP" 2>/dev/null || true
wait_for gone "$VP" || true

# 14n. Chromium failing in headed mode tears down Xvfb (and starts no VNC).
for how in exit noport; do
    hreset
    if [[ "$how" == exit ]]; then
        rc=0; out="$(STUB_EXIT=plain HB_SESSION=hcf HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
        has "headed chromium $how: log tail" "fake chromium: boom" "$out"
    else
        rc=0; out="$(STUB_NO_PORT=1 HB_START_TIMEOUT=1 HB_SESSION=hcf HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
        has "headed chromium $how: timeout message" "did not write DevToolsActivePort within 1s" "$out"
    fi
    check "headed chromium $how: start fails" 1 "$rc"
    wait_for all_gone "$(hpid Xvfb)" "$(last_launch)" || true
    check "headed chromium $how: chromium gone" no "$(alive "$(last_launch)")"
    check "headed chromium $how: Xvfb gone" no "$(alive "$(hpid Xvfb)")"
    check "headed chromium $how: no x11vnc or websockify started" "0 0" "$(hcount x11vnc) $(hcount websockify)"
    check "headed chromium $how: no dir" no "$(exists "$ROOT/hcf")"
    check "headed chromium $how: no X lock, socket or listener" "" "$(xfiles)"
done

# 14o. start_xvfb failures: xauth fails; Xvfb alive but never ready.
hreset
rc=0; out="$(STUB_WM_FAIL=1 HB_SESSION=wmf HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
check "openbox failure fails start" 1 "$rc"
has "openbox failure message" "openbox ($HSTUBS/openbox) exited on display :99" "$out"
has "openbox failure log tail" "cannot open display" "$out"
wait_for all_gone "$(hpid Xvfb)" || true
check "openbox failure: Xvfb gone" no "$(alive "$(hpid Xvfb)")"
check "openbox failure: no chromium, x11vnc or websockify" "0 0 0" "$(nlaunch) $(hcount x11vnc) $(hcount websockify)"
check "openbox failure: no dir" no "$(exists "$ROOT/wmf")"
check "openbox failure: no X files" "" "$(xfiles)"

hreset
rc=0; out="$(HB_XPROP="$HSTUBS/xprop" HB_SESSION=wmx HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
check "xprop sees the WM: start ok" 0 "$rc"
has "xprop sees the WM: headed" "helpers=ok" "$out"
HB_SESSION=wmx bash "$BROWSER" stop > /dev/null 2>&1
hreset
rc=0; out="$(STUB_XPROP_NONE=1 HB_XPROP="$HSTUBS/xprop" HB_SESSION=wmn HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
check "WM never on the root window fails start" 1 "$rc"
has "WM never ready message" "did not manage display :99 within 5s" "$out"
wait_for all_gone "$(hpid openbox)" "$(hpid Xvfb)" || true
check "WM never ready: openbox gone" no "$(alive "$(hpid openbox)")"
check "WM never ready: Xvfb gone" no "$(alive "$(hpid Xvfb)")"
check "WM never ready: no dir" no "$(exists "$ROOT/wmn")"

hreset
rc=0; out="$(STUB_XAUTH_FAIL=1 HB_SESSION=xaf HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
check "xauth failure fails start" 1 "$rc"
has "xauth failure message" "xauth ($HSTUBS/xauth) failed" "$out"
has "xauth failure log tail" "timeout in locking authority file" "$out"
check "xauth failure: nothing launched" "0 0" "$(nlaunch) $(hcount Xvfb)"
check "xauth failure: no dir" no "$(exists "$ROOT/xaf")"
hreset
rc=0; out="$(STUB_XVFB_HANG=1 HB_START_TIMEOUT=1 HB_SESSION=xhang HB_OWNER_PID=$OH bash "$BROWSER" start --headed 2>&1)" || rc=$?
check "Xvfb never ready fails start" 1 "$rc"
has "Xvfb never ready message" "did not start display :99 within 1s" "$out"
wait_for gone "$(hpid Xvfb)" || true
check "Xvfb never ready: Xvfb killed" no "$(alive "$(hpid Xvfb)")"
check "Xvfb never ready: chromium never launched" 0 "$(nlaunch)"
check "Xvfb never ready: no dir" no "$(exists "$ROOT/xhang")"
check "Xvfb never ready: no X files" "" "$(xfiles)"

# 14p. Two headed sessions side by side: distinct displays and ports; stopping
# one leaves the other's four processes alone.
hreset
HB_SESSION=c1 HB_OWNER_PID=$OH bash "$BROWSER" start --headed > /dev/null 2>&1
HB_SESSION=c2 HB_OWNER_PID=$OH bash "$BROWSER" start --headed > /dev/null 2>&1
check "two sessions: displays" "99 100" "$(cat "$ROOT/c1/display") $(cat "$ROOT/c2/display")"
check "two sessions: vnc ports" "5900 5901" "$(cat "$ROOT/c1/vnc_port") $(cat "$ROOT/c2/vnc_port")"
check "two sessions: ws ports" "6080 6081" "$(cat "$ROOT/c1/ws_port") $(cat "$ROOT/c2/ws_port")"
load4 c1; C1=("$CP" "$XP" "$VP" "$WP")
load4 c2
four "two sessions: c2 up" yes
HB_SESSION=c1 bash "$BROWSER" stop > /dev/null
wait_for all_gone "${C1[@]}" || true
check "two sessions: c1 all gone" yes "$(yn all_gone "${C1[@]}")"
four "two sessions: c2 survives stopping c1" yes
st="$(HB_SESSION=c2 bash "$BROWSER" status)"
has "two sessions: c2 status ok" "helpers=ok" "$st"
check "two sessions: c2 X lock still its own" "$XP" "$(tr -d ' \n' < "$HB_X_LOCK_DIR/.X100-lock")"
HB_SESSION=c2 bash "$BROWSER" stop > /dev/null
wait_for all_gone "$CP" "$XP" "$VP" "$WP" || true
four "two sessions: c2 stopped" no

check "no stray X files after the headed tests" "" "$(xfiles)"
# No stub process outlives its test (the 14m bystanders are plain sleeps).
leaked=""
for f in "$STUB_HDIR"/*.pids "$STUB_HDIR"/archive.list "$STUB_LAUNCHES"; do
    [[ -f "$f" ]] || continue
    while read -r p; do if [[ -n "$p" ]] && kill -0 "$p" 2>/dev/null; then leaked+=" $p"; fi; done < "$f"
done
check "no stub process left running" "" "$leaked"

rm -rf "$ROOT/prefix"
check "no state dirs left" "" "$(ls "$ROOT")"

echo
if ((fails)); then echo "$fails test(s) failed"; exit 1; fi
echo "all tests passed"
