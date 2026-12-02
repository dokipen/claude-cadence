#!/usr/bin/env bash
# Tests for wait-for-checks-and-merge.sh, with gh, git and timeout stubbed on
# PATH. The gh stub serves fixture JSON and applies the script's --jq
# expressions with the real jq, so those expressions are exercised too.
# Run from any directory:
#   bash commands/lead/scripts/tests/test-wait-for-checks-and-merge.sh

set -uo pipefail

PASS=0
FAIL=0

ok()   { echo "PASS: $1"; PASS=$((PASS + 1)); }
fail() { echo "FAIL: $1"; FAIL=$((FAIL + 1)); }

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="$SCRIPT_DIR/../wait-for-checks-and-merge.sh"

if ! command -v jq >/dev/null 2>&1; then
  echo "ERROR: jq is required to run these tests"
  exit 2
fi

ROOT="$(mktemp -d)"
trap 'rm -rf "$ROOT"' EXIT

BIN="$ROOT/bin"
mkdir -p "$BIN"

# gh stub. Fixtures live in $STUB_DIR:
#   checks.json        output of `gh pr checks --json ...`
#   checks.<n>.json    used instead on the n-th checks poll, if present
#   jobs/<id>.json     output of `gh api repos/<repo>/actions/jobs/<id>`
#   runs/<id>.json     output of `gh api repos/<repo>/actions/runs/<id>`
#   repo.json, pr.json output of `gh repo view` / `gh pr view`
# Every call is appended to $STUB_DIR/calls.
cat > "$BIN/gh" <<'STUB'
#!/usr/bin/env bash
set -u
echo "gh $*" >> "$STUB_DIR/calls"
jq_expr=""
prev=""
for a in "$@"; do
  [ "$prev" = "--jq" ] && jq_expr="$a"
  prev="$a"
done
emit() {
  if [ -n "$jq_expr" ]; then jq -r "$jq_expr" "$1"; else cat "$1"; fi
}
case "$1 $2" in
  "pr checks")
    if [ "$*" = "pr checks --json name --jq length" ]; then
      f="$STUB_DIR/checks.json"
    else
      n=$(( $(cat "$STUB_DIR/polls" 2>/dev/null || echo 0) + 1 ))
      echo "$n" > "$STUB_DIR/polls"
      f="$STUB_DIR/checks.$n.json"
      [ -f "$f" ] || f="$STUB_DIR/checks.json"
    fi
    emit "$f"
    # Like gh: exit 8 while any check is pending.
    if jq -e 'any(.[]; .bucket == "pending")' "$f" >/dev/null; then
      exit 8
    fi
    ;;
  "pr merge") exit 0 ;;
  "pr view") emit "$STUB_DIR/pr.json" ;;
  "repo view") emit "$STUB_DIR/repo.json" ;;
  api*)
    path="$2"
    case "$path" in
      repos/acme/widgets/actions/jobs/*) f="$STUB_DIR/jobs/${path##*/}.json" ;;
      repos/acme/widgets/actions/runs/*) f="$STUB_DIR/runs/${path##*/}.json" ;;
      *) exit 1 ;;
    esac
    [ -f "$f" ] || exit 1
    emit "$f"
    ;;
  *) exit 1 ;;
esac
STUB

cat > "$BIN/git" <<'STUB'
#!/usr/bin/env bash
echo "git $*" >> "$STUB_DIR/calls"
STUB

# timeout/gtimeout stub: drop the duration and run the command.
cat > "$BIN/gtimeout" <<'STUB'
#!/usr/bin/env bash
shift
exec "$@"
STUB
cp "$BIN/gtimeout" "$BIN/timeout"
chmod +x "$BIN/gh" "$BIN/git" "$BIN/gtimeout" "$BIN/timeout"

HEAD_SHA="0123456789abcdef0123456789abcdef01234567"
OLD_SHA="fedcba9876543210fedcba9876543210fedcba98"
LINK_BASE="https://github.com/acme/widgets/actions/runs/100/job"

