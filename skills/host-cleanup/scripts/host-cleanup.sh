#!/usr/bin/env bash
# host-cleanup.sh: free disk and memory on a Linux agentd / self-hosted
# runner host by removing only things that are rebuilt or downloaded again.
# Meant for the OWNER to run with sudo. DRY RUN by default: it prints what it
# would run (with sizes); --apply acts. It never prompts.
#
#   sudo bash host-cleanup.sh [--apply] [--out FILE] [options]
#
# Steps: unused docker images and build cache (never volumes), package cache,
# journal vacuum, stale /tmp/flutter_tools.* dirs, leaked processes (only with
# --kill-pattern), then optional swap reset and btrfs balance. Prints df and
# free before and after, saves everything to FILE (default
# ./host-cleanup-<UTC timestamp>.txt), chowned to the sudo user.
#
# It never runs 'docker volume prune' or 'docker system prune --volumes',
# never removes runners, and never deletes anything outside the steps above.
#
# Environment overrides (for tests):
#   HOST_CLEANUP_ROOT      filesystem root for df/btrfs           (default /)
#   HOST_CLEANUP_TMP_DIR   directory holding flutter_tools.* dirs (default /tmp)
#   HOST_CLEANUP_MEMINFO   meminfo file read by --swap-reset      (default /proc/meminfo)
#   HOST_CLEANUP_PACMAN_CACHE  pacman cache, sized only  (default /var/cache/pacman/pkg)
#   HOST_CLEANUP_APT_CACHE     apt cache, sized only     (default /var/cache/apt/archives)
#   HOST_CLEANUP_EUID      effective uid for the root check       (default $EUID)
#   HOST_CLEANUP_KILL_WAIT seconds between SIGTERM and SIGKILL    (default 5)
#
# Exit status: 0 every step OK or SKIPPED, 1 a step FAILED or the output file
# cannot be written, 2 usage or --apply without root.

set -uo pipefail

APPLY=0
OUT=""
JOURNAL_SIZE=500M
TMP_AGE_HOURS=6
KILL_USER=github-runner
KILL_AGE=86400
KILL_PATTERNS=()
SWAP_RESET=0
BTRFS_BALANCE=0
SKIP_DOCKER=0
SKIP_PACKAGES=0
SKIP_JOURNAL=0
SKIP_TMP=0
ROOT="${HOST_CLEANUP_ROOT:-/}"
TMP_DIR="${HOST_CLEANUP_TMP_DIR:-/tmp}"
MEMINFO="${HOST_CLEANUP_MEMINFO:-/proc/meminfo}"
PACMAN_CACHE="${HOST_CLEANUP_PACMAN_CACHE:-/var/cache/pacman/pkg}"
APT_CACHE="${HOST_CLEANUP_APT_CACHE:-/var/cache/apt/archives}"
RUN_EUID="${HOST_CLEANUP_EUID:-$EUID}"
KILL_WAIT="${HOST_CLEANUP_KILL_WAIT:-5}"

usage() {
  cat <<'EOF'
Usage: sudo bash host-cleanup.sh [--apply] [--out FILE] [options]

Dry run unless --apply. Removes only rebuilt/redownloaded data. Never prompts.
  --apply                 act (needs root); without it, only print the plan
  --out FILE              save output here (default ./host-cleanup-<UTC ts>.txt)
  --journal-size SIZE     journalctl --vacuum-size target (default 500M)
  --tmp-age-hours N       delete flutter_tools.* dirs older than N hours (default 6)
  --kill-pattern PAT      kill leaked processes whose command line matches PAT
                          (pkill -f; repeatable; nothing is killed without it),
                          e.g. 'claude-cadence/services/issues'
  --kill-user USER        only that user's processes (default github-runner)
  --kill-age SECS         only processes older than SECS (default 86400, min 3600)
  --swap-reset            swapoff -a && swapon -a, only when MemAvailable > swap used
  --btrfs-balance         btrfs balance start -dusage=10 / (only when / is btrfs)
  --skip-docker | --skip-packages | --skip-journal | --skip-tmp
EOF
}

is_uint() {
  case "${1:-}" in
    '' | *[!0-9]*) return 1 ;;
    *) return 0 ;;
  esac
}

