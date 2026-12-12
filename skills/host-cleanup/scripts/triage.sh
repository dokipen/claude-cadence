#!/usr/bin/env bash
# triage.sh: first look at a slow Linux agentd / self-hosted runner host.
# Read-only and needs no sudo, so the agent can run it itself.
#
#   triage.sh [--runner-root DIR] [--du-timeout SECS] [--cmd-timeout SECS]
#
# It prints load, memory, disk, the top CPU/memory processes, memory per
# user, the top swap users (VmSwap) and orphaned processes (PPID 1) older
# than a day, grouped by runner folder. As a normal user it cannot read other
# users' files or /proc entries, so every size it shows is a LOWER BOUND:
# for real numbers the owner runs host-report.sh with sudo.
#
# Test-only environment overrides, honoured ONLY when HOST_CLEANUP_TEST=1 is
# set (and never when really running as root); otherwise any HOST_CLEANUP_*
# variable makes the script refuse (exit 2), as in the sudo scripts:
#   HOST_CLEANUP_TMP_DIR   directory sized as /tmp            (default /tmp)
#   HOST_CLEANUP_PROC_DIR  procfs root read for VmSwap        (default /proc)
#   HOST_CLEANUP_UNAME     OS name used instead of `uname -s` (default: uname -s)
#
# Exit status: 0 always on success (also on non-Linux, with a note), 2 usage.

set -uo pipefail

PROG=triage.sh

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
      echo "$PROG: refusing: HOST_CLEANUP_TEST=1 is for the test suite and is never honoured as root" >&2
      exit 2
    fi
    HC_TEST=1
  elif [ -n "$set" ]; then
    echo "$PROG: refusing: test-only override(s) set:$set. They are honoured only by the test suite; unset them." >&2
    exit 2
  fi
}
hc_env_gate
ov() { # ov NAME DEFAULT: the override's value in test mode, else DEFAULT
  if [ "$HC_TEST" = 1 ] && [ -n "${!1:-}" ]; then printf '%s' "${!1}"; else printf '%s' "$2"; fi
}

RUNNER_ROOT=/home/github-runner
DU_TIMEOUT=60
CMD_TIMEOUT=20
TMP_DIR=$(ov HOST_CLEANUP_TMP_DIR /tmp)
PROC_DIR=$(ov HOST_CLEANUP_PROC_DIR /proc)
OS_NAME=$(ov HOST_CLEANUP_UNAME "$(uname -s)")

usage() {
  cat <<'EOF'
Usage: triage.sh [--runner-root DIR] [--du-timeout SECS] [--cmd-timeout SECS]

Read-only, no sudo. Prints a first look at load, memory, disk, swap users and
leaked (PPID 1, older than a day) processes. Numbers undercount as non-root.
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
    --runner-root)
      [ $# -ge 2 ] || { usage >&2; exit 2; }
      RUNNER_ROOT="$2"; shift 2 ;;
    --du-timeout)
      if [ $# -lt 2 ] || ! is_uint "$2"; then usage >&2; exit 2; fi
      DU_TIMEOUT="$2"; shift 2 ;;
    --cmd-timeout)
      if [ $# -lt 2 ] || ! is_uint "$2"; then usage >&2; exit 2; fi
      CMD_TIMEOUT="$2"; shift 2 ;;
    -h | --help) usage; exit 0 ;;
    *) echo "triage.sh: unknown argument: $1" >&2; usage >&2; exit 2 ;;
  esac
done

if [ "$OS_NAME" != "Linux" ]; then
  echo "triage.sh: this host is $OS_NAME; the host-cleanup scripts target Linux agentd/runner hosts. Nothing to do."
  exit 0
fi

have() { command -v "$1" >/dev/null 2>&1; }

section() {
  printf '\n===== %s =====\n' "$1"
}

# run_t SECS CMD...: run CMD under timeout when available.
run_t() {
  local secs="$1"
  shift
  if have timeout; then
    timeout "$secs" "$@"
    local rc=$?
    # stderr: stdout is often piped into sort/head
    [ "$rc" -eq 124 ] && echo "(timed out after ${secs}s; partial output)" >&2
    return "$rc"
  fi
  "$@"
}

echo "host-cleanup triage on $(hostname 2>/dev/null || echo unknown) at $(date -u +%Y-%m-%dT%H:%M:%SZ) as $(id -un 2>/dev/null || echo "uid $(id -u)")"

section "CPU and load"
echo "cores: $(nproc 2>/dev/null || echo '?')"
uptime

section "Memory and swap (free -h)"
free -h

