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
#   device-run.sh --help
#
#   --device D     ios-simulator (default), ios-device or android-device
#   --target ID    simulator UDID, iPhone UDID or adb serial,
#                  ^[A-Za-z0-9._:][A-Za-z0-9._:-]*$ (passed to the task as
#                  DEV_DEVICE_ID; also used by screenshot). A phone must be
#                  one of the host's declared phones (see Phones below).
#                  Default: on a simulator, the task's own choice
#                  (DEV_DEVICE_ID is then unset); on a phone, the first
#                  declared phone that is attached.
#   --wait SECS    phones: how long to wait for the device lock (default 600)
#   --lease SECS   phones: device lock lease, 1-86400 (default:
#                  $DEVICE_RUN_LEASE, else 1800). Run renew before it ends.
#   --settle SECS  start: seconds to watch the task before reporting it
#                  started (default 10); a task that dies in that time fails
#                  the start
#   --pattern ERE  wait: extended regex to look for in the run's log
#                  (an invalid regex is a usage error)
#   --timeout SECS wait: give up after SECS (default 600)
#   --lines N      logs: how many log lines to print (default 80)
#   --out PATH     screenshot: PNG to write, ending in .png, with no . or ..
#                  components, inside this worktree or the state dir (after
#                  resolving symlinks), and not an existing symlink or an
#                  existing file that is not a PNG. Default:
#                  <state dir>/screenshots/<UTC timestamp>-<device>.png
#
# check       Checks that mise is installed, that this project defines a
#             (non-global) dev:device task, and that this host has the
#             device's tools: ios-* need macOS with `xcrun simctl`
#             (simulator) or `xcrun devicectl` (device); android-device
#             needs adb (on PATH or via `mise exec`). For a phone it also
#             picks the declared phone to use (device-lock.sh phone) and
#             fails (69) if none is attached. Prints "ok device=D", with
#             " phone=ID" for a phone.
# start       Runs check, takes a start guard in the state dir (a second
#             concurrent start exits 1), refuses if a run of this worktree
#             is live, cleans up a dead one (its leftover process group and
#             lock), creates the log, takes the shared device lock for a
#             phone (the remote-test skill's device-lock.sh; owner
#             $AGENTD_SESSION_ID, else an id kept in the state dir), then
#             starts `mise run dev:device` in the background, in its own
#             process group, with DEV_DEVICE=D and DEV_DEVICE_ID=ID (with
#             --target, and always on a phone: the declared phone). If
#             start fails or is interrupted before the run is recorded, it
#             releases the lock it took. Prints
#             "started device=D pid=PID log=PATH".
# wait        Polls the run's log until ERE matches (exit 0, prints
#             "matched: LINE"), the run dies (exit 1, prints the log tail)
#             or the timeout ends (exit 124).
# status      Prints "running device=D pid=PID log=PATH lock=LOCK" or
#             "stopped".
# logs        Prints the tail of the current (or last) run's log.
# renew       Phones: renews the device lock with the run's owner and lease.
# screenshot  Takes a screenshot of the running app's device and prints its
#             absolute path as the last line. A phone run must record its
#             phone, which must still be declared and attached (else exit 1
#             or 69). ios-simulator: xcrun simctl io;
#             android-device: adb exec-out screencap; ios-device:
#             pymobiledevice3, else idevicescreenshot. Phones need our lock.
#             The capture goes to a temp dir (under <state dir>/tmp when that
#             is on the target's file system, else beside the target;
#             removed on exit, INT and TERM) and is moved into place only if
#             it is a PNG; a failed capture leaves the target untouched. An
#             existing PNG at --out (in the worktree or the state dir) is
#             overwritten.
# stop        Stops the run's process group (TERM, then KILL after
#             $DEVICE_RUN_STOP_TIMEOUT seconds), releases our device lock and
#             clears the run state (logs and screenshots are kept). Exits 0
#             if nothing is running.
#
# Phones: a session uses only the phones declared as this host's pipeline
# phones (dokipen/mobile-pipeline runners.yaml, hosts.<host>.phones),
# through the host allow-list that device-lock.sh reads (<lock dir>/
# phones.tsv, written by device-lock.sh sync-phones; see that script).
# start always passes the chosen phone as DEV_DEVICE_ID, so the
# dev:device task must use DEV_DEVICE_ID when it is set. An undeclared
# --target, the owner's own phone for example, is refused (exit 69), and
# with no declared phone attached check and start exit 69 naming the
# declared phones that are missing.
#
# Signalling rule: the run file records the task's pid (also its process
# group id) and the leader's start time as its identity: field 22
# (starttime, in clock ticks) of /proc/<pid>/stat where that exists
# (Linux), else `ps -o lstart=`; exec changes neither. pids 0 and 1, and a run file without a valid
# pid, are rejected outright. The group is signalled only if (a) the leader
# is alive and its start time equals the recorded identity, or (b) the
# leader is gone, an identity was recorded, and live processes are still in
# the process group whose id is the recorded pid (a pgid cannot be reused
# while its group has members, so these are the task's orphaned children,
# e.g. a dev server left behind by mise; this relies on the OS not handing
# out a pid while it is the id of a live process group, which holds on
# Linux and macOS). A live leader with another start time is a reused pid
# and is never signalled. start's own just-launched
# child is killed by its group in the same way when it dies while settling.
#
# Output from the task (wait's matched line, logs and log tails) and the
# lock status that status prints have control characters other than tab and
# newline removed (C0, DEL and the UTF-8 encoded C1 range U+0080-U+009F),
# and each line is cut to 500 bytes.
#
# Lock owner: ${AGENTD_SESSION_ID:-local}-<8 hex digits of the cksum of the
# absolute state dir path> (session id cut to [A-Za-z0-9._:-]), kept in <state dir>/owner-id. It is unique per
# worktree, so two worktrees in one agentd session never renew or release
# each other's phone lock. start reclaims a lock this owner already holds
# when no run of this worktree is live (a leftover of an earlier run).
#
# The device lock's keepalive and the dev:device task inherit this
# environment, so when agentd reaps a dead session's jobs they die with it
# and the lock frees within ~2 minutes. The lock still expires when the
# lease ends: on long runs, run renew before then.
#
# State dir: $DEVICE_RUN_STATE_DIR, else <git dir of this worktree>/device-run
# (mode 700; refused if it is a symlink or not owned by the current user).
# It holds the run file, logs/, screenshots/, tmp/, the start guard and
# the lock owner id. A corrupt run file is removed after releasing any
# phone lock our owner holds (nothing is signalled). The script runs under umask 077, so all of these
# are private; the dev:device task runs with the caller's umask.
#
# Environment:
#   DEVICE_RUN_STATE_DIR     state dir (see above)
#   DEVICE_RUN_LEASE         default phone lock lease in seconds (1800)
#   DEVICE_RUN_POLL          seconds between log polls in wait (1)
#   DEVICE_RUN_STOP_TIMEOUT  seconds to wait after TERM before KILL (20)
#   AGENTD_SESSION_ID        lock owner prefix (else "local")
#   DEVICE_RUN_PROC_ROOT     proc file system for process identities
#                            (default /proc; for tests)
#   REMOTE_TEST_LOCK_*       passed through to device-lock.sh
#
# Exit codes:
#   0    ok (also --help)
#   1    error (start in progress or run already live, no live run, task
#        died, lock not ours, screenshot failed or target refused, state dir
#        unusable)
#   2    usage error (incl. an invalid regex or a disallowed --out path)
#   3    NO MISE: mise is not installed
#   4    NO DEV:DEVICE TASK: the project defines no dev:device task
#   69   NO CAPABILITY / NOT ATTACHED (incl. no declared phone attached,
#        an undeclared --target or no phone allow-list) / no screenshot
#        tool on this host
#        (use the remote-test skill on a host that has the device)
#   75   BUSY: another owner holds the device lock
#   124  wait timed out

