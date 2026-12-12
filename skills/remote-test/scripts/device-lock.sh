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
#   device-lock.sh phone   [--device NAME] [--id ID]
#   device-lock.sh sync-phones --config RUNNERS_YAML --host HOST
#
#   --device NAME  device to lock, ^[a-z0-9-]+$ (default: android-device)
#   --wait SECS    keep retrying for up to SECS seconds (default: 0; at
#                  most 9 digits)
#   --owner ID     lock owner (default: $AGENTD_SESSION_ID, else "pid-$$").
#                  Outside agentd (no AGENTD_SESSION_ID), the default differs
#                  per shell, so pass the same --owner to every acquire,
#                  renew and release, or renew and release will fail.
#   --lease SECS   the lock expires this long after acquire/renew, 1-86400
#                  (default: $REMOTE_TEST_LOCK_LEASE, else
#                  $REMOTE_TEST_LOCK_TTL, else 600). --ttl SECS is an alias.
#                  The lease is validated only by acquire and renew (exit 2
#                  if invalid); status and release ignore an invalid env
#                  lease and use 600 for owner files without expires=.
#   --force        release even if another owner holds the lock
#
# acquire takes the lock; re-acquiring a live lock by the same owner renews
# it, and a stale one (even this owner's) is reclaimed and taken fresh.
# renew extends a live lock this owner holds (exit 1 if it is free, held by
# another owner, or stale: "lease expired; acquire again"). Run renew
# before the lease ends on long runs. release frees it.
#
# Attach check: before touching the lock, acquire checks that the device
# is attached to this host, and exits 69 with "NOT ATTACHED: <device> is
# not attached to <host>: <detail>" if not. android-device needs `adb
# devices` to list a serial in the "device" state (unauthorized or offline
# do not count). ios-device needs `xcrun devicectl list devices` to list a
# paired iOS device whose tunnel is not "unavailable" (needs jq). Other
# device names are not checked. REMOTE_TEST_DEVICE_CHECK=0 skips the check
# (escape hatch, e.g. when the tools misreport a device that is there).
# Only phones in this host's allow-list count (below): with only the
# owner's own phone, or any other undeclared phone, attached, acquire exits
# 69 and names the declared phones that are missing.
#
# Phone allow-list: agent sessions use only the phones declared as this
# host's pipeline phones in dokipen/mobile-pipeline's runners.yaml
# (hosts.<host>.phones.ios / .android, lists of {id, name} in order of
# preference), never another attached phone such as the owner's own. The
# host's copy is $REMOTE_TEST_PHONES_FILE, else <lock dir>/phones.tsv:
# "platform<TAB>id<TAB>name" lines (platform ios or android, id the UDID or
# adb serial; # starts a comment; iPhone UDIDs match in any case, adb
# serials exactly). It must be a regular file, not a symlink,
# owned by the current user and not writable by group or others; a
# malformed line refuses the whole file. Without it, no phone is usable.
# sync-phones writes it from runners.yaml (needs mikefarah yq, on PATH or
# through mise); HOST is the host's key under hosts: there, not
# necessarily this machine's hostname. Run it again whenever the host's
# phones change in runners.yaml.
#
# phone prints the id of the phone to use for --device (android-device or
# ios-device) on stdout: the first declared phone, in declared order, that
# is attached and usable (adb state "device"; a physical, paired iPhone
# whose tunnel is not "unavailable"). With --id ID, only that phone, which
# must be declared. Attached phones that are not declared are never
# printed; they are named on stderr as ignored. When no declared phone is
# usable it exits 69 with "NOT ATTACHED: ..." naming the missing declared
# phones (and any undeclared phone it saw). Callers pass the id on to
# whatever uses the phone (DEV_DEVICE_ID, adb -s, --udid). With
# REMOTE_TEST_DEVICE_CHECK=0 it does not look at what is attached and
# prints the first declared phone (or --id, if declared).
#
# Lock location: $REMOTE_TEST_LOCK_DIR/<device> when set. Otherwise
# <agentd root>/locks/<device>, where the agentd root is derived from the
# repo clone this runs in (<root>/repos/<owner>/<repo>). The lock parent
# must be owned by the current user and not writable by group or others;
# every command fails (exit 1) otherwise. acquire creates it with mode 700.
# Only the lock dir itself is checked: its parent directories must not be
# group- or world-writable either (someone who can write one could swap
# the lock dir out). The script must run from a file named by a path with
# a "/" (e.g. ./device-lock.sh, not bash -s or stdin): acquire and renew
# start the keepalive from it.
#
# The lock is an atomic mkdir of the lock dir, holding an "owner" file with
# id=, epoch= (time of acquire/renew), expires= (epoch + lease), host=,
# kpid= and apid= (the owning agent's pid, when known) lines, and a "beat"
# file. acquire/renew writes the owner file without kpid= first, then
# starts a detached keepalive and rewrites the owner file with its pid in
# kpid= (each write re-checks that the lock is still this owner's). The
# keepalive rewrites "beat" with the time every $REMOTE_TEST_LOCK_BEAT
# seconds. It inherits the caller's environment, so when agentd reaps a
# dead session's jobs it dies too. It exits when the lock is gone, changes
# owner, gets a new keepalive, or expires, and once the apid= process is
# gone. That last check is needed on macOS: the Bash tool runs every
# command under setsid and agentd's reaper finds jobs by session id, so it
# never reaps the keepalive of a killed Claude Code session. The agent pid
# is $REMOTE_TEST_LOCK_AGENT_PID, else the nearest ancestor named claude,
# else none (no apid= line). The nearest one wins, so a lock taken inside a
# nested `claude -p` is tied to that child; set REMOTE_TEST_LOCK_AGENT_PID
# to the outer pid if that is not wanted. A renew that finds no agent pid
# keeps the recorded apid= while that process is alive.
#
# Agent liveness: the pid is alive if `kill -0` or `ps -p` finds it (kill -0
# for a restricted ps or hidepid, ps for another user's pid). On a beat
# where it is gone the keepalive skips the beat; it exits on the 2nd miss
# in a row. The lock then goes stale GRACE after its last beat (about 90s
# after the agent died). An apid= of 0 or 1 is treated as none. A reused
# pid or an unreaped zombie keeps the lock until its lease ends.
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
# /opt). epoch= and expires= must have 1-12 digits and kpid= and apid=
# 1-10 digits, with no leading zero (except "0"), else the owner file is
# unreadable. Temp files are created with noclobber, so a planted file or
# symlink is never followed. A lock dir is removed only if it holds
# nothing but its owner and beat files (and their temp files); else it is
# put back and the command fails with exit 1. A reclaim re-checks the
# owner and beat files after moving the lock aside and puts it back if
# they changed and it is no longer stale. Release re-checks the owner
# after moving the lock aside and puts it back (exit 1) if the lock
# changed hands in between. Release does not kill the keepalive; it exits
# on its next beat.
#
# Environment:
#   REMOTE_TEST_LOCK_DIR     directory that holds the device locks (owned
#                            by the current user, not group/other-writable)
#   REMOTE_TEST_LOCK_LEASE   default lease in seconds (600)
#   REMOTE_TEST_LOCK_TTL     older name for REMOTE_TEST_LOCK_LEASE
#   REMOTE_TEST_LOCK_GRACE   max heartbeat age in seconds (90; keep it above
#                            2 x BEAT, or one missed agent check can make
#                            the lock stale)
#   REMOTE_TEST_LOCK_BEAT    seconds between keepalive beats (30; > 0)
#   REMOTE_TEST_LOCK_POLL    seconds between retries with --wait (5; > 0)
#   REMOTE_TEST_DEVICE_CHECK set to 0 to skip the attach check
#   REMOTE_TEST_PHONES_FILE  the phone allow-list (absolute path; default
#                            <lock dir>/phones.tsv)
#   REMOTE_TEST_LOCK_AGENT_PID pid of the agent that owns the lock, for
#                            acquire and renew (above 1 and running, or 0
#                            for none; default: the nearest claude
#                            ancestor). Set but dead: exit 2.
#
# Exit codes:
#   0   acquired / renewed / released / status printed / phone printed /
#       allow-list written
#   1   other error (e.g. release or renew by a non-owner, renew of a free
#       lock, lock dir not derivable or unsafe, unexpected files in a lock
#       dir, lock changed hands, creating or writing the lock kept failing)
#   2   usage error (including an invalid or dead
#       REMOTE_TEST_LOCK_AGENT_PID)
#   69  NOT ATTACHED: the device is not attached to this host, or no phone
#       declared for this host is (also: no allow-list)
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
# cannot overflow) with no leading zero unless it is "0" (bash arithmetic
# reads a leading 0 as octal: 09 is an error, 010 is 8).
valid_num() {
  is_uint "$1" && [ "${#1}" -le "$2" ] || return 1
  case "$1" in 0?*) return 1 ;; esac
  return 0
}

