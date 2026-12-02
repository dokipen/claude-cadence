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
# 3. Merges with `gh pr merge --squash --match-head-commit <head read at the
#    start>` on success, so a push during the wait fails the merge instead of
#    merging unchecked code. `--delete-branch` is not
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
#   CHECKS_STALE_INTERVAL    seconds between Actions API lookups of pending
#                            checks that are still running (default 30)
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
#
# The check's link is only trusted when it is bound to this PR: it must be
# an Actions job link in this repo (same host), the check must come from an
# Actions workflow, and the job (or run) must be for the PR's head commit,
# with the job's run id and name matching the link and the check. A pending
# third-party status pointing at some other successful job stays pending.

# Fields from gh are joined with the unit separator (non-whitespace IFS, so
# empty fields are kept) after control characters are stripped, so names
# from checks cannot reach the terminal with escape sequences.
US=$(printf '\037')
CLEAN='(. // "") | tostring | explode | map(select(. >= 32 and . != 127)) | implode | .[0:300]'

REPO_INFO=$("$TIMEOUT_CMD" 30 gh repo view --json url,nameWithOwner \
  --jq "[(.url | $CLEAN), (.nameWithOwner | $CLEAN)] | join(\"\\u001f\")" 2>/dev/null || true)
IFS="$US" read -r REPO_URL REPO_NAME <<EOF || true
$REPO_INFO
EOF
REPO_HOST=${REPO_URL#*://}
REPO_HOST=${REPO_HOST%%/*}
PR_HEAD=$("$TIMEOUT_CMD" 30 gh pr view --json headRefOid --jq '.headRefOid // ""' 2>/dev/null || true)
case "$REPO_URL" in https://*/*/*) ;; *) REPO_URL="" ;; esac
case "$REPO_NAME" in */* ) ;; *) REPO_URL="" ;; esac
case "$REPO_NAME$REPO_HOST" in *[!A-Za-z0-9._/:-]* | *..*) REPO_URL="" ;; esac
case "$PR_HEAD" in '' | *[!0-9a-f]*) REPO_URL="" ;; esac
if [ -z "$REPO_URL" ]; then
  echo "Note: could not read this repo or the PR head commit; pending checks will not be checked for stale status." >&2
fi

# Print "pass" or "fail <why>" for a pending check whose Actions job or
# workflow run has already concluded, after logging the stale status to
# stderr. Print nothing if it is still running, is not an Actions check of
# this PR, or cannot be looked up.
resolve_stale_check() {
  local name="$1" link="$2" rest run_id job_id info conclusion sha job_run job_name status source
  [ -n "$REPO_URL" ] || return 0
  case "$link" in
    "$REPO_URL"/actions/runs/*/job/*) ;;
    *) return 0 ;;
  esac
  rest=${link#"$REPO_URL"/actions/runs/}
  run_id=${rest%%/*}
  job_id=${rest#*/job/}
  job_id=${job_id%%[?#/]*}
  case "$run_id" in '' | *[!0-9]*) return 0 ;; esac
  case "$job_id" in '' | *[!0-9]*) return 0 ;; esac

  source="job"
  info=$("$TIMEOUT_CMD" 30 gh api "repos/$REPO_NAME/actions/jobs/$job_id" --hostname "$REPO_HOST" \
    --jq "[(.conclusion | $CLEAN), (.head_sha | $CLEAN), (.run_id | $CLEAN), (.name | $CLEAN)] | join(\"\\u001f\")" \
    2>/dev/null || true)
  IFS="$US" read -r conclusion sha job_run job_name <<EOF || true
$info
EOF
  if [ "$sha" != "$PR_HEAD" ] || [ "$job_run" != "$run_id" ] || [ "$job_name" != "$name" ]; then
    return 0
  fi
  if [ -z "$conclusion" ]; then
    source="workflow run"
    info=$("$TIMEOUT_CMD" 30 gh api "repos/$REPO_NAME/actions/runs/$run_id" --hostname "$REPO_HOST" \
      --jq "[(.status | $CLEAN), (.conclusion | $CLEAN), (.head_sha | $CLEAN)] | join(\"\\u001f\")" \
      2>/dev/null || true)
    IFS="$US" read -r status conclusion sha <<EOF || true