set -euo pipefail

CALLER_UMASK=$(umask)
umask 077

EXIT_NO_MISE=3
EXIT_NO_TASK=4
EXIT_UNAVAILABLE=69
EXIT_BUSY=75
EXIT_TIMEOUT=124
MAX_LINE=500

SCRIPT_DIR="$(CDPATH="" cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
LOCK_SH="$SCRIPT_DIR/../../remote-test/scripts/device-lock.sh"

# usage [RC]: prints the header; to stdout for --help (RC 0), else stderr.
usage() {
  local rc="${1:-2}"
  if [ "$rc" = 0 ]; then
    awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0"
  else
    awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0" >&2
  fi
  exit "$rc"
}

die()       { echo "ERROR: $*" >&2; exit 1; }
usage_err() { echo "ERROR: $*" >&2; echo "Run with --help for usage." >&2; exit 2; }
note()      { echo "device-run: $*" >&2; }

# valid_num VALUE: 1-9 digits, no leading zero unless "0".
valid_num() {
  case "$1" in ''|*[!0-9]*|0?*) return 1 ;; esac
  [ "${#1}" -le 9 ]
}

# valid_pid VALUE: a number above 1 (never signal 0, 1 or -1).
valid_pid() { valid_num "$1" && [ "$1" -gt 1 ]; }

