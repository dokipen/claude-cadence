#!/usr/bin/env bash
# Tests for device-run.sh. mise, xcrun, adb, uname and pymobiledevice3 are
# PATH stubs controlled by files in $STUB_STATE, and the state and lock
# dirs are throwaway mktemp dirs, so no real device, simulator or lock is
# touched.
# Run from any directory:
#   bash skills/device-run/scripts/tests/test-device-run.sh

set -uo pipefail
umask 022

PASS=0
FAIL=0

ok()   { echo "PASS: $1"; PASS=$((PASS + 1)); }
fail() { echo "FAIL: $1"; FAIL=$((FAIL + 1)); }

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="$SCRIPT_DIR/../device-run.sh"
LOCK_SH="$SCRIPT_DIR/../../../remote-test/scripts/device-lock.sh"

ROOT="$(mktemp -d)"
KPIDS="$ROOT/kpids"
PGIDS="$ROOT/pgids"
: > "$KPIDS"
: > "$PGIDS"

export REMOTE_TEST_LOCK_DIR="$ROOT/locks"
export REMOTE_TEST_LOCK_POLL=0.1
export REMOTE_TEST_LOCK_BEAT=0.2
export DEVICE_RUN_STATE_DIR="$ROOT/state"
export DEVICE_RUN_POLL=0.1
export DEVICE_RUN_STOP_TIMEOUT=5
unset AGENTD_SESSION_ID REMOTE_TEST_LOCK_TTL REMOTE_TEST_LOCK_LEASE REMOTE_TEST_LOCK_GRACE REMOTE_TEST_DEVICE_CHECK DEVICE_RUN_LEASE DEV_DEVICE DEV_DEVICE_ID

