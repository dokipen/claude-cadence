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
# Test-only environment overrides. They are honoured ONLY when
# HOST_CLEANUP_TEST=1 is set and the script is not really running as root;
# otherwise any HOST_CLEANUP_* variable makes the script refuse (exit 2), so
# `sudo -E` cannot redirect what root acts on:
#   HOST_CLEANUP_ROOT      filesystem root for df/btrfs           (default /)
#   HOST_CLEANUP_TMP_DIR   directory holding flutter_tools.* dirs (default /tmp)
#   HOST_CLEANUP_MEMINFO   meminfo file read by --swap-reset      (default /proc/meminfo)
#   HOST_CLEANUP_PACMAN_CACHE  pacman cache, sized only  (default /var/cache/pacman/pkg)
#   HOST_CLEANUP_APT_CACHE     apt cache, sized only     (default /var/cache/apt/archives)
#   HOST_CLEANUP_EUID      effective uid for the root check       (default $EUID)
#   HOST_CLEANUP_KILL_WAIT seconds between SIGTERM and SIGKILL    (default 5)
#   HOST_CLEANUP_LSOF_BUDGET total seconds for the tmp step's open-file checks (default 300)
#   HOST_CLEANUP_OUT_RACE  symlink target planted at --out after its checks
#                          (simulates a lost open race; default unset)
#
# Exit status: 0 every step OK or SKIPPED, 1 a step FAILED or the output file
# cannot be created, 2 usage, a refused option or --apply without root.

set -uo pipefail

PROG=host-cleanup.sh

# ---- test-override gate (see header)
HC_TEST=0
hc_env_gate() {
  local v set=""
  for v in $(compgen -e); do
    case "$v" in
      HOST_CLEANUP_TEST) ;;
      HOST_CLEANUP_*) set="$set $v" ;;
    esac
  done
  if [ "${HOST_CLEANUP_TEST:-}" = 1 ]; then
    if [ "$EUID" -eq 0 ]; then
      echo "$PROG: refusing: HOST_CLEANUP_TEST=1 is for the test suite and is never honoured as root (do not use sudo -E)" >&2
      exit 2
    fi
    HC_TEST=1
  elif [ -n "$set" ]; then
    echo "$PROG: refusing: test-only override(s) set:$set. They are honoured only by the test suite; unset them (and never use sudo -E)." >&2
    exit 2
  fi
}
hc_env_gate
ov() { # ov NAME DEFAULT: the override's value in test mode, else DEFAULT
  if [ "$HC_TEST" = 1 ] && [ -n "${!1:-}" ]; then printf '%s' "${!1}"; else printf '%s' "$2"; fi
}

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
ROOT=$(ov HOST_CLEANUP_ROOT /)
TMP_DIR=$(ov HOST_CLEANUP_TMP_DIR /tmp)
MEMINFO=$(ov HOST_CLEANUP_MEMINFO /proc/meminfo)
PACMAN_CACHE=$(ov HOST_CLEANUP_PACMAN_CACHE /var/cache/pacman/pkg)
APT_CACHE=$(ov HOST_CLEANUP_APT_CACHE /var/cache/apt/archives)
RUN_EUID=$(ov HOST_CLEANUP_EUID "$EUID")
KILL_WAIT=$(ov HOST_CLEANUP_KILL_WAIT 5)
LSOF_BUDGET=$(ov HOST_CLEANUP_LSOF_BUDGET 300)

usage() {
  cat <<'EOF'
Usage: sudo bash host-cleanup.sh [--apply] [--out FILE] [options]

Dry run unless --apply. Removes only rebuilt/redownloaded data. Never prompts.
  --apply                 act (needs root); without it, only print the plan
  --out FILE              save output here; must not exist yet
                          (default ./host-cleanup-<UTC ts>.txt)
  --journal-size SIZE     journalctl --vacuum-size target (default 500M)
  --tmp-age-hours N       delete flutter_tools.* dirs older than N hours (default 6)
  --kill-pattern PAT      kill leaked processes whose command line matches PAT
                          (pkill -f ERE; repeatable; nothing is killed without
                          it; at least 8 characters; refused when it matches a
                          runner listener/worker, agentd, systemd, sshd, dockerd...,
                          or when a live process it matches is one; needs
                          procps-ng 4+ for pgrep -O),
                          e.g. 'claude-cadence/services/issues'
  --kill-user USER        only that user's processes (default github-runner;
                          never root or the sudo user)
  --kill-age SECS         only processes older than SECS (default 86400, min 3600)
  --swap-reset            swapoff -a, swapon -a, only when MemAvailable > swap used
                          + max(1 GiB, 10% of RAM); re-enables every device that was on,
                          with its old priority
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