is_number() { printf '%s' "$1" | grep -Eq '^(0|[1-9][0-9]*)(\.[0-9]+)?$'; }

# A number (as is_number) above 0, so a sleep on it cannot busy-spin.
is_positive() {
  is_number "$1" || return 1
  printf '%s' "$1" | grep -Eq '[1-9]'
}

# Prints $1 without control characters (for ids and hosts read from a lock).
clean() { printf '%s' "$1" | tr -d '[:cntrl:]'; }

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

# --- phone allow-list and attach check --------------------------------------

# platform_of DEVICE: android-device -> android, ios-device -> ios, else "".
platform_of() {
  case "$1" in
    android-device) echo android ;;
    ios-device) echo ios ;;
    *) echo "" ;;
  esac
}

# A phone id: an adb serial (also host:port) or an iPhone UDID.
# The whole string is checked (no newline can smuggle a second id in).
valid_phone_id() {
  [ "${#1}" -ge 1 ] && [ "${#1}" -le 128 ] || return 1
  case "$1" in
    -*|*[!A-Za-z0-9._:-]*) return 1 ;;
  esac
  return 0
}

# in_list ITEM LIST: LIST (one item per line) holds ITEM as a whole line.
in_list() {
  local line
  case "$1" in ''|*$'\n'*) return 1 ;; esac
  while IFS= read -r line; do
    [ "$line" = "$1" ] && return 0
  done <<<"$2"
  return 1
}

# norm_id PLATFORM ID: iPhone UDIDs compare in upper case (devicectl
# reports them so); adb serials as they are.
norm_id() {
  if [ "$1" = ios ]; then printf '%s' "$2" | tr '[:lower:]' '[:upper:]'; else printf '%s' "$2"; fi
}

sync_hint() {
  echo "declare the host's phones in dokipen/mobile-pipeline runners.yaml (hosts.<host>.phones) and run: device-lock.sh sync-phones --config <runners.yaml> --host <host>"
}

