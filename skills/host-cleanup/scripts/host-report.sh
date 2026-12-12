#!/usr/bin/env bash
# host-report.sh: READ-ONLY disk/memory report for a Linux agentd /
# self-hosted GitHub Actions runner host. Meant for the OWNER to run with
# sudo, because as a normal user du and /proc silently undercount:
#
#   sudo bash host-report.sh [--out FILE] [--runner-root DIR] [--du-timeout SECS]
#
# It never changes anything. All output goes to the terminal and to FILE
# (default ./host-report-<UTC timestamp>.txt); under sudo FILE is chowned to
# the invoking user so the agent can read it.
#
# Sections (each skipped with a note when its tool is missing): df, free and
# swap, btrfs usage/subvolumes (when / is btrfs), du of /, per-runner sizes
# and unit state, /var/lib, docker disk use and dangling volumes, journal,
# package cache, /tmp and flutter_tools.* dirs, leaked processes, lsof +L1.
#
# Test-only environment overrides. They are honoured ONLY when
# HOST_CLEANUP_TEST=1 is set and the script is not really running as root;
# otherwise any HOST_CLEANUP_* variable makes the script refuse (exit 2), so
# `sudo -E` cannot redirect what root reads or where it writes:
#   HOST_CLEANUP_ROOT           filesystem root for du/btrfs/fs type (default /)
#   HOST_CLEANUP_TMP_DIR        temp dir to size                     (default /tmp)
#   HOST_CLEANUP_VAR_LIB        /var/lib to size                     (default /var/lib)
#   HOST_CLEANUP_PACMAN_CACHE   pacman package cache       (default /var/cache/pacman/pkg)
#   HOST_CLEANUP_APT_CACHE      apt package cache          (default /var/cache/apt/archives)
#   HOST_CLEANUP_SYSTEMD_DIR    systemd unit dir           (default /etc/systemd/system)
#   HOST_CLEANUP_PROC_DIR       procfs root read for VmSwap          (default /proc)
#   HOST_CLEANUP_EUID           effective uid used for the root check (default $EUID)
#   HOST_CLEANUP_OUT_RACE       symlink target planted at --out after its checks
#                               (simulates a lost open race; default unset)
#
# Exit status: 0 report written, 1 cannot create the output file, 2 usage.

set -uo pipefail

PROG=host-report.sh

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

RUNNER_ROOT=/home/github-runner
DU_TIMEOUT=600
CMD_TIMEOUT=60
OUT=""
ROOT=$(ov HOST_CLEANUP_ROOT /)
TMP_DIR=$(ov HOST_CLEANUP_TMP_DIR /tmp)
VAR_LIB=$(ov HOST_CLEANUP_VAR_LIB /var/lib)
PACMAN_CACHE=$(ov HOST_CLEANUP_PACMAN_CACHE /var/cache/pacman/pkg)
APT_CACHE=$(ov HOST_CLEANUP_APT_CACHE /var/cache/apt/archives)
SYSTEMD_DIR=$(ov HOST_CLEANUP_SYSTEMD_DIR /etc/systemd/system)
RUN_EUID=$(ov HOST_CLEANUP_EUID "$EUID")
PROC_DIR=$(ov HOST_CLEANUP_PROC_DIR /proc)

usage() {
  cat <<'EOF'
Usage: sudo bash host-report.sh [--out FILE] [--runner-root DIR] [--du-timeout SECS]

READ-ONLY. Prints a disk/memory report and saves it to FILE
(default ./host-report-<UTC timestamp>.txt; FILE must not exist yet),
owned by the sudo user.
  --runner-root DIR   self-hosted runner folders live here (default /home/github-runner)
  --du-timeout SECS   time limit for each du scan (default 600)
EOF
}

is_uint() {
  case "${1:-}" in
    '' | *[!0-9]*) return 1 ;;
    *) return 0 ;;
  esac
}

while [ $# -gt 0 ]; do
  case "$1" in
    --out)
      [ $# -ge 2 ] || { usage >&2; exit 2; }
      OUT="$2"; shift 2 ;;
    --runner-root)
      [ $# -ge 2 ] || { usage >&2; exit 2; }
      RUNNER_ROOT="$2"; shift 2 ;;
    --du-timeout)
      if [ $# -lt 2 ] || ! is_uint "$2"; then usage >&2; exit 2; fi
      DU_TIMEOUT="$2"; shift 2 ;;
    -h | --help) usage; exit 0 ;;
    *) echo "host-report.sh: unknown argument: $1" >&2; usage >&2; exit 2 ;;
  esac
done

# ---- output file: created once with O_EXCL, never reopened by name
[ -n "$OUT" ] || OUT="./host-report-$(date -u +%Y%m%dT%H%M%SZ).txt"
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

section() {
  printf '\n===== %s =====\n' "$1"
}