short_host() { hostname -s 2>/dev/null || hostname 2>/dev/null || echo unknown; }

is_phone() { [ "$1" = ios-device ] || [ "$1" = android-device ]; }

remote_hint() {
  echo "Run it on a host that has it with the remote-test skill: remote-test.sh start --device $1 ..."
}

# resolve_phone: sets PHONE_ID to the phone this host may use for $DEVICE
# (device-lock.sh phone): a phone declared in the host's allow-list, never
# another attached phone. With --target, that phone, which must be
# declared. Exits 69 (with device-lock.sh's NOT ATTACHED line) when no
# declared phone is usable.
PHONE_ID=""
resolve_phone() {
  local rc=0
  if [ -n "$TARGET" ]; then
    PHONE_ID=$(bash "$LOCK_SH" phone --device "$DEVICE" --id "$TARGET") || rc=$?
  else
    PHONE_ID=$(bash "$LOCK_SH" phone --device "$DEVICE") || rc=$?
  fi
  case "$rc" in
    0) ;;
    69) remote_hint "$DEVICE" >&2; exit "$EXIT_UNAVAILABLE" ;;
    *) die "device-lock.sh phone failed (exit $rc)" ;;
  esac
  [ -n "$PHONE_ID" ] || die "device-lock.sh phone printed no phone id"
}

# Strips control characters but tab and newline, and cuts each line.
sanitize() {
  LC_ALL=C perl -pe 's/[\x00-\x08\x0b-\x1f\x7f]//g; s/\xc2[\x80-\x9f]//g; s/^([^\n]{'"$MAX_LINE"'})[^\n]*/$1/'
}

# phys_dir DIR: DIR with symlinks resolved.
phys_dir() { ( CDPATH="" cd -P -- "$1" 2>/dev/null && pwd -P ); }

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
  while [ "${d%/}" != "$d" ] && [ "$d" != / ]; do d="${d%/}"; done
  [ -L "$d" ] && die "state dir $d is a symlink; refusing it"
  mkdir -p "$d" || die "cannot create state dir $d"
  [ -d "$d" ] && [ ! -L "$d" ] || die "state dir $d is not a directory"
  [ -O "$d" ] || die "state dir $d is not owned by the current user"
  chmod 700 "$d" || die "cannot chmod 700 $d"
  printf '%s\n' "$d"
}

STATE=""
RUN_FILE=""
init_state() {
  STATE=$(state_dir)
  RUN_FILE="$STATE/run"
}

# Reads the run file into R_PID, R_IDENT, R_DEVICE, R_TARGET, R_OWNER,
# R_LEASE and R_LOG (its started= line is for people reading the file).
# Returns 1 if there is no run file, or its pid is not valid (0 and 1 are
# rejected) or its device is unknown.
read_run() {
  R_PID=""; R_IDENT=""; R_DEVICE=""; R_TARGET=""; R_OWNER=""; R_LEASE=""; R_LOG=""
  local k v
  [ -f "$RUN_FILE" ] || return 1
  while IFS='=' read -r k v || [ -n "$k" ]; do
    case "$k" in
      pid) R_PID="$v" ;;
      ident) R_IDENT="$v" ;;
      device) R_DEVICE="$v" ;;
      target) R_TARGET="$v" ;;
      owner) R_OWNER="$v" ;;
      lease) R_LEASE="$v" ;;
      log) R_LOG="$v" ;;
    esac
  done < "$RUN_FILE"
  valid_pid "$R_PID" || return 1
  case "$R_DEVICE" in ios-simulator|ios-device|android-device) ;; *) return 1 ;; esac
  return 0
}

# write_run PID IDENT
write_run() {
  local tmp="$RUN_FILE.tmp.$$"
  rm -f "$tmp"
  ( set -C
    {
      printf 'pid=%s\n' "$1"
      printf 'ident=%s\n' "$2"
      printf 'device=%s\n' "$DEVICE"
      printf 'target=%s\n' "$TARGET"
      printf 'owner=%s\n' "$OWNER"
      printf 'lease=%s\n' "$LEASE"
      printf 'log=%s\n' "$LOG"
      printf 'started=%s\n' "$(date +%s)"
    } > "$tmp"
  ) || return 1
  mv -f "$tmp" "$RUN_FILE"
}