need_arg() {
  if [ "$1" -lt 2 ]; then
    echo "host-cleanup.sh: $2 needs a value" >&2
    usage >&2
    exit 2
  fi
}

while [ $# -gt 0 ]; do
  case "$1" in
    --apply) APPLY=1; shift ;;
    --out) need_arg $# "$1"; OUT="$2"; shift 2 ;;
    --journal-size) need_arg $# "$1"; JOURNAL_SIZE="$2"; shift 2 ;;
    --tmp-age-hours) need_arg $# "$1"; TMP_AGE_HOURS="$2"; shift 2 ;;
    --kill-pattern) need_arg $# "$1"; KILL_PATTERNS+=("$2"); shift 2 ;;
    --kill-user) need_arg $# "$1"; KILL_USER="$2"; shift 2 ;;
    --kill-age) need_arg $# "$1"; KILL_AGE="$2"; shift 2 ;;
    --swap-reset) SWAP_RESET=1; shift ;;
    --btrfs-balance) BTRFS_BALANCE=1; shift ;;
    --skip-docker) SKIP_DOCKER=1; shift ;;
    --skip-packages) SKIP_PACKAGES=1; shift ;;
    --skip-journal) SKIP_JOURNAL=1; shift ;;
    --skip-tmp) SKIP_TMP=1; shift ;;
    -h | --help) usage; exit 0 ;;
    *) echo "host-cleanup.sh: unknown argument: $1" >&2; usage >&2; exit 2 ;;
  esac
done

case "$JOURNAL_SIZE" in
  [0-9]*) ;;
  *) echo "host-cleanup.sh: --journal-size must look like 500M" >&2; exit 2 ;;
esac
case "$JOURNAL_SIZE" in
  *[!0-9KMGT]*) echo "host-cleanup.sh: --journal-size must look like 500M" >&2; exit 2 ;;
esac
if ! is_uint "$TMP_AGE_HOURS" || [ "$TMP_AGE_HOURS" -lt 1 ]; then
  echo "host-cleanup.sh: --tmp-age-hours must be a whole number >= 1" >&2
  exit 2
fi
if ! is_uint "$KILL_AGE" || [ "$KILL_AGE" -lt 3600 ]; then
  echo "host-cleanup.sh: --kill-age must be a whole number of seconds >= 3600 (live jobs must be spared)" >&2
  exit 2
fi
if [ -z "$KILL_USER" ]; then
  echo "host-cleanup.sh: --kill-user must not be empty" >&2
  exit 2
fi
for pat in ${KILL_PATTERNS[@]+"${KILL_PATTERNS[@]}"}; do
  if [ -z "$pat" ]; then
    echo "host-cleanup.sh: --kill-pattern must not be empty" >&2
    exit 2
  fi
  case "$pat" in
    *$'\n'*) echo "host-cleanup.sh: --kill-pattern must be one line (a wrapped pattern silently matches nothing)" >&2; exit 2 ;;
  esac
done
is_uint "$KILL_WAIT" || KILL_WAIT=5

if [ "$APPLY" -eq 1 ] && [ "$RUN_EUID" != "0" ]; then
  echo "host-cleanup.sh: --apply needs root. Ask the owner to run: sudo bash $0 --apply ..." >&2
  echo "host-cleanup.sh: (the agent must never run sudo itself or route around a blocked sudo)" >&2
  exit 2
fi

[ -n "$OUT" ] || OUT="./host-cleanup-$(date -u +%Y%m%dT%H%M%SZ).txt"
if [ -L "$OUT" ]; then
  echo "host-cleanup.sh: refusing to write through a symlink: $OUT" >&2
  exit 1
fi
umask 022
if ! : >"$OUT"; then
  echo "host-cleanup.sh: cannot write $OUT" >&2
  exit 1
fi

have() { command -v "$1" >/dev/null 2>&1; }

STEP_NAMES=()
STEP_RESULTS=()
record() {
  STEP_NAMES+=("$1")
  STEP_RESULTS+=("$2")
  echo "[$2] $1"
}

section() {
  printf '\n===== %s =====\n' "$1"
}

# act CMD...: print and run in --apply mode, only print in dry run.
act() {
  if [ "$APPLY" -eq 1 ]; then
    printf '+ %s\n' "$(printf '%q ' "$@")"
    "$@"
  else
    printf 'would run: %s\n' "$(printf '%q ' "$@")"
    return 0
  fi
}

