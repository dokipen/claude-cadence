#!/bin/bash
# Run pre-flight checks before creating a PR
#
# Usage: ./scripts/pr-preflight.sh
#
# This script:
# 1. Verifies you're not on the default branch
# 2. Runs the project's verification command (from the "## Verification"
#    section of CLAUDE.md, else AGENTS.md, else GEMINI.md; see docs/repo-config.md)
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

# Step 2: Run verification command from the repo's config file
echo "2. Running verification..."
VERIFY_CMD=""

# The first of CLAUDE.md, AGENTS.md, GEMINI.md holding a real "## Verification"
# heading supplies the command (bare line or fenced block; headings inside
# fenced examples are ignored).
PREFLIGHT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_CONFIG="$PREFLIGHT_DIR/../../project-ops/scripts/repo-config.sh"
VERIFY_FILE=$(bash "$REPO_CONFIG" file Verification)
if [ -n "$VERIFY_FILE" ]; then
  VERIFY_CMD=$(bash "$PREFLIGHT_DIR/extract-verify-cmd.sh" "$VERIFY_FILE")
fi

if [ -n "$VERIFY_CMD" ]; then
  echo "   Running (from ${VERIFY_FILE}): ${VERIFY_CMD}"
  if ! run_with_globstar "$VERIFY_CMD"; then
    echo "   ERROR: Verification failed"
    exit 2
  fi
  echo "   Verification passed"
else
  if [ -n "$VERIFY_FILE" ]; then
    echo "   No verification command found in ${VERIFY_FILE} — skipping"
    echo "   Notice: ${VERIFY_FILE} has a ## Verification heading but no command was parsed from it"
    echo "   (check for a section that holds only prose)"
  else
    echo "   No ## Verification section in CLAUDE.md, AGENTS.md or GEMINI.md — skipping"
  fi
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
