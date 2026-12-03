#!/usr/bin/env bash
# One-time host setup for headless-browser on a Linux agentd host.
# Run by an admin with sudo, never by an agent session. Idempotent.
#
# Usage: sudo bash install-host.sh [--user <agentd user>] [--browsers-path DIR]
#                                  [--tools-dir DIR] [--state-root DIR]
set -euo pipefail

# Keep in step with mcp-server.sh.
PLAYWRIGHT_MCP_VERSION=0.0.86
PLAYWRIGHT_VERSION=1.65.1

os="$(uname -s)"
if [[ "$os" != Linux ]]; then
    echo "install-host.sh: nothing to do on $os"
    exit 0
fi

user="${SUDO_USER:-agentd}"
browsers_path=/opt/ms-playwright
tools_dir=/opt/agentd-browser
state_root=/var/lib/agentd/browsers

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

if [[ "$(id -u)" != 0 ]]; then
    echo "install-host.sh: run with sudo" >&2
    exit 1
fi

for tool in npx npm; do
    command -v "$tool" >/dev/null 2>&1 || { echo "install-host.sh: $tool not found on PATH; install Node.js first" >&2; exit 1; }
done

id "$user" >/dev/null 2>&1 || { echo "install-host.sh: no such user '$user'" >&2; exit 1; }
group="$(id -gn "$user")"

echo "==> Chromium and system libraries (playwright@$PLAYWRIGHT_VERSION) into $browsers_path"
PLAYWRIGHT_BROWSERS_PATH="$browsers_path" npx -y "playwright@$PLAYWRIGHT_VERSION" install --with-deps chromium

echo "==> @playwright/mcp@$PLAYWRIGHT_MCP_VERSION into $tools_dir"
npm install --prefix "$tools_dir" --no-audit --no-fund "@playwright/mcp@$PLAYWRIGHT_MCP_VERSION"

chmod -R a+rX "$browsers_path" "$tools_dir"

echo "==> state root $state_root (owner $user:$group, 0750)"
install -d -m 0750 -o "$user" -g "$group" "$state_root"

cat <<'EOF'

Done. In /etc/agentd/config.yaml, add this argument to your existing Linux
profile `command`:
  --mcp-config '{"mcpServers":{"browser":{"command":"bash","args":["{{.PluginDir}}/skills/headless-browser/scripts/mcp-server.sh"]}}}'
Write `command` as a folded block scalar (`command: >-`), not a double-quoted
YAML string: the JSON's double quotes clash with it. See "Profile Wiring" in
skills/headless-browser/SKILL.md for a full YAML example.
EOF
