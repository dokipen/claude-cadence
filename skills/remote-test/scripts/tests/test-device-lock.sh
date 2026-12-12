#!/usr/bin/env bash
# Tests for device-lock.sh. Every test uses a throwaway lock dir from mktemp,
# so no real device lock is touched.
# Run from any directory:
#   bash skills/remote-test/scripts/tests/test-device-lock.sh

set -uo pipefail
# Lock dirs the tests create by hand must not be group-writable (the
# script refuses such a lock parent).
umask 022

PASS=0
FAIL=0

ok()   { echo "PASS: $1"; PASS=$((PASS + 1)); }
fail() { echo "FAIL: $1"; FAIL=$((FAIL + 1)); }

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="$SCRIPT_DIR/../device-lock.sh"

ROOT="$(mktemp -d)"
KPIDS="$ROOT/kpids"
: > "$KPIDS"

# Every acquire/renew starts a keepalive; track their pids (from the owner
# files) so none outlives the test.
track() {
  local f
  for f in "$ROOT"/locks/*/owner "$ROOT"/agentd/locks/*/owner; do
    [ -f "$f" ] && sed -n 's/^kpid=//p' "$f" >> "$KPIDS"
  done
  return 0
}
is_keepalive() { ps -p "$1" -o command= 2>/dev/null | grep -q '_keepalive'; }
kill_keepalives() {
  local p
  track
  while read -r p; do
    if is_keepalive "$p"; then kill "$p" 2>/dev/null; fi
  done < <(sort -u "$KPIDS")
  return 0
}
trap 'kill_keepalives; rm -rf "$ROOT"' EXIT

export REMOTE_TEST_LOCK_DIR="$ROOT/locks"
export REMOTE_TEST_LOCK_POLL=0.1
export REMOTE_TEST_LOCK_BEAT=0.2
unset AGENTD_SESSION_ID REMOTE_TEST_LOCK_TTL REMOTE_TEST_LOCK_LEASE REMOTE_TEST_LOCK_GRACE REMOTE_TEST_DEVICE_CHECK REMOTE_TEST_LOCK_AGENT_PID

# Stub adb and xcrun, controlled by files in $STUB_STATE. Default: a phone
# in the "device" state, and a paired iPhone with a connected tunnel.
export STUB_STATE="$ROOT/stubstate"
FAKE_BIN="$ROOT/fakebin"
mkdir -p "$STUB_STATE" "$FAKE_BIN"
cat > "$FAKE_BIN/adb" <<'STUB'
#!/usr/bin/env bash
[ "${1:-}" = devices ] || exit 1
state=$(cat "$STUB_STATE/adb" 2>/dev/null || echo device)
[ "$state" = fail ] && exit 1
echo "List of devices attached"
if [ "$state" = list ]; then
  cat "$STUB_STATE/adbdevs"
elif [ "$state" != none ]; then
  printf 'emulator-5554\t%s\n' "$state"
fi
echo
STUB
cat > "$FAKE_BIN/xcrun" <<'STUB'
#!/usr/bin/env bash
mode=$(cat "$STUB_STATE/xcrun" 2>/dev/null || echo paired)
out="" prev=""
for a; do [ "$prev" = --json-output ] && out="$a"; prev="$a"; done
[ "$1 $2 $3" = "devicectl list devices" ] && [ -n "$out" ] || exit 64
printf '%s\n' "$out" > "$STUB_STATE/xcrun.out"
dev() {
  printf '{"result":{"devices":[{"hardwareProperties":{"platform":"%s","udid":"%s"},"connectionProperties":{"pairingState":"%s","tunnelState":"%s"}}]}}\n' "$1" "${4:-00008110-STUBIPHONE01}" "$2" "$3" > "$out"
}
case "$mode" in
  fail) exit 1 ;;
  garbage) echo 'not json {' > "$out" ;;
  empty) echo '{"result":{"devices":[]}}' > "$out" ;;
  paired) dev iOS paired connected ;;
  unpaired) dev iOS unpaired disconnected ;;
  unavailable) dev iOS paired unavailable ;;
  watch) dev watchOS paired connected ;;
  owner) dev iOS paired connected 00008150-OWNERSPHONE ;;
  list) cp "$STUB_STATE/xcrundevs" "$out" ;;
