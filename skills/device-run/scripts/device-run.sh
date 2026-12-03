#!/usr/bin/env bash
# device-run.sh — run this worktree's app on a simulator or an attached phone
# through the project's `mise run dev:device` task (the mobile-pipeline task
# contract), take screenshots of it, and stop it. It runs no stack-specific
# build or run command itself: the project's dev:device task decides how
# the app is built, installed and hot-reloaded.
#
# Usage:
#   device-run.sh check      [--device D]
#   device-run.sh start      [--device D] [--target ID] [--wait SECS]
#                            [--lease SECS] [--settle SECS]
#   device-run.sh wait       --pattern ERE [--timeout SECS]
#   device-run.sh status
#   device-run.sh logs       [--lines N]
#   device-run.sh renew
#   device-run.sh screenshot [--out PATH]
#   device-run.sh stop
#
#   --device D     ios-simulator (default), ios-device or android-device
#   --target ID    simulator UDID, iPhone UDID or adb serial, ^[A-Za-z0-9._:-]+$
#                  (passed to the task as DEV_DEVICE_ID; also used by
#                  screenshot). Default: the task's own choice.
#   --wait SECS    phones: how long to wait for the device lock (default 600)
#   --lease SECS   phones: device lock lease, 1-86400 (default:
#                  $DEVICE_RUN_LEASE, else 1800). Run renew before it ends.
#   --settle SECS  start: seconds to watch the task before reporting it
#                  started (default 10); a task that dies in that time fails
#                  the start
#   --pattern ERE  wait: extended regex to look for in the run's log
#   --timeout SECS wait: give up after SECS (default 600)
#   --lines N      logs: how many log lines to print (default 80)
#   --out PATH     screenshot: PNG to write (default
#                  <state dir>/screenshots/<UTC timestamp>-<device>.png)
#
# check       Checks that mise is installed, that this project defines a
#             (non-global) dev:device task, and that this host has the
#             device's tools: ios-* need macOS with `xcrun simctl`
#             (simulator) or `xcrun devicectl` (device); android-device
#             needs adb (on PATH or via `mise exec`). Prints "ok device=D".
# start       Runs check, refuses if a run of this worktree is live, takes
#             the shared device lock for a phone (the remote-test skill's
#             device-lock.sh; owner $AGENTD_SESSION_ID, else an id kept in
#             the state dir), then starts `mise run dev:device` in the
#             background, in its own process group, with DEV_DEVICE=D and
#             DEV_DEVICE_ID=ID (if --target). Prints
#             "started device=D pid=PID log=PATH".
# wait        Polls the run's log until ERE matches (exit 0), the run dies
#             (exit 1, prints the log tail) or the timeout ends (exit 124).
# status      Prints "running device=D pid=PID log=PATH lock=LOCK" or
#             "stopped".
# logs        Prints the tail of the current (or last) run's log.
# renew       Phones: renews the device lock with the run's owner and lease.
# screenshot  Takes a screenshot of the running app's device and prints its
#             absolute path as the last line. ios-simulator: xcrun simctl io;
#             android-device: adb exec-out screencap; ios-device:
#             pymobiledevice3, else idevicescreenshot. Phones need our lock.
# stop        Stops the run's process group (TERM, then KILL after 20s),
#             releases our device lock and clears the run state (logs and
#             screenshots are kept). Exits 0 if nothing is running.
#
# The device lock's keepalive and the dev:device task inherit this
# environment, so when agentd reaps a dead session's jobs they die with it
# and the lock frees within ~2 minutes. The lock still expires when the
# lease ends: on long runs, run renew before then.
#
# State dir: $DEVICE_RUN_STATE_DIR, else <git dir of this worktree>/device-run
# (mode 700). It holds the run file, logs/, screenshots/ and the generated
# lock owner id.
#
# Environment:
#   DEVICE_RUN_STATE_DIR     state dir (see above)
#   DEVICE_RUN_LEASE         default phone lock lease in seconds (1800)
#   DEVICE_RUN_POLL          seconds between log polls in wait (1)
#   DEVICE_RUN_STOP_TIMEOUT  seconds stop waits after TERM before KILL (20)
#   AGENTD_SESSION_ID        lock owner (else a generated, persisted id)
#   REMOTE_TEST_LOCK_*       passed through to device-lock.sh
#
# Exit codes:
#   0    ok
#   1    error (already running, no live run, task died, lock not ours,
#        screenshot failed, state dir not derivable)
#   2    usage error
#   3    NO MISE: mise is not installed
#   4    NO DEV:DEVICE TASK: the project defines no dev:device task
#   69   NO CAPABILITY / NOT ATTACHED / no screenshot tool on this host
#        (use the remote-test skill on a host that has the device)
#   75   BUSY: another owner holds the device lock
#   124  wait timed out