# check_phones_file: PHONES_FILE is a regular file (not a symlink) owned by
# the current user and not writable by group or others. Sets DECL_ERR and
# returns 1 otherwise.
check_phones_file() {
  if [ -L "$PHONES_FILE" ]; then
    DECL_ERR="the phone allow-list $PHONES_FILE is a symlink; refusing it"
  elif [ ! -e "$PHONES_FILE" ]; then
    DECL_ERR="no phone allow-list for this host ($PHONES_FILE does not exist); $(sync_hint)"
  elif [ ! -f "$PHONES_FILE" ] || [ ! -r "$PHONES_FILE" ]; then
    DECL_ERR="the phone allow-list $PHONES_FILE is not a readable file"
  elif [ ! -O "$PHONES_FILE" ]; then
    DECL_ERR="the phone allow-list $PHONES_FILE is not owned by the current user; refusing it"
  elif [ -n "$(find "$PHONES_FILE" -maxdepth 0 \( -perm -0020 -o -perm -0002 \) 2>/dev/null)" ]; then
    DECL_ERR="the phone allow-list $PHONES_FILE is writable by group or others; refusing it (chmod go-w)"
  else
    return 0
  fi
  return 1
}

# load_declared PLATFORM: sets DECL to the declared phones of PLATFORM, in
# declared order, as "id<TAB>name" lines. Any malformed line refuses the
# whole file. Returns 1 with DECL_ERR set when the file is unusable or
# declares no phone for PLATFORM.
load_declared() {
  local plat="$1" n=0 p id name extra
  DECL=""; DECL_ERR=""
  check_phones_file || return 1
  while IFS=$'\t' read -r p id name extra || [ -n "$p$id$name$extra" ]; do
    n=$((n + 1))
    case "$p" in ''|'#'*) continue ;; esac
    p=$(clean "$p")
    case "$p" in
      ios|android) ;;
      *) DECL_ERR="$PHONES_FILE line $n: platform must be ios or android, not '$p'"; return 1 ;;
    esac
    if ! valid_phone_id "$id"; then
      DECL_ERR="$PHONES_FILE line $n: invalid phone id '$(clean "$id")'"
      return 1
    fi
    id=$(norm_id "$p" "$id")
    name=$(clean "$name")
    [ -n "$name" ] || name="$id"
    [ "$p" = "$plat" ] || continue
    DECL="$DECL$id"$'\t'"$name"$'\n'
  done < "$PHONES_FILE"
  if [ -z "$DECL" ]; then
    DECL_ERR="no $plat phone is declared for this host in $PHONES_FILE; $(sync_hint)"
    return 1
  fi
  return 0
}

# declared_ids: the ids in DECL, one per line.
declared_ids() { printf '%s' "$DECL" | cut -f1; }

# describe_ids IDS: "Name (id), ..." for ids in DECL; other ids as they are.
describe_ids() {
  local id name out="" sep=""
  while IFS= read -r id; do
    [ -n "$id" ] || continue
    name=$(printf '%s' "$DECL" | awk -F'\t' -v id="$id" '$1 == id { print $2; exit }')
    if [ -n "$name" ] && [ "$name" != "$id" ]; then
      out="$out$sep$name ($id)"
    else
      out="$out$sep$id"
    fi
    sep=", "
  done <<<"$1"
  printf '%s' "$out"
}

