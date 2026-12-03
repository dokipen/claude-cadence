#!/bin/bash
# Print the verification command from a project's agent config file.
#
# Usage: extract-verify-cmd.sh [path/to/CONFIG.md]
#
# With no argument, reads the first of ./CLAUDE.md, ./AGENTS.md or
# ./GEMINI.md that holds a real "## Verification" section (see
# docs/repo-config.md; the file is chosen by
# skills/project-ops/scripts/repo-config.sh).
#
# Finds the real "## Verification" heading, ignoring any heading that appears
# inside a fenced code block (``` or ~~~), such as the example in the
# "Project Integration" section of cadence's own CLAUDE.md. The section ends at
# the next heading of any level (a line of one or more "#" followed by
# whitespace or nothing). Fences, CR handling, a leading UTF-8 BOM and ASCII-only
# whitespace follow the shared rules in docs/repo-config.md: a fence closes
# only on the same character, at least as long, with nothing after it.
#
# Within the section:
#   - If it contains a fenced block, the command is the first non-empty line
#     inside the first such block (so a lead-in like "Run this:" is skipped).
#   - Otherwise the command is the first non-empty bare line, skipping HTML
#     comments (single- or multi-line), "<placeholder>" lines, list/quote
#     lines (starting with -, *, +, > or "N."), lead-ins ending in ":", and
#     prose sentences (a capitalised word and a space, ending in "."). Lines
#     merely ending in "." are kept, so commands like "pytest ." and
#     "GOFLAGS=x go test ./..." work. Skipped lines do not stop the scan, so
#     "Run these:" followed by "make test" gives "make test", and a
#     prose-only section gives no command.
#   - A trailing "<!-- ... -->" comment is stripped from the command.
# Only one line is returned; multi-line commands are not supported. Fence
# detection accepts any indentation (it does not model CommonMark's
# 4-space indented code). Prints nothing if there is no such section or no
# command in it. Always exits 0.

set -euo pipefail
export LC_ALL=C

if [ $# -ge 1 ]; then
  CLAUDE_MD="$1"
else
  REPO_CONFIG="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/../../project-ops/scripts/repo-config.sh"
  CLAUDE_MD="$(bash "$REPO_CONFIG" file Verification)"
  [ -n "$CLAUDE_MD" ] || exit 0
fi

if [ ! -f "$CLAUDE_MD" ]; then
  exit 0
fi

awk '
  # Return the fence marker (``` or ~~~ run) that opens or closes a fence
  # on this line, or "" if the line is not a fence line.
  function fence_marker(line,   m) {
    if (match(line, /^[ ]*(```+|~~~+)/)) {
      m = substr(line, RSTART, RLENGTH)
      sub(/^[ ]*/, "", m)
      return m
    }
    return ""
  }
  function trim(s) {
    sub(/^[[:space:]]+/, "", s)
    sub(/[[:space:]]+$/, "", s)
    return s
  }
  function strip_comment(s) {
    sub(/[[:space:]]*<!--.*-->[[:space:]]*$/, "", s)
    return s
  }
  BEGIN { in_code = 0; open_fence = ""; in_verify = 0; in_comment = 0; bare = ""; result = ""; done = 0 }
  {
    if (NR == 1 && substr($0, 1, 3) == "\357\273\277") $0 = substr($0, 4)
    gsub(/\r/, "")
    marker = fence_marker($0)

    if (in_code) {
      # A closing fence uses the same character, is at least as long as the
      # opening one, and has nothing after it.
      rest = $0
      sub(/^[ ]*/, "", rest)
      rest = substr(rest, length(marker) + 1)
      if (marker != "" && substr(marker, 1, 1) == substr(open_fence, 1, 1) \
          && length(marker) >= length(open_fence) && rest ~ /^[[:space:]]*$/) {
        in_code = 0
        open_fence = ""
        # An empty fenced block under the heading means no fenced command;
        # fall back to any bare line seen before it.
        if (in_verify) { result = bare; done = 1; exit }
        next
      }
      if (in_verify && $0 ~ /[^[:space:]]/) { result = strip_comment(trim($0)); done = 1; exit }
      next
    }

    if (marker != "") {
      in_code = 1
      open_fence = marker
      next
    }

    if (!in_verify) {
      if ($0 ~ /^## Verification[[:space:]]*$/) in_verify = 1
      next
    }

    # Inside the real section, outside any fence. Any heading ends it.
    if ($0 ~ /^#+([[:space:]]|$)/) { result = bare; done = 1; exit }
    line = trim($0)
    if (in_comment) { if (line ~ /-->/) in_comment = 0; next }
    if (bare != "" || line == "") next
    if (line ~ /^<!--/) { if (line !~ /-->/) in_comment = 1; next }  # HTML comment
    if (line ~ /^<[^>]*>$/) next                                      # <placeholder>
    if (line ~ /^([-*+>]|[0-9]+\.)/) next                             # list item / quote
    if (line ~ /:$/) next                                             # lead-in
    if (line ~ /^[A-Z][a-z]+[[:space:]].*\.$/) next                   # prose sentence
    line = strip_comment(line)
    if (line != "") bare = line
  }
  END {
    if (!done && in_verify) result = bare
    if (result != "") print result
  }
' "$CLAUDE_MD"
