#!/usr/bin/env bash
set -euo pipefail

# One-time setup on the hub host for agent-hub autodeploy from GitHub Actions
# (#809). The "Deploy Issues UI + agent-hub" workflow runs on self-hosted
# runners on the hub host as an unprivileged user. It stages a release in the
# spool's inbox (the only part it owns; the spool itself and the status file
# in it are root's) and writes a request; a root systemd path unit installed here
# picks it up and runs agent-hub-autodeploy, which installs the release,
# restarts the hub, checks its version and rolls back if it is unhealthy.
# No sudo rights are given to the runner user.
#
# Usage: bash install/install-autodeploy.sh [options]
#   --host <ssh-host>        hub host (default: bootsy)
#   --runner-user <user>     user the GitHub runners run as (default: github-runner)
#   --spool <dir>            spool: root-owned, with a runner-owned inbox/
#                            (default: /srv/agent-hub)
#   --hub-unit <name>        hub systemd unit (default: agent-hub)
#   --binary <path>          installed hub binary (default: /usr/local/bin/agent-hub)
#   --health-url <url>       hub version URL on the host
#                            (default: http://127.0.0.1:4200/api/v1/version)
#   --name <name>            name of the autodeploy .path/.service units
#                            (default: agent-hub-autodeploy)
#   --script-path <path>     where the root script is installed
#                            (default: /usr/local/sbin/<name>)
#   --units-dir <dir>        systemd unit dir (default: /etc/systemd/system;
#                            /run/systemd/system for a throwaway QA install)
#   --uninstall              stop and remove the units and script (keeps the spool)
#
# Re-running is safe: files are rewritten and the path unit re-enabled.

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
SRC_DIR="$SCRIPT_DIR/autodeploy"

HOST="bootsy"
RUNNER_USER="github-runner"
SPOOL="/srv/agent-hub"
HUB_UNIT="agent-hub"
BINARY="/usr/local/bin/agent-hub"
HEALTH_URL="http://127.0.0.1:4200/api/v1/version"
NAME="agent-hub-autodeploy"
SCRIPT_PATH=""
UNITS_DIR="/etc/systemd/system"
UNINSTALL=false

info()  { printf "\033[1;34m==>\033[0m %s\n" "$1"; }
error() { printf "\033[1;31mError:\033[0m %s\n" "$1" >&2; exit 1; }

while [[ $# -gt 0 ]]; do
    case "$1" in
        --host) HOST="$2"; shift 2 ;;
        --runner-user) RUNNER_USER="$2"; shift 2 ;;
        --spool) SPOOL="$2"; shift 2 ;;
        --hub-unit) HUB_UNIT="$2"; shift 2 ;;
        --binary) BINARY="$2"; shift 2 ;;
        --health-url) HEALTH_URL="$2"; shift 2 ;;
        --name) NAME="$2"; shift 2 ;;
        --script-path) SCRIPT_PATH="$2"; shift 2 ;;
        --units-dir) UNITS_DIR="$2"; shift 2 ;;
        --uninstall) UNINSTALL=true; shift ;;
        -h|--help) sed -n '4,30p' "$0"; exit 0 ;;
        *) error "Unknown argument: $1" ;;
    esac
done
SCRIPT_PATH="${SCRIPT_PATH:-/usr/local/sbin/$NAME}"

# Values end up in unit files and remote shell commands: allow only plain
# names, absolute paths and an http(s) URL without spaces or quotes.
safe_name='^[A-Za-z0-9_.@-]+$'
safe_path='^/[A-Za-z0-9_./@-]+$'
[[ "$RUNNER_USER" =~ $safe_name ]] || error "--runner-user: invalid name"
[[ "$HUB_UNIT" =~ $safe_name ]]    || error "--hub-unit: invalid name"
[[ "$NAME" =~ $safe_name ]]        || error "--name: invalid name"
for p in "$SPOOL" "$BINARY" "$SCRIPT_PATH" "$UNITS_DIR"; do
    [[ "$p" =~ $safe_path && "$p" != *..* ]] || error "invalid path: $p"
done
[[ "$HEALTH_URL" =~ ^https?://[A-Za-z0-9_.:/@-]+$ ]] || error "--health-url: invalid URL"

if [[ "$UNINSTALL" == true ]]; then
    info "Removing $NAME units and script from $HOST..."
    # shellcheck disable=SC2029  # values validated above; expanded locally on purpose
    ssh -- "$HOST" "sudo systemctl disable --now $NAME.path 2>/dev/null || true; \
        sudo rm -f $UNITS_DIR/$NAME.path $UNITS_DIR/$NAME.service $SCRIPT_PATH; \
        sudo systemctl daemon-reload"
    info "Removed. The spool $SPOOL is kept."
    exit 0
fi

render() { # template -> stdout
    sed -e "s|__NAME__|$NAME|g" \
        -e "s|__SPOOL__|$SPOOL|g" \
        -e "s|__RUNNER_USER__|$RUNNER_USER|g" \
        -e "s|__HUB_UNIT__|$HUB_UNIT|g" \
        -e "s|__BINARY__|$BINARY|g" \
        -e "s|__HEALTH_URL__|$HEALTH_URL|g" \
        -e "s|__SCRIPT_PATH__|$SCRIPT_PATH|g" \
        "$1"
}

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
render "$SRC_DIR/agent-hub-autodeploy.path.tmpl" > "$tmp/$NAME.path"
render "$SRC_DIR/agent-hub-autodeploy.service.tmpl" > "$tmp/$NAME.service"

info "Copying autodeploy files to $HOST..."
remote_tmp="$(ssh -- "$HOST" "mktemp -d")"
[[ "$remote_tmp" =~ $safe_path ]] || error "unexpected remote temp dir"
scp -q "$SRC_DIR/agent-hub-autodeploy.sh" "$tmp/$NAME.path" "$tmp/$NAME.service" "$HOST:$remote_tmp/"

info "Installing on $HOST (runner user $RUNNER_USER, spool $SPOOL, hub unit $HUB_UNIT)..."
# shellcheck disable=SC2029  # values validated above; expanded locally on purpose
ssh -- "$HOST" "set -e; \
    id -u $RUNNER_USER >/dev/null; \
    sudo install -d -m 755 -o root -g root $SPOOL; \
    sudo install -d -m 755 -o $RUNNER_USER -g $RUNNER_USER $SPOOL/inbox $SPOOL/inbox/releases; \
    sudo install -D -m 755 -o root -g root $remote_tmp/agent-hub-autodeploy.sh $SCRIPT_PATH; \
    sudo install -D -m 644 -o root -g root $remote_tmp/$NAME.path $UNITS_DIR/$NAME.path; \
    sudo install -D -m 644 -o root -g root $remote_tmp/$NAME.service $UNITS_DIR/$NAME.service; \
    rm -rf $remote_tmp; \
    sudo systemctl daemon-reload; \
    sudo systemctl enable --now $NAME.path 2>/dev/null || sudo systemctl start $NAME.path; \
    systemctl is-active $NAME.path"

info "Autodeploy installed: the workflow stages releases in $HOST:$SPOOL/inbox and $NAME.path deploys them."