# new_case <name>: fresh fixture dir; sets STUB_DIR.
new_case() {
  STUB_DIR="$ROOT/$1"
  mkdir -p "$STUB_DIR/jobs" "$STUB_DIR/runs"
  : > "$STUB_DIR/calls"
  echo '{"url":"https://github.com/acme/widgets","nameWithOwner":"acme/widgets","defaultBranchRef":{"name":"main"}}' \
    > "$STUB_DIR/repo.json"
  echo "{\"headRefOid\":\"$HEAD_SHA\",\"headRefName\":\"803-branch\",\"isCrossRepository\":false,\"state\":\"MERGED\"}" \
    > "$STUB_DIR/pr.json"
  export STUB_DIR
}

# run_script: run with stubs; sets RC and ERR.
run_script() {
  PATH="$BIN:$PATH" CHECKS_WAIT_TIMEOUT="${WAIT:-0}" CHECKS_POLL_INTERVAL=1 \
    bash "$SCRIPT" >"$STUB_DIR/out" 2>"$STUB_DIR/err"
  RC=$?
  ERR=$(cat "$STUB_DIR/err")
}

# expect_merged <desc> yes|no
expect_merged() {
  local got=no
  grep -q "^gh pr merge" "$STUB_DIR/calls" && got=yes
  if [ "$got" = "$2" ]; then ok "$1: merged=$2"; else fail "$1: merged=$got, want $2"; fi
}

# check <desc> <command...>: pass if the command succeeds.
check() {
  local desc="$1"
  shift
  if "$@"; then ok "$desc"; else fail "$desc"; fi
}

expect_rc() {
  if [ "$RC" -eq "$2" ]; then ok "$1: exit $2"; else fail "$1: exit $RC, want $2 (stderr: $ERR)"; fi
}

no_api_calls() { ! grep -q '^gh api' "$STUB_DIR/calls"; }
not_stale() { ! grep -q 'stale' "$STUB_DIR/err"; }

# checks_json <bucket:name:job_id>... : print a checks array (Actions checks)
checks_json() {
  local spec bucket name job
  local json="["
  for spec in "$@"; do
    IFS=: read -r bucket name job <<<"$spec"
    [ "$json" = "[" ] || json="$json,"
    json="$json{\"bucket\":\"$bucket\",\"name\":\"$name\",\"link\":\"$LINK_BASE/$job\",\"workflow\":\"CI\"}"
  done
  echo "$json]"
}
checks() { checks_json "$@" > "$STUB_DIR/checks.json"; }

# job <id> <status> <conclusion-json> [name] [head_sha] [run_id]
job() {
  echo "{\"status\":\"$2\",\"conclusion\":$3,\"name\":\"${4-changes}\",\"head_sha\":\"${5:-$HEAD_SHA}\",\"run_id\":${6:-100}}" \
    > "$STUB_DIR/jobs/$1.json"
}
# run <id> <status> <conclusion-json> [head_sha]
run() {
  echo "{\"status\":\"$2\",\"conclusion\":$3,\"head_sha\":\"${4:-$HEAD_SHA}\"}" > "$STUB_DIR/runs/$1.json"
}

# 1. All checks green: merge.
new_case all-pass
checks pass:build:1 skipping:docs:2
run_script
expect_rc "all checks pass" 0
expect_merged "all checks pass" yes
check "all checks pass: no Actions API calls" no_api_calls
check "all checks pass: merge pinned to the PR head" \
  grep -qx "gh pr merge --squash --match-head-commit $HEAD_SHA" "$STUB_DIR/calls"

# 1b. Without a readable PR head, merge is not pinned (and nothing is
# judged stale).
new_case no-head
checks pass:build:1
echo '{}' > "$STUB_DIR/pr.json"
run_script
expect_rc "no PR head" 0
check "no PR head: merge not pinned" grep -qx "gh pr merge --squash" "$STUB_DIR/calls"