esac
STUB
chmod +x "$FAKE_BIN/adb" "$FAKE_BIN/xcrun"
export PATH="$FAKE_BIN:$PATH"
stub() { printf '%s\n' "$2" > "$STUB_STATE/$1"; }
stub_reset() { rm -f "$STUB_STATE"/*; }

# This host's phone allow-list: the stub phones are declared.
export REMOTE_TEST_PHONES_FILE="$ROOT/phones.tsv"
DEFAULT_PHONES=$(printf 'android\temulator-5554\tStub Pixel 8a\nios\t00008110-STUBIPHONE01\tStub iPhone 14\n')
phones() { printf '%s\n' "$1" > "$REMOTE_TEST_PHONES_FILE"; chmod 644 "$REMOTE_TEST_PHONES_FILE"; }
phones "$DEFAULT_PHONES"

LOCK="$REMOTE_TEST_LOCK_DIR/android-device"

# run ARGS... : runs the script, setting RC, OUT and ERR.
run() {
  OUT=$(bash "$SCRIPT" "$@" 2>"$ROOT/err")
  RC=$?
  ERR=$(cat "$ROOT/err")
  track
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
# owner_of DEVICE FIELD
owner_of() { sed -n "s/^$2=//p" "$REMOTE_TEST_LOCK_DIR/$1/owner" 2>/dev/null; }

reset() { kill_keepalives; rm -rf "$REMOTE_TEST_LOCK_DIR"; stub_reset; }

# gone_within SECS PID: true once PID is no longer a keepalive.
gone_within() {
  local i=0 n=$(( $1 * 10 ))
  while [ "$i" -lt "$n" ]; do
    is_keepalive "$2" || return 0
    sleep 0.1
    i=$((i + 1))
  done
  ! is_keepalive "$2"
}

# --- acquire --------------------------------------------------------------
reset
run acquire --owner alice
expect_rc "acquire free lock" 0
check "acquire creates lock dir" "acquire creates lock dir" [ -d "$LOCK" ]
check "owner file has id" "owner file id: $(owner_field id)" [ "$(owner_field id)" = alice ]
case "$(owner_field epoch)" in ''|*[!0-9]*) fail "owner file epoch: $(owner_field epoch)" ;; *) ok "owner file has epoch" ;; esac
check "owner file has host" "owner file has no host" [ -n "$(owner_field host)" ]
check "default lease is 600s" "expires-epoch=$(( $(owner_field expires) - $(owner_field epoch) ))" [ "$(( $(owner_field expires) - $(owner_field epoch) ))" = 600 ]
check "owner file kpid is a running keepalive" "kpid $(owner_field kpid) not a keepalive" is_keepalive "$(owner_field kpid)"
check "beat file written" "no beat file" [ -s "$LOCK/beat" ]

run status
expect_rc "status of held lock" 0
expect_contains "status shows holder" "$OUT" "held id=alice epoch="
expect_contains "status shows not stale" "$OUT" "stale=no"
expect_contains "status shows expires_in" "$OUT" "expires_in="
expect_contains "status shows beat_age" "$OUT" "beat_age="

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
  track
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

# --- attach check: android-device -----------------------------------------
for st in unauthorized offline none fail; do
  reset
  stub adb "$st"
  start=$(date +%s)
  run acquire --owner alice --wait 30
  elapsed=$(( $(date +%s) - start ))
  expect_rc "android $st: NOT ATTACHED" 69
  expect_contains "android $st: message names device and host" "$ERR" "NOT ATTACHED: android-device is not attached to "
  check "android $st: did not wait (${elapsed}s)" "android $st waited ${elapsed}s" [ "$elapsed" -lt 3 ]
  check "android $st: lock untouched" "android $st created a lock dir" [ ! -e "$LOCK" ]
done
stub adb unauthorized
run acquire --owner alice
expect_contains "android unauthorized: detail shows state" "$ERR" "emulator-5554 (unauthorized)"

# held by someone else and not attached: 69, not BUSY
reset
run acquire --owner alice; expect_rc "android attached: acquire" 0
stub adb offline
run acquire --owner bob --wait 30
expect_rc "android offline while held: NOT ATTACHED, not BUSY" 69
run status
expect_rc "status needs no attached device" 0
run release --owner alice
expect_rc "release needs no attached device" 0

# escape hatch
REMOTE_TEST_DEVICE_CHECK=0 run acquire --owner alice
expect_rc "REMOTE_TEST_DEVICE_CHECK=0 skips the check" 0

# --- attach check: ios-device ---------------------------------------------
IOS="$REMOTE_TEST_LOCK_DIR/ios-device"
reset
run acquire --device ios-device --owner alice
expect_rc "ios-device: paired iPhone, acquire" 0
check "ios-device: lock dir" "no ios-device lock" [ -d "$IOS" ]
xout=$(cat "$STUB_STATE/xcrun.out")
check "ios-device: devicectl temp dir removed" "temp dir ${xout%/*} left" [ ! -e "${xout%/*}" ]
run acquire --device ios-device --owner bob
expect_rc "ios-device: second owner BUSY" 75
expect_contains "ios-device: BUSY message" "$ERR" "BUSY: held by alice"
run release --device ios-device --owner alice
expect_rc "ios-device: release" 0
check "ios-device: released" "ios-device lock kept" [ ! -d "$IOS" ]

for m in unpaired unavailable empty watch fail garbage; do
  reset
  stub xcrun "$m"
  start=$(date +%s)
  run acquire --device ios-device --owner alice --wait 30
  elapsed=$(( $(date +%s) - start ))
  expect_rc "ios $m: NOT ATTACHED" 69
  expect_contains "ios $m: message names device and host" "$ERR" "NOT ATTACHED: ios-device is not attached to "
  check "ios $m: did not wait (${elapsed}s)" "ios $m waited ${elapsed}s" [ "$elapsed" -lt 3 ]
  check "ios $m: lock untouched" "ios $m created a lock dir" [ ! -e "$IOS" ]
done
stub xcrun fail
run acquire --device ios-device --owner alice
expect_contains "ios devicectl failure: detail" "$ERR" "devicectl failed"
stub xcrun garbage
run acquire --device ios-device --owner alice
expect_contains "ios malformed JSON: detail" "$ERR" "devicectl failed"
xout=$(cat "$STUB_STATE/xcrun.out")
check "ios malformed JSON: temp dir removed" "temp dir ${xout%/*} left" [ ! -e "${xout%/*}" ]
REMOTE_TEST_DEVICE_CHECK=0 run acquire --device ios-device --owner alice
expect_rc "ios: REMOTE_TEST_DEVICE_CHECK=0 skips the check" 0

# --- phone allow-list: only declared phones are ever picked ----------------
OWNERS_PIXEL=5A010DLCH0034K
# rc_out RC OUT: the last run exited RC and printed OUT.
rc_out() { [ "$RC" = "$1" ] && [ "$OUT" = "$2" ]; }
adb_list() { stub adb list; printf '%s\n' "$1" > "$STUB_STATE/adbdevs"; }
tab=$(printf '\t')

# The owner's Pixel 10 Pro alone: never picked, and the missing phone is named.
reset
adb_list "$OWNERS_PIXEL${tab}device"
run phone --device android-device
expect_rc "owner's Pixel alone: phone refuses" 69
expect_contains "owner's Pixel alone: names the missing declared phone" "$ERR" "missing: Stub Pixel 8a (emulator-5554)"
expect_contains "owner's Pixel alone: names the ignored phone" "$ERR" "attached but not declared, never used: $OWNERS_PIXEL"
check "owner's Pixel alone: nothing printed" "phone printed '$OUT'" [ -z "$OUT" ]
run acquire --owner alice
expect_rc "owner's Pixel alone: acquire refuses" 69
expect_contains "owner's Pixel alone: acquire message" "$ERR" "NOT ATTACHED: android-device is not attached to "
check "owner's Pixel alone: lock untouched" "lock dir created" [ ! -e "$LOCK" ]

# The owner's Pixel listed first, beside a declared phone: the declared one.
adb_list "$(printf '%s\tdevice\nemulator-5554\tdevice' "$OWNERS_PIXEL")"
run phone --device android-device
expect_rc "owner's Pixel listed first: phone" 0
check "owner's Pixel listed first: picks the declared phone" "picked '$OUT'" [ "$OUT" = emulator-5554 ]
expect_contains "owner's Pixel listed first: says it ignored it" "$ERR" "ignoring attached android phone(s) not declared for this host: $OWNERS_PIXEL"
run acquire --owner alice
expect_rc "owner's Pixel listed first: acquire" 0
run release --owner alice

# --id: an undeclared phone is refused even when attached.
run phone --device android-device --id "$OWNERS_PIXEL"
expect_rc "--id owner's Pixel: refused" 69
expect_contains "--id owner's Pixel: not declared" "$ERR" "phone $OWNERS_PIXEL is not declared for this host"
run phone --device android-device --id emulator-5554
check "--id declared phone: printed" "printed '$OUT' (rc $RC)" rc_out 0 emulator-5554
run phone --device android-device --id 'bad id'
expect_rc "--id invalid: usage error" 2
run phone --device ios-simulator
expect_rc "phone on a simulator: usage error" 2
REMOTE_TEST_DEVICE_CHECK=0 run phone --device android-device --id "$(printf 'emulator-5554\n%s' "$OWNERS_PIXEL")"
expect_rc "--id with a newline: usage error, no second id smuggled in" 2
check "--id with a newline: nothing printed" "printed '$OUT'" [ -z "$OUT" ]
run phone --device android-device --id -s
expect_rc "--id starting with -: usage error" 2

# adb through mise when it is not on PATH.
MISE_BIN="$ROOT/misebin"
mkdir -p "$MISE_BIN"
# shellcheck disable=SC2016 # the stub expands these itself
printf '#!/usr/bin/env bash\n[ "$1" = exec ] && [ "$2" = -- ] || exit 64\nshift 2\nexec "$FAKE_BIN/$@"\n' > "$MISE_BIN/mise"
chmod +x "$MISE_BIN/mise"
for t in jq xcrun; do ln -sf "$(command -v "$t")" "$MISE_BIN/$t"; done
if [ -x /usr/bin/adb ] || [ -x /bin/adb ]; then
  echo "SKIP: adb-through-mise test (an adb is in /usr/bin or /bin)"
else
  OUT=$(FAKE_BIN="$FAKE_BIN" PATH="$MISE_BIN:/usr/bin:/bin" bash "$SCRIPT" phone --device android-device 2>"$ROOT/err"); RC=$?; ERR=$(cat "$ROOT/err")
  check "adb through mise: declared phone found" "printed '$OUT' (rc $RC; $ERR)" rc_out 0 emulator-5554
fi

# Declared order is the preference order.
phones "$(printf 'android\tAAA111\tGalaxy A16\nandroid\tBBB222\tPixel 8a\n# comment\n\nios\t00008110-STUBIPHONE01\tStub iPhone 14')"
adb_list "$(printf 'BBB222\tdevice\nAAA111\tdevice')"
run phone --device android-device
check "two declared attached: the first declared wins" "picked '$OUT'" [ "$OUT" = AAA111 ]
adb_list "$(printf 'BBB222\tdevice\nAAA111\tunauthorized')"
run phone --device android-device
check "first declared unauthorized: the next one" "picked '$OUT'" [ "$OUT" = BBB222 ]
adb_list "$(printf 'AAA111\toffline\n%s\tdevice' "$OWNERS_PIXEL")"
run phone --device android-device
expect_rc "declared phones unusable: refused" 69
expect_contains "declared phones unusable: names both" "$ERR" "missing: Galaxy A16 (AAA111), Pixel 8a (BBB222)"
expect_contains "declared phones unusable: shows the state" "$ERR" "seen but not usable: AAA111 (offline)"
run phone --device android-device --id BBB222
expect_rc "--id declared but not attached: refused" 69
expect_contains "--id declared but not attached: names it" "$ERR" "declared android phone Pixel 8a (BBB222) is not attached"

# The allow-list itself.
phones "$DEFAULT_PHONES"
rm -f "$REMOTE_TEST_PHONES_FILE"
stub_reset
run phone --device android-device
expect_rc "no allow-list: phone refuses" 69
expect_contains "no allow-list: says how to make one" "$ERR" "sync-phones --config"
run acquire --owner alice
expect_rc "no allow-list: acquire refuses" 69
phones "$(printf 'ios\t00008110-STUBIPHONE01\tStub iPhone 14')"
run phone --device android-device
expect_rc "no android phone declared: refused" 69
expect_contains "no android phone declared: says so" "$ERR" "no android phone is declared for this host"
phones "$(printf '# only comments\n\n# here')"
run phone --device ios-device
expect_rc "comments-only allow-list: no iPhone usable" 69
expect_contains "comments-only allow-list: says none is declared" "$ERR" "no ios phone is declared for this host"
phones "$(printf 'android\temulator-5554\tX\nwindows\tabc\tY')"
run phone --device android-device
expect_rc "bad platform line: whole file refused" 69
expect_contains "bad platform line: names the line" "$ERR" "line 2: platform must be ios or android"
phones "$(printf 'android\temulator 5554\tX')"
run phone --device android-device
expect_rc "bad id line: refused" 69
phones "$DEFAULT_PHONES"
chmod 664 "$REMOTE_TEST_PHONES_FILE"
run phone --device android-device
expect_rc "group-writable allow-list: refused" 69
expect_contains "group-writable allow-list: says why" "$ERR" "writable by group or others"
phones "$DEFAULT_PHONES"
mv "$REMOTE_TEST_PHONES_FILE" "$ROOT/phones.real"
ln -s "$ROOT/phones.real" "$REMOTE_TEST_PHONES_FILE"
run phone --device android-device
expect_rc "symlinked allow-list: refused" 69
rm -f "$REMOTE_TEST_PHONES_FILE"; mv "$ROOT/phones.real" "$REMOTE_TEST_PHONES_FILE"
REMOTE_TEST_PHONES_FILE=relative/phones.tsv run phone --device android-device
expect_rc "relative allow-list path: refused" 1

# REMOTE_TEST_DEVICE_CHECK=0 skips looking at the phones, not the allow-list.
stub adb none
REMOTE_TEST_DEVICE_CHECK=0 run phone --device android-device
check "check skipped: first declared phone" "printed '$OUT' (rc $RC)" rc_out 0 emulator-5554
REMOTE_TEST_DEVICE_CHECK=0 run phone --device android-device --id "$OWNERS_PIXEL"
expect_rc "check skipped: undeclared --id still refused" 69

# iOS: the owner's iPhone alone, then beside the declared one.
stub_reset
stub xcrun owner
run phone --device ios-device
expect_rc "ios owner's iPhone alone: refused" 69
expect_contains "ios owner's iPhone alone: names the missing iPhone" "$ERR" "missing: Stub iPhone 14 (00008110-STUBIPHONE01)"
run acquire --device ios-device --owner alice
expect_rc "ios owner's iPhone alone: acquire refuses" 69
stub xcrun list
cat > "$STUB_STATE/xcrundevs" <<'JSON'
{"result":{"devices":[
 {"hardwareProperties":{"platform":"iOS","udid":"00008150-OWNERSPHONE"},"connectionProperties":{"pairingState":"paired","tunnelState":"connected"}},
 {"hardwareProperties":{"platform":"iOS","reality":"simulated","udid":"00008110-STUBIPHONE01"},"connectionProperties":{"pairingState":"paired","tunnelState":"connected"}},
 {"hardwareProperties":{"platform":"iOS","reality":"physical","udid":"00008110-STUBIPHONE01"},"connectionProperties":{"pairingState":"paired","tunnelState":"connected"}}
]}}
JSON
run phone --device ios-device
check "ios owner's iPhone listed first: picks the declared one" "picked '$OUT' (rc $RC)" rc_out 0 00008110-STUBIPHONE01
expect_contains "ios: says it ignored the owner's iPhone" "$ERR" "00008150-OWNERSPHONE"
cat > "$STUB_STATE/xcrundevs" <<'JSON'
{"result":{"devices":[
 {"hardwareProperties":{"platform":"iOS","reality":"simulated","udid":"00008110-STUBIPHONE01"},"connectionProperties":{"pairingState":"paired","tunnelState":"connected"}}
]}}
JSON
run phone --device ios-device
expect_rc "ios: a simulator with the declared UDID does not count" 69
# UDID case: declared in lower case, devicectl reports upper case.
phones "$(printf 'ios\t00008110-stubiphone01\tStub iPhone 14')"
stub xcrun paired
run phone --device ios-device
check "ios: UDIDs match in any case" "printed '$OUT' (rc $RC)" rc_out 0 00008110-STUBIPHONE01
run phone --device ios-device --id 00008110-stubiphone01
check "ios: --id in lower case matches too" "printed '$OUT' (rc $RC)" rc_out 0 00008110-STUBIPHONE01
phones "$DEFAULT_PHONES"
stub_reset

# --- sync-phones: the allow-list from runners.yaml --------------------------
if command -v yq >/dev/null 2>&1 || mise exec yq -- yq --version >/dev/null 2>&1; then
  cat > "$ROOT/runners.yaml" <<'YAML'
owner: dokipen
hosts:
  office-mac:
    labels: [ios-device, android-device]
    phones:
      ios:
        - {id: "00008110-STUBIPHONE01", name: iPhone 14}
      android:
        - {id: "44091JEKB04711", name: Pixel 8a}
        - {id: "RZCY31DLCZN", name: Galaxy A16}
  bare-mac:
    labels: [xcode]
  dup-mac:
    phones:
      android:
        - {id: "AAA"}
        - {id: "AAA"}
  bad-mac:
    phones:
      windows:
        - {id: "AAA"}
YAML
  SYNCED="$ROOT/synced/phones.tsv"
  REMOTE_TEST_PHONES_FILE="$SYNCED" run sync-phones --config "$ROOT/runners.yaml" --host office-mac
  expect_rc "sync-phones: writes the host's phones" 0
  expect_contains "sync-phones: summary" "$OUT" "wrote 3 phone(s) for host office-mac"
  check "sync-phones: file lines" "got: $(grep -v '^#' "$SYNCED" 2>/dev/null | tr '\t\n' '|;')" \
    [ "$(grep -v '^#' "$SYNCED" | tr '\t\n' '|;')" = "ios|00008110-STUBIPHONE01|iPhone 14;android|44091JEKB04711|Pixel 8a;android|RZCY31DLCZN|Galaxy A16;" ]
  check "sync-phones: file is private" "group or others can read $SYNCED" [ -z "$(find "$SYNCED" \( -perm -0040 -o -perm -0004 -o -perm -0020 -o -perm -0002 \) 2>/dev/null)" ]
  adb_list "$(printf '%s\tdevice\nRZCY31DLCZN\tdevice' "$OWNERS_PIXEL")"
  REMOTE_TEST_PHONES_FILE="$SYNCED" run phone --device android-device
  check "sync-phones: phone uses the synced list" "picked '$OUT' (rc $RC)" rc_out 0 RZCY31DLCZN
  stub_reset
  REMOTE_TEST_PHONES_FILE="$SYNCED" run sync-phones --config "$ROOT/runners.yaml" --host nowhere
  expect_rc "sync-phones: unknown host" 1
  REMOTE_TEST_PHONES_FILE="$SYNCED" run sync-phones --config "$ROOT/runners.yaml" --host dup-mac
  expect_rc "sync-phones: duplicate id" 1
  REMOTE_TEST_PHONES_FILE="$SYNCED" run sync-phones --config "$ROOT/runners.yaml" --host bad-mac
  expect_rc "sync-phones: bad platform" 1
  check "sync-phones: a failed sync keeps the old list" "list changed" grep -q RZCY31DLCZN "$SYNCED"
  REMOTE_TEST_PHONES_FILE="$SYNCED" run sync-phones --config "$ROOT/runners.yaml" --host bare-mac
  expect_rc "sync-phones: host without phones" 0
  expect_contains "sync-phones: warns about no phones" "$ERR" "declares no phones"
  REMOTE_TEST_PHONES_FILE="$SYNCED" run phone --device android-device
  expect_rc "sync-phones: empty list, no phone usable" 69
  run sync-phones --host office-mac
  expect_rc "sync-phones: needs --config" 2
else
  echo "SKIP: sync-phones tests (no yq on PATH or through mise)"
fi

# --- the skills' docs say where the allow-list comes from ------------------
for doc in "$SCRIPT_DIR/../../SKILL.md" "$SCRIPT_DIR/../../../device-run/SKILL.md"; do
  for word in runners.yaml sync-phones phones.tsv; do
    check "${doc#"$SCRIPT_DIR"/}: mentions $word" "${doc#"$SCRIPT_DIR"/} does not mention $word" grep -q "$word" "$doc"
  done
done

# other device names are not checked
reset
stub xcrun fail
stub adb none
run acquire --device ios-simulator --owner alice
expect_rc "ios-simulator: unchecked" 0

# --- lease ------------------------------------------------------------------
reset
run acquire --owner alice --lease 1
expect_rc "lease 1s: acquire" 0
kp=$(owner_field kpid)
check "--lease sets expires" "expires-epoch=$(( $(owner_field expires) - $(owner_field epoch) ))" [ "$(( $(owner_field expires) - $(owner_field epoch) ))" = 1 ]
sleep 2.2
run status
expect_contains "expired lease flagged stale" "$OUT" "stale=yes"
run acquire --owner bob
expect_rc "expired lease reclaimed by another owner" 0
check "expired lease: new owner" "owner is $(owner_field id)" [ "$(owner_field id)" = bob ]
check "expired lease: old keepalive exits" "old keepalive $kp still running" gone_within 2 "$kp"

REMOTE_TEST_LOCK_LEASE=77 run acquire --owner bob
check "REMOTE_TEST_LOCK_LEASE sets the lease" "lease $(( $(owner_field expires) - $(owner_field epoch) ))" [ "$(( $(owner_field expires) - $(owner_field epoch) ))" = 77 ]
REMOTE_TEST_LOCK_TTL=55 run acquire --owner bob
check "REMOTE_TEST_LOCK_TTL is a lease alias" "lease $(( $(owner_field expires) - $(owner_field epoch) ))" [ "$(( $(owner_field expires) - $(owner_field epoch) ))" = 55 ]
REMOTE_TEST_LOCK_LEASE=33 REMOTE_TEST_LOCK_TTL=55 run acquire --owner bob
check "REMOTE_TEST_LOCK_LEASE wins over _TTL" "lease $(( $(owner_field expires) - $(owner_field epoch) ))" [ "$(( $(owner_field expires) - $(owner_field epoch) ))" = 33 ]
REMOTE_TEST_LOCK_LEASE=33 run acquire --owner bob --ttl 44
check "--ttl wins over env" "lease $(( $(owner_field expires) - $(owner_field epoch) ))" [ "$(( $(owner_field expires) - $(owner_field epoch) ))" = 44 ]

# an expired owner file written by hand
reset
mkdir -p "$LOCK"
now=$(date +%s)
printf 'id=ghost\nepoch=%s\nexpires=%s\nhost=old\nkpid=1\n' "$((now - 20))" "$((now - 5))" > "$LOCK/owner"
echo "$now" > "$LOCK/beat"
run acquire --owner bob
expect_rc "hand-written expired lock reclaimed" 0

# an invalid expires makes the owner file unreadable
reset
mkdir -p "$LOCK"
printf 'id=ghost\nepoch=%s\nexpires=soon\nhost=old\n' "$(date +%s)" > "$LOCK/owner"
run status
expect_contains "invalid expires: owner unreadable" "$OUT" "held id=unknown"
printf 'id=ghost\nepoch=%s\nexpires=%s\nhost=old\nkpid=12345678901\n' "$(date +%s)" "$(( $(date +%s) + 60 ))" > "$LOCK/owner"
run status
expect_contains "over-long kpid: owner unreadable" "$OUT" "held id=unknown"

# --- legacy owner file (no expires=, no kpid=) ----------------------------
reset
mkdir -p "$LOCK"
printf 'id=ghost\nepoch=%s\nhost=old\n' "$(( $(date +%s) - 500 ))" > "$LOCK/owner"
run status
expect_contains "legacy 500s old: not stale (default lease 600)" "$OUT" "stale=no"
expect_contains "legacy: expires_in from epoch + lease" "$OUT" "expires_in=10"
run acquire --owner bob
expect_rc "legacy 500s old: BUSY" 75
printf 'id=ghost\nepoch=%s\nhost=old\n' "$(( $(date +%s) - 700 ))" > "$LOCK/owner"
run acquire --owner bob
expect_rc "legacy 700s old: reclaimed" 0
check "legacy: reclaimed by bob" "owner is $(owner_field id)" [ "$(owner_field id)" = bob ]
# no heartbeat rule without kpid=
reset
mkdir -p "$LOCK"
printf 'id=ghost\nepoch=%s\nhost=old\n' "$(( $(date +%s) - 30 ))" > "$LOCK/owner"
REMOTE_TEST_LOCK_GRACE=1 run acquire --owner bob
expect_rc "legacy: no heartbeat rule" 75

# --- renew ------------------------------------------------------------------
reset
run acquire --owner alice --lease 100
old_exp=$(owner_field expires); old_kp=$(owner_field kpid)
sleep 1.1
run renew --owner alice --lease 1000
expect_rc "renew by owner" 0
check "renew extends expires" "expires $old_exp -> $(owner_field expires)" [ "$(owner_field expires)" -gt "$old_exp" ]
check "renew sets a fresh epoch" "expires-epoch=$(( $(owner_field expires) - $(owner_field epoch) ))" [ "$(( $(owner_field expires) - $(owner_field epoch) ))" = 1000 ]
new_kp=$(owner_field kpid)
check "renew starts a new keepalive" "kpid unchanged ($new_kp)" [ "$new_kp" != "$old_kp" ]
check "new keepalive runs" "kpid $new_kp not running" is_keepalive "$new_kp"
check "old keepalive exits after renew" "old keepalive $old_kp still running" gone_within 2 "$old_kp"
run renew --owner bob
expect_rc "renew by non-owner" 1
expect_contains "renew by non-owner: message" "$ERR" "held by alice"
check "renew by non-owner keeps owner" "owner is $(owner_field id)" [ "$(owner_field id)" = alice ]
REMOTE_TEST_LOCK_LEASE=50 AGENTD_SESSION_ID=alice run renew
expect_rc "renew with AGENTD_SESSION_ID owner and env lease" 0
check "renew uses REMOTE_TEST_LOCK_LEASE" "lease $(( $(owner_field expires) - $(owner_field epoch) ))" [ "$(( $(owner_field expires) - $(owner_field epoch) ))" = 50 ]
run release --owner alice
run renew --owner alice
expect_rc "renew of a free lock" 1
expect_contains "renew of a free lock: message" "$ERR" "free"
check "renew does not create a lock" "renew created a lock" [ ! -e "$LOCK" ]
run renew --owner alice --wait 3;    expect_rc "--wait not valid for renew" 2

# --- heartbeat ----------------------------------------------------------------
# A dead keepalive (the holder's session died) lets the lock go after GRACE.
reset
run acquire --owner alice
kp=$(owner_field kpid)
kill "$kp"
check "killed keepalive is gone" "keepalive $kp survived kill" gone_within 2 "$kp"
REMOTE_TEST_LOCK_GRACE=1 run acquire --owner bob
expect_rc "fresh lock with dead keepalive: still BUSY inside grace" 75
sleep 2.5
REMOTE_TEST_LOCK_GRACE=1 run status
expect_contains "dead heartbeat flagged stale" "$OUT" "stale=yes"
run status
expect_contains "dead heartbeat within default grace: not stale" "$OUT" "stale=no"
REMOTE_TEST_LOCK_GRACE=1 run acquire --owner bob
expect_rc "dead heartbeat: another owner acquires" 0
check "dead heartbeat: bob owns lock" "owner is $(owner_field id)" [ "$(owner_field id)" = bob ]

# A running keepalive keeps the lock alive past GRACE.
reset
run acquire --owner alice
sleep 3
REMOTE_TEST_LOCK_GRACE=1 run status
expect_contains "live keepalive: not stale past grace" "$OUT" "stale=no"
REMOTE_TEST_LOCK_GRACE=1 run acquire --owner bob
expect_rc "live keepalive: lock held past grace" 75
check "live keepalive: owner kept" "owner is $(owner_field id)" [ "$(owner_field id)" = alice ]

# The keepalive exits after release.
kp=$(owner_field kpid)
check "keepalive running before release" "keepalive $kp not running" is_keepalive "$kp"
run release --owner alice
expect_rc "release with keepalive running" 0
check "keepalive exits after release" "keepalive $kp still running" gone_within 2 "$kp"
leftover=$(find "$REMOTE_TEST_LOCK_DIR" -maxdepth 1 -name 'android-device*' | wc -l | tr -d ' ')
check "no lock or aside left after release" "$leftover left" [ "$leftover" = 0 ]

# The keepalive stops when another owner takes over the path.
reset
run acquire --owner alice
kp=$(owner_field kpid)
printf 'id=mallory\nepoch=%s\nhost=x\n' "$(date +%s)" > "$LOCK/owner"
check "keepalive exits on owner change" "keepalive $kp still running" gone_within 2 "$kp"

# The keepalive holds none of the caller's stdio: a pipe reader sees EOF
# as soon as acquire exits.
reset
start=$(date +%s)
bash "$SCRIPT" acquire --owner alice 2>&1 | cat >/dev/null
elapsed=$(( $(date +%s) - start ))
track
check "acquire returns without waiting on the keepalive (${elapsed}s)" "pipe held ${elapsed}s" [ "$elapsed" -lt 2 ]

# The keepalive inherits the environment (agentd reaps by AGENTD_SESSION_ID).
# A sleep stub, which only the keepalive calls, records what it sees.
ENV_BIN="$ROOT/envbin"
mkdir -p "$ENV_BIN"
cat > "$ENV_BIN/sleep" <<'STUB'
#!/usr/bin/env bash
echo "${AGENTD_SESSION_ID:-unset}" >> "$STUB_STATE/sleep.env"
PATH="${PATH#*:}"
exec sleep "$@"
STUB
chmod +x "$ENV_BIN/sleep"
reset
PATH="$ENV_BIN:$PATH" AGENTD_SESSION_ID=sess-env-test run acquire
sleep 0.5
check "keepalive inherits AGENTD_SESSION_ID" "keepalive saw: $(sort -u "$STUB_STATE/sleep.env" 2>/dev/null | tr '\n' ' ')" grep -qx sess-env-test "$STUB_STATE/sleep.env"

# --- host session vs delegated run --------------------------------------------
# A session on the device host holds the phone; a delegated run waits.
for dev in ios-device android-device; do
  reset
  run acquire --device "$dev" --owner host-session
  expect_rc "$dev: host session acquires" 0
  rm -f "$ROOT/waiter.rc"
  ( bash "$SCRIPT" acquire --device "$dev" --owner remote-run --wait 20 2>/dev/null
    echo $? > "$ROOT/waiter.rc" ) &
  WAITER=$!
  sleep 1
  check "$dev: delegated run is waiting" "waiter finished early (rc $(cat "$ROOT/waiter.rc" 2>/dev/null))" [ ! -e "$ROOT/waiter.rc" ]
  check "$dev: host session still holds it" "owner is $(owner_of "$dev" id)" [ "$(owner_of "$dev" id)" = host-session ]
  run release --device "$dev" --owner host-session
  expect_rc "$dev: host session releases" 0
  wait "$WAITER"
  track
  check "$dev: delegated run acquires (rc 0)" "waiter rc $(cat "$ROOT/waiter.rc" 2>/dev/null)" [ "$(cat "$ROOT/waiter.rc" 2>/dev/null)" = 0 ]
  check "$dev: owner is remote-run" "owner is $(owner_of "$dev" id)" [ "$(owner_of "$dev" id)" = remote-run ]
done

# --- usage: lease/grace/beat values ------------------------------------------
run acquire --lease abc;                          expect_rc "non-numeric --lease" 2
REMOTE_TEST_LOCK_LEASE=x run acquire;             expect_rc "bad REMOTE_TEST_LOCK_LEASE: acquire" 2
REMOTE_TEST_LOCK_LEASE=x run renew;               expect_rc "bad REMOTE_TEST_LOCK_LEASE: renew" 2
REMOTE_TEST_LOCK_GRACE=x run status;              expect_rc "bad REMOTE_TEST_LOCK_GRACE" 2
REMOTE_TEST_LOCK_BEAT=x run status;               expect_rc "bad REMOTE_TEST_LOCK_BEAT" 2
run release --lease 5;                            expect_rc "--lease not valid for release" 2

# --- leading zeros: never octal ----------------------------------------------
run acquire --lease 08;                           expect_rc "--lease 08 (leading zero)" 2
run acquire --lease 010;                          expect_rc "--lease 010 (leading zero)" 2
run acquire --lease 0;                            expect_rc "--lease 0" 2
run acquire --lease 86401;                        expect_rc "--lease over 86400" 2
run acquire --wait 09;                            expect_rc "--wait 09 (leading zero)" 2
run acquire --wait 1234567890;                    expect_rc "--wait over 9 digits" 2
REMOTE_TEST_LOCK_GRACE=090 run status;            expect_rc "REMOTE_TEST_LOCK_GRACE with leading zero" 2
REMOTE_TEST_LOCK_BEAT=08 run status;              expect_rc "REMOTE_TEST_LOCK_BEAT with leading zero" 2
reset
run acquire --owner alice --lease 86400;          expect_rc "--lease 86400 accepted" 0

for bad in "epoch=09" "epoch=010" "expires=08" "kpid=09"; do
  reset
  mkdir -p "$LOCK"
  now=$(date +%s)
  {
    case "$bad" in epoch=*) echo "$bad" ;; *) echo "epoch=$now" ;; esac
    printf 'id=ghost\nhost=old\n'
    case "$bad" in expires=*|kpid=*) echo "$bad" ;; esac
  } > "$LOCK/owner"
  run status
  expect_rc "owner $bad: status works" 0
  expect_contains "owner $bad: owner unreadable" "$OUT" "held id=unknown"
  run acquire --owner bob
  expect_rc "owner $bad in fresh dir: BUSY, no crash" 75
  touch -t "$(stamp_ago 150)" "$LOCK"
  run acquire --owner bob
  expect_rc "owner $bad in old dir: reclaimed" 0
done
reset
mkdir -p "$LOCK"
printf 'id=ghost\nepoch=%s\nexpires=%s\nhost=old\nkpid=1\n' "$(date +%s)" "$(( $(date +%s) + 60 ))" > "$LOCK/owner"
echo 099999 > "$LOCK/beat"
run status
expect_rc "beat 099999: status works" 0
expect_contains "beat 099999: ignored" "$OUT" "held id=ghost"

# --- renew/acquire of an expired or heartbeat-stale lock -----------------------
reset
run acquire --owner alice --lease 1
expect_rc "short lease: acquire" 0
sleep 2.2
run renew --owner alice
expect_rc "renew of an expired lease refused" 1
expect_contains "renew of an expired lease: message" "$ERR" "lease expired; acquire again"
old_ep=$(owner_field epoch)
run acquire --owner alice
expect_rc "same-owner acquire of own expired lock" 0
expect_contains "same-owner expired lock goes through reclaim" "$ERR" "reclaimed stale lock"
check "own expired lock taken with a fresh epoch" "epoch $old_ep -> $(owner_field epoch)" [ "$(owner_field epoch)" -gt "$old_ep" ]
check "own expired lock taken with a full lease" "lease $(( $(owner_field expires) - $(owner_field epoch) ))" [ "$(( $(owner_field expires) - $(owner_field epoch) ))" = 600 ]
check "own expired lock: keepalive running" "kpid $(owner_field kpid) not running" is_keepalive "$(owner_field kpid)"

reset
run acquire --owner alice
kp=$(owner_field kpid)
kill "$kp"
gone_within 2 "$kp" || true
sleep 2.5
REMOTE_TEST_LOCK_GRACE=1 run renew --owner alice
expect_rc "renew with a dead heartbeat refused" 1
expect_contains "renew with a dead heartbeat: message" "$ERR" "acquire again"

# --- a keepalive exits on its own once its lease ends ---------------------------
reset
run acquire --owner alice --lease 1
kp=$(owner_field kpid)
check "lease-end keepalive started" "kpid $kp not running" is_keepalive "$kp"
check "keepalive exits after its lease ends (no takeover)" "keepalive $kp still running" gone_within 4 "$kp"
check "lease-end: lock left for reclaim" "lock gone" [ -d "$LOCK" ]

# --- take_lock re-checks ownership right before writing -------------------------
# A date stub plays a racer that reclaimed and retook the lock: on call
# number $DATE_TRIGGER it rewrites the owner file as mallory.
DATE_BIN="$ROOT/datebin"
mkdir -p "$DATE_BIN"
cat > "$DATE_BIN/date" <<'STUB'
#!/usr/bin/env bash
PATH="${PATH#*:}"
n=$(( $(cat "$STUB_STATE/date.n" 2>/dev/null || echo 0) + 1 ))
echo "$n" > "$STUB_STATE/date.n"
if [ "$n" = "${DATE_TRIGGER:-0}" ]; then
  printf 'id=mallory\nepoch=%s\nexpires=%s\nhost=x\n' "$(date +%s)" "$(( $(date +%s) + 600 ))" > "$DATE_LOCK/owner"
fi
exec date "$@"
STUB
chmod +x "$DATE_BIN/date"

reset
run acquire --owner alice; expect_rc "recheck: alice acquires" 0
kp=$(owner_field kpid)
rm -f "$STUB_STATE/date.n"
PATH="$DATE_BIN:$PATH" DATE_TRIGGER=2 DATE_LOCK="$LOCK" run renew --owner alice
expect_rc "renew after the lock was retaken by another owner" 1
check "renew did not overwrite the new owner" "owner is $(owner_field id)" [ "$(owner_field id)" = mallory ]
check "renew recheck: old keepalive exits" "keepalive $kp still running" gone_within 2 "$kp"

reset
run acquire --owner alice; expect_rc "recheck: alice acquires again" 0
rm -f "$STUB_STATE/date.n"
PATH="$DATE_BIN:$PATH" DATE_TRIGGER=3 DATE_LOCK="$LOCK" run acquire --owner alice
expect_rc "same-owner acquire after the lock was retaken: BUSY" 75
check "same-owner acquire did not overwrite the new owner" "owner is $(owner_field id)" [ "$(owner_field id)" = mallory ]

# --- the keepalive tolerates the owner file before its kpid is written ----------
# A slow hostname widens the gap between the two owner writes; a tiny beat
# makes the keepalive check inside it.
HOST_BIN="$ROOT/hostbin"
mkdir -p "$HOST_BIN"
cat > "$HOST_BIN/hostname" <<'STUB'
#!/usr/bin/env bash
PATH="${PATH#*:}"
sleep 0.5
exec hostname "$@"
STUB
chmod +x "$HOST_BIN/hostname"
reset
PATH="$HOST_BIN:$PATH" REMOTE_TEST_LOCK_BEAT=0.05 run acquire --owner alice
expect_rc "slow owner write, tiny beat: acquire" 0
kp=$(owner_field kpid)
sleep 0.5
check "keepalive survived the gap before its kpid was written" "keepalive $kp exited" is_keepalive "$kp"

# --- control characters in a lock's id/host are not printed ---------------------
reset
mkdir -p "$LOCK"
printf 'id=ev\033[2Jil\nepoch=%s\nhost=h\033]0;x\007ost\n' "$(date +%s)" > "$LOCK/owner"
run acquire --owner bob
expect_rc "control chars: BUSY" 75
case "$ERR" in *$'\033'*|*$'\007'*) fail "BUSY message has control characters" ;; *) ok "BUSY message has no control characters" ;; esac
expect_contains "BUSY message shows the cleaned id" "$ERR" "held by ev[2Jil"
run status
case "$OUT" in *$'\033'*) fail "status has control characters" ;; *) ok "status has no control characters" ;; esac

# --- the keepalive starts from an absolute script path ------------------------
reset
OUT=$(cd "$SCRIPT_DIR/.." && bash ./device-lock.sh acquire --owner alice 2>"$ROOT/err")
RC=$?; ERR=$(cat "$ROOT/err"); track
expect_rc "acquire via a relative script path" 0
kp=$(owner_field kpid)
sleep 0.5
check "keepalive from a relative invocation runs" "kpid $kp not running" is_keepalive "$kp"
case "$(ps -p "$kp" -o command= 2>/dev/null)" in
  *" /"*device-lock.sh*) ok "keepalive runs the script by absolute path" ;;
  *) fail "keepalive command: $(ps -p "$kp" -o command= 2>/dev/null)" ;;
esac

# --- an invalid env lease only stops acquire and renew ------------------------
reset
run acquire --owner alice; expect_rc "bad env lease: acquire with a good one" 0
REMOTE_TEST_LOCK_LEASE=86401 run status
expect_rc "bad env lease: status still works" 0
expect_contains "bad env lease: status shows holder" "$OUT" "held id=alice"
REMOTE_TEST_LOCK_LEASE=86401 run acquire --owner alice
expect_rc "bad env lease: acquire refused" 2
REMOTE_TEST_LOCK_LEASE=x run release --owner alice
expect_rc "bad env lease: release still works" 0
check "bad env lease: released" "lock kept" [ ! -d "$LOCK" ]
# a legacy owner file under an invalid env lease uses the 600s default
mkdir -p "$LOCK"
printf 'id=ghost\nepoch=%s\nhost=old\n' "$(( $(date +%s) - 500 ))" > "$LOCK/owner"
REMOTE_TEST_LOCK_LEASE=abc run status
expect_contains "bad env lease: legacy lock uses 600s" "$OUT" "stale=no"

# --- beat and poll must be above 0 ---------------------------------------------
for v in 0 0.0 00; do
  REMOTE_TEST_LOCK_BEAT=$v run status; expect_rc "REMOTE_TEST_LOCK_BEAT=$v" 2
  REMOTE_TEST_LOCK_POLL=$v run status; expect_rc "REMOTE_TEST_LOCK_POLL=$v" 2
done
REMOTE_TEST_LOCK_POLL=0.05 run status;            expect_rc "REMOTE_TEST_LOCK_POLL=0.05 accepted" 0

# --- the lock parent must not be group- or world-writable ----------------------
reset
mkdir -p "$REMOTE_TEST_LOCK_DIR"
for mode in g+w o+w; do
  chmod 755 "$REMOTE_TEST_LOCK_DIR"
  chmod "$mode" "$REMOTE_TEST_LOCK_DIR"
  run status
  expect_rc "lock parent $mode: status refused" 1
  expect_contains "lock parent $mode: message" "$ERR" "writable by group or others"
  run acquire --owner alice
  expect_rc "lock parent $mode: acquire refused" 1
  check "lock parent $mode: no lock taken" "lock created" [ ! -e "$LOCK" ]
done
chmod 755 "$REMOTE_TEST_LOCK_DIR"
rm -rf "$REMOTE_TEST_LOCK_DIR"
run acquire --owner alice; expect_rc "acquire creates the lock parent" 0
case "$(ls -ld "$REMOTE_TEST_LOCK_DIR")" in
  drwx------*) ok "lock parent created with mode 700" ;;
  *) fail "lock parent mode: $(ls -ld "$REMOTE_TEST_LOCK_DIR")" ;;
esac

# --- run from stdin: no keepalive can start, so acquire/renew fail -------------
reset
OUT=$(cd "$ROOT" && bash -s acquire --owner alice < "$SCRIPT" 2>"$ROOT/err")
RC=$?; ERR=$(cat "$ROOT/err"); track
expect_rc "acquire via bash -s refused" 1
expect_contains "acquire via bash -s: message" "$ERR" "not via bash -s"
check "acquire via bash -s: no lock" "lock created" [ ! -e "$LOCK" ]
run acquire --owner alice
OUT=$(cd "$ROOT" && bash -s renew --owner alice < "$SCRIPT" 2>"$ROOT/err")
RC=$?; ERR=$(cat "$ROOT/err"); track
expect_rc "renew via bash -s refused" 1
# a file named "bash" in the cwd is never taken for the script
mkdir -p "$ROOT/cwd"
printf '#!/usr/bin/env bash\nexit 0\n' > "$ROOT/cwd/bash"
run release --owner alice
OUT=$(cd "$ROOT/cwd" && bash -s acquire --owner alice < "$SCRIPT" 2>"$ROOT/err")
RC=$?; ERR=$(cat "$ROOT/err"); track
expect_rc "bash -s with a file named bash in the cwd: refused" 1
expect_contains "bash -s with ./bash: message" "$ERR" "has no /"
check "bash -s with ./bash: no lock" "lock created" [ ! -e "$LOCK" ]
OUT=$(cd "$ROOT" && bash -s status < "$SCRIPT" 2>"$ROOT/err")
RC=$?; ERR=$(cat "$ROOT/err")
expect_rc "status via bash -s still works" 0

# --- a failing write does not spin ---------------------------------------------
if [ "$(id -u)" != 0 ]; then
  reset
  mkdir -p "$REMOTE_TEST_LOCK_DIR"
  chmod 500 "$REMOTE_TEST_LOCK_DIR"
  start=$(date +%s)
  run acquire --owner alice
  elapsed=$(( $(date +%s) - start ))
  expect_rc "read-only lock parent: acquire fails" 1
  expect_contains "read-only lock parent: message" "$ERR" "creating or writing it failed"
  check "read-only lock parent: fails fast (${elapsed}s)" "took ${elapsed}s" [ "$elapsed" -lt 3 ]
  start=$(date +%s)
  run acquire --owner alice --wait 1
  elapsed=$(( $(date +%s) - start ))
  expect_rc "read-only lock parent with --wait 1: fails" 1
  check "read-only lock parent with --wait: honours the deadline (${elapsed}s)" "took ${elapsed}s" [ "$elapsed" -lt 4 ]
  chmod 700 "$REMOTE_TEST_LOCK_DIR"
else
  ok "read-only lock parent: skipped as root"
fi

# --- a failed final kpid write does not leave our lock held -------------------
# An mv stub fails moving any owner temp file that has a kpid= line.
KPMV_BIN="$ROOT/kpmvbin"
mkdir -p "$KPMV_BIN"
cat > "$KPMV_BIN/mv" <<'STUB'
#!/usr/bin/env bash
PATH="${PATH#*:}"
for a; do
  case "$a" in */owner.tmp.*) grep -q '^kpid=' "$a" 2>/dev/null && exit 1 ;; esac
