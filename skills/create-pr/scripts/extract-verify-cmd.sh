#!/bin/bash
# Print the verification command from a project's CLAUDE.md.
#
# Usage: extract-verify-cmd.sh [path/to/CLAUDE.md]   (default: ./CLAUDE.md)
#
# Finds the real "## Verification" heading, ignoring any heading that appears
# inside a fenced code block (``` or ~~~), such as the example in the
# "Project Integration" section of cadence's own CLAUDE.md. The command is the
# first non-empty line under that heading, either a bare line or the first
# line inside a fenced block. Prints nothing if there is no such section or
# the section is empty. Always exits 0 when the file is readable.

set -euo pipefail

CLAUDE_MD="${1:-CLAUDE.md}"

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
  BEGIN { in_code = 0; open_fence = ""; in_verify = 0 }
  {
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
        # An empty fenced block under the heading means no command.
        if (in_verify) exit
        next
      }
      if (in_verify && $0 ~ /[^[:space:]]/) { print trim($0); exit }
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

    # Inside the real section, outside any fence.
    # The next level-1 or level-2 heading ends the section.
    if ($0 ~ /^##?[[:space:]]/) exit
    if ($0 ~ /[^[:space:]]/) { print trim($0); exit }
  }
' "$CLAUDE_MD"
