#!/bin/bash
# Run pre-flight checks before creating a PR
#
# Usage: ./scripts/pr-preflight.sh
#
# This script:
# 1. Verifies you're not on the default branch
# 2. Runs the project's verification command (from CLAUDE.md)
# 3. Shows uncommitted changes (for review)
# 4. Checks if a PR already exists for this branch
#
# Exit codes:
# 0 - All checks passed
# 1 - On default branch (cannot create PR)
# 2 - Verification command failed

set -e

# Run a command with globstar (**) support for recursive glob expansion.
# bash 4.0+ supports globstar natively; macOS ships /bin/bash 3.2 (no globstar).
# Falls back to a newer bash (e.g., Homebrew) if available, then bare eval.
run_with_globstar() {
  local cmd="$1"
  if shopt -s globstar 2>/dev/null; then
    eval "$cmd"
    return
  fi
  for try_bash in /opt/homebrew/bin/bash /usr/local/bin/bash; do
    if [ -x "$try_bash" ]; then
      # shellcheck disable=SC2016  # $1 intentionally expands in the subshell, not here
      "$try_bash" -c 'shopt -s globstar; eval "$1"' -- "$cmd"
      return
    fi
  done
  echo "   Warning: bash 4.0+ not found; ** glob patterns will not expand recursively" >&2
  eval "$cmd"
}

# Print the verification command from the "## Verification" section of a
# CLAUDE.md file (default: ./CLAUDE.md). Prints nothing if none is found.
#
# - Fenced code blocks anywhere in the file are tracked, so a "## Verification"
#   heading inside a fence (e.g. a documentation example) is ignored.
# - If the section contains a fenced block, the first non-blank line inside the
#   first fence is used (an empty fence yields no command).
# - Otherwise the first non-blank line of the section that is not a heading,
#   an HTML comment, a "<placeholder>" line, or prose / a list item is used.
#   Prose and list lines are those starting with -, *, +, > or "N.", or
#   ending in ":" or "."; they are skipped and scanning continues, so a
#   prose-only section yields no command.
# - The section ends at the next "## " heading.
extract_verify_cmd() {
  local file="${1:-CLAUDE.md}"
  [ -f "$file" ] || return 0
  awk '
    function trim(s) { sub(/^[[:space:]]+/, "", s); sub(/[[:space:]]+$/, "", s); return s }
    BEGIN { in_verify=0; in_code=0; in_comment=0; fenced=0; done=0; bare="" }
    /^[[:space:]]*(```|~~~)/ {
      if (!in_code) { in_code=1; if (in_verify) fenced=1; next }
      in_code=0
      if (in_verify && fenced) exit
      next
    }
    in_code {
      if (in_verify && fenced && $0 ~ /[^[:space:]]/) { print trim($0); done=1; exit }
      next
    }
    !in_verify { if ($0 ~ /^## Verification[[:space:]]*$/) in_verify=1; next }
    /^## / { exit }
    in_comment { if ($0 ~ /-->/) in_comment=0; next }
    /^[[:space:]]*<!--/ { if ($0 !~ /-->/) in_comment=1; next }
    /^[[:space:]]*#/ { next }
    /^[[:space:]]*<[^>]*>[[:space:]]*$/ { next }
    /^[[:space:]]*([-*+>]|[0-9]+\.)/ { next }
    /[:.][[:space:]]*$/ { next }
    bare == "" && /[^[:space:]]/ { bare = trim($0) }
    END { if (!done && !fenced && bare != "") print bare }
  ' "$file"
}

# --print-verify-cmd [FILE]: print the parsed verification command and exit
# (used by tests; runs no checks).
if [ "${1:-}" = "--print-verify-cmd" ]; then
  extract_verify_cmd "${2:-CLAUDE.md}"
  exit 0
fi

echo "PR Pre-flight Checks"
echo "===================="
echo ""

# Detect default branch
DEFAULT_BRANCH=$(git symbolic-ref refs/remotes/origin/HEAD 2>/dev/null | sed 's@^refs/remotes/origin/@@' || echo "main")

# Step 1: Verify not on default branch
echo "1. Checking branch..."
CURRENT_BRANCH=$(git branch --show-current)
if [ "$CURRENT_BRANCH" = "$DEFAULT_BRANCH" ] || [ "$CURRENT_BRANCH" = "main" ] || [ "$CURRENT_BRANCH" = "master" ]; then
  echo "   ERROR: Cannot create PR from ${CURRENT_BRANCH} branch"
  exit 1
fi
echo "   Branch: ${CURRENT_BRANCH}"
echo ""

# Step 2: Run verification command from CLAUDE.md
echo "2. Running verification..."
VERIFY_CMD=$(extract_verify_cmd CLAUDE.md)

if [ -n "$VERIFY_CMD" ]; then
  echo "   Running: ${VERIFY_CMD}"
  if ! run_with_globstar "$VERIFY_CMD"; then
    echo "   ERROR: Verification failed"
    exit 2
  fi
  echo "   Verification passed"
else
  echo "   No verification command found in CLAUDE.md — skipping"
fi
echo ""

# Step 3: Check for uncommitted changes
echo "3. Git status:"
git status --short
echo ""

# Step 4: Check for existing PR
echo "4. Checking for existing PR..."
if gh pr view "${CURRENT_BRANCH}" 2>/dev/null; then
  echo "   PR already exists for this branch"
else
  echo "   No existing PR — ready to create one"
fi
echo ""

echo "Pre-flight checks complete!"
