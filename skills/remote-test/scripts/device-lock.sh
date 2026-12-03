#!/usr/bin/env bash
# device-lock.sh — host-side lock for a shared test device (e.g. an Android
# phone on USB), so only one delegated remote test uses it at a time.
#
# Usage:
#   device-lock.sh acquire [--device NAME] [--wait SECS] [--owner ID] [--ttl SECS]
#   device-lock.sh release [--device NAME] [--owner ID] [--force]
#   device-lock.sh status  [--device NAME]
#
#   --device NAME  device to lock, ^[a-z0-9-]+$ (default: android-device)
#   --wait SECS    keep retrying for up to SECS seconds (default: 0)
#   --owner ID     lock owner (default: $AGENTD_SESSION_ID, else "pid-$$")
#   --ttl SECS     a lock older than this is stale and may be reclaimed
#                  (default: $REMOTE_TEST_LOCK_TTL, else 7200)
#   --force        release even if another owner holds the lock
#
# Lock location: $REMOTE_TEST_LOCK_DIR/<device> when set. Otherwise
# <agentd root>/locks/<device>, where the agentd root is derived from the
# repo clone this runs in (<root>/repos/<owner>/<repo>).
#
# The lock is an atomic mkdir of the lock dir, holding an "owner" file with
# id=, epoch= and host= lines. Re-acquiring by the same owner succeeds and
# refreshes the epoch. Staleness comes from the stored epoch (an epoch more
# than 300s in the future also counts as stale); a lock without a readable
# owner file is judged by the lock dir's age (60s grace).
#
# The lock is cooperative: --owner, --ttl and --force are not authenticated,
# so it only coordinates processes that trust each other (the same user).
#
# Safety: the lock parent must be absolute, have no . or .. components, and
# not be / or a system dir (/usr, /bin, /etc, /var, /System, /Users, /home,
# /opt). An epoch must have 1-12 digits, else the owner file is unreadable. A lock dir is removed only
# if it holds nothing but its owner file (and that file's temp file); else
# it is put back and the command fails with exit 1. Release re-checks the
# owner after moving the lock aside and puts it back (exit 1) if the lock
# changed hands in between.
#
# Environment:
#   REMOTE_TEST_LOCK_DIR   directory that holds the device locks
#   REMOTE_TEST_LOCK_TTL   default TTL in seconds (7200)
#   REMOTE_TEST_LOCK_POLL  seconds between retries with --wait (5)
#
# Exit codes:
#   0   acquired / released / status printed
#   1   other error (e.g. release by a non-owner, lock dir not derivable or
#       unsafe, unexpected files in a lock dir, lock changed hands)
#   2   usage error
#   75  BUSY: the lock is held by another owner
#       ("BUSY: held by <id> since <epoch> on <host>" on stderr)

set -euo pipefail

EXIT_BUSY=75

usage() {
  awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0" >&2
  exit 2
}

die()       { echo "ERROR: $*" >&2; exit 1; }
usage_err() { echo "ERROR: $*" >&2; exit 2; }

is_uint() { case "$1" in ''|*[!0-9]*) return 1 ;; *) return 0 ;; esac; }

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

# Reads the owner file of $1 into O_ID, O_EPOCH, O_HOST. Returns 1 when the
# file is missing or unreadable, or has no numeric epoch.
read_owner() {
  O_ID=""; O_EPOCH=""; O_HOST=""
  local f="$1/owner" k v
  [ -r "$f" ] || return 1
  while IFS='=' read -r k v || [ -n "$k" ]; do
    case "$k" in
      id) O_ID="$v" ;;
      epoch) O_EPOCH="$v" ;;
      host) O_HOST="$v" ;;
    esac
  done < "$f" 2>/dev/null || return 1
  # 1-12 digits only, so the arithmetic on it cannot overflow.
  [ -n "$O_ID" ] && is_uint "$O_EPOCH" && [ "${#O_EPOCH}" -le 12 ]
}

# Writes the owner file of lock dir $1 atomically. Fails if the lock dir is
# gone (e.g. reclaimed by someone else).
write_owner() {
  local dir="$1" tmp
  tmp="$dir/owner.tmp.$$"
  {
    printf 'id=%s\n' "$OWNER"
    printf 'epoch=%s\n' "$(date +%s)"
    printf 'host=%s\n' "$(short_host)"
  } > "$tmp" 2>/dev/null || return 1
  mv -f "$tmp" "$dir/owner" 2>/dev/null || { rm -f "$tmp" 2>/dev/null; return 1; }
}