$info
EOF
    if [ "$status" != "completed" ] || [ "$sha" != "$PR_HEAD" ]; then
      return 0
    fi
  fi
  case "$conclusion" in
    '' | *[!a-z_]*) return 0 ;;
  esac
  echo "Note: check '$name' is reported pending, but its $source concluded '$conclusion' (stale pending status). Judging it by that conclusion." >&2
  case "$conclusion" in
    success | neutral | skipped) echo pass ;;
    *) echo "fail stale pending, $source concluded '$conclusion'" ;;
  esac
}

WAIT_TIMEOUT="${CHECKS_WAIT_TIMEOUT:-600}"
case "$WAIT_TIMEOUT" in
  '' | *[!0-9]*)
    echo "Error: CHECKS_WAIT_TIMEOUT must be a non-negative integer." >&2
    exit 1
    ;;
esac

# Seconds between Actions API lookups of checks that are still running, so
# several long-running checks do not exhaust the API rate limit.
STALE_INTERVAL="${CHECKS_STALE_INTERVAL:-30}"
case "$STALE_INTERVAL" in
  '' | *[!0-9]*)
    echo "Error: CHECKS_STALE_INTERVAL must be a non-negative integer." >&2
    exit 1
    ;;
esac

RESOLVED=""   # "<link><US><verdict>" lines for stale checks already judged
NEXT_LOOKUP=0
FIRST_POLL=true
DEADLINE=$((SECONDS + WAIT_TIMEOUT))
while :; do
  # gh exits non-zero while checks are pending; the JSON is still printed.
  CHECKS=$("$TIMEOUT_CMD" 30 gh pr checks --json name,bucket,link,workflow \
    --jq ".[] | [.bucket, .name, .link, .workflow] | map($CLEAN) | join(\"\\u001f\")" \
    2>/dev/null || true)
  FAILED=""
  PENDING=""
  # Look up running checks on the first poll, then every STALE_INTERVAL
  # seconds, and not once the deadline has passed.
  LOOKUP=false
  if [ "$FIRST_POLL" = true ] || { [ "$SECONDS" -ge "$NEXT_LOOKUP" ] && [ "$SECONDS" -lt "$DEADLINE" ]; }; then
    LOOKUP=true
    NEXT_LOOKUP=$((SECONDS + STALE_INTERVAL))
  fi
  while IFS="$US" read -r bucket name link workflow; do
    [ -n "$bucket" ] || continue
    case "$bucket" in
      pass | skipping) continue ;;
      fail | cancel)
        FAILED="$FAILED  - $name ($bucket)"$'\n'
        continue
        ;;
    esac
    verdict=""
    if [ -n "$link" ] && [ -n "$workflow" ]; then
      verdict=$(printf '%s\n' "$RESOLVED" | LINK="$link" awk -F"$US" '$1 == ENVIRON["LINK"] { print $2; exit }')
      # The first poll may look up past a zero timeout; later lookups stop
      # at the deadline, even partway through a poll.
      if [ -z "$verdict" ] && [ "$LOOKUP" = true ] \
        && { [ "$FIRST_POLL" = true ] || [ "$SECONDS" -lt "$DEADLINE" ]; }; then
        verdict=$(resolve_stale_check "$name" "$link" </dev/null)
        [ -z "$verdict" ] || RESOLVED="$RESOLVED$link$US$verdict"$'\n'
      fi
    fi
    case "$verdict" in
      pass) ;;
      fail*) FAILED="$FAILED  - $name (${verdict#fail })"$'\n' ;;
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
  FIRST_POLL=false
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
# --match-head-commit: if the branch was pushed after PR_HEAD was read (the
# checks judged above may then be for an older commit), GitHub refuses the
# merge instead of merging unchecked code.
MERGE_ARGS=(--squash)
case "$PR_HEAD" in
  '' | *[!0-9a-f]*) ;;
  *) MERGE_ARGS+=(--match-head-commit "$PR_HEAD") ;;
esac
if gh pr merge "${MERGE_ARGS[@]}"; then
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