# list_attached PLATFORM: prints "A<TAB>id" for each attached, usable phone,
# "S<TAB>id (state)" for each phone seen but not usable, and "E<TAB>detail"
# when the tools fail. Runs in a command substitution (a subshell), so its
# traps end with it.
list_attached() {
  local out rc
  case "$1" in
    android)
      # adb from PATH, else through mise (the Android SDK may come from it).
      if command -v adb >/dev/null 2>&1; then
        out=$(adb devices 2>/dev/null) || { printf 'E\tadb devices failed\n'; return 0; }
      elif command -v mise >/dev/null 2>&1 && out=$(mise exec -- adb devices 2>/dev/null); then
        :
      else
        printf 'E\tadb not found (on PATH or through mise)\n'
        return 0
      fi
      # "SERIAL<TAB>STATE" lines; the header and daemon messages have no tab.
      printf '%s\n' "$out" | tr -d '\r' | awk -F'\t' '
        NF >= 2 && $1 != "" {
          if ($2 == "device") printf "A\t%s\n", $1
          else printf "S\t%s (%s)\n", $1, $2
        }'
      ;;
    ios)
      if ! command -v xcrun >/dev/null 2>&1; then printf 'E\txcrun not found\n'; return 0; fi
      if ! command -v jq >/dev/null 2>&1; then printf 'E\tjq not found\n'; return 0; fi
      IOS_TMP=""
      # Remove the temp dir however this ends, interrupted or not.
      trap 'rm -rf "$IOS_TMP"' EXIT
      trap 'rm -rf "$IOS_TMP"; trap - EXIT; exit 130' INT
      trap 'rm -rf "$IOS_TMP"; trap - EXIT; exit 143' TERM HUP
      if ! IOS_TMP=$(mktemp -d 2>/dev/null); then printf 'E\tmktemp failed\n'; return 0; fi
      if ! xcrun devicectl list devices --json-output "$IOS_TMP/devices.json" >/dev/null 2>&1; then
        printf 'E\tdevicectl failed (xcrun devicectl list devices exited non-zero)\n'
        return 0
      fi
      # Physical iPhones only (simulators are listed too), by UDID.
      rc=0
      out=$(jq -r '
        (.result.devices // [])[]
        | select(type == "object")
        | select(.hardwareProperties.platform == "iOS"
            and (.hardwareProperties.reality // "physical") == "physical"
            and (.hardwareProperties.udid | type) == "string")
        | if .connectionProperties.pairingState == "paired"
             and (.connectionProperties.tunnelState // "unavailable") != "unavailable"
          then "A\t\(.hardwareProperties.udid | ascii_upcase)"
          else "S\t\(.hardwareProperties.udid | ascii_upcase) (pairing \(.connectionProperties.pairingState // "unknown"), tunnel \(.connectionProperties.tunnelState // "unknown"))"
          end' "$IOS_TMP/devices.json" 2>/dev/null) || rc=$?
      if [ "$rc" -ne 0 ]; then
        printf 'E\tdevicectl failed (unreadable JSON output)\n'
      else
        printf '%s\n' "$out"
      fi
      ;;
  esac
  return 0
}

# select_phone [ID]: picks the phone this host may use for $DEVICE: the
# first phone declared in the allow-list (in its order) that is attached and
# usable; with ID, only that phone, which must be declared. Attached phones
# that are not declared are never picked. Sets PHONE, and NOTE (attached phones it ignored); on failure returns 1 with DETAIL set,
# naming the declared phones that are missing.
select_phone() {
  local want="${1:-}" plat out line kind val attached="" seen="" err="" id name undeclared=""
  PHONE=""; NOTE=""; DETAIL=""
  plat=$(platform_of "$DEVICE")
  if [ -n "$want" ]; then
    valid_phone_id "$want" || { DETAIL="invalid phone id"; return 1; }
    want=$(norm_id "$plat" "$want")
  fi
  if ! load_declared "$plat"; then DETAIL="$DECL_ERR"; return 1; fi
  if [ -n "$want" ] && ! in_list "$want" "$(declared_ids)"; then
    DETAIL="phone $want is not declared for this host (declared $plat phones: $(describe_ids "$(declared_ids)"); allow-list $PHONES_FILE)"
    return 1
  fi
  if [ "${REMOTE_TEST_DEVICE_CHECK:-1}" = 0 ]; then
    PHONE="${want:-$(declared_ids | head -n 1)}"
    NOTE="attach check skipped (REMOTE_TEST_DEVICE_CHECK=0)"
    return 0
  fi
  out=$(list_attached "$plat")
  while IFS= read -r line; do
    kind="${line%%$'\t'*}"
    val=$(clean "${line#*$'\t'}")
    case "$kind" in
      A) valid_phone_id "$val" && attached="$attached$val"$'\n' ;;
      S) seen="$seen${seen:+, }$val" ;;
      E) err="$val" ;;
    esac
  done <<<"$out"
  if [ -n "$err" ]; then DETAIL="$err"; return 1; fi
  while IFS=$'\t' read -r id name; do
    [ -n "$id" ] || continue
    if [ -n "$want" ] && [ "$id" != "$want" ]; then continue; fi
    if in_list "$id" "$attached"; then PHONE="$id"; break; fi
  done <<<"$DECL"
  while IFS= read -r id; do
    [ -n "$id" ] || continue
    in_list "$id" "$(declared_ids)" || undeclared="$undeclared${undeclared:+, }$id"
  done <<<"$attached"
  if [ -n "$undeclared" ]; then
    NOTE="ignoring attached $plat phone(s) not declared for this host: $undeclared"
  fi
  [ -n "$PHONE" ] && return 0
  if [ -n "$want" ]; then
    DETAIL="declared $plat phone $(describe_ids "$want") is not attached and usable"
  else
    DETAIL="none of this host's declared $plat phones is attached and usable (missing: $(describe_ids "$(declared_ids)"))"
  fi
  [ -z "$undeclared" ] || DETAIL="$DETAIL; attached but not declared, never used: $undeclared"
  [ -z "$seen" ] || DETAIL="$DETAIL; seen but not usable: $seen"
  return 1
}

not_attached() {
  echo "NOT ATTACHED: $DEVICE is not attached to $(short_host): $1" >&2
  exit "$EXIT_NOT_ATTACHED"
}

check_attached() {
  [ "${REMOTE_TEST_DEVICE_CHECK:-1}" = 0 ] && return 0
  [ -n "$(platform_of "$DEVICE")" ] || return 0
  select_phone "" || not_attached "$DETAIL"
  [ -z "$NOTE" ] || echo "note: $NOTE" >&2
  return 0
}

# --- owner file, beat and staleness -----------------------------------------

# Reads the owner file of $1 into O_ID, O_EPOCH, O_EXPIRES, O_HOST, O_KPID,
# O_APID.
# Returns 1 when the file is missing or unreadable, or a number is invalid.
# Without an expires= line, O_EXPIRES is epoch + lease.
read_owner() {
  O_ID=""; O_EPOCH=""; O_EXPIRES=""; O_HOST=""; O_KPID=""; O_APID=""
  local f="$1/owner" k v has_exp=0 has_kpid=0 has_apid=0
  [ -r "$f" ] || return 1
  while IFS='=' read -r k v || [ -n "$k" ]; do
    case "$k" in
      id) O_ID="$v" ;;
      epoch) O_EPOCH="$v" ;;
      expires) O_EXPIRES="$v"; has_exp=1 ;;
      host) O_HOST="$v" ;;
      kpid) O_KPID="$v"; has_kpid=1 ;;
      apid) O_APID="$v"; has_apid=1 ;;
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
  if [ "$has_apid" = 1 ]; then
    valid_num "$O_APID" 10 || return 1
  fi
  # apid=0 or 1 is no agent: a planted one must not stop a live keepalive.
  case "$O_APID" in 0|1) O_APID="" ;; esac
  return 0
}

# Writes the owner file of lock dir $1 atomically: epoch $2, expires $3,
# keepalive pid $4 (no kpid= line when empty), agent pid $APID (no apid=
# line when empty). Fails if the lock dir is
# gone (e.g. reclaimed). The temp file is created with noclobber, so a
# planted file or symlink there is never followed (the write fails).
write_owner() {
  local dir="$1" tmp host
  tmp="$dir/owner.tmp.$$"
  host=$(short_host)
  rm -f "$tmp" 2>/dev/null
  ( set -C
    {
      printf 'id=%s\n' "$OWNER"
      printf 'epoch=%s\n' "$2"
      printf 'expires=%s\n' "$3"
      printf 'host=%s\n' "$host"
      if [ -n "$4" ]; then printf 'kpid=%s\n' "$4"; fi
      if [ -n "$APID" ]; then printf 'apid=%s\n' "$APID"; fi
    } > "$tmp"
  ) 2>/dev/null || return 1
  mv -f "$tmp" "$dir/owner" 2>/dev/null || { rm -f "$tmp" 2>/dev/null; return 1; }
}

