#!/usr/bin/env bash
# Tests for device-lock.sh. Every test uses a throwaway lock dir from mktemp,
# so no real device lock is touched.
# Run from any directory:
#   bash skills/remote-test/scripts/tests/test-device-lock.sh

set -uo pipefail

PASS=0
FAIL=0

ok()   { echo "PASS: $1"; PASS=$((PASS + 1)); }
fail() { echo "FAIL: $1"; FAIL=$((FAIL + 1)); }

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="$SCRIPT_DIR/../device-lock.sh"

ROOT="$(mktemp -d)"
trap 'rm -rf "$ROOT"' EXIT

export REMOTE_TEST_LOCK_DIR="$ROOT/locks"
export REMOTE_TEST_LOCK_POLL=0.1
unset AGENTD_SESSION_ID REMOTE_TEST_LOCK_TTL

LOCK="$REMOTE_TEST_LOCK_DIR/android-device"

# run ARGS... : runs the script, setting RC, OUT and ERR.
run() {
  OUT=$(bash "$SCRIPT" "$@" 2>"$ROOT/err")
  RC=$?
  ERR=$(cat "$ROOT/err")
}

expect_rc() {
  if [ "$RC" -eq "$2" ]; then ok "$1: exit $2"; else fail "$1: exit $RC, want $2 (stderr: $ERR)"; fi
}

expect_contains() {
  case "$2" in
    *"$3"*) ok "$1" ;;
    *) fail "$1: '$2' does not contain '$3'" ;;
  esac
}

# check PASS-DESC FAIL-DESC TEST... : ok if TEST succeeds, else fail.
check() {
  local pass="$1" failmsg="$2"
  shift 2
  if "$@"; then ok "$pass"; else fail "$failmsg"; fi
}

owner_field() { sed -n "s/^$1=//p" "$LOCK/owner" 2>/dev/null; }

reset() { rm -rf "$REMOTE_TEST_LOCK_DIR"; }

# --- acquire --------------------------------------------------------------
reset
run acquire --owner alice
expect_rc "acquire free lock" 0
check "acquire creates lock dir" "acquire creates lock dir" [ -d "$LOCK" ]
check "owner file has id" "owner file id: $(owner_field id)" [ "$(owner_field id)" = alice ]
case "$(owner_field epoch)" in ''|*[!0-9]*) fail "owner file epoch: $(owner_field epoch)" ;; *) ok "owner file has epoch" ;; esac
check "owner file has host" "owner file has no host" [ -n "$(owner_field host)" ]

run status
expect_rc "status of held lock" 0
expect_contains "status shows holder" "$OUT" "held id=alice epoch="
expect_contains "status shows not stale" "$OUT" "stale=no"

# --- second owner is BUSY -------------------------------------------------
run acquire --owner bob
expect_rc "second owner" 75
expect_contains "BUSY message" "$ERR" "BUSY: held by alice since "
check "BUSY leaves owner alone" "BUSY changed owner" [ "$(owner_field id)" = alice ]

# --- same owner re-acquires (refreshes epoch) -----------------------------
printf 'id=alice\nepoch=%s\nhost=h\n' "$(( $(date +%s) - 100 ))" > "$LOCK/owner"
run acquire --owner alice
expect_rc "same-owner re-acquire" 0
check "re-acquire refreshes epoch" "epoch not refreshed: $(owner_field epoch)" [ "$(owner_field epoch)" -ge "$(( $(date +%s) - 5 ))" ]

# --- AGENTD_SESSION_ID is the default owner -------------------------------
AGENTD_SESSION_ID=alice run acquire
expect_rc "AGENTD_SESSION_ID as default owner re-acquires" 0

# --- release by non-owner, then --force -----------------------------------
run release --owner bob
expect_rc "release by non-owner" 1
check "non-owner release keeps lock" "non-owner release removed lock" [ -d "$LOCK" ]
run release --owner bob --force
expect_rc "forced release" 0
check "forced release removes lock" "forced release kept lock" [ ! -d "$LOCK" ]

