#!/usr/bin/env bash
# wait-for-checks-and-merge.sh — wait for PR checks then merge
#
# Usage: bash "$CADENCE_ROOT/commands/lead/scripts/wait-for-checks-and-merge.sh"
#
# 1. Waits up to CHECKS_REGISTER_TIMEOUT seconds (default 60) for the current
#    PR to report at least one check (checks may not be registered yet right
#    after `git push`).
# 2. Waits up to CHECKS_WAIT_TIMEOUT seconds (default 600) for the checks to
#    complete, polling `gh pr checks` and failing fast on a failed check.
#    GitHub can leave a check reported as pending after its Actions job has
#    concluded; such a check is judged by its job's conclusion (or its
#    workflow run's, once the run is completed) and logged as stale.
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
#   CHECKS_WAIT_TIMEOUT      seconds to wait for checks to complete (default 600)
#   CHECKS_POLL_INTERVAL     seconds between polls (default 5)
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
#
# Polls `gh pr checks` instead of using `--watch`: GitHub can leave a check
# run's status stuck at in_progress after its job has concluded, and
# `--watch` then waits forever. A check still reported pending is looked up
# in the Actions API; if its job has a conclusion, or its workflow run is
# completed, the check is judged by that conclusion.

# Print "pass" or "fail" for a pending check whose Actions job or workflow
# run has already concluded, after logging the stale status to stderr. Print
# nothing if it is really still running or is not an Actions check.
resolve_stale_check() {
  local name="$1" link="$2" rest repo run_id job_id conclusion source
  case "$link" in
    */actions/runs/*/job/*) ;;
    *) return 0 ;;
  esac
  rest=${link#*://*/}
  repo=${rest%%/actions/runs/*}
  run_id=${link#*/actions/runs/}
  run_id=${run_id%%/*}
  job_id=${link##*/job/}
  job_id=${job_id%%[!0-9]*}
  case "$repo" in
    */*/* | /* | */ | *[!A-Za-z0-9._/-]*) return 0 ;;
    */*) ;;
    *) return 0 ;;
  esac
  case "$run_id" in '' | *[!0-9]*) return 0 ;; esac
  case "$job_id" in '' | *[!0-9]*) return 0 ;; esac

  source="job"
  conclusion=$("$TIMEOUT_CMD" 60 gh api "repos/$repo/actions/jobs/$job_id" \
    --jq '.conclusion // ""' 2>/dev/null || true)
  if [ -z "$conclusion" ]; then
    source="workflow run"
    conclusion=$("$TIMEOUT_CMD" 60 gh api "repos/$repo/actions/runs/$run_id" \
      --jq 'if .status == "completed" then (.conclusion // "") else "" end' 2>/dev/null || true)
  fi
  case "$conclusion" in
    '' | *[!a-z_]*) return 0 ;;
  esac
  echo "Note: check '$name' is reported pending, but its $source concluded '$conclusion' (stale pending status). Judging it by that conclusion." >&2
  case "$conclusion" in
    success | neutral | skipped) echo pass ;;
    *) echo fail ;;
  esac
}

WAIT_TIMEOUT="${CHECKS_WAIT_TIMEOUT:-600}"
case "$WAIT_TIMEOUT" in
  '' | *[!0-9]*)
    echo "Error: CHECKS_WAIT_TIMEOUT must be a non-negative integer." >&2
    exit 1
    ;;
esac

TAB=$(printf '\t')
RESOLVED=""   # "<link><TAB><pass|fail>" lines for stale checks already judged
DEADLINE=$((SECONDS + WAIT_TIMEOUT))
while :; do
  # gh exits non-zero while checks are pending; the JSON is still printed.
  CHECKS=$("$TIMEOUT_CMD" 60 gh pr checks --json name,bucket,link \
    --jq '.[] | [.bucket, .name, .link] | @tsv' 2>/dev/null || true)
  FAILED=""
  PENDING=""
  while IFS="$TAB" read -r bucket name link; do
    [ -n "$bucket" ] || continue
    case "$bucket" in
      pass | skipping) continue ;;
      fail | cancel)
        FAILED="$FAILED  - $name ($bucket)"$'\n'
        continue
        ;;
    esac
    verdict=""
    if [ -n "$link" ]; then
      verdict=$(printf '%s\n' "$RESOLVED" | awk -F'\t' -v l="$link" '$1 == l { print $2; exit }')
      if [ -z "$verdict" ]; then
        verdict=$(resolve_stale_check "$name" "$link" </dev/null)
        [ -z "$verdict" ] || RESOLVED="$RESOLVED$link$TAB$verdict"$'\n'
      fi
    fi
    case "$verdict" in
      pass) ;;
      fail) FAILED="$FAILED  - $name (stale pending, job failed)"$'\n' ;;
      *) PENDING="$PENDING  - $name"$'\n' ;;
    esac
  done <<EOF
$CHECKS
EOF

  if [ -n "$FAILED" ]; then
    printf 'Error: PR checks failed. Merge not attempted.\n%s' "$FAILED" >&2
    exit 1
  fi
  if [ -n "$CHECKS" ] && [ -z "$PENDING" ]; then
    echo "All PR checks passed."
    break
  fi
  if [ "$SECONDS" -ge "$DEADLINE" ]; then
    printf 'Error: timed out after %ss waiting for PR checks to complete. Merge not attempted.\n%s' \
      "$WAIT_TIMEOUT" "$PENDING" >&2
    exit 2
  fi
  echo "Waiting for PR checks to complete ($((WAIT_TIMEOUT - DEADLINE + SECONDS))s/${WAIT_TIMEOUT}s)..."
  sleep "$POLL_INTERVAL"
done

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
