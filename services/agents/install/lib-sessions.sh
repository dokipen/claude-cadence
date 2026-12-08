#!/usr/bin/env bash
# Shared helpers for detecting live agentd sessions before a restart.
# Sourced by deploy.sh and install.sh; the functions are also shipped to remote
# hosts over ssh via `declare -f`, so they must be self-contained and must not
# depend on any other function or variable in the calling script.

# live_sessions <config-path> [sudo]
#
# Reads session.dir from the agentd config, scans the persisted session JSON
# files, and prints one line per session whose persisted state is creating (1)
# or running (2) and whose agent process is still alive:
#   "<name> (<id>, pid <pid>)"                    no PTY holder
#   "<name> (<id>, holder <holder-pid>, pid <pid>)" PTY holder alive (#700)
# The line always ends in ", pid <pid>)" (uninstall.sh parses that). A session
# is tagged with a holder only if its persisted holder_pid is alive and runs
# `agentd __pty-holder` and its holder_socket exists: such a session survives
# an agentd restart, the others lose their terminal. Pass "sudo" as the second
# argument to read/probe as root.
#
# session.dir should be an absolute path. A leading "~/" is only expanded when
# not using sudo (the invoker is then the service user); with sudo it is
# treated as undetectable.
#
# The sed-based JSON parsing relies on the compact (no whitespace) encoding
# produced by json.Marshal in the persistence code (internal/session). A PID
# that was reused by an unrelated process yields a false positive, which is
# deliberately conservative for the restart guard (it only makes it stricter).
# Callers that SIGNAL these pids must validate them first (see uninstall.sh
# valid_session_pid): kill -0 is the only check made here.
#
# Exit status: 0 = detection worked (output may be empty), 2 = detection not
# configured (no config, no session.dir, missing directory), 3 = the probe
# itself failed (sudo failure, unreadable directory).
# session_dir <config> [sudo] — print agentd's session.dir from <config>
# (~/ expanded), with live_sessions' exit statuses: 2 = not configured
# (no config, no session.dir, missing directory), 3 = sudo failed.
session_dir() {
    local config="$1" use_sudo="${2:-}"
    _run() { if [[ "$use_sudo" == "sudo" ]]; then sudo "$@"; else "$@"; fi; }

    if [[ "$use_sudo" == "sudo" ]]; then
        sudo true 2>/dev/null || return 3
    fi
    _run test -f "$config" 2>/dev/null || return 2

    local dir
    dir="$(_run cat "$config" 2>/dev/null | awk '
        /^session:/ { in_s = 1; next }
        /^[^ \t#]/ { in_s = 0 }
        in_s && /^[ \t]+dir:/ {
            sub(/^[^:]*:[ \t]*/, "")
            sub(/[ \t]*#.*$/, "")
            gsub(/["\047]/, "")
            print
            exit
        }')"
    [[ -z "$dir" ]] && return 2
    # shellcheck disable=SC2088  # literal ~ match is intentional
    if [[ "$dir" == "~/"* ]]; then
        [[ "$use_sudo" == "sudo" ]] && return 2
        dir="$HOME/${dir#\~/}"
    fi
    _run test -d "$dir" 2>/dev/null || return 2
    printf '%s\n' "$dir"
}

live_sessions() {
    local config="$1" use_sudo="${2:-}" dir status=0
    _run() { if [[ "$use_sudo" == "sudo" ]]; then sudo "$@"; else "$@"; fi; }
    dir="$(session_dir "$config" "$use_sudo")" || status=$?
    [[ "$status" -eq 0 ]] || return "$status"

    local f content state pid hpid hsock holder name id files
    files="$(_run find "$dir" -maxdepth 1 -type f -name '*.json' 2>/dev/null)" || return 3
    while IFS= read -r f; do
        [[ -z "$f" ]] && continue
        content="$(_run cat "$f" 2>/dev/null)" || continue
        state="$(printf '%s' "$content" | sed -n 's/.*"state":\([0-9][0-9]*\).*/\1/p')"
        [[ "$state" == "1" || "$state" == "2" ]] || continue
        pid="$(printf '%s' "$content" | sed -n 's/.*"agent_pid":\([0-9][0-9]*\).*/\1/p')"
        [[ -n "$pid" && "$pid" -gt 0 ]] || continue
        _run kill -0 "$pid" 2>/dev/null || continue
        id="$(printf '%s' "$content" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p' | tr -d '[:cntrl:]')"
        name="$(printf '%s' "$content" | sed -n 's/.*"name":"\([^"]*\)".*/\1/p' | tr -d '[:cntrl:]')"
        # Holder-backed only if the holder pid is alive, its socket exists,
        # and the pid really runs `agentd __pty-holder` (a reused pid must
        # not make the guard fail open).
        holder=""
        hpid="$(printf '%s' "$content" | sed -n 's/.*"holder_pid":\([0-9][0-9]*\).*/\1/p')"
        hsock="$(printf '%s' "$content" | sed -n 's/.*"holder_socket":"\([^"]*\)".*/\1/p')"
        if [[ -n "$hpid" && "$hpid" -gt 1 && -n "$hsock" ]] &&
            _run kill -0 "$hpid" 2>/dev/null &&
            _run test -S "$hsock" 2>/dev/null &&
            [[ "$(ps -o command= -p "$hpid" 2>/dev/null)" == *"agentd __pty-holder"* ]]; then
            holder="holder $hpid, "
        fi
        printf '%s (%s, %spid %s)\n' "${name:-unnamed}" "${id:-$(basename "$f" .json)}" "$holder" "$pid"
    done <<< "$files"
    return 0
}

# guard_live_sessions <force> <where> <sessions-output> <detect-status>
# Status 0: check live sessions. Status 2: detection not configured -> warn and
# continue. Any other status (3, ssh 255, ...): the probe failed -> fail closed
# unless force == "true". Sessions with a live PTY holder survive the restart
# and are only listed. Errors out (exit 1) when sessions WITHOUT a holder are
# live and force != "true": they lose their terminal when agentd stops.
guard_live_sessions() {
    local force="$1" where="$2" output="$3" status="$4"
    if [[ "$status" -eq 2 ]]; then
        warn "Could not detect live sessions on $where (session persistence not configured); continuing."
        return 0
    elif [[ "$status" -ne 0 ]]; then
        if [[ "$force" == "true" ]]; then
            warn "Live-session probe failed on $where (status $status); continuing (--force)."
            return 0
        fi
        error "Live-session probe failed on $where (status $status); cannot verify no sessions are live. Fix access or re-run with --force."
        return 1
    fi
    [[ -z "$output" ]] && return 0
    # Anchored at the end of the line (allowing deploy.sh's caller marker), so
    # text inside a session name cannot make a session look holder-backed.
    local held doomed count re=', holder [0-9]+, pid [0-9]+\)(  <-- caller: [^()]*)?$'
    held="$(printf '%s\n' "$output" | grep -E "$re" || true)"
    doomed="$(printf '%s\n' "$output" | grep -Ev "$re" | grep . || true)"
    if [[ -n "$held" ]]; then
        count="$(printf '%s\n' "$held" | grep -c .)"
        warn "$count live session(s) on $where have a PTY holder and will keep running across the restart:"
        printf '%s\n' "$held" | sed 's/^/    /' >&2
    fi
    [[ -z "$doomed" ]] && return 0
    count="$(printf '%s\n' "$doomed" | grep -c .)"
    if [[ "$force" == "true" ]]; then
        warn "$count live session(s) on $where have no PTY holder and will lose their terminal (--force); Claude Code exits, other processes are orphaned:"
        printf '%s\n' "$doomed" | sed 's/^/    /' >&2
        return 0
    fi
    printf '%s\n' "$doomed" | sed 's/^/    /' >&2
    error "$count live session(s) on $where have no PTY holder (started before the holder upgrade, or holder unavailable). Restarting agentd closes their terminal: Claude Code exits, and other processes keep running orphaned with no terminal. Stop/finish them first, or re-run with --force."
}