# 2. Stale pending check whose job concluded success (the #803 case): merge
# without waiting, and log the stale check.
new_case stale-job-success
checks pass:agent-hub-test:1 pending:changes:2 pass:ci-status:3
job 2 in_progress '"success"'
run_script
expect_rc "stale pending, job success" 0
expect_merged "stale pending, job success" yes
check "stale pending, job success: logs the stale check" \
  grep -q "check 'changes' is reported pending, but its job concluded 'success' (stale pending status)" "$STUB_DIR/err"

# 3. Stale pending check with no job conclusion, but its workflow run is
# completed: judged by the run's conclusion.
new_case stale-run-completed
checks pending:changes:2
job 2 in_progress null
run 100 completed '"success"'
run_script
expect_rc "stale pending, run completed" 0
expect_merged "stale pending, run completed" yes
check "stale pending, run completed: logs the stale check" \
  grep -q "check 'changes'.*workflow run concluded 'success'" "$STUB_DIR/err"

# 4. Stale pending check whose job failed: fail without merging, naming the
# source of the conclusion.
new_case stale-job-failure
checks pass:build:1 pending:changes:2
job 2 in_progress '"failure"'
run_script
expect_rc "stale pending, job failure" 1
expect_merged "stale pending, job failure" no
check "stale pending, job failure: named with its source" \
  grep -q "changes (stale pending, job concluded 'failure')" "$STUB_DIR/err"

# 5. Run-level failure is reported as the workflow run's conclusion.
new_case stale-run-failure
checks pending:changes:2
job 2 in_progress null
run 100 completed '"failure"'
run_script
expect_rc "stale pending, run failure" 1
check "stale pending, run failure: named with its source" \
  grep -q "changes (stale pending, workflow run concluded 'failure')" "$STUB_DIR/err"

# 6. Check really still running: keep waiting until the timeout.
new_case really-pending
checks pending:changes:2
job 2 in_progress null
run 100 in_progress null
run_script
expect_rc "really pending" 2
expect_merged "really pending" no
check "really pending: not logged as stale" not_stale
check "really pending: named in the timeout error" grep -q '^  - changes$' "$STUB_DIR/err"

# 7. A failed check fails fast.
new_case failed-check
checks fail:build:1 pending:changes:2
run_script
expect_rc "failed check" 1
expect_merged "failed check" no
check "failed check: named" grep -q "build (fail)" "$STUB_DIR/err"

# 8. A pending check that is not an Actions job is never judged stale.
new_case non-actions
echo '[{"bucket":"pending","name":"external","link":"https://ci.example.com/build/7","workflow":""}]' \
  > "$STUB_DIR/checks.json"
run_script
expect_rc "non-Actions pending" 2
check "non-Actions pending: no Actions API calls" no_api_calls

# 9. A third-party status (no workflow) linking to a successful Actions job
# of this repo stays pending.
new_case no-workflow
echo "[{\"bucket\":\"pending\",\"name\":\"changes\",\"link\":\"$LINK_BASE/2\",\"workflow\":\"\"}]" \
  > "$STUB_DIR/checks.json"
job 2 completed '"success"'
run_script
expect_rc "pending status without workflow" 2
check "pending status without workflow: no Actions API calls" no_api_calls

# 10. A link to another repo's successful job stays pending.
new_case other-repo
echo '[{"bucket":"pending","name":"changes","link":"https://github.com/evil/repo/actions/runs/100/job/2","workflow":"CI"}]' \
  > "$STUB_DIR/checks.json"
job 2 completed '"success"'
run_script
expect_rc "link to another repo" 2
check "link to another repo: no Actions API calls" no_api_calls

# 11. A path-traversal link stays pending.
new_case traversal
echo '[{"bucket":"pending","name":"changes","link":"https://github.com/acme/widgets/../../x/actions/runs/100/job/2","workflow":"CI"}]' \
  > "$STUB_DIR/checks.json"
