#!/usr/bin/env bash
# agent-hub-autodeploy: install a staged agent-hub release and restart the hub
# (#809). Runs as root from agent-hub-autodeploy.service, which
# agent-hub-autodeploy.path starts when the deploy workflow writes
# $SPOOL/inbox/request.
#
# Layout:
#   $SPOOL/                          root:root 0755. Only root writes here.
#   $SPOOL/status                    the latest deploy's status:
#                                    {"sha","token","state","message","time"},
#                                    state is deploying | ok | failed | rolled-back
#   $SPOOL/results/<sha>-<token>     the same, per request: what the workflow
#                                    waits for (never overwritten by another
#                                    request; pruned after 30 days)
#   $SPOOL/inbox/                    owned by the runner user: untrusted
#   $SPOOL/inbox/request             "<sha> <token>": the commit to deploy (40
#                                    hex chars) and the workflow's
#                                    <run_id>-<run_attempt>
#   $SPOOL/inbox/releases/<sha>/agent-hub   the binary built for it
#
# Safety:
# - Root never reads, writes or chmods anything in the inbox. The request and
#   the release are read, and the release's --version is run, as the runner
#   user, under timeouts, so the runner can only ever hand root what it
#   could already read itself, and a FIFO cannot block the deploy.
# - The release is staged in a private root-owned dir next to the binary and
#   must report the requested, clean sha before it replaces the binary.
# - <binary>.prev is refreshed (atomically) only while the running hub is
#   healthy, so a rollback never restores a known-bad build.
# - Any exit after the new binary is installed, other than success, restores
#   the previous binary. Every exit writes a final status. Status messages
#   are fixed strings: nothing read from the inbox or printed by the release
#   is echoed into the status file or the journal.
# - A request written while a deploy runs is picked up when it finishes,
#   whichever way it finishes (up to 3 passes per start).
#
# Configuration (Environment= in the service unit; defaults are production):
#   AUTODEPLOY_SPOOL           /srv/agent-hub
#   AUTODEPLOY_RUNNER_USER     github-runner
#   AUTODEPLOY_UNIT            agent-hub
#   AUTODEPLOY_BINARY          /usr/local/bin/agent-hub
#   AUTODEPLOY_HEALTH_URL      http://127.0.0.1:4200/api/v1/version
#   AUTODEPLOY_HEALTH_TIMEOUT  seconds to wait for the new version (30)
set -euo pipefail
umask 022

SPOOL="${AUTODEPLOY_SPOOL:-/srv/agent-hub}"
RUNNER_USER="${AUTODEPLOY_RUNNER_USER:-github-runner}"
UNIT="${AUTODEPLOY_UNIT:-agent-hub}"
BINARY="${AUTODEPLOY_BINARY:-/usr/local/bin/agent-hub}"
HEALTH_URL="${AUTODEPLOY_HEALTH_URL:-http://127.0.0.1:4200/api/v1/version}"
HEALTH_TIMEOUT="${AUTODEPLOY_HEALTH_TIMEOUT:-30}"
INBOX="$SPOOL/inbox"
PASS="${AUTODEPLOY_PASS:-1}"
# Owner required of the spool and binary dir. Always root in production; the
# stub tests (test-autodeploy.sh) run unprivileged and set their own uid.
TRUSTED_UID="${AUTODEPLOY_TRUSTED_UID:-0}"
# A hub binary is ~12 MiB; refuse anything absurd before it fills the disk.
MAX_RELEASE_BYTES="${AUTODEPLOY_MAX_RELEASE_BYTES:-209715200}"

req=""      # the raw request this pass handles, as read
sha=""
token=""
stage_dir=""
installed_new=false   # the new binary has replaced $BINARY
have_prev=false
finished=false        # a final status has been written

log() { printf 'agent-hub-autodeploy: %s\n' "$*"; }