clear_run() { rm -f "$RUN_FILE"; }

# --- processes ------------------------------------------------------------------

PROC_ROOT="${DEVICE_RUN_PROC_ROOT:-/proc}"

# proc_ident PID: the process's start time; empty if there is no such
# process. From /proc/<pid>/stat field 22 ("proc:<ticks>") where readable,
# parsed after the last ")" so a command name with spaces or parentheses
# cannot shift the fields; else `ps -o lstart=`, whitespace-normalized.
proc_ident() {
  local line rest t
  if [ -r "$PROC_ROOT/$1/stat" ] && { read -r line < "$PROC_ROOT/$1/stat"; } 2>/dev/null; then
    rest="${line##*)}"
    # shellcheck disable=SC2086  # split the fields after the command name
    set -- $rest
    # $1 is field 3 (state), so field 22 is $20.
    if [ $# -ge 20 ]; then
      t="${20}"
      case "$t" in ''|*[!0-9]*) ;; *) printf 'proc:%s\n' "$t"; return 0 ;; esac
    fi
    return 0
  fi
  LC_ALL=C ps -p "$1" -o lstart= 2>/dev/null | tr -s ' \t' '  ' | sed 's/^ //; s/ $//'
}

# proc_present PID: a non-zombie process with this pid exists.
proc_present() {
  local st
  st=$(ps -p "$1" -o stat= 2>/dev/null | tr -d ' ') || return 1
  [ -n "$st" ] || return 1
  case "$st" in Z*) return 1 ;; esac
  return 0
}

# proc_pgid PID
proc_pgid() { ps -p "$1" -o pgid= 2>/dev/null | tr -d ' '; }

# group_alive PGID: any non-zombie process is in the process group.
group_alive() {
  ps -A -o pgid= -o stat= 2>/dev/null |
    awk -v g="$1" '$1 == g && $2 !~ /^Z/ { found = 1 } END { exit !found }'
}

# leader_matches PID IDENT: the leader is alive and has the recorded identity.
leader_matches() {
  [ -n "$2" ] && proc_present "$1" && [ "$(proc_ident "$1")" = "$2" ]
}

# run_alive PID IDENT: the recorded leader is alive, has its identity and
# leads its own process group.
run_alive() {
  valid_pid "$1" && leader_matches "$1" "$2" && [ "$(proc_pgid "$1")" = "$1" ]
}

# may_signal PID IDENT [own]: the signalling rule in the header. With "own"
# (start's just-launched child) the pid is ours, so no identity is needed.
may_signal() {
  valid_pid "$1" || return 1
  if proc_present "$1"; then
    [ "${3:-}" = own ] && return 0
    leader_matches "$1" "$2"
    return
  fi
  { [ -n "$2" ] || [ "${3:-}" = own ]; } && group_alive "$1"
}

# kill_group PID IDENT [own]: TERM the group (or the lone leader if it has
# no group of its own yet), wait up to STOP_TIMEOUT, then KILL. Returns 1 if
# there was nothing it may signal.
kill_group() {
  local pid="$1" ident="$2" mode="${3:-}" i limit
  if ! may_signal "$pid" "$ident" "$mode"; then
    if proc_present "$pid" && [ "$mode" != own ]; then
      note "pid $pid is now another process (start time differs); not signalling it"
    fi
    return 1
  fi
  kill -TERM -- "-$pid" 2>/dev/null || kill -TERM "$pid" 2>/dev/null || true
  limit=$(( STOP_TIMEOUT * 10 ))
  i=0
  while [ "$i" -lt "$limit" ] && { group_alive "$pid" || may_signal "$pid" "$ident" "$mode"; }; do
    sleep 0.1
    i=$((i + 1))
  done
  if group_alive "$pid" || may_signal "$pid" "$ident" "$mode"; then
    note "process group $pid ignored TERM for ${STOP_TIMEOUT}s; sending KILL"
    kill -KILL -- "-$pid" 2>/dev/null || kill -KILL "$pid" 2>/dev/null || true
  fi
  return 0
}

# --- lock -------------------------------------------------------------------------

# owner_for_env: ${AGENTD_SESSION_ID:-local}-<8 hex of the state dir's
# cksum>. The session part keeps only [A-Za-z0-9._:-], so device-lock's
# status shows the id unchanged.
owner_for_env() {
  local crc sid
  crc=$(printf '%s' "$STATE" | cksum | awk '{ print $1 }')
  sid=$(printf '%s' "${AGENTD_SESSION_ID:-}" | LC_ALL=C tr -cd 'A-Za-z0-9._:-')
  printf '%s-%08x\n' "${sid:-local}" "$crc"
}

