#!/usr/bin/env bash
# device-lock.sh — host-side lock for a shared physical test device. It is
# the one lock for android-device (a phone on USB) and ios-device (an
# iPhone paired with this Mac), used both by delegated remote-test runs and
# by sessions on the device host that use a phone directly.
#
# Usage:
#   device-lock.sh acquire [--device NAME] [--wait SECS] [--owner ID] [--lease SECS]
#   device-lock.sh renew   [--device NAME] [--owner ID] [--lease SECS]
#   device-lock.sh release [--device NAME] [--owner ID] [--force]
#   device-lock.sh status  [--device NAME]
#
#   --device NAME  device to lock, ^[a-z0-9-]+$ (default: android-device)
#   --wait SECS    keep retrying for up to SECS seconds (default: 0)
#   --owner ID     lock owner (default: $AGENTD_SESSION_ID, else "pid-$$")
#   --lease SECS   the lock expires this long after acquire/renew (default:
#                  $REMOTE_TEST_LOCK_LEASE, else $REMOTE_TEST_LOCK_TTL,
#                  else 600). --ttl SECS is an alias.
#   --force        release even if another owner holds the lock
#
# acquire takes the lock; re-acquiring by the same owner renews it. renew
# extends a lock this owner holds (exit 1 if it is free or held by another
# owner). Run renew before the lease ends on long runs. release frees it.
#
# Attach check: before touching the lock, acquire checks that the device
# is attached to this host, and exits 69 with "NOT ATTACHED: <device> is
# not attached to <host>: <detail>" if not. android-device needs `adb
# devices` to list a serial in the "device" state (unauthorized or offline
# do not count). ios-device needs `xcrun devicectl list devices` to list a
# paired iOS device whose tunnel is not "unavailable" (needs jq). Other
# device names are not checked. REMOTE_TEST_DEVICE_CHECK=0 skips the check
# (escape hatch, e.g. when the tools misreport a device that is there).
#
# Lock location: $REMOTE_TEST_LOCK_DIR/<device> when set. Otherwise
# <agentd root>/locks/<device>, where the agentd root is derived from the
# repo clone this runs in (<root>/repos/<owner>/<repo>).
#
# The lock is an atomic mkdir of the lock dir, holding an "owner" file with
# id=, epoch= (time of acquire/renew), expires= (epoch + lease), host= and
# kpid= lines, and a "beat" file. After acquire/renew a detached keepalive
# process (pid in kpid=) rewrites "beat" with the time every
# $REMOTE_TEST_LOCK_BEAT seconds. It inherits the caller's environment, so
# when agentd reaps a dead session's jobs it dies too. It exits when the
# lock is gone, changes owner, gets a new keepalive, or expires.
#
# A lock with a readable owner file is stale when: now > expires; or its
# epoch is more than 300s in the future; or, if it has kpid=, its last
# heartbeat (the newer of epoch and beat) is more than
# $REMOTE_TEST_LOCK_GRACE seconds old (the holder's session died). An
# owner file without expires= (older format) expires at epoch + lease and
# has no heartbeat rule. A lock without a readable owner file is judged by
# the lock dir's age (60s grace). Stale locks are reclaimed by acquire.
#
# The lock is cooperative: --owner, --lease and --force are not
# authenticated, so it only coordinates processes that trust each other
# (the same user).
#
# Safety: the lock parent must be absolute, have no . or .. components, and
# not be / or a system dir (/usr, /bin, /etc, /var, /System, /Users, /home,
# /opt). epoch= and expires= must have 1-12 digits and kpid= 1-10, else
# the owner file is unreadable. A lock dir is removed only if it holds
# nothing but its owner and beat files (and their temp files); else it is
# put back and the command fails with exit 1. A reclaim re-checks the
# owner and beat files after moving the lock aside and puts it back if
# they changed and it is no longer stale. Release re-checks the owner
# after moving the lock aside and puts it back (exit 1) if the lock
# changed hands in between. Release does not kill the keepalive; it exits
# on its next beat.
#
# Environment:
#   REMOTE_TEST_LOCK_DIR     directory that holds the device locks
#   REMOTE_TEST_LOCK_LEASE   default lease in seconds (600)
#   REMOTE_TEST_LOCK_TTL     older name for REMOTE_TEST_LOCK_LEASE
#   REMOTE_TEST_LOCK_GRACE   max heartbeat age in seconds (90)
#   REMOTE_TEST_LOCK_BEAT    seconds between keepalive beats (30)
#   REMOTE_TEST_LOCK_POLL    seconds between retries with --wait (5)
#   REMOTE_TEST_DEVICE_CHECK set to 0 to skip the attach check
#
# Exit codes:
#   0   acquired / renewed / released / status printed
#   1   other error (e.g. release or renew by a non-owner, renew of a free
#       lock, lock dir not derivable or unsafe, unexpected files in a lock
#       dir, lock changed hands)
#   2   usage error
#   69  NOT ATTACHED: the device is not attached to this host
#   75  BUSY: the lock is held by another owner
#       ("BUSY: held by <id> since <epoch> on <host>" on stderr)