done
exec mv "$@"
STUB
chmod +x "$KPMV_BIN/mv"
reset
PATH="$KPMV_BIN:$PATH" run acquire --owner alice
expect_rc "final kpid write fails: acquire fails" 1
expect_contains "final kpid write fails: message" "$ERR" "creating or writing it failed"
check "final kpid write fails: our lock released" "lock left: $(cat "$LOCK/owner" 2>/dev/null | tr '\n' ' ')" [ ! -e "$LOCK" ]
leftover=$(find "$REMOTE_TEST_LOCK_DIR" -maxdepth 1 -name 'android-device*' | wc -l | tr -d ' ')
check "final kpid write fails: nothing left behind" "$leftover left" [ "$leftover" = 0 ]

# --- an orphan keepalive (its kpid never written) exits ------------------------
reset
mkdir -p "$LOCK"
ep=$(date +%s)
printf 'id=alice\nepoch=%s\nexpires=%s\nhost=h\n' "$ep" "$((ep + 600))" > "$LOCK/owner"
bash "$SCRIPT" _keepalive --owner alice --epoch "$ep" </dev/null >/dev/null 2>&1 &
orphan=$!
echo "$orphan" >> "$KPIDS"
sleep 0.5
check "orphan keepalive waits for its kpid at first" "orphan exited at once" is_keepalive "$orphan"
check "orphan keepalive exits once its kpid never arrives" "orphan $orphan still running" gone_within 6 "$orphan"
wait "$orphan" 2>/dev/null