# resolve_owner [new]: the lock owner of this state dir. "new" (start)
# computes it for the current environment and stores it in owner-id; else
# the stored one (the owner of the last start here), or the computed one.
resolve_owner() {
  local f="$STATE/owner-id" id=""
  if [ "${1:-}" = new ]; then
    id=$(owner_for_env)
    printf '%s\n' "$id" > "$f" || die "cannot write $f"
  else
    { read -r id < "$f"; } 2>/dev/null || true
    case "$id" in *=*) id="" ;; esac
    [ -n "$id" ] || id=$(owner_for_env)
  fi
  printf '%s\n' "$id"
}

# release_own_phone_locks: releases any phone lock our owner holds.
release_own_phone_locks() {
  local owner dev
  owner=$(resolve_owner)
  for dev in ios-device android-device; do
    release_lock "$dev" "$owner"
  done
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
  command -v perl >/dev/null 2>&1 ||
    die "perl is required (it starts the task in its own process group and sanitizes its output)"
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
  if is_phone "$DEVICE"; then resolve_phone; fi
}

# tail_log FILE N: prints the last N lines of FILE (sanitized) to stderr.
tail_log() {
  [ -f "$1" ] || return 0
  echo "--- last $2 lines of $1 ---" >&2
  tail -n "$2" "$1" | sanitize >&2 || true
  echo "---" >&2
}

# --- start ------------------------------------------------------------------------

GUARD=""
GUARD_OWNED=0
LOCK_TAKEN=0
RUN_RECORDED=0
CHILD=""

# Runs on any exit of start: kills a launched but unrecorded task, releases
# a lock taken for a run that was never recorded, and frees the guard.
start_cleanup() {
  trap - EXIT INT TERM HUP
  if [ -n "$CHILD" ] && [ "$RUN_RECORDED" = 0 ]; then
    kill_group "$CHILD" "" own >/dev/null 2>&1 || true
  fi
  if [ "$LOCK_TAKEN" = 1 ] && [ "$RUN_RECORDED" = 0 ]; then
    release_lock "$DEVICE" "$OWNER"
  fi
  if [ "$GUARD_OWNED" = 1 ]; then rm -rf "$GUARD"; fi
}

# guard_state DIR: the guard's contents, to detect a change.
guard_state() { cat "$1/pid" "$1/ident" 2>/dev/null || true; }

# Takes the start guard: an atomic mkdir holding the starter's pid and
# identity. A guard whose starter is gone (no such pid, or one with another
# identity), or that got no pid within 60s, is reclaimed once: moved aside
# to a unique name, checked to be the guard judged stale (else put back),
# then removed, so a racing reclaimer never deletes a fresh guard.
take_guard() {
  local holder="" hident="" try judged aside
  GUARD="$STATE/start.guard"
  for try in 1 2; do
    if mkdir "$GUARD" 2>/dev/null; then
      GUARD_OWNED=1
      proc_ident "$$" > "$GUARD/ident" || true
      printf '%s\n' "$$" > "$GUARD/pid"
      return 0
    fi
    [ "$try" = 1 ] || break
    judged=$(guard_state "$GUARD")
    holder=""; hident=""
    { read -r holder < "$GUARD/pid"; } 2>/dev/null || true
    { read -r hident < "$GUARD/ident"; } 2>/dev/null || true
    if valid_pid "$holder"; then
      if proc_present "$holder" && { [ -z "$hident" ] || [ "$(proc_ident "$holder")" = "$hident" ]; }; then
        break
      fi
    elif [ -z "$(find "$GUARD" -maxdepth 0 -mmin +1 2>/dev/null)" ]; then
      break
    fi
    aside="$STATE/start.guard.stale.$$.${RANDOM}"
    mv "$GUARD" "$aside" 2>/dev/null || continue
    if [ "$(guard_state "$aside")" != "$judged" ]; then
      [ -e "$GUARD" ] || mv "$aside" "$GUARD" 2>/dev/null || true
      rm -rf "$aside" 2>/dev/null || true
      break
    fi
    note "removed a stale start guard (starter ${holder:-unknown} is gone)"
    rm -rf "$aside"
  done
  die "start already in progress or live run in this worktree (start guard $GUARD${holder:+ held by pid $holder})"
}