set -euo pipefail

EXIT_BUSY=75
EXIT_NOT_ATTACHED=69

usage() {
  awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0" >&2
  exit 2
}

die()       { echo "ERROR: $*" >&2; exit 1; }
usage_err() { echo "ERROR: $*" >&2; exit 2; }

is_uint() { case "$1" in ''|*[!0-9]*) return 1 ;; *) return 0 ;; esac; }

# valid_num VALUE MAXLEN: VALUE is 1..MAXLEN digits (so arithmetic on it
# cannot overflow).
valid_num() { is_uint "$1" && [ "${#1}" -le "$2" ]; }

is_number() { printf '%s' "$1" | grep -Eq '^[0-9]+(\.[0-9]+)?$'; }

short_host() { hostname -s 2>/dev/null || hostname 2>/dev/null || echo unknown; }

# Prints the directory holding the device locks.
lock_parent() {
  if [ -n "${REMOTE_TEST_LOCK_DIR:-}" ]; then
    printf '%s\n' "$REMOTE_TEST_LOCK_DIR"
    return 0
  fi
  local common clone repo owner rest
  common=$(git rev-parse --path-format=absolute --git-common-dir 2>/dev/null) ||
    die "not inside a git repo; cannot derive the agentd root. Set REMOTE_TEST_LOCK_DIR."
  clone="${common%/}"
  clone="${clone%/.git}"
  repo="${clone##*/}"
  rest="${clone%/*}"
  owner="${rest##*/}"
  rest="${rest%/*}"
  if [ -z "$repo" ] || [ -z "$owner" ] || [ "${rest##*/}" != "repos" ] ||
     [ "$clone" = "$repo" ] || [ -z "${rest%/repos}" ]; then
    die "repo clone '$clone' is not under <agentd root>/repos/<owner>/<repo>; set REMOTE_TEST_LOCK_DIR."
  fi
  printf '%s/locks\n' "${rest%/repos}"
}

# --- attach check -----------------------------------------------------------

# Each *_detail function prints why the device is not attached, or nothing
# when it is. They always return 0 (they run in a command substitution).
android_detail() {
  local out tab states
  if ! command -v adb >/dev/null 2>&1; then echo "adb not found"; return 0; fi
  if ! out=$(adb devices 2>/dev/null); then echo "adb devices failed"; return 0; fi
  tab=$(printf '\t')
  if printf '%s\n' "$out" | grep -Eq "^[^[:space:]]+${tab}device\$"; then return 0; fi
  states=$(printf '%s\n' "$out" |
    awk -F'\t' 'NF >= 2 { printf "%s%s %s", sep, $1, $2; sep = ", " }')
  echo "no authorized, online device (adb devices: ${states:-none listed})"
}