set -euo pipefail

EXIT_NO_MISE=3
EXIT_NO_TASK=4
EXIT_UNAVAILABLE=69
EXIT_BUSY=75
EXIT_TIMEOUT=124

SCRIPT_DIR="$(CDPATH="" cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
LOCK_SH="$SCRIPT_DIR/../../remote-test/scripts/device-lock.sh"

usage() {
  awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0" >&2
  exit 2
}

die()       { echo "ERROR: $*" >&2; exit 1; }
usage_err() { echo "ERROR: $*" >&2; echo "Run with --help for usage." >&2; exit 2; }
note()      { echo "device-run: $*" >&2; }

# valid_num VALUE: 1-9 digits, no leading zero unless "0".
valid_num() {
  case "$1" in ''|*[!0-9]*|0?*) return 1 ;; esac
  [ "${#1}" -le 9 ]
}

short_host() { hostname -s 2>/dev/null || hostname 2>/dev/null || echo unknown; }

is_phone() { [ "$1" = ios-device ] || [ "$1" = android-device ]; }

remote_hint() {
  echo "Run it on a host that has it with the remote-test skill: remote-test.sh start --device $1 ..."
}

# --- state ------------------------------------------------------------------

state_dir() {
  local d gd
  if [ -n "${DEVICE_RUN_STATE_DIR:-}" ]; then
    d="$DEVICE_RUN_STATE_DIR"
  else
    gd=$(git rev-parse --absolute-git-dir 2>/dev/null) ||
      die "not inside a git worktree; cannot place run state. Set DEVICE_RUN_STATE_DIR."
    d="$gd/device-run"
  fi
  case "$d" in
    /*) ;;
    *) d="$PWD/$d" ;;
  esac
  ( umask 077; mkdir -p "$d" ) || die "cannot create state dir $d"
  [ -O "$d" ] || die "state dir $d is not owned by the current user"
  printf '%s\n' "$d"
}

STATE=""
RUN_FILE=""
init_state() {
  STATE=$(state_dir)
  RUN_FILE="$STATE/run"
}

# Reads the run file into R_PID, R_DEVICE, R_TARGET, R_OWNER, R_LEASE and
# R_LOG (its started= line is for people reading the file). Returns 1 if there is no readable run file.
read_run() {
  R_PID=""; R_DEVICE=""; R_TARGET=""; R_OWNER=""; R_LEASE=""; R_LOG=""
  local k v
  [ -f "$RUN_FILE" ] || return 1
  while IFS='=' read -r k v || [ -n "$k" ]; do
    case "$k" in
      pid) R_PID="$v" ;;
      device) R_DEVICE="$v" ;;
      target) R_TARGET="$v" ;;
      owner) R_OWNER="$v" ;;
      lease) R_LEASE="$v" ;;
      log) R_LOG="$v" ;;
    esac
  done < "$RUN_FILE"
  valid_num "$R_PID" || return 1
  case "$R_DEVICE" in ios-simulator|ios-device|android-device) ;; *) return 1 ;; esac
  return 0
}

write_run() {
  local tmp="$RUN_FILE.tmp.$$"
  rm -f "$tmp"
  ( set -C
    {
      printf 'pid=%s\n' "$1"
      printf 'device=%s\n' "$DEVICE"
      printf 'target=%s\n' "$TARGET"
      printf 'owner=%s\n' "$OWNER"
      printf 'lease=%s\n' "$LEASE"
      printf 'log=%s\n' "$LOG"
      printf 'started=%s\n' "$(date +%s)"
    } > "$tmp"
  ) || die "cannot write $tmp"
  mv -f "$tmp" "$RUN_FILE"
}

clear_run() { rm -f "$RUN_FILE"; }

# proc_alive PID: PID exists, is not a zombie, and leads its own process
# group (so a reused pid of some other process does not count).
proc_alive() {
  local line pg st
  line=$(ps -p "$1" -o pgid= -o stat= 2>/dev/null) || return 1
  # shellcheck disable=SC2086  # split "pgid stat"
  set -- "$1" $line
  pg="${2:-}"; st="${3:-}"
  [ -n "$st" ] || return 1
  case "$st" in Z*) return 1 ;; esac
  [ "$pg" = "$1" ]
}

# group_alive PGID: any non-zombie process is left in the process group.
group_alive() {
  ps -A -o pgid= -o stat= 2>/dev/null |
    awk -v g="$1" '$1 == g && $2 !~ /^Z/ { found = 1 } END { exit !found }'
}

# The lock owner to use when there is no run file: $AGENTD_SESSION_ID, else
# the id kept in the state dir (generated when $1 is "new").
resolve_owner() {
  local f="$STATE/owner-id" id=""
  if [ -n "${AGENTD_SESSION_ID:-}" ]; then
    printf '%s\n' "$AGENTD_SESSION_ID"
    return 0
  fi
  { read -r id < "$f"; } 2>/dev/null || true
  if [ -z "$id" ] && [ "${1:-}" = new ]; then
    id="device-run-$(short_host | tr -cd 'A-Za-z0-9.-')-$(date +%s)-$$-${RANDOM}"
    ( umask 077; printf '%s\n' "$id" > "$f" ) || die "cannot write $f"
  fi
  printf '%s\n' "$id"
}

# lock_held_by DEVICE OWNER: the device lock is held, not stale, by OWNER.
lock_held_by() {
  local st
  st=$("$LOCK_SH" status --device "$1" 2>/dev/null) || return 1
  case "$st" in
    "held id=$2 "*"stale=no"*) return 0 ;;
  esac
  return 1
}

release_lock() {
  local dev="$1" owner="$2"
  [ -n "$owner" ] || return 0
  lock_held_by "$dev" "$owner" || return 0
  if "$LOCK_SH" release --device "$dev" --owner "$owner" >&2; then
    note "released the $dev lock (owner $owner)"
  else
    note "WARNING: could not release the $dev lock (owner $owner)"
  fi
}

# --- tools ------------------------------------------------------------------

have_adb_path() { command -v adb >/dev/null 2>&1; }

# Runs adb from PATH, else through mise (the Android SDK may come from mise).
run_adb() {
  if have_adb_path; then
    adb "$@"
  else
    mise exec -- adb "$@"
  fi
}

# --- commands -----------------------------------------------------------------

cmd_check() {
  local host detail="" os json
  command -v mise >/dev/null 2>&1 || {
    echo "NO MISE: mise is not installed on $(short_host); install it (https://mise.jdx.dev) to run the project's dev:device task" >&2
    exit "$EXIT_NO_MISE"
  }
  command -v jq >/dev/null 2>&1 || die "jq is required"
  json=$(mise tasks ls --json 2>/dev/null) || json="[]"
  if ! printf '%s' "$json" |
       jq -e 'any(.[]; .name == "dev:device" and ((.global // false) | not))' >/dev/null 2>&1; then
    echo "NO DEV:DEVICE TASK: this project's mise config defines no dev:device task; see the mobile-pipeline task contract (dokipen/mobile-pipeline docs/task-contract.md)" >&2
    exit "$EXIT_NO_TASK"
  fi
  host=$(short_host)
  case "$DEVICE" in
    ios-simulator|ios-device)
      os=$(uname -s 2>/dev/null || echo unknown)
      if [ "$os" != Darwin ]; then
        detail="needs macOS, this host runs $os"
      elif ! command -v xcrun >/dev/null 2>&1; then
        detail="xcrun not found"
      elif [ "$DEVICE" = ios-simulator ] && ! xcrun simctl help >/dev/null 2>&1; then
        detail="xcrun simctl is not available"
      elif [ "$DEVICE" = ios-device ] && ! xcrun devicectl help >/dev/null 2>&1; then
        detail="xcrun devicectl is not available"
      fi
      ;;
    android-device)
      if have_adb_path; then
        adb version >/dev/null 2>&1 || detail="adb version failed"
      elif ! mise exec -- adb version >/dev/null 2>&1; then
        detail="adb not found on PATH or through mise"
      fi
      ;;
  esac
  if [ -n "$detail" ]; then
    echo "NO CAPABILITY: $host lacks $DEVICE ($detail). $(remote_hint "$DEVICE")" >&2
    exit "$EXIT_UNAVAILABLE"
  fi
}

# tail_log FILE N: prints the last N lines of FILE to stderr.
tail_log() {
  [ -f "$1" ] || return 0
  echo "--- last $2 lines of $1 ---" >&2
  tail -n "$2" "$1" >&2 || true
  echo "---" >&2
}

cmd_start() {
  local ts rc pid i
  cmd_check
  init_state
  if read_run; then
    if proc_alive "$R_PID"; then
      die "a run of this worktree is already live (device=$R_DEVICE pid=$R_PID log=$R_LOG); stop it first (device-run.sh stop)"
    fi
    note "clearing state of a run that is no longer live (pid $R_PID)"
    is_phone "$R_DEVICE" && release_lock "$R_DEVICE" "$R_OWNER"
    clear_run
  elif [ -f "$RUN_FILE" ]; then
    clear_run
  fi

  OWNER=""
  if is_phone "$DEVICE"; then
    OWNER=$(resolve_owner new)
    rc=0
    "$LOCK_SH" acquire --device "$DEVICE" --owner "$OWNER" --lease "$LEASE" --wait "$WAIT" >&2 || rc=$?
    case "$rc" in
      0) note "took the $DEVICE lock (owner $OWNER, lease ${LEASE}s)" ;;
      69) remote_hint "$DEVICE" >&2; exit "$EXIT_UNAVAILABLE" ;;
      75) exit "$EXIT_BUSY" ;;
      *) die "device-lock.sh acquire failed (exit $rc)" ;;
    esac
  fi

  ( umask 077; mkdir -p "$STATE/logs" ) || die "cannot create $STATE/logs"
  ts=$(date -u +%Y%m%dT%H%M%SZ)
  LOG="$STATE/logs/$ts-$DEVICE-$$.log"
  : > "$LOG"
  printf '%s\n' "$LOG" > "$STATE/last-log"

  # Own process group (macOS has no setsid binary) so stop can end the
  # whole tree; stdin closed, output to the log.
  if [ -n "$TARGET" ]; then
    DEV_DEVICE="$DEVICE" DEV_DEVICE_ID="$TARGET" \
      perl -e 'setpgrp(0, 0); exec @ARGV or die "exec $ARGV[0]: $!\n"' -- \
      mise run dev:device </dev/null >>"$LOG" 2>&1 &
  else
    DEV_DEVICE="$DEVICE" \
      perl -e 'setpgrp(0, 0); exec @ARGV or die "exec $ARGV[0]: $!\n"' -- \
      mise run dev:device </dev/null >>"$LOG" 2>&1 &
  fi
  pid=$!
  write_run "$pid"

  # Let perl make its process group (up to 2s) before judging the run.
  i=0
  while [ "$i" -lt 20 ] && ! proc_alive "$pid" && kill -0 "$pid" 2>/dev/null; do
    sleep 0.1
    i=$((i + 1))
  done
  i=0
  while [ "$i" -lt "$SETTLE" ]; do
    proc_alive "$pid" || break
    sleep 1
    i=$((i + 1))
  done
  if ! proc_alive "$pid"; then
    echo "ERROR: mise run dev:device exited during the first ${SETTLE}s" >&2
    tail_log "$LOG" 40
    kill -TERM -- "-$pid" 2>/dev/null || true
    is_phone "$DEVICE" && release_lock "$DEVICE" "$OWNER"
    clear_run
    exit 1
  fi
  echo "started device=$DEVICE pid=$pid log=$LOG"
}

need_run() {
  init_state
  read_run || die "no run of this worktree is recorded; start one first (device-run.sh start)"
}

need_live_run() {
  need_run
  proc_alive "$R_PID" ||
    die "the run (pid $R_PID) is no longer live; see device-run.sh logs, then start it again"
}

cmd_wait() {
  local deadline
  need_run
  deadline=$(( $(date +%s) + TIMEOUT ))
  while :; do
    if [ -f "$R_LOG" ] && grep -Eq -- "$PATTERN" "$R_LOG" 2>/dev/null; then
      echo "matched: $(grep -E -m 1 -- "$PATTERN" "$R_LOG")"
      return 0
    fi
    if ! proc_alive "$R_PID"; then
      echo "ERROR: the run (pid $R_PID) exited before its log matched the pattern" >&2
      tail_log "$R_LOG" 40
      exit 1
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      echo "TIMEOUT: no log line matched within ${TIMEOUT}s (log: $R_LOG)" >&2
      exit "$EXIT_TIMEOUT"
    fi
    sleep "$POLL"
  done
}

cmd_status() {
  local lock="n/a"
  init_state
  if read_run && proc_alive "$R_PID"; then
    if is_phone "$R_DEVICE"; then
      lock=$("$LOCK_SH" status --device "$R_DEVICE" 2>/dev/null) || lock="unknown"
    fi
    echo "running device=$R_DEVICE pid=$R_PID log=$R_LOG lock=$lock"
  else
    echo "stopped"
  fi
}

cmd_logs() {
  local log=""
  init_state
  if read_run; then
    log="$R_LOG"
  else
    { read -r log < "$STATE/last-log"; } 2>/dev/null || true
  fi
  [ -n "$log" ] && [ -f "$log" ] || die "no run log found; start a run first (device-run.sh start)"
  tail -n "$LINES" "$log"
}

cmd_renew() {
  need_live_run
  if ! is_phone "$R_DEVICE"; then
    echo "nothing to renew: $R_DEVICE takes no device lock"
    return 0
  fi
  "$LOCK_SH" renew --device "$R_DEVICE" --owner "$R_OWNER" --lease "$R_LEASE" ||
    die "could not renew the $R_DEVICE lock (owner $R_OWNER)"
  echo "renewed device=$R_DEVICE lease=${R_LEASE}s"
}

# is_png FILE: non-empty and starts with the PNG signature.
is_png() {
  [ -s "$1" ] || return 1
  [ "$(head -c 8 "$1" | od -An -tx1 | tr -d ' \n')" = 89504e470d0a1a0a ]
}

cmd_screenshot() {
  local out ts n rc
  need_live_run
  if is_phone "$R_DEVICE" && ! lock_held_by "$R_DEVICE" "$R_OWNER"; then
    die "the $R_DEVICE lock is not held by this run (owner $R_OWNER); not touching the device"
  fi
  if [ -n "$OUT" ]; then
    out="$OUT"
    case "$out" in /*) ;; *) out="$PWD/$out" ;; esac
    mkdir -p "$(dirname -- "$out")" || die "cannot create the directory of $out"
  else
    ( umask 077; mkdir -p "$STATE/screenshots" ) || die "cannot create $STATE/screenshots"
    ts=$(date -u +%Y%m%dT%H%M%SZ)
    out="$STATE/screenshots/$ts-$R_DEVICE.png"
    n=1
    while [ -e "$out" ]; do
      out="$STATE/screenshots/$ts-$R_DEVICE-$n.png"
      n=$((n + 1))
    done
  fi

  rc=0
  case "$R_DEVICE" in
    ios-simulator)
      xcrun simctl io "${R_TARGET:-booted}" screenshot "$out" >&2 || rc=$?
      ;;
    android-device)
      if [ -n "$R_TARGET" ]; then
        run_adb -s "$R_TARGET" exec-out screencap -p > "$out" || rc=$?
      else
        run_adb exec-out screencap -p > "$out" || rc=$?
      fi
      ;;
    ios-device)
      if command -v pymobiledevice3 >/dev/null 2>&1; then
        if [ -n "$R_TARGET" ]; then
          pymobiledevice3 developer dvt screenshot --udid "$R_TARGET" "$out" >&2 || rc=$?
        else
          pymobiledevice3 developer dvt screenshot "$out" >&2 || rc=$?
        fi
      elif command -v idevicescreenshot >/dev/null 2>&1; then
        if [ -n "$R_TARGET" ]; then
          idevicescreenshot -u "$R_TARGET" "$out" >&2 || rc=$?
        else
          idevicescreenshot "$out" >&2 || rc=$?
        fi
      else
        echo "NO SCREENSHOT TOOL: $(short_host) has neither pymobiledevice3 nor idevicescreenshot (libimobiledevice) to capture the iPhone screen; install one. $(remote_hint ios-device)" >&2
        exit "$EXIT_UNAVAILABLE"
      fi
      ;;
  esac
  [ "$rc" -eq 0 ] || die "screenshot of $R_DEVICE failed (exit $rc)"
  is_png "$out" || die "screenshot $out is empty or not a PNG"
  printf '%s\n' "$out"
}

cmd_stop() {
  local i limit owner dev
  init_state
  if read_run; then
    if group_alive "$R_PID"; then
      kill -TERM -- "-$R_PID" 2>/dev/null || true
      limit=$(( STOP_TIMEOUT * 5 ))
      i=0
      while group_alive "$R_PID" && [ "$i" -lt "$limit" ]; do
        sleep 0.2
        i=$((i + 1))
      done
      if group_alive "$R_PID"; then
        note "process group $R_PID ignored TERM for ${STOP_TIMEOUT}s; sending KILL"
        kill -KILL -- "-$R_PID" 2>/dev/null || true
      fi
      echo "stopped device=$R_DEVICE pid=$R_PID"
    else
      echo "stopped (the run, pid $R_PID, had already exited)"
    fi
    is_phone "$R_DEVICE" && release_lock "$R_DEVICE" "$R_OWNER"
    clear_run
  else
    rm -f "$RUN_FILE"
    echo "stopped (nothing was running)"
    owner=$(resolve_owner)
    for dev in ios-device android-device; do
      release_lock "$dev" "$owner"
    done
  fi
  return 0
}

# --- arguments ------------------------------------------------------------------

[ $# -ge 1 ] || usage
CMD="$1"; shift
case "$CMD" in
  check|start|wait|status|logs|renew|screenshot|stop) ;;
  -h|--help) usage ;;
  *) echo "ERROR: unknown command: $CMD" >&2; usage ;;
esac

DEVICE="ios-simulator"
TARGET=""
WAIT=600
LEASE="${DEVICE_RUN_LEASE:-1800}"
SETTLE=10
PATTERN=""
TIMEOUT=600
LINES=80
OUT=""
OWNER=""
LOG=""
POLL="${DEVICE_RUN_POLL:-1}"
STOP_TIMEOUT="${DEVICE_RUN_STOP_TIMEOUT:-20}"

need_val() { [ $# -ge 2 ] && [ -n "$2" ] || usage_err "$1 needs a value"; }

while [ $# -gt 0 ]; do
  case "$CMD:$1" in
    check:--device|start:--device) need_val "$@"; DEVICE="$2"; shift 2 ;;
    start:--target) need_val "$@"; TARGET="$2"; shift 2 ;;
    start:--wait) need_val "$@"; WAIT="$2"; shift 2 ;;
    start:--lease) need_val "$@"; LEASE="$2"; shift 2 ;;
    start:--settle) need_val "$@"; SETTLE="$2"; shift 2 ;;
    wait:--pattern) need_val "$@"; PATTERN="$2"; shift 2 ;;
    wait:--timeout) need_val "$@"; TIMEOUT="$2"; shift 2 ;;
    logs:--lines) need_val "$@"; LINES="$2"; shift 2 ;;
    screenshot:--out) need_val "$@"; OUT="$2"; shift 2 ;;
    *:-h|*:--help) usage ;;
    *) usage_err "unknown option for $CMD: $1" ;;
  esac
done

case "$DEVICE" in
  ios-simulator|ios-device|android-device) ;;
  *) usage_err "invalid device '$DEVICE' (ios-simulator, ios-device or android-device)" ;;
esac
case "$TARGET" in
  *[!A-Za-z0-9._:-]*) usage_err "invalid --target '$TARGET' (must match ^[A-Za-z0-9._:-]+\$)" ;;
esac
valid_num "$WAIT" || usage_err "--wait must be a whole number of seconds"
valid_num "$SETTLE" || usage_err "--settle must be a whole number of seconds"
valid_num "$TIMEOUT" || usage_err "--timeout must be a whole number of seconds"
valid_num "$LINES" || usage_err "--lines must be a whole number"
if ! valid_num "$LEASE" || [ "$LEASE" -lt 1 ] || [ "$LEASE" -gt 86400 ]; then
  usage_err "lease must be a whole number of seconds from 1 to 86400 (--lease or DEVICE_RUN_LEASE)"
fi
valid_num "$STOP_TIMEOUT" || usage_err "DEVICE_RUN_STOP_TIMEOUT must be a whole number of seconds"
if ! printf '%s' "$POLL" | grep -Eq '^[0-9]+(\.[0-9]+)?$' ||
   ! printf '%s' "$POLL" | grep -q '[1-9]'; then
  usage_err "DEVICE_RUN_POLL must be a number of seconds above 0"
fi
if [ "$CMD" = wait ] && [ -z "$PATTERN" ]; then
  usage_err "wait needs --pattern ERE"
fi
if [ -n "${AGENTD_SESSION_ID:-}" ]; then
  case "$AGENTD_SESSION_ID" in
    *$'\n'*|*=*) usage_err "AGENTD_SESSION_ID must not contain a newline or '='" ;;
  esac
fi

case "$CMD" in
  check)      cmd_check; echo "ok device=$DEVICE" ;;
  start)      cmd_start ;;
  wait)       cmd_wait ;;
  status)     cmd_status ;;
  logs)       cmd_logs ;;
  renew)      cmd_renew ;;
  screenshot) cmd_screenshot ;;
  stop)       cmd_stop ;;
esac