cmd_start() {
  local ts rc pid ident i
  cmd_check
  # A phone run always names its phone, so dev:device and screenshot use
  # the declared phone and never pick another attached one themselves.
  if is_phone "$DEVICE"; then TARGET="$PHONE_ID"; fi
  init_state
  trap start_cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  take_guard

  if read_run; then
    if run_alive "$R_PID" "$R_IDENT"; then
      die "start already in progress or live run: a run of this worktree is live (device=$R_DEVICE pid=$R_PID log=$R_LOG); stop it first (device-run.sh stop)"
    fi
    note "cleaning up a run that is no longer live (pid $R_PID)"
    kill_group "$R_PID" "$R_IDENT" || true
    if is_phone "$R_DEVICE"; then release_lock "$R_DEVICE" "$R_OWNER"; fi
    clear_run
  elif [ -e "$RUN_FILE" ]; then
    note "removing an unreadable run file (releasing our phone locks, signalling nothing)"
    release_own_phone_locks
    clear_run
  fi

  mkdir -p "$STATE/logs" || die "cannot create $STATE/logs"
  ts=$(date -u +%Y%m%dT%H%M%SZ)
  LOG="$STATE/logs/$ts-$DEVICE-$$.log"
  : > "$LOG" || die "cannot create $LOG"
  printf '%s\n' "$LOG" > "$STATE/last-log"

  OWNER=""
  if is_phone "$DEVICE"; then
    OWNER=$(resolve_owner new)
    if lock_held_by "$DEVICE" "$OWNER"; then
      note "reclaiming our own leftover $DEVICE lock (owner $OWNER; no run of this worktree is live)"
    fi
    # Set before acquire, so a signal during --wait still releases it
    # (a release by a non-owner is refused, so this is harmless).
    LOCK_TAKEN=1
    rc=0
    "$LOCK_SH" acquire --device "$DEVICE" --owner "$OWNER" --lease "$LEASE" --wait "$WAIT" >&2 || rc=$?
    case "$rc" in
      0) note "took the $DEVICE lock (owner $OWNER, lease ${LEASE}s)" ;;
      69) remote_hint "$DEVICE" >&2; exit "$EXIT_UNAVAILABLE" ;;
      75) exit "$EXIT_BUSY" ;;
      *) die "device-lock.sh acquire failed (exit $rc)" ;;
    esac
  fi

  # Own process group (macOS has no setsid binary) so stop can end the
  # whole tree; stdin closed, output to the log, the caller's umask.
  (
    umask "$CALLER_UMASK"
    trap - EXIT INT TERM HUP
    unset DEV_DEVICE_ID
    export DEV_DEVICE="$DEVICE"
    if [ -n "$TARGET" ]; then export DEV_DEVICE_ID="$TARGET"; fi
    exec perl -e 'setpgrp(0, 0); exec @ARGV or die "exec $ARGV[0]: $!\n"' -- \
      mise run dev:device
  ) </dev/null >>"$LOG" 2>&1 &
  pid=$!
  CHILD="$pid"
  ident=$(proc_ident "$pid") || ident=""
  [ -n "$ident" ] || die "mise run dev:device (pid $pid) exited at once, or its start time could not be read; see $LOG"
  write_run "$pid" "$ident" || die "cannot write the run file $RUN_FILE"
  RUN_RECORDED=1

  # Let perl make its process group (up to 2s) before judging the run.
  i=0
  while [ "$i" -lt 20 ] && proc_present "$pid" && [ "$(proc_pgid "$pid")" != "$pid" ]; do
    sleep 0.1
    i=$((i + 1))
  done
  i=0
  while [ "$i" -lt "$SETTLE" ]; do
    run_alive "$pid" "$ident" || break
    sleep 1
    i=$((i + 1))
  done
  if ! run_alive "$pid" "$ident"; then
    echo "ERROR: mise run dev:device exited during the first ${SETTLE}s" >&2
    tail_log "$LOG" 40
    kill_group "$pid" "$ident" own || true
    clear_run
    RUN_RECORDED=0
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
  run_alive "$R_PID" "$R_IDENT" ||
    die "the run (pid $R_PID) is no longer live; see device-run.sh logs, then start it again"
}