# Writes the current time to the beat file of lock dir $1 atomically (temp
# file created with noclobber, as in write_owner).
write_beat() {
  local dir="$1" tmp
  tmp="$dir/beat.tmp.$$"
  rm -f "$tmp" 2>/dev/null
  ( set -C; date +%s > "$tmp" ) 2>/dev/null || return 1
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
# $2 is the epoch of the take_lock that started it.
start_keepalive() {
  REMOTE_TEST_LOCK_DIR="$LOCK_PARENT" nohup bash "$SELF" _keepalive \
    --device "$DEVICE" --owner "$OWNER" --epoch "$1" </dev/null >/dev/null 2>&1 &
  KPID=$!
}

# still_ours FRESH: is $LOCK still ours to write? FRESH=1: we just created
# it with mkdir and nobody has written an owner file; else the owner file
# must name $OWNER.
still_ours() {
  [ -d "$LOCK" ] || return 1
  if [ "$1" = 1 ]; then
    [ ! -e "$LOCK/owner" ] && [ ! -L "$LOCK/owner" ]
  else
    read_owner "$LOCK" && [ "$O_ID" = "$OWNER" ]
  fi
}

# take_lock FRESH: takes (or renews) $LOCK for $OWNER. FRESH=1 when this
# process just created the lock dir. Re-checks before each write that the
# lock is still ours, so a lock reclaimed and retaken by another owner is
# never overwritten (narrowing that race to the instant of the write).
# Writes the beat, the owner file without kpid= (no heartbeat rule yet, so
# a fresh lock is never judged dead), starts the keepalive, then rewrites
# the owner file with its kpid. On failure after the keepalive started, the
# keepalive sees the owner file is not its own and exits by itself.
take_lock() {
  local now exp
  now=$(date +%s)
  exp=$((now + LEASE))
  APID="$RESOLVED_APID"
  still_ours "$1" || return 1
  # A renew or same-owner re-acquire (not FRESH) that found no agent pid,
  # with the env var unset,
  # keeps the recorded apid= while it is alive. still_ours 0 just read the
  # owner file into O_APID.
  if [ "$1" != 1 ] && [ -z "${REMOTE_TEST_LOCK_AGENT_PID+x}" ] &&
     [ -z "$APID" ] && [ -n "$O_APID" ] && agent_alive "$O_APID"; then
    APID="$O_APID"
  fi
  write_beat "$LOCK" || return 1
  write_owner "$LOCK" "$now" "$exp" "" || return 1
  start_keepalive "$now"
  still_ours 0 && [ "$O_EPOCH" = "$now" ] || return 1
  # If this last write fails, the owner file stays ours but without kpid=
  # (no heartbeat rule; it still expires). The keepalive just started sees
  # its kpid never arrive and exits as an orphan (see cmd_keepalive); the
  # caller retries or fails.
  write_owner "$LOCK" "$now" "$exp" "$KPID"
}

cmd_keepalive() {
  local now orphan_after misses=0
  # An owner file still without our kpid this long after our start means
  # take_lock's final write failed: we are an orphan. ${BEAT%%.*} is the
  # whole seconds of BEAT; +2 leaves slack for a slow write.
  orphan_after=$(( KEPOCH + ${BEAT%%.*} + 2 ))
  while :; do
    sleep "$BEAT"
    [ -d "$LOCK" ] || exit 0
    read_owner "$LOCK" || exit 0
    [ "$O_ID" = "$OWNER" ] || exit 0
    if [ "$O_KPID" != "$$" ]; then
      # Our take_lock has written the owner file but not yet our kpid:
      # wait for it. Anything else (another kpid or epoch) is not ours.
      [ -z "$O_KPID" ] && [ "$O_EPOCH" = "$KEPOCH" ] || exit 0
      [ "$(date +%s)" -le "$orphan_after" ] || exit 0
    fi
    now=$(date +%s)
    [ "$now" -gt "$O_EXPIRES" ] && exit 0
    # The owning agent is gone: skip the beat, and exit on the 2nd miss in
    # a row, so the lock goes stale GRACE after the last beat.
    if [ -n "$O_APID" ] && ! agent_alive "$O_APID"; then
      misses=$((misses + 1))
      [ "$misses" -ge 2 ] && exit 0
      continue
    fi
    misses=0
    if [ "$O_KPID" = "$$" ]; then write_beat "$LOCK" || exit 0; fi
  done
}

# --- agent pid ------------------------------------------------------------------

# agent_alive PID: kill -0 covers a restricted ps or hidepid; ps covers
# another user's pid (where kill -0 fails with EPERM).
agent_alive() {
  kill -0 "$1" 2>/dev/null || ps -p "$1" >/dev/null 2>&1
}

# Prints the pid of the nearest ancestor whose comm or argv[0] basename is
# "claude", walking up from $PPID (at most 64 steps), or nothing.
find_claude_ancestor() {
  local p="$PPID" i=0 c a
  while valid_num "$p" 10 && [ "$p" -gt 1 ] && [ "$i" -lt 64 ]; do
    c=$(ps -o comm= -p "$p" 2>/dev/null || true)
    a=$(ps -o args= -p "$p" 2>/dev/null || true)
    a="${a#"${a%%[![:space:]]*}"}"
    a="${a%% *}"
    c="${c%"${c##*[![:space:]]}"}"
    if [ "${c##*/}" = claude ] || [ "${a##*/}" = claude ]; then
      printf '%s\n' "$p"
      return 0
    fi
    p=$(ps -o ppid= -p "$p" 2>/dev/null || true)
    p="${p//[[:space:]]/}"
    i=$((i + 1))
  done
  return 0
}

# Sets RESOLVED_APID for acquire and renew: $REMOTE_TEST_LOCK_AGENT_PID (0
# for none; else a running pid above 1), or the nearest claude ancestor.
resolve_apid() {
  RESOLVED_APID=""
  if [ -n "${REMOTE_TEST_LOCK_AGENT_PID+x}" ]; then
    local v="$REMOTE_TEST_LOCK_AGENT_PID"
    [ "$v" = 0 ] && return 0
    valid_num "$v" 10 ||
      usage_err "REMOTE_TEST_LOCK_AGENT_PID must be a pid (1-10 digits, no leading 0) or 0 for none"
    [ "$v" != 1 ] ||
      usage_err "REMOTE_TEST_LOCK_AGENT_PID must be the agent's pid above 1, or 0 for none"
    agent_alive "$v" ||
      usage_err "REMOTE_TEST_LOCK_AGENT_PID=$v is not a running process"
    RESOLVED_APID="$v"
    return 0
  fi
  RESOLVED_APID=$(find_claude_ancestor)
  valid_num "$RESOLVED_APID" 10 && [ "$RESOLVED_APID" -gt 1 ] || RESOLVED_APID=""
}

# --- commands -------------------------------------------------------------------

# After a failed take_lock, or a mkdir that failed with no lock there:
# give up once past the deadline (after a retry) or after 10 failures (a
# full disk or read-only lock dir), else wait $POLL before the next try.
# If the lock was taken by someone else meanwhile, the next pass reports
# BUSY as usual.
take_failed() {
  TAKE_FAILS=$((TAKE_FAILS + 1))
  if [ "$TAKE_FAILS" -ge 10 ] ||
     { [ "$TAKE_FAILS" -ge 2 ] && [ "$(date +%s)" -ge "$deadline" ]; }; then
    # A failed final write can leave a lock we hold (owner file without
    # kpid=); release it rather than hold it to the end of the lease while
    # reporting failure. Same checks as release; errors are ignored.
    if read_owner "$LOCK" && [ "$O_ID" = "$OWNER" ]; then
      ( cmd_release ) >/dev/null 2>&1 || true  # FORCE is 0 in acquire
    fi
    die "cannot take lock $LOCK: creating or writing it failed $TAKE_FAILS times (disk full or lock dir not writable?)"
  fi
  sleep "$POLL"
}

# Fails unless this script is a file the keepalive can be started from.
need_self() {
  [ -n "$SELF" ] && [ -f "$SELF" ] ||
    die "cannot find this script as a file (${SELF:-\$0 has no /}); run device-lock.sh by a path with a / (e.g. ./device-lock.sh), not via bash -s or stdin"
}

cmd_acquire() {
  local now deadline judged
  need_self
  check_attached
  ( umask 077; mkdir -p "$LOCK_PARENT" ) || die "cannot create $LOCK_PARENT"
  check_parent
  deadline=$(( $(date +%s) + WAIT ))
  TAKE_FAILS=0
  while :; do
    if mkdir "$LOCK" 2>/dev/null; then
      take_lock 1 && return 0
      # Nothing usable written: remove our still owner-less dir, so it does
      # not block others for the 60s owner-less grace.
      if [ ! -e "$LOCK/owner" ]; then
        rm -f "$LOCK/beat" 2>/dev/null
        rmdir "$LOCK" 2>/dev/null || true
      fi
      take_failed
      continue
    fi
    # Our own live lock: renew it. Our own stale lock is reclaimed below
    # and taken fresh, like anyone else's.
    if read_owner "$LOCK" && [ "$O_ID" = "$OWNER" ] && ! is_stale "$LOCK"; then
      take_lock 0 && return 0
      take_failed
      continue
    fi
    judged=$(lock_state "$LOCK")
    if [ -d "$LOCK" ] && is_stale "$LOCK"; then
      if reclaim "$LOCK" "$judged"; then
        echo "reclaimed stale lock $LOCK (was held by $(clean "${O_ID:-unknown}"))" >&2
      fi
      continue
    fi
    if [ ! -d "$LOCK" ]; then
      # mkdir failed but there is no lock: it was just released (churn:
      # retry after $POLL, uncounted, the deadline is checked when the lock
      # is seen held), or the lock dir is not writable (a real failure).
      if [ -w "$LOCK_PARENT" ]; then
        sleep "$POLL"
      else
        take_failed
      fi
      continue
    fi
    now=$(date +%s)
    if [ "$now" -ge "$deadline" ]; then
      read_owner "$LOCK" || true
      echo "BUSY: held by $(clean "${O_ID:-unknown}") since ${O_EPOCH:-unknown} on $(clean "${O_HOST:-unknown}")" >&2
      exit "$EXIT_BUSY"
    fi
    sleep "$POLL"
  done
}

cmd_renew() {
  need_self
  [ -d "$LOCK" ] || die "lock $LOCK is free; nothing to renew (acquire it first)"
  read_owner "$LOCK" || die "lock $LOCK has no readable owner; cannot renew"
  [ "$O_ID" = "$OWNER" ] || die "lock $LOCK is held by $(clean "$O_ID"), not $OWNER; cannot renew"
  if is_stale "$LOCK"; then
    die "lease expired; acquire again (lock $LOCK is stale: its lease ended or its heartbeat was lost)"
  fi
  take_lock 0 || die "cannot renew $LOCK: it was released, reclaimed or taken by another owner"
}

cmd_release() {
  local aside checked
  [ -d "$LOCK" ] || return 0
  if [ "$FORCE" != 1 ]; then
    if ! read_owner "$LOCK"; then
      die "lock $LOCK has no readable owner; use --force to release it"
    fi
    if [ "$O_ID" != "$OWNER" ]; then
      die "lock $LOCK is held by $(clean "$O_ID"), not $OWNER; use --force to release it"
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
          die "lock $LOCK changed hands (now $(clean "${O_ID:-unknown}")) during release, and its path was retaken; removed the moved copy"
        fi
        die "lock $LOCK changed hands (now $(clean "${O_ID:-unknown}")) during release; left it in place"
      fi
    fi
    # The keepalive is not killed: it sees the lock gone and exits.
    remove_aside "$aside" "$LOCK"
  elif [ -d "$LOCK" ]; then
    die "cannot release $LOCK"
  fi
}

cmd_status() {
  local stale now apid=""
  if [ ! -d "$LOCK" ]; then
    echo free
    return 0
  fi
  stale=no
  if is_stale "$LOCK"; then stale=yes; fi
  if read_owner "$LOCK"; then
    now=$(date +%s)
    heartbeat_of "$LOCK"
    if [ -n "$O_APID" ]; then apid=" apid=$O_APID"; fi
    echo "held id=$(clean "$O_ID") epoch=$O_EPOCH age=$((now - O_EPOCH))s expires_in=$((O_EXPIRES - now))s beat_age=$((now - HB))s stale=$stale$apid"
  else
    echo "held id=unknown epoch=unknown age=unknown stale=$stale"
  fi
}

cmd_phone() {
  local plat
  plat=$(platform_of "$DEVICE")
  [ -n "$plat" ] || usage_err "phone needs --device android-device or ios-device"
  select_phone "$WANT_ID" || not_attached "$DETAIL"
  [ -z "$NOTE" ] || echo "note: $NOTE" >&2
  echo "using $plat phone $(describe_ids "$PHONE")" >&2
  printf '%s\n' "$PHONE"
}

# run_yq ARGS...: mikefarah yq from PATH, else through mise.
run_yq() {
  if command -v yq >/dev/null 2>&1; then
    yq "$@"
  elif command -v mise >/dev/null 2>&1; then
    mise exec yq -- yq "$@"
  else
    die "yq not found (on PATH or through mise); install mikefarah yq, e.g. mise use -g yq"
  fi
}

cmd_sync_phones() {
  local has rows n=0 p id name extra seen="" body="" summary="" tmp
  [ -n "$CONFIG" ] || usage_err "sync-phones needs --config <runners.yaml>"
  [ -n "$SYNC_HOST" ] || usage_err "sync-phones needs --host <host key in runners.yaml>"
  [ -f "$CONFIG" ] && [ -r "$CONFIG" ] || die "cannot read $CONFIG"
  run_yq --version 2>/dev/null | grep -q mikefarah ||
    die "yq is not mikefarah yq (https://github.com/mikefarah/yq)"
  has=$(H="$SYNC_HOST" run_yq '.hosts | has(strenv(H))' "$CONFIG") ||
    die "yq could not read $CONFIG"
  [ "$has" = true ] || die "host '$SYNC_HOST' is not declared under hosts: in $CONFIG"
  # shellcheck disable=SC2016 # yq's own variables
  rows=$(H="$SYNC_HOST" run_yq '
    (.hosts[strenv(H)].phones // {}) | to_entries | .[]
    | .key as $p | (.value // [])[]
    | [$p, (.id | tostring), ((.name // "") | tostring)] | @tsv' "$CONFIG") ||
    die "yq could not read hosts.$SYNC_HOST.phones in $CONFIG"
  while IFS=$'\t' read -r p id name extra; do
    [ -n "$p$id" ] || continue
    n=$((n + 1))
    case "$p" in
      ios|android) ;;
      *) die "hosts.$SYNC_HOST.phones in $CONFIG: platform must be ios or android, not '$(clean "$p")'" ;;
    esac
    valid_phone_id "$id" || die "hosts.$SYNC_HOST.phones.$p in $CONFIG: invalid phone id '$(clean "$id")'"
    id=$(norm_id "$p" "$id")
    in_list "$id" "$seen" && die "hosts.$SYNC_HOST.phones in $CONFIG: phone id $id is declared twice"
    seen="$seen$id"$'\n'
    name=$(clean "$name")
    body="$body$p"$'\t'"$id"$'\t'"$name"$'\n'
    summary="$summary${summary:+, }$p ${name:-$id} ($id)"
  done <<<"$rows"
  ( umask 077; mkdir -p "${PHONES_FILE%/*}" ) || die "cannot create ${PHONES_FILE%/*}"
  [ -L "$PHONES_FILE" ] && die "$PHONES_FILE is a symlink; refusing to write it"
  tmp="$PHONES_FILE.tmp.$$.${RANDOM}${RANDOM}"
  (
    umask 077
    set -o noclobber
    {
      echo "# Phones that agent sessions on this host may use (device-lock.sh phone)."
      echo "# Generated by device-lock.sh sync-phones from hosts.$SYNC_HOST.phones in"
      echo "# $(clean "$CONFIG") on $(date -u +%Y-%m-%dT%H:%M:%SZ). Edit runners.yaml and sync again."
      echo "# platform<TAB>id<TAB>name, in order of preference."
      printf '%s' "$body"
    } > "$tmp"
  ) || { rm -f "$tmp"; die "cannot write $tmp"; }
  mv -f "$tmp" "$PHONES_FILE" || { rm -f "$tmp"; die "cannot move $tmp to $PHONES_FILE"; }
  if [ "$n" -eq 0 ]; then
    echo "WARNING: host '$SYNC_HOST' declares no phones in $CONFIG; wrote an empty allow-list to $PHONES_FILE, so no phone can be used here" >&2
  else
    echo "wrote $n phone(s) for host $SYNC_HOST to $PHONES_FILE: $summary"
  fi
}

[ $# -ge 1 ] || usage
CMD="$1"; shift
case "$CMD" in
  acquire|renew|release|status|phone|sync-phones|_keepalive) ;;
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
KEPOCH=""
WANT_ID=""
CONFIG=""
SYNC_HOST=""

need_val() { [ $# -ge 2 ] && [ -n "$2" ] || usage_err "$1 needs a value"; }

while [ $# -gt 0 ]; do
  case "$CMD:$1" in
    *:--device) need_val "$@"; DEVICE="$2"; shift 2 ;;
    acquire:--wait) need_val "$@"; WAIT="$2"; shift 2 ;;
    acquire:--owner|renew:--owner|release:--owner|_keepalive:--owner)
      need_val "$@"; OWNER="$2"; shift 2 ;;
    acquire:--lease|acquire:--ttl|renew:--lease|renew:--ttl)
      need_val "$@"; LEASE="$2"; shift 2 ;;
    _keepalive:--epoch) need_val "$@"; KEPOCH="$2"; shift 2 ;;
    release:--force) FORCE=1; shift ;;
    phone:--id) need_val "$@"; WANT_ID="$2"; shift 2 ;;
    sync-phones:--config) need_val "$@"; CONFIG="$2"; shift 2 ;;
    sync-phones:--host) need_val "$@"; SYNC_HOST="$2"; shift 2 ;;
    *:-h|*:--help) usage ;;
    *) usage_err "unknown option for $CMD: $1" ;;
  esac