# --- the lock records the owning agent's pid (apid) ----------------------------
# The keepalive stops beating once that agent process is gone, so the lock goes
# stale after GRACE instead of being held for the whole lease.
reset
sleep 1000 &
agent=$!
REMOTE_TEST_LOCK_AGENT_PID=$agent run acquire --owner alice --lease 600
expect_rc "agent pid: acquire" 0
check "agent pid: apid recorded from REMOTE_TEST_LOCK_AGENT_PID" "apid='$(owner_field apid)', want $agent" [ "$(owner_field apid)" = "$agent" ]
akp=$(owner_field kpid)
check "agent pid: keepalive running while the agent lives" "keepalive $akp not running" is_keepalive "$akp"
kill "$agent" 2>/dev/null
wait "$agent" 2>/dev/null
check "agent pid: keepalive exits once the agent is gone" "keepalive $akp still running after the agent died" gone_within 5 "$akp"
t0=$(date +%s)
REMOTE_TEST_LOCK_GRACE=1 run acquire --owner bob --wait 10
t1=$(date +%s)
expect_rc "agent pid: waiter reclaims the lock" 0
check "agent pid: waiter got the lock within the bound" "waited $((t1 - t0))s, bound 7s" [ "$((t1 - t0))" -lt 7 ]
check "agent pid: bob owns the lock" "owner is '$(owner_field id)'" [ "$(owner_field id)" = bob ]

