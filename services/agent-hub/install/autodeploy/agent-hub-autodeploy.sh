#!/usr/bin/env bash
# agent-hub-autodeploy: install a staged agent-hub release and restart the hub
# (#809). Runs as root from agent-hub-autodeploy.service, which
# agent-hub-autodeploy.path starts when the deploy workflow writes
# $SPOOL/request.
#
# The spool is owned by the GitHub runner user, so everything in it is
# untrusted:
#   $SPOOL/request                  the commit sha to deploy (40 hex chars)
#   $SPOOL/releases/<sha>/agent-hub the binary built for it
#   $SPOOL/status                   written here, read by the workflow:
#                                   {"sha","state","message","time"}, state is
#                                   deploying | ok | failed | rolled-back
#
# Safety:
# - The release is read as the hub's service user, never as root, so a symlink
#   planted in the spool cannot make root copy a file only root can read.
# - The copy is held root:<service group> 0750 in a private dir, and its
#   --version (run as the service user, never as root) must name the requested
#   sha, clean (no -dirty), before it replaces the installed binary.
# - The previous binary is kept as <binary>.prev; if the restarted hub does not
#   report the new version on the health URL in time, it is restored and the
#   hub restarted again.
# - Status messages are fixed strings: nothing read from the spool or printed
#   by the release is echoed into the status file or the journal.
#
# Configuration (Environment= in the service unit; defaults are production):
#   AUTODEPLOY_SPOOL           /srv/agent-hub
#   AUTODEPLOY_UNIT            agent-hub
#   AUTODEPLOY_BINARY          /usr/local/bin/agent-hub
#   AUTODEPLOY_HEALTH_URL      http://127.0.0.1:4200/api/v1/version
#   AUTODEPLOY_HEALTH_TIMEOUT  seconds to wait for the new version (30)
set -euo pipefail

SPOOL="${AUTODEPLOY_SPOOL:-/srv/agent-hub}"
UNIT="${AUTODEPLOY_UNIT:-agent-hub}"
BINARY="${AUTODEPLOY_BINARY:-/usr/local/bin/agent-hub}"
HEALTH_URL="${AUTODEPLOY_HEALTH_URL:-http://127.0.0.1:4200/api/v1/version}"
HEALTH_TIMEOUT="${AUTODEPLOY_HEALTH_TIMEOUT:-30}"

sha=""
stage_dir=""

log() { printf 'agent-hub-autodeploy: %s\n' "$*"; }

# write_status <state> <message>; message must be a fixed string (no quotes).
write_status() {
    local tmp
    tmp="$(mktemp "$SPOOL/.status.XXXXXX")"
    printf '{"sha":"%s","state":"%s","message":"%s","time":"%s"}\n' \
        "$sha" "$1" "$2" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$tmp"
    chmod 644 "$tmp"
    mv -f "$tmp" "$SPOOL/status"
}

fail() { log "failed: $1"; write_status failed "$1"; exit 1; }

cleanup() { [[ -z "$stage_dir" ]] || rm -rf "$stage_dir"; }
trap cleanup EXIT

# --- Read and validate the request ---

[[ -d "$SPOOL" && ! -L "$SPOOL" ]] || { log "spool $SPOOL missing"; exit 1; }
req="$SPOOL/request"
if [[ ! -f "$req" || -L "$req" ]]; then
    fail "request missing or not a regular file"
fi
sha="$(head -c 64 "$req" | tr -d '\n')"
if [[ ! "$sha" =~ ^[0-9a-f]{40}$ ]]; then
    sha=""
    fail "request is not a 40-character commit sha"
fi
log "deploying $sha"
write_status deploying "installing release"

svc_user="$(systemctl show -p User --value "$UNIT")"
[[ -n "$svc_user" && "$svc_user" != root ]] || fail "hub unit has no non-root User"
svc_group="$(id -gn "$svc_user")"

# --- Copy the release as the service user into a private stage ---

src="$SPOOL/releases/$sha/agent-hub"
stage_dir="$(mktemp -d "$(dirname "$BINARY")/.agent-hub-stage.XXXXXX")"
chown "root:$svc_group" "$stage_dir"
chmod 750 "$stage_dir"
staged="$stage_dir/agent-hub"
# The redirect is opened by root in the private stage; the read is done by
# the service user, so the source's permissions (and any symlink) are judged
# as that user.
if ! runuser -u "$svc_user" -- cat -- "$src" > "$staged" 2>/dev/null; then
    fail "release binary missing or unreadable"
fi
[[ -s "$staged" ]] || fail "release binary is empty"
chown "root:$svc_group" "$staged"
chmod 750 "$staged"

# --- The release must report the requested, clean sha ---

version="$(runuser -u "$svc_user" -- timeout 10 "$staged" --version 2>/dev/null | head -c 64 | tr -d '\n')" || true
if [[ ! "$version" =~ ^[0-9a-f]{7,40}$ || "$sha" != "$version"* ]]; then
    fail "release does not report the requested sha (dirty or mismatched build)"
fi

# --- Install, keeping the previous binary ---

have_prev=false
if [[ -f "$BINARY" ]]; then
    cp -p -- "$BINARY" "$BINARY.prev"
    have_prev=true
fi
install -m 755 -o root -g root -- "$staged" "$BINARY.new"
mv -f -- "$BINARY.new" "$BINARY"

healthy() {
    local deadline=$((SECONDS + HEALTH_TIMEOUT)) body
    while (( SECONDS < deadline )); do
        body="$(curl -fsS --max-time 3 "$HEALTH_URL" 2>/dev/null)" || body=""
        [[ "$body" == *"\"version\":\"$1\""* ]] && return 0
        sleep 1
    done
    return 1
}

log "restarting $UNIT"
if systemctl restart "$UNIT" && healthy "$version"; then
    log "deployed $version"
    write_status ok "deployed"
    exit 0
fi

# --- Roll back ---

if [[ "$have_prev" != true ]]; then
    fail "new release unhealthy and no previous binary to restore"
fi
log "new release unhealthy; restoring previous binary"
install -m 755 -o root -g root -- "$BINARY.prev" "$BINARY.new"
mv -f -- "$BINARY.new" "$BINARY"
systemctl restart "$UNIT" || true
write_status rolled-back "new release unhealthy; previous binary restored"
exit 1