done

case "$DEVICE" in
  ''|*[!abcdefghijklmnopqrstuvwxyz0123456789-]*)
    usage_err "invalid device name '$DEVICE' (must match ^[a-z0-9-]+\$)" ;;
esac
if [ -n "$WANT_ID" ] && ! valid_phone_id "$WANT_ID"; then
  usage_err "invalid phone id '$(clean "$WANT_ID")' (must match ^[A-Za-z0-9._:][A-Za-z0-9._:-]*\$)"
fi
valid_num "$WAIT" 9 || usage_err "--wait must be a whole number of seconds (at most 9 digits, no leading 0)"
if ! valid_num "$LEASE" 9 || [ "$LEASE" -lt 1 ] || [ "$LEASE" -gt 86400 ]; then
  case "$CMD" in
    acquire|renew)
      usage_err "lease must be a whole number of seconds from 1 to 86400, no leading 0 (--lease, REMOTE_TEST_LOCK_LEASE or REMOTE_TEST_LOCK_TTL)" ;;
  esac
  # status, release and the keepalive only use the lease for owner files
  # without expires=; fall back to the default.
  LEASE=600
fi
valid_num "$GRACE" 9 || usage_err "REMOTE_TEST_LOCK_GRACE must be a whole number of seconds"
is_positive "$BEAT" || usage_err "REMOTE_TEST_LOCK_BEAT must be a number of seconds above 0"
is_positive "$POLL" || usage_err "REMOTE_TEST_LOCK_POLL must be a number of seconds above 0"
case "$OWNER" in
  ''|*$'\n'*|*=*) usage_err "invalid owner '$OWNER' (must be non-empty, no newline or '=')" ;;
