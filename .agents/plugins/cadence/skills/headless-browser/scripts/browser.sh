#!/usr/bin/env bash
# Per-session headless Chromium for agentd sessions on Linux hosts.
# CDP listens on 127.0.0.1 only; the profile is throwaway. Headed mode adds
# Xvfb, openbox, x11vnc and websockify (noVNC), all on 127.0.0.1, for human
# takeover.
#
# Usage: browser.sh <start|stop|status|takeover|sweep> [options]
#   start [--json] [--headed]    launch (or reuse) this session's browser;
#                                --headed (or HB_HEADED=1) runs it on Xvfb
#   stop                         kill the browser and remove its state dir
#   status [--json]              print the summary; exit 1 when not running
#   takeover [--reason "text"]   print SSH-tunnel steps for a human
#   sweep                        remove browsers whose owner process is gone
#                                (dirs with no owner file are kept for 60s)
#
# Env: HB_STATE_ROOT, HB_SESSION (default $AGENTD_SESSION_ID), HB_CHROMIUM,
#      PLAYWRIGHT_BROWSERS_PATH, HB_OWNER_PID, HB_SSH_HOST, HB_LOCAL_PORT,
#      HB_NO_SANDBOX, HB_START_TIMEOUT, HB_WATCHDOG_INTERVAL.
# Headed: HB_HEADED (1 headed, 0 headless, unset: reuse whatever runs, else
#      headless), HB_NOVNC_DIR, HB_XVFB, HB_XAUTH, HB_OPENBOX, HB_XPROP, HB_X11VNC,
#      HB_WEBSOCKIFY.
# Test-only: HB_FORCE_SS_CHECK=1 runs the ss loopback check on any OS when ss
#      is on PATH (the tests stub ss on macOS). HB_LOCK_GRACE (default 15) is
#      how many seconds past HB_START_TIMEOUT start waits for the session lock;
#      the tests shorten it. HB_X11_DIR (default /tmp/.X11-unix) and
#      HB_X_LOCK_DIR (default /tmp) are where start looks for X sockets and
#      .X<N>-lock files; real Xvfb ignores them, the tests' stub uses them.
#      HB_PROC_NET_UNIX (default /proc/net/unix; missing = none) lists the
#      abstract X sockets (@/tmp/.X11-unix/X<N>).
# See ../SKILL.md.
set -euo pipefail