skip_missing() {
  echo "SKIPPED: $1 not installed"
}

# run_t SECS CMD...: run CMD under timeout when available.
run_t() {
  local secs="$1"
  shift
  if have timeout; then
    timeout "$secs" "$@"
    local rc=$?
    # stderr: stdout is often piped into sort/awk
    [ "$rc" -eq 124 ] && echo "(timed out after ${secs}s; partial output; rerun with a larger --du-timeout)" >&2
    return "$rc"
  fi
  "$@"
}

root_fstype() {
  if have findmnt; then
    findmnt -n -o FSTYPE --target "$ROOT" 2>/dev/null | head -n 1
  elif have stat; then
    # GNU stat only; BSD stat would print its arguments instead.
    stat -f -c %T "$ROOT" 2>/dev/null | grep -v '^-'
  fi
}

# strip a UTF-8 BOM (the runner writes .runner with one) and read a field.
runner_field() {
  local file="$1" field="$2"
  LC_ALL=C sed $'1s/^\xef\xbb\xbf//' "$file" 2>/dev/null | jq -r --arg f "$field" '.[$f] // empty | tostring' 2>/dev/null |
    LC_ALL=C tr -d '[:cntrl:]' | LC_ALL=C cut -c 1-200
}

RE_UNIT='^actions\.runner\.[A-Za-z0-9_.-]+\.service$'

# regular_file PATH: exists, is a regular file and not a symlink (root reads
# these files; a symlink to /etc/shadow must not be followed).
regular_file() {
  [ -f "$1" ] && [ ! -L "$1" ]
}

report_btrfs() {
  section "btrfs (df and du do not add up on btrfs)"
  local fstype
  fstype=$(root_fstype)
  if [ "$fstype" != "btrfs" ]; then
    echo "SKIPPED: $ROOT is ${fstype:-of unknown type}, not btrfs"
    return 0
  fi
  if ! have btrfs; then
    skip_missing btrfs
    return 0
  fi
  run_t "$CMD_TIMEOUT" btrfs filesystem usage "$ROOT"
  echo
  # Parse the byte-exact form for the ENOSPC check.
  local raw unalloc meta_pct
  raw=$(run_t "$CMD_TIMEOUT" btrfs filesystem usage -b "$ROOT" 2>/dev/null)
  unalloc=$(printf '%s\n' "$raw" | awk -F: '/Device unallocated:/ { gsub(/[^0-9]/, "", $2); print $2; exit }')
  meta_pct=$(printf '%s\n' "$raw" | awk '/^Metadata,/ { if (match($0, /\([0-9.]+%\)/)) { print substr($0, RSTART + 1, RLENGTH - 3); exit } }')
  if is_uint "$unalloc" && [ -n "$meta_pct" ]; then
    local unalloc_mib=$((unalloc / 1048576))
    echo "parsed: unallocated ${unalloc_mib} MiB, metadata ${meta_pct}% used"
    if [ "$unalloc_mib" -lt 2048 ] && awk -v p="$meta_pct" 'BEGIN { exit !(p > 85) }'; then
      echo "WARN: btrfs unallocated is nearly 0 (${unalloc_mib} MiB) and metadata is ${meta_pct}% used:"
      echo "WARN: writes can fail with ENOSPC before df shows 0. Free space, then 'btrfs balance start -dusage=10 $ROOT' (host-cleanup.sh --btrfs-balance)."
    fi
  else
    echo "Could not parse unallocated/metadata from 'btrfs filesystem usage -b'. Rule of thumb: when"
    echo "'Device unallocated' is near 0 and Metadata use is above 85%, writes can ENOSPC before df shows 0."
  fi
  echo
  echo "Subvolumes (snapshots hold space that du never shows):"
  run_t "$CMD_TIMEOUT" btrfs subvolume list "$ROOT"
  echo
  echo "Snapshots only:"
  run_t "$CMD_TIMEOUT" btrfs subvolume list -s "$ROOT"
}