run status
expect_rc "status of free lock" 0
check "status prints free" "status printed '$OUT'" [ "$OUT" = free ]

# --- release of a missing lock is fine ------------------------------------
run release --owner nobody
expect_rc "release missing lock" 0

# --- release then re-acquire ----------------------------------------------
reset
run acquire --owner alice; expect_rc "acquire before release" 0
run release --owner alice; expect_rc "owner release" 0
check "owner release removes lock" "owner release kept lock" [ ! -d "$LOCK" ]
run acquire --owner bob; expect_rc "acquire after release" 0
check "new owner after release" "owner is $(owner_field id)" [ "$(owner_field id)" = bob ]

# --- stale lock (old epoch) is reclaimed ----------------------------------
reset
mkdir -p "$LOCK"
printf 'id=ghost\nepoch=1000\nhost=old\n' > "$LOCK/owner"
run status
expect_contains "status flags stale lock" "$OUT" "stale=yes"
run acquire --owner bob
expect_rc "acquire over stale lock" 0
check "stale lock reclaimed" "owner is $(owner_field id)" [ "$(owner_field id)" = bob ]
leftover=$(find "$REMOTE_TEST_LOCK_DIR" -maxdepth 1 -name 'android-device.*' | wc -l | tr -d ' ')
check "no stale dirs left behind" "$leftover stale dirs left" [ "$leftover" = 0 ]

# --ttl overrides the default
printf 'id=ghost\nepoch=%s\nhost=old\n' "$(( $(date +%s) - 30 ))" > "$LOCK/owner"
run acquire --owner bob2 --ttl 10
expect_rc "--ttl makes 30s-old lock stale" 0
REMOTE_TEST_LOCK_TTL=10 run status
expect_contains "REMOTE_TEST_LOCK_TTL respected by status" "$OUT" "id=bob2"

# --- fresh lock is not reclaimed ------------------------------------------
reset
mkdir -p "$LOCK"
printf 'id=ghost\nepoch=%s\nhost=old\n' "$(( $(date +%s) - 60 ))" > "$LOCK/owner"
run acquire --owner bob
expect_rc "fresh lock not reclaimed" 75
check "fresh lock keeps owner" "owner is $(owner_field id)" [ "$(owner_field id)" = ghost ]

# --- owner-less lock: fresh dir is BUSY, old dir is reclaimed -------------
reset
mkdir -p "$LOCK"
run acquire --owner bob
expect_rc "owner-less fresh lock (racer grace)" 75
expect_contains "owner-less BUSY message" "$ERR" "BUSY: held by unknown"
touch -t 200001010000 "$LOCK"
run acquire --owner bob
expect_rc "owner-less old lock reclaimed" 0

# Grace boundary: an owner-less dir ~30s old is kept, ~150s old is reclaimed.
# touch -t needs a local timestamp; GNU date uses -d @N, BSD date uses -r N.
stamp_ago() {
  local t
  t=$(( $(date +%s) - $1 ))
  date -d "@$t" +%Y%m%d%H%M.%S 2>/dev/null || date -r "$t" +%Y%m%d%H%M.%S
}
reset
mkdir -p "$LOCK"
touch -t "$(stamp_ago 30)" "$LOCK"
run acquire --owner bob
expect_rc "owner-less lock 30s old (inside grace) not reclaimed" 75
touch -t "$(stamp_ago 150)" "$LOCK"
run acquire --owner bob
expect_rc "owner-less lock 150s old (past grace) reclaimed" 0
check "owner-less 150s lock now owned by bob" "owner is $(owner_field id)" [ "$(owner_field id)" = bob ]

