#!/usr/bin/env bash
# Check the `tools:` allowlists in agent frontmatter (every *.md under the
# agents dir, recursively; the extension is matched case-insensitively).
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
#      inherit every tool, and a file named after one of them must have
#      frontmatter this script can parse. An agent is matched by its
#      frontmatter name: or its filename (case-insensitively).
#   3. Only ticket-refiner may create tickets: no other agent may list
#      ticket_create in either name form, a bare server entry (mcp__issues,
#      mcp__plugin_cadence_issues-mcp), or any entry containing "*" (a
#      wildcard such as mcp__issues__* or mcp__issues__ticket_* could match
#      ticket_create).
#   4. The frontmatter must be parseable by this script, so the checks above
#      cannot be bypassed: tools: must use the single-line comma form
#      (tools: A, B, C). An empty value (block list), a value starting with
#      [ or a quote (flow list, quoted scalar), a # (comment), a duplicate
#      tools: or name: key, or a quoted/indented/oddly spaced key all fail.
#      name: must be a plain single-line scalar: a value containing #, one
#      starting with [ > | { & * ! (flow, block scalar, anchor, alias, tag),
#      or an empty value followed by an indented line all fail.
#
# Warnings (printed to stderr, not failures):
#   - a non-reviewer file with no frontmatter (or frontmatter that is not
#     closed by a --- line), or a non-reviewer agent with no tools: line.
#     Such an agent inherits every tool, which may be intended.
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
  stem=$(basename "$file")
  stem="${stem%.*}"
  stem_lc=$(printf '%s' "$stem" | tr '[:upper:]' '[:lower:]')
  stem_read_only=0
  case "$READ_ONLY_AGENTS" in
    *" $stem_lc "*) stem_read_only=1 ;;
  esac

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
    if [ "$stem_read_only" -eq 1 ]; then
      problem "$file: read-only review agent file has no frontmatter this script can parse (it must start with --- and close with ---)"
    else
      echo "WARNING: $file: no frontmatter; skipped" >&2
    fi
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
  if [ "$name_count" -eq 1 ]; then
    name_bad=0
    case "$name" in
      *"#"* | "["* | ">"* | "|"* | "{"* | "&"* | "*"* | "!"*) name_bad=1 ;;
      "")
        # An empty value followed by an indented line is a multi-line value.
        next_line=$(awk '/^name:/ { getline nl; print nl; exit }' <<< "$frontmatter")
        case "$next_line" in
          [[:space:]]*) name_bad=1 ;;
        esac
        ;;
    esac
    if [ "$name_bad" -eq 1 ]; then
      problem "$file: unsupported name: value; only a plain single-line name (name: my-agent), optionally quoted, without comments, is supported"
      continue
    fi
  fi
  agent="${name:-$stem}"

  read_only=0
  case "$READ_ONLY_AGENTS" in
    *" $agent "* | *" $stem_lc "*) read_only=1 ;;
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
        *"*"* | mcp__issues | mcp__plugin_cadence_issues-mcp)
          problem "$file: lists $tool, which can grant ticket_create; only $TICKET_CREATE_AGENT may list wildcards or whole issues servers"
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
done < <(find "$AGENTS_DIR" -type f -iname '*.md' -print0 | sort -z)

if [ "$status" -eq 0 ]; then
  echo "OK: $checked agent tools: line(s) checked; issues MCP tools listed under both names, reviewers read-only, ticket_create only on $TICKET_CREATE_AGENT."
else
  echo "Problems found. See the checks at the top of .github/scripts/check-agent-tools.sh." >&2
fi
exit "$status"