ios_detail() {
  local tmp rc
  if ! command -v xcrun >/dev/null 2>&1; then echo "xcrun not found"; return 0; fi
  if ! command -v jq >/dev/null 2>&1; then echo "jq not found"; return 0; fi
  if ! tmp=$(mktemp -d 2>/dev/null); then echo "mktemp failed"; return 0; fi
  if ! xcrun devicectl list devices --json-output "$tmp/devices.json" >/dev/null 2>&1; then
    rm -rf "$tmp"
    echo "devicectl failed (xcrun devicectl list devices exited non-zero)"
    return 0
  fi
  rc=0
  jq -e 'any(.result.devices[]?;
           .hardwareProperties.platform == "iOS"
           and .connectionProperties.pairingState == "paired"
           and .connectionProperties.tunnelState != "unavailable")' \
    "$tmp/devices.json" >/dev/null 2>&1 || rc=$?
  rm -rf "$tmp"
  case "$rc" in
    0) ;;
    1) echo "no paired iOS device with an available tunnel (xcrun devicectl list devices)" ;;
    *) echo "devicectl failed (unreadable JSON output)" ;;
  esac
}

check_attached() {
  local detail
  [ "${REMOTE_TEST_DEVICE_CHECK:-1}" = 0 ] && return 0
  case "$DEVICE" in
    android-device) detail=$(android_detail) ;;
    ios-device) detail=$(ios_detail) ;;
    *) return 0 ;;
  esac
  [ -z "$detail" ] && return 0
  echo "NOT ATTACHED: $DEVICE is not attached to $(short_host): $detail" >&2
  exit "$EXIT_NOT_ATTACHED"
}

# --- owner file, beat and staleness -----------------------------------------

# Reads the owner file of $1 into O_ID, O_EPOCH, O_EXPIRES, O_HOST, O_KPID.
# Returns 1 when the file is missing or unreadable, or a number is invalid.
# Without an expires= line, O_EXPIRES is epoch + lease.
read_owner() {
  O_ID=""; O_EPOCH=""; O_EXPIRES=""; O_HOST=""; O_KPID=""
  local f="$1/owner" k v has_exp=0 has_kpid=0
  [ -r "$f" ] || return 1
  while IFS='=' read -r k v || [ -n "$k" ]; do
    case "$k" in
      id) O_ID="$v" ;;
      epoch) O_EPOCH="$v" ;;
      expires) O_EXPIRES="$v"; has_exp=1 ;;
      host) O_HOST="$v" ;;
      kpid) O_KPID="$v"; has_kpid=1 ;;
    esac
  done < "$f" 2>/dev/null || return 1
  [ -n "$O_ID" ] && valid_num "$O_EPOCH" 12 || return 1
  if [ "$has_exp" = 1 ]; then
    valid_num "$O_EXPIRES" 12 || return 1
  else
    O_EXPIRES=$((O_EPOCH + LEASE))
  fi
  if [ "$has_kpid" = 1 ]; then
    valid_num "$O_KPID" 10 || return 1
  fi
  return 0
}

# Writes the owner file of lock dir $1 atomically: epoch $2, expires $3,
# keepalive pid $4. Fails if the lock dir is gone (e.g. reclaimed).
write_owner() {
  local dir="$1" tmp
  tmp="$dir/owner.tmp.$$"
  {
    printf 'id=%s\n' "$OWNER"
    printf 'epoch=%s\n' "$2"
    printf 'expires=%s\n' "$3"
    printf 'host=%s\n' "$(short_host)"
    printf 'kpid=%s\n' "$4"
  } > "$tmp" 2>/dev/null || return 1
  mv -f "$tmp" "$dir/owner" 2>/dev/null || { rm -f "$tmp" 2>/dev/null; return 1; }
}

# Writes the current time to the beat file of lock dir $1 atomically.
write_beat() {
  local dir="$1" tmp
  tmp="$dir/beat.tmp.$$"
  date +%s > "$tmp" 2>/dev/null || return 1
  mv -f "$tmp" "$dir/beat" 2>/dev/null || { rm -f "$tmp" 2>/dev/null; return 1; }
}

