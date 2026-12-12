#!/usr/bin/env bash
# Self-test for kill-workspace-processes.sh: it must kill processes whose command
# line contains the workspace (SIGKILL for ones that ignore SIGTERM), leave other
# processes alone, and succeed when nothing matches.
#
# Usage: bash .github/scripts/tests/test-kill-workspace-processes.sh   (from repo root)

set -euo pipefail

SCRIPT=".github/scripts/kill-workspace-processes.sh"

WORK=$(mktemp -d)
WS="$WORK/runner-1/ws"
OTHER="$WORK/runner-10/ws"
mkdir -p "$WS" "$OTHER"
started=()
cleanup() {
  local p
  for p in "${started[@]+"${started[@]}"}"; do kill -KILL "$p" 2>/dev/null || true; done
  rm -rf "$WORK"
}
trap cleanup EXIT

pass=0
fail=0
ok() { echo "PASS: $1"; pass=$((pass + 1)); }
bad() { echo "FAIL: $1"; sed 's/^/    /' "$WORK/out"; fail=$((fail + 1)); }
alive() { kill -0 "$1" 2>/dev/null; }

# A long-running shell whose command line ends with $1 (its $0). With $2=stubborn
# it ignores SIGTERM. The loop's short sleeps keep orphans from outliving the test.
spawn() {
  local trap_cmd=":"
  [ "${2:-}" = stubborn ] && trap_cmd='trap "" TERM'
  bash -c "$trap_cmd; while :; do sleep 0.1; done" "$1" &
  started+=("$!")
  LAST=$!
}

# Safety gate before every real run: a dry run must match only processes this test
# started. Anything else means the matcher is broken (an empty needle once matched
# every process on macOS), so abort before a single signal is sent.
guard() {
  local m p ok
  m=$(KILL_DRY_RUN=1 KILL_DIR="$1" bash "$SCRIPT") || { echo "ABORT: dry run failed"; exit 1; }
  for p in $m; do
    ok=0
    for s in "${started[@]+"${started[@]}"}"; do [ "$p" = "$s" ] && ok=1; done
    if [ "$ok" = 0 ]; then
      echo "ABORT: dry run matched pid $p, which this test did not start:"
      ps -o pid=,args= -p "$p" || true
      exit 1
    fi
  done
}

run() { guard "$1"; KILL_DIR="$1" KILL_GRACE_SECONDS="${2:-2}" bash "$SCRIPT" >"$WORK/out" 2>&1; }

# 1. Nothing to kill: succeeds.
if run "$WS" && grep -q "no processes" "$WORK/out"; then ok "succeeds when nothing matches"; else bad "succeeds when nothing matches"; fi

# 2. A polite process, a SIGTERM-ignoring one, and bystanders.
spawn "$WS/services/issues/src/index.ts"; polite=$LAST
spawn "$WS/stubborn.js" stubborn; stubborn=$LAST
spawn "$OTHER/services/issues/src/index.ts"; other=$LAST   # runner-10: prefix-alike path
spawn "$WORK/runner-1/wsx/index.ts"; sibling=$LAST          # same text, no trailing /
sleep 0.3

start=$SECONDS
if run "$WS" 2; then ok "exits 0 after killing"; else bad "exits 0 after killing"; fi
elapsed=$((SECONDS - start))
if ! alive "$polite"; then ok "SIGTERM kills a process under the workspace"; else bad "SIGTERM kills a process under the workspace"; fi
if ! alive "$stubborn" && grep -q SIGKILL "$WORK/out"; then ok "SIGKILL follows for one that ignores SIGTERM"; else bad "SIGKILL follows for one that ignores SIGTERM"; fi
if [ "$elapsed" -le 5 ]; then ok "stays within the grace period (${elapsed}s)"; else bad "stays within the grace period (${elapsed}s)"; fi
if alive "$other" && alive "$sibling"; then ok "leaves processes outside the workspace alone"; else bad "leaves processes outside the workspace alone"; fi

# 3. Polite processes only: no SIGKILL needed.
spawn "$WS/a.js"; a=$LAST
sleep 0.3
if run "$WS" 5 && ! alive "$a" && ! grep -q SIGKILL "$WORK/out"; then ok "no SIGKILL when SIGTERM is enough"; else bad "no SIGKILL when SIGTERM is enough"; fi

# 3a. Run by an absolute path under the workspace, it doesn't kill its own scans.
mkdir -p "$WS/.github/scripts"
cp "$SCRIPT" "$WS/.github/scripts/"
spawn "$WS/abs.js"; abs=$LAST
sleep 0.3
guard "$WS"
if KILL_DIR="$WS" KILL_GRACE_SECONDS=2 bash "$WS/.github/scripts/kill-workspace-processes.sh" >"$WORK/out" 2>&1 \
  && grep -q "done" "$WORK/out" && ! alive "$abs"; then ok "works when run by an absolute path under the workspace"; else bad "works when run by an absolute path under the workspace"; fi

# 3b. The dry run lists exactly the matching processes and signals nothing.
spawn "$WS/dry.js"; dry=$LAST
sleep 0.3
guard "$WS"
if [ "$(KILL_DRY_RUN=1 KILL_DIR="$WS" bash "$SCRIPT")" = "$dry" ] && alive "$dry"; then ok "dry run lists the match and kills nothing"; else bad "dry run lists the match and kills nothing"; fi
kill -KILL "$dry" 2>/dev/null || true

# 4. Refuses an empty, relative or root directory.
for d in "" "relative/ws" "/" "/usr" "/a/b"; do
  if KILL_DIR="$d" GITHUB_WORKSPACE="" bash "$SCRIPT" >"$WORK/out" 2>&1; then
    bad "refuses KILL_DIR='$d'"
  else
    ok "refuses KILL_DIR='$d'"
  fi
done
if alive "$other" && alive "$sibling"; then ok "bystanders survive the refused runs"; else bad "bystanders survive the refused runs"; fi

echo "$pass passed, $fail failed"
[ "$fail" -eq 0 ]
