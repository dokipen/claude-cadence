#!/usr/bin/env bash
# repo-config.sh — Read a section of a repo's agent config files.
#
# The one shell implementation of the precedence and parsing rules in
# docs/repo-config.md, shared by detect-provider.sh, pr-preflight.sh and
# remote-test.sh. watcher.py and issues-mcp's config.ts port the same rules;
# tests/fixtures/repo-config/ holds the cases every implementation must pass.
#
# Usage:
#   repo-config.sh file SECTION [DIR]      print the name of the file that holds
#                                          SECTION (e.g. "AGENTS.md"), or nothing
#   repo-config.sh get SECTION KEY [DIR]   print KEY's value from that section,
#                                          or nothing
#   repo-config.sh keys SECTION DIR KEY... one pass: print the file name, then
#                                          one line per KEY (empty if unset);
#                                          all lines empty if no file has it
#
# SECTION is the heading text without "## " (e.g. "Ticket Provider"). DIR
# defaults to the current directory. Always exits 0 unless the usage is wrong.
#
# Rules (see docs/repo-config.md):
#   - Files are scanned in order CLAUDE.md, AGENTS.md, GEMINI.md. The first one
#     holding a real "## SECTION" heading wins, even if the section is empty.
#   - A heading inside a fenced code block is not real. A fence opens on a line
#     of optional spaces then 3+ backticks or 3+ tildes; it closes only on a
#     line with the same character, at least as many of them, and nothing else.
#   - Only the first real section in the winning file is read. It ends at the
#     next heading of any level.
#   - Keys sit at column 0 as "KEY:"; the value is the first whitespace-separated
#     token after the colon. The first occurrence with a non-empty value wins.
#   - CRs and a UTF-8 BOM at the start of the file are ignored. Whitespace is
#     ASCII only (space, tab, VT, FF): awk runs under LC_ALL=C so the result does
#     not depend on the locale, matching the Python and TypeScript ports.

set -euo pipefail
export LC_ALL=C

CONFIG_FILES=(CLAUDE.md AGENTS.md GEMINI.md)

usage() {
  echo "usage: repo-config.sh file SECTION [DIR] | get SECTION KEY [DIR]" >&2
  exit 2
}

# scan_file MODE SECTION PATH [KEY...]
#   MODE "has": print 1 if PATH holds a real "## SECTION" heading.
#   MODE "get": print each KEY's value (one line per KEY, empty if unset) from
#   the first real section.
# SECTION and KEYs reach awk through the environment, never -v, so backslashes
# in them are not processed as escapes.
scan_file() {
  local mode="$1" section="$2" path="$3"
  shift 3
  RC_MODE="$mode" RC_WANT="## $section" RC_KEYS="$*" awk '
    function fence_marker(line,   m) {
      if (match(line, /^[ ]*(```+|~~~+)/)) {
        m = substr(line, RSTART, RLENGTH)
        sub(/^[ ]*/, "", m)
        return m
      }
      return ""
    }
    BEGIN {
      mode = ENVIRON["RC_MODE"]; want = ENVIRON["RC_WANT"]
      nkeys = split(ENVIRON["RC_KEYS"], keys, " ")
      in_code = 0; open_fence = ""; in_section = 0
    }
    {
      if (NR == 1 && substr($0, 1, 3) == "\357\273\277") $0 = substr($0, 4)
      gsub(/\r/, "")
      marker = fence_marker($0)
      if (in_code) {
        rest = $0
        sub(/^[ ]*/, "", rest)
        rest = substr(rest, length(marker) + 1)
        if (marker != "" && substr(marker, 1, 1) == substr(open_fence, 1, 1) \
            && length(marker) >= length(open_fence) && rest ~ /^[[:space:]]*$/) {
          in_code = 0
          open_fence = ""
        }
        next
      }
      if (marker != "") { in_code = 1; open_fence = marker; next }

      if (!in_section) {
        heading = $0
        sub(/[[:space:]]+$/, "", heading)
        if (heading == want) {
          in_section = 1
          if (mode == "has") { print 1; exit }
        }
        next
      }
      # Inside the first real section: any heading ends it.
      if ($0 ~ /^#+([[:space:]]|$)/) exit
      for (i = 1; i <= nkeys; i++) {
        k = keys[i] ":"
        if ((i in found) || index($0, k) != 1) continue
        value = substr($0, length(k) + 1)
        sub(/^[[:space:]]+/, "", value)
        split(value, parts, /[[:space:]]+/)
        if (parts[1] != "") found[i] = parts[1]
      }
    }
    END {
      if (mode == "get") for (i = 1; i <= nkeys; i++) print ((i in found) ? found[i] : "")
    }
  ' "$path"
}

# config_file SECTION DIR: name of the winning file, or empty.
config_file() {
  local f
  for f in "${CONFIG_FILES[@]}"; do
    if [ -f "$2/$f" ] && [ -n "$(scan_file has "$1" "$2/$f")" ]; then
      printf '%s\n' "$f"
      return 0
    fi
  done
}

[ $# -ge 2 ] || usage
cmd="$1"
section="$2"
case "$cmd" in
  file)
    [ $# -le 3 ] || usage
    config_file "$section" "${3:-.}"
    ;;
  get)
    [ $# -ge 3 ] && [ $# -le 4 ] || usage
    dir="${4:-.}"
    file="$(config_file "$section" "$dir")"
    [ -n "$file" ] || exit 0
    value="$(scan_file get "$section" "$dir/$file" "$3")"
    [ -z "$value" ] || printf '%s\n' "$value"
    ;;
  keys)
    [ $# -ge 4 ] || usage
    dir="$3"
    shift 3
    file="$(config_file "$section" "$dir")"
    printf '%s\n' "$file"
    if [ -n "$file" ]; then
      scan_file get "$section" "$dir/$file" "$@"
    else
      for _ in "$@"; do echo; done
    fi
    ;;
  *)
    usage
    ;;
esac