# Control: a live agent keeps the lock; the waiter times out BUSY.
reset
sleep 1000 &
agent=$!
REMOTE_TEST_LOCK_AGENT_PID=$agent run acquire --owner alice --lease 600
akp=$(owner_field kpid)
REMOTE_TEST_LOCK_GRACE=1 run acquire --owner bob --wait 2
expect_rc "live agent: waiter gets BUSY" 75
check "live agent: keepalive still running" "keepalive $akp exited" is_keepalive "$akp"
check "live agent: alice still owns the lock" "owner is '$(owner_field id)'" [ "$(owner_field id)" = alice ]
kill "$agent" 2>/dev/null
wait "$agent" 2>/dev/null

no_apid_line() { ! grep -q '^apid=' "$LOCK/owner"; }
apid_is() { [ -n "$1" ] && [ "$(owner_field apid)" = "$1" ]; }

# REMOTE_TEST_LOCK_AGENT_PID=0 means no agent pid.
reset
REMOTE_TEST_LOCK_AGENT_PID=0 run acquire --owner alice
expect_rc "agent pid 0: acquire" 0
check "agent pid 0: no apid line" "apid='$(owner_field apid)'" [ -z "$(owner_field apid)" ]
check "agent pid 0: no apid line in file" "owner: $(tr '\n' ' ' < "$LOCK/owner")" no_apid_line

