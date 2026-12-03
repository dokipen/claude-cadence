#!/usr/bin/env bash
# Check the `tools:` allowlists in agent frontmatter (agents/*.md).
#
# Checks (each violation is printed and the script exits 1):
#   1. Every issues MCP tool is listed under both of its names. The issues MCP
#      server can be registered two ways, and Claude Code names its tools
#      differently for each:
#        - as the cadence plugin's server (plugin:cadence:issues-mcp):
#            mcp__plugin_cadence_issues-mcp__<tool>
#        - as a user- or project-level server named "issues":
#            mcp__issues__<tool>
#      A subagent's `tools:` allowlist silently drops names that match no
#      registered tool, so an agent listing only one form gets no issues tools
#      under the other registration (#816). An agent that lists no issues
#      tools at all is fine.
#   2. The review agents (code-reviewer, security-engineer,
#      performance-engineer) stay read-only: no Edit, Write or NotebookEdit
#      (#811). An agent is matched by its frontmatter name: or its filename.
#   3. Only ticket-refiner may list ticket_create, in either name form.
#
# Warnings (printed to stderr, not failures):
#   - a file with no frontmatter, or frontmatter with no `tools:` line. Such
#     an agent inherits every tool, which may be intended.
#
# CRLF line endings are stripped before parsing.
#
# Usage: .github/scripts/check-agent-tools.sh [agents-dir]   (default: agents)
set -euo pipefail

AGENTS_DIR="${1:-agents}"
USER_PREFIX="mcp__issues__"
PLUGIN_PREFIX="mcp__plugin_cadence_issues-mcp__"
READ_ONLY_AGENTS=" code-reviewer security-engineer performance-engineer "
WRITE_TOOLS=" Edit Write NotebookEdit "
TICKET_CREATE_AGENT="ticket-refiner"

if [ ! -d "$AGENTS_DIR" ]; then
  echo "ERROR: agents directory not found: $AGENTS_DIR" >&2
  exit 2
fi

status=0
checked=0
for file in "$AGENTS_DIR"/*.md; do
  [ -e "$file" ] || continue
  stem=$(basename "$file" .md)

  # The frontmatter: the lines between a leading --- and the next ---.
  # awk exits 3 when the file has no (closed) frontmatter.
  fm_status=0
  frontmatter=$(awk '
    { sub(/\r$/, "") }
    NR == 1 { if ($0 != "---") exit 3; next }
    $0 == "---" { closed = 1; exit 0 }
    { print }
    END { if (!closed) exit 3 }
  ' "$file") || fm_status=$?
  if [ "$fm_status" -ne 0 ]; then
    echo "WARNING: $file: no frontmatter; skipped" >&2
    continue
  fi

  name=$(awk '/^name:/ { sub(/^name:[[:space:]]*/, ""); sub(/[[:space:]]+$/, ""); print; exit }' <<< "$frontmatter")
  agent="${name:-$stem}"

  tools_line=$(awk '/^tools:/ { print; exit }' <<< "$frontmatter")
  if [ -z "$tools_line" ]; then
    echo "WARNING: $file: no tools: line; agent $agent inherits all tools" >&2
    continue
  fi
  checked=$((checked + 1))

  tools=$(printf '%s\n' "${tools_line#tools:}" | tr ',' '\n' | sed 's/^[[:space:]]*//; s/[[:space:]]*$//' | grep -v '^$' || true)

  read_only=0
  case "$READ_ONLY_AGENTS" in
    *" $agent "* | *" $stem "*) read_only=1 ;;
  esac

  while IFS= read -r tool; do
    [ -n "$tool" ] || continue

    if [ "$read_only" -eq 1 ]; then
      case "$WRITE_TOOLS" in
        *" $tool "*)
          echo "$file: $agent is a read-only review agent but lists $tool (#811)" >&2
          status=1
          ;;
      esac
    fi

    case "$tool" in
      "$USER_PREFIX"*) base="${tool#"$USER_PREFIX"}"; twin="$PLUGIN_PREFIX$base" ;;
      "$PLUGIN_PREFIX"*) base="${tool#"$PLUGIN_PREFIX"}"; twin="$USER_PREFIX$base" ;;
      *) continue ;;
    esac

    if [ "$base" = "ticket_create" ] && [ "$agent" != "$TICKET_CREATE_AGENT" ]; then
      echo "$file: lists $tool but only $TICKET_CREATE_AGENT may create tickets" >&2
      status=1
    fi

    if ! grep -qxF "$twin" <<< "$tools"; then
      echo "$file: lists $tool but not $twin" >&2
      status=1
    fi
  done <<< "$tools"
done

if [ "$status" -eq 0 ]; then
  echo "OK: $checked agent tools: line(s) checked; issues MCP tools listed under both names, reviewers read-only, ticket_create only on $TICKET_CREATE_AGENT."
else
  echo "Problems found. See the checks at the top of .github/scripts/check-agent-tools.sh." >&2
fi
exit "$status"