RE_SIZE='^[1-9][0-9]*[KMGT]$'
if ! [[ $JOURNAL_SIZE =~ $RE_SIZE ]]; then
  echo "host-cleanup.sh: --journal-size must be a positive number with one unit K, M, G or T, like 500M" >&2
  exit 2
fi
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
# Command lines a kill pattern must never match (pkill -f matches the whole
# command line as an extended regex, like grep -E).
PROTECTED_CMDLINES=(
  "/home/github-runner/x/bin/Runner.Listener run"
  "/home/github-runner/x/bin/Runner.Worker spawnclient 1 2"
  "/bin/bash /home/github-runner/x/run.sh"
  "/bin/bash /home/github-runner/x/run-helper.sh"
  "/usr/bin/agentd"
  "/usr/local/bin/agentd serve"
  "systemd"
  "/usr/lib/systemd/systemd --user"
  "/sbin/init"
  "sshd: "
  "sshd: doki_pen@pts/0"
  "/usr/bin/sshd -D"
  "/usr/bin/dockerd -H fd://"
  "/usr/bin/containerd"
  "/usr/bin/containerd-shim-runc-v2 -namespace moby"
)
if [ "${#KILL_PATTERNS[@]}" -gt 0 ]; then
  # Never root or the person running sudo (their own session, shell, agent).
  kill_uid=""
  case "$KILL_USER" in
    *[!0-9]*) kill_uid=$(id -u -- "$KILL_USER" 2>/dev/null) ;;
    *) kill_uid="$KILL_USER" ;;
  esac
  if [ "$KILL_USER" = root ] || [ "$kill_uid" = 0 ] || [ "$KILL_USER" = 0 ]; then
    echo "host-cleanup.sh: refusing --kill-user $KILL_USER: never kill root's processes" >&2
    exit 2
  fi
  if { [ -n "${SUDO_USER:-}" ] && [ "$KILL_USER" = "$SUDO_USER" ]; } ||
    { [ -n "${SUDO_UID:-}" ] && [ -n "$kill_uid" ] && [ "$kill_uid" = "$SUDO_UID" ]; }; then
    echo "host-cleanup.sh: refusing --kill-user $KILL_USER: that is the user running sudo (it would kill your own session)" >&2
    exit 2
  fi
fi
for pat in ${KILL_PATTERNS[@]+"${KILL_PATTERNS[@]}"}; do
  if [ -z "$pat" ]; then
    echo "host-cleanup.sh: --kill-pattern must not be empty" >&2
    exit 2
  fi
  case "$pat" in
    *$'\n'*) echo "host-cleanup.sh: --kill-pattern must be one line (a wrapped pattern silently matches nothing)" >&2; exit 2 ;;
  esac
  if [ "${#pat}" -lt 8 ]; then
    echo "host-cleanup.sh: --kill-pattern '$pat' is too short (min 8 characters); name the leaking program, e.g. 'claude-cadence/services/issues'" >&2
    exit 2
  fi
  printf '%s\n' "${PROTECTED_CMDLINES[@]}" | grep -E -q -- "$pat" 2>/dev/null
  case $? in
    0)
      echo "host-cleanup.sh: refusing --kill-pattern '$pat': it matches a protected command line:" >&2
      printf '%s\n' "${PROTECTED_CMDLINES[@]}" | grep -E -- "$pat" 2>/dev/null | sed 's/^/  /' >&2
      exit 2 ;;
    1) ;;
    *) echo "host-cleanup.sh: --kill-pattern '$pat' is not a valid extended regex" >&2; exit 2 ;;
  esac
done
is_uint "$KILL_WAIT" || KILL_WAIT=5
is_uint "$LSOF_BUDGET" || LSOF_BUDGET=300

if [ "$APPLY" -eq 1 ] && [ "$RUN_EUID" != "0" ]; then
  echo "host-cleanup.sh: --apply needs root. Ask the owner to run: sudo bash $0 --apply ..." >&2
  echo "host-cleanup.sh: (the agent must never run sudo itself or route around a blocked sudo)" >&2
  exit 2
fi

