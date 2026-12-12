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
XPIDS="$ROOT/xpids"
: > "$KPIDS"
: > "$PGIDS"
: > "$XPIDS"

export REMOTE_TEST_LOCK_DIR="$ROOT/locks"
export REMOTE_TEST_LOCK_POLL=0.1
export REMOTE_TEST_LOCK_BEAT=0.2
export DEVICE_RUN_STATE_DIR="$ROOT/state"
export DEVICE_RUN_POLL=0.1
export DEVICE_RUN_STOP_TIMEOUT=5
unset AGENTD_SESSION_ID REMOTE_TEST_LOCK_TTL REMOTE_TEST_LOCK_LEASE REMOTE_TEST_LOCK_GRACE REMOTE_TEST_DEVICE_CHECK DEVICE_RUN_LEASE DEV_DEVICE DEV_DEVICE_ID

# This host's phone allow-list: the stub phones are declared.
export REMOTE_TEST_PHONES_FILE="$ROOT/phones.tsv"
printf 'android\temulator-5554\tStub Pixel 8a\nios\t00008110-ABC\tStub iPhone 14\n' > "$REMOTE_TEST_PHONES_FILE"
chmod 644 "$REMOTE_TEST_PHONES_FILE"

export STUB_STATE="$ROOT/stubstate"
FAKE_BIN="$ROOT/fakebin"
mkdir -p "$STUB_STATE" "$FAKE_BIN"