# --- an owner epoch far in the future is stale ----------------------------
reset
mkdir -p "$LOCK"
printf 'id=ghost\nepoch=%s\nhost=old\n' "$(( $(date +%s) + 1000 ))" > "$LOCK/owner"
run status
expect_contains "future epoch flagged stale" "$OUT" "stale=yes"
run acquire --owner bob
expect_rc "acquire over future-epoch lock" 0
check "future-epoch lock reclaimed" "owner is $(owner_field id)" [ "$(owner_field id)" = bob ]
# a small clock skew (within 300s) is not stale
printf 'id=ghost\nepoch=%s\nhost=old\n' "$(( $(date +%s) + 100 ))" > "$LOCK/owner"
run acquire --owner carol
expect_rc "epoch 100s ahead is not stale" 75

# --- an over-long epoch is unreadable, not an arithmetic overflow --------
reset
mkdir -p "$LOCK"
printf 'id=ghost\nepoch=%s\nhost=old\n' 99999999999999999999 > "$LOCK/owner"
run status
expect_rc "20-digit epoch: status works" 0
expect_contains "20-digit epoch treated as unreadable" "$OUT" "held id=unknown"
expect_contains "20-digit epoch: fresh dir not stale" "$OUT" "stale=no"
run acquire --owner bob
expect_rc "20-digit epoch in fresh dir: BUSY (grace)" 75
touch -t "$(stamp_ago 150)" "$LOCK"
run acquire --owner bob
expect_rc "20-digit epoch in old dir: reclaimed" 0
printf 'id=ghost\nepoch=%s\nhost=old\n' 100000000000 > "$LOCK/owner"
run status
expect_contains "12-digit epoch still readable" "$OUT" "held id=ghost"

# --- rm -rf guards: unexpected contents are put back ---------------------
reset
mkdir -p "$LOCK"
printf 'id=ghost\nepoch=1000\nhost=old\n' > "$LOCK/owner"
echo keep > "$LOCK/precious"
run acquire --owner bob
expect_rc "reclaim of lock with unexpected file refused" 1
expect_contains "reclaim refusal names the entry" "$ERR" "precious"
check "unexpected file put back" "precious file gone" [ -f "$LOCK/precious" ]
check "reclaim refusal keeps old owner" "owner is $(owner_field id)" [ "$(owner_field id)" = ghost ]
leftover=$(find "$REMOTE_TEST_LOCK_DIR" -maxdepth 1 -name 'android-device.*' | wc -l | tr -d ' ')
check "no aside dirs left after refusal" "$leftover aside dirs left" [ "$leftover" = 0 ]

rm -f "$LOCK/precious"
mkdir "$LOCK/subdir"
run release --owner bob --force
expect_rc "forced release of lock with unexpected dir refused" 1
check "unexpected dir put back" "subdir gone" [ -d "$LOCK/subdir" ]

rm -rf "$LOCK/subdir"
mkdir "$LOCK/.hidden"
run release --force
expect_rc "forced release of lock with hidden entry refused" 1
check "hidden entry put back" ".hidden gone" [ -d "$LOCK/.hidden" ]

rm -rf "$LOCK/.hidden"
mkdir "$LOCK/owner.tmp.1"
run release --force
expect_rc "owner.tmp that is a dir refused" 1
rm -rf "$LOCK/owner.tmp.1"

echo x > "$LOCK/owner.tmp.123"
run release --force
expect_rc "lock with owner and owner.tmp released" 0
check "owner+tmp lock removed" "lock kept" [ ! -d "$LOCK" ]

mkdir -p "$LOCK"
run release --force
expect_rc "empty lock dir released" 0
check "empty lock removed" "lock kept" [ ! -d "$LOCK" ]

# --- unsafe lock parents are refused --------------------------------------
for p in "/usr/../tmp/x" "$ROOT/./locks" "$ROOT/locks/.." "relative/locks" "/" "//" "/usr" "/usr/" "/etc//" "/var" "/System" "/Users" "/home" "/opt" "/bin"; do
  OUT=$(REMOTE_TEST_LOCK_DIR="$p" bash "$SCRIPT" release --force 2>"$ROOT/err")
  RC=$?; ERR=$(cat "$ROOT/err")
  expect_rc "lock parent '$p' refused" 1