# act_step NAME CMD...: act, then record NAME as OK or FAILED.
act_step() {
  local name="$1"
  shift
  if act "$@"; then record "$name" OK; else record "$name" FAILED; fi
}

root_fstype() {
  if have findmnt; then
    findmnt -n -o FSTYPE --target "$ROOT" 2>/dev/null | head -n 1
  elif have stat; then
    # GNU stat only; BSD stat would print its arguments instead.
    stat -f -c %T "$ROOT" 2>/dev/null | grep -v '^-'
  fi
}

show_state() {
  df -h "$ROOT"
  echo
  free -h
}

step_docker() {
  section "Docker: unused images and build cache (never volumes)"
  if [ "$SKIP_DOCKER" -eq 1 ]; then record docker SKIPPED; return; fi
  if ! have docker; then echo "docker not installed"; record docker SKIPPED; return; fi
  docker system df 2>&1
  local ok=1
  act docker image prune -a -f || ok=0
  act docker builder prune -a -f || ok=0
  echo "Volumes are left alone: they can hold real data. List dangling ones with host-report.sh and ask the owner."
  if [ "$ok" -eq 1 ]; then record docker OK; else record docker FAILED; fi
}

step_packages() {
  section "Package cache"
  if [ "$SKIP_PACKAGES" -eq 1 ]; then record packages SKIPPED; return; fi
  if have pacman; then
    du -sh "$PACMAN_CACHE" 2>/dev/null
    if have paccache; then
      act_step packages paccache -rk1
    else
      act_step packages pacman -Sc --noconfirm
    fi
  elif have apt-get; then
    du -sh "$APT_CACHE" 2>/dev/null
    act_step packages apt-get clean
  else
    echo "no pacman or apt-get"
    record packages SKIPPED
  fi
}

step_journal() {
  section "systemd journal (vacuum to $JOURNAL_SIZE)"
  if [ "$SKIP_JOURNAL" -eq 1 ]; then record journal SKIPPED; return; fi
  if ! have journalctl; then echo "journalctl not installed"; record journal SKIPPED; return; fi
  journalctl --disk-usage 2>&1
  act_step journal journalctl "--vacuum-size=$JOURNAL_SIZE"
}

step_tmp() {
  section "Stale $TMP_DIR/flutter_tools.* dirs (older than ${TMP_AGE_HOURS}h)"
  if [ "$SKIP_TMP" -eq 1 ]; then record tmp SKIPPED; return; fi
  local d n=0 failed=0
  # -type d without -L: symlinks are never matched or followed.
  while IFS= read -r -d '' d; do
    n=$((n + 1))
    du -sh "$d" 2>/dev/null
    act rm -rf --one-file-system -- "$d" || failed=1
  done < <(find "$TMP_DIR" -maxdepth 1 -name 'flutter_tools.*' -type d -mmin "+$((TMP_AGE_HOURS * 60))" -print0 2>/dev/null)
  echo "matched: $n"
  if [ "$failed" -eq 1 ]; then record tmp FAILED; else record tmp OK; fi
}

step_kill() {
  section "Leaked processes (user $KILL_USER, older than ${KILL_AGE}s)"
  if [ "${#KILL_PATTERNS[@]}" -eq 0 ]; then
    echo "no --kill-pattern given; nothing to kill (e.g. --kill-pattern 'claude-cadence/services/issues')"
    record kill SKIPPED
    return
  fi
  if ! have pkill || ! have pgrep; then echo "pkill/pgrep not installed"; record kill FAILED; return; fi
  if ! pgrep --help 2>&1 | grep -q -- '--older'; then
    echo "this pgrep has no -O/--older (procps-ng too old); refusing to kill without an age filter"
    record kill FAILED
    return
  fi
  local pat rc left failed=0
  for pat in "${KILL_PATTERNS[@]}"; do
    echo "pattern: $pat"
    echo "matching now: $(pgrep -c -u "$KILL_USER" -f -O "$KILL_AGE" -- "$pat")"
    pgrep -a -u "$KILL_USER" -f -O "$KILL_AGE" -- "$pat" | head -n 10
    # pkill prints nothing either way and exits 1 when nothing matched (not an error).
    act pkill -TERM -u "$KILL_USER" -f -O "$KILL_AGE" -- "$pat"
    rc=$?
    [ "$rc" -ge 2 ] && failed=1
    if [ "$APPLY" -eq 1 ] && [ "$rc" -eq 0 ]; then
      sleep "$KILL_WAIT"
      # These test servers are known to ignore SIGTERM.
      act pkill -KILL -u "$KILL_USER" -f -O "$KILL_AGE" -- "$pat"
      rc=$?
      [ "$rc" -ge 2 ] && failed=1
      sleep 1
    elif [ "$APPLY" -eq 0 ]; then
      printf 'would run (after %ss, for survivors): %s\n' "$KILL_WAIT" "$(printf '%q ' pkill -KILL -u "$KILL_USER" -f -O "$KILL_AGE" -- "$pat")"
    fi
    left=$(pgrep -c -u "$KILL_USER" -f -O "$KILL_AGE" -- "$pat")
    echo "remaining: ${left:-0}"
    [ "$APPLY" -eq 1 ] && [ "${left:-0}" -gt 0 ] && failed=1
  done
  if [ "$failed" -eq 1 ]; then record kill FAILED; else record kill OK; fi
}