# write_status <state> <message>. $SPOOL is root-only, so the temp file and
# the rename cannot be raced. The message must be a fixed string.
write_status() {
    local tmp
    tmp="$(mktemp "$SPOOL/.status.XXXXXX")"
    printf '{"sha":"%s","token":"%s","state":"%s","message":"%s","time":"%s"}\n' \
        "$sha" "$token" "$1" "$2" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$tmp"
    chmod 644 "$tmp"
    if [[ -n "$sha" && -n "$token" ]]; then
        mkdir -p "$SPOOL/results"
        cp -p -- "$tmp" "$SPOOL/results/.$sha-$token.tmp"
        mv -f -- "$SPOOL/results/.$sha-$token.tmp" "$SPOOL/results/$sha-$token"
    fi
    mv -f -- "$tmp" "$SPOOL/status"
}

as_runner() { runuser -u "$RUNNER_USER" -- "$@"; }

read_request() {
    as_runner timeout 5 head -c 128 -- "$INBOX/request" 2>/dev/null | tr -d '\n' || true
}

# If a different request arrived while this one ran, handle it now (in a new
# pass of this script) instead of exiting: the path unit does not queue a
# second start while this one runs.
next_request() {
    local next
    next="$(read_request)"
    if [[ -n "$next" && "$next" != "$req" && "$PASS" -lt 3 ]]; then
        log "new request arrived during deploy; handling it next"
        trap - EXIT
        [[ -z "$stage_dir" ]] || rm -rf "$stage_dir"
        AUTODEPLOY_PASS=$((PASS + 1)) exec "$0"
    fi
}

finish() { # <state> <message> <exit code>
    log "$1: $2"
    write_status "$1" "$2"
    finished=true
    find "$SPOOL/results" -maxdepth 1 -type f -mtime +30 -delete 2>/dev/null || true
    # Temp files a killed run left behind (this run's are already renamed).
    find "$SPOOL" "$SPOOL/results" -maxdepth 1 -type f -name '.*' -mmin +60 -delete 2>/dev/null || true
    next_request
    exit "$3"
}
fail() { finish failed "$1" 1; }

# healthy <version|''>: the hub answers on HEALTH_URL within HEALTH_TIMEOUT,
# reporting <version> (any version when empty).
healthy() {
    local want="$1" deadline=$((SECONDS + HEALTH_TIMEOUT)) body
    while (( SECONDS < deadline )); do
        body="$(curl -fsS --max-time 3 "$HEALTH_URL" 2>/dev/null)" || body=""
        if [[ -n "$body" && ( -z "$want" || "$body" == *"\"version\":\"$want\""* ) ]]; then
            return 0
        fi
        sleep 1
    done
    return 1
}

restart_hub() { timeout 60 systemctl restart "$UNIT"; }

restore_prev() {
    install -m 755 -o root -g root -- "$BINARY.prev" "$BINARY.new"
    mv -f -- "$BINARY.new" "$BINARY"
    restart_hub || true
}

on_exit() {
    local rc=$?
    # Finish the cleanup even if systemd signals again (TimeoutStartSec sends
    # SIGTERM; only its later SIGKILL can stop this).
    trap '' INT TERM
    [[ -z "$stage_dir" ]] || rm -rf "$stage_dir"
    if [[ "$finished" != true ]]; then
        # Unexpected exit (a failed command under set -e, or a signal).
        if [[ "$installed_new" == true && "$have_prev" == true ]]; then
            log "aborted after install; restoring previous binary"
            # Truthful even if a SIGKILL lands during the restore.
            write_status failed "deploy aborted; restoring previous binary" || true
            restore_prev || true
            write_status rolled-back "deploy aborted; previous binary restored" || true
        else
            write_status failed "deploy aborted" || true
        fi
        log "aborted (exit $rc)"
        [[ $rc -ne 0 ]] || rc=1
    fi
    exit "$rc"
}
trap on_exit EXIT
trap 'exit 1' INT TERM

# --- Preconditions ---