report_runners() {
  section "Self-hosted runners under $RUNNER_ROOT"
  if [ ! -d "$RUNNER_ROOT" ]; then
    echo "SKIPPED: $RUNNER_ROOT does not exist"
    return 0
  fi
  have jq || echo "NOTE: jq not installed; runner name/id/repo not shown"
  local dir name id url unit state count=0
  for dir in "$RUNNER_ROOT"/*/; do
    dir="${dir%/}"
    [ -d "$dir" ] && [ ! -L "$dir" ] || continue
    [ -f "$dir/.runner" ] || [ -f "$dir/run.sh" ] || continue
    count=$((count + 1))
    echo
    echo "--- $dir"
    echo "total: $(run_t "$DU_TIMEOUT" du -xsh "$dir" 2>/dev/null | awk '{ print $1 }')"
    [ -d "$dir/_work" ] && echo "_work: $(run_t "$DU_TIMEOUT" du -xsh "$dir/_work" 2>/dev/null | awk '{ print $1 }')"
    [ -d "$dir/_tool" ] && echo "_tool: $(run_t "$DU_TIMEOUT" du -xsh "$dir/_tool" 2>/dev/null | awk '{ print $1 }')"
    if [ -L "$dir/.runner" ] || { [ -e "$dir/.runner" ] && [ ! -f "$dir/.runner" ]; }; then
      echo "runner: SKIPPED reading .runner: it is a symlink or not a regular file"
    elif [ -f "$dir/.runner" ] && have jq; then
      name=$(runner_field "$dir/.runner" agentName)
      id=$(runner_field "$dir/.runner" agentId)
      url=$(runner_field "$dir/.runner" gitHubUrl)
      echo "runner: name=${name:-?} agentId=${id:-?} url=${url:-?}"
    elif [ ! -f "$dir/.runner" ]; then
      echo "runner: not configured (no .runner file)"
    fi
    unit=""
    if [ -L "$dir/.service" ] || { [ -e "$dir/.service" ] && [ ! -f "$dir/.service" ]; }; then
      echo "unit: SKIPPED reading .service: it is a symlink or not a regular file"
    elif regular_file "$dir/.service"; then
      unit=$(head -n 1 "$dir/.service" | tr -d '[:space:]')
      if [ -n "$unit" ] && { ! [[ $unit =~ $RE_UNIT ]] || [[ $unit == *..* ]]; }; then
        echo "unit: SKIPPED: unexpected unit name in .service"
        unit=""
      fi
    else
      echo "unit: none (.service file missing)"
    fi
    if [ -n "$unit" ]; then
      if have systemctl; then
        state=$(systemctl is-active -- "$unit" 2>/dev/null)
        systemctl is-failed --quiet -- "$unit" 2>/dev/null && state="failed"
        echo "unit: $unit ($state)"
      else
        echo "unit: $unit (systemctl missing)"
      fi
      [ -f "$SYSTEMD_DIR/$unit" ] || echo "unit file not in $SYSTEMD_DIR"
    fi
  done
  echo
  echo "runner folders found: $count"
  echo "A failed unit that is still registered shows as offline on GitHub: a dead runner (remove-runners.sh, with owner OK)."
}

report_docker() {
  section "Docker (root)"
  if ! have docker; then
    skip_missing docker
    return 0
  fi
  run_t "$CMD_TIMEOUT" docker system df
  echo
  echo "Volumes (docker system df -v, volume section):"
  run_t "$CMD_TIMEOUT" docker system df -v 2>/dev/null |
    awk '/^Local Volumes space usage/ { p = 1 } /^Build cache usage/ { p = 0 } p'
  echo
  echo "Dangling volumes (no container uses them). DO NOT delete without the owner's explicit OK:"
  echo "they can hold real data (local databases). Never 'docker volume prune' blind."
  local vol mp size
  run_t "$CMD_TIMEOUT" docker volume ls -q -f dangling=true 2>/dev/null | while IFS= read -r vol; do
    [ -n "$vol" ] || continue
    mp=$(docker volume inspect -f '{{ .Mountpoint }}' "$vol" 2>/dev/null)
    size="?"
    [ -n "$mp" ] && [ -d "$mp" ] && size=$(run_t "$DU_TIMEOUT" du -sh "$mp" 2>/dev/null | awk '{ print $1 }')
    echo "  $size  $vol"
  done
  echo
  echo "Containerd / docker storage:"
  local d
  for d in "$VAR_LIB/docker" "$VAR_LIB/containerd"; do
    [ -d "$d" ] && run_t "$DU_TIMEOUT" du -xsh "$d" 2>/dev/null
  done
}

report_packages() {
  section "Package cache"
  if [ -d "$PACMAN_CACHE" ]; then
    run_t "$DU_TIMEOUT" du -sh "$PACMAN_CACHE" 2>/dev/null
    if have paccache; then
      echo "paccache installed: host-cleanup.sh uses 'paccache -rk2' (keeps one older version for rollback)"
    else
      echo "paccache not installed: host-cleanup.sh uses 'pacman -Sc --noconfirm'"
    fi
  elif [ -d "$APT_CACHE" ]; then
    run_t "$DU_TIMEOUT" du -sh "$APT_CACHE" 2>/dev/null
  else
    echo "SKIPPED: no pacman or apt cache found"
  fi
}

report_tmp() {
  section "$TMP_DIR"
  run_t "$CMD_TIMEOUT" df -h "$TMP_DIR" 2>/dev/null
  echo "(when $TMP_DIR is tmpfs, everything in it uses RAM/swap)"
  echo "largest entries:"
  run_t "$DU_TIMEOUT" du -xsh "$TMP_DIR"/* "$TMP_DIR"/.[!.]* 2>/dev/null | sort -rh | head -n 15
  echo
  echo "flutter_tools.* dirs (age is time since last change):"
  local n=0 old=0 d now mt
  now=$(date +%s)
  for d in "$TMP_DIR"/flutter_tools.*; do
    [ -d "$d" ] && [ ! -L "$d" ] || continue
    n=$((n + 1))
    mt=$(stat -c %Y "$d" 2>/dev/null || echo "$now")
    [ $((now - mt)) -gt 21600 ] && old=$((old + 1))
  done
  echo "count: $n, older than 6h: $old"
  if [ "$n" -gt 0 ]; then
    echo "total size: $(run_t "$DU_TIMEOUT" du -csh "$TMP_DIR"/flutter_tools.* 2>/dev/null | tail -n 1 | awk '{ print $1 }')"
  fi
}

report_leaks() {
  section "Leaked processes: PPID 1, running longer than 1 day"
  echo "(systemd services also have PPID 1; look for test servers, node, dart, flutter_tester)"
  { ps -eo pid=,ppid=,etimes=,user:32=,rss=,args= 2>/dev/null || ps -eo pid=,ppid=,etimes=,user=,rss=,args=; } | awk '
    $2 == 1 && $3 > 86400 {
      cmd = $6 " " $7
      key = $4 "  " substr(cmd, 1, 100)
      n[key]++; rss[key] += $5
      if ($3 > old[key]) old[key] = $3
    }
    END { for (k in n) printf "%5d procs  %8.1f MiB RSS  oldest %4.1f days  %s\n", n[k], rss[k]/1024, old[k]/86400, k }' |
    sort -rn | head -n 30
  echo
  echo "Swap per user (VmSwap):"
  local status
  for status in "$PROC_DIR"/[0-9]*/status; do
    [ -r "$status" ] && awk '/^Uid:/ { u = $2 } /^VmSwap:/ { s = $2 } END { if (s > 0) print u, s }' "$status" 2>/dev/null
  done | awk '{ s[$1] += $2 } END { for (u in s) printf "%10.1f MiB  uid %s\n", s[u]/1024, u }' | sort -rn
}