# Ancestor detection: the nearest ancestor named claude (here a symlink to bash,
# so its argv[0] basename is claude) is recorded.
reset
mkdir -p "$ROOT/claudebin"
ln -s "$(command -v bash)" "$ROOT/claudebin/claude"
rm -f "$ROOT/claude.pid"
(
  unset REMOTE_TEST_LOCK_AGENT_PID
  # shellcheck disable=SC2016 # $$ and $N expand in the inner shell
  "$ROOT/claudebin/claude" -c 'echo $$ > "$1"; bash "$2" acquire --owner carol --lease 600; rc=$?; echo done >/dev/null; exit $rc' claude "$ROOT/claude.pid" "$SCRIPT" >/dev/null 2>"$ROOT/err"
)
RC=$?; ERR=$(cat "$ROOT/err"); track
expect_rc "claude ancestor: acquire" 0
cpid=$(cat "$ROOT/claude.pid" 2>/dev/null)
check "claude ancestor: apid is the claude ancestor's pid" "apid='$(owner_field apid)', want '$cpid'" apid_is "$cpid"

# No claude ancestor and no env var: no apid line. If this test run itself sits
# under a real claude process (e.g. Claude Code running the suite), apid is
# legitimately set, so only assert when no ancestor is named claude.
reset
has_claude=no
p=$$
while [ -n "$p" ] && [ "$p" -gt 1 ] 2>/dev/null; do
  c=$(ps -p "$p" -o comm= 2>/dev/null)
  a=$(ps -p "$p" -o args= 2>/dev/null | awk '{print $1}')
  case "$(basename "${c:-x}")" in claude) has_claude=yes ;; esac
  case "$(basename "${a:-x}")" in claude) has_claude=yes ;; esac
  p=$(ps -p "$p" -o ppid= 2>/dev/null | tr -d ' ')
