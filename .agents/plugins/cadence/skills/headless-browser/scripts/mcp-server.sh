#!/usr/bin/env bash
# MCP stdio server: starts this session's headless Chromium (browser.sh) and
# execs the Playwright MCP connected to it over CDP on 127.0.0.1.
# stdout belongs to MCP: everything this wrapper prints goes to stderr.
#
# The MCP comes from install-host.sh (pinned by ../package-lock.json). There
# is no npx fallback: fetching code at session start is a supply-chain risk.
#
# Env: HB_MCP_BIN (explicit MCP binary), HB_TOOLS_DIR (default
#      /opt/agentd-browser), plus everything browser.sh reads.
# Extra args pass through to the MCP server.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
err() { echo "mcp-server.sh: $*" >&2; }

if [[ -n "${HB_MCP_BIN:-}" ]]; then
    mcp_bin="$HB_MCP_BIN"
else
    mcp_bin="${HB_TOOLS_DIR:-/opt/agentd-browser}/node_modules/.bin/playwright-mcp"
    if [[ ! -x "$mcp_bin" ]]; then
        err "$mcp_bin not found. An admin must run once: sudo bash $HERE/install-host.sh --user <agentd user>"
        exit 1
    fi
fi

if ! summary="$(bash "$HERE/browser.sh" start < /dev/null)"; then
    err "browser.sh start failed (see its error above)"
    exit 1
fi
printf '%s\n' "$summary" >&2

port=""
while IFS= read -r line; do
    case "$line" in port=*) port="${line#port=}" ;; esac
done <<< "$summary"
if [[ ! "$port" =~ ^[0-9]+$ ]]; then
    err "browser.sh start printed no port"
    exit 1
fi

exec "$mcp_bin" --cdp-endpoint "http://127.0.0.1:$port" "$@"