# Sets HB to the last heartbeat of lock dir $1: the newer of O_EPOCH (call
# read_owner first) and a valid number in the beat file.
heartbeat_of() {
  local b=""
  HB="$O_EPOCH"
  { read -r b < "$1/beat"; } 2>/dev/null || true
  if valid_num "$b" 12 && [ "$b" -gt "$HB" ]; then HB="$b"; fi
}

# Prints the owner and beat contents of lock dir $1, to detect a change.
lock_state() {
  cat "$1/owner" 2>/dev/null || true
  echo "--"
  cat "$1/beat" 2>/dev/null || true
}

# Is lock dir $1 stale? Uses the owner file when readable, else the dir's
# age with a 60s grace for a racer between mkdir and the owner write.
is_stale() {
  local dir="$1" now
  if read_owner "$dir"; then
    now=$(date +%s)
    # An epoch more than 300s in the future is corrupt: treat it as stale.
    [ $((O_EPOCH - now)) -gt 300 ] && return 0
    [ "$now" -gt "$O_EXPIRES" ] && return 0
    if [ -n "$O_KPID" ]; then
      heartbeat_of "$dir"
      [ $((now - HB)) -gt "$GRACE" ] && return 0
    fi
    return 1
  fi
  [ -d "$dir" ] || return 1
  [ -n "$(find "$dir" -maxdepth 0 -mmin +1 2>/dev/null)" ]
}

# Moves lock dir $1 aside atomically, then removes it. Returns 1 if another
# process got there first. $2 is the lock state (owner + beat) judged
# stale; if the dir moved aside no longer has it and is not stale, a live
# lock was taken by mistake and is put back when its path is still free.
reclaim() {
  local dir="$1" judged="$2" aside
  aside="$LOCK_PARENT/$DEVICE.stale.$$.${RANDOM}${RANDOM}"
  [ -e "$aside" ] && return 1
  mv "$dir" "$aside" 2>/dev/null || return 1
  if [ "$(lock_state "$aside")" != "$judged" ] && ! is_stale "$aside"; then
    [ -e "$dir" ] || mv "$aside" "$dir" 2>/dev/null || true
    [ -e "$aside" ] || return 1
  fi
  remove_aside "$aside" "$dir"
}

# Removes aside dir $1 (moved from lock dir $2) only if it holds nothing but
# "owner" and "beat" files and their temp files, or is empty. Otherwise puts
# it back at $2 when that path is free, and fails with exit 1.
remove_aside() {
  local aside="$1" dir="$2" entry name
  for entry in "$aside"/* "$aside"/.[!.]* "$aside"/..?*; do
    [ -e "$entry" ] || [ -L "$entry" ] || continue
    name="${entry##*/}"
    case "$name" in
      owner|owner.tmp.*|beat|beat.tmp.*)
        if [ -f "$entry" ] && [ ! -L "$entry" ]; then continue; fi ;;
    esac
    if [ ! -e "$dir" ] && mv "$aside" "$dir" 2>/dev/null; then
      die "lock dir $dir holds unexpected entry '$name'; left it in place, not removed"
    fi
    die "lock dir moved to $aside holds unexpected entry '$name'; not removed (could not put it back at $dir)"
  done
  rm -rf "$aside"
}

# --- keepalive ----------------------------------------------------------------

# Starts a detached keepalive for $LOCK and sets KPID. It keeps the
# caller's environment (agentd's reaper finds a dead session's jobs by
# AGENTD_SESSION_ID) and holds none of the caller's stdio open.
start_keepalive() {
  REMOTE_TEST_LOCK_DIR="$LOCK_PARENT" nohup bash "$0" _keepalive \
    --device "$DEVICE" --owner "$OWNER" </dev/null >/dev/null 2>&1 &
  KPID=$!
}

# Takes (or renews) $LOCK for $OWNER: beat, keepalive, then the owner file.
take_lock() {
  local now
  now=$(date +%s)
  write_beat "$LOCK" || return 1
  start_keepalive
  write_owner "$LOCK" "$now" "$((now + LEASE))" "$KPID"
}