# root_only <dir>: a real directory owned by TRUSTED_UID, not group/other-writable.
root_only() {
    [[ -d "$1" && ! -L "$1" ]] &&
        [[ -n "$(find "$1" -maxdepth 0 -user "$TRUSTED_UID" ! \( -perm -002 -o -perm -020 \))" ]]
}
root_only "$SPOOL" || { log "spool $SPOOL missing or not root-only"; finished=true; exit 1; }
bin_dir="$(dirname "$BINARY")"
if [[ -L "$BINARY" ]] || ! root_only "$bin_dir"; then
    fail "binary directory is not root-only"
fi

# --- Read and validate the request (as the runner) ---

req="$(read_request)"
if [[ "$req" =~ ^([0-9a-f]{40})\ ([0-9]{1,20}-[0-9]{1,6})$ ]]; then
    sha="${BASH_REMATCH[1]}"
    token="${BASH_REMATCH[2]}"
else
    fail "request missing or not \"<40-character sha> <run_id>-<attempt>\""
fi
log "deploying $sha (pass $PASS)"
write_status deploying "installing release"

svc_user="$(systemctl show -p User --value "$UNIT")"
[[ -n "$svc_user" && "$svc_user" != root ]] || fail "hub unit has no non-root User"
runner_group="$(id -gn "$RUNNER_USER")"

# --- Copy the release (read as the runner) into a private stage ---

stage_dir="$(mktemp -d "$bin_dir/.agent-hub-stage.XXXXXX")"
chown "root:$runner_group" "$stage_dir"
chmod 750 "$stage_dir"
staged="$stage_dir/agent-hub"
if ! as_runner timeout 60 head -c "$((MAX_RELEASE_BYTES + 1))" -- "$INBOX/releases/$sha/agent-hub" > "$staged" 2>/dev/null; then
    fail "release binary missing or unreadable"
fi
[[ -s "$staged" ]] || fail "release binary is empty"
(( $(wc -c < "$staged") <= MAX_RELEASE_BYTES )) || fail "release binary is too large"
chown "root:$runner_group" "$staged"
chmod 750 "$staged"

# --- The release must report the requested, clean sha (run as the runner) ---

version="$(as_runner timeout 10 "$staged" --version 2>/dev/null | head -c 64 | tr -d '\n')" || version=""
if [[ ! "$version" =~ ^[0-9a-f]{7,40}$ || "$sha" != "$version"* ]]; then
    fail "release does not report the requested sha (dirty or mismatched build)"
fi

# --- Already installed? ---

if [[ -f "$BINARY" ]] && cmp -s -- "$staged" "$BINARY"; then
    if healthy "$version"; then
        finish ok "already deployed" 0
    fi
fi

# --- Keep the previous binary, but only while it is healthy ---

if [[ -f "$BINARY" ]] && healthy ""; then
    cp -p -- "$BINARY" "$BINARY.prev.new"
    mv -f -- "$BINARY.prev.new" "$BINARY.prev"
fi
[[ -f "$BINARY.prev" ]] && have_prev=true

# --- Install and restart ---

install -m 755 -o root -g root -- "$staged" "$BINARY.new"
mv -f -- "$BINARY.new" "$BINARY"
installed_new=true

log "restarting $UNIT"
if restart_hub && healthy "$version"; then
    finish_state=ok; finish_msg="deployed"
else
    # --- Roll back ---
    [[ "$have_prev" == true ]] || fail "new release unhealthy and no previous binary to restore"
    log "new release unhealthy; restoring previous binary"
    restore_prev
    installed_new=false
    if healthy ""; then
        finish_state=rolled-back; finish_msg="new release unhealthy; previous binary restored"
    else
        finish_state=failed; finish_msg="new release unhealthy; previous binary restored but hub still unhealthy"
    fi
fi

if [[ "$finish_state" == ok ]]; then finish ok "$finish_msg" 0; fi
finish "$finish_state" "$finish_msg" 1
