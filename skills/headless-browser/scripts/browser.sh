#!/usr/bin/env bash
# Per-session headless Chromium for agentd sessions on Linux hosts.
# CDP listens on 127.0.0.1 only; the profile is throwaway.
#
# Usage: browser.sh <start|stop|status|takeover|sweep> [options]
#   start [--json]               launch (or reuse) this session's browser
#   stop                         kill the browser and remove its state dir
#   status [--json]              print the summary; exit 1 when not running
#   takeover [--reason "text"]   print SSH-tunnel steps for a human
#   sweep                        remove browsers whose owner process is gone
#                                (dirs with no owner file are kept for 60s)
#
# Env: HB_STATE_ROOT, HB_SESSION (default $AGENTD_SESSION_ID), HB_CHROMIUM,
#      PLAYWRIGHT_BROWSERS_PATH, HB_OWNER_PID, HB_SSH_HOST, HB_LOCAL_PORT,
#      HB_NO_SANDBOX, HB_START_TIMEOUT, HB_WATCHDOG_INTERVAL.
# Test-only: HB_FORCE_SS_CHECK=1 runs the ss loopback check on any OS when ss
#      is on PATH (the tests stub ss on macOS). HB_LOCK_GRACE (default 15) is
#      how many seconds past HB_START_TIMEOUT start waits for the session lock;
#      the tests shorten it.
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

# kill_session DIR [skip-watchdog]: stop the watchdog and browser of DIR if
# their pids still belong to it, then remove DIR.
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

# live DIR: the browser of DIR is running and its port is known.
live() {
    local d="$1" pid port
    pid="$(read_file "$d/pid")"; port="$(read_file "$d/port")"
    [[ -n "$pid" && -n "$port" ]] || return 1
    is_ours "$pid" "--user-data-dir=$d/profile"
}

print_summary() { # dir json?
    local d="$1" json="${2:-}" name pid port
    name="${d##*/}"; pid="$(read_file "$d/pid")"; port="$(read_file "$d/port")"
    if [[ -n "$json" ]]; then
        if command -v jq >/dev/null 2>&1; then
            jq -n --arg session "$name" --argjson pid "$pid" --argjson port "$port" \
                --arg cdp "http://127.0.0.1:$port" --arg profile "$d/profile" \
                '{session:$session,pid:$pid,port:$port,cdp:$cdp,profile:$profile}'
        else
            printf '{"session":"%s","pid":%s,"port":%s,"cdp":"http://127.0.0.1:%s","profile":"%s"}\n' \
                "$name" "$pid" "$port" "$port" "$d/profile"
        fi
    else
        printf 'session=%s\npid=%s\nport=%s\ncdp=http://127.0.0.1:%s\nprofile=%s\n' \
            "$name" "$pid" "$port" "$port" "$d/profile"
    fi
}

# assert_loopback_only PID PORT: every listener of PID or on PORT binds
# 127.0.0.1. On Linux a missing ss is an error; elsewhere the check is skipped
# unless HB_FORCE_SS_CHECK=1 (test-only) and ss is on PATH.
assert_loopback_only() {
    local pid="$1" port="$2" bad
    if ! command -v ss >/dev/null 2>&1; then
        if is_linux; then echo "ss not found; cannot verify the CDP listener (install iproute2)"; return 1; fi
        return 0
    fi
    is_linux || [[ "${HB_FORCE_SS_CHECK:-}" == 1 ]] || return 0
    bad="$(ss -ltnp 2>/dev/null | awk -v pid="pid=$pid," -v port=":$port" '
        NR > 1 && (index($0, pid) || substr($4, length($4) - length(port) + 1) == port) \
            && $4 !~ /^127\.0\.0\.1:/ { print $4 }')"
    if [[ -n "$bad" ]]; then
        echo "listening on $bad"
        return 1
    fi
}

release_lock() { if [[ -n "$LOCK" ]]; then rmdir "$LOCK" 2>/dev/null || true; fi; LOCK=""; }

# lock_session TIMEOUT: serialise start per session with a mkdir lock. A lock
# older than TIMEOUT+10s is stale: it is renamed away (atomic, so only one
# waiter steals it) and removed. Gives up after TIMEOUT+HB_LOCK_GRACE seconds.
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
    local json="" a
    for a in "$@"; do
        case "$a" in
            --json) json=1 ;;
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
        print_summary "$DIR" "$json"
        return 0
    fi
    resolve_owner

    # Clean stale state from an earlier run.
    if [[ -e "$DIR" || -L "$DIR" ]]; then kill_session "$DIR"; fi
    umask 077
    mkdir -p "$DIR/profile" "$DIR/home/.config" "$DIR/home/.cache"
    # Owner first, so a concurrent sweep sees a live owner while Chromium starts.
    printf '%s\n' "$OWNER" > "$DIR/owner"

    local args=(
        --headless=new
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
    HOME="$DIR/home" XDG_CONFIG_HOME="$DIR/home/.config" XDG_CACHE_HOME="$DIR/home/.cache" \
        nohup "$CHROMIUM" "${args[@]}" > "$DIR/chromium.log" 2>&1 < /dev/null &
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

    local bad
    if ! bad="$(assert_loopback_only "$pid" "$port")"; then
        kill_session "$DIR"
        die "CDP listener not loopback-only ($bad); killed the browser"
    fi

    nohup "$BASH" "$SELF" __watchdog "$DIR" "$OWNER" "$pid" "$interval" > /dev/null 2>&1 < /dev/null &
    printf '%s\n' "$!" > "$DIR/watchdog.pid"

    print_summary "$DIR" "$json"
}

# __watchdog DIR OWNER PID INTERVAL (internal).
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
        alive "$pid" || exit 0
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

# safe_url URL: scheme://host for http(s) pages, "(non-http page)" for any
# other scheme. Paths, queries and fragments can carry tokens (OAuth codes,
# /reset/<token>), so they are dropped. At most 200 characters.
safe_url() {
    local u="${1//[[:cntrl:]]/}" scheme rest auth
    [[ -n "$u" ]] || return 0
    scheme="${u%%:*}"
    scheme="$(printf '%s' "$scheme" | tr '[:upper:]' '[:lower:]')"
    if [[ "$u" != *://* || ( "$scheme" != http && "$scheme" != https ) ]]; then
        printf '(non-http page)'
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
    lport="${HB_LOCAL_PORT:-9333}"
    if [[ ! "$lport" =~ ^[0-9]+$ ]] || (( 10#$lport < 1024 || 10#$lport > 65535 )); then
        die "HB_LOCAL_PORT must be an integer from 1024 to 65535"
    fi
    lport=$((10#$lport))

    resolve_session
    live "$DIR" || die "no live browser for session $SESSION; run browser.sh start first"
    local port url="" list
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