cmd_keepalive() {
  local now
  while :; do
    sleep "$BEAT"
    [ -d "$LOCK" ] || exit 0
    read_owner "$LOCK" || exit 0
    [ "$O_ID" = "$OWNER" ] && [ "$O_KPID" = "$$" ] || exit 0
    now=$(date +%s)
    [ "$now" -gt "$O_EXPIRES" ] && exit 0
    write_beat "$LOCK" || exit 0
  done
}

# --- commands -------------------------------------------------------------------

cmd_acquire() {
  local now deadline judged
  check_attached
  mkdir -p "$LOCK_PARENT" || die "cannot create $LOCK_PARENT"
  deadline=$(( $(date +%s) + WAIT ))
  while :; do
    if mkdir "$LOCK" 2>/dev/null; then
      take_lock && return 0
      continue
    fi
    if read_owner "$LOCK" && [ "$O_ID" = "$OWNER" ]; then
      take_lock && return 0
      continue
    fi
    judged=$(lock_state "$LOCK")
    if [ -d "$LOCK" ] && is_stale "$LOCK"; then
      if reclaim "$LOCK" "$judged"; then
        echo "reclaimed stale lock $LOCK (was held by ${O_ID:-unknown})" >&2
      fi
      continue
    fi
    [ -d "$LOCK" ] || continue
    now=$(date +%s)
    if [ "$now" -ge "$deadline" ]; then
      read_owner "$LOCK" || true
      echo "BUSY: held by ${O_ID:-unknown} since ${O_EPOCH:-unknown} on ${O_HOST:-unknown}" >&2
      exit "$EXIT_BUSY"
    fi
    sleep "$POLL"
  done
}

cmd_renew() {
  [ -d "$LOCK" ] || die "lock $LOCK is free; nothing to renew (acquire it first)"
  read_owner "$LOCK" || die "lock $LOCK has no readable owner; cannot renew"
  [ "$O_ID" = "$OWNER" ] || die "lock $LOCK is held by $O_ID, not $OWNER; cannot renew"
  take_lock || die "cannot renew $LOCK (it was released or reclaimed)"
}

cmd_release() {
  local aside checked
  [ -d "$LOCK" ] || return 0
  if [ "$FORCE" != 1 ]; then
    if ! read_owner "$LOCK"; then
      die "lock $LOCK has no readable owner; use --force to release it"
    fi
    if [ "$O_ID" != "$OWNER" ]; then
      die "lock $LOCK is held by $O_ID, not $OWNER; use --force to release it"
    fi
  fi
  checked="${O_ID:-}"
  aside="$LOCK_PARENT/$DEVICE.released.$$.${RANDOM}${RANDOM}"
  if mv "$LOCK" "$aside" 2>/dev/null; then
    # The lock may have been reclaimed and retaken between the owner check
    # and the move; if so, put the new owner's lock back.
    if [ "$FORCE" != 1 ]; then
      read_owner "$aside" || O_ID=""
      if [ "$O_ID" != "$checked" ]; then
        [ -e "$LOCK" ] || mv "$aside" "$LOCK" 2>/dev/null || true
        if [ -e "$aside" ]; then
          remove_aside "$aside" "$LOCK"
          die "lock $LOCK changed hands (now ${O_ID:-unknown}) during release, and its path was retaken; removed the moved copy"
        fi
        die "lock $LOCK changed hands (now ${O_ID:-unknown}) during release; left it in place"
      fi
    fi
    # The keepalive is not killed: it sees the lock gone and exits.
    remove_aside "$aside" "$LOCK"
  elif [ -d "$LOCK" ]; then
    die "cannot release $LOCK"
  fi
}

cmd_status() {
  local stale now
  if [ ! -d "$LOCK" ]; then
    echo free
    return 0
  fi
  stale=no
  if is_stale "$LOCK"; then stale=yes; fi
  if read_owner "$LOCK"; then
    now=$(date +%s)
    heartbeat_of "$LOCK"
    echo "held id=$O_ID epoch=$O_EPOCH age=$((now - O_EPOCH))s expires_in=$((O_EXPIRES - now))s beat_age=$((now - HB))s stale=$stale"
  else
    echo "held id=unknown epoch=unknown age=unknown stale=$stale"
  fi
}

