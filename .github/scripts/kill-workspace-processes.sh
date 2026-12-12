#!/usr/bin/env bash
# Kill processes left behind by a CI job: every process whose command line
# contains "$KILL_DIR/" (default: "$GITHUB_WORKSPACE/"). SIGTERM first, then
# SIGKILL for whatever is still there after the grace period. Succeeds when
# nothing matches. Run it in an `if: always()` step before the workspace is
# deleted, so a test that leaked a server (ticket 858) can't keep it running on
# the self-hosted runner after the job ends.
#
# The directory comes from the environment, not an argument, so this script's
# own command line never matches it. The trailing "/" keeps one runner's
# workspace from matching another whose path merely starts with the same text
# (e.g. actions-runner-1 vs actions-runner-10).
#
# Usage: bash .github/scripts/kill-workspace-processes.sh
# Env:   KILL_DIR (default $GITHUB_WORKSPACE), KILL_GRACE_SECONDS (default 5),
#        KILL_DRY_RUN (non-empty: print the matching pids and signal nothing)

set -uo pipefail

dir=${KILL_DIR:-${GITHUB_WORKSPACE:-}}
grace=${KILL_GRACE_SECONDS:-5}

case "$dir" in
  /?*) ;;
  *)
    echo "kill-workspace-processes: KILL_DIR or GITHUB_WORKSPACE must be an absolute path other than /" >&2
    exit 2
    ;;
esac
case "$grace" in
  '' | *[!0-9]*)
    echo "kill-workspace-processes: KILL_GRACE_SECONDS must be a whole number" >&2
    exit 2
    ;;
esac
dir=${dir%/}

# Pids (other than this shell) whose command line contains "$dir/". The needle
# goes to awk through awk's own environment (not ps's: a prefix assignment on
# the first command of a pipeline does not reach the others), so neither ps nor
# awk matches itself. awk also refuses an empty needle: BSD awk's index(s, "")
# is 1, which would match every process.
matching() {
  ps -eo pid=,args= |
    NEEDLE="$dir/" SELF=$$ awk '
      BEGIN { n = ENVIRON["NEEDLE"]; self = ENVIRON["SELF"]; if (length(n) < 3 || self == "") exit 3 }
      $1 != self && index($0, n) { print $1 }'
}

signal_all() {
  local sig=$1 pid
  shift
  for pid in "$@"; do
    kill "-$sig" "$pid" 2>/dev/null || true
  done
}

if ! found=$(matching); then
  echo "kill-workspace-processes: could not list processes; killing nothing" >&2
  exit 2
fi
read -r -a pids <<<"$(echo "$found" | tr '\n' ' ')"
if [ -n "${KILL_DRY_RUN:-}" ]; then
  # List the matches and signal nothing (used by the self-test as a safety check).
  if [ "${#pids[@]}" -gt 0 ]; then printf '%s\n' "${pids[@]}"; fi
  exit 0
fi
if [ "${#pids[@]}" -eq 0 ]; then
  echo "kill-workspace-processes: no processes under $dir"
  exit 0
fi

echo "kill-workspace-processes: SIGTERM to ${#pids[@]} process(es) under $dir:"
ps -o pid=,args= -p "$(IFS=,; echo "${pids[*]}")" 2>/dev/null | sed 's/^/  /' || true
signal_all TERM "${pids[@]}"

# Poll, re-scanning by command line each time rather than reusing the pids, so a
# pid recycled by an unrelated process is never signalled.
deadline=$((SECONDS + grace))
while :; do
  read -r -a pids <<<"$(matching | tr '\n' ' ')"
  [ "${#pids[@]}" -eq 0 ] && break
  [ "$SECONDS" -ge "$deadline" ] && break
  sleep 0.2
done

if [ "${#pids[@]}" -gt 0 ]; then
  echo "kill-workspace-processes: SIGKILL to ${#pids[@]} process(es) still running after ${grace}s"
  signal_all KILL "${pids[@]}"
  sleep 0.5
  read -r -a pids <<<"$(matching | tr '\n' ' ')"
  if [ "${#pids[@]}" -gt 0 ]; then
    # Owned by another user, say: report it, but don't fail the job over it.
    echo "kill-workspace-processes: warning: could not kill: ${pids[*]}" >&2
  fi
fi
echo "kill-workspace-processes: done"
exit 0