# Is lock dir $1 stale? Uses the stored epoch when available, else the
# dir's age with a 60s grace for a racer between mkdir and the owner write.
is_stale() {
  local dir="$1" now
  if read_owner "$dir"; then
    now=$(date +%s)
    # An epoch more than 300s in the future is corrupt: treat it as stale.
    [ $((O_EPOCH - now)) -gt 300 ] && return 0
    [ $((now - O_EPOCH)) -gt "$TTL" ]
    return
  fi
  [ -d "$dir" ] || return 1
  [ -n "$(find "$dir" -maxdepth 0 -mmin +1 2>/dev/null)" ]
}

# Moves lock dir $1 aside atomically, then removes it. Returns 1 if another
# process got there first. $2 is the owner-file content judged stale; if the
# dir moved aside no longer has it, a fresh lock was taken by mistake and is
# put back when its path is still free.
reclaim() {
  local dir="$1" judged="$2" aside
  aside="$LOCK_PARENT/$DEVICE.stale.$$.${RANDOM}${RANDOM}"
  [ -e "$aside" ] && return 1
  mv "$dir" "$aside" 2>/dev/null || return 1
  if [ "$(cat "$aside/owner" 2>/dev/null || true)" != "$judged" ] && ! is_stale "$aside"; then
    [ -e "$dir" ] || mv "$aside" "$dir" 2>/dev/null || true
    [ -e "$aside" ] || return 1
  fi
  remove_aside "$aside" "$dir"
}

# Removes aside dir $1 (moved from lock dir $2) only if it holds nothing but
# an "owner" file and its temp files, or is empty. Otherwise puts it back at
# $2 when that path is free, and fails with exit 1.
remove_aside() {
  local aside="$1" dir="$2" entry name
  for entry in "$aside"/* "$aside"/.[!.]* "$aside"/..?*; do
    [ -e "$entry" ] || [ -L "$entry" ] || continue
    name="${entry##*/}"
    case "$name" in
      owner|owner.tmp.*)
        if [ -f "$entry" ] && [ ! -L "$entry" ]; then continue; fi ;;
    esac
    if [ ! -e "$dir" ] && mv "$aside" "$dir" 2>/dev/null; then
      die "lock dir $dir holds unexpected entry '$name'; left it in place, not removed"
    fi
    die "lock dir moved to $aside holds unexpected entry '$name'; not removed (could not put it back at $dir)"
  done
  rm -rf "$aside"
}

cmd_acquire() {
  local now deadline judged
  mkdir -p "$LOCK_PARENT" || die "cannot create $LOCK_PARENT"
  deadline=$(( $(date +%s) + WAIT ))
  while :; do
    if mkdir "$LOCK" 2>/dev/null; then
      write_owner "$LOCK" && return 0
      continue
    fi
    if read_owner "$LOCK" && [ "$O_ID" = "$OWNER" ]; then
      write_owner "$LOCK" && return 0
      continue
    fi
    judged=$(cat "$LOCK/owner" 2>/dev/null || true)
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
    echo "held id=$O_ID epoch=$O_EPOCH age=$((now - O_EPOCH))s stale=$stale"
  else
    echo "held id=unknown epoch=unknown age=unknown stale=$stale"
  fi
}

[ $# -ge 1 ] || usage
CMD="$1"; shift
case "$CMD" in
  acquire|release|status) ;;
  -h|--help) usage ;;
  *) echo "ERROR: unknown command: $CMD" >&2; usage ;;
esac

DEVICE="android-device"
WAIT=0
OWNER="${AGENTD_SESSION_ID:-pid-$$}"
TTL="${REMOTE_TEST_LOCK_TTL:-7200}"
POLL="${REMOTE_TEST_LOCK_POLL:-5}"
FORCE=0

need_val() { [ $# -ge 2 ] && [ -n "$2" ] || usage_err "$1 needs a value"; }

while [ $# -gt 0 ]; do
  case "$CMD:$1" in
    *:--device) need_val "$@"; DEVICE="$2"; shift 2 ;;
    acquire:--wait) need_val "$@"; WAIT="$2"; shift 2 ;;
    acquire:--owner|release:--owner) need_val "$@"; OWNER="$2"; shift 2 ;;
    acquire:--ttl) need_val "$@"; TTL="$2"; shift 2 ;;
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
is_uint "$TTL" || usage_err "TTL must be a whole number of seconds (--ttl or REMOTE_TEST_LOCK_TTL)"
printf '%s' "$POLL" | grep -Eq '^[0-9]+(\.[0-9]+)?$' ||
  usage_err "REMOTE_TEST_LOCK_POLL must be a number of seconds"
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
  acquire) cmd_acquire ;;
  release) cmd_release ;;
  status)  cmd_status ;;
esac