# Track keepalive pids (from lock owner files), run process groups (from
# the run file) and stray children (from the stub) so none outlives the
# test.
track() {
  local f
  for f in "$REMOTE_TEST_LOCK_DIR"/*/owner; do
    [ -f "$f" ] && sed -n 's/^kpid=//p' "$f" >> "$KPIDS"
  done
  [ -f "$DEVICE_RUN_STATE_DIR/run" ] && sed -n 's/^pid=//p' "$DEVICE_RUN_STATE_DIR/run" >> "$PGIDS"
  for f in "$STUB_STATE/child.pid" "$STUB_STATE/task.pid"; do
    [ -f "$f" ] && cat "$f" >> "$XPIDS"
  done
  return 0
}
alive() { local s; s=$(ps -p "$1" -o stat= 2>/dev/null | tr -d ' '); [ -n "$s" ] && [ "${s#Z}" = "$s" ]; }
group_alive() {
  ps -A -o pgid= -o stat= 2>/dev/null |
    awk -v g="$1" '$1 == g && $2 !~ /^Z/ { found = 1 } END { exit !found }'
}
# leftovers: one ps snapshot; prints "group PGID", "pid PID" and
# "keepalive PID" for each tracked process still alive (pids above 1 only).
leftovers() {
  ps -A -o pid= -o pgid= -o stat= -o command= 2>/dev/null |
    awk -v gf="$PGIDS" -v xf="$XPIDS" -v kf="$KPIDS" '
      BEGIN {
        while ((getline l < gf) > 0) if (l ~ /^[0-9]+$/ && l > 1) g[l] = 1
        while ((getline l < xf) > 0) if (l ~ /^[0-9]+$/ && l > 1) x[l] = 1
        while ((getline l < kf) > 0) if (l ~ /^[0-9]+$/ && l > 1) k[l] = 1
      }
      $3 ~ /^Z/ { next }
      ($2 in g) && !(("group " $2) in seen) { seen["group " $2] = 1; print "group " $2 }
      ($1 in x) { print "pid " $1 }
      ($1 in k) && /_keepalive/ { print "keepalive " $1 }'
}
cleanup_procs() {
  local kind p
  track
  while read -r kind p; do
    case "$kind" in
      group) kill -KILL -- "-$p" 2>/dev/null ;;
      pid) kill -KILL "$p" 2>/dev/null ;;
      keepalive) kill "$p" 2>/dev/null ;;
    esac
  done < <(leftovers)
  return 0
}
trap 'cleanup_procs; rm -rf "$ROOT"' EXIT

# --- stubs ------------------------------------------------------------------

# mise: "tasks ls --json" prints the fixture named in $STUB_STATE/tasks
# (local, global, none); "exec --" runs the rest; "run dev:device" records
# its env and pid, then acts by $STUB_STATE/run:
#   (default)   prints noise (an escape sequence, a 600-char line), a ready
#               line, and runs until killed
#   die         exits 1 at once
#   trapterm    on TERM writes $STUB_STATE/termed and exits
#   ignoreterm  ignores TERM
#   orphan      leaves a sleeping child behind and exits at once
#   orphanlate  prints the ready line, leaves a child behind, exits after 0.5s
cat > "$FAKE_BIN/mise" <<'STUB'
#!/usr/bin/env bash
case "$1 ${2:-}" in
  "tasks ls")
    case "$(cat "$STUB_STATE/tasks" 2>/dev/null || echo local)" in
      local)  echo '[{"name":"build","global":false},{"name":"dev:device","global":false}]' ;;
      global) echo '[{"name":"dev:device","global":true}]' ;;
      none)   echo '[{"name":"verify","global":false}]' ;;
    esac ;;
  "exec --")
    shift 2
    exec "$@" ;;
  "run dev:device")
    echo "$$" > "$STUB_STATE/task.pid"
    printf 'DEV_DEVICE=%s\nDEV_DEVICE_ID=%s\nset=%s\n' "${DEV_DEVICE:-}" "${DEV_DEVICE_ID:-}" "${DEV_DEVICE_ID+yes}" > "$STUB_STATE/run.env"
    echo "building for $DEV_DEVICE"
    case "$(cat "$STUB_STATE/run" 2>/dev/null)" in
      die) echo "build failed: boom"; exit 1 ;;
      trapterm)
        trap 'touch "$STUB_STATE/termed"; exit 0' TERM
        echo "READY: hot reload on"
        while :; do sleep 0.1 & wait $!; done ;;
      ignoreterm)
        trap '' TERM
        echo "READY: hot reload on"
        while :; do sleep 0.1; done ;;
      orphan)
        sleep 30 &
        echo "$!" > "$STUB_STATE/child.pid"
        exit 0 ;;
      orphanlate)
        echo "READY: hot reload on"
        sleep 30 &
        echo "$!" > "$STUB_STATE/child.pid"
        sleep 0.5
        exit 0 ;;
    esac
    printf 'color \033[31mred\033[0m bell\007 c1\302\233[1m end\n'
    printf 'split a\302\001\233b end\n'
    head -c 600 /dev/zero | tr '\0' L
    echo
    echo "READY: hot reload on"
    while :; do sleep 0.2; done ;;
  *) exit 64 ;;
esac
STUB

# xcrun: simctl help / io <udid> screenshot <out> (junk instead of a PNG
# when $STUB_STATE/shot is "junk"); devicectl help / list devices
# --json-output F (a paired iPhone, as in test-device-lock.sh).
cat > "$FAKE_BIN/xcrun" <<'STUB'
#!/usr/bin/env bash
mode=$(cat "$STUB_STATE/xcrun" 2>/dev/null || echo paired)
case "$1 ${2:-}" in
  "simctl help") [ "$mode" = nosimctl ] && exit 1; exit 0 ;;
  "devicectl help") exit 0 ;;
  "simctl io")
    printf '%s\n' "$*" > "$STUB_STATE/simctl.args"
    for out; do :; done
    if [ "$(cat "$STUB_STATE/shot" 2>/dev/null)" = slow ]; then
      dirname "$out" > "$STUB_STATE/simctl.started"
      sleep 1
    fi
    if [ "$(cat "$STUB_STATE/shot" 2>/dev/null)" = junk ]; then
      echo "not a png" > "$out"
    else
      printf '\211PNG\r\n\032\nfake-sim' > "$out"
    fi
    exit 0 ;;
esac
out="" prev=""
for a; do [ "$prev" = --json-output ] && out="$a"; prev="$a"; done
[ "$1 $2 $3" = "devicectl list devices" ] && [ -n "$out" ] || exit 64
echo '{"result":{"devices":[{"hardwareProperties":{"platform":"iOS","udid":"00008110-ABC"},"connectionProperties":{"pairingState":"paired","tunnelState":"connected"}}]}}' > "$out"
STUB

# adb: version; devices (state in $STUB_STATE/adb: device, none, or list:
# the lines in $STUB_STATE/adbdevs);
# [-s SERIAL] exec-out screencap -p.
cat > "$FAKE_BIN/adb" <<'STUB'
#!/usr/bin/env bash
if [ "${1:-}" = -s ]; then echo "$2" > "$STUB_STATE/adb.serial"; shift 2; fi
case "${1:-}" in
  version) echo "Android Debug Bridge version 1.0.41"; exit 0 ;;
  devices)
    state=$(cat "$STUB_STATE/adb" 2>/dev/null || echo device)
    echo "List of devices attached"
    if [ "$state" = list ]; then
      cat "$STUB_STATE/adbdevs"
    elif [ "$state" != none ]; then
      printf 'emulator-5554\t%s\n' "$state"
    fi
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
lock_lease() {
  local e x
  e=$(sed -n 's/^epoch=//p' "$REMOTE_TEST_LOCK_DIR/$1/owner" 2>/dev/null)
  x=$(sed -n 's/^expires=//p' "$REMOTE_TEST_LOCK_DIR/$1/owner" 2>/dev/null)
  [ -n "$e" ] && [ -n "$x" ] && echo $((x - e))
}
run_field() { sed -n "s/^$1=//p" "$DEVICE_RUN_STATE_DIR/run" 2>/dev/null; }
env_field() { sed -n "s/^$1=//p" "$STUB_STATE/run.env" 2>/dev/null; }
is_png() { [ "$(head -c 8 "$1" 2>/dev/null | od -An -tx1 | tr -d ' \n')" = 89504e470d0a1a0a ]; }
has_ctrl() { printf '%s' "$1" | LC_ALL=C grep -q "$(printf '[\001-\010\033\177]')" || has_c1 "$1"; }
has_c1() { printf '%s' "$1" | LC_ALL=C grep -q "$(printf '\302[\200-\237]')"; }
max_len() { printf '%s\n' "$1" | awk '{ if (length($0) > m) m = length($0) } END { print m + 0 }'; }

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
# pid_gone_within SECS PID
pid_gone_within() {
  local i=0 n=$(( $1 * 10 ))
  while [ "$i" -lt "$n" ]; do
    alive "$2" || return 0
    sleep 0.1
    i=$((i + 1))
  done
  ! alive "$2"
}
# wait_for SECS FILE: true once FILE exists.
wait_for() {
  local i=0 n=$(( $1 * 10 ))
  while [ "$i" -lt "$n" ]; do
    [ -e "$2" ] && return 0
    sleep 0.1
    i=$((i + 1))
  done
  [ -e "$2" ]
}
# perm_of PATH: its mode string, e.g. drwx------ (from ls; names are ours).
# shellcheck disable=SC2012
perm_of() { ls -ld "$1" 2>/dev/null | cut -c1-10; }
no_ctrl() { ! has_ctrl "$1"; }
lock_live() { bash "$LOCK_SH" status --device "$1" 2>/dev/null | grep -q 'stale=no'; }
shot_tmps() { find "$1" -maxdepth 1 -name '.device-run-shot.*' 2>/dev/null; }

# --- usage ------------------------------------------------------------------
reset
run --help
expect_rc "--help" 0
expect_contains "--help prints usage on stdout" "$OUT" "Usage:"
run start -h
expect_rc "start -h" 0
run check --device watch-os
expect_rc "invalid device" 2
run start --target 'bad id;rm'
expect_rc "invalid target" 2
run start --target -s
expect_rc "target starting with -" 2
run start --settle 1x
expect_rc "non-numeric --settle" 2
run wait
expect_rc "wait without --pattern" 2
run bogus
expect_rc "unknown command" 2
t0=$(date +%s)
run wait --pattern 'a[' --timeout 30
expect_rc "invalid regex" 2
check "invalid regex fails fast" "took $(( $(date +%s) - t0 ))s" [ $(( $(date +%s) - t0 )) -le 2 ]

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

# --- state dir ------------------------------------------------------------------
reset
mkdir -p "$ROOT/realstate"
ln -s "$ROOT/realstate" "$ROOT/statelink"
OUT=$(DEVICE_RUN_STATE_DIR="$ROOT/statelink" bash "$SCRIPT" status 2>"$ROOT/err"); RC=$?; ERR=$(cat "$ROOT/err")
expect_rc "symlinked state dir refused" 1
expect_contains "symlinked state dir: message" "$ERR" "symlink"
mkdir -p "$DEVICE_RUN_STATE_DIR"
chmod 755 "$DEVICE_RUN_STATE_DIR"
run status
check "existing state dir made 700" "mode $(perm_of "$DEVICE_RUN_STATE_DIR")" [ "$(perm_of "$DEVICE_RUN_STATE_DIR")" = drwx------ ]

# --- simulator happy path -----------------------------------------------------
reset
run screenshot
expect_rc "screenshot without a run" 1
export DEV_DEVICE_ID=stale-from-caller
run start --settle 0
unset DEV_DEVICE_ID
expect_rc "simulator start" 0
expect_contains "start prints started line" "$OUT" "started device=ios-simulator pid="
pid=$(run_field pid)
check "run is live" "pid $pid not running" group_alive "$pid"
check "run file records an identity" "no ident" [ -n "$(run_field ident)" ]
check "simulator takes no lock" "lock dir has entries" [ -z "$(ls "$REMOTE_TEST_LOCK_DIR" 2>/dev/null)" ]
check "DEV_DEVICE passed" "DEV_DEVICE=$(env_field DEV_DEVICE)" [ "$(env_field DEV_DEVICE)" = ios-simulator ]
check "caller's DEV_DEVICE_ID unset without --target" "DEV_DEVICE_ID set=$(env_field set) value=$(env_field DEV_DEVICE_ID)" [ -z "$(env_field set)" ]
log=$(run_field log)
check "log file is private" "mode $(perm_of "$log")" [ "$(perm_of "$log")" = -rw------- ]

run start --settle 0
expect_rc "double start refused" 1
expect_contains "double start: message" "$ERR" "already in progress or live run"

run wait --pattern 'READY: hot (reload|restart)' --timeout 10
expect_rc "wait for ready line" 0
run wait --pattern 'color' --timeout 5
expect_rc "wait matches the noisy line" 0
check "matched line has no control characters" "matched line: $OUT" no_ctrl "$OUT"
run wait --pattern 'split a' --timeout 5
expect_rc "wait matches a C1 pair split by a C0 byte" 0
check "matched: C0 removal does not join a C1 pair" "matched line: $OUT" no_ctrl "$OUT"
expect_contains "matched: split pair fully removed" "$OUT" "split ab end"
run wait --pattern 'never-printed' --timeout 1
expect_rc "wait timeout" 124

run status
expect_rc "status" 0
expect_contains "status running" "$OUT" "running device=ios-simulator pid=$pid"
expect_contains "status lock n/a" "$OUT" "lock=n/a"
run logs --lines 3
expect_contains "logs show output" "$OUT" "READY"
check "logs --lines 3 prints at most 3 lines" "$(printf '%s\n' "$OUT" | wc -l | tr -d ' ') lines" [ "$(printf '%s\n' "$OUT" | wc -l | tr -d ' ')" -le 3 ]
run logs
check "logs strip control characters" "logs: $OUT" no_ctrl "$OUT"
check "logs: C0 removal does not join a C1 pair" "logs: $(printf '%s\n' "$OUT" | grep split)" [ "$(printf '%s\n' "$OUT" | grep '^split')" = "split ab end" ]
check "logs cut long lines to 500" "longest line $(max_len "$OUT")" [ "$(max_len "$OUT")" -le 500 ]
expect_contains "logs keep the text around escapes" "$OUT" "color [31mred[0m bell c1[1m end"

run screenshot
expect_rc "simulator screenshot" 0
shot=$(printf '%s\n' "$OUT" | tail -n 1)
check "screenshot path is absolute" "path '$shot'" [ "${shot#/}" != "$shot" ]
check "screenshot file is a PNG" "no PNG at '$shot'" is_png "$shot"
check "screenshot file is private" "mode $(perm_of "$shot")" [ "$(perm_of "$shot")" = -rw------- ]
expect_contains "screenshot in state dir" "$shot" "/screenshots/"
expect_contains "simctl uses booted by default" "$(cat "$STUB_STATE/simctl.args")" "simctl io booted screenshot"
check "no temp dirs left beside screenshots" "left: $(shot_tmps "${shot%/*}")" [ -z "$(shot_tmps "${shot%/*}")" ]
check "no temp dirs left in the state tmp dir" "left: $(shot_tmps "$DEVICE_RUN_STATE_DIR/tmp")" [ -z "$(shot_tmps "$DEVICE_RUN_STATE_DIR/tmp")" ]
stub shot slow
bash "$SCRIPT" screenshot --out "$DEVICE_RUN_STATE_DIR/sig.png" >/dev/null 2>&1 &
sp=$!
wait_for 3 "$STUB_STATE/simctl.started"
captmp=$(cat "$STUB_STATE/simctl.started" 2>/dev/null)
kill -TERM "$sp" 2>/dev/null
wait "$sp"
src=$?
rm -f "$STUB_STATE/shot"
check "screenshot temp dir is under the state dir (same file system)" "temp dir '$captmp'" [ "${captmp#"$DEVICE_RUN_STATE_DIR"/tmp/}" != "$captmp" ]
check "TERM during screenshot exits 143" "exit $src" [ "$src" = 143 ]
check "TERM during screenshot removes the temp dir" "left: $captmp" [ ! -e "$captmp" ]
check "TERM during screenshot leaves no target" "target written" [ ! -e "$DEVICE_RUN_STATE_DIR/sig.png" ]
run screenshot --out "$DEVICE_RUN_STATE_DIR/out/shot.png"
expect_rc "screenshot --out in state dir" 0
check "screenshot --out path printed" "printed '$OUT'" is_png "$(printf '%s\n' "$OUT" | tail -n 1)"

# --out confinement and refusal
mkdir -p "$ROOT/outside"
run screenshot --out "$ROOT/outside/x.png"
expect_rc "--out outside worktree and state dir" 2
check "--out outside: nothing written" "file written" [ ! -e "$ROOT/outside/x.png" ]
run screenshot --out "$ROOT/outside2/new/x.png"
expect_rc "--out outside (new dirs)" 2
check "--out outside: no dirs created" "dir created" [ ! -e "$ROOT/outside2" ]
run screenshot --out "$DEVICE_RUN_STATE_DIR/a/../x.png"
expect_rc "--out with .." 2
run screenshot --out "$DEVICE_RUN_STATE_DIR/x.jpg"
expect_rc "--out not .png" 2
ln -s "$ROOT/outside/target.png" "$DEVICE_RUN_STATE_DIR/link.png"
run screenshot --out "$DEVICE_RUN_STATE_DIR/link.png"
expect_rc "--out existing symlink" 1
check "--out symlink: target not created" "target written" [ ! -e "$ROOT/outside/target.png" ]
echo "my notes" > "$DEVICE_RUN_STATE_DIR/notes.png"
run screenshot --out "$DEVICE_RUN_STATE_DIR/notes.png"
expect_rc "--out existing non-PNG file" 1
check "--out non-PNG: file unchanged" "file changed" [ "$(cat "$DEVICE_RUN_STATE_DIR/notes.png")" = "my notes" ]
ln -s "$ROOT/outside" "$DEVICE_RUN_STATE_DIR/esc"
run screenshot --out "$DEVICE_RUN_STATE_DIR/esc/y.png"
expect_rc "--out through a symlinked dir that leaves the state dir" 2
check "--out symlinked dir: nothing written" "file written" [ ! -e "$ROOT/outside/y.png" ]
git init -q "$ROOT/wt" 2>/dev/null
OUT=$(cd "$ROOT/wt" && bash "$SCRIPT" screenshot --out shots/a.png 2>"$ROOT/err"); RC=$?; ERR=$(cat "$ROOT/err")
expect_rc "--out relative, inside the worktree" 0
check "--out in worktree written" "no PNG at $ROOT/wt/shots/a.png" is_png "$ROOT/wt/shots/a.png"
ln -s "$ROOT/outside" "$ROOT/wt/esc"
OUT=$(cd "$ROOT/wt" && bash "$SCRIPT" screenshot --out esc/z.png 2>"$ROOT/err"); RC=$?; ERR=$(cat "$ROOT/err")
expect_rc "--out through a symlink leaving the worktree" 2
check "--out worktree symlink: nothing written" "file written" [ ! -e "$ROOT/outside/z.png" ]

# a capture that is not a PNG leaves the target alone
stub shot junk
run screenshot --out "$DEVICE_RUN_STATE_DIR/junk.png"
expect_rc "non-PNG capture" 1
check "non-PNG capture: target absent" "target written" [ ! -e "$DEVICE_RUN_STATE_DIR/junk.png" ]
printf '\211PNG\r\n\032\noriginal' > "$DEVICE_RUN_STATE_DIR/keep.png"
run screenshot --out "$DEVICE_RUN_STATE_DIR/keep.png"
expect_rc "non-PNG capture over an existing PNG" 1
check "non-PNG capture: existing PNG unchanged" "changed" [ "$(tail -c 8 "$DEVICE_RUN_STATE_DIR/keep.png")" = original ]
rm -f "$STUB_STATE/shot"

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

# --- stop sends TERM first --------------------------------------------------------
reset
stub run trapterm
run start --settle 0
pid=$(run_field pid)
wait_for 3 "$STUB_STATE/task.pid"
t0=$(date +%s)
run stop
elapsed=$(( $(date +%s) - t0 ))
expect_rc "stop of a TERM-handling task" 0
check "task got TERM (marker written)" "no marker" wait_for 2 "$STUB_STATE/termed"
check "stop returned before the KILL timeout" "took ${elapsed}s" [ "$elapsed" -lt "$DEVICE_RUN_STOP_TIMEOUT" ]
check "TERM-handling task gone" "group $pid running" gone_within 2 "$pid"

# --- stop escalates to KILL --------------------------------------------------------
reset
stub run ignoreterm
run start --settle 0
pid=$(run_field pid)
OUT=$(DEVICE_RUN_STOP_TIMEOUT=1 bash "$SCRIPT" stop 2>"$ROOT/err"); RC=$?; ERR=$(cat "$ROOT/err")
expect_rc "stop of a TERM-ignoring task" 0
expect_contains "stop says it sent KILL" "$ERR" "sending KILL"
check "TERM-ignoring task killed" "group $pid running" gone_within 2 "$pid"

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

# --- orphaned children are killed -------------------------------------------------
reset
stub run orphan
run start --settle 1
expect_rc "task exits at once, leaving a child" 1
child=$(cat "$STUB_STATE/child.pid" 2>/dev/null)
check "start kills the orphaned child" "child ${child:-?} still running" pid_gone_within 3 "${child:-0}"

reset
stub run orphanlate
run start --settle 0
expect_rc "start of a task that orphans a child later" 0
pid=$(run_field pid)
wait_for 3 "$STUB_STATE/child.pid"
child=$(cat "$STUB_STATE/child.pid" 2>/dev/null)
task=$(cat "$STUB_STATE/task.pid" 2>/dev/null)
pid_gone_within 3 "${task:-0}" >/dev/null
check "child outlives its mise parent" "child ${child:-?} not running" alive "${child:-0}"
run stop
expect_rc "stop with only an orphaned child left" 0
check "stop kills the orphaned child" "child ${child:-?} still running" pid_gone_within 3 "${child:-0}"

reset
stub run orphanlate
run start --settle 0
wait_for 3 "$STUB_STATE/child.pid"
child=$(cat "$STUB_STATE/child.pid" 2>/dev/null)
pid_gone_within 3 "$(cat "$STUB_STATE/task.pid" 2>/dev/null || echo 0)" >/dev/null
rm -f "$STUB_STATE/run" "$STUB_STATE/child.pid"
run start --settle 0
expect_rc "start over a dead run with an orphan" 0
check "start's dead-run cleanup kills the orphan" "child ${child:-?} still running" pid_gone_within 3 "${child:-0}"
run stop

# --- reused pid and invalid pids are never signalled -----------------------------
reset
perl -e 'setpgrp(0, 0); exec @ARGV or die' -- sleep 30 &
other=$!
disown "$other" 2>/dev/null
echo "$other" >> "$XPIDS"
i=0
while [ "$i" -lt 20 ] && [ "$(ps -p "$other" -o pgid= 2>/dev/null | tr -d ' ')" != "$other" ]; do sleep 0.1; i=$((i + 1)); done
mkdir -p "$DEVICE_RUN_STATE_DIR"
chmod 700 "$DEVICE_RUN_STATE_DIR"
printf 'pid=%s\nident=Mon Jan  1 00:00:00 2001\ndevice=ios-simulator\nlog=%s\n' "$other" "$ROOT/none.log" > "$DEVICE_RUN_STATE_DIR/run"
run status
check "status: reused pid is not our run" "status printed '$OUT'" [ "$OUT" = stopped ]
run stop
expect_rc "stop with a reused pid" 0
check "reused pid not signalled by stop" "pid $other was killed" alive "$other"
printf 'pid=%s\nident=Mon Jan  1 00:00:00 2001\ndevice=ios-simulator\nlog=%s\n' "$other" "$ROOT/none.log" > "$DEVICE_RUN_STATE_DIR/run"
run start --settle 0
expect_rc "start over a reused pid" 0
check "reused pid not signalled by start" "pid $other was killed" alive "$other"
run stop
printf 'pid=%s\ndevice=ios-simulator\nlog=%s\n' "$other" "$ROOT/none.log" > "$DEVICE_RUN_STATE_DIR/run"
run stop
check "pid without a recorded identity not signalled" "pid $other was killed" alive "$other"
kill "$other" 2>/dev/null
for bad in 1 0; do
  printf 'pid=%s\nident=x\ndevice=ios-simulator\nlog=%s\n' "$bad" "$ROOT/none.log" > "$DEVICE_RUN_STATE_DIR/run"
  run stop
  expect_rc "stop with pid=$bad" 0
  expect_contains "pid=$bad rejected as unreadable" "$ERR" "unreadable run file"
  check "pid=$bad: run file removed" "run file left" [ ! -e "$DEVICE_RUN_STATE_DIR/run" ]
done
printf 'pid=1\nident=x\ndevice=ios-simulator\nlog=%s\n' "$ROOT/none.log" > "$DEVICE_RUN_STATE_DIR/run"
run status
check "status with pid=1 is stopped" "status printed '$OUT'" [ "$OUT" = stopped ]

# --- concurrent start ---------------------------------------------------------------
# The first start waits for a busy phone lock, before any run file exists,
# so only the start guard can refuse the second.
reset
bash "$LOCK_SH" acquire --device android-device --owner someone-else >/dev/null 2>&1
track
bash "$SCRIPT" start --device android-device --wait 10 --settle 0 >"$ROOT/bg.out" 2>"$ROOT/bg.err" &
bg=$!
wait_for 5 "$DEVICE_RUN_STATE_DIR/start.guard/pid"
run start --settle 0
expect_rc "concurrent start refused" 1
expect_contains "concurrent start: message" "$ERR" "start already in progress or live run"
check "concurrent start: no run recorded by the refused start" "run file: $(cat "$DEVICE_RUN_STATE_DIR/run" 2>/dev/null)" [ ! -e "$DEVICE_RUN_STATE_DIR/run" ]
bash "$LOCK_SH" release --device android-device --owner someone-else >/dev/null 2>&1
wait "$bg"
bgrc=$?
track
check "first start succeeded once the lock freed" "first start exit $bgrc: $(cat "$ROOT/bg.err")" [ "$bgrc" = 0 ]
check "start guard released" "guard left" [ ! -e "$DEVICE_RUN_STATE_DIR/start.guard" ]
run start --device android-device --settle 0
expect_rc "start while a run is live" 1
expect_contains "live run: message" "$ERR" "start already in progress or live run"
run stop

# --- identity from /proc/<pid>/stat ------------------------------------------------
reset
run start --settle 0
case "$(run_field ident)" in
  proc:[0-9]*) idsrc=proc ;;
  '') idsrc=none ;;
  *) idsrc="lstart" ;;
esac
if [ -r /proc/self/stat ]; then
  check "identity comes from /proc on this host" "ident '$(run_field ident)'" [ "$idsrc" = proc ]
else
  check "identity comes from ps on this host" "ident '$(run_field ident)'" [ "$idsrc" = lstart ]
fi
run stop
# A fake proc root whose command name holds ") " must still yield field 22.
perl -e 'setpgrp(0, 0); exec @ARGV or die' -- sleep 30 &
other=$!
disown "$other" 2>/dev/null
echo "$other" >> "$XPIDS"
i=0
while [ "$i" -lt 20 ] && [ "$(ps -p "$other" -o pgid= 2>/dev/null | tr -d ' ')" != "$other" ]; do sleep 0.1; i=$((i + 1)); done
mkdir -p "$ROOT/fakeproc/$other" "$DEVICE_RUN_STATE_DIR"
chmod 700 "$DEVICE_RUN_STATE_DIR"
printf '%s (we) ird) x (y) S 1 %s %s 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 1 0 4242 1000 7\n' "$other" "$other" "$other" > "$ROOT/fakeproc/$other/stat"
printf 'pid=%s\nident=proc:4241\ndevice=ios-simulator\nlog=%s\n' "$other" "$ROOT/none.log" > "$DEVICE_RUN_STATE_DIR/run"
OUT=$(DEVICE_RUN_PROC_ROOT="$ROOT/fakeproc" bash "$SCRIPT" stop 2>"$ROOT/err"); RC=$?; ERR=$(cat "$ROOT/err")
check "/proc identity mismatch: not signalled" "pid $other was killed" alive "$other"
printf 'pid=%s\nident=proc:4242\ndevice=ios-simulator\nlog=%s\n' "$other" "$ROOT/none.log" > "$DEVICE_RUN_STATE_DIR/run"
OUT=$(DEVICE_RUN_PROC_ROOT="$ROOT/fakeproc" bash "$SCRIPT" stop 2>"$ROOT/err"); RC=$?; ERR=$(cat "$ROOT/err")
check "/proc identity (field 22 after the last ')') matches: signalled" "pid $other survived: $OUT $ERR" pid_gone_within 3 "$other"

# --- stale start guards are reclaimed --------------------------------------------
reset
sleep 0 &
deadpid=$!
wait "$deadpid"
mkdir -p "$DEVICE_RUN_STATE_DIR/start.guard"
chmod 700 "$DEVICE_RUN_STATE_DIR"
printf '%s\n' "$deadpid" > "$DEVICE_RUN_STATE_DIR/start.guard/pid"
echo "x" > "$DEVICE_RUN_STATE_DIR/start.guard/ident"
run start --settle 0
expect_rc "start reclaims a guard whose starter is gone" 0
expect_contains "stale guard: note" "$ERR" "stale start guard"
run stop
mkdir -p "$DEVICE_RUN_STATE_DIR/start.guard"
printf '%s\n' "$$" > "$DEVICE_RUN_STATE_DIR/start.guard/pid"
echo "Mon Jan  1 00:00:00 2001" > "$DEVICE_RUN_STATE_DIR/start.guard/ident"
run start --settle 0
expect_rc "start reclaims a guard whose pid now has another identity" 0
run stop
check "no moved-aside guards left" "left: $(find "$DEVICE_RUN_STATE_DIR" -maxdepth 1 -name 'start.guard*')" [ -z "$(find "$DEVICE_RUN_STATE_DIR" -maxdepth 1 -name 'start.guard*')" ]

# --- two worktrees in one session never share a lock owner -------------------------
reset
STATE_A="$ROOT/stateA"
STATE_B="$ROOT/stateB"
OUT=$(AGENTD_SESSION_ID=sess-x DEVICE_RUN_STATE_DIR="$STATE_A" bash "$SCRIPT" start --device android-device --settle 0 2>"$ROOT/err"); RC=$?; ERR=$(cat "$ROOT/err")
sed -n 's/^pid=//p' "$STATE_A/run" >> "$PGIDS"
expect_rc "worktree A takes the phone" 0
owner_a=$(lock_owner android-device)
OUT=$(AGENTD_SESSION_ID=sess-x DEVICE_RUN_STATE_DIR="$STATE_B" bash "$SCRIPT" start --device android-device --wait 0 --settle 0 2>"$ROOT/err"); RC=$?; ERR=$(cat "$ROOT/err")
expect_rc "worktree B in the same session is BUSY" 75
check "B's failed start leaves A's lock" "owner now $(lock_owner android-device)" [ "$(lock_owner android-device)" = "$owner_a" ]
OUT=$(AGENTD_SESSION_ID=sess-x DEVICE_RUN_STATE_DIR="$STATE_B" bash "$SCRIPT" stop 2>"$ROOT/err"); RC=$?
expect_rc "B's stop" 0
check "B's stop leaves A's lock" "owner now $(lock_owner android-device)" [ "$(lock_owner android-device)" = "$owner_a" ]
check "A's lock is still live" "status: $(bash "$LOCK_SH" status --device android-device)" lock_live android-device
OUT=$(AGENTD_SESSION_ID=sess-x DEVICE_RUN_STATE_DIR="$STATE_A" bash "$SCRIPT" stop 2>"$ROOT/err"); RC=$?
check "A's stop releases A's lock" "lock left" [ ! -e "$REMOTE_TEST_LOCK_DIR/android-device" ]

# --- our own leftover lock is reclaimed by start -------------------------------------
reset
run start --device android-device --settle 0
pid=$(run_field pid)
kill -KILL -- "-$pid" 2>/dev/null
gone_within 3 "$pid" >/dev/null
rm -f "${DEVICE_RUN_STATE_DIR:?}/run"
run start --device android-device --wait 0 --settle 0
expect_rc "start reclaims our own leftover lock" 0
expect_contains "leftover lock: note" "$ERR" "reclaiming our own leftover"
run stop

# --- a corrupt run file still releases our phone lock ------------------------------
reset
run start --device android-device --settle 0
pid=$(run_field pid)
kill -KILL -- "-$pid" 2>/dev/null
gone_within 3 "$pid" >/dev/null
printf 'pid=0\ndevice=android-device\n' > "$DEVICE_RUN_STATE_DIR/run"
run start --settle 0
expect_rc "start over a corrupt run file" 0
check "start over a corrupt run file releases our phone lock" "lock left" [ ! -e "$REMOTE_TEST_LOCK_DIR/android-device" ]
run stop
run start --device android-device --settle 0
pid=$(run_field pid)
kill -KILL -- "-$pid" 2>/dev/null
gone_within 3 "$pid" >/dev/null
printf 'garbage\n' > "$DEVICE_RUN_STATE_DIR/run"
run stop
check "stop with a corrupt run file releases our phone lock" "lock left" [ ! -e "$REMOTE_TEST_LOCK_DIR/android-device" ]

# --- status sanitizes the lock status ----------------------------------------------
reset
run start --device android-device --settle 0
ep=$(date +%s)
printf 'id=evil\302\233[2Jx\nepoch=%s\nexpires=%s\nhost=h\n' "$ep" "$((ep + 600))" > "$REMOTE_TEST_LOCK_DIR/android-device/owner"
OUT=$(LC_ALL=C bash "$SCRIPT" status 2>"$ROOT/err"); RC=$?
expect_contains "status shows the lock holder" "$OUT" "lock=held id=evil"
check "status strips C1 controls from the lock status" "status: $OUT" no_ctrl "$OUT"
bash "$SCRIPT" stop >/dev/null 2>&1
bash "$LOCK_SH" release --device android-device --force >/dev/null 2>&1

# --- a signal while waiting for the lock leaves others' locks alone ------------------
reset
bash "$LOCK_SH" acquire --device android-device --owner someone-else >/dev/null 2>&1
track
bash "$SCRIPT" start --device android-device --wait 20 --settle 0 >/dev/null 2>&1 &
bg=$!
wait_for 5 "$DEVICE_RUN_STATE_DIR/start.guard/pid"
sleep 0.3
for p in $(ps -A -o pid= -o ppid= | awk -v pp="$bg" '$2 == pp { print $1 }'); do kill -TERM "$p" 2>/dev/null; done
kill -TERM "$bg" 2>/dev/null
wait "$bg"
bgrc=$?
check "start signalled during the lock wait exits" "exit $bgrc" [ "$bgrc" != 0 ]
check "signalled start leaves the other owner's lock" "owner $(lock_owner android-device)" [ "$(lock_owner android-device)" = someone-else ]
check "signalled start frees the guard" "guard left" [ ! -e "$DEVICE_RUN_STATE_DIR/start.guard" ]
bash "$LOCK_SH" release --device android-device --owner someone-else >/dev/null 2>&1

# --- android happy path: lock taken, renewed and released --------------------------
reset
run start --device android-device --target emulator-5554 --settle 0 --lease 120
expect_rc "android start" 0
pid=$(run_field pid)
owner=$(run_field owner)
check "android takes the lock" "no android lock" [ -d "$REMOTE_TEST_LOCK_DIR/android-device" ]
check "lock owner is the run's owner" "lock owner '$(lock_owner android-device)' run owner '$owner'" [ "$(lock_owner android-device)" = "${owner:-none}" ]
check "generated owner persisted" "owner-id missing" [ "$(cat "$DEVICE_RUN_STATE_DIR/owner-id")" = "$owner" ]
check "start lease is 120s" "lease $(lock_lease android-device)" [ "$(lock_lease android-device)" = 120 ]
run status
expect_contains "status shows the lock" "$OUT" "lock=held id=$owner"

run renew
expect_rc "android renew" 0
check "renew keeps the start lease (120s)" "lease $(lock_lease android-device)" [ "$(lock_lease android-device)" = 120 ]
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
case "$(lock_owner android-device)" in
  sess-42-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]) ok "session id plus state-dir hash owns the lock" ;;
  *) fail "lock owner '$(lock_owner android-device)', want sess-42-<8 hex>" ;;
esac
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
check "not attached: guard released" "guard left" [ ! -e "$DEVICE_RUN_STATE_DIR/start.guard" ]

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

# --- start fails after taking the lock: lock released, task killed -----------------
reset
PSFAIL_BIN="$ROOT/psfail"
mkdir -p "$PSFAIL_BIN"
cat > "$PSFAIL_BIN/ps" <<'STUB'
#!/usr/bin/env bash
case "$*" in *lstart*) exit 1 ;; esac
exec /bin/ps "$@"
STUB
chmod +x "$PSFAIL_BIN/ps"
OUT=$(PATH="$PSFAIL_BIN:$PATH" DEVICE_RUN_PROC_ROOT="$ROOT/noproc" bash "$SCRIPT" start --device android-device --settle 0 2>"$ROOT/err"); RC=$?; ERR=$(cat "$ROOT/err"); track
expect_rc "start fails before recording the run" 1
check "failed start releases the lock" "lock left" [ ! -e "$REMOTE_TEST_LOCK_DIR/android-device" ]
check "failed start leaves no run file" "run file left" [ ! -e "$DEVICE_RUN_STATE_DIR/run" ]
check "failed start releases the guard" "guard left" [ ! -e "$DEVICE_RUN_STATE_DIR/start.guard" ]
if wait_for 2 "$STUB_STATE/task.pid"; then
  check "failed start kills the launched task" "task still running" pid_gone_within 3 "$(cat "$STUB_STATE/task.pid")"
else
  ok "failed start: task never ran"
fi

# --- phones: only the host's declared phones ------------------------------------
OWNERS_PIXEL=5A010DLCH0034K
adb_list() { stub adb list; printf '%s\n' "$1" > "$STUB_STATE/adbdevs"; }

reset
run check --device android-device
expect_contains "phone check names the declared phone" "$OUT" "ok device=android-device phone=emulator-5554"
run start --device android-device --settle 0
expect_rc "android start without --target" 0
check "phone start passes the declared phone as DEV_DEVICE_ID" "DEV_DEVICE_ID=$(env_field DEV_DEVICE_ID)" [ "$(env_field DEV_DEVICE_ID)" = emulator-5554 ]
check "run file records the declared phone" "target=$(run_field target)" [ "$(run_field target)" = emulator-5554 ]
run stop

# The owner's Pixel 10 Pro alone: refused, naming the missing declared phone.
reset
adb_list "$(printf "%s\tdevice" "$OWNERS_PIXEL")"
run check --device android-device
expect_rc "owner's Pixel alone: check refused" 69
run start --device android-device --settle 0
expect_rc "owner's Pixel alone: start refused" 69
expect_contains "owner's Pixel alone: names the missing phone" "$ERR" "missing: Stub Pixel 8a (emulator-5554)"
expect_contains "owner's Pixel alone: names the ignored phone" "$ERR" "attached but not declared, never used: $OWNERS_PIXEL"
expect_contains "owner's Pixel alone: remote hint" "$ERR" "remote-test.sh start --device android-device"
check "owner's Pixel alone: no lock" "lock taken" [ ! -e "$REMOTE_TEST_LOCK_DIR/android-device" ]
check "owner's Pixel alone: no run" "run file written" [ ! -e "$DEVICE_RUN_STATE_DIR/run" ]
check "owner's Pixel alone: task never ran" "task ran" [ ! -e "$STUB_STATE/run.env" ]

# Listed first, beside the declared phone: the declared one, also for screenshots.
adb_list "$(printf '%s\tdevice\nemulator-5554\tdevice' "$OWNERS_PIXEL")"
run start --device android-device --settle 0
expect_rc "owner's Pixel listed first: start" 0
check "owner's Pixel listed first: DEV_DEVICE_ID is the declared phone" "DEV_DEVICE_ID=$(env_field DEV_DEVICE_ID)" [ "$(env_field DEV_DEVICE_ID)" = emulator-5554 ]
run screenshot
expect_rc "owner's Pixel listed first: screenshot" 0
check "owner's Pixel listed first: screenshot uses the declared phone" "adb serial $(cat "$STUB_STATE/adb.serial" 2>/dev/null)" [ "$(cat "$STUB_STATE/adb.serial" 2>/dev/null)" = emulator-5554 ]
run stop

# screenshot needs the run's phone, still declared: no adb/iOS tool fallback.
run start --device android-device --settle 0
expect_rc "screenshot guard: start" 0
sed -i.bak 's/^target=.*/target=/' "$DEVICE_RUN_STATE_DIR/run"; rm -f "$DEVICE_RUN_STATE_DIR/run.bak"
rm -f "$STUB_STATE/adb.serial"
run screenshot
expect_rc "screenshot of a phone run with no recorded phone: refused" 1
expect_contains "no recorded phone: says to restart" "$ERR" "records no phone"
check "no recorded phone: adb never asked for a screenshot" "adb called" [ ! -e "$STUB_STATE/adb.serial" ]
sed -i.bak "s/^target=.*/target=$OWNERS_PIXEL/" "$DEVICE_RUN_STATE_DIR/run"; rm -f "$DEVICE_RUN_STATE_DIR/run.bak"
run screenshot
expect_rc "screenshot of an undeclared recorded phone: refused" 69
check "undeclared recorded phone: adb never asked for a screenshot" "adb called" [ ! -e "$STUB_STATE/adb.serial" ]
sed -i.bak 's/^target=.*/target=emulator-5554/' "$DEVICE_RUN_STATE_DIR/run"; rm -f "$DEVICE_RUN_STATE_DIR/run.bak"
run stop

# --target the owner's Pixel: refused even though it is attached.
run start --device android-device --target "$OWNERS_PIXEL" --settle 0
expect_rc "--target owner's Pixel: refused" 69
expect_contains "--target owner's Pixel: not declared" "$ERR" "phone $OWNERS_PIXEL is not declared for this host"
check "--target owner's Pixel: no lock" "lock taken" [ ! -e "$REMOTE_TEST_LOCK_DIR/android-device" ]

# No allow-list: no phone at all.
reset
mv "$REMOTE_TEST_PHONES_FILE" "$ROOT/phones.saved"
run check --device ios-device
expect_rc "no allow-list: ios-device check refused" 69
expect_contains "no allow-list: says how to sync" "$ERR" "sync-phones"
mv "$ROOT/phones.saved" "$REMOTE_TEST_PHONES_FILE"
run check
expect_rc "no allow-list needed for the simulator" 0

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
if [ -x /usr/bin/idevicescreenshot ] || [ -x /bin/idevicescreenshot ] || [ -x /usr/bin/pymobiledevice3 ]; then
  echo "SKIP: no-screenshot-tool test (a screenshot tool is in /usr/bin or /bin)"
else
  expect_rc "ios-device without a screenshot tool" 69
  expect_contains "no tool: names both tools" "$ERR" "pymobiledevice3 nor idevicescreenshot"
fi
run stop
check "ios-device stop releases the lock" "lock left" [ ! -e "$REMOTE_TEST_LOCK_DIR/ios-device" ]

# --- nothing leaked ----------------------------------------------------------------
reset
sleep 0.5
track
leaked=$(leftovers | tr '\n' ' ')
check "no run, child or keepalive processes leaked" "still running:$leaked" [ -z "$leaked" ]

# --- no stack-specific commands in the skill's scripts ---------------------------
hits=$(grep -nEi 'flutter|xcodebuild|npx|expo([^r]|$)|gradle|react-native' "$SCRIPT" || true)
check "device-run.sh has no stack-specific build/run commands" "found: $hits" [ -z "$hits" ]

echo
echo "Results: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