# Track keepalive pids (from lock owner files) and run process groups
# (from the run file) so none outlives the test.
track() {
  local f
  for f in "$REMOTE_TEST_LOCK_DIR"/*/owner; do
    [ -f "$f" ] && sed -n 's/^kpid=//p' "$f" >> "$KPIDS"
  done
  [ -f "$DEVICE_RUN_STATE_DIR/run" ] && sed -n 's/^pid=//p' "$DEVICE_RUN_STATE_DIR/run" >> "$PGIDS"
  return 0
}
is_keepalive() { ps -p "$1" -o command= 2>/dev/null | grep -q '_keepalive'; }
group_alive() {
  ps -A -o pgid= -o stat= 2>/dev/null |
    awk -v g="$1" '$1 == g && $2 !~ /^Z/ { found = 1 } END { exit !found }'
}
cleanup_procs() {
  local p
  track
  while read -r p; do
    [ -n "$p" ] && group_alive "$p" && kill -KILL -- "-$p" 2>/dev/null
  done < <(sort -u "$PGIDS")
  while read -r p; do
    [ -n "$p" ] && is_keepalive "$p" && kill "$p" 2>/dev/null
  done < <(sort -u "$KPIDS")
  return 0
}
trap 'cleanup_procs; rm -rf "$ROOT"' EXIT

# --- stubs ------------------------------------------------------------------
export STUB_STATE="$ROOT/stubstate"
FAKE_BIN="$ROOT/fakebin"
mkdir -p "$STUB_STATE" "$FAKE_BIN"

# mise: "tasks ls --json" prints the fixture named in $STUB_STATE/tasks
# (local, global, none); "run dev:device" records its env, then dies (when
# $STUB_STATE/run is "die") or prints a ready line and runs until killed;
# "exec --" runs the rest.
cat > "$FAKE_BIN/mise" <<'STUB'
#!/usr/bin/env bash
case "$1 ${2:-}" in
  "tasks ls")
    case "$(cat "$STUB_STATE/tasks" 2>/dev/null || echo local)" in
      local)  echo '[{"name":"build","global":false},{"name":"dev:device","global":false}]' ;;
      global) echo '[{"name":"dev:device","global":true}]' ;;
      none)   echo '[{"name":"verify","global":false}]' ;;
    esac ;;
  "run dev:device")
    printf 'DEV_DEVICE=%s\nDEV_DEVICE_ID=%s\nset=%s\n' "${DEV_DEVICE:-}" "${DEV_DEVICE_ID:-}" "${DEV_DEVICE_ID+yes}" > "$STUB_STATE/run.env"
    echo "building for $DEV_DEVICE"
    if [ "$(cat "$STUB_STATE/run" 2>/dev/null)" = die ]; then
      echo "build failed: boom"
      exit 1
    fi
    sleep 0.3
    echo "READY: hot reload on"
    while :; do sleep 0.2; done ;;
  "exec --")
    shift 2
    exec "$@" ;;
  *) exit 64 ;;
esac
STUB

# xcrun: simctl help / io <udid> screenshot <out>; devicectl help / list
# devices --json-output F (paired iPhone unless $STUB_STATE/xcrun says
# otherwise, as in test-device-lock.sh).
cat > "$FAKE_BIN/xcrun" <<'STUB'
#!/usr/bin/env bash
mode=$(cat "$STUB_STATE/xcrun" 2>/dev/null || echo paired)
case "$1 ${2:-}" in
  "simctl help") [ "$mode" = nosimctl ] && exit 1; exit 0 ;;
  "devicectl help") [ "$mode" = nodevicectl ] && exit 1; exit 0 ;;
  "simctl io")
    printf '%s\n' "$*" > "$STUB_STATE/simctl.args"
    printf '\211PNG\r\n\032\nfake-sim' > "$5"
    exit 0 ;;
esac
out="" prev=""
for a; do [ "$prev" = --json-output ] && out="$a"; prev="$a"; done
[ "$1 $2 $3" = "devicectl list devices" ] && [ -n "$out" ] || exit 64
case "$mode" in
  paired) echo '{"result":{"devices":[{"hardwareProperties":{"platform":"iOS"},"connectionProperties":{"pairingState":"paired","tunnelState":"connected"}}]}}' > "$out" ;;
  *) echo '{"result":{"devices":[]}}' > "$out" ;;
esac
STUB

# adb: version; devices (state in $STUB_STATE/adb: device, none, ...);
# [-s SERIAL] exec-out screencap -p.
cat > "$FAKE_BIN/adb" <<'STUB'
#!/usr/bin/env bash
if [ "${1:-}" = -s ]; then echo "$2" > "$STUB_STATE/adb.serial"; shift 2; fi
case "${1:-}" in
  version) echo "Android Debug Bridge version 1.0.41"; exit 0 ;;
  devices)
    state=$(cat "$STUB_STATE/adb" 2>/dev/null || echo device)
    echo "List of devices attached"
    [ "$state" = none ] || printf 'emulator-5554\t%s\n' "$state"
    echo ;;
  exec-out) printf '\211PNG\r\n\032\nfake-android' ;;
  *) exit 1 ;;
esac
STUB

cat > "$FAKE_BIN/uname" <<'STUB'
#!/usr/bin/env bash
cat "$STUB_STATE/uname" 2>/dev/null || echo Darwin
STUB

cat > "$FAKE_BIN/pymobiledevice3" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" > "$STUB_STATE/pmd3.args"
for out; do :; done
printf '\211PNG\r\n\032\nfake-iphone' > "$out"
STUB
chmod +x "$FAKE_BIN"/*
export PATH="$FAKE_BIN:$PATH"

stub() { printf '%s\n' "$2" > "$STUB_STATE/$1"; }

reset() {
  bash "$SCRIPT" stop >/dev/null 2>&1
  cleanup_procs
  rm -rf "$REMOTE_TEST_LOCK_DIR" "$DEVICE_RUN_STATE_DIR"
  rm -f "$STUB_STATE"/*
}

# run ARGS... : runs the script, setting RC, OUT and ERR.
run() {
  OUT=$(bash "$SCRIPT" "$@" 2>"$ROOT/err")
  RC=$?
  ERR=$(cat "$ROOT/err")
  track
}

expect_rc() {
  if [ "$RC" -eq "$2" ]; then ok "$1: exit $2"; else fail "$1: exit $RC, want $2 (stdout: $OUT; stderr: $ERR)"; fi
}

expect_contains() {
  case "$2" in
    *"$3"*) ok "$1" ;;
    *) fail "$1: '$2' does not contain '$3'" ;;
  esac
}

check() {
  local pass="$1" failmsg="$2"
  shift 2
  if "$@"; then ok "$pass"; else fail "$failmsg"; fi
}

lock_owner() { sed -n 's/^id=//p' "$REMOTE_TEST_LOCK_DIR/$1/owner" 2>/dev/null; }
run_field() { sed -n "s/^$1=//p" "$DEVICE_RUN_STATE_DIR/run" 2>/dev/null; }
env_field() { sed -n "s/^$1=//p" "$STUB_STATE/run.env" 2>/dev/null; }
is_png() { [ "$(head -c 8 "$1" | od -An -tx1 | tr -d ' \n')" = 89504e470d0a1a0a ]; }

# gone_within SECS PGID: true once the process group is empty.
gone_within() {
  local i=0 n=$(( $1 * 10 ))
  while [ "$i" -lt "$n" ]; do
    group_alive "$2" || return 0
    sleep 0.1
    i=$((i + 1))
  done
  ! group_alive "$2"
}

# --- usage ------------------------------------------------------------------
reset
run check --device watch-os
expect_rc "invalid device" 2
run start --target 'bad id;rm'
expect_rc "invalid target" 2
run start --settle 1x
expect_rc "non-numeric --settle" 2
run wait
expect_rc "wait without --pattern" 2
run bogus
expect_rc "unknown command" 2

# --- no mise ----------------------------------------------------------------
if [ -x /usr/bin/mise ] || [ -x /bin/mise ]; then
  echo "SKIP: no-mise test (mise is installed in /usr/bin or /bin)"
else
  NOMISE_BIN="$ROOT/nomise"
  mkdir -p "$NOMISE_BIN"
  for t in xcrun adb uname; do ln -s "$FAKE_BIN/$t" "$NOMISE_BIN/$t"; done
  OUT=$(PATH="$NOMISE_BIN:/usr/bin:/bin" bash "$SCRIPT" check 2>"$ROOT/err"); RC=$?; ERR=$(cat "$ROOT/err")
  expect_rc "no mise" 3
  expect_contains "no mise: message" "$ERR" "NO MISE"
fi

# --- dev:device task ----------------------------------------------------------
reset
stub tasks none
run check
expect_rc "no dev:device task" 4
expect_contains "no dev:device task: message" "$ERR" "NO DEV:DEVICE TASK"
expect_contains "no dev:device task: names the contract" "$ERR" "task-contract.md"
stub tasks global
run check
expect_rc "global-only dev:device task" 4
stub tasks none
run start --settle 0
expect_rc "start without dev:device task" 4
check "start without task leaves no run" "run file left" [ ! -e "$DEVICE_RUN_STATE_DIR/run" ]
stub tasks local
run check
expect_rc "check with dev:device task" 0
check "check prints ok" "check printed '$OUT'" [ "$OUT" = "ok device=ios-simulator" ]

# --- capability ---------------------------------------------------------------
reset
stub uname Linux
run check --device ios-simulator
expect_rc "Linux host lacks ios-simulator" 69
expect_contains "no capability: message" "$ERR" "NO CAPABILITY"
expect_contains "no capability: names remote-test" "$ERR" "remote-test"
expect_contains "no capability: names the device" "$ERR" "--device ios-simulator"
run start --device ios-device --settle 0
expect_rc "Linux host lacks ios-device (start)" 69
check "no capability: no lock taken" "lock left" [ ! -e "$REMOTE_TEST_LOCK_DIR/ios-device" ]
stub uname Darwin
stub xcrun nosimctl
run check
expect_rc "no simctl" 69
stub xcrun paired
run check --device android-device
expect_rc "android check with adb" 0

# --- simulator happy path -----------------------------------------------------
reset
run screenshot
expect_rc "screenshot without a run" 1
run start --settle 1
expect_rc "simulator start" 0
expect_contains "start prints started line" "$OUT" "started device=ios-simulator pid="
pid=$(run_field pid)
check "run is live" "pid $pid not running" group_alive "$pid"
check "simulator takes no lock" "lock dir has entries" [ -z "$(ls "$REMOTE_TEST_LOCK_DIR" 2>/dev/null)" ]
check "DEV_DEVICE passed" "DEV_DEVICE=$(env_field DEV_DEVICE)" [ "$(env_field DEV_DEVICE)" = ios-simulator ]
check "DEV_DEVICE_ID unset without --target" "DEV_DEVICE_ID set=$(env_field set)" [ -z "$(env_field set)" ]

run start --settle 0
expect_rc "double start refused" 1
expect_contains "double start: message" "$ERR" "already live"

run wait --pattern 'READY: hot (reload|restart)' --timeout 10
expect_rc "wait for ready line" 0
run wait --pattern 'never-printed' --timeout 1
expect_rc "wait timeout" 124

run status
expect_rc "status" 0
expect_contains "status running" "$OUT" "running device=ios-simulator pid=$pid"
expect_contains "status lock n/a" "$OUT" "lock=n/a"
run logs --lines 5
expect_contains "logs show output" "$OUT" "READY"

run screenshot
expect_rc "simulator screenshot" 0
shot=$(printf '%s\n' "$OUT" | tail -n 1)
check "screenshot path is absolute" "path '$shot'" [ "${shot#/}" != "$shot" ]
check "screenshot file is a PNG" "no PNG at '$shot'" is_png "$shot"
expect_contains "screenshot in state dir" "$shot" "$DEVICE_RUN_STATE_DIR/screenshots/"
expect_contains "simctl uses booted by default" "$(cat "$STUB_STATE/simctl.args")" "simctl io booted screenshot"
run screenshot --out "$ROOT/out/shot.png"
expect_rc "screenshot --out" 0
check "screenshot --out path printed" "printed '$OUT'" [ "$(printf '%s\n' "$OUT" | tail -n 1)" = "$ROOT/out/shot.png" ]

run stop
expect_rc "simulator stop" 0
check "process group gone after stop" "group $pid still running" gone_within 3 "$pid"
check "run state cleared" "run file left" [ ! -e "$DEVICE_RUN_STATE_DIR/run" ]
check "screenshots kept" "screenshot removed" [ -f "$shot" ]
run status
check "status stopped" "status printed '$OUT'" [ "$OUT" = stopped ]
run stop
expect_rc "stop is idempotent" 0
run logs
expect_rc "logs after stop show the last log" 0
run wait --pattern READY --timeout 1
expect_rc "wait without a live run" 1

# --- --target passes DEV_DEVICE_ID ---------------------------------------------
reset
run start --target ABCD-1234 --settle 0
expect_rc "start with --target" 0
check "DEV_DEVICE_ID passed" "DEV_DEVICE_ID=$(env_field DEV_DEVICE_ID)" [ "$(env_field DEV_DEVICE_ID)" = ABCD-1234 ]
run screenshot
expect_contains "simctl uses the target" "$(cat "$STUB_STATE/simctl.args")" "simctl io ABCD-1234 screenshot"
run stop

# --- run dies after start ------------------------------------------------------
reset
run start --settle 0
pid=$(run_field pid)
kill -KILL -- "-$pid" 2>/dev/null
gone_within 3 "$pid" >/dev/null
run wait --pattern 'never-printed' --timeout 5
expect_rc "wait on a dead run" 1
run start --settle 0
expect_rc "start after a dead run clears stale state" 0
run stop

# --- android happy path: lock taken and released --------------------------------
reset
run start --device android-device --target emulator-5554 --settle 1 --lease 120
expect_rc "android start" 0
pid=$(run_field pid)
owner=$(run_field owner)
check "android takes the lock" "no android lock" [ -d "$REMOTE_TEST_LOCK_DIR/android-device" ]
check "lock owner is the run's owner" "lock owner '$(lock_owner android-device)' run owner '$owner'" [ "$(lock_owner android-device)" = "${owner:-none}" ]
check "generated owner persisted" "owner-id missing" [ "$(cat "$DEVICE_RUN_STATE_DIR/owner-id")" = "$owner" ]
run status
expect_contains "status shows the lock" "$OUT" "lock=held id=$owner"
run renew
expect_rc "android renew" 0
run screenshot
expect_rc "android screenshot" 0
check "android screenshot is a PNG" "no PNG" is_png "$(printf '%s\n' "$OUT" | tail -n 1)"
check "adb gets -s target" "adb serial $(cat "$STUB_STATE/adb.serial" 2>/dev/null)" [ "$(cat "$STUB_STATE/adb.serial" 2>/dev/null)" = emulator-5554 ]
run stop
expect_rc "android stop" 0
check "android stop releases the lock" "lock left" [ ! -e "$REMOTE_TEST_LOCK_DIR/android-device" ]
check "android process gone" "group $pid running" gone_within 3 "$pid"

# --- AGENTD_SESSION_ID is the owner -------------------------------------------
reset
OUT=$(AGENTD_SESSION_ID=sess-42 bash "$SCRIPT" start --device android-device --settle 0 2>"$ROOT/err"); RC=$?; ERR=$(cat "$ROOT/err"); track
expect_rc "android start in a session" 0
check "session id owns the lock" "owner $(lock_owner android-device)" [ "$(lock_owner android-device)" = sess-42 ]
run stop
check "stop from another shell releases the session's lock" "lock left" [ ! -e "$REMOTE_TEST_LOCK_DIR/android-device" ]

# --- phone not attached -----------------------------------------------------------
reset
stub adb none
run start --device android-device --settle 0
expect_rc "phone not attached" 69
expect_contains "not attached: device-lock message" "$ERR" "NOT ATTACHED"
expect_contains "not attached: names remote-test" "$ERR" "remote-test"
check "not attached: no lock left" "lock left" [ ! -e "$REMOTE_TEST_LOCK_DIR/android-device" ]
check "not attached: no run" "run file left" [ ! -e "$DEVICE_RUN_STATE_DIR/run" ]

# --- busy ---------------------------------------------------------------------------
reset
bash "$LOCK_SH" acquire --device android-device --owner someone-else >/dev/null 2>&1
track
run start --device android-device --wait 0 --settle 0
expect_rc "phone busy" 75
expect_contains "busy: message" "$ERR" "BUSY"
check "busy: lock still the other owner's" "owner $(lock_owner android-device)" [ "$(lock_owner android-device)" = someone-else ]
check "busy: no run" "run file left" [ ! -e "$DEVICE_RUN_STATE_DIR/run" ]
run stop
check "stop leaves another owner's lock" "lock removed" [ "$(lock_owner android-device)" = someone-else ]
bash "$LOCK_SH" release --device android-device --owner someone-else >/dev/null 2>&1

# --- task dies during settle -----------------------------------------------------
reset
stub run die
run start --device android-device --settle 2
expect_rc "task dies during settle" 1
expect_contains "died: log tail shown" "$ERR" "build failed: boom"
check "died: lock released" "lock left" [ ! -e "$REMOTE_TEST_LOCK_DIR/android-device" ]
check "died: run state cleared" "run file left" [ ! -e "$DEVICE_RUN_STATE_DIR/run" ]

# --- phone screenshot needs our lock ----------------------------------------------
reset
run start --device android-device --settle 0
expect_rc "android start (lock check)" 0
bash "$LOCK_SH" release --device android-device --force >/dev/null 2>&1
run screenshot
expect_rc "screenshot without our lock refused" 1
expect_contains "screenshot refused: message" "$ERR" "lock is not held"
run stop
expect_rc "stop after losing the lock" 0

# --- ios-device -------------------------------------------------------------------
reset
run start --device ios-device --target 00008110-ABC --settle 0
expect_rc "ios-device start" 0
check "ios-device takes the lock" "no ios lock" [ -d "$REMOTE_TEST_LOCK_DIR/ios-device" ]
run screenshot
expect_rc "ios-device screenshot via pymobiledevice3" 0
check "ios-device screenshot is a PNG" "no PNG" is_png "$(printf '%s\n' "$OUT" | tail -n 1)"
expect_contains "pymobiledevice3 args" "$(cat "$STUB_STATE/pmd3.args")" "developer dvt screenshot --udid 00008110-ABC"
NOTOOL_BIN="$ROOT/notool"
mkdir -p "$NOTOOL_BIN"
for t in mise xcrun adb uname; do ln -sf "$FAKE_BIN/$t" "$NOTOOL_BIN/$t"; done
OUT=$(PATH="$NOTOOL_BIN:/usr/bin:/bin" bash "$SCRIPT" screenshot 2>"$ROOT/err"); RC=$?; ERR=$(cat "$ROOT/err")
if command -v idevicescreenshot >/dev/null 2>&1 && [ "$(command -v idevicescreenshot)" = /usr/bin/idevicescreenshot ]; then
  echo "SKIP: no-screenshot-tool test (idevicescreenshot in /usr/bin)"
else
  expect_rc "ios-device without a screenshot tool" 69
  expect_contains "no tool: names both tools" "$ERR" "pymobiledevice3 nor idevicescreenshot"
fi
run stop
check "ios-device stop releases the lock" "lock left" [ ! -e "$REMOTE_TEST_LOCK_DIR/ios-device" ]

# --- nothing leaked ----------------------------------------------------------------
reset
sleep 0.5
leaked=""
while read -r p; do
  [ -n "$p" ] && group_alive "$p" && leaked="$leaked group:$p"
done < <(sort -u "$PGIDS")
while read -r p; do
  [ -n "$p" ] && is_keepalive "$p" && leaked="$leaked keepalive:$p"
done < <(sort -u "$KPIDS")
check "no run or keepalive processes leaked" "still running:$leaked" [ -z "$leaked" ]

# --- no stack-specific commands in the skill's scripts ---------------------------
hits=$(grep -nEi 'flutter|xcodebuild|npx|expo([^r]|$)|gradle|react-native' "$SCRIPT" || true)
check "device-run.sh has no stack-specific build/run commands" "found: $hits" [ -z "$hits" ]

echo
echo "Results: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