done
expect_contains "refusal explains" "$ERR" "system directory"

# --- release TOCTOU: the lock changes hands between check and move --------
# An mv stub moves the lock aside for real, then plays a racer that retook
# the lock: it rewrites the moved owner file (and, with RETAKE=1, also
# re-creates the lock path so the lock cannot be put back).
STUB_BIN="$ROOT/stubbin"
mkdir -p "$STUB_BIN"
cat > "$STUB_BIN/mv" <<'STUB'
#!/usr/bin/env bash
PATH="${PATH#*:}"
mv "$@" || exit
for last; do :; done
case "$last" in
  *.released.*)
    printf 'id=mallory\nepoch=%s\nhost=x\n' "$(date +%s)" > "$last/owner"
    if [ "${RETAKE:-}" = 1 ]; then
      mkdir "$1" && printf 'id=trent\nepoch=%s\nhost=x\n' "$(date +%s)" > "$1/owner"
    fi ;;
esac
STUB
chmod +x "$STUB_BIN/mv"

reset
run acquire --owner alice; expect_rc "toctou: alice acquires" 0
OUT=$(PATH="$STUB_BIN:$PATH" bash "$SCRIPT" release --owner alice 2>"$ROOT/err")
RC=$?; ERR=$(cat "$ROOT/err")
expect_rc "toctou: release refuses a lock that changed hands" 1
expect_contains "toctou: message" "$ERR" "changed hands"
check "toctou: new owner's lock put back" "owner is $(owner_field id)" [ "$(owner_field id)" = mallory ]
leftover=$(find "$REMOTE_TEST_LOCK_DIR" -maxdepth 1 -name 'android-device.*' | wc -l | tr -d ' ')
check "toctou: no aside dirs left" "$leftover aside dirs left" [ "$leftover" = 0 ]

reset
run acquire --owner alice; expect_rc "toctou retake: alice acquires" 0
OUT=$(RETAKE=1 PATH="$STUB_BIN:$PATH" bash "$SCRIPT" release --owner alice 2>"$ROOT/err")
RC=$?; ERR=$(cat "$ROOT/err")
expect_rc "toctou retake: release fails" 1
check "toctou retake: current lock untouched" "owner is $(owner_field id)" [ "$(owner_field id)" = trent ]
leftover=$(find "$REMOTE_TEST_LOCK_DIR" -maxdepth 1 -name 'android-device.*' | wc -l | tr -d ' ')
check "toctou retake: moved copy removed" "$leftover aside dirs left" [ "$leftover" = 0 ]

# --- --wait succeeds when the holder releases mid-wait --------------------
reset
run acquire --owner alice; expect_rc "holder acquires" 0
( sleep 1; bash "$SCRIPT" release --owner alice ) &
REL_PID=$!
start=$(date +%s)
run acquire --owner bob --wait 10
elapsed=$(( $(date +%s) - start ))
wait "$REL_PID"
expect_rc "--wait gets lock after release" 0
check "waiter owns lock" "owner is $(owner_field id)" [ "$(owner_field id)" = bob ]
check "--wait returned promptly (${elapsed}s)" "--wait took ${elapsed}s" [ "$elapsed" -lt 8 ]

# --- --wait times out with BUSY -------------------------------------------
start=$(date +%s)
run acquire --owner carol --wait 1
elapsed=$(( $(date +%s) - start ))
expect_rc "--wait timeout" 75
expect_contains "--wait timeout BUSY message" "$ERR" "BUSY: held by bob"
if [ "$elapsed" -ge 1 ] && [ "$elapsed" -lt 10 ]; then ok "--wait waited ~1s (${elapsed}s)"; else fail "--wait took ${elapsed}s"; fi