esac
if [ "$CMD" = _keepalive ]; then
  valid_num "$KEPOCH" 12 || usage_err "_keepalive needs --epoch"
fi

# This script's absolute path, for starting the keepalive from any cwd.
# Empty when $0 has no "/" (bash -s or stdin give "bash"; never resolved
# against $PWD), so need_self fails: run the script by a path with a "/".
case "$0" in
  */*) SELF="$(CDPATH="" cd -- "${0%/*}/" >/dev/null && pwd)/${0##*/}" ;;
  *) SELF="" ;;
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
# The phone allow-list: beside the locks, under the same ownership checks.
PHONES_FILE="${REMOTE_TEST_PHONES_FILE:-$LOCK_PARENT/phones.tsv}"
case "$PHONES_FILE" in
  /*) ;;
  *) die "phone allow-list '$PHONES_FILE' must be an absolute path" ;;
esac

# The lock parent must belong to the current user and not be writable by
# group or others; anyone else who can write there could plant entries.
# find -perm is portable (stat flags differ between macOS and Linux); -H
# judges the target of a symlinked lock parent, as -O does.
check_parent() {
  [ -e "$LOCK_PARENT" ] || return 0
  if [ ! -O "$LOCK_PARENT" ]; then
    die "lock dir '$LOCK_PARENT' is not owned by the current user; use a user-private dir"
  fi
  if [ -n "$(find -H "$LOCK_PARENT" -maxdepth 0 \( -perm -0020 -o -perm -0002 \) 2>/dev/null)" ]; then
    die "lock dir '$LOCK_PARENT' is writable by group or others; make it private (chmod go-w)"
  fi
  return 0
}
check_parent

APID=""
RESOLVED_APID=""
case "$CMD" in
  acquire|renew) resolve_apid ;;
esac

case "$CMD" in
  acquire)    cmd_acquire ;;
  renew)      cmd_renew ;;
  release)    cmd_release ;;
  status)     cmd_status ;;
  phone)      cmd_phone ;;
  sync-phones) cmd_sync_phones ;;
  _keepalive) cmd_keepalive ;;
esac
