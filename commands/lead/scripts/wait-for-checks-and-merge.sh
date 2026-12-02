#!/usr/bin/env bash
# wait-for-checks-and-merge.sh — wait for PR checks then merge
#
# Usage: bash "$CADENCE_ROOT/commands/lead/scripts/wait-for-checks-and-merge.sh"
#
# 1. Waits up to CHECKS_REGISTER_TIMEOUT seconds (default 60) for the current
#    PR to report at least one check (checks may not be registered yet right
#    after `git push`).
# 2. Waits up to 10 minutes for the checks to complete
#    (`gh pr checks --watch --fail-fast` returns immediately if checks are
#    already green).
# 3. Merges with `gh pr merge --squash` on success. `--delete-branch` is not
#    used (it fails in linked worktrees); the remote branch is deleted with
#    `git push origin --delete` instead (best-effort). If the merge command
#    exits non-zero but the PR state is MERGED, that is treated as success.
#
# Resolves `gtimeout` (macOS with GNU coreutils) or falls back to `timeout`
# (standard on Linux) internally, so callers never need to pass a resolved
# timeout command. On macOS without GNU coreutils, install via:
# brew install coreutils
#
# Environment:
#   CHECKS_REGISTER_TIMEOUT  seconds to wait for checks to register (default 60)
#   CHECKS_POLL_INTERVAL     seconds between registration polls (default 5)
#
# Exit codes:
#   0 - checks passed and merge succeeded
#   1 - checks failed or none registered (merge not attempted), or merge failed
#   2 - wait for checks timed out (merge not attempted)
#   3 - neither gtimeout nor timeout found on PATH

set -euo pipefail

TIMEOUT_CMD=$(command -v gtimeout || command -v timeout || true)
if [ -z "$TIMEOUT_CMD" ]; then
  echo "Error: neither gtimeout nor timeout found on PATH. On macOS, install via: brew install coreutils" >&2
  exit 3
fi

REGISTER_TIMEOUT="${CHECKS_REGISTER_TIMEOUT:-60}"
POLL_INTERVAL="${CHECKS_POLL_INTERVAL:-5}"
case "$REGISTER_TIMEOUT" in
  '' | *[!0-9]*)
    echo "Error: CHECKS_REGISTER_TIMEOUT must be a non-negative integer." >&2
    exit 1
    ;;
esac
case "$POLL_INTERVAL" in
  '' | *[!0-9]* | 0)
    echo "Error: CHECKS_POLL_INTERVAL must be a positive integer." >&2
    exit 1
    ;;
esac

# Step 1: wait for at least one check to be reported. Right after a push,
# `gh pr checks --watch` fails immediately with "no checks reported".
WAITED=0
while :; do
  CHECK_COUNT=$(gh pr checks --json name --jq 'length' 2>/dev/null || true)
  case "$CHECK_COUNT" in
    '' | *[!0-9]*) CHECK_COUNT=0 ;;
  esac
  if [ "$CHECK_COUNT" -gt 0 ]; then
    break
  fi
  if [ "$WAITED" -ge "$REGISTER_TIMEOUT" ]; then
    echo "Error: no checks reported for this PR after ${REGISTER_TIMEOUT}s. Merge not attempted." >&2
    exit 1
  fi
  echo "Waiting for PR checks to register (${WAITED}s/${REGISTER_TIMEOUT}s)..."
  sleep "$POLL_INTERVAL"
  WAITED=$((WAITED + POLL_INTERVAL))
done

# Step 2: wait for the checks to complete.
set +e
"$TIMEOUT_CMD" 600 gh pr checks --watch --fail-fast
STATUS=$?
set -e

if [ "$STATUS" -eq 124 ]; then
  echo "Error: timed out after 600s waiting for PR checks to complete. Merge not attempted." >&2
  exit 2
elif [ "$STATUS" -ne 0 ]; then
  echo "Error: PR checks failed. Merge not attempted." >&2
  exit 1
fi

# Delete the PR's remote branch without touching any local checkout.
# Best-effort: the repo may auto-delete merged branches. Skips fork PRs (the
# head branch is not on origin, and a same-named origin branch must not be
# deleted) and never deletes the default branch.
delete_remote_branch() {
  local pr_info head_ref cross_repo default_branch
  pr_info=$(gh pr view --json headRefName,isCrossRepository \
    --jq '[.headRefName, (.isCrossRepository | tostring)] | @tsv' 2>/dev/null || true)
  head_ref=$(printf '%s' "$pr_info" | cut -f1)
  cross_repo=$(printf '%s' "$pr_info" | cut -f2)
  if [ -z "$head_ref" ] || [ "$cross_repo" != "false" ]; then
    return 0
  fi
  default_branch=$(gh repo view --json defaultBranchRef --jq '.defaultBranchRef.name' 2>/dev/null || true)
  if [ -z "$default_branch" ] || [ "$head_ref" = "$default_branch" ]; then
    return 0
  fi
  git push origin --delete "$head_ref" >/dev/null 2>&1 || true
}

# Step 3: merge. No --delete-branch: from a linked worktree gh tries to check
# out the default branch locally, which fails when the main worktree has it
# checked out, even though the server-side merge succeeded.
if gh pr merge --squash; then
  delete_remote_branch
  exit 0
fi

PR_STATE=$(gh pr view --json state --jq '.state' 2>/dev/null || true)
if [ "$PR_STATE" = "MERGED" ]; then
  echo "Note: gh pr merge exited non-zero, but the PR is MERGED. Treating as success." >&2
  delete_remote_branch
  exit 0
fi

echo "Error: merge failed (PR state: ${PR_STATE:-unknown})." >&2
exit 1