# ---- output file: created once with O_EXCL, never reopened by name
[ -n "$OUT" ] || OUT="./host-cleanup-$(date -u +%Y%m%dT%H%M%SZ).txt"
# out_fd_ok: the fd 3 just opened on $OUT is a regular file with one link.
# Bash's noclobber open uses O_EXCL only when the target does not exist; an
# existing non-regular target (e.g. a symlink to a device swapped in after the
# checks above) is opened without it, so verify what was really opened.
out_fd_ok() {
  local h
  if [ -e /proc/self/fd/3 ]; then
    # Linux: inspect the open file itself (stat runs with fd 3 inherited).
    [ -f /proc/self/fd/3 ] || return 1
    h=$(stat -L -c %h /proc/self/fd/3 2>/dev/null) || return 1
  else
    # No /proc (BSD/macOS): the path must be a regular, non-symlink file.
    [ -f "$OUT" ] && [ ! -L "$OUT" ] || return 1
    # GNU stat first: BSD stat rejects -c, while GNU stat -f %l is a
    # filesystem field (max name length), not the link count.
    h=$(stat -c %h -- "$OUT" 2>/dev/null) || h=$(stat -f %l -- "$OUT" 2>/dev/null) || return 1
  fi
  [ "$h" = 1 ]
}

open_out() {
  local parent race
  case "$OUT" in
    */*) parent="${OUT%/*}"; [ -n "$parent" ] || parent=/ ;;
    *) parent=. ;;
  esac
  if [ ! -d "$parent" ] || [ -L "$parent" ]; then
    echo "$PROG: the --out directory must exist and must not be a symlink: $parent" >&2
    exit 1
  fi
  if [ -e "$OUT" ] || [ -L "$OUT" ]; then
    echo "$PROG: $OUT already exists (or is a symlink); refusing to reuse it. Pick a new --out name." >&2
    exit 1
  fi
  # Test-only: simulate losing the race (a symlink swapped in after the checks).
  race=$(ov HOST_CLEANUP_OUT_RACE "")
  [ -z "$race" ] || ln -s -- "$race" "$OUT"
  umask 022
  set -C
  if ! { exec 3>"$OUT"; } 2>/dev/null; then
    echo "$PROG: cannot create $OUT (it appeared meanwhile, or the directory is not writable). Pick a new --out name." >&2
    exit 1
  fi
  set +C
  if ! out_fd_ok; then
    exec 3>&-
    echo "$PROG: refusing $OUT: what was opened is not a new regular file with one link (a symlink or device was swapped in?). Nothing was written; pick a new --out name in a directory only you can write." >&2
    exit 1
  fi
  if is_uint "${SUDO_UID:-}" && is_uint "${SUDO_GID:-}"; then
    # Linux: chown the file opened above through its fd, so a path swapped
    # in meanwhile is never touched. Elsewhere: chown -h (never follows).
    if [ -e /proc/self/fd/3 ]; then
      chown "$SUDO_UID:$SUDO_GID" /proc/self/fd/3 2>/dev/null || true
    else
      chown -h "$SUDO_UID:$SUDO_GID" "$OUT" 2>/dev/null || true
    fi
  fi
}
open_out

# tee_out: copy stdin to stdout and to fd 3 (the file opened above). A shell
# loop, not tee, so the file is never reopened by path or /dev/fd.
tee_out() {
  local l
  while IFS= read -r l || [ -n "$l" ]; do
    printf '%s\n' "$l"
    printf '%s\n' "$l" >&3
  done
}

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
      # keep the installed version and one older one (a rollback target)
      act_step packages paccache -rk2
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
  local d n=0 kept=0 failed=0 mins=$((TMP_AGE_HOURS * 60)) inuse=none
  local deadline=$((SECONDS + LSOF_BUDGET)) left_s spent=0
  if have lsof; then
    inuse="lsof"
    have timeout || echo "NOTE: timeout not installed; lsof +D runs without a time cap"
  elif have fuser; then
    inuse="fuser"
    echo "NOTE: lsof not installed; fuser checks only the dir itself (not files inside) for use"
  else
    echo "NOTE: neither lsof nor fuser installed; cannot check for open files, relying on modification times only"
  fi
  # -type d without -L: symlinks are never matched or followed.
  while IFS= read -r -d '' d; do
    # Something inside changed recently: a live build may still be using it.
    if [ -n "$(find "$d" -mmin "-$mins" -print -quit 2>/dev/null)" ]; then
      echo "kept (modified inside within ${TMP_AGE_HOURS}h): $d"
      kept=$((kept + 1))
      continue
    fi
    # One time budget for all open-file checks: many big stale dirs must not
    # make the run take hours. Once it is spent, the rest are kept.
    left_s=$((deadline - SECONDS))
    if [ "$inuse" = lsof ] && [ "$left_s" -le 0 ]; then
      echo "kept (open-file check budget of ${LSOF_BUDGET}s spent): $d"
      kept=$((kept + 1))
      spent=1
      continue
    fi
    if dir_in_use "$d" "$inuse" "$left_s"; then
      echo "kept (open files or in use): $d"
      kept=$((kept + 1))
      continue
    fi
    n=$((n + 1))
    du -sh "$d" 2>/dev/null
    act rm -rf --one-file-system -- "$d" || failed=1
  done < <(find "$TMP_DIR" -maxdepth 1 -name 'flutter_tools.*' -type d -mmin "+$mins" -print0 2>/dev/null)
  echo "matched: $n, kept as possibly in use: $kept"
  [ "$spent" -eq 0 ] || echo "NOTE: the ${LSOF_BUDGET}s open-file check budget ran out; the remaining stale dirs were kept. Run again to check them."
  if [ "$failed" -eq 1 ]; then record tmp FAILED; else record tmp OK; fi
}

# dir_in_use DIR TOOL SECS: best effort; 0 when something has DIR (or, with
# lsof, a file under it) open. lsof gets at most SECS. Conservative: only
# "lsof exit 1 with no output" means not in use; a timeout (124) or any other
# exit (lsof errors also exit 1 or >1) counts as in use.
dir_in_use() {
  local out rc
  case "$2" in
    lsof)
      if have timeout; then
        out=$(timeout "$3" lsof -w -t +D "$1" 2>/dev/null)
        rc=$?
      else
        out=$(lsof -w -t +D "$1" 2>/dev/null)
        rc=$?
      fi
      [ -n "$out" ] && return 0
      [ "$rc" -ne 1 ] ;;
    fuser) fuser -s "$1" >/dev/null 2>&1 ;;
    *) return 1 ;;
  esac
}

step_kill() {
  section "Leaked processes (user $KILL_USER, older than ${KILL_AGE}s)"
  if [ "${#KILL_PATTERNS[@]}" -eq 0 ]; then
    echo "no --kill-pattern given; nothing to kill (e.g. --kill-pattern 'claude-cadence/services/issues')"
    record kill SKIPPED
    return
  fi
  if ! have pkill || ! have pgrep; then echo "pkill/pgrep not installed"; record kill FAILED; return; fi
  local help
  # Captured first: grep -q exiting early would SIGPIPE pgrep under pipefail.
  help=$(pgrep --help 2>&1)
  if ! printf '%s\n' "$help" | grep -q -- '--older'; then
    echo "this pgrep has no -O/--older (procps-ng too old, needs 4+); refusing to kill without an age filter"
    record kill FAILED
    return
  fi
  if ! printf '%s\n' "$help" | grep -q -- '--list-full'; then
    echo "this pgrep has no -a/--list-full; refusing to kill without first checking what would match"
    record kill FAILED
    return
  fi
  local pat rc left failed=0 matched prc bad
  for pat in "${KILL_PATTERNS[@]}"; do
    echo "pattern: $pat"
    # Live check (also in dry run): list what this pattern matches right now
    # and refuse it if any match is a runner, agentd, sshd, dockerd,
    # containerd or systemd process. The static check above only tests
    # sample command lines.
    matched=$(pgrep -a -u "$KILL_USER" -f -O "$KILL_AGE" -- "$pat" | LC_ALL=C tr -d '\000-\011\013-\037\177')
    prc=${PIPESTATUS[0]}
    if [ "$prc" -ge 2 ]; then
      echo "REFUSED: pgrep -a failed (exit $prc); not killing anything for this pattern"
      failed=1
      continue
    fi
    echo "matching now: $(printf '%s' "$matched" | grep -c .)"
    [ -z "$matched" ] || printf '%s\n' "$matched" | head -n 50 | sed 's/^/  /'
    bad=$(printf '%s\n' "$matched" | grep -F -e Runner.Listener -e Runner.Worker -e run.sh \
      -e run-helper.sh -e agentd -e sshd -e dockerd -e containerd -e systemd)
    if [ -n "$bad" ]; then
      echo "REFUSED: pattern '$pat' matches live protected processes (runner, agentd, sshd, dockerd, containerd, systemd); nothing killed for it:"
      printf '%s\n' "$bad" | head -n 50 | sed 's/^/  /'
      failed=1
      continue
    fi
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

# active_swaps: one "NAME PRIO" line per active swap device/file.
active_swaps() {
  local out=""
  have swapon && out=$(swapon --show=NAME,PRIO --noheadings --raw 2>/dev/null)
  if [ -z "$out" ] && [ -r /proc/swaps ]; then
    out=$(awk 'NR > 1 { print $1, $5 }' /proc/swaps)
  fi
  [ -n "$out" ] && printf '%s\n' "$out"
}
swap_names() { printf '%s\n' "$1" | awk 'NF { print $1 }'; }

step_swap() {
  section "Swap reset"
  if [ "$SWAP_RESET" -eq 0 ]; then record swap-reset SKIPPED; return; fi
  local avail memtotal total free used headroom
  avail=$(meminfo_kb MemAvailable)
  memtotal=$(meminfo_kb MemTotal)
  total=$(meminfo_kb SwapTotal)
  free=$(meminfo_kb SwapFree)
  if ! is_uint "$avail" || ! is_uint "$memtotal" || ! is_uint "$total" || ! is_uint "$free"; then
    echo "cannot read MemTotal/MemAvailable/SwapTotal/SwapFree from $MEMINFO"
    record swap-reset FAILED
    return
  fi
  used=$((total - free))
  headroom=$((memtotal / 10))
  [ "$headroom" -ge 1048576 ] || headroom=1048576
  echo "MemAvailable ${avail} kB, swap used ${used} kB, headroom ${headroom} kB (max of 1 GiB and 10% of MemTotal)"
  if [ "$used" -eq 0 ]; then
    echo "swap is empty; nothing to do"
    record swap-reset SKIPPED
    return
  fi
  if [ "$avail" -le $((used + headroom)) ]; then
    echo "not enough available RAM to take back the swapped pages plus headroom; skipping (swapoff could trigger the OOM killer)"
    record swap-reset SKIPPED
    return
  fi
  local before before_names after dev prio missing="" ok=1
  # NAME PRIO, recorded so a device re-enabled by hand gets its old priority
  # back (e.g. zram at 100 above a disk swap file).
  before=$(active_swaps)
  before_names=$(swap_names "$before")
  echo "active swap before (name priority): $(printf '%s' "$before" | tr '\n' ';')"
  # swapon -a runs even when swapoff fails half way, so nothing stays off.
  act swapoff -a || ok=0
  act swapon -a || ok=0
  if [ "$APPLY" -eq 1 ] && [ -n "$before_names" ]; then
    after=$(swap_names "$(active_swaps)")
    while IFS=' ' read -r dev prio; do
      [ -n "$dev" ] || continue
      printf '%s\n' "$after" | grep -Fxq -- "$dev" && continue
      # A negative priority is the kernel's automatic one: leave it out.
      if is_uint "${prio:-}"; then
        act swapon -p "$prio" -- "$dev" || true
      else
        act swapon -- "$dev" || true
      fi
    done <<<"$before"
    after=$(swap_names "$(active_swaps)")
    while IFS= read -r dev; do
      [ -n "$dev" ] || continue
      printf '%s\n' "$after" | grep -Fxq -- "$dev" || missing="$missing $dev"
    done <<<"$before_names"
    echo "active swap after: $(printf '%s' "$after" | tr '\n' ' ')"
  elif [ "$APPLY" -eq 0 ]; then
    echo "would then re-enable (swapon [-p PRIO] -- DEV, with its old priority when >= 0) any of these still off: $(printf '%s' "$before_names" | tr '\n' ' ')"
  fi
  if [ -n "$missing" ]; then
    echo "FAILED: SWAP DEVICES STILL OFF:$missing"
    echo "FAILED: re-enable them by hand (sudo swapon [-p PRIO] -- DEV, PRIO from 'active swap before'); zram/systemd .swap units may need: sudo systemctl start <dev>.swap"
    ok=0
  fi
  if [ "$ok" -eq 1 ]; then record swap-reset OK; else record swap-reset FAILED; fi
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

main 3>&- 2>&1 | tee_out
status=${PIPESTATUS[0]}
exec 3>&-
exit "$status"
