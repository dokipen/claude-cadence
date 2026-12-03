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
# See ../SKILL.md.
set -euo pipefail

# Builtins only up to the Chromium lookup, so a failed lookup needs no tools.
SELF="${BASH_SOURCE[0]}"
[[ "$SELF" == /* ]] || SELF="$PWD/$SELF"

STATE_ROOT="${HB_STATE_ROOT:-/var/lib/agentd/browsers}"
STATE_ROOT="${STATE_ROOT%/}"
SESSION_RE='^[A-Za-z0-9._-]+$'

die() { echo "browser.sh: $*" >&2; exit 1; }
log() { echo "browser.sh: $*" >&2; }

is_uint() { [[ "$1" =~ ^[0-9]+$ ]] && (( 10#$1 > 0 )); }

valid_name() {
    [[ "$1" =~ $SESSION_RE && "$1" != *..* && "$1" != "." ]]
}

# alive PID: running and not a zombie.
alive() {
    local p="$1" st
    is_uint "$p" || return 1
    kill -0 "$p" 2>/dev/null || return 1
    st="$(ps -o stat= -p "$p" 2>/dev/null)" || return 1
    [[ "$st" != *Z* ]]
}

# cmdline PID: the process's command line, space-separated.
cmdline() {
    local p="$1"
    if [[ "$OSTYPE" == linux* && -r "/proc/$p/cmdline" ]]; then
        tr '\0' ' ' < "/proc/$p/cmdline" 2>/dev/null || true
    else
        ps -o command= -p "$p" 2>/dev/null || true
    fi
}

# is_ours PID NEEDLE: PID is alive and its command line contains NEEDLE.
is_ours() {
    alive "$1" || return 1
    [[ "$(cmdline "$1")" == *"$2"* ]]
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

session_dir() { printf '%s/%s' "$STATE_ROOT" "$1"; }

# safe_rm DIR: remove DIR only when it is exactly STATE_ROOT/<valid name>.
safe_rm() {
    local d="$1" name
    [[ -n "$STATE_ROOT" && "$STATE_ROOT" != "/" ]] || die "refusing to remove under state root '$STATE_ROOT'"
    [[ -n "$d" && "$d" != "$STATE_ROOT" && "$d" == "$STATE_ROOT/"* ]] || die "refusing to remove '$d'"
    name="${d#"$STATE_ROOT/"}"
    valid_name "$name" || die "refusing to remove '$d'"
    rm -rf -- "$d"
}

# kill_session DIR [skip-watchdog]: stop the watchdog and browser of DIR if
# their pids still belong to it, then remove DIR.
kill_session() {
    local d="$1" skip_wd="${2:-}" wd pid
    if [[ -z "$skip_wd" ]]; then
        wd="$(read_file "$d/watchdog.pid")"
        if [[ -n "$wd" ]] && is_ours "$wd" "__watchdog $d "; then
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
    DIR="$(session_dir "$SESSION")"
}

resolve_owner() {
    local o="${HB_OWNER_PID:-}"
    if [[ -z "$o" ]]; then
        if [[ "$OSTYPE" == linux* ]]; then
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
# 127.0.0.1. Skipped quietly when ss is absent (e.g. macOS).
assert_loopback_only() {
    local pid="$1" port="$2" bad
    command -v ss >/dev/null 2>&1 || return 0
    bad="$(ss -ltnp 2>/dev/null | awk -v pid="pid=$pid," -v port=":$port" '
        NR > 1 && (index($0, pid) || substr($4, length($4) - length(port) + 1) == port) \
            && $4 !~ /^127\.0\.0\.1:/ { print $4 }')"
    if [[ -n "$bad" ]]; then
        echo "$bad"
        return 1
    fi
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
    if live "$DIR"; then
        print_summary "$DIR" "$json"
        return 0
    fi
    find_chromium
    resolve_owner

    local timeout="${HB_START_TIMEOUT:-20}" interval="${HB_WATCHDOG_INTERVAL:-5}"
    is_uint "$timeout" || die "HB_START_TIMEOUT must be a positive integer"
    is_uint "$interval" || die "HB_WATCHDOG_INTERVAL must be a positive integer"

    # Clean stale state from an earlier run.
    if [[ -e "$DIR" ]]; then kill_session "$DIR"; fi
    mkdir -p "$STATE_ROOT"
    umask 077
    mkdir -p "$DIR/profile"
    # Owner first, so a concurrent sweep sees a live owner while Chromium starts.
    printf '%s\n' "$OWNER" > "$DIR/owner"

    local args=(
        --headless=new
        --remote-debugging-address=127.0.0.1
        --remote-debugging-port=0
        "--user-data-dir=$DIR/profile"
        --no-first-run --no-default-browser-check --disable-gpu
        --disable-dev-shm-usage --disable-background-networking --disable-sync
        --password-store=basic --use-mock-keychain
    )
    if [[ "${HB_NO_SANDBOX:-}" == 1 ]]; then args+=(--no-sandbox); fi
    args+=(about:blank)

    # No setsid: Chromium stays in the caller's process group so agentd's
    # Destroy reaps it.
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
        if grep -qi sandbox "$DIR/chromium.log" 2>/dev/null; then
            hint=$'\nThe log mentions the sandbox. If the host forbids it (e.g. systemd NoNewPrivileges), retry with HB_NO_SANDBOX=1.'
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

# __watchdog DIR OWNER PID INTERVAL (internal). The trailing space in the
# "__watchdog DIR " needle used by kill_session relies on OWNER following DIR.
cmd_watchdog() {
    local d="$1" owner="$2" pid="$3" interval="$4" sl=""
    trap '[[ -n "$sl" ]] && kill "$sl" 2>/dev/null; exit 0' TERM INT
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
    [[ -e "$DIR" ]] || return 0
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

cmd_takeover() {
    local reason="a step in the browser needs a human"
    while (($#)); do
        case "$1" in
            --reason) [[ $# -ge 2 ]] || die "--reason needs a value"; reason="$2"; shift 2 ;;
            --reason=*) reason="${1#--reason=}"; shift ;;
            *) die "takeover: unknown option '$1'" ;;
        esac
    done
    resolve_session
    live "$DIR" || die "no live browser for session $SESSION; run browser.sh start first"
    local port host lport url="" list
    port="$(read_file "$DIR/port")"
    host="${HB_SSH_HOST:-$(hostname -s)}"
    lport="${HB_LOCAL_PORT:-9333}"
    if command -v curl >/dev/null 2>&1 \
        && list="$(curl -fsS --max-time 2 "http://127.0.0.1:$port/json/list" 2>/dev/null)"; then
        if command -v jq >/dev/null 2>&1; then
            url="$(printf '%s' "$list" | jq -r '[.[] | select(.type == "page")][0].url // empty' 2>/dev/null || true)"
        else
            url="$(printf '%s' "$list" | tr ',' '\n' | sed -n 's/^[[:space:]]*"url":[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
        fi
    fi
    echo "NEEDS HUMAN: $reason"
    echo "1. On your Mac: ssh -N -L $lport:127.0.0.1:$port $host"
    echo "2. Open chrome://inspect/#devices in Chrome, click Configure..., add localhost:$lport"
    if [[ -n "$url" ]]; then
        echo "3. Under Remote Target, click \"inspect\" on the page ($url)"
    else
        echo "3. Under Remote Target, click \"inspect\" on the page"
    fi
    echo "4. Do the step in the DevTools screencast, then tell the agent \"continue\""
}

cmd_sweep() {
    [[ -d "$STATE_ROOT" ]] || return 0
    local d name owner
    for d in "$STATE_ROOT"/*; do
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