section "Disk (df -h)"
run_t "$CMD_TIMEOUT" df -h -x tmpfs -x devtmpfs -x squashfs -x overlay 2>/dev/null || run_t "$CMD_TIMEOUT" df -h
echo
echo "tmpfs mounts (these use RAM):"
run_t "$CMD_TIMEOUT" df -h -t tmpfs 2>/dev/null

section "Top 10 processes by CPU"
ps -eo pid,ppid,user:32,pcpu,pmem,etime,comm --sort=-pcpu | head -n 11

section "Top 10 processes by memory (RSS)"
ps -eo pid,ppid,user:32,rss,pmem,etime,comm --sort=-rss | head -n 11

section "Resident memory by user (sum of RSS)"
{ ps -eo user:32=,rss= 2>/dev/null || ps -eo user=,rss=; } | awk '{ m[$1] += $2; n[$1]++ } END { for (u in m) printf "%10.1f MiB  %5d procs  %s\n", m[u]/1024, n[u], u }' | sort -rn | head -n 15

section "Top 15 swap users (VmSwap; unreadable /proc entries are skipped)"
for status in "$PROC_DIR"/[0-9]*/status; do
  [ -r "$status" ] || continue
  awk -v f="$status" '
    /^Name:/   { name = $2 }
    /^PPid:/   { ppid = $2 }
    /^Uid:/    { uid = $2 }
    /^VmSwap:/ { swap = $2 }
    END {
      if (swap > 0) {
        pid = f; sub(/\/status$/, "", pid); sub(/.*\//, "", pid)
        printf "%10d kB  pid %-8s ppid %-8s uid %-6s %s\n", swap, pid, ppid, uid, name
      }
    }' "$status" 2>/dev/null
done | sort -rn | head -n 15

section "Leaked processes: PPID 1, running longer than 1 day"
echo "(grouped by runner folder under $RUNNER_ROOT when the command line names one)"
{ ps -eo pid=,ppid=,etimes=,user:32=,args= 2>/dev/null || ps -eo pid=,ppid=,etimes=,user=,args=; } | awk -v root="$RUNNER_ROOT" '
  $2 == 1 && $3 > 86400 {
    args = ""
    for (i = 5; i <= NF; i++) args = args (i > 5 ? " " : "") $i
    key = "(not under runner root)"
    idx = index(args, root "/")
    if (idx > 0) {
      rest = substr(args, idx + length(root) + 1)
      split(rest, parts, "/")
      key = root "/" parts[1]
    }
    n[key]++
    if (!(key in oldest) || $3 > oldest[key]) oldest[key] = $3
    if (!(key in sample)) sample[key] = $4 ": " substr(args, 1, 120)
  }
  END {
    for (k in n) printf "%5d procs  oldest %5.1f days  %s\n         e.g. %s\n", n[k], oldest[k]/86400, k, sample[k]
  }' | sort -rn
echo "Init/system daemons (systemd services) also have PPID 1; look for test servers, node, dart, flutter_tester and similar."

section "$TMP_DIR (readable entries only)"
run_t "$DU_TIMEOUT" du -xsh "$TMP_DIR" 2>/dev/null
echo "largest readable entries:"
run_t "$DU_TIMEOUT" du -xsh "$TMP_DIR"/* "$TMP_DIR"/.[!.]* 2>/dev/null | sort -rh | head -n 10
flutter_count=$(find "$TMP_DIR" -maxdepth 1 -name 'flutter_tools.*' -type d 2>/dev/null | wc -l | tr -d ' ')
echo "flutter_tools.* dirs: $flutter_count"

section "Runner root ($RUNNER_ROOT)"
if [ -d "$RUNNER_ROOT" ]; then
  if [ -r "$RUNNER_ROOT" ] && [ -x "$RUNNER_ROOT" ]; then
    echo "runner folders: $(find "$RUNNER_ROOT" -mindepth 1 -maxdepth 1 -type d 2>/dev/null | wc -l | tr -d ' ')"
  else
    echo "not readable as $(id -un 2>/dev/null): sizes need host-report.sh under sudo"
  fi
else
  echo "no such directory"
fi

section "READ THIS"
cat <<'EOF'
As a non-root user, du skips what it cannot read and /proc hides other users'
VmSwap, so the sizes above UNDERCOUNT (runner folders once looked 2.5G each
while the real total was 300G). For real numbers, ask the owner to run the
read-only report with sudo (see the host-cleanup skill):

  ! sudo bash <skill dir>/scripts/host-report.sh --out <scratchpad>/host-report.txt
EOF
exit 0
