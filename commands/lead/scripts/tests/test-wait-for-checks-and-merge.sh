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
#   jobs/<id>.json     output of `gh api repos/<repo>/actions/jobs/<id>`
#   runs/<id>.json     output of `gh api repos/<repo>/actions/runs/<id>`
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
    emit "$STUB_DIR/checks.json"
    # Like gh: exit 8 while any check is pending.
    if jq -e 'any(.[]; .bucket == "pending")' "$STUB_DIR/checks.json" >/dev/null; then
      exit 8
    fi
    ;;
  "pr merge") exit 0 ;;
  "pr view")
    case "$*" in
      *headRefName*) printf '803-branch\tfalse\n' ;;
      *) echo MERGED ;;
    esac
    ;;
  "repo view") echo main ;;
  api*)
    path="$2"
    case "$path" in
      repos/*/actions/jobs/*) f="$STUB_DIR/jobs/${path##*/}.json" ;;
      repos/*/actions/runs/*) f="$STUB_DIR/runs/${path##*/}.json" ;;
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

LINK_BASE="https://github.com/acme/widgets/actions/runs/100/job"

# new_case <name>: fresh fixture dir; sets STUB_DIR.
new_case() {
  STUB_DIR="$ROOT/$1"
  mkdir -p "$STUB_DIR/jobs" "$STUB_DIR/runs"
  : > "$STUB_DIR/calls"
  export STUB_DIR
}

# run_script: run with stubs; sets RC, OUT, ERR.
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

# checks <bucket:name:job_id>... : write checks.json
checks() {
  local spec bucket name job
  local json="["
  for spec in "$@"; do
    IFS=: read -r bucket name job <<<"$spec"
    [ "$json" = "[" ] || json="$json,"
    json="$json{\"bucket\":\"$bucket\",\"name\":\"$name\",\"link\":\"$LINK_BASE/$job\"}"
  done
  echo "$json]" > "$STUB_DIR/checks.json"
}

job() { echo "{\"status\":\"$2\",\"conclusion\":$3,\"run_id\":100}" > "$STUB_DIR/jobs/$1.json"; }
run() { echo "{\"status\":\"$2\",\"conclusion\":$3}" > "$STUB_DIR/runs/$1.json"; }

# 1. All checks green: merge.
new_case all-pass
checks pass:build:1 skipping:docs:2
run_script
expect_rc "all checks pass" 0
expect_merged "all checks pass" yes
if grep -q '^gh api' "$STUB_DIR/calls"; then
  fail "all checks pass: queried the Actions API"
else
  ok "all checks pass: no Actions API calls"
fi

# 2. Stale pending check whose job concluded success (the #803 case): merge
# without waiting, and log the stale check.
new_case stale-job-success
checks pass:agent-hub-test:1 pending:changes:2 pass:ci-status:3
job 2 in_progress '"success"'
run_script
expect_rc "stale pending, job success" 0
expect_merged "stale pending, job success" yes
if [[ "$ERR" == *"check 'changes' is reported pending"*"job concluded 'success'"*"stale"* ]]; then
  ok "stale pending, job success: logs the stale check"
else
  fail "stale pending, job success: no stale log (stderr: $ERR)"
fi

# 3. Stale pending check with no job conclusion, but its workflow run is
# completed: judged by the run's conclusion.
new_case stale-run-completed
checks pending:changes:2
job 2 in_progress null
run 100 completed '"success"'
run_script
expect_rc "stale pending, run completed" 0
expect_merged "stale pending, run completed" yes
if [[ "$ERR" == *"check 'changes'"*"workflow run concluded 'success'"* ]]; then
  ok "stale pending, run completed: logs the stale check"
else
  fail "stale pending, run completed: no stale log (stderr: $ERR)"
fi

# 4. Stale pending check whose job failed: fail without merging.
new_case stale-job-failure
checks pass:build:1 pending:changes:2
job 2 in_progress '"failure"'
run_script
expect_rc "stale pending, job failure" 1
expect_merged "stale pending, job failure" no
if [[ "$ERR" == *"changes"*"job concluded 'failure'"* ]]; then
  ok "stale pending, job failure: logs the stale check"
else
  fail "stale pending, job failure: no stale log (stderr: $ERR)"
fi

# 5. Check really still running: keep waiting until the timeout.
new_case really-pending
checks pending:changes:2
job 2 in_progress null
run 100 in_progress null
run_script
expect_rc "really pending" 2
expect_merged "really pending" no
if [[ "$ERR" == *"stale"* ]]; then
  fail "really pending: logged as stale (stderr: $ERR)"
else
  ok "really pending: not logged as stale"
fi

# 6. A failed check fails fast.
new_case failed-check
checks fail:build:1 pending:changes:2
run_script
expect_rc "failed check" 1
expect_merged "failed check" no
check "failed check: named" grep -q "build (fail)" "$STUB_DIR/err"

# 7. A pending check that is not an Actions job is never judged stale.
new_case non-actions
echo '[{"bucket":"pending","name":"external","link":"https://ci.example.com/build/7"}]' > "$STUB_DIR/checks.json"
run_script
expect_rc "non-Actions pending" 2
if grep -q '^gh api' "$STUB_DIR/calls"; then
  fail "non-Actions pending: queried the Actions API"
else
  ok "non-Actions pending: no Actions API calls"
fi

# 8. A stale check is looked up once, not on every poll, while another check
# is still running.
new_case lookup-once
checks pending:changes:2 pending:slow:3
job 2 in_progress '"success"'
job 3 in_progress null
run 100 in_progress null
WAIT=2 run_script
expect_rc "lookup once" 2
LOOKUPS=$(grep -c 'actions/jobs/2' "$STUB_DIR/calls")
POLLS=$(grep -c '^gh pr checks --json name,bucket,link' "$STUB_DIR/calls")
if [ "$POLLS" -gt 1 ] && [ "$LOOKUPS" -eq 1 ]; then
  ok "lookup once: stale job looked up once over $POLLS polls"
else
  fail "lookup once: $LOOKUPS lookups over $POLLS polls"
fi
NOTES=$(grep -c "check 'changes' is reported pending" "$STUB_DIR/err")
check "lookup once: logged once ($NOTES)" [ "$NOTES" -eq 1 ]

echo
echo "Results: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
