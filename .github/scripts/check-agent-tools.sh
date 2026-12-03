#!/usr/bin/env bash
# Check the `tools:` allowlists in agent frontmatter (every *.md under the
# agents dir, recursively).
#
# Checks (each violation is printed to stderr and the script exits 1):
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
#      performance-engineer) stay read-only (#811): no Edit, Write or
#      NotebookEdit, no Edit(...)/Write(...)/NotebookEdit(...) patterns, and
#      no "*". They must have a tools: line, since without one they would
#      inherit every tool. An agent is matched by its frontmatter name: or
#      its filename.
#   3. Only ticket-refiner may create tickets: no other agent may list
#      ticket_create in either name form, a bare server entry (mcp__issues,
#      mcp__plugin_cadence_issues-mcp), an entry ending in __*, or "*".
#   4. The frontmatter must be parseable by this script, so the checks above
#      cannot be bypassed: tools: must use the single-line comma form
#      (tools: A, B, C). An empty value (block list), a value starting with
#      [ or a quote (flow list, quoted scalar), a # (comment), a duplicate
#      tools: or name: key, or a quoted/indented/oddly spaced key all fail.
#
# Warnings (printed to stderr, not failures):
#   - a file with no frontmatter, or a non-reviewer agent with no tools:
#     line. Such an agent inherits every tool, which may be intended.
#
# Parsing: plain bash and awk, no YAML library. A leading UTF-8 BOM and CRLF
# line endings are stripped; --- delimiters may have trailing whitespace;
# name: may be quoted.
#
# Usage: .github/scripts/check-agent-tools.sh [agents-dir]   (default: agents)
set -euo pipefail

AGENTS_DIR="${1:-agents}"
USER_PREFIX="mcp__issues__"
PLUGIN_PREFIX="mcp__plugin_cadence_issues-mcp__"
READ_ONLY_AGENTS=" code-reviewer security-engineer performance-engineer "
TICKET_CREATE_AGENT="ticket-refiner"

if [ ! -d "$AGENTS_DIR" ]; then
  echo "ERROR: agents directory not found: $AGENTS_DIR" >&2
  exit 2
fi

status=0
checked=0

problem() {
  echo "$1" >&2
  status=1
}

while IFS= read -r -d '' file; do
  stem=$(basename "$file" .md)

  # The frontmatter: the lines between a leading --- and the next ---.
  # awk exits 3 when the file has no (closed) frontmatter.
  fm_status=0
  frontmatter=$(awk '
    { sub(/\r$/, "") }
    NR == 1 { sub(/^\357\273\277/, ""); if ($0 !~ /^---[ \t]*$/) exit 3; next }
    /^---[ \t]*$/ { closed = 1; exit 0 }
    { print }
    END { if (!closed) exit 3 }
  ' "$file") || fm_status=$?
  if [ "$fm_status" -ne 0 ]; then
    echo "WARNING: $file: no frontmatter; skipped" >&2
    continue
  fi

  # Any line that looks like a tools: or name: key, in any spelling.
  tools_keys=$(grep -E "^[[:space:]]*[\"']?tools[\"']?[[:space:]]*:" <<< "$frontmatter" || true)
  name_keys=$(grep -E "^[[:space:]]*[\"']?name[\"']?[[:space:]]*:" <<< "$frontmatter" || true)
  tools_count=$(grep -c . <<< "$tools_keys" || true)
  name_count=$(grep -c . <<< "$name_keys" || true)

  if [ "$name_count" -gt 1 ]; then
    problem "$file: duplicate name: key in frontmatter"
    continue
  fi
  if [ "$name_count" -eq 1 ] && [[ "$name_keys" != name:* ]]; then
    problem "$file: unsupported name: key form (use a plain, unindented name: key): $name_keys"
    continue
  fi
  name="${name_keys#name:}"
  name="${name#"${name%%[![:space:]]*}"}"
  name="${name%"${name##*[![:space:]]}"}"
  if [[ "$name" == \"*\" ]] || [[ "$name" == \'*\' ]]; then
    name="${name:1:${#name}-2}"
  fi
  agent="${name:-$stem}"

  read_only=0
  case "$READ_ONLY_AGENTS" in
    *" $agent "* | *" $stem "*) read_only=1 ;;
  esac

  if [ "$tools_count" -gt 1 ]; then
    problem "$file: duplicate tools: key in frontmatter"
    continue
  fi
  if [ "$tools_count" -eq 0 ]; then
    if [ "$read_only" -eq 1 ]; then
      problem "$file: $agent is a read-only review agent but has no tools: line, so it would inherit every tool (#811)"
    else
      echo "WARNING: $file: no tools: line; agent $agent inherits all tools" >&2
    fi
    continue
  fi
  if [[ "$tools_keys" != tools:* ]]; then
    problem "$file: unsupported tools: key form (use a plain, unindented tools: key): $tools_keys"
    continue
  fi

  value="${tools_keys#tools:}"
  value="${value#"${value%%[![:space:]]*}"}"
  case "$value" in
    "" | "["* | '"'* | "'"* | *"#"*)
      problem "$file: unsupported tools: value; only the single-line comma form (tools: A, B, C) is supported, without brackets, quotes or comments"
      continue
      ;;
  esac
  checked=$((checked + 1))

  tools=$(printf '%s\n' "$value" | tr ',' '\n' | sed 's/^[[:space:]]*//; s/[[:space:]]*$//' | grep -v '^$' || true)

  while IFS= read -r tool; do
    [ -n "$tool" ] || continue

    if [ "$read_only" -eq 1 ]; then
      case "$tool" in
        Edit | Write | NotebookEdit | "Edit("* | "Write("* | "NotebookEdit("* | "*")
          problem "$file: $agent is a read-only review agent but lists $tool (#811)"
          ;;
      esac
    fi

    if [ "$agent" != "$TICKET_CREATE_AGENT" ]; then
      case "$tool" in
        "*" | mcp__issues | mcp__plugin_cadence_issues-mcp | *"__*")
          problem "$file: lists $tool, which grants ticket_create; only $TICKET_CREATE_AGENT may create tickets"
          ;;
      esac
    fi

    case "$tool" in
      "$USER_PREFIX"*) base="${tool#"$USER_PREFIX"}"; twin="$PLUGIN_PREFIX$base" ;;
      "$PLUGIN_PREFIX"*) base="${tool#"$PLUGIN_PREFIX"}"; twin="$USER_PREFIX$base" ;;
      *) continue ;;
    esac

    if [ "$base" = "ticket_create" ] && [ "$agent" != "$TICKET_CREATE_AGENT" ]; then
      problem "$file: lists $tool but only $TICKET_CREATE_AGENT may create tickets"
    fi

    if ! grep -qxF "$twin" <<< "$tools"; then
      problem "$file: lists $tool but not $twin"
    fi
  done <<< "$tools"
done < <(find "$AGENTS_DIR" -type f -name '*.md' -print0 | sort -z)

if [ "$status" -eq 0 ]; then
  echo "OK: $checked agent tools: line(s) checked; issues MCP tools listed under both names, reviewers read-only, ticket_create only on $TICKET_CREATE_AGENT."
else
  echo "Problems found. See the checks at the top of .github/scripts/check-agent-tools.sh." >&2
fi
exit "$status"