meminfo_kb() {
  awk -v k="$1:" '$1 == k { print $2; exit }' "$MEMINFO" 2>/dev/null
}

step_swap() {
  section "Swap reset"
  if [ "$SWAP_RESET" -eq 0 ]; then record swap-reset SKIPPED; return; fi
  local avail total free used
  avail=$(meminfo_kb MemAvailable)
  total=$(meminfo_kb SwapTotal)
  free=$(meminfo_kb SwapFree)
  if ! is_uint "$avail" || ! is_uint "$total" || ! is_uint "$free"; then
    echo "cannot read MemAvailable/SwapTotal/SwapFree from $MEMINFO"
    record swap-reset FAILED
    return
  fi
  used=$((total - free))
  echo "MemAvailable ${avail} kB, swap used ${used} kB"
  if [ "$used" -eq 0 ]; then
    echo "swap is empty; nothing to do"
    record swap-reset SKIPPED
    return
  fi
  if [ "$avail" -le "$used" ]; then
    echo "not enough available RAM to take back the swapped pages; skipping (swapoff could trigger the OOM killer)"
    record swap-reset SKIPPED
    return
  fi
  if act swapoff -a && act swapon -a; then record swap-reset OK; else record swap-reset FAILED; fi
}

step_balance() {
  section "btrfs balance"
  if [ "$BTRFS_BALANCE" -eq 0 ]; then record btrfs-balance SKIPPED; return; fi
  local fstype
  fstype=$(root_fstype)
  if [ "$fstype" != "btrfs" ]; then
    echo "$ROOT is ${fstype:-of unknown type}, not btrfs"
    record btrfs-balance SKIPPED
    return
  fi
  if ! have btrfs; then echo "btrfs not installed"; record btrfs-balance FAILED; return; fi
  act_step btrfs-balance btrfs balance start -dusage=10 "$ROOT"
}

main() {
  echo "host-cleanup on $(hostname 2>/dev/null || echo unknown) at $(date -u +%Y-%m-%dT%H:%M:%SZ), euid $RUN_EUID"
  if [ "$APPLY" -eq 1 ]; then
    echo "MODE: APPLY"
  else
    echo "MODE: DRY RUN (nothing is changed; rerun with --apply to act)"
  fi

  section "Before"
  show_state

  step_docker
  step_packages
  step_journal
  step_tmp
  step_kill
  step_swap
  step_balance

  section "After"
  show_state

  section "Summary"
  local i failed=0
  for i in "${!STEP_NAMES[@]}"; do
    printf '%-14s %s\n' "${STEP_NAMES[$i]}" "${STEP_RESULTS[$i]}"
    [ "${STEP_RESULTS[$i]}" = "FAILED" ] && failed=1
  done
  [ "$APPLY" -eq 1 ] || echo "(dry run: nothing was changed)"
  echo "Output saved to $OUT"
  return "$failed"
}

main 2>&1 | tee "$OUT"
status=${PIPESTATUS[0]}

if is_uint "${SUDO_UID:-}" && is_uint "${SUDO_GID:-}"; then
  chown "$SUDO_UID:$SUDO_GID" "$OUT" 2>/dev/null || true
fi
exit "$status"