# Builtins only up to the Chromium lookup, so a failed lookup needs no tools.
SELF="${BASH_SOURCE[0]}"
[[ "$SELF" == /* ]] || SELF="$PWD/$SELF"

STATE_ROOT="${HB_STATE_ROOT:-/var/lib/agentd/browsers}"
STATE_ROOT="${STATE_ROOT%/}"
MARKER=".hb-root"
SESSION_RE='^[A-Za-z0-9._-]+$'
SSH_HOST_RE='^[A-Za-z0-9][A-Za-z0-9._@-]*$'
# Log lines that mean the Chromium sandbox itself could not start.
SANDBOX_FAIL_RE='no usable sandbox|setuid sandbox|suid sandbox|sandbox.*namespace|namespace.*sandbox|failed to move to new namespace'
LOCK=""

die() { echo "browser.sh: $*" >&2; exit 1; }

is_uint() { [[ "$1" =~ ^[0-9]+$ ]] && (( 10#$1 > 0 )); }
is_linux() { [[ "$OSTYPE" == linux* ]]; }

valid_name() {
    [[ "$1" =~ $SESSION_RE && "$1" != *..* && "$1" != "." ]]
}

# alive PID: the process exists and is not a zombie. On Linux, /proc/PID
# existing is enough. Otherwise kill -0 must succeed, or, when it fails (EPERM
# for another uid's process), ps -p must still list the pid. Under
# hidepid=2 another uid's process is in neither /proc nor ps, so it looks dead.
alive() {
    local p="$1" st
    is_uint "$p" || return 1
    if is_linux && [[ -d "/proc/$p" ]]; then
        :
    elif ! kill -0 "$p" 2>/dev/null; then
        [[ -n "$(ps -p "$p" -o pid= 2>/dev/null)" ]] || return 1
    fi
    # Zombies are dead. If ps cannot see the pid (e.g. hidepid), trust the above.
    st="$(ps -o stat= -p "$p" 2>/dev/null || true)"
    [[ "$st" != *Z* ]]
}

# cmdline PID: the process's command line, space-separated.
cmdline() {
    local p="$1"
    if is_linux && [[ -r "/proc/$p/cmdline" ]]; then
        tr '\0' ' ' < "/proc/$p/cmdline" 2>/dev/null || true
    else
        ps -o command= -p "$p" 2>/dev/null || true
    fi
}

# is_ours PID ARG: PID is alive and ARG is one whole word of its command line
# (followed by a space or the end), so .../profile never matches .../profile2.
is_ours() {
    alive "$1" || return 1
    local c
    c=" $(cmdline "$1") "
    [[ "$c" == *" $2 "* ]]
}

read_file() { # path -> first line, or empty
    local v=""
    [[ -f "$1" ]] && IFS= read -r v < "$1" || true
    printf '%s' "$v"
}

# term_then_kill PID: TERM, wait up to 5s, then KILL.
term_then_kill() {
    local p="$1" i
    kill -TERM "$p" 2>/dev/null || return 0
    for ((i = 0; i < 50; i++)); do
        alive "$p" || return 0
        sleep 0.1
    done
    kill -KILL "$p" 2>/dev/null || true
}

mtime() { stat -c %Y "$1" 2>/dev/null || stat -f %m "$1"; }
# owner_mode PATH -> "uid octal-mode" (GNU stat first, then BSD).
owner_mode() { stat -c '%u %a' "$1" 2>/dev/null || stat -f '%u %Lp' "$1"; }

# check_root_perms: STATE_ROOT is owned by us and not group/other-writable.
check_root_perms() {
    local info uid mode me
    info="$(owner_mode "$STATE_ROOT")" || die "cannot stat $STATE_ROOT"
    uid="${info%% *}"; mode="${info##* }"; me="$(id -u)"
    [[ "$uid" == "$me" ]] || die "$STATE_ROOT is owned by uid $uid, not $me; refusing"
    (( (8#$mode & 8#022) == 0 )) || die "$STATE_ROOT is group- or other-writable (mode $mode); refusing"
}

# ensure_root: create STATE_ROOT and its marker when STATE_ROOT is missing or
# empty. A non-empty STATE_ROOT without the marker is not ours: refuse.
ensure_root() {
    [[ -n "$STATE_ROOT" && "$STATE_ROOT" != "/" ]] || die "refusing state root '$STATE_ROOT'"
    [[ ! -L "$STATE_ROOT" ]] || die "state root $STATE_ROOT is a symlink; refusing"
    if [[ -f "$STATE_ROOT/$MARKER" ]]; then check_root_perms; return 0; fi
    if [[ -d "$STATE_ROOT" ]]; then
        local entries=("$STATE_ROOT"/* "$STATE_ROOT"/.[!.]*)
        local e
        for e in "${entries[@]}"; do
            [[ -e "$e" || -L "$e" ]] && die "$STATE_ROOT is not empty and has no $MARKER marker; refusing to use it"
        done
    fi
    (umask 077 && mkdir -p "$STATE_ROOT" && : > "$STATE_ROOT/$MARKER") \
        || die "cannot create $STATE_ROOT/$MARKER"
    check_root_perms
}

# require_root: STATE_ROOT carries the marker. Nothing is deleted without it.
require_root() {
    [[ -n "$STATE_ROOT" && "$STATE_ROOT" != "/" && ! -L "$STATE_ROOT" && -f "$STATE_ROOT/$MARKER" ]] \
        || die "$STATE_ROOT has no $MARKER marker; refusing to delete anything under it"
    check_root_perms
}

# safe_rm DIR: remove DIR only when it is exactly STATE_ROOT/<valid name>,
# STATE_ROOT has the marker, and DIR is a real directory.
safe_rm() {
    local d="$1" name
    require_root
    [[ -n "$d" && "$d" != "$STATE_ROOT" && "$d" == "$STATE_ROOT/"* ]] || die "refusing to remove '$d'"
    name="${d#"$STATE_ROOT/"}"
    valid_name "$name" || die "refusing to remove '$d'"
    [[ ! -L "$d" ]] || die "refusing to remove symlink '$d'"
    rm -rf -- "$d"
}

# stop_helpers DIR: stop the headed-mode helpers of DIR (websockify, x11vnc,
# then Xvfb), each only if its command line still has an argument unique to
# DIR: websockify --log-file, x11vnc -passwdfile, Xvfb -auth. A reused pid is
# never killed. Headless dirs have no helper pid files; nothing happens.
stop_helpers() {
    local d="$1" pair pid
    for pair in "websockify.pid:$d/websockify.log" "x11vnc.pid:$d/vncpass" "openbox.pid:$d/openbox-rc.xml" "xvfb.pid:$d/xauth"; do
        pid="$(read_file "$d/${pair%%:*}")"
        if [[ -n "$pid" ]] && is_ours "$pid" "${pair#*:}"; then
            term_then_kill "$pid"
        fi
    done
}

# helpers_ok DIR: Xvfb, openbox, x11vnc and websockify of DIR all run (same markers
# as stop_helpers).
helpers_ok() {
    local d="$1" pair pid
    for pair in "xvfb.pid:$d/xauth" "openbox.pid:$d/openbox-rc.xml" "x11vnc.pid:$d/vncpass" "websockify.pid:$d/websockify.log"; do
        pid="$(read_file "$d/${pair%%:*}")"
        if [[ -z "$pid" ]] || ! is_ours "$pid" "${pair#*:}"; then return 1; fi
    done
}

# wait_ours PID MARKER: right after a launch, wait (up to 2s) until PID has
# exec'd into a command line carrying MARKER, or has died, so a teardown that
# follows at once can still identify and kill it.
wait_ours() {
    local i
    for ((i = 0; i < 40; i++)); do
        is_ours "$1" "$2" && return 0
        alive "$1" || return 0
        sleep 0.05
    done
}

# kill_session DIR [skip-watchdog]: stop the watchdog, browser and headed-mode
# helpers of DIR if their pids still belong to it, then remove DIR.
kill_session() {
    local d="$1" skip_wd="${2:-}" wd pid
    if [[ -z "$skip_wd" ]]; then
        wd="$(read_file "$d/watchdog.pid")"
        if [[ -n "$wd" ]] && alive "$wd" && [[ " $(cmdline "$wd") " == *" __watchdog $d "* ]]; then
            kill -TERM "$wd" 2>/dev/null || true
        fi
    fi
    pid="$(read_file "$d/pid")"
    if [[ -n "$pid" ]] && is_ours "$pid" "--user-data-dir=$d/profile"; then
        term_then_kill "$pid"
    fi
    stop_helpers "$d"
    safe_rm "$d"
}

resolve_session() {
    SESSION="${HB_SESSION:-${AGENTD_SESSION_ID:-}}"
    [[ -n "$SESSION" ]] || die "no session: set HB_SESSION or AGENTD_SESSION_ID"
    valid_name "$SESSION" || die "invalid session name '$SESSION' (allowed: A-Z a-z 0-9 . _ -, no '..')"
    DIR="$STATE_ROOT/$SESSION"
}

resolve_owner() {
    local o="${HB_OWNER_PID:-}"
    if [[ -z "$o" ]]; then
        if is_linux; then
            o="$(ps -o sid= -p "$$" 2>/dev/null || true)"
            o="${o//[[:space:]]/}"
        fi
        is_uint "${o:-0}" || o="$PPID"
    fi
    is_uint "$o" || die "owner pid '$o' is not a positive integer"
    alive "$o" || die "owner pid $o is not running"
    OWNER="$o"
}

find_chromium() {
    if [[ -n "${HB_CHROMIUM:-}" ]]; then
        [[ -x "$HB_CHROMIUM" ]] || die "HB_CHROMIUM=$HB_CHROMIUM is not executable"
        CHROMIUM="$HB_CHROMIUM"; return 0
    fi
    local base="${PLAYWRIGHT_BROWSERS_PATH:-/opt/ms-playwright}" c rev best="" best_rev=-1 name
    for c in "$base"/chromium-*/chrome-linux*/chrome; do
        [[ -x "$c" ]] || continue
        rev="${c#"$base"/chromium-}"; rev="${rev%%/*}"
        [[ "$rev" =~ ^[0-9]+$ ]] || rev=0
        if (( 10#$rev > best_rev )); then best="$c"; best_rev=$((10#$rev)); fi
    done
    if [[ -n "$best" ]]; then CHROMIUM="$best"; return 0; fi
    for name in chromium chromium-browser google-chrome google-chrome-stable; do
        if c="$(command -v "$name" 2>/dev/null)" && [[ -n "$c" ]]; then CHROMIUM="$c"; return 0; fi
    done
    die "no Chromium found (looked in $base/chromium-*/chrome-linux*/chrome and PATH). An admin must run once: sudo bash ${SELF%/*}/install-host.sh --user <agentd user>"
}

# find_tool VAR ENVNAME NAME: set VAR to $ENVNAME (must be executable) or to
# NAME found on PATH. A missing tool is appended to MISSING.
find_tool() {
    local var="$1" env="$2" name="$3" v c
    v="${!env:-}"
    if [[ -n "$v" ]]; then
        [[ -x "$v" ]] || die "$env=$v is not executable"
        printf -v "$var" '%s' "$v"; return 0
    fi
    if c="$(command -v "$name" 2>/dev/null)" && [[ -n "$c" ]]; then
        printf -v "$var" '%s' "$c"; return 0
    fi
    MISSING+=" $name"
}

# find_headed_tools: Xvfb, xauth, openbox, x11vnc, websockify, the noVNC web dir and
# ss. Dies, before anything starts, naming every missing piece.
find_headed_tools() {
    MISSING="" XVFB="" XAUTH="" OPENBOX="" XPROP="" X11VNC="" WEBSOCKIFY=""
    find_tool XVFB HB_XVFB Xvfb
    find_tool XAUTH HB_XAUTH xauth
    find_tool OPENBOX HB_OPENBOX openbox
    # Optional: a stronger openbox readiness check (start_wm).
    XPROP="${HB_XPROP-$(command -v xprop 2>/dev/null || true)}"
    find_tool X11VNC HB_X11VNC x11vnc
    find_tool WEBSOCKIFY HB_WEBSOCKIFY websockify
    command -v ss >/dev/null 2>&1 || MISSING+=" ss(iproute2)"
    NOVNC_DIR=""
    if [[ -n "${HB_NOVNC_DIR:-}" ]]; then
        # websockify serves this whole dir over the tunnel: absolute, no '..', not /.
        [[ "$HB_NOVNC_DIR" == /* && "/$HB_NOVNC_DIR/" != *"/../"* && ! "$HB_NOVNC_DIR" =~ ^/+$ ]] \
            || die "HB_NOVNC_DIR=$HB_NOVNC_DIR must be an absolute path other than /, with no '..'"
        [[ -f "$HB_NOVNC_DIR/vnc.html" ]] || die "HB_NOVNC_DIR=$HB_NOVNC_DIR has no vnc.html"
        NOVNC_DIR="$HB_NOVNC_DIR"
    else
        local c
        for c in /usr/share/novnc /usr/share/webapps/novnc; do
            if [[ -f "$c/vnc.html" ]]; then NOVNC_DIR="$c"; break; fi
        done
        [[ -n "$NOVNC_DIR" ]] || MISSING+=" novnc(vnc.html)"
    fi
    [[ -z "$MISSING" ]] || die "headed mode needs:$MISSING. An admin must run once: sudo bash ${SELF%/*}/install-host.sh --user <agentd user>"
}

# live DIR: the browser of DIR is running and its port is known.
live() {
    local d="$1" pid port
    pid="$(read_file "$d/pid")"; port="$(read_file "$d/port")"
    [[ -n "$pid" && -n "$port" ]] || return 1
    is_ours "$pid" "--user-data-dir=$d/profile"
}

# mode_of DIR: headed or headless (dirs from before headed mode have no file).
mode_of() {
    local m
    m="$(read_file "$1/mode")"
    if [[ "$m" == headed ]]; then echo headed; else echo headless; fi
}

# print_summary DIR [json]. Never prints the VNC password.
print_summary() {
    local d="$1" json="${2:-}" name pid port mode display="" vport="" wport="" helpers=down
    name="${d##*/}"; pid="$(read_file "$d/pid")"; port="$(read_file "$d/port")"
    mode="$(mode_of "$d")"
    if [[ "$mode" == headed ]]; then
        display="$(read_file "$d/display")"; vport="$(read_file "$d/vnc_port")"; wport="$(read_file "$d/ws_port")"
        [[ "$vport" =~ ^[0-9]+$ ]] || vport=0
        [[ "$wport" =~ ^[0-9]+$ ]] || wport=0
        if helpers_ok "$d"; then helpers=ok; fi
    fi
    if [[ -n "$json" ]]; then
        if command -v jq >/dev/null 2>&1; then
            if [[ "$mode" == headed ]]; then
                jq -n --arg session "$name" --argjson pid "$pid" --argjson port "$port" \
                    --arg cdp "http://127.0.0.1:$port" --arg profile "$d/profile" --arg mode "$mode" \
                    --arg display ":$display" --argjson vnc_port "$vport" --argjson ws_port "$wport" --arg helpers "$helpers" \
                    '{session:$session,pid:$pid,port:$port,cdp:$cdp,profile:$profile,mode:$mode,display:$display,vnc_port:$vnc_port,ws_port:$ws_port,helpers:$helpers}'
            else
                jq -n --arg session "$name" --argjson pid "$pid" --argjson port "$port" \
                    --arg cdp "http://127.0.0.1:$port" --arg profile "$d/profile" --arg mode "$mode" \
                    '{session:$session,pid:$pid,port:$port,cdp:$cdp,profile:$profile,mode:$mode}'
            fi
        elif [[ "$mode" == headed ]]; then
            printf '{"session":"%s","pid":%s,"port":%s,"cdp":"http://127.0.0.1:%s","profile":"%s","mode":"%s","display":":%s","vnc_port":%s,"ws_port":%s,"helpers":"%s"}\n' \
                "$name" "$pid" "$port" "$port" "$d/profile" "$mode" "$display" "$vport" "$wport" "$helpers"
        else
            printf '{"session":"%s","pid":%s,"port":%s,"cdp":"http://127.0.0.1:%s","profile":"%s","mode":"%s"}\n' \
                "$name" "$pid" "$port" "$port" "$d/profile" "$mode"
        fi
    else
        printf 'session=%s\npid=%s\nport=%s\ncdp=http://127.0.0.1:%s\nprofile=%s\nmode=%s\n' \
            "$name" "$pid" "$port" "$port" "$d/profile" "$mode"
        if [[ "$mode" == headed ]]; then
            printf 'display=:%s\nvnc_port=%s\nws_port=%s\nhelpers=%s\n' "$display" "$vport" "$wport" "$helpers"
        fi
    fi
}

# assert_loopback_only PID:PORT...: every listener of each PID, or on each
# PORT (may be empty, e.g. Xvfb, which should have no TCP listener at all),
# binds 127.0.0.1. On Linux a missing ss is an error; elsewhere the check is
# skipped unless HB_FORCE_SS_CHECK=1 (test-only) and ss is on PATH.
assert_loopback_only() {
    local pids="" ports="" a bad
    for a in "$@"; do
        pids+=" pid=${a%%:*},"
        [[ -n "${a#*:}" ]] && ports+=" :${a#*:}"
    done
    if ! command -v ss >/dev/null 2>&1; then
        if is_linux; then echo "ss not found; cannot verify the CDP listener (install iproute2)"; return 1; fi
        return 0
    fi
    is_linux || [[ "${HB_FORCE_SS_CHECK:-}" == 1 ]] || return 0
    bad="$(ss -ltnp 2>/dev/null | awk -v pids="$pids" -v ports="$ports" '
        BEGIN { np = split(pids, P, " "); nq = split(ports, Q, " ") }
        NR > 1 && $4 !~ /^127\.0\.0\.1:/ {
            hit = 0
            for (i = 1; i <= np; i++) if (index($0, P[i])) hit = 1
            for (i = 1; i <= nq; i++) if (substr($4, length($4) - length(Q[i]) + 1) == Q[i]) hit = 1
            if (hit) print $4
        }')"
    if [[ -n "$bad" ]]; then
        echo "listening on $bad"
        return 1
    fi
}

# --- headed mode (Xvfb + openbox + x11vnc + websockify/noVNC) ---

# rand_alnum N: N random characters from [A-Za-z0-9].
rand_alnum() {
    local s
    s="$(LC_ALL=C tr -dc 'A-Za-z0-9' < /dev/urandom 2>/dev/null | head -c "$1" || true)"
    [[ ${#s} -eq $1 && "$s" =~ ^[A-Za-z0-9]+$ ]] || return 1
    printf '%s' "$s"
}

# free_port FROM TO: first port in FROM..TO with no TCP listener on any address.
free_port() {
    local p used
    used=" $(ss -ltn 2>/dev/null | awk 'NR > 1 { n = split($4, a, ":"); printf "%s ", a[n] }') "
    for ((p = $1; p <= $2; p++)); do
        if [[ "$used" != *" $p "* ]]; then echo "$p"; return 0; fi
    done
    return 1
}

# wait_listen PID PORT TIMEOUT: wait until ss shows PID listening on PORT.
# Returns 1 when PID exits first (port taken: retry), 2 on timeout.
wait_listen() {
    local pid="$1" port="$2" t="$3" i
    for ((i = 0; i < t * 10; i++)); do
        if ss -ltnp 2>/dev/null | awk -v pid="pid=$pid," -v port=":$port" '
            NR > 1 && index($0, pid) && substr($4, length($4) - length(port) + 1) == port { f = 1 }
            END { exit !f }'; then
            return 0
        fi
        alive "$pid" || return 1
        sleep 0.1
    done
    return 2
}

# fail_start MSG: tear down everything started so far, then die.
fail_start() {
    kill_session "$DIR"
    die "$*"
}

log_tail() { tail -n 20 "$1" 2>/dev/null || true; }

# abstract_x_socket N: the abstract socket @/tmp/.X11-unix/XN is listed in
# /proc/net/unix (HB_PROC_NET_UNIX; a missing file lists nothing). Linux X
# servers listen there too, and a private /tmp hides the socket file.
abstract_x_socket() {
    local f="${HB_PROC_NET_UNIX:-/proc/net/unix}"
    [[ -r "$f" ]] || return 1
    awk -v s="@/tmp/.X11-unix/X$1" '$NF == s { f = 1 } END { exit !f }' "$f" 2>/dev/null
}

# display_taken N LOCKDIR: a live X server owns display N: its lock file names a live
# pid, or its abstract socket is bound (even with no lock file: anti-squat).
# A lock naming a dead or garbage pid and a leftover socket file are free;
# Xvfb reclaims both.
display_taken() {
    local n="$1" lockd="$2" lockpid
    if [[ -L "$lockd/.X$n-lock" ]]; then return 0; fi
    lockpid="$(read_file "$lockd/.X$n-lock")"; lockpid="${lockpid//[[:space:]]/}"
    if [[ -n "$lockpid" ]] && alive "$lockpid"; then return 0; fi
    abstract_x_socket "$n"
}

# start_xvfb TIMEOUT: Xvfb on the first free display from 99 up, with an
# xauth cookie and no TCP. A display lost to a racer (Xvfb exits) is retried
# on the next one, up to 10 times. Sets DISPLAY_NUM.
start_xvfb() {
    local timeout="$1" x11="${HB_X11_DIR:-/tmp/.X11-unix}" lockd="${HB_X_LOCK_DIR:-/tmp}" n=99 tries pid cookie lockpid i ok old_umask
    x11="${x11%/}"; lockd="${lockd%/}"
    old_umask="$(umask)"; umask 077
    for ((tries = 0; tries < 10; tries++)); do
        while display_taken "$n" "$lockd"; do
            (( ++n < 400 )) || fail_start "no free X display from :99 to :399"
        done
        cookie="$(od -An -tx1 -N16 /dev/urandom | tr -d ' \n')"
        [[ "$cookie" =~ ^[0-9a-f]{32}$ ]] || fail_start "cannot read 16 random bytes for the X cookie"
        rm -f "$DIR/xauth"
        "$XAUTH" -q -f "$DIR/xauth" add ":$n" . "$cookie" > "$DIR/xauth.log" 2>&1 \
            || fail_start "xauth ($XAUTH) failed:
$(log_tail "$DIR/xauth.log")"
        chmod 600 "$DIR/xauth" 2>/dev/null || true
        nohup "$XVFB" ":$n" -screen 0 1280x800x24 -nolisten tcp -auth "$DIR/xauth" \
            > "$DIR/xvfb.log" 2>&1 < /dev/null &
        pid=$!
        printf '%s\n' "$pid" > "$DIR/xvfb.pid"
        wait_ours "$pid" "$DIR/xauth"
        ok=""
        for ((i = 0; i < timeout * 10; i++)); do
            # Ours once the lock file names our pid and the socket is up: the
            # file in $x11, or the abstract one (a private /tmp hides the file).
            lockpid="$(read_file "$lockd/.X$n-lock")"; lockpid="${lockpid//[[:space:]]/}"
            if [[ "$lockpid" == "$pid" ]] && { [[ -e "$x11/X$n" ]] || abstract_x_socket "$n"; }; then
                ok=1; break
            fi
            alive "$pid" || break
            sleep 0.1
        done
        if [[ -n "$ok" ]] && alive "$pid"; then
            DISPLAY_NUM="$n"
            printf '%s\n' "$n" > "$DIR/display"
            umask "$old_umask"
            return 0
        fi
        alive "$pid" && fail_start "Xvfb ($XVFB) did not start display :$n within ${timeout}s. Log tail:
$(log_tail "$DIR/xvfb.log")"
        n=$((n + 1))
    done
    fail_start "Xvfb ($XVFB) failed on 10 displays. Log tail:
$(log_tail "$DIR/xvfb.log")"
}

# start_listener NAME PIDFILE LOG MARKER LO HI TIMEOUT: run the command in
# LAUNCH (an array; the literal word @PORT@ is replaced by the chosen port) on
# the first free loopback port in LO..HI. MARKER is a word of its command
# line (see wait_ours). A port lost to a racer (the process exits) is retried
# on a higher one, up to 5 times. Sets LISTEN_PORT.
start_listener() {
    local name="$1" pidfile="$2" log="$3" marker="$4" lo="$5" hi="$6" timeout="$7" tries port pid rc a argv
    for ((tries = 0; tries < 5; tries++)); do
        port="$(free_port "$lo" "$hi")" || fail_start "no free port for $name in $lo-$hi"
        argv=()
        for a in "${LAUNCH[@]}"; do argv+=("${a//@PORT@/$port}"); done
        nohup "${argv[@]}" >> "$log" 2>&1 < /dev/null &
        pid=$!
        printf '%s\n' "$pid" > "$DIR/$pidfile"
        wait_ours "$pid" "$marker"
        rc=0; wait_listen "$pid" "$port" "$timeout" || rc=$?
        if (( rc == 0 )); then LISTEN_PORT="$port"; return 0; fi
        (( rc == 2 )) && fail_start "$name did not listen on 127.0.0.1:$port within ${timeout}s. Log tail:
$(log_tail "$log")"
        lo=$((port + 1))
    done
    fail_start "$name exited on 5 ports. Log tail:
$(log_tail "$log")"
}

# start_headed_helpers TIMEOUT: x11vnc on display DISPLAY_NUM (password file,
# -localhost, no IPv6), then websockify serving noVNC. Sets VNC_PORT, WS_PORT.
start_headed_helpers() {
    local timeout="$1" pw old_umask
    old_umask="$(umask)"; umask 077
    pw="$(rand_alnum 8)" || fail_start "cannot generate the VNC password"
    printf '%s\n' "$pw" > "$DIR/vncpass"
    chmod 600 "$DIR/vncpass"
    # -noipv6 stops only x11vnc's own IPv6 socket. -localhost also hands
    # libvncserver "-listenv6 localhost", and libvncserver's IPv6 port defaults
    # to 5900 whatever -rfbport says, so it would bind [::1]:5900.
    # -rfbportv6 0 (passed through to libvncserver) turns that listener off.
    LAUNCH=("$X11VNC" -display ":$DISPLAY_NUM" -auth "$DIR/xauth" -localhost -noipv6
        -rfbportv6 0 -rfbport @PORT@ -passwdfile "$DIR/vncpass" -forever -shared -quiet)
    start_listener x11vnc x11vnc.pid "$DIR/x11vnc.log" "$DIR/vncpass" 5900 5999 "$timeout"
    VNC_PORT="$LISTEN_PORT"
    printf '%s\n' "$VNC_PORT" > "$DIR/vnc_port"
    refresh_lock
    LAUNCH=("$WEBSOCKIFY" --web "$NOVNC_DIR" --log-file "$DIR/websockify.log"
        "127.0.0.1:@PORT@" "127.0.0.1:$VNC_PORT")
    start_listener websockify websockify.pid "$DIR/websockify.log" "$DIR/websockify.log" 6080 6179 "$timeout"
    WS_PORT="$LISTEN_PORT"
    printf '%s\n' "$WS_PORT" > "$DIR/ws_port"
    umask "$old_umask"
}

# start_wm: openbox on display DISPLAY_NUM. Without a window manager GTK
# dialogs (the file chooser included) are drawn without their Open/Cancel
# buttons, so a human cannot finish a file pick over noVNC. openbox runs with
# a per-session config file, which is also its kill-safety marker.
# Locked down for a VNC user: an empty root menu of its own, XDG config dirs
# that point into the session (menu.xml and autostart are looked up there, so
# no system one is read; the data dirs keep /usr/share for themes), no
# session manager or D-Bus. Its built-in bindings are only focus, raise,
# lower, Alt-Tab and Alt-F4; none opens a menu or runs a program.
start_wm() {
    local pid i old_umask ready=""
    old_umask="$(umask)"; umask 077
    mkdir -p "$DIR/home/.local/share"
    printf '%s\n' '<?xml version="1.0" encoding="UTF-8"?>' \
        '<openbox_menu xmlns="http://openbox.org/3.4/menu"><menu id="root-menu" label=""/></openbox_menu>' \
        > "$DIR/openbox-menu.xml"
    printf '%s\n' '<?xml version="1.0" encoding="UTF-8"?>' \
        '<openbox_config xmlns="http://openbox.org/3.4/rc">' \
        "  <menu><file>$DIR/openbox-menu.xml</file></menu>" \
        '</openbox_config>' > "$DIR/openbox-rc.xml"
    HOME="$DIR/home" XDG_CONFIG_HOME="$DIR/home/.config" XDG_CACHE_HOME="$DIR/home/.cache" \
        nohup env -u SESSION_MANAGER -u DBUS_SESSION_BUS_ADDRESS -u XDG_RUNTIME_DIR \
        "DISPLAY=:$DISPLAY_NUM" "XAUTHORITY=$DIR/xauth" \
        "XDG_CONFIG_DIRS=$DIR/home/.config" "XDG_DATA_HOME=$DIR/home/.local/share" \
        "XDG_DATA_DIRS=$DIR/home/.local/share:/usr/local/share:/usr/share" \
        "$OPENBOX" --sm-disable --config-file "$DIR/openbox-rc.xml" \
        >> "$DIR/openbox.log" 2>&1 < /dev/null &
    pid=$!
    printf '%s\n' "$pid" > "$DIR/openbox.pid"
    umask "$old_umask"
    wait_ours "$pid" "$DIR/openbox-rc.xml"
    # Ready once the root window names a WM (_NET_SUPPORTING_WM_CHECK, via
    # xprop when installed), or, without xprop, once openbox has survived
    # half a second on the display.
    for ((i = 0; i < 50; i++)); do
        alive "$pid" || fail_start "openbox ($OPENBOX) exited on display :$DISPLAY_NUM. Log tail:
$(log_tail "$DIR/openbox.log")"
        if [[ -n "$XPROP" ]]; then
            if LC_ALL=C DISPLAY=":$DISPLAY_NUM" XAUTHORITY="$DIR/xauth" "$XPROP" -root _NET_SUPPORTING_WM_CHECK 2>/dev/null \
                | grep -q 'window id'; then ready=1; break; fi
        elif (( i >= 5 )); then
            ready=1; break
        fi
        sleep 0.1
    done
    [[ -n "$ready" ]] || fail_start "openbox ($OPENBOX) did not manage display :$DISPLAY_NUM within 5s. Log tail:
$(log_tail "$DIR/openbox.log")"
}

# refresh_lock: touch the start lock between slow phases, so a waiter sees a
# start that is making progress and does not steal its lock as stale.
refresh_lock() { if [[ -n "$LOCK" ]]; then touch "$LOCK" 2>/dev/null || true; fi; }

release_lock() { if [[ -n "$LOCK" ]]; then rmdir "$LOCK" 2>/dev/null || true; fi; LOCK=""; }

# lock_session TIMEOUT: serialise start per session with a mkdir lock. A lock
# not touched for TIMEOUT+10s is stale: it is renamed away (atomic, so only
# one waiter steals it) and removed. A headed start, whose phases each wait up
# to TIMEOUT, touches it after Xvfb, Chromium and x11vnc (refresh_lock). A
# waiter gives up after TIMEOUT+HB_LOCK_GRACE seconds.
lock_session() {
    local l="$STATE_ROOT/.$SESSION.lock" stale=$(( $1 + 10 )) grace="${HB_LOCK_GRACE:-15}" deadline m said=""
    is_uint "$grace" || die "HB_LOCK_GRACE must be a positive integer"
    deadline=$(( $(date +%s) + $1 + grace ))
    while ! mkdir "$l" 2>/dev/null; do
        if [[ ! -e "$l" ]]; then
            # The holder may have released it between our mkdir and the check.
            # Retry once; only a lock that still cannot be made is fatal.
            mkdir "$l" 2>/dev/null && break
            [[ -e "$l" ]] || die "cannot create lock $l (permissions, read-only or full disk?)"
        fi
        if [[ -z "$said" ]]; then
            echo "browser.sh: waiting for lock $l (another start of $SESSION is running)" >&2
            said=1
        fi
        (( $(date +%s) < deadline )) || die "timed out after $(( $1 + grace ))s waiting for lock $l"
        if m="$(mtime "$l" 2>/dev/null)" && (( $(date +%s) - m > stale )); then
            # Re-check just before stealing, then rename it away atomically.
            if m="$(mtime "$l" 2>/dev/null)" && (( $(date +%s) - m > stale )) \
                && mv "$l" "$l.stale.$$" 2>/dev/null; then
                echo "browser.sh: removed stale lock $l" >&2
                rmdir "$l.stale.$$" 2>/dev/null || true
                continue
            fi
        fi
        sleep 0.1
    done
    LOCK="$l"
    trap release_lock EXIT
}

cmd_start() {
    local json="" a want=""
    case "${HB_HEADED:-}" in
        "") ;;
        1) want=headed ;;
        0) want=headless ;;
        *) die "HB_HEADED must be 1 (headed) or 0 (headless)" ;;
    esac
    for a in "$@"; do
        case "$a" in
            --json) json=1 ;;
            --headed) want=headed ;;
            *) die "start: unknown option '$a'" ;;
        esac
    done
    resolve_session
    find_chromium

    local timeout="${HB_START_TIMEOUT:-20}" interval="${HB_WATCHDOG_INTERVAL:-5}"
    is_uint "$timeout" || die "HB_START_TIMEOUT must be a positive integer"
    is_uint "$interval" || die "HB_WATCHDOG_INTERVAL must be a positive integer"

    ensure_root
    # agentd's Destroy SIGKILLs Chromium and the watchdog together, so nothing
    # removes that session's dir. Sweep leftovers here (best effort).
    ( cmd_sweep ) >&2 || true

    lock_session "$timeout"
    if live "$DIR"; then
        # Reuse only a browser of the requested mode. A plain start (no
        # --headed, HB_HEADED unset) reuses either.
        local have
        have="$(mode_of "$DIR")"
        if [[ -n "$want" && "$want" != "$have" ]]; then
            local hv=0
            [[ "$want" == headed ]] && hv=1
            die "session $SESSION already runs a $have browser, not $want. Run browser.sh stop first. The Playwright MCP stays bound to the old browser's CDP port: for MCP use, set HB_HEADED=$hv in the profile's MCP \"env\" object and start a new session."
        fi
        # Still reused: the Playwright MCP is bound to this browser's CDP port.
        if [[ "$have" == headed ]] && ! helpers_ok "$DIR"; then
            echo "browser.sh: WARNING: headed-mode helpers (Xvfb, openbox, x11vnc, websockify) of $SESSION are not all running; takeover will fail. Run browser.sh stop, then browser.sh start --headed." >&2
        fi
        print_summary "$DIR" "$json"
        return 0
    fi
    local headed=""
    [[ "$want" == headed ]] && headed=1
    # A healthy headed browser is reused above even if a tool vanished since;
    # a new headed start with a missing tool fails here, before anything starts.
    if [[ -n "$headed" ]]; then find_headed_tools; fi
    resolve_owner

    # Clean stale state from an earlier run.
    if [[ -e "$DIR" || -L "$DIR" ]]; then kill_session "$DIR"; fi
    umask 077
    mkdir -p "$DIR/profile" "$DIR/home/.config" "$DIR/home/.cache"
    # Owner first, so a concurrent sweep sees a live owner while Chromium starts.
    printf '%s\n' "$OWNER" > "$DIR/owner"
    if [[ -n "$headed" ]]; then echo headed; else echo headless; fi > "$DIR/mode"

    local args=() xenv=()
    if [[ -n "$headed" ]]; then
        start_xvfb "$timeout"
        start_wm
        refresh_lock
        # The window is placed at 0,0 and sized to the screen.
        args+=(--ozone-platform=x11 "--window-position=0,0" "--window-size=1280,800")
        xenv+=("DISPLAY=:$DISPLAY_NUM" "XAUTHORITY=$DIR/xauth")
    else
        args+=(--headless=new)
    fi
    args+=(
        --remote-debugging-address=127.0.0.1
        --remote-debugging-port=0
        "--user-data-dir=$DIR/profile"
        --no-first-run --no-default-browser-check --disable-gpu
        --disable-dev-shm-usage --disable-background-networking --disable-sync
        --disable-crash-reporter --password-store=basic --use-mock-keychain
    )
    if [[ "${HB_NO_SANDBOX:-}" == 1 ]]; then
        echo "browser.sh: WARNING: HB_NO_SANDBOX=1, Chromium runs without its sandbox. Browse trusted QA URLs only." >&2
        args+=(--no-sandbox)
    fi
    args+=(about:blank)

    # No setsid: Chromium stays in the caller's process group so agentd's
    # Destroy reaps it. ProtectHome hides the real $HOME, so give it its own.
    # Headed mode adds DISPLAY and XAUTHORITY through env(1), which execs
    # Chromium in place, so $! is still Chromium's pid.
    local launch=("$CHROMIUM")
    if [[ -n "$headed" ]]; then launch=(env "${xenv[@]}" "$CHROMIUM"); fi
    HOME="$DIR/home" XDG_CONFIG_HOME="$DIR/home/.config" XDG_CACHE_HOME="$DIR/home/.cache" \
        nohup "${launch[@]}" "${args[@]}" > "$DIR/chromium.log" 2>&1 < /dev/null &
    local pid=$! port="" i
    printf '%s\n' "$pid" > "$DIR/pid"

    for ((i = 0; i < timeout * 10; i++)); do
        if [[ -f "$DIR/profile/DevToolsActivePort" ]]; then
            port="$(read_file "$DIR/profile/DevToolsActivePort")"
            [[ "$port" =~ ^[0-9]+$ ]] && break
            port=""
        fi
        if ! alive "$pid"; then break; fi
        sleep 0.1
    done
    if [[ -z "$port" ]]; then
        local why="did not write DevToolsActivePort within ${timeout}s"
        alive "$pid" || why="exited during startup"
        local tail_out hint=""
        tail_out="$(tail -n 20 "$DIR/chromium.log" 2>/dev/null || true)"
        if grep -Eiq "$SANDBOX_FAIL_RE" "$DIR/chromium.log" 2>/dev/null; then
            hint=$'\nThe Chromium sandbox could not start. See "Troubleshooting" in the headless-browser SKILL.md (AppArmor user namespaces); HB_NO_SANDBOX=1 is a last resort.'
        fi
        kill_session "$DIR"
        die "Chromium ($CHROMIUM) $why. Log tail:
$tail_out$hint"
    fi

    printf '%s\n' "$port" > "$DIR/port"
    refresh_lock

    local bad
    if [[ -n "$headed" ]]; then
        start_headed_helpers "$timeout"
        if ! bad="$(assert_loopback_only "$pid:$port" "$(read_file "$DIR/x11vnc.pid"):$VNC_PORT" \
            "$(read_file "$DIR/websockify.pid"):$WS_PORT" "$(read_file "$DIR/xvfb.pid"):" \
            "$(read_file "$DIR/openbox.pid"):")"; then
            kill_session "$DIR"
            die "CDP, VNC, websockify, Xvfb or openbox listener not loopback-only ($bad); killed the browser and its helpers"
        fi
    elif ! bad="$(assert_loopback_only "$pid:$port")"; then
        kill_session "$DIR"
        die "CDP listener not loopback-only ($bad); killed the browser"
    fi

    nohup "$BASH" "$SELF" __watchdog "$DIR" "$OWNER" "$pid" "$interval" > /dev/null 2>&1 < /dev/null &
    printf '%s\n' "$!" > "$DIR/watchdog.pid"

    print_summary "$DIR" "$json"
}