cmd_wait() {
  local deadline rc
  need_run
  deadline=$(( $(date +%s) + TIMEOUT ))
  while :; do
    if [ -f "$R_LOG" ]; then
      rc=0
      grep -aEq -- "$PATTERN" "$R_LOG" || rc=$?
      case "$rc" in
        0)
          echo "matched: $(grep -aE -m 1 -- "$PATTERN" "$R_LOG" | sanitize)"
          return 0 ;;
        1) ;;
        *) die "grep failed on $R_LOG (exit $rc)" ;;
      esac
    fi
    if ! run_alive "$R_PID" "$R_IDENT"; then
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
  if read_run && run_alive "$R_PID" "$R_IDENT"; then
    if is_phone "$R_DEVICE"; then
      lock=$("$LOCK_SH" status --device "$R_DEVICE" 2>/dev/null | sanitize | tr '\n' ' ') || lock="unknown"
      lock="${lock% }"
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
  tail -n "$LINES" "$log" | sanitize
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

# resolve_out PATH: checks --out and sets SHOT to its absolute path, with
# its directory resolved through symlinks (and created when allowed).
resolve_out() {
  local out="$1" dir base existing rest phys pdir top="" root ok=0
  case "$out" in /*) ;; *) out="$PWD/$out" ;; esac
  case "$out" in
    *.png) ;;
    *) usage_err "--out must end in .png: $1" ;;
  esac
  case "/$out/" in
    */../*|*/./*) usage_err "--out must not contain . or .. components: $1" ;;
  esac
  dir="${out%/*}"; base="${out##*/}"
  [ -n "$dir" ] || dir=/
  [ "$base" != .png ] || usage_err "--out needs a file name: $1"
  # Resolve the deepest existing directory; the rest does not exist yet.
  existing="$dir"; rest=""
  while [ ! -d "$existing" ]; do
    rest="/${existing##*/}$rest"
    existing="${existing%/*}"
    [ -n "$existing" ] || existing=/
  done
  phys=$(phys_dir "$existing") || die "cannot resolve $existing"
  pdir="${phys%/}$rest"
  [ -n "$pdir" ] || pdir=/
  if top=$(git rev-parse --show-toplevel 2>/dev/null) && [ -n "$top" ]; then
    top=$(phys_dir "$top") || top=""
  else
    top=""
  fi
  for root in "$(phys_dir "$STATE")" "$top"; do
    [ -n "$root" ] || continue
    case "$pdir/" in "${root%/}/"*) ok=1 ;; esac
  done
  [ "$ok" = 1 ] ||
    usage_err "--out must be inside this worktree${top:+ ($top)} or the state dir ($STATE): $1"
  mkdir -p "$pdir" || die "cannot create $pdir"
  SHOT="$pdir/$base"
  [ -L "$SHOT" ] && die "--out $SHOT is a symlink; refusing to write through it"
  if [ -e "$SHOT" ]; then
    [ -f "$SHOT" ] || die "--out $SHOT exists and is not a regular file"
    is_png "$SHOT" || die "--out $SHOT exists and is not a PNG; refusing to overwrite it"
  fi
  return 0
}

SHOT_TMP=""
# fs_of DIR: the file system DIR is on (df -P's first column).
fs_of() { df -P "$1" 2>/dev/null | awk 'NR == 2 { print $1 }'; }