# --- 5 parallel racers: exactly one winner --------------------------------
for round in 1 2 3; do
  reset
  mkdir -p "$ROOT/race"
  rm -f "$ROOT/race/"*
  for i in 1 2 3 4 5; do
    ( bash "$SCRIPT" acquire --owner "racer$i" 2>/dev/null; echo $? > "$ROOT/race/$i" ) &
  done
  wait
  wins=0; busy=0
  for i in 1 2 3 4 5; do
    case "$(cat "$ROOT/race/$i")" in
      0) wins=$((wins + 1)); winner="racer$i" ;;
      75) busy=$((busy + 1)) ;;
    esac
  done
  if [ "$wins" = 1 ] && [ "$busy" = 4 ] && [ "$(owner_field id)" = "$winner" ]; then
    ok "race round $round: one winner ($winner), 4 BUSY"
  else
    fail "race round $round: wins=$wins busy=$busy owner=$(owner_field id)"
  fi
done

# --- usage errors ---------------------------------------------------------
run acquire --device Bad_Name;       expect_rc "bad device name" 2
run status --device 'a/../b';        expect_rc "device name with slash" 2
run acquire --device '';             expect_rc "empty device name" 2
run acquire --wait abc;              expect_rc "non-numeric --wait" 2
run acquire --ttl -1;                expect_rc "bad --ttl" 2
run release --wait 3;                expect_rc "--wait not valid for release" 2
run bogus;                           expect_rc "unknown command" 2
run;                                 expect_rc "no command" 2

# --- other devices are independent ----------------------------------------
reset
run acquire --owner alice; expect_rc "default device" 0
run acquire --owner bob --device ios-sim; expect_rc "second device independent" 0
check "named device lock dir" "no ios-sim lock dir" [ -d "$REMOTE_TEST_LOCK_DIR/ios-sim" ]

# --- root derivation without REMOTE_TEST_LOCK_DIR -------------------------
AGENTD_ROOT="$(cd "$ROOT" && pwd -P)/agentd"
mkdir -p "$AGENTD_ROOT/repos/o/r"
git -C "$AGENTD_ROOT/repos/o/r" init -q
OUT=$(cd "$AGENTD_ROOT/repos/o/r" && env -u REMOTE_TEST_LOCK_DIR bash "$SCRIPT" acquire --owner alice 2>"$ROOT/err")
RC=$?; ERR=$(cat "$ROOT/err")
expect_rc "derived root acquire" 0
check "lock under <root>/locks" "no lock at $AGENTD_ROOT/locks/android-device" [ -d "$AGENTD_ROOT/locks/android-device" ]

# from a worktree of the clone, the common dir still points at the clone
git -C "$AGENTD_ROOT/repos/o/r" -c user.name=t -c user.email=t@t commit -q --allow-empty -m init
git -C "$AGENTD_ROOT/repos/o/r" worktree add -q .worktrees/wt 2>/dev/null
OUT=$(cd "$AGENTD_ROOT/repos/o/r/.worktrees/wt" && env -u REMOTE_TEST_LOCK_DIR bash "$SCRIPT" status 2>"$ROOT/err")
RC=$?; ERR=$(cat "$ROOT/err")
expect_rc "derived root status from worktree" 0
expect_contains "worktree sees the same lock" "$OUT" "held id=alice"

mkdir -p "$ROOT/elsewhere/r"
git -C "$ROOT/elsewhere/r" init -q
OUT=$(cd "$ROOT/elsewhere/r" && env -u REMOTE_TEST_LOCK_DIR bash "$SCRIPT" acquire 2>"$ROOT/err")
RC=$?; ERR=$(cat "$ROOT/err")
expect_rc "non-matching clone path" 1
expect_contains "error names REMOTE_TEST_LOCK_DIR" "$ERR" "REMOTE_TEST_LOCK_DIR"

echo
echo "Results: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