report_lsof() {
  section "Deleted-but-open files (lsof +L1)"
  if ! have lsof; then
    skip_missing lsof
    return 0
  fi
  local raw memfd
  raw=$(run_t "$CMD_TIMEOUT" lsof -nP +L1 2>/dev/null)
  memfd=$(printf '%s\n' "$raw" | grep -c 'memfd:' || true)
  echo "Skipped $memfd memfd entries (e.g. /memfd:doublemapper (deleted) from the .NET Runner.Listener):"
  echo "those are virtual memory mappings, not disk, even when lsof shows terabytes."
  echo "Top real deleted files by size (SIZE/OFF in bytes):"
  # NAME is field 10 to the end (a path may contain spaces), minus " (deleted)".
  printf '%s\n' "$raw" | awk 'NR > 1 && $0 !~ /memfd:/ {
      name = $10
      for (i = 11; i <= NF; i++) name = name " " $i
      sub(/ \(deleted\)$/, "", name)
      print $7, $1, $2, $3, name
    }' | sort -rn | head -n 20
}

main() {
  echo "host-report on $(hostname 2>/dev/null || echo unknown) at $(date -u +%Y-%m-%dT%H:%M:%SZ), euid $RUN_EUID"
  echo "READ-ONLY: this script changes nothing."
  if [ "$RUN_EUID" != "0" ]; then
    echo
    echo "WARNING: not running as root. du and /proc skip what this user cannot read, so every"
    echo "WARNING: number below UNDERCOUNTS. Rerun with: sudo bash $0 --out $OUT"
  fi

  section "CPU and load"
  echo "cores: $(nproc 2>/dev/null || echo '?')"
  uptime

  section "Disk (df -h)"
  run_t "$CMD_TIMEOUT" df -h

  section "Memory and swap"
  free -h
  have swapon && swapon --show 2>/dev/null

  report_btrfs

  section "du -x --max-depth=2 $ROOT (largest 40; one filesystem)"
  run_t "$DU_TIMEOUT" du -x -h --max-depth=2 "$ROOT" 2>/dev/null | sort -rh | head -n 40

  report_runners

  section "$VAR_LIB (largest 15)"
  run_t "$DU_TIMEOUT" du -x -h --max-depth=1 "$VAR_LIB" 2>/dev/null | sort -rh | head -n 15

  report_docker

  section "systemd journal"
  if have journalctl; then
    journalctl --disk-usage
  else
    skip_missing journalctl
  fi

  report_packages
  report_tmp
  report_leaks
  report_lsof

  echo
  echo "Report saved to $OUT"
}

main 3>&- 2>&1 | tee_out
exec 3>&-
exit 0
