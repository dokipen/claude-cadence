#!/usr/bin/env bash
# Fail if any job in a workflow file does not use the canonical fork-safe
# runs-on expression. Fork PRs must run on ubuntu-latest, never on the
# self-hosted runner; a job whose runs-on drifts from this exact expression
# could silently put fork code on self-hosted.
#
# Usage: check-runs-on.sh [workflow-file]   (default: .github/workflows/ci.yml)
#
# Rules:
#   - Every job except those in HOSTED_ONLY_JOBS must have exactly one
#     job-level runs-on line whose value is exactly CANONICAL.
#   - Jobs in HOSTED_ONLY_JOBS (ci-status) must have exactly
#     "runs-on: ubuntu-latest", no job-level uses:, and no actions/checkout:
#     they only read needs results and never touch PR code.
#   - Job properties must be plain lowercase keys (if:, needs:, runs-on:, ...).
#     Quoted keys, odd casing ("Runs-On"), flow maps and anchors/merge keys
#     fail closed, so a second, differently spelled runs-on cannot hide.
#   - The workflow must not use the pull_request_target, workflow_run or
#     issue_comment triggers. The canonical expression only recognises forks
#     under event_name == 'pull_request'; under those events fork-controlled
#     runs would resolve to self-hosted.
#
# Plain awk (POSIX; works with mawk, gawk and BSD awk), no yq or PyYAML, so it
# runs the same on the self-hosted runner and on ubuntu-latest.

set -euo pipefail

WORKFLOW="${1:-.github/workflows/ci.yml}"
CANONICAL=$(cat <<'EOF'
${{ (github.event_name == 'pull_request' && github.event.pull_request.head.repo.fork) && 'ubuntu-latest' || fromJSON('["self-hosted","Linux","X64"]') }}
EOF
)
HOSTED_ONLY_JOBS="ci-status"

if [[ ! -f "$WORKFLOW" ]]; then
  echo "ERROR: workflow file not found: $WORKFLOW" >&2
  exit 2
fi

awk -v canonical="$CANONICAL" -v hosted=" $HOSTED_ONLY_JOBS " -v file="$WORKFLOW" '
function indent_of(s) { match(s, /^ */); return RLENGTH }
function problem(n, msg) { printf "%s:%d: %s\n", file, n, msg; bad++ }
function finish_job(   is_hosted, want) {
  if (job == "") return
  is_hosted = index(hosted, " " job " ") > 0
  want = is_hosted ? "ubuntu-latest" : canonical
  if (count == 0) {
    problem(job_line, "job \"" job "\" has no runs-on")
  } else if (count > 1) {
    problem(job_line, "job \"" job "\" has " count " runs-on lines")
  } else if (value != want) {
    problem(value_line, "job \"" job "\" runs-on differs from the " (is_hosted ? "required ubuntu-latest" : "canonical fork-safe expression"))
    printf "  found:    %s\n  expected: %s\n", (value == "" ? "(empty; block-style runs-on is not allowed)" : value), want
  }
  if (is_hosted && uses_line) problem(uses_line, "hosted-only job \"" job "\" must not be a reusable-workflow (uses:) job")
  if (is_hosted && checkout_line) problem(checkout_line, "hosted-only job \"" job "\" must not check out code")
  job = ""
}
{
  line = $0
  sub(/\r$/, "", line)
}
# Skip blank lines and comment-only lines everywhere.
line ~ /^[ \t]*(#.*)?$/ { next }
# Triggers under which the fork check in the canonical expression does not
# apply. Matched anywhere outside comments: fail closed.
line ~ /(^|[^A-Za-z0-9_])(pull_request_target|workflow_run|issue_comment)([^A-Za-z0-9_]|$)/ {
  problem(NR, "forbidden trigger or reference (pull_request_target, workflow_run, issue_comment): the fork-safe runs-on only works for pull_request")
}
line ~ /^\t/ || line ~ /^ *\t/ { problem(NR, "tab indentation is not allowed"); next }
!in_jobs {
  if (line ~ /^jobs:[ \t]*(#.*)?$/) { in_jobs = 1; job_indent = -1 }
  else if (line ~ /^["\047]?jobs["\047]?[ \t]*:/) problem(NR, "cannot parse jobs: key: " line)
  next
}
{
  ind = indent_of(line)
  # A new top-level key ends the jobs map.
  if (ind == 0) { finish_job(); in_jobs = 0; next }
  if (job_indent < 0) job_indent = ind
  if (ind < job_indent) { problem(NR, "unexpected indentation in jobs: " line); next }
  if (ind == job_indent) {
    finish_job()
    key = line
    sub(/^ */, "", key)
    if (key !~ /^[A-Za-z0-9_-]+:[ \t]*(#.*)?$/) {
      problem(NR, "cannot parse job key: " line)
      next
    }
    sub(/:.*/, "", key)
    job = key; job_line = NR; count = 0; value = ""; prop_indent = -1
    uses_line = 0; checkout_line = 0; prev_runs_on = 0
    jobs_seen++
    next
  }
  if (job == "") next
  if (prop_indent < 0) prop_indent = ind
  if (line ~ /actions\/checkout/) checkout_line = NR
  if (ind < prop_indent) { problem(NR, "unexpected indentation in job \"" job "\": " line); next }
  # A deeper line right after runs-on continues its value (multi-line plain
  # scalar or block sequence), so the value would not be exactly canonical.
  if (ind > prop_indent && prev_runs_on) problem(NR, "job \"" job "\" runs-on continues onto another line")
  prev_runs_on = 0
  if (ind != prop_indent) next
  if (line !~ /^ *[a-z0-9_-]+:([ \t]|$)/) {
    problem(NR, "job \"" job "\" has a property that is not a plain lowercase key: " line)
    next
  }
  if (line ~ /^ *uses:/) uses_line = NR
  if (line ~ /^ *runs-on:/) {
    count++
    value = line
    sub(/^ *runs-on:[ \t]*/, "", value)
    sub(/[ \t]+$/, "", value)
    value_line = NR
    prev_runs_on = 1
  }
}
END {
  finish_job()
  if (jobs_seen == 0) problem(NR, "no jobs found under a top-level jobs: key")
  if (bad > 0) {
    printf "%d problem(s) found. See the rules at the top of .github/scripts/check-runs-on.sh.\n", bad
    exit 1
  }
  printf "OK: %d job(s) in %s checked; all jobs use the canonical fork-safe runs-on (hosted-only:%s).\n", jobs_seen, file, substr(hosted, 1, length(hosted) - 1)
}
' "$WORKFLOW"
