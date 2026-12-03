#!/usr/bin/env bash
# Check that every agent lists each issues MCP tool under both of its names.
#
# The issues MCP server can be registered two ways, and Claude Code names its
# tools differently for each:
#   - as the cadence plugin's server (plugin:cadence:issues-mcp):
#       mcp__plugin_cadence_issues-mcp__<tool>
#   - as a user- or project-level server named "issues":
#       mcp__issues__<tool>
# A subagent's `tools:` allowlist silently drops names that match no
# registered tool, so an agent listing only one form gets no issues tools
# under the other registration (#816).
#
# Usage: .github/scripts/check-agent-mcp-tools.sh [agents-dir]   (default: agents)
# Exits 1 and lists each missing name if any agent lists only one form.
set -euo pipefail

AGENTS_DIR="${1:-agents}"
USER_PREFIX="mcp__issues__"
PLUGIN_PREFIX="mcp__plugin_cadence_issues-mcp__"

if [ ! -d "$AGENTS_DIR" ]; then
  echo "ERROR: agents directory not found: $AGENTS_DIR" >&2
  exit 2
fi

status=0
for file in "$AGENTS_DIR"/*.md; do
  [ -e "$file" ] || continue
  # The tools line from the frontmatter (between the first two --- lines).
  tools_line=$(awk 'NR==1 && $0!="---" {exit} NR>1 && $0=="---" {exit} /^tools:/ {print; exit}' "$file")
  [ -n "$tools_line" ] || continue

  tools=$(printf '%s\n' "${tools_line#tools:}" | tr ',' '\n' | sed 's/^[[:space:]]*//; s/[[:space:]]*$//' | grep -v '^$' || true)

  while IFS= read -r tool; do
    case "$tool" in
      "$USER_PREFIX"*) twin="$PLUGIN_PREFIX${tool#"$USER_PREFIX"}" ;;
      "$PLUGIN_PREFIX"*) twin="$USER_PREFIX${tool#"$PLUGIN_PREFIX"}" ;;
      *) continue ;;
    esac
    if ! printf '%s\n' "$tools" | grep -qxF "$twin"; then
      echo "$file: lists $tool but not $twin" >&2
      status=1
    fi
  done <<< "$tools"
done

if [ "$status" -eq 0 ]; then
  echo "OK: every agent lists both names for each issues MCP tool."
fi
exit "$status"