cmd_screenshot() {
  local ts n rc cap tmpbase
  need_live_run
  if is_phone "$R_DEVICE" && ! lock_held_by "$R_DEVICE" "$R_OWNER"; then
    die "the $R_DEVICE lock is not held by this run (owner $R_OWNER); not touching the device"
  fi
  # A phone run must name its phone, and the phone must still be declared:
  # never let adb or the iOS tools pick whichever phone they see first.
  if is_phone "$R_DEVICE"; then
    [ -n "$R_TARGET" ] ||
      die "this $R_DEVICE run records no phone (started by an older device-run.sh?); stop it and start it again"
    rc=0
    bash "$LOCK_SH" phone --device "$R_DEVICE" --id "$R_TARGET" >/dev/null || rc=$?
    case "$rc" in
      0) ;;
      69) exit "$EXIT_UNAVAILABLE" ;;
      *) die "device-lock.sh phone failed (exit $rc)" ;;
    esac
  fi
  if [ -n "$OUT" ]; then
    resolve_out "$OUT"
  else
    mkdir -p "$STATE/screenshots" || die "cannot create $STATE/screenshots"
    ts=$(date -u +%Y%m%dT%H%M%SZ)
    SHOT="$STATE/screenshots/$ts-$R_DEVICE.png"
    n=1
    while [ -e "$SHOT" ] || [ -L "$SHOT" ]; do
      SHOT="$STATE/screenshots/$ts-$R_DEVICE-$n.png"
      n=$((n + 1))
    done
  fi
  # The temp dir goes under the state dir when the move into place stays on
  # one file system (an atomic rename), else beside the target. It is
  # removed however the script ends.
  trap 'rm -rf "${SHOT_TMP:-}"' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  mkdir -p "$STATE/tmp" || die "cannot create $STATE/tmp"
  tmpbase="$STATE/tmp"
  if [ "$(fs_of "$STATE/tmp")" != "$(fs_of "${SHOT%/*}")" ]; then
    tmpbase="${SHOT%/*}"
  fi
  SHOT_TMP=$(mktemp -d "$tmpbase/.device-run-shot.XXXXXX") ||
    die "cannot create a temp dir in $tmpbase"
  cap="$SHOT_TMP/shot.png"

  rc=0
  case "$R_DEVICE" in
    ios-simulator)
      xcrun simctl io "${R_TARGET:-booted}" screenshot "$cap" >&2 || rc=$?
      ;;
    android-device)
      run_adb -s "$R_TARGET" exec-out screencap -p > "$cap" || rc=$?
      ;;
    ios-device)
      if command -v pymobiledevice3 >/dev/null 2>&1; then
        pymobiledevice3 developer dvt screenshot --udid "$R_TARGET" "$cap" >&2 || rc=$?
      elif command -v idevicescreenshot >/dev/null 2>&1; then
        idevicescreenshot -u "$R_TARGET" "$cap" >&2 || rc=$?
      else
        echo "NO SCREENSHOT TOOL: $(short_host) has neither pymobiledevice3 nor idevicescreenshot (libimobiledevice) to capture the iPhone screen; install one. $(remote_hint ios-device)" >&2
        exit "$EXIT_UNAVAILABLE"
      fi
      ;;
  esac
  [ "$rc" -eq 0 ] || die "screenshot of $R_DEVICE failed (exit $rc); $SHOT left untouched"
  is_png "$cap" || die "the $R_DEVICE screenshot is empty or not a PNG; $SHOT left untouched"
  mv -f "$cap" "$SHOT" || die "cannot move the screenshot to $SHOT"
  printf '%s\n' "$SHOT"
}

cmd_stop() {
  init_state
  if read_run; then
    if kill_group "$R_PID" "$R_IDENT"; then
      echo "stopped device=$R_DEVICE pid=$R_PID"
    else
      echo "stopped (the run, pid $R_PID, had already exited)"
    fi
    if is_phone "$R_DEVICE"; then release_lock "$R_DEVICE" "$R_OWNER"; fi
    clear_run
  else
    if [ -e "$RUN_FILE" ]; then note "removing an unreadable run file (not signalling anything)"; fi
    release_own_phone_locks
    clear_run
    echo "stopped (nothing was running)"
  fi
  return 0
}

# --- arguments ------------------------------------------------------------------

[ $# -ge 1 ] || usage
CMD="$1"; shift
case "$CMD" in
  check|start|wait|status|logs|renew|screenshot|stop) ;;
  -h|--help) usage 0 ;;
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
SHOT=""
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
    *:-h|*:--help) usage 0 ;;
    *) usage_err "unknown option for $CMD: $1" ;;
  esac
done

case "$DEVICE" in
  ios-simulator|ios-device|android-device) ;;
  *) usage_err "invalid device '$DEVICE' (ios-simulator, ios-device or android-device)" ;;
esac
case "$TARGET" in
  '') ;;
  -*|*[!A-Za-z0-9._:-]*)
    usage_err "invalid --target '$TARGET' (must match ^[A-Za-z0-9._:][A-Za-z0-9._:-]*\$)" ;;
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
if [ "$CMD" = wait ]; then
  [ -n "$PATTERN" ] || usage_err "wait needs --pattern ERE"
  _rc=0
  grep -Eq -- "$PATTERN" </dev/null 2>/dev/null || _rc=$?
  [ "$_rc" -le 1 ] || usage_err "invalid --pattern (not an extended regex): $PATTERN"
fi
if [ -n "${AGENTD_SESSION_ID:-}" ]; then
  case "$AGENTD_SESSION_ID" in
    *$'\n'*|*=*) usage_err "AGENTD_SESSION_ID must not contain a newline or '='" ;;
  esac
fi

case "$CMD" in
  check)      cmd_check; echo "ok device=$DEVICE${PHONE_ID:+ phone=$PHONE_ID}" ;;
  start)      cmd_start ;;
  wait)       cmd_wait ;;
  status)     cmd_status ;;
  logs)       cmd_logs ;;
  renew)      cmd_renew ;;
  screenshot) cmd_screenshot ;;
  stop)       cmd_stop ;;
esac
