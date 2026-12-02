#!/usr/bin/env bash
# Fail if any job in a workflow file does not use the canonical fork-safe
# runs-on expression. Fork PRs must run on ubuntu-latest, never on the
# self-hosted runner; a job whose runs-on drifts from this exact expression
# could silently put fork code on self-hosted.
#
# Usage: check-runs-on.sh [workflow-file]   (default: .github/workflows/ci.yml)
#
# Jobs listed in EXEMPT_JOBS are skipped (ci-status runs only on ubuntu-latest
# and checks out no code). Every other job must have exactly one job-level
# runs-on line whose value is exactly CANONICAL. A missing runs-on, a
# block-style (multi-line) runs-on, or any other value fails.
#
# Plain awk, no yq or PyYAML, so it runs the same on the self-hosted runner
# and on ubuntu-latest.

set -euo pipefail

WORKFLOW="${1:-.github/workflows/ci.yml}"
CANONICAL=$(cat <<'EOF'
${{ (github.event_name == 'pull_request' && github.event.pull_request.head.repo.fork) && 'ubuntu-latest' || fromJSON('["self-hosted","Linux","X64"]') }}
EOF
)
EXEMPT_JOBS="ci-status"

if [[ ! -f "$WORKFLOW" ]]; then
  echo "ERROR: workflow file not found: $WORKFLOW" >&2
  exit 2
fi

awk -v canonical="$CANONICAL" -v exempt=" $EXEMPT_JOBS " -v file="$WORKFLOW" '
function indent_of(s) { match(s, /^ */); return RLENGTH }
function finish_job() {
  if (job == "") return
  if (index(exempt, " " job " ") > 0) { job = ""; return }
  if (count == 0) {
    printf "%s:%d: job \"%s\" has no runs-on\n", file, job_line, job
    bad++
  } else if (count > 1) {
    printf "%s:%d: job \"%s\" has %d runs-on lines\n", file, job_line, job, count
    bad++
  } else if (value != canonical) {
    printf "%s:%d: job \"%s\" runs-on differs from the canonical fork-safe expression\n", file, value_line, job
    printf "  found:    %s\n  expected: %s\n", (value == "" ? "(empty; block-style runs-on is not allowed)" : value), canonical
    bad++
  }
  job = ""
}
{
  line = $0
  sub(/\r$/, "", line)
}
# Skip blank lines and comment-only lines everywhere.
line ~ /^[ \t]*(#.*)?$/ { next }
!in_jobs {
  if (line ~ /^jobs:[ \t]*(#.*)?$/) { in_jobs = 1; job_indent = -1 }
  next
}
{
  ind = indent_of(line)
  # A new top-level key ends the jobs map.
  if (ind == 0) { finish_job(); in_jobs = 0; done = 1; next }
  if (job_indent < 0) job_indent = ind
  if (ind == job_indent) {
    finish_job()
    key = line
    sub(/^ */, "", key)
    if (key !~ /^[A-Za-z0-9_-]+:[ \t]*(#.*)?$/) {
      printf "%s:%d: cannot parse job key: %s\n", file, NR, line
      bad++
      next
    }
    sub(/:.*/, "", key)
    job = key; job_line = NR; count = 0; value = ""; prop_indent = -1
    jobs_seen++
    next
  }
  if (job == "" || ind < job_indent) next
  if (prop_indent < 0) prop_indent = ind
  if (ind == prop_indent && line ~ /^ *runs-on:/) {
    count++
    value = line
    sub(/^ *runs-on:[ \t]*/, "", value)
    sub(/[ \t]+$/, "", value)
    value_line = NR
  }
}
END {
  finish_job()
  if (jobs_seen == 0) {
    printf "%s: no jobs found under a top-level jobs: key\n", file
    bad++
  }
  if (bad > 0) {
    printf "%d problem(s) found. Every job except%smust use the canonical fork-safe runs-on expression (see .github/scripts/check-runs-on.sh).\n", bad, exempt
    exit 1
  }
  printf "OK: %d job(s) in %s checked; all non-exempt jobs use the canonical fork-safe runs-on.\n", jobs_seen, file
}
' "$WORKFLOW"