done
run acquire --owner dave
expect_rc "no claude ancestor: acquire" 0
if [ "$has_claude" = no ]; then
  check "no claude ancestor: no apid line" "apid='$(owner_field apid)'" [ -z "$(owner_field apid)" ]
else
  ok "no claude ancestor: skipped (suite runs under a claude process)"
fi

# --- apid validation: acquire and renew refuse a bad REMOTE_TEST_LOCK_AGENT_PID ----
# A pid that has exited and been reaped. Not a killed background `sleep &`:
# bash 3.2 runs the EXIT trap (rm -rf $ROOT) in a child killed before exec.
dead=$(bash -c 'echo $$')
for bad in 1 abc 007 -1 12345678901 "$dead"; do
  reset
  REMOTE_TEST_LOCK_AGENT_PID=$bad run acquire --owner alice
  expect_rc "bad agent pid '$bad': acquire" 2
  expect_contains "bad agent pid '$bad': stderr names the variable" "$ERR" "REMOTE_TEST_LOCK_AGENT_PID"
  check "bad agent pid '$bad': no lock dir created" "lock dir exists" [ ! -e "$LOCK" ]

  # renew: the owner file stays as it was
  reset
  sleep 1000 &
  agent=$!
  REMOTE_TEST_LOCK_AGENT_PID=$agent run acquire --owner alice --lease 600
  before=$(cat "$LOCK/owner")
  REMOTE_TEST_LOCK_AGENT_PID=$bad run renew --owner alice
  expect_rc "bad agent pid '$bad': renew" 2
  expect_contains "bad agent pid '$bad': renew stderr names the variable" "$ERR" "REMOTE_TEST_LOCK_AGENT_PID"
  check "bad agent pid '$bad': renew leaves the owner file unchanged" "owner file changed" [ "$(cat "$LOCK/owner")" = "$before" ]
  # status and release ignore the variable, even an invalid one
  REMOTE_TEST_LOCK_AGENT_PID=$bad run status
  expect_rc "bad agent pid '$bad': status ignores it" 0
  REMOTE_TEST_LOCK_AGENT_PID=$bad run release --owner alice
  expect_rc "bad agent pid '$bad': release ignores it" 0
  kill "$agent" 2>/dev/null
  wait "$agent" 2>/dev/null