run_script
expect_rc "traversal link" 2
check "traversal link: no Actions API calls" no_api_calls

# 12. A job from an older commit stays pending.
new_case old-commit
checks pending:changes:2
job 2 completed '"success"' changes "$OLD_SHA"
run 100 completed '"success"' "$OLD_SHA"
run_script
expect_rc "job for another commit" 2
check "job for another commit: not logged as stale" not_stale

# 13. A job whose name differs from the check stays pending.
new_case other-job-name
checks pending:changes:2
job 2 completed '"success"' build
run_script
expect_rc "job with another name" 2
check "job with another name: not logged as stale" not_stale

# 14. A job whose run differs from the link stays pending.
new_case other-run
checks pending:changes:2
job 2 completed '"success"' changes "$HEAD_SHA" 999
run_script
expect_rc "job from another run" 2
check "job from another run: not logged as stale" not_stale

# 15. A completed run for another commit does not settle a running job.
new_case run-other-commit
checks pending:changes:2
job 2 in_progress null
run 100 completed '"success"' "$OLD_SHA"
run_script
expect_rc "run for another commit" 2
check "run for another commit: not logged as stale" not_stale

# 16. An empty field does not shift the link into another field.
new_case empty-name
echo "[{\"bucket\":\"pending\",\"name\":\"\",\"link\":\"$LINK_BASE/2\",\"workflow\":\"CI\"}]" \
  > "$STUB_DIR/checks.json"
job 2 completed '"success"' ""
run_script
expect_rc "empty check name" 0
check "empty check name: job looked up" grep -q 'actions/jobs/2' "$STUB_DIR/calls"

# 17. Control characters in a check name are stripped before logging.
new_case control-chars
printf '[{"bucket":"fail","name":"bu\\u001b[31mild","link":"%s/1","workflow":"CI"}]\n' "$LINK_BASE" \
  > "$STUB_DIR/checks.json"
run_script
expect_rc "control characters" 1
check "control characters: stripped" grep -q 'bu\[31mild (fail)' "$STUB_DIR/err"
check "control characters: no ESC in output" sh -c "! grep -q \"$(printf '\033')\" \"$STUB_DIR/err\""

# 18. Checks that go green on a later poll merge.
new_case later-green
checks_json pending:changes:2 > "$STUB_DIR/checks.1.json"
checks_json pending:changes:2 > "$STUB_DIR/checks.2.json"
checks pass:changes:2
job 2 in_progress null
run 100 in_progress null
WAIT=10 run_script
expect_rc "later green" 0
expect_merged "later green" yes
check "later green: polled three times" grep -qx 3 "$STUB_DIR/polls"

# 19. A stale check is looked up once, not on every poll; a running check is
# not looked up again before CHECKS_STALE_INTERVAL (default 30s) passes.
new_case lookup-once
checks pending:changes:2 pending:slow:3
job 2 in_progress '"success"'
job 3 in_progress null slow
run 100 in_progress null
WAIT=2 run_script
expect_rc "lookup once" 2
POLLS=$(cat "$STUB_DIR/polls")
STALE_LOOKUPS=$(grep -c 'actions/jobs/2' "$STUB_DIR/calls")
RUNNING_LOOKUPS=$(grep -c 'actions/jobs/3' "$STUB_DIR/calls")
check "lookup once: several polls ($POLLS)" [ "$POLLS" -gt 1 ]
check "lookup once: stale job looked up once ($STALE_LOOKUPS)" [ "$STALE_LOOKUPS" -eq 1 ]
check "lookup once: running job looked up once ($RUNNING_LOOKUPS)" [ "$RUNNING_LOOKUPS" -eq 1 ]
NOTES=$(grep -c "check 'changes' is reported pending" "$STUB_DIR/err")
check "lookup once: logged once ($NOTES)" [ "$NOTES" -eq 1 ]

echo
echo "Results: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