# __watchdog DIR OWNER PID INTERVAL (internal). When Chromium dies the dir
# stays (status says not running; the next start cleans it), but headed-mode
# helpers are stopped with it.
cmd_watchdog() {
    local d="$1" owner="$2" pid="$3" interval="$4" sl=""
    trap '[[ -n "$sl" ]] && kill "$sl" 2>/dev/null; exit 0' TERM
    while true; do
        sleep "$interval" & sl=$!
        wait "$sl" || true
        sl=""
        if ! alive "$owner"; then
            [[ -d "$d" ]] && kill_session "$d" skip-watchdog
            exit 0
        fi
        if ! alive "$pid"; then
            [[ -d "$d" ]] && stop_helpers "$d"
            exit 0
        fi
    done
}

cmd_stop() {
    resolve_session
    [[ -e "$DIR" || -L "$DIR" ]] || return 0
    kill_session "$DIR"
    echo "stopped $SESSION"
}

cmd_status() {
    local json="" a
    for a in "$@"; do
        case "$a" in
            --json) json=1 ;;
            *) die "status: unknown option '$a'" ;;
        esac
    done
    resolve_session
    if live "$DIR"; then
        print_summary "$DIR" "$json"
        return 0
    fi
    echo "not running"
    return 1
}

# safe_url URL: scheme://host for http(s) pages, "non-http page" for any
# other scheme. Paths, queries and fragments can carry tokens (OAuth codes,
# /reset/<token>), so they are dropped. At most 200 characters.
safe_url() {
    local u="${1//[[:cntrl:]]/}" scheme rest auth
    [[ -n "$u" ]] || return 0
    scheme="${u%%:*}"
    scheme="$(printf '%s' "$scheme" | tr '[:upper:]' '[:lower:]')"
    if [[ "$u" != *://* || ( "$scheme" != http && "$scheme" != https ) ]]; then
        printf 'non-http page'
        return 0
    fi
    rest="${u#*://}"
    auth="${rest%%[/?#]*}"
    auth="${auth##*@}"
    u="$scheme://$auth"
    printf '%s' "${u:0:200}"
}

cmd_takeover() {
    local reason="a step in the browser needs a human"
    while (($#)); do
        case "$1" in
            --reason) [[ $# -ge 2 ]] || die "--reason needs a value"; reason="$2"; shift 2 ;;
            --reason=*) reason="${1#--reason=}"; shift ;;
            *) die "takeover: unknown option '$1'" ;;
        esac
    done
    reason="${reason//[[:cntrl:]]/}"
    [[ -n "$reason" ]] || reason="a step in the browser needs a human"
    local host lport
    host="${HB_SSH_HOST:-$(hostname -s)}"
    [[ "$host" =~ $SSH_HOST_RE ]] || die "invalid HB_SSH_HOST '$host'"
    # Default local port: 9333 (CDP) headless, 6080 (noVNC) headed.
    lport="${HB_LOCAL_PORT:-9333}"
    if [[ ! "$lport" =~ ^[0-9]+$ ]] || (( 10#$lport < 1024 || 10#$lport > 65535 )); then
        die "HB_LOCAL_PORT must be an integer from 1024 to 65535"
    fi
    lport=$((10#$lport))

    resolve_session
    live "$DIR" || die "no live browser for session $SESSION; run browser.sh start first"
    local port url="" list mode wport pw
    mode="$(mode_of "$DIR")"
    if [[ "$mode" == headed ]]; then
        [[ -n "${HB_LOCAL_PORT:-}" ]] || lport=6080
        wport="$(read_file "$DIR/ws_port")"; pw="$(read_file "$DIR/vncpass")"
        if ! [[ "$wport" =~ ^[0-9]+$ && "$pw" =~ ^[A-Za-z0-9]+$ ]] || ! helpers_ok "$DIR"; then
            die "headed-mode helpers (Xvfb, openbox, x11vnc, websockify) are not running for session $SESSION; run browser.sh stop, then browser.sh start --headed"
        fi
    fi
    port="$(read_file "$DIR/port")"
    if command -v curl >/dev/null 2>&1 \
        && list="$(curl -fsS --max-time 2 "http://127.0.0.1:$port/json/list" 2>/dev/null)"; then
        if command -v jq >/dev/null 2>&1; then
            url="$(printf '%s' "$list" | jq -r '[.[] | select(.type == "page")][0].url // empty' 2>/dev/null || true)"
        else
            url="$(printf '%s' "$list" | tr ',' '\n' | sed -n 's/^[[:space:]]*"url":[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
        fi
        url="$(safe_url "$url")"
    fi
    echo "NEEDS HUMAN: $reason"
    if [[ "$mode" == headed ]]; then
        echo "1. On your Mac: ssh -N -L 127.0.0.1:$lport:127.0.0.1:$wport -- $host"
        echo "2. Open http://localhost:$lport/vnc.html?autoconnect=1&resize=scale and enter the VNC password when asked:"
        echo "   VNC password: $pw"
        if [[ -n "$url" ]]; then
            echo "3. Do the step in the browser window ($url); file pickers, popups and dialogs show there. Then tell the agent \"continue\""
        else
            echo "3. Do the step in the browser window; file pickers, popups and dialogs show there. Then tell the agent \"continue\""
        fi
        echo "4. When done, close the tab and the tunnel (Ctrl-C in the ssh terminal)"
        return 0
    fi
    echo "1. On your Mac: ssh -N -L 127.0.0.1:$lport:127.0.0.1:$port -- $host"
    echo "2. Open chrome://inspect/#devices in Chrome, click Configure..., add localhost:$lport"
    if [[ -n "$url" ]]; then
        echo "3. Under Remote Target, click \"inspect\" on the page ($url)"
    else
        echo "3. Under Remote Target, click \"inspect\" on the page"
    fi
    echo "4. Do the step in the DevTools screencast, then tell the agent \"continue\""
    echo "5. When done, close the tunnel (Ctrl-C in the ssh terminal)"
}

cmd_sweep() {
    [[ -e "$STATE_ROOT" || -L "$STATE_ROOT" ]] || return 0
    require_root
    local d name owner m lock_max=50
    if is_uint "${HB_START_TIMEOUT:-20}"; then lock_max=$(( 10#${HB_START_TIMEOUT:-20} + 30 )); fi
    # Leftover start locks (older than HB_START_TIMEOUT+30s) and stolen ones.
    for d in "$STATE_ROOT"/.*.lock "$STATE_ROOT"/.*.lock.stale.*; do
        [[ -d "$d" && ! -L "$d" ]] || continue
        if [[ "$d" != *.lock.stale.* ]]; then
            m="$(mtime "$d" 2>/dev/null)" || continue
            (( $(date +%s) - m > lock_max )) || continue
        fi
        rmdir "$d" 2>/dev/null && echo "removed lock ${d##*/}"
    done
    for d in "$STATE_ROOT"/*; do
        [[ -L "$d" ]] && continue
        [[ -d "$d" ]] || continue
        name="${d##*/}"
        valid_name "$name" || continue
        owner="$(read_file "$d/owner")"
        if [[ -n "$owner" ]] && alive "$owner"; then continue; fi
        # No owner yet and modified under a minute ago: a start may be writing it.
        if [[ -z "$owner" && -n "$(find "$d" -maxdepth 0 -mmin -1 2>/dev/null)" ]]; then continue; fi
        kill_session "$d"
        echo "removed $name (owner ${owner:-missing} gone)"
    done
}

main() {
    local cmd="${1:-}"
    [[ $# -gt 0 ]] && shift
    case "$cmd" in
        start) cmd_start "$@" ;;
        stop) cmd_stop "$@" ;;
        status) cmd_status "$@" ;;
        takeover) cmd_takeover "$@" ;;
        sweep) cmd_sweep "$@" ;;
        __watchdog) cmd_watchdog "$@" ;;
        *) echo "usage: browser.sh <start|stop|status|takeover|sweep> [options]" >&2; exit 2 ;;
    esac
}

main "$@"
