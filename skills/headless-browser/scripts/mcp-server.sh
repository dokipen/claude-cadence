#!/usr/bin/env bash
# MCP stdio server: starts this session's headless Chromium (browser.sh) and
# execs the Playwright MCP connected to it over CDP on 127.0.0.1.
# stdout belongs to MCP: everything this wrapper prints goes to stderr.
#
# Env: HB_MCP_BIN (explicit MCP binary), HB_TOOLS_DIR (default
#      /opt/agentd-browser), plus everything browser.sh reads.
# Extra args pass through to the MCP server.
set -euo pipefail

# Keep in step with install-host.sh.
PLAYWRIGHT_MCP_VERSION=0.0.86

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

bash "$HERE/browser.sh" start < /dev/null >&2
port="$(bash "$HERE/browser.sh" status < /dev/null | sed -n 's/^port=//p')"
if [[ ! "$port" =~ ^[0-9]+$ ]]; then
    echo "mcp-server.sh: browser started but no port found" >&2
    exit 1
fi
cdp="http://127.0.0.1:$port"
echo "mcp-server.sh: browser at $cdp" >&2

tools_bin="${HB_TOOLS_DIR:-/opt/agentd-browser}/node_modules/.bin/mcp-server-playwright"
if [[ -n "${HB_MCP_BIN:-}" ]]; then
    exec "$HB_MCP_BIN" --cdp-endpoint "$cdp" "$@"
elif [[ -x "$tools_bin" ]]; then
    exec "$tools_bin" --cdp-endpoint "$cdp" "$@"
else
    echo "mcp-server.sh: $tools_bin not found; using npx @playwright/mcp@$PLAYWRIGHT_MCP_VERSION" >&2
    exec npx -y "@playwright/mcp@$PLAYWRIGHT_MCP_VERSION" --cdp-endpoint "$cdp" "$@"
fi
