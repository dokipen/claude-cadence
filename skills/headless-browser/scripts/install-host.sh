#!/usr/bin/env bash
# One-time host setup for headless-browser on a Linux agentd host.
# Run by an admin with sudo, never by an agent session. Idempotent.
#
# Usage: sudo bash install-host.sh [--user <agentd user>] [--browsers-path DIR]
#                                  [--tools-dir DIR] [--state-root DIR]
set -euo pipefail

# Exact pins. @playwright/mcp is installed from ../package.json and
# ../package-lock.json with `npm ci`; keep this in step with package.json.
PLAYWRIGHT_MCP_VERSION=0.0.86
# Chromium build for the host. @playwright/mcp 0.0.86 depends on a playwright
# 1.66 alpha; that is fine because it only talks CDP to this 1.65.1 Chromium.
PLAYWRIGHT_VERSION=1.65.1

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SKILL_DIR="$(cd "$HERE/.." && pwd)"

os="$(uname -s)"
if [[ "$os" != Linux ]]; then
    echo "install-host.sh: nothing to do on $os"
    exit 0
fi

user=agentd
browsers_path=/opt/ms-playwright
tools_dir=/opt/agentd-browser
state_root=/var/lib/agentd/browsers

die() { echo "install-host.sh: $*" >&2; exit 1; }
need_val() { [[ $# -ge 2 && -n "$2" ]] || { echo "install-host.sh: $1 needs a value" >&2; exit 2; }; }
while (($#)); do
    case "$1" in
        --user) need_val "$@"; user="$2"; shift 2 ;;
        --browsers-path) need_val "$@"; browsers_path="$2"; shift 2 ;;
        --tools-dir) need_val "$@"; tools_dir="$2"; shift 2 ;;
        --state-root) need_val "$@"; state_root="$2"; shift 2 ;;
        -h|--help) sed -n '2,6p' "${BASH_SOURCE[0]}"; exit 0 ;;
        *) echo "install-host.sh: unknown option '$1'" >&2; exit 2 ;;
    esac
done

[[ "$(id -u)" == 0 ]] || die "run with sudo"

# check_install_dir LABEL DIR: DIR is a plain path under /opt/ or /usr/local/,
# and if it exists it is owned by root and not group- or other-writable.
check_install_dir() {
    local label="$1" d="$2" info uid mode
    [[ "$d" =~ ^/(opt|usr/local)/[A-Za-z0-9._/-]+$ ]] || die "$label '$d' must be a path under /opt/ or /usr/local/"
    [[ "/$d/" != *"/../"* && "/$d/" != *"/./"* && "$d" != *//* ]] || die "$label '$d' must not contain '.', '..' or '//'"
    if info="$(stat -c '%u %a' "$d" 2>/dev/null)"; then
        uid="${info%% *}"; mode="${info##* }"
        [[ "$uid" == 0 ]] || die "$label $d exists and is not owned by root (uid $uid); refusing"
        (( (8#$mode & 8#022) == 0 )) || die "$label $d is group- or other-writable (mode $mode); refusing"
    fi
}
browsers_path="${browsers_path%/}"
tools_dir="${tools_dir%/}"
check_install_dir --browsers-path "$browsers_path"
check_install_dir --tools-dir "$tools_dir"

for tool in npx npm; do
    command -v "$tool" >/dev/null 2>&1 || die "$tool not found on PATH; install Node.js first"
done
[[ -f "$SKILL_DIR/package.json" && -f "$SKILL_DIR/package-lock.json" ]] \
    || die "package.json / package-lock.json missing from $SKILL_DIR"

id "$user" >/dev/null 2>&1 || die "no such user '$user'"
group="$(id -gn "$user")"

echo "==> Chromium and system libraries (playwright@$PLAYWRIGHT_VERSION) into $browsers_path"
PLAYWRIGHT_BROWSERS_PATH="$browsers_path" npx -y "playwright@$PLAYWRIGHT_VERSION" install --with-deps chromium

echo "==> @playwright/mcp@$PLAYWRIGHT_MCP_VERSION into $tools_dir (npm ci from the committed lockfile)"
install -d -m 0755 -o root -g root "$tools_dir"
install -m 0644 -o root -g root "$SKILL_DIR/package.json" "$SKILL_DIR/package-lock.json" "$tools_dir/"
npm ci --ignore-scripts --no-audit --no-fund --prefix "$tools_dir"

chmod -R a+rX "$browsers_path"
chmod -R a+rX "$tools_dir"

echo "==> state root $state_root (owner $user:$group, 0700)"
install -d -m 0700 -o "$user" -g "$group" "$state_root"
install -m 0600 -o "$user" -g "$group" /dev/null "$state_root/.hb-root"

cat <<'EOF'

Done. In /etc/agentd/config.yaml, add this argument to your existing Linux
profile `command`:
  --mcp-config '{"mcpServers":{"browser":{"command":"bash","args":["{{.PluginDir}}/skills/headless-browser/scripts/mcp-server.sh"],"env":{"AGENTD_SESSION_ID":"{{.SessionID}}"}}}}'
Write `command` as a folded block scalar (`command: >-`), not a double-quoted
YAML string: the JSON's double quotes clash with it. Put any HB_* override in
that "env" object or in /etc/agentd/env. See "Profile Wiring" in
skills/headless-browser/SKILL.md for a full YAML example.
EOF