[ $# -ge 1 ] || usage
CMD="$1"; shift
case "$CMD" in
  acquire|renew|release|status|_keepalive) ;;
  -h|--help) usage ;;
  *) echo "ERROR: unknown command: $CMD" >&2; usage ;;
esac

DEVICE="android-device"
WAIT=0
OWNER="${AGENTD_SESSION_ID:-pid-$$}"
LEASE="${REMOTE_TEST_LOCK_LEASE:-${REMOTE_TEST_LOCK_TTL:-600}}"
GRACE="${REMOTE_TEST_LOCK_GRACE:-90}"
BEAT="${REMOTE_TEST_LOCK_BEAT:-30}"
POLL="${REMOTE_TEST_LOCK_POLL:-5}"
FORCE=0

need_val() { [ $# -ge 2 ] && [ -n "$2" ] || usage_err "$1 needs a value"; }

while [ $# -gt 0 ]; do
  case "$CMD:$1" in
    *:--device) need_val "$@"; DEVICE="$2"; shift 2 ;;
    acquire:--wait) need_val "$@"; WAIT="$2"; shift 2 ;;
    acquire:--owner|renew:--owner|release:--owner|_keepalive:--owner)
      need_val "$@"; OWNER="$2"; shift 2 ;;
    acquire:--lease|acquire:--ttl|renew:--lease|renew:--ttl)
      need_val "$@"; LEASE="$2"; shift 2 ;;
    release:--force) FORCE=1; shift ;;
    *:-h|*:--help) usage ;;
    *) usage_err "unknown option for $CMD: $1" ;;
  esac
done

case "$DEVICE" in
  ''|*[!abcdefghijklmnopqrstuvwxyz0123456789-]*)
    usage_err "invalid device name '$DEVICE' (must match ^[a-z0-9-]+\$)" ;;
esac
is_uint "$WAIT" || usage_err "--wait must be a whole number of seconds"
valid_num "$LEASE" 9 ||
  usage_err "lease must be a whole number of seconds (--lease, REMOTE_TEST_LOCK_LEASE or REMOTE_TEST_LOCK_TTL)"
valid_num "$GRACE" 9 || usage_err "REMOTE_TEST_LOCK_GRACE must be a whole number of seconds"
is_number "$BEAT" || usage_err "REMOTE_TEST_LOCK_BEAT must be a number of seconds"
is_number "$POLL" || usage_err "REMOTE_TEST_LOCK_POLL must be a number of seconds"
case "$OWNER" in
  ''|*$'\n'*|*=*) usage_err "invalid owner '$OWNER' (must be non-empty, no newline or '=')" ;;
esac

LOCK_PARENT=$(lock_parent)
# Guard the rm -rf of lock dirs against a dangerous lock parent.
case "$LOCK_PARENT" in
  /*) ;;
  *) die "lock dir '$LOCK_PARENT' must be an absolute path" ;;
esac
case "/$LOCK_PARENT/" in
  */../*|*/./*) die "lock dir '$LOCK_PARENT' must not contain . or .. path components" ;;
esac
_lp="$LOCK_PARENT"
while [ "${_lp%/}" != "$_lp" ]; do _lp="${_lp%/}"; done
case "$_lp" in
  ''|/usr|/bin|/etc|/var|/System|/Users|/home|/opt)
    die "refusing lock dir '$LOCK_PARENT': it is / or a system directory" ;;
esac
LOCK_PARENT="$_lp"
LOCK="$LOCK_PARENT/$DEVICE"

case "$CMD" in
  acquire)    cmd_acquire ;;
  renew)      cmd_renew ;;
  release)    cmd_release ;;
  status)     cmd_status ;;
  _keepalive) cmd_keepalive ;;
esac