done

# --- apid on renew and in status -------------------------------------------------
reset
sleep 1000 &
agent=$!
REMOTE_TEST_LOCK_AGENT_PID=$agent run acquire --owner alice --lease 600
REMOTE_TEST_LOCK_AGENT_PID=$agent run status
case "$OUT" in
  *" apid=$agent") ok "status ends with apid=<pid>" ;;
  *) fail "status does not end with ' apid=$agent': $OUT" ;;
esac
REMOTE_TEST_LOCK_AGENT_PID=$agent run renew --owner alice
expect_rc "renew with the same agent pid" 0
check "renew with the same agent pid keeps apid" "apid='$(owner_field apid)', want $agent" apid_is "$agent"
REMOTE_TEST_LOCK_AGENT_PID=0 run renew --owner alice
expect_rc "renew with agent pid 0" 0
check "renew with agent pid 0 removes the apid line" "owner: $(tr '\n' ' ' < "$LOCK/owner")" no_apid_line
run status
case "$OUT" in
  *apid=*) fail "status shows apid after renew with 0: $OUT" ;;
  *) ok "status has no apid after renew with 0" ;;
esac
REMOTE_TEST_LOCK_AGENT_PID=$agent run renew --owner alice
check "renew can set apid again" "apid='$(owner_field apid)', want $agent" apid_is "$agent"
kill "$agent" 2>/dev/null
wait "$agent" 2>/dev/null
REMOTE_TEST_LOCK_AGENT_PID=$agent run renew --owner alice
expect_rc "renew with a dead agent pid" 2

# Renew with the variable unset and no claude ancestor keeps the existing apid.
reset
sleep 1000 &
agent=$!
REMOTE_TEST_LOCK_AGENT_PID=$agent run acquire --owner alice --lease 600
run renew --owner alice
expect_rc "renew without the variable: renew" 0
if [ "$has_claude" = no ]; then
  check "renew without the variable keeps the live agent's apid" "apid='$(owner_field apid)', want $agent" apid_is "$agent"
else
  ok "renew without the variable keeps apid: skipped (suite runs under a claude process)"
fi
kill "$agent" 2>/dev/null
wait "$agent" 2>/dev/null

# --- hand-written owner files with a bad apid ----------------------------------
for bad in "apid=abc" "apid=012" "apid="; do
  reset
  mkdir -p "$LOCK"
  printf 'id=ghost\nepoch=%s\nexpires=%s\nhost=old\n%s\n' "$(date +%s)" "$(( $(date +%s) + 60 ))" "$bad" > "$LOCK/owner"
  run status
  expect_contains "owner file '$bad': owner unreadable" "$OUT" "held id=unknown"
done
for bad in "apid=0" "apid=1"; do
  reset
  mkdir -p "$LOCK"
  printf 'id=ghost\nepoch=%s\nexpires=%s\nhost=old\n%s\n' "$(date +%s)" "$(( $(date +%s) + 60 ))" "$bad" > "$LOCK/owner"
  run status
  expect_contains "owner file '$bad': still readable" "$OUT" "held id=ghost"
  case "$OUT" in
    *" apid="*) fail "owner file '$bad': treated as an agent pid: $OUT" ;;
    *) ok "owner file '$bad': treated as none" ;;
  esac
done

# --- ancestor walk -----------------------------------------------------------
# An intermediate process between the claude ancestor and the script.
reset
cat > "$ROOT/mid.sh" <<'MID'
bash "$1" acquire --owner ivy --lease 600
rc=$?
true
exit $rc
MID
rm -f "$ROOT/claude.pid"
(
  unset REMOTE_TEST_LOCK_AGENT_PID
  # shellcheck disable=SC2016 # $$ and $N expand in the inner shell
  "$ROOT/claudebin/claude" -c 'echo $$ > "$1"; bash "$3" "$2"; rc=$?; true; exit $rc' claude "$ROOT/claude.pid" "$SCRIPT" "$ROOT/mid.sh" >/dev/null 2>"$ROOT/err"
)
RC=$?; ERR=$(cat "$ROOT/err"); track
expect_rc "claude ancestor behind an intermediate process: acquire" 0
cpid=$(cat "$ROOT/claude.pid" 2>/dev/null)
check "intermediate process: apid is the claude pid" "apid='$(owner_field apid)', want '$cpid'" apid_is "$cpid"

# Two nested claude ancestors: the nearest wins.
reset
mkdir -p "$ROOT/claudebin2"
ln -sf "$(command -v bash)" "$ROOT/claudebin2/claude"
cat > "$ROOT/inner.sh" <<'INNER'
echo $$ > "$2"
bash "$1" acquire --owner jane --lease 600
rc=$?
true
exit $rc
INNER
rm -f "$ROOT/outer.pid" "$ROOT/inner.pid"
(
  unset REMOTE_TEST_LOCK_AGENT_PID
  # shellcheck disable=SC2016 # $$ and $N expand in the inner shell
  "$ROOT/claudebin/claude" -c 'echo $$ > "$1"; "$2" "$3" "$4" "$5"; rc=$?; true; exit $rc' claude "$ROOT/outer.pid" "$ROOT/claudebin2/claude" "$ROOT/inner.sh" "$SCRIPT" "$ROOT/inner.pid" >/dev/null 2>"$ROOT/err"
)
RC=$?; ERR=$(cat "$ROOT/err"); track
expect_rc "nested claude ancestors: acquire" 0
opid=$(cat "$ROOT/outer.pid" 2>/dev/null)
ipid=$(cat "$ROOT/inner.pid" 2>/dev/null)
check "nested claude ancestors: apid is the inner claude" "apid='$(owner_field apid)', inner '$ipid', outer '$opid'" apid_is "$ipid"
inner_ne_outer() { [ -n "$ipid" ] && [ "$ipid" != "$opid" ]; }
check "nested claude ancestors: inner differs from outer" "inner and outer pids equal ('$ipid')" inner_ne_outer

# --- another user's pid counts as alive --------------------------------------
rootpid=""
for p in $(ps -U 0 -o pid= 2>/dev/null); do
  if [ "$p" -gt 1 ] && [ "$p" != "$$" ]; then rootpid=$p; break; fi
done
if [ -z "$rootpid" ]; then
  ok "other user's pid: skipped (no root-owned pid found)"
else
  reset
  REMOTE_TEST_LOCK_AGENT_PID=$rootpid run acquire --owner alice --lease 600
  expect_rc "other user's pid: acquire" 0
  check "other user's pid: apid recorded" "apid='$(owner_field apid)', want $rootpid" apid_is "$rootpid"
  okp=$(owner_field kpid)
  sleep 2
  check "other user's pid: keepalive still running after several beats" "keepalive $okp exited" is_keepalive "$okp"
fi

# --- no keepalive outlives the test ------------------------------------------
kill_keepalives
leaked=""
while read -r p; do
  gone_within 2 "$p" || leaked="$leaked $p"
done < <(sort -u "$KPIDS")
check "no keepalive processes leaked" "keepalives still running:$leaked" [ -z "$leaked" ]

echo
echo "Results: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
