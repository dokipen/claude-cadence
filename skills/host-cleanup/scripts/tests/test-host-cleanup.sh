#!/usr/bin/env bash
# Tests for the host-cleanup skill scripts (triage.sh, host-report.sh,
# host-cleanup.sh, remove-runners.sh).
#
# Isolation. Every script runs with PATH = "$BIN:<optional stub dirs>:$CORE":
#   $BIN   stubs for every tool that could change the host or differs between
#          GNU and BSD (docker, journalctl, systemctl, pkill, pgrep, swapon,
#          swapoff, btrfs, findmnt, lsof, timeout, rm, ps, free). They log each
#          call to $CALLS; the rm stub deletes only paths under the mktemp root.
#   $CORE  symlinks to a fixed list of real core utilities (awk, sed, grep,
#          find, du, ...). Nothing else on the host is reachable, so a real
#          pacman, paccache, apt-get, sudo, systemctl or pkill can never run.
#          pacman/paccache/apt-get stubs live in their own dirs that a case
#          adds to PATH explicitly; leaving a dir out makes the tool absent.
# The test shell's own PATH is never given to the scripts. No test runs sudo or
# signals a process. Run from any directory:
#   bash skills/host-cleanup/scripts/tests/test-host-cleanup.sh

set -uo pipefail

PASS=0
FAIL=0
ok()   { echo "PASS: $1"; PASS=$((PASS + 1)); }
fail() { echo "FAIL: $1"; FAIL=$((FAIL + 1)); }

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPTS="$SCRIPT_DIR/.."
TRIAGE="$SCRIPTS/triage.sh"
REPORT="$SCRIPTS/host-report.sh"
CLEAN="$SCRIPTS/host-cleanup.sh"
RMRUN="$SCRIPTS/remove-runners.sh"
SELF="$SCRIPT_DIR/$(basename "${BASH_SOURCE[0]}")"

# pwd -P: on macOS mktemp -d sits under the symlinked /var.
ROOT="$(cd "$(mktemp -d)" && pwd -P)"
export REAL_RM
REAL_RM="$(command -v rm)"
trap 'exec 7>&-; "$REAL_RM" -rf "$ROOT"' EXIT
BIN="$ROOT/bin"
CORE="$ROOT/core"
PMBIN="$ROOT/bin-pacman"
PCBIN="$ROOT/bin-paccache"
APTBIN="$ROOT/bin-apt"
GHBIN="$ROOT/bin-gh"
CHBIN="$ROOT/bin-chown"
mkdir -p "$BIN" "$CORE" "$PMBIN" "$PCBIN" "$APTBIN" "$GHBIN" "$CHBIN"
export CHLOG="$ROOT/chownlog"
: > "$CHLOG"
export CALLS="$ROOT/calls"
export GHLOG="$ROOT/ghlog"
ALLCALLS="$ROOT/allcalls"
OUTF="$ROOT/out.txt"
: > "$CALLS"
: > "$ALLCALLS"
: > "$GHLOG"
RUN_LIMIT=60

unset SUDO_UID SUDO_GID SUDO_USER
export HOST_CLEANUP_TEST=1

# Real core utilities the scripts (and the stubs) need, found once, linked.
# In CI (CI set) a missing one is a failure, not a quiet skip.
for t in bash env awk sed grep find du df head tail tr cut sort uniq date id chown \
  touch cat mkdir ls ln stat uname hostname dirname basename wc sleep jq nproc uptime tee; do
  p="$(command -v "$t" 2>/dev/null || true)"
  case "$p" in
    /*) ln -s "$p" "$CORE/$t" ;;
    *)
      if [ -n "${CI:-}" ]; then
        fail "core tool '$t' not found (CI is set: install it)"
      else
        echo "WARNING: core tool '$t' not found; cases that need it will fail or be skipped"
      fi ;;
  esac
done

# ---------------------------------------------------------------- stubs
stub() { # stub DIR NAME  (body on stdin)
  { echo '#!/usr/bin/env bash'; cat; } > "$1/$2"
  chmod +x "$1/$2"
}

stub "$BIN" docker <<'STUB'
echo "docker $*" >> "$CALLS"
case "${1:-} ${2:-}" in
  "volume prune" | "system prune") echo "stub docker: FORBIDDEN $*" >&2; exit 99 ;;
  "system df")
    if [ "${3:-}" = -v ]; then
      printf 'Images space usage:\n\nBuild cache usage: 0B\n'
      printf 'Local Volumes space usage:\n\nVOLUME NAME   LINKS   SIZE\nvol1   0   1MB\n\n'
      printf 'Build cache usage: 0B\n'
    else
      echo "docker df stub"
    fi ;;
  "volume ls") [ -f "$FIX/dangling" ] && cat "$FIX/dangling" ;;
  "volume inspect") echo "$(dirname "$FIX")/vols/${!#}" ;;
esac
exit 0
STUB

stub "$PMBIN" pacman <<'STUB'
echo "pacman $*" >> "$CALLS"
exit 0
STUB
stub "$PCBIN" paccache <<'STUB'
echo "paccache $*" >> "$CALLS"
exit 0
STUB
stub "$APTBIN" apt-get <<'STUB'
echo "apt-get $*" >> "$CALLS"
exit 0
STUB

# gh: records argv, one "[arg]" line per argument, "--" ends a call.
# chown: only in PATH for the --out race cases; logs to $CHLOG, changes nothing.
stub "$CHBIN" chown <<'STUB'
echo "chown $*" >> "$CHLOG"
exit 0
STUB

stub "$GHBIN" gh <<'STUB'
for a in "$@"; do printf '[%s]\n' "$a" >> "$GHLOG"; done
echo "--" >> "$GHLOG"
exit 0
STUB

stub "$BIN" journalctl <<'STUB'
echo "journalctl $*" >> "$CALLS"
echo "Archived and active journals take up 1.0G in the file system."
exit 0
STUB

stub "$BIN" systemctl <<'STUB'
echo "systemctl $*" >> "$CALLS"
case "${1:-}" in
  is-active) echo active; exit 0 ;;
  is-failed) exit 1 ;;
  stop) [ -f "$FIX/stop_rc" ] && exit "$(cat "$FIX/stop_rc")" ;;
  disable) [ -f "$FIX/disable_rc" ] && exit "$(cat "$FIX/disable_rc")" ;;
esac
exit 0
STUB

stub "$BIN" pgrep <<'STUB'
echo "pgrep $*" >> "$CALLS"
case " $* " in
  *" --help "*)
    if [ -f "$FIX/pgrep_nohelp" ]; then echo "usage: pgrep [options] pattern"
    elif [ -f "$FIX/pgrep_noa" ]; then echo "usage: pgrep -O, --older <secs>"
    else printf 'usage: pgrep -O, --older <secs>\n -a, --list-full\n'; fi
    exit 0 ;;
  *" -c "*) if [ -f "$FIX/pgrep_count" ]; then cat "$FIX/pgrep_count"; else echo 0; fi; exit 0 ;;
  # -a lists "PID cmdline" lines from $FIX/pgrep_list; $FIX/pgrep_a_rc forces an exit
  *" -a "*)
    [ -f "$FIX/pgrep_a_rc" ] && exit "$(cat "$FIX/pgrep_a_rc")"
    if [ -s "$FIX/pgrep_list" ]; then cat "$FIX/pgrep_list"; exit 0; fi
    exit 1 ;;
esac
exit 1
STUB

stub "$BIN" pkill <<'STUB'
echo "pkill $*" >> "$CALLS"
if [ -f "$FIX/pkill_rc" ]; then exit "$(cat "$FIX/pkill_rc")"; fi
exit 0
STUB

# swap state lives in $FIX/swaps_cur ("NAME [PRIO]" lines): swapoff -a empties
# it, swapon -a restores $FIX/swapon_a_restores (if present), swapon [-p P] --
# DEV re-adds DEV only when $FIX/swapon_dev_ok exists, swapon --show prints the
# current state.
stub "$BIN" swapoff <<'STUB'
echo "swapoff $*" >> "$CALLS"
[ -f "$FIX/swaps_cur" ] && : > "$FIX/swaps_cur"
exit 0
STUB
stub "$BIN" swapon <<'STUB'
echo "swapon $*" >> "$CALLS"
case "$1" in
  -a) [ -f "$FIX/swapon_a_restores" ] && cat "$FIX/swapon_a_restores" > "$FIX/swaps_cur" ;;
  --) [ -f "$FIX/swapon_dev_ok" ] && echo "$2" >> "$FIX/swaps_cur" ;;
  -p) [ -f "$FIX/swapon_dev_ok" ] && echo "$4 $2" >> "$FIX/swaps_cur" ;;
  --show*) [ -f "$FIX/swaps_cur" ] && cat "$FIX/swaps_cur" ;;
esac
exit 0
STUB

stub "$BIN" btrfs <<'STUB'
echo "btrfs $*" >> "$CALLS"
case "${1:-} ${2:-}" in
  "filesystem usage") [ -f "$FIX/btrfs_usage" ] && cat "$FIX/btrfs_usage" ;;
  "subvolume list") echo "ID 256 gen 1 top level 5 path @" ;;
esac
exit 0
STUB

stub "$BIN" findmnt <<'STUB'
if [ -f "$FIX/fstype" ]; then cat "$FIX/fstype"; else echo ext4; fi
STUB

# lsof +D DIR (open-file check in host-cleanup) answers from $FIX/lsof_D and
# exits like real lsof: 0 when it printed a pid, else 1 (or $FIX/lsof_D_rc).
# Any other call (host-report's lsof +L1) answers from $FIX/lsof.
stub "$BIN" lsof <<'STUB'
echo "lsof $*" >> "$CALLS"
case " $* " in
  *" +D "*)
    [ -f "$FIX/lsof_D" ] && cat "$FIX/lsof_D"
    [ -f "$FIX/lsof_D_rc" ] && exit "$(cat "$FIX/lsof_D_rc")"
    [ -s "$FIX/lsof_D" ] && exit 0
    exit 1 ;;
  *) [ -f "$FIX/lsof" ] && cat "$FIX/lsof" ;;
esac
exit 0
STUB

stub "$BIN" timeout <<'STUB'
shift
exec "$@"
STUB

stub "$BIN" free <<'STUB'
echo "free stub: total used free"
STUB

stub "$BIN" ps <<'STUB'
case "$*" in
  "-eo args=") [ -f "$FIX/ps_args" ] && cat "$FIX/ps_args" ;;
  *etimes=*) [ -f "$FIX/ps_etimes" ] && cat "$FIX/ps_etimes" ;;
esac
exit 0
STUB

# rm: log, drop the GNU-only flag, and refuse anything outside the test root.
stub "$BIN" rm <<'STUB'
echo "rm $*" >> "$CALLS"
args=()
for a in "$@"; do
  case "$a" in
    --one-file-system) ;;
    *) args+=("$a") ;;
  esac
done
for a in "${args[@]}"; do
  case "$a" in
    -*) ;;
    "$TEST_ROOT"/*) ;;
    *) echo "stub rm: refusing path outside the test root: $a" >&2; exit 99 ;;
  esac
done
exec "$REAL_RM" "${args[@]}"
STUB
export TEST_ROOT="$ROOT"

mkfifo "$ROOT/fifo"
exec 7<>"$ROOT/fifo"

# ---------------------------------------------------------------- helpers
RC=0
OUTN=0
LASTOUT=""
RUNPATH="$BIN:$PMBIN:$CORE"
# run CMD...: run with PATH=$RUNPATH (never the test shell's PATH), stdout and
# stderr in $OUTF, stdin from /dev/null (or an open pipe that never delivers
# data when BLOCK_STDIN is set), a watchdog that kills a hung script, and
# calls appended to $ALLCALLS. The argument @OUT@ becomes a fresh --out path
# (a reused --out file is refused by the scripts) kept in $LASTOUT.
run() {
  local pid a args=()
  : > "$CALLS"
  for a in "$@"; do
    case "$a" in
      @OUT@) OUTN=$((OUTN + 1)); LASTOUT="$CASE/o$OUTN.txt"; args+=("$LASTOUT") ;;
      *) args+=("$a") ;;
    esac
  done
  if [ -n "${BLOCK_STDIN:-}" ]; then
    PATH="$RUNPATH" "${args[@]}" <&7 >"$OUTF" 2>&1 &
  else
    PATH="$RUNPATH" "${args[@]}" </dev/null >"$OUTF" 2>&1 &
  fi
  pid=$!
  (
    n=0
    while [ "$n" -lt "$RUN_LIMIT" ]; do
      sleep 1
      n=$((n + 1))
      kill -0 "$pid" 2>/dev/null || exit 0
    done
    kill "$pid" 2>/dev/null
  ) >/dev/null 2>&1 &
  wait "$pid" 2>/dev/null
  RC=$?
  cat "$CALLS" >> "$ALLCALLS"
}

N=0
newcase() {
  N=$((N + 1))
  CASE="$ROOT/case$N"
  mkdir -p "$CASE/tmp" "$CASE/root" "$CASE/fix" "$CASE/cwd" "$CASE/pacman" \
    "$CASE/apt" "$CASE/sd" "$CASE/proc" "$CASE/rr" "$CASE/vols" "$CASE/varlib"
  export FIX="$CASE/fix"
  export HOST_CLEANUP_TEST=1
  export HOST_CLEANUP_ROOT="$CASE/root"
  export HOST_CLEANUP_TMP_DIR="$CASE/tmp"
  export HOST_CLEANUP_MEMINFO="$CASE/meminfo"
  export HOST_CLEANUP_PACMAN_CACHE="$CASE/pacman"
  export HOST_CLEANUP_APT_CACHE="$CASE/apt"
  export HOST_CLEANUP_SYSTEMD_DIR="$CASE/sd"
  export HOST_CLEANUP_PROC_DIR="$CASE/proc"
  export HOST_CLEANUP_VAR_LIB="$CASE/varlib"
  export HOST_CLEANUP_EUID=1000
  export HOST_CLEANUP_KILL_WAIT=0
  unset HOST_CLEANUP_UNAME
  RUNPATH="$BIN:$PMBIN:$CORE"
  : > "$CALLS"
  cd "$CASE/cwd" || exit 1
}

out_has()   { if grep -qF -- "$1" "$OUTF"; then ok "$2"; else fail "$2 (output lacks: $1)"; fi; }
out_lacks() { if grep -qF -- "$1" "$OUTF"; then fail "$2 (output has: $1)"; else ok "$2"; fi; }
out_re()    { if grep -qE -- "$1" "$OUTF"; then ok "$2"; else fail "$2 (output lacks regex: $1)"; fi; }
calls_has()   { if grep -qF -- "$1" "$CALLS"; then ok "$2"; else fail "$2 (calls lack: $1)"; fi; }
calls_lacks() { if grep -qF -- "$1" "$CALLS"; then fail "$2 (calls have: $1)"; else ok "$2"; fi; }
no_calls()  { if [ -s "$CALLS" ]; then fail "$1 (a tool was called: $(head -n 1 "$CALLS"))"; else ok "$1"; fi; }
rc_is() { if [ "$RC" -eq "$1" ]; then ok "$2"; else fail "$2 (exit $RC, wanted $1)"; fi; }
exists() { if [ -e "$1" ] || [ -L "$1" ]; then ok "$2"; else fail "$2 (missing: $1)"; fi; }
gone()   { if [ -e "$1" ] || [ -L "$1" ]; then fail "$2 (still there: $1)"; else ok "$2"; fi; }
file_is() { # file_is FILE CONTENT MSG
  if [ "$(cat "$1" 2>/dev/null)" = "$2" ]; then ok "$3"; else fail "$3 ($1 changed)"; fi
}

DESTR='^(docker .*prune|pacman -Sc|paccache -r|apt-get clean|journalctl --vacuum|pkill |swapoff|swapon -a|btrfs balance|rm |systemctl (stop|disable|daemon-reload))'
no_destructive() {
  if grep -Eq "$DESTR" "$CALLS"; then
    fail "$1 (destructive call: $(grep -E "$DESTR" "$CALLS" | head -n 1))"
  else
    ok "$1"
  fi
}

OLD=202001010000
mk_flutter() {
  mkdir -p "$HOST_CLEANUP_TMP_DIR/flutter_tools.old" "$HOST_CLEANUP_TMP_DIR/flutter_tools.new" \
    "$HOST_CLEANUP_TMP_DIR/other.old" "$CASE/keep/target"
  : > "$HOST_CLEANUP_TMP_DIR/flutter_tools.old/f"
  : > "$HOST_CLEANUP_TMP_DIR/other.old/f"
  : > "$CASE/keep/target/f"
  : > "$HOST_CLEANUP_TMP_DIR/flutter_tools.file"
  ln -s "$CASE/keep/target" "$HOST_CLEANUP_TMP_DIR/flutter_tools.link"
  # age the files inside too: a dir with anything newer than the age is kept
  touch -t "$OLD" "$HOST_CLEANUP_TMP_DIR/flutter_tools.old/f" "$HOST_CLEANUP_TMP_DIR/other.old/f"
  touch -t "$OLD" "$HOST_CLEANUP_TMP_DIR/flutter_tools.old" "$HOST_CLEANUP_TMP_DIR/other.old" \
    "$CASE/keep/target" "$HOST_CLEANUP_TMP_DIR/flutter_tools.file"
}

mem() { # mem AVAIL SWAPFREE [MEMTOTAL] [SWAPTOTAL]
  printf 'MemTotal: %s kB\nMemAvailable: %s kB\nSwapTotal: %s kB\nSwapFree: %s kB\n' \
    "${3:-8000000}" "$1" "${4:-2000000}" "$2" > "$HOST_CLEANUP_MEMINFO"
}
swapfix() { # one active zram device that swapon -a restores
  echo /dev/zram0 > "$FIX/swaps_cur"
  echo /dev/zram0 > "$FIX/swapon_a_restores"
}

UNIT=actions.runner.acme-app.r1.service
mk_runner() { # mk_runner DIR ID NAME [UNIT]   (acme/app repo runner)
  mkdir -p "$1/bin"
  printf '\xef\xbb\xbf{"agentId":%s,"agentName":"%s","gitHubUrl":"https://github.com/acme/app"}\n' "$2" "$3" > "$1/.runner"
  if [ -n "${4:-}" ]; then
    echo "$4" > "$1/.service"
    mk_unitfile "$4" "$1"
  fi
}
mk_unitfile() { # mk_unitfile UNIT DIR: a unit file in the systemd dir that runs DIR
  printf '[Service]\nExecStart=%s/runsvc.sh\nWorkingDirectory=%s\n' "$2" "$2" > "$HOST_CLEANUP_SYSTEMD_DIR/$1"
}
mk_runner_json() { # mk_runner_json DIR JSON   (raw .runner content)
  mkdir -p "$1/bin"
  printf '%s\n' "$2" > "$1/.runner"
}

# run_s KIND OUTPATH: run one of the three --out writing scripts on a case that
# has a runner at $CASE/rr/r1 (needed by KIND=rmrun).
run_s() {
  case "$1" in
    clean) run bash "$CLEAN" --out "$2" ;;
    report) run bash "$REPORT" --out "$2" --runner-root "$CASE/none" ;;
    rmrun) run bash "$RMRUN" --out "$2" --runner-root "$CASE/rr" "$CASE/rr/r1" ;;
  esac
}

# =================================================================
echo "=== isolation: no real package manager is reachable ==="
for t in pacman paccache apt-get apt dpkg yum dnf sudo systemctl pkill; do
  if (PATH="$CORE" command -v "$t" >/dev/null 2>&1); then
    fail "isolation: '$t' reachable with PATH=core"
  else
    ok "isolation: '$t' not reachable with PATH=core"
  fi
done
if (PATH="$BIN:$CORE"; command -v pacman >/dev/null 2>&1 || command -v paccache >/dev/null 2>&1 || command -v apt-get >/dev/null 2>&1); then
  fail "isolation: default run PATH reaches a package manager"
else
  ok "isolation: default run PATH (stubs + core) reaches no package manager"
fi
if (PATH="$BIN:$CORE"; command -v bash >/dev/null 2>&1 && command -v awk >/dev/null 2>&1 && command -v jq >/dev/null 2>&1); then
  ok "isolation: core utilities (bash awk jq) are linked"
elif [ -n "${CI:-}" ]; then
  fail "isolation: jq (or bash/awk) missing in CI; remove-runners tests would be skipped"
else
  echo "NOTE: jq missing; remove-runners tests will be skipped"
fi

# =================================================================
echo "=== env gate: overrides refused without HOST_CLEANUP_TEST=1 ==="
newcase
mk_flutter
for kind in clean report rmrun triage; do
  case "$kind" in
    clean) S="$CLEAN"; ARGS=(--apply --out "$CASE/g-$kind.txt") ;;
    report) S="$REPORT"; ARGS=(--out "$CASE/g-$kind.txt" --runner-root "$CASE/none") ;;
    rmrun) S="$RMRUN"; ARGS=(--apply --out "$CASE/g-$kind.txt" --runner-root "$CASE/rr" "$CASE/rr/r1") ;;
    triage) S="$TRIAGE"; ARGS=(--runner-root "$CASE/rr") ;;
  esac
  # all overrides from newcase set, HOST_CLEANUP_TEST unset
  run env -u HOST_CLEANUP_TEST bash "$S" "${ARGS[@]}"
  rc_is 2 "$kind: overrides without HOST_CLEANUP_TEST are refused (exit 2)"
  out_has "refusing" "$kind: gate explains the refusal"
  no_calls "$kind: refused run called no tool"
  gone "$CASE/g-$kind.txt" "$kind: refused run created no output file"
  # HOST_CLEANUP_TEST not exactly 1
  run env HOST_CLEANUP_TEST=true bash "$S" "${ARGS[@]}"
  rc_is 2 "$kind: HOST_CLEANUP_TEST=true is not 1: refused"
  # a single override in an otherwise clean environment
  case "$kind" in
    triage) run env -i PATH="$RUNPATH" HOST_CLEANUP_UNAME=Darwin bash "$S" ;;
    *) run env -i PATH="$RUNPATH" HOST_CLEANUP_EUID=0 bash "$S" "${ARGS[@]}" ;;
  esac
  rc_is 2 "$kind: one lone override (clean env) is refused"
  no_calls "$kind: lone-override refusal called no tool"
  out_has "refusing" "$kind: lone-override refusal explained"
done
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.old" "env gate: nothing was deleted"
if grep -Eq "$DESTR" "$ALLCALLS"; then fail "env gate: a destructive call happened"; else ok "env gate: no destructive call in any refused run"; fi

# =================================================================
echo "=== host-cleanup.sh: dry run ==="
newcase
mk_flutter
mem 5000000 1500000
echo 3 > "$FIX/pgrep_count"
echo btrfs > "$FIX/fstype"
swapfix
run bash "$CLEAN" --out @OUT@ --kill-pattern foo/bar-server --swap-reset --btrfs-balance
rc_is 0 "dry run exits 0"
out_has "MODE: DRY RUN" "dry run announces itself"
no_destructive "dry run calls no destructive command"
calls_lacks "docker image prune" "dry run: no docker image prune call"
calls_lacks "docker builder prune" "dry run: no docker builder prune call"
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.old" "dry run deletes nothing in tmp"
out_has "would run: docker image prune -a -f" "dry run prints the docker plan"
out_has "flutter_tools.old" "dry run lists the stale dir it would remove"
out_has "would run: swapoff -a" "dry run prints the swap plan"
out_has "would run: pkill -TERM" "dry run prints the kill plan"
out_has "would run: btrfs balance start" "dry run prints the balance plan"
out_has "(dry run: nothing was changed)" "dry run says nothing changed"

echo "=== host-cleanup.sh: --apply gating ==="
newcase
mk_flutter
run bash "$CLEAN" --apply --out @OUT@
rc_is 2 "--apply without root exits 2"
no_destructive "--apply without root does nothing"
no_calls "--apply without root calls no tool at all"
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.old" "--apply without root deletes nothing"
out_has "needs root" "--apply without root explains why"
gone "$LASTOUT" "--apply without root writes no output file"

echo "=== host-cleanup.sh: --apply as root ==="
newcase
mk_flutter
export HOST_CLEANUP_EUID=0
run bash "$CLEAN" --apply --out @OUT@
rc_is 0 "--apply as root exits 0"
out_has "MODE: APPLY" "apply announces itself"
calls_has "docker image prune -a -f" "apply runs docker image prune -a -f"
calls_has "docker builder prune -a -f" "apply runs docker builder prune -a -f"
calls_has "pacman -Sc --noconfirm" "apply without paccache runs pacman -Sc --noconfirm"
calls_has "journalctl --vacuum-size=500M" "apply vacuums the journal to the default size"
calls_lacks "swapoff" "apply without --swap-reset does not touch swap"
calls_lacks "btrfs balance" "apply without --btrfs-balance does not balance"
calls_lacks "pkill" "apply without --kill-pattern kills nothing"
out_has "no --kill-pattern given" "no pattern: kill step explains itself"
out_re '^docker +OK' "summary: docker OK"
out_re '^swap-reset +SKIPPED' "summary: swap-reset SKIPPED"

echo "=== host-cleanup.sh: flutter_tools age filter ==="
calls_has "rm -rf --one-file-system -- $HOST_CLEANUP_TMP_DIR/flutter_tools.old" "removes the stale flutter_tools dir"
gone "$HOST_CLEANUP_TMP_DIR/flutter_tools.old" "stale flutter_tools dir is gone"
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.new" "fresh flutter_tools dir is kept"
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.link" "symlink named flutter_tools.* is kept"
exists "$CASE/keep/target/f" "symlink target is untouched"
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.file" "plain file named flutter_tools.* is kept"
exists "$HOST_CLEANUP_TMP_DIR/other.old" "old dir with a non-matching name is kept"
calls_lacks "flutter_tools.new" "no rm call names the fresh dir"
calls_lacks "other.old" "no rm call names the non-matching dir"

newcase
export HOST_CLEANUP_EUID=0
mk_flutter
run bash "$CLEAN" --apply --out @OUT@ --tmp-age-hours 1000000
rc_is 0 "huge --tmp-age-hours run exits 0"
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.old" "--tmp-age-hours threshold is honoured (young enough dir kept)"
run bash "$CLEAN" --out @OUT@ --tmp-age-hours 0
rc_is 2 "--tmp-age-hours 0 is refused"
run bash "$CLEAN" --out @OUT@ --tmp-age-hours abc
rc_is 2 "--tmp-age-hours non-numeric is refused"

# a dir whose own mtime is old but that holds a fresh file is kept
newcase
export HOST_CLEANUP_EUID=0
mkdir -p "$HOST_CLEANUP_TMP_DIR/flutter_tools.fresh_in"
: > "$HOST_CLEANUP_TMP_DIR/flutter_tools.fresh_in/live"
touch -t "$OLD" "$HOST_CLEANUP_TMP_DIR/flutter_tools.fresh_in"
run bash "$CLEAN" --apply --out @OUT@
rc_is 0 "fresh file inside an old dir: run exits 0"
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.fresh_in/live" "old dir holding a fresh file is kept"
calls_lacks "rm -rf" "old dir holding a fresh file: no rm"
out_has "kept (modified inside" "old dir holding a fresh file: says why"

# a stale dir deeper than the top level is not touched (-maxdepth 1)
newcase
export HOST_CLEANUP_EUID=0
mkdir -p "$HOST_CLEANUP_TMP_DIR/sub/flutter_tools.deep"
: > "$HOST_CLEANUP_TMP_DIR/sub/flutter_tools.deep/f"
touch -t "$OLD" "$HOST_CLEANUP_TMP_DIR/sub/flutter_tools.deep/f" "$HOST_CLEANUP_TMP_DIR/sub/flutter_tools.deep" "$HOST_CLEANUP_TMP_DIR/sub"
run bash "$CLEAN" --apply --out @OUT@
rc_is 0 "nested stale dir: run exits 0"
exists "$HOST_CLEANUP_TMP_DIR/sub/flutter_tools.deep" "stale dir below the top level is not touched"
calls_lacks "flutter_tools.deep" "no rm call names the nested dir"

# open files (lsof +D returns a pid) keep a stale dir
newcase
export HOST_CLEANUP_EUID=0
mkdir -p "$HOST_CLEANUP_TMP_DIR/flutter_tools.busy"
: > "$HOST_CLEANUP_TMP_DIR/flutter_tools.busy/f"
touch -t "$OLD" "$HOST_CLEANUP_TMP_DIR/flutter_tools.busy/f" "$HOST_CLEANUP_TMP_DIR/flutter_tools.busy"
echo 4242 > "$FIX/lsof_D"
run bash "$CLEAN" --apply --out @OUT@
rc_is 0 "open-files check: run exits 0"
calls_has "lsof -w -t +D $HOST_CLEANUP_TMP_DIR/flutter_tools.busy" "open-files check: lsof +D asked about the dir"
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.busy" "stale dir with open files is kept"
calls_lacks "rm -rf" "open-files check: no rm"
out_has "kept (open files" "open-files check: says why"
rm -f "$FIX/lsof_D"
run bash "$CLEAN" --apply --out @OUT@
gone "$HOST_CLEANUP_TMP_DIR/flutter_tools.busy" "same stale dir without open files is removed"

# lsof failing (exit 2, no output) is not "nothing open": the dir is kept
newcase
export HOST_CLEANUP_EUID=0
mkdir -p "$HOST_CLEANUP_TMP_DIR/flutter_tools.err"
: > "$HOST_CLEANUP_TMP_DIR/flutter_tools.err/f"
touch -t "$OLD" "$HOST_CLEANUP_TMP_DIR/flutter_tools.err/f" "$HOST_CLEANUP_TMP_DIR/flutter_tools.err"
echo 2 > "$FIX/lsof_D_rc"
run bash "$CLEAN" --apply --out @OUT@
rc_is 0 "lsof exit 2: run exits 0"
calls_has "lsof -w -t +D $HOST_CLEANUP_TMP_DIR/flutter_tools.err" "lsof exit 2: lsof was asked"
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.err" "lsof exit 2: stale dir is kept (counts as in use)"
calls_lacks "rm -rf" "lsof exit 2: no rm"
out_has "kept (open files or in use)" "lsof exit 2: says why"

# the open-file check budget is spent: remaining dirs are kept, lsof not run
newcase
export HOST_CLEANUP_EUID=0
export HOST_CLEANUP_LSOF_BUDGET=0
mkdir -p "$HOST_CLEANUP_TMP_DIR/flutter_tools.late"
: > "$HOST_CLEANUP_TMP_DIR/flutter_tools.late/f"
touch -t "$OLD" "$HOST_CLEANUP_TMP_DIR/flutter_tools.late/f" "$HOST_CLEANUP_TMP_DIR/flutter_tools.late"
run bash "$CLEAN" --apply --out @OUT@
rc_is 0 "lsof budget spent: run exits 0"
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.late" "lsof budget spent: stale dir is kept"
calls_lacks "lsof -w -t +D" "lsof budget spent: lsof is not run"
calls_lacks "rm -rf" "lsof budget spent: no rm"
out_has "open-file check budget of 0s spent" "lsof budget spent: the dir line says why"
out_has "budget ran out" "lsof budget spent: a note at the end"
unset HOST_CLEANUP_LSOF_BUDGET

echo "=== host-cleanup.sh: package managers ==="
newcase
export HOST_CLEANUP_EUID=0
RUNPATH="$BIN:$PCBIN:$PMBIN:$CORE"
run bash "$CLEAN" --apply --out @OUT@
calls_has "paccache -rk2" "paccache present: uses paccache -rk2"
calls_lacks "pacman -Sc" "paccache present: no pacman -Sc"
calls_lacks "apt-get" "paccache present: no apt-get"
newcase
export HOST_CLEANUP_EUID=0
RUNPATH="$BIN:$PMBIN:$CORE"
run bash "$CLEAN" --apply --out @OUT@
calls_has "pacman -Sc --noconfirm" "pacman without paccache: pacman -Sc --noconfirm"
calls_lacks "paccache" "pacman without paccache: no paccache"
newcase
export HOST_CLEANUP_EUID=0
RUNPATH="$BIN:$APTBIN:$CORE"
run bash "$CLEAN" --apply --out @OUT@
calls_has "apt-get clean" "apt host: runs apt-get clean"
calls_lacks "pacman" "apt host: no pacman"
newcase
export HOST_CLEANUP_EUID=0
RUNPATH="$BIN:$CORE"
run bash "$CLEAN" --apply --out @OUT@
rc_is 0 "no package manager: exit 0"
out_has "no pacman or apt-get" "no package manager: says so"
out_re '^packages +SKIPPED' "no package manager: summary SKIPPED"
calls_lacks "pacman" "no package manager: no pacman call"
calls_lacks "paccache" "no package manager: no paccache call"
calls_lacks "apt-get" "no package manager: no apt-get call"

echo "=== host-cleanup.sh: --kill-pattern ==="
newcase
export HOST_CLEANUP_EUID=0
echo 0 > "$FIX/pgrep_count"
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server --kill-age 7200 --kill-user runneru
rc_is 0 "kill: clean kill exits 0"
calls_has "pkill -TERM -u runneru -f -O 7200 -- foo/bar-server" "kill: SIGTERM with user, pattern and -O kill age"
calls_has "pkill -KILL -u runneru -f -O 7200 -- foo/bar-server" "kill: SIGKILL with user, pattern and -O kill age"
if awk '/^pkill -TERM/ { t = NR } /^pkill -KILL/ { k = NR } END { exit !(t && k && t < k) }' "$CALLS"; then ok "kill: TERM comes before KILL"; else fail "kill: TERM comes before KILL"; fi
out_has "remaining: 0" "kill: reports zero remaining"
out_re '^kill +OK' "kill: summary OK"

newcase
export HOST_CLEANUP_EUID=0
echo 2 > "$FIX/pgrep_count"
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server
rc_is 1 "kill: survivors make the run exit 1"
out_has "remaining: 2" "kill: reports the remaining pgrep count"
out_re '^kill +FAILED' "kill: summary FAILED when processes survive"
calls_has "-O 86400 -- foo/bar-server" "kill: default age is 86400"
calls_has "pkill -TERM -u github-runner" "kill: default user is github-runner"

newcase
export HOST_CLEANUP_EUID=0
echo 1 > "$FIX/pkill_rc"
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server
rc_is 0 "kill: nothing matched (pkill rc 1) is not an error"
calls_lacks "pkill -KILL" "kill: no SIGKILL when SIGTERM matched nothing"

newcase
export HOST_CLEANUP_EUID=0
echo 2 > "$FIX/pkill_rc"
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server
rc_is 1 "kill: pkill rc 2 fails the run"
out_re '^kill +FAILED' "kill: pkill rc 2 makes the step FAILED"
calls_has "pkill -TERM" "kill: pkill rc 2: the TERM call was made"
calls_lacks "pkill -KILL" "kill: pkill rc 2: no KILL after a failed TERM"

newcase
export HOST_CLEANUP_EUID=0
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern a/b-server --kill-pattern c/d-server
calls_has "pkill -TERM -u github-runner -f -O 86400 -- a/b-server" "kill: first of repeated patterns"
calls_has "pkill -TERM -u github-runner -f -O 86400 -- c/d-server" "kill: second of repeated patterns"

newcase
run bash "$CLEAN" --out @OUT@ --kill-pattern foo/bar-server
rc_is 0 "kill dry run exits 0"
calls_lacks "pkill" "kill dry run does not call pkill"
out_has "would run: pkill -TERM" "kill dry run prints TERM plan"
out_has "would run (after 0s, for survivors): pkill -KILL" "kill dry run prints KILL plan"

newcase
export HOST_CLEANUP_EUID=0
: > "$FIX/pgrep_nohelp"
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server
rc_is 1 "kill: pgrep without --older fails the step"
calls_lacks "pkill" "kill: refuses to kill without an age filter"
out_has "refusing to kill without an age filter" "kill: explains the refusal"

newcase
export HOST_CLEANUP_EUID=0
: > "$FIX/pgrep_noa"
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server
rc_is 1 "kill: pgrep without -a/--list-full fails the step"
calls_lacks "pkill" "kill: no pkill without the live -a check"
out_has "no -a/--list-full" "kill: explains the missing -a"

# live guard: a matching runner listener refuses the pattern (apply and dry run)
for mode in apply dry; do
  newcase
  export HOST_CLEANUP_EUID=0
  printf '%s\n' "111 /usr/bin/node /home/github-runner/w/foo/bar-server.js" \
    "222 /home/github-runner/actions-runner-3/bin/Runner.Listener run" > "$FIX/pgrep_list"
  if [ "$mode" = apply ]; then
    run bash "$CLEAN" --apply --out @OUT@ --kill-pattern actions-runner-3
  else
    run bash "$CLEAN" --out @OUT@ --kill-pattern actions-runner-3
  fi
  rc_is 1 "kill guard ($mode): a live Runner.Listener match exits 1"
  out_re '^kill +FAILED' "kill guard ($mode): step FAILED"
  calls_has "pgrep -a -u github-runner -f -O 86400 -- actions-runner-3" "kill guard ($mode): pgrep -a lists the matches"
  calls_lacks "pkill" "kill guard ($mode): no pkill at all"
  out_lacks "would run: pkill" "kill guard ($mode): no kill planned"
  out_has "REFUSED: pattern 'actions-runner-3' matches live protected processes" "kill guard ($mode): says why"
  out_has "  222 /home/github-runner/actions-runner-3/bin/Runner.Listener run" "kill guard ($mode): prints the offending line"
done
for prot in "/usr/local/bin/agentd serve" "sshd: alice@pts/0" "/usr/bin/dockerd -H fd://" \
  "/usr/bin/containerd" "/usr/lib/systemd/systemd --user" "/home/github-runner/x/run.sh" \
  "/home/github-runner/x/run-helper.sh" "/home/github-runner/x/bin/Runner.Worker spawnclient"; do
  newcase
  export HOST_CLEANUP_EUID=0
  echo "333 $prot" > "$FIX/pgrep_list"
  run bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server
  calls_lacks "pkill" "kill guard: live '$prot' match: no pkill"
  rc_is 1 "kill guard: live '$prot' match: exit 1"
done
# only benign matches: the kill goes ahead, and dry run lists them
newcase
export HOST_CLEANUP_EUID=0
printf '%s\n' "111 /usr/bin/node /home/github-runner/w/foo/bar-server.js" \
  "112 /usr/bin/node /home/github-runner/w/foo/bar-server.js --port 9" > "$FIX/pgrep_list"
run bash "$CLEAN" --out @OUT@ --kill-pattern foo/bar-server
rc_is 0 "kill guard: benign matches: dry run exits 0"
out_has "matching now: 2" "kill guard: dry run counts the matches"
out_has "  112 /usr/bin/node /home/github-runner/w/foo/bar-server.js --port 9" "kill guard: dry run prints the matched lines"
out_has "would run: pkill -TERM" "kill guard: benign matches: kill planned"
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server
rc_is 0 "kill guard: benign matches: apply exits 0"
calls_has "pkill -TERM -u github-runner -f -O 86400 -- foo/bar-server" "kill guard: benign matches: SIGTERM sent"
calls_has "pkill -KILL -u github-runner -f -O 86400 -- foo/bar-server" "kill guard: benign matches: SIGKILL sent"
if awk '/^pgrep -a/ { a = NR } /^pkill -TERM/ { t = NR } END { exit !(a && t && a < t) }' "$CALLS"; then ok "kill guard: pgrep -a runs before pkill"; else fail "kill guard: pgrep -a runs before pkill"; fi
# pgrep -a itself failing refuses the pattern (no blind kill)
newcase
export HOST_CLEANUP_EUID=0
echo 3 > "$FIX/pgrep_a_rc"
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server
rc_is 1 "kill guard: pgrep -a error (exit 3): exit 1"
calls_lacks "pkill" "kill guard: pgrep -a error: no pkill"
out_has "REFUSED: pgrep -a failed" "kill guard: pgrep -a error: says why"

# a non-numeric kill wait falls back to the default (5 seconds); dry run only
newcase
export HOST_CLEANUP_KILL_WAIT=abc
run bash "$CLEAN" --out @OUT@ --kill-pattern foo/bar-server
rc_is 0 "non-numeric HOST_CLEANUP_KILL_WAIT: run exits 0"
out_has "would run (after 5s, for survivors): pkill -KILL" "non-numeric HOST_CLEANUP_KILL_WAIT falls back to 5s"
export HOST_CLEANUP_KILL_WAIT=0
run bash "$CLEAN" --out @OUT@ --kill-pattern foo/bar-server
out_has "would run (after 0s, for survivors): pkill -KILL" "numeric HOST_CLEANUP_KILL_WAIT=0 is honoured"

echo "=== host-cleanup.sh: --kill-pattern / --kill-user guards ==="
newcase
export HOST_CLEANUP_EUID=0
kill_refused() { # kill_refused LABEL ARGS... : exit 2, nothing at all ran
  local label="$1"
  shift
  run bash "$CLEAN" --apply --out @OUT@ "$@"
  rc_is 2 "$label: refused with exit 2"
  no_calls "$label: no tool (pkill, pgrep, ...) was called"
  gone "$LASTOUT" "$label: no output file written"
}
kill_refused "--kill-user root" --kill-pattern foo/bar-server --kill-user root
out_has "never kill root" "--kill-user root: explains"
kill_refused "--kill-user 0" --kill-pattern foo/bar-server --kill-user 0
run env SUDO_USER=alice bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server --kill-user alice
rc_is 2 "--kill-user equal to SUDO_USER refused with exit 2"
no_calls "--kill-user equal to SUDO_USER: no tool called"
out_has "running sudo" "--kill-user equal to SUDO_USER: explains"
run env SUDO_UID=4242 bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server --kill-user 4242
rc_is 2 "--kill-user equal to SUDO_UID refused with exit 2"
run env SUDO_USER=alice bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server --kill-user runneru
rc_is 0 "control: a different --kill-user with SUDO_USER set is accepted"
calls_has "pkill -TERM -u runneru" "control: that run killed as runneru"
kill_refused "7-char pattern" --kill-pattern abc/def
out_has "too short" "short pattern: explains"
kill_refused "empty-ish short pattern 'x'" --kill-pattern x
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern abc/defg
rc_is 0 "control: an 8-char pattern is accepted"
kill_refused "pattern Runner.Listener" --kill-pattern Runner.Listener
out_has "protected command line" "Runner.Listener: explains"
kill_refused "pattern bin/Runner" --kill-pattern bin/Runner
kill_refused "pattern .*agentd.*" --kill-pattern '.*agentd.*'
kill_refused "pattern github-runner" --kill-pattern github-runner
kill_refused "pattern dockerd -H" --kill-pattern 'dockerd -H'
kill_refused "pattern sshd" --kill-pattern 'sshd: doki'
kill_refused "match-all pattern" --kill-pattern '.*.*.*.*'
kill_refused "protected pattern among good ones" --kill-pattern foo/bar-server --kill-pattern Runner.Worker
kill_refused "invalid regex" --kill-pattern 'unbalanced(paren'
out_has "not a valid extended regex" "invalid regex: explains"

newcase
export HOST_CLEANUP_EUID=0
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server --kill-age 3599
rc_is 2 "--kill-age 3599 refused"
no_destructive "--kill-age below 3600 does nothing"
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server --kill-age 3600
rc_is 0 "--kill-age 3600 accepted"
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server --kill-age soon
rc_is 2 "--kill-age non-numeric refused"
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern ""
rc_is 2 "empty --kill-pattern refused"
no_destructive "empty --kill-pattern does nothing"
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern "$(printf 'a\nb')"
rc_is 2 "multi-line --kill-pattern refused"
run bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server --kill-user ""
rc_is 2 "empty --kill-user refused"

echo "=== host-cleanup.sh: --swap-reset ==="
# MemTotal 8000000 kB: headroom is max(1048576, 800000) = 1048576; swap used is
# 500000, so the step needs MemAvailable > 1548576.
newcase
export HOST_CLEANUP_EUID=0
mem 5000000 1500000
swapfix
run bash "$CLEAN" --apply --out @OUT@ --swap-reset
rc_is 0 "swap: enough RAM exits 0"
calls_has "swapoff -a" "swap: swapoff -a when MemAvailable > swap used + headroom"
calls_has "swapon -a" "swap: swapon -a when MemAvailable > swap used + headroom"
calls_lacks "swapon -- " "swap: nothing to re-enable when swapon -a restored the device"
out_re '^swap-reset +OK' "swap: summary OK"

newcase
export HOST_CLEANUP_EUID=0
mem 100000 1500000
swapfix
run bash "$CLEAN" --apply --out @OUT@ --swap-reset
rc_is 0 "swap: low RAM exits 0"
calls_lacks "swapoff" "swap: skipped when MemAvailable < swap used"
out_re '^swap-reset +SKIPPED' "swap: summary SKIPPED when RAM is short"

newcase
export HOST_CLEANUP_EUID=0
mem 500000 1500000
swapfix
run bash "$CLEAN" --apply --out @OUT@ --swap-reset
calls_lacks "swapoff" "swap: skipped when MemAvailable == swap used"

for avail in 1548575 1548576; do
  newcase
  export HOST_CLEANUP_EUID=0
  mem "$avail" 1500000
  swapfix
  run bash "$CLEAN" --apply --out @OUT@ --swap-reset
  calls_lacks "swapoff" "swap: MemAvailable $avail (<= used + 1 GiB headroom) is refused"
  out_re '^swap-reset +SKIPPED' "swap: MemAvailable $avail: summary SKIPPED"
done
newcase
export HOST_CLEANUP_EUID=0
mem 1548577 1500000
swapfix
run bash "$CLEAN" --apply --out @OUT@ --swap-reset
calls_has "swapoff -a" "swap: MemAvailable 1548577 (just above used + 1 GiB) runs"
out_re '^swap-reset +OK' "swap: just above the boundary: summary OK"

# big RAM: 10% of MemTotal (2000000) beats the 1 GiB floor; threshold 2500000
newcase
export HOST_CLEANUP_EUID=0
mem 2500000 1500000 20000000
swapfix
run bash "$CLEAN" --apply --out @OUT@ --swap-reset
calls_lacks "swapoff" "swap: 10% of MemTotal headroom: 2500000 refused"
newcase
export HOST_CLEANUP_EUID=0
mem 2500001 1500000 20000000
swapfix
run bash "$CLEAN" --apply --out @OUT@ --swap-reset
calls_has "swapoff -a" "swap: 10% of MemTotal headroom: 2500001 runs"

newcase
export HOST_CLEANUP_EUID=0
mem 500000 2000000
swapfix
run bash "$CLEAN" --apply --out @OUT@ --swap-reset
calls_lacks "swapoff" "swap: nothing to do when swap is empty"

newcase
export HOST_CLEANUP_EUID=0
run bash "$CLEAN" --apply --out @OUT@ --swap-reset
rc_is 1 "swap: unreadable meminfo fails the step"
calls_lacks "swapoff" "swap: unreadable meminfo does not swapoff"
newcase
export HOST_CLEANUP_EUID=0
printf 'MemAvailable: 5000000 kB\nSwapTotal: 2000000 kB\nSwapFree: 1500000 kB\n' > "$HOST_CLEANUP_MEMINFO"
run bash "$CLEAN" --apply --out @OUT@ --swap-reset
rc_is 1 "swap: meminfo without MemTotal fails the step"
calls_lacks "swapoff" "swap: meminfo without MemTotal does not swapoff"

# a device that stays off after swapon -a is retried with swapon -- DEV
newcase
export HOST_CLEANUP_EUID=0
mem 5000000 1500000
echo /dev/zram0 > "$FIX/swaps_cur"
echo /dev/zram0 > "$FIX/swapon_dev_ok"
run bash "$CLEAN" --apply --out @OUT@ --swap-reset
rc_is 0 "swap: device re-enabled individually: exit 0"
calls_has "swapon -a" "swap: swapon -a was tried first"
calls_has "swapon -- /dev/zram0" "swap: device still off after swapon -a gets swapon -- DEV"
out_re '^swap-reset +OK' "swap: individually re-enabled device: summary OK"

# ... and when it is still off, the step FAILS and names the device
newcase
export HOST_CLEANUP_EUID=0
mem 5000000 1500000
echo /dev/zram0 > "$FIX/swaps_cur"
run bash "$CLEAN" --apply --out @OUT@ --swap-reset
rc_is 1 "swap: device that cannot be re-enabled: exit 1"
calls_has "swapon -- /dev/zram0" "swap: lost device: swapon -- DEV was tried"
out_re '^swap-reset +FAILED' "swap: lost device: summary FAILED"
out_has "SWAP DEVICES STILL OFF: /dev/zram0" "swap: lost device is named"

# the old priority is recorded before the reset and passed back with -p
newcase
export HOST_CLEANUP_EUID=0
mem 5000000 1500000
printf '/dev/zram0 100\n/swapfile -2\n' > "$FIX/swaps_cur"
: > "$FIX/swapon_dev_ok"
run bash "$CLEAN" --apply --out @OUT@ --swap-reset
rc_is 0 "swap prio: both devices re-enabled: exit 0"
calls_has "swapon --show=NAME,PRIO --noheadings --raw" "swap prio: priorities recorded with swapon --show=NAME,PRIO"
calls_has "swapon -p 100 -- /dev/zram0" "swap prio: zram re-enabled with its priority 100"
calls_has "swapon -- /swapfile" "swap prio: negative (automatic) priority is not passed"
calls_lacks "swapon -p -2" "swap prio: never -p with a negative priority"
out_re '^swap-reset +OK' "swap prio: summary OK"
newcase
export HOST_CLEANUP_EUID=0
mem 5000000 1500000
printf '/dev/zram0 0\n' > "$FIX/swaps_cur"
: > "$FIX/swapon_dev_ok"
run bash "$CLEAN" --apply --out @OUT@ --swap-reset
calls_has "swapon -p 0 -- /dev/zram0" "swap prio: priority 0 is passed (>= 0)"

echo "=== host-cleanup.sh: --btrfs-balance ==="
newcase
export HOST_CLEANUP_EUID=0
echo btrfs > "$FIX/fstype"
run bash "$CLEAN" --apply --out @OUT@ --btrfs-balance
calls_has "btrfs balance start -dusage=10 $HOST_CLEANUP_ROOT" "balance runs on a btrfs root"
newcase
export HOST_CLEANUP_EUID=0
run bash "$CLEAN" --apply --out @OUT@ --btrfs-balance
calls_lacks "btrfs balance" "balance skipped on a non-btrfs root"

echo "=== host-cleanup.sh: --skip-* ==="
newcase
export HOST_CLEANUP_EUID=0
mk_flutter
run bash "$CLEAN" --apply --out @OUT@ --skip-docker
calls_lacks "docker" "--skip-docker: no docker call"
out_re '^docker +SKIPPED' "--skip-docker: summary SKIPPED"
calls_has "journalctl --vacuum" "--skip-docker leaves other steps running"
run bash "$CLEAN" --apply --out @OUT@ --skip-packages
calls_lacks "pacman" "--skip-packages: no pacman call"
out_re '^packages +SKIPPED' "--skip-packages: summary SKIPPED"
run bash "$CLEAN" --apply --out @OUT@ --skip-journal
calls_lacks "journalctl --vacuum" "--skip-journal: no vacuum"
out_re '^journal +SKIPPED' "--skip-journal: summary SKIPPED"
mk_flutter
run bash "$CLEAN" --apply --out @OUT@ --skip-tmp
calls_lacks "rm " "--skip-tmp: no rm"
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.old" "--skip-tmp: stale dir kept"
out_re '^tmp +SKIPPED' "--skip-tmp: summary SKIPPED"
run bash "$CLEAN" --apply --out @OUT@ --skip-docker --skip-packages --skip-journal --skip-tmp
no_destructive "all --skip-* flags: nothing destructive runs"

echo "=== host-cleanup.sh: --journal-size ==="
newcase
export HOST_CLEANUP_EUID=0
for bad in 0M 5MM 10 01G ""; do
  run bash "$CLEAN" --apply --out @OUT@ --journal-size "$bad"
  rc_is 2 "--journal-size '$bad' refused"
  no_calls "--journal-size '$bad': nothing ran"
done
run bash "$CLEAN" --apply --out @OUT@ --journal-size 500M
rc_is 0 "--journal-size 500M accepted"
calls_has "journalctl --vacuum-size=500M" "--journal-size 500M is passed through"
run bash "$CLEAN" --out @OUT@ --journal-size 2G
rc_is 0 "--journal-size 2G accepted"
out_has "would run: journalctl --vacuum-size=2G" "--journal-size 2G is planned"

echo "=== --out: all three writing scripts ==="
newcase
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
for kind in clean report rmrun; do
  if [ "$kind" = rmrun ] && ! command -v jq >/dev/null 2>&1; then echo "SKIP: jq missing, $kind --out tests skipped"; continue; fi
  # existing file: refused, content untouched
  printf 'KEEP\n' > "$CASE/exist-$kind.txt"
  run_s "$kind" "$CASE/exist-$kind.txt"
  rc_is 1 "$kind: existing --out file refused with exit 1"
  file_is "$CASE/exist-$kind.txt" "KEEP" "$kind: existing --out file content unchanged"
  out_has "already exists" "$kind: existing --out explains"
  # dangling symlink: refused, target not created
  ln -s "$CASE/never-$kind.txt" "$CASE/dangle-$kind.txt"
  run_s "$kind" "$CASE/dangle-$kind.txt"
  rc_is 1 "$kind: dangling symlink --out refused with exit 1"
  gone "$CASE/never-$kind.txt" "$kind: dangling symlink target not created"
  # symlink to an existing file: target untouched
  printf 'KEEP\n' > "$CASE/tgt-$kind.txt"
  ln -s "$CASE/tgt-$kind.txt" "$CASE/link-$kind.txt"
  run_s "$kind" "$CASE/link-$kind.txt"
  rc_is 1 "$kind: symlinked --out refused with exit 1"
  file_is "$CASE/tgt-$kind.txt" "KEEP" "$kind: symlink target not written"
  # symlinked parent dir: refused, nothing created inside
  mkdir -p "$CASE/realdir-$kind"
  ln -s "$CASE/realdir-$kind" "$CASE/linkdir-$kind"
  run_s "$kind" "$CASE/linkdir-$kind/o.txt"
  rc_is 1 "$kind: symlinked --out parent dir refused with exit 1"
  gone "$CASE/realdir-$kind/o.txt" "$kind: nothing created through the symlinked parent"
  # missing parent dir
  run_s "$kind" "$CASE/nodir-$kind/o.txt"
  rc_is 1 "$kind: missing --out parent dir refused with exit 1"
  # the file is byte-identical to what the script printed
  run_s "$kind" "$CASE/same-$kind.txt"
  if [ "$kind" = rmrun ]; then rc_is 0 "$kind: dry run for the byte-identity check exits 0"; fi
  if cmp -s "$CASE/same-$kind.txt" "$OUTF"; then ok "$kind: --out file is byte-identical to the printed output"; else fail "$kind: --out file differs from the printed output"; fi
  # reusing the same name a second time is refused
  run_s "$kind" "$CASE/same-$kind.txt"
  rc_is 1 "$kind: reusing the --out name of a previous run is refused"
  # lost race: a symlink to a device is planted after the pre-checks
  # (HOST_CLEANUP_OUT_RACE). Noclobber opens it without O_EXCL; the post-open
  # check must refuse it before any chown or write.
  RUNPATH="$BIN:$CHBIN:$PMBIN:$CORE"
  export SUDO_UID=4242 SUDO_GID=4242 HOST_CLEANUP_OUT_RACE=/dev/null
  : > "$CHLOG"
  run_s "$kind" "$CASE/race-$kind.txt"
  rc_is 1 "$kind: --out raced to a device is refused with exit 1"
  out_has "is not a new regular file with one link" "$kind: raced --out explains"
  if [ -s "$CHLOG" ]; then fail "$kind: raced --out is never chowned ($(head -n 1 "$CHLOG"))"; else ok "$kind: raced --out is never chowned"; fi
  no_destructive "$kind: raced --out: nothing destructive ran"
  # raced to an existing regular file: noclobber refuses the open itself
  printf 'KEEP\n' > "$CASE/racetgt-$kind.txt"
  export HOST_CLEANUP_OUT_RACE="$CASE/racetgt-$kind.txt"
  run_s "$kind" "$CASE/race2-$kind.txt"
  rc_is 1 "$kind: --out raced to a regular file is refused with exit 1"
  file_is "$CASE/racetgt-$kind.txt" "KEEP" "$kind: raced regular file is not written"
  if [ -s "$CHLOG" ]; then fail "$kind: raced regular file is never chowned"; else ok "$kind: raced regular file is never chowned"; fi
  # control: no race, the new file is chowned to the sudo user
  unset HOST_CLEANUP_OUT_RACE
  run_s "$kind" "$CASE/norace-$kind.txt"
  if grep -q '^chown .*4242:4242' "$CHLOG"; then ok "$kind: control: a fresh --out is chowned to SUDO_UID"; else fail "$kind: control: a fresh --out is chowned to SUDO_UID"; fi
  unset SUDO_UID SUDO_GID
  RUNPATH="$BIN:$PMBIN:$CORE"
done

echo "=== host-cleanup.sh: --out default and stdin ==="
newcase
run bash "$CLEAN" --out "$CASE/saved.txt"
exists "$CASE/saved.txt" "--out file is written"
if grep -q '===== Summary =====' "$CASE/saved.txt" && grep -q 'Output saved to' "$CASE/saved.txt"; then ok "--out file contains the summary"; else fail "--out file contains the summary"; fi
run bash "$CLEAN"
rc_is 0 "default --out run exits 0"
if ls "$CASE/cwd"/host-cleanup-*.txt >/dev/null 2>&1; then ok "default --out lands in ./host-cleanup-<ts>.txt"; else fail "default --out lands in ./host-cleanup-<ts>.txt"; fi

newcase
export HOST_CLEANUP_EUID=0
mk_flutter
BLOCK_STDIN=1 RUN_LIMIT=15 run bash "$CLEAN" --apply --out @OUT@ --kill-pattern foo/bar-server
if [ "$RC" -ne 143 ]; then ok "host-cleanup never reads stdin (did not hang on an open pipe)"; else fail "host-cleanup hung reading stdin"; fi
rc_is 0 "host-cleanup finished normally with a blocked stdin"

echo "=== host-cleanup.sh: usage ==="
newcase
run bash "$CLEAN" --bogus
rc_is 2 "unknown argument exits 2"
run bash "$CLEAN" --out
rc_is 2 "missing option value exits 2"
run bash "$CLEAN" --journal-size lots
rc_is 2 "bad --journal-size exits 2"
run bash "$CLEAN" --help
rc_is 0 "--help exits 0"

# =================================================================
echo "=== host-report.sh ==="
newcase
mkdir -p "$CASE/vols/vol1" "$HOST_CLEANUP_TMP_DIR/flutter_tools.x"
echo data > "$CASE/vols/vol1/f"
echo vol1 > "$FIX/dangling"
cat > "$FIX/lsof" <<'LSOF'
COMMAND   PID USER FD TYPE DEVICE SIZE/OFF NLINK NODE NAME
Runner.Li 100 runu 5u REG 0,1 2199023255552 0 1 /memfd:doublemapper (deleted)
node      200 runu 7w REG 8,1 123456789 0 5 /tmp/bigfile (deleted)
node      300 runu 8w REG 8,1 987654321 0 6 /tmp/big file (deleted)
LSOF
run bash "$REPORT" --out @OUT@ --runner-root "$CASE/none"
rc_is 0 "report exits 0"
no_destructive "report is read-only (no destructive call in a full run)"
exists "$LASTOUT" "report writes --out"
if grep -q 'Report saved to' "$LASTOUT"; then ok "--out file has the report"; else fail "--out file has the report"; fi
out_has "WARNING: not running as root" "report warns when not root"
out_has "explicit OK" "dangling volumes section says it needs the owner's OK"
out_has "vol1" "dangling volume is listed"
out_has "Skipped 1 memfd entries" "memfd lsof entries are counted"
out_has "123456789 node 200 runu /tmp/bigfile" "real deleted file is listed with its path"
out_has "987654321 node 300 runu /tmp/big file" "deleted file with a space in its path is listed whole"
out_lacks "/tmp/big file (deleted)" "the (deleted) suffix is dropped from the path"
out_lacks "2199023255552" "memfd entry is filtered from the listing"
out_has "count: 1, older than 6h: 0" "flutter_tools.* count reported"
calls_lacks "docker volume prune" "report never prunes volumes"

export HOST_CLEANUP_EUID=0
run bash "$REPORT" --out @OUT@ --runner-root "$CASE/none"
out_lacks "WARNING: not running as root" "no root warning when root"
no_destructive "report as root is read-only"

# runner section: reads .runner with BOM and the unit state
newcase
mkdir -p "$CASE/rr/r1"
printf '\xef\xbb\xbf{"agentId":42,"agentName":"r1","gitHubUrl":"https://github.com/acme/app"}\n' > "$CASE/rr/r1/.runner"
echo actions.runner.acme-app.r1.service > "$CASE/rr/r1/.service"
run bash "$REPORT" --out @OUT@ --runner-root "$CASE/rr"
out_has "runner: name=r1 agentId=42 url=https://github.com/acme/app" "report parses a BOM-prefixed .runner"
out_has "unit: actions.runner.acme-app.r1.service (active)" "report shows the unit state"
out_has "unit file not in $HOST_CLEANUP_SYSTEMD_DIR" "report notes a missing unit file"
calls_has "systemctl is-active -- actions.runner.acme-app.r1.service" "report passes -- before the unit"
no_destructive "runner report is read-only"

# symlinked or odd .runner / .service files are skipped, never read
newcase
mkdir -p "$CASE/rr/r1" "$CASE/rr/r2" "$CASE/rr/r3"
printf '{"agentId":99,"agentName":"SECRETNAME","gitHubUrl":"https://github.com/sec/ret"}\n' > "$CASE/secret.json"
echo actions.runner.SECRETUNIT.service > "$CASE/secret.unit"
ln -s "$CASE/secret.json" "$CASE/rr/r1/.runner"
ln -s "$CASE/secret.unit" "$CASE/rr/r1/.service"
mkdir "$CASE/rr/r2/.service"
: > "$CASE/rr/r2/run.sh"
echo actions.runner.x..y.service > "$CASE/rr/r3/.service"
: > "$CASE/rr/r3/run.sh"
run bash "$REPORT" --out @OUT@ --runner-root "$CASE/rr"
rc_is 0 "report with symlinked .runner/.service exits 0"
out_lacks "SECRETNAME" "report: a symlinked .runner is not read"
out_lacks "SECRETUNIT" "report: a symlinked .service is not read"
out_has "SKIPPED reading .runner" "report: says the symlinked .runner was skipped"
out_has "SKIPPED reading .service" "report: says the symlinked/non-regular .service was skipped"
out_has "unexpected unit name" "report: a .service with '..' is skipped"
calls_lacks "systemctl is-active" "report: no systemctl query for any skipped unit"
out_lacks "x..y" "report: the unexpected unit content is not echoed"

# btrfs WARN
newcase
echo btrfs > "$FIX/fstype"
cat > "$FIX/btrfs_usage" <<'B'
Overall:
    Device unallocated:                     500000000
Data,single: Size:100000000000, Used:90000000000 (90.00%)
Metadata,DUP: Size:1073741824, Used:990000000 (92.30%)
B
run bash "$REPORT" --out @OUT@ --runner-root "$CASE/none"
out_has "WARN: btrfs unallocated is nearly 0" "btrfs WARN for low unallocated + high metadata"
no_destructive "btrfs report is read-only"
cat > "$FIX/btrfs_usage" <<'B'
Overall:
    Device unallocated:                     50000000000
Data,single: Size:100000000000, Used:90000000000 (90.00%)
Metadata,DUP: Size:1073741824, Used:400000000 (37.30%)
B
run bash "$REPORT" --out @OUT@ --runner-root "$CASE/none"
out_lacks "WARN:" "no btrfs WARN for healthy output"
out_has "parsed: unallocated" "healthy btrfs output is parsed"
cat > "$FIX/btrfs_usage" <<'B'
Overall:
    Device unallocated:                     500000000
Metadata,DUP: Size:1073741824, Used:400000000 (37.30%)
B
run bash "$REPORT" --out @OUT@ --runner-root "$CASE/none"
out_lacks "WARN:" "no WARN when only unallocated is low"
cat > "$FIX/btrfs_usage" <<'B'
Overall:
    Device unallocated:                     50000000000
Metadata,DUP: Size:1073741824, Used:990000000 (92.30%)
B
run bash "$REPORT" --out @OUT@ --runner-root "$CASE/none"
out_lacks "WARN:" "no WARN when only metadata is high"

newcase
echo ext4 > "$FIX/fstype"
run bash "$REPORT" --out @OUT@ --runner-root "$CASE/none"
out_has "not btrfs" "btrfs section skipped on ext4"
out_lacks "WARN:" "no WARN on ext4"

newcase
BLOCK_STDIN=1 RUN_LIMIT=15 run bash "$REPORT" --out @OUT@ --runner-root "$CASE/none"
if [ "$RC" -ne 143 ]; then ok "host-report never reads stdin"; else fail "host-report hung reading stdin"; fi

newcase
run bash "$REPORT" --bogus
rc_is 2 "report: unknown argument exits 2"
run bash "$REPORT" --du-timeout x
rc_is 2 "report: bad --du-timeout exits 2"

# =================================================================
echo "=== remove-runners.sh ==="
if ! command -v jq >/dev/null 2>&1; then
  echo "SKIP: jq not installed; remove-runners tests skipped"
else

newcase
run bash "$RMRUN" --out @OUT@
rc_is 2 "no args: usage error"
out_has "Usage:" "no args: prints usage"

newcase
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
export HOST_CLEANUP_EUID=0
mkdir -p "$CASE/plain"
ln -s "$CASE/rr/r1" "$CASE/linkrunner"
for bad in "relative/path" "/" "$CASE/rr" "$CASE/rr/" "$CASE/plain" "$CASE/linkrunner" "$CASE/nonexistent" "$CASE/rr/../rr/r1" "$CASE/rr/*"; do
  run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$bad"
  rc_is 2 "refuses '${bad#"$CASE"/}'"
  no_destructive "refusal of '${bad#"$CASE"/}' does nothing"
done
exists "$CASE/rr/r1" "runner dir survives all refusals"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1" "$CASE/plain"
rc_is 2 "one bad folder among good ones refuses the whole run"
exists "$CASE/rr/r1" "good folder untouched when another is refused"
no_destructive "mixed good/bad does nothing"

echo "--- remove-runners: runner dir location guards ---"
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr" 1 root
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr"
rc_is 2 "the runner root itself (holding a .runner) is refused"
out_has "runner root itself" "runner root itself: says why"
no_destructive "runner root itself: nothing destructive"
exists "$CASE/rr/.runner" "runner root itself: .runner untouched"

newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1/sub" 2 sub actions.runner.acme-app.sub.service
mk_runner "$CASE/rr/r1" 1 r1
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1/sub"
rc_is 2 "a grandchild of the runner root is refused"
out_has "not a direct child" "grandchild: says why"
no_destructive "grandchild: nothing destructive"
exists "$CASE/rr/r1/sub" "grandchild survives"

newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/outside/r9" 9 r9 actions.runner.acme-app.r9.service
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/outside/r9"
rc_is 2 "a dir outside the runner root is refused"
out_has "not a direct child" "outside dir: says why"
no_destructive "outside dir: nothing destructive"
exists "$CASE/outside/r9" "outside dir survives"

newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
ln -s "$CASE/rr" "$CASE/rrlink"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rrlink/r1"
rc_is 2 "a symlinked path component is refused"
out_has "symlink" "symlinked component: says why"
no_destructive "symlinked component: nothing destructive"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rrlink" "$CASE/rrlink/r1"
rc_is 2 "a symlinked --runner-root path in the dir is refused too"
exists "$CASE/rr/r1" "symlinked component: runner dir survives"

echo "--- remove-runners: dry run and root gate ---"
newcase
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
run bash "$RMRUN" --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 0 "dry run exits 0"
no_destructive "dry run: no systemctl stop/disable, no rm"
out_has "would run: systemctl stop -- $UNIT" "dry run prints the stop plan"
out_has "gh api -X DELETE repos/acme/app/actions/runners/42" "dry run prints the gh DELETE line"
out_has "(dry run: nothing was changed)" "dry run says nothing changed"
exists "$CASE/rr/r1" "dry run keeps the dir"
exists "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT" "dry run keeps the unit file"

run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 2 "--apply without root refused"
no_destructive "--apply without root does nothing"
exists "$CASE/rr/r1" "--apply without root keeps the dir"

echo "--- remove-runners: apply as root ---"
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
mkdir -p "$CASE/rr/r1/_work"
printf '%s\n' "tail -f $CASE/rr/r1/bin/Runner.Worker" "grep $CASE/rr/r1/bin/Runner.Worker x" "/usr/bin/other arg" > "$FIX/ps_args"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 0 "apply as root exits 0 (a decoy mentioning the worker path is not a busy runner)"
calls_has "systemctl stop -- $UNIT" "stops the unit (with --)"
calls_has "systemctl disable -- $UNIT" "disables the unit (with --)"
calls_has "rm -f -- $HOST_CLEANUP_SYSTEMD_DIR/$UNIT" "deletes the unit file from the systemd dir"
gone "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT" "unit file is gone"
gone "$CASE/rr/r1" "runner dir is removed"
if [ "$(grep -c '^systemctl daemon-reload' "$CALLS")" -eq 1 ]; then ok "daemon-reload exactly once"; else fail "daemon-reload exactly once"; fi
out_has "runner: name=r1 agentId=42 url=https://github.com/acme/app" "BOM-prefixed .runner parsed"
out_has "gh api -X DELETE repos/acme/app/actions/runners/42" "prints the literal gh DELETE line"
out_has "busy=" "prints the busy check line"
if awk '/^systemctl stop/ { s = NR } /^systemctl disable/ { d = NR } /^systemctl daemon-reload/ { r = NR } /^rm -rf/ { x = NR } END { exit !(s < d && d < r && r < x) }' "$CALLS"; then ok "order: stop, disable, daemon-reload, rm -rf"; else fail "order: stop, disable, daemon-reload, rm -rf"; fi

echo "--- remove-runners: multiple dirs ---"
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
mk_runner "$CASE/rr/r2" 43 r2 actions.runner.acme-app.r2.service
mk_runner "$CASE/rr/r3" 44 r3
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1" "$CASE/rr/r2" "$CASE/rr/r3"
rc_is 0 "multiple dirs exit 0"
if [ "$(grep -c '^gh api -X DELETE ' "$OUTF")" -eq 3 ]; then ok "one gh DELETE line per dir"; else fail "one gh DELETE line per dir (got $(grep -c '^gh api -X DELETE ' "$OUTF"))"; fi
out_has "gh api -X DELETE repos/acme/app/actions/runners/43" "second runner's gh line"
out_has "gh api -X DELETE repos/acme/app/actions/runners/44" "unit-less runner's gh line"
out_has "no .service file" "runner without .service is handled"
gone "$CASE/rr/r1" "r1 removed"
gone "$CASE/rr/r2" "r2 removed"
gone "$CASE/rr/r3" "r3 removed"
if [ "$(grep -c '^systemctl daemon-reload' "$CALLS")" -eq 1 ]; then ok "daemon-reload once for several dirs"; else fail "daemon-reload once for several dirs"; fi

echo "--- remove-runners: busy runner ---"
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
echo "$CASE/rr/r1/bin/Runner.Worker spawnclient 1 2" > "$FIX/ps_args"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 1 "busy runner: exit 1"
out_has "SKIPPED" "busy runner is skipped"
exists "$CASE/rr/r1" "busy runner keeps its dir"
exists "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT" "busy runner keeps its unit file"
calls_lacks "systemctl stop" "busy runner: no stop"
no_destructive "busy runner: nothing destructive"
out_lacks "gh api -X DELETE" "busy runner gets no gh DELETE line"

echo "--- remove-runners: stop failures and dead runners ---"
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
echo 1 > "$FIX/stop_rc"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 1 "failed stop: exit 1"
exists "$CASE/rr/r1" "failed stop keeps the dir"
out_lacks "gh api -X DELETE" "failed stop gets no gh DELETE line"

# dead runner: systemctl stop exits 5 (not loaded) and the unit file is gone
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
"$REAL_RM" -f "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT"
echo 5 > "$FIX/stop_rc"
echo 1 > "$FIX/disable_rc"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 0 "dead runner (stop exit 5, unit file gone): exit 0"
gone "$CASE/rr/r1" "dead runner: the dir is still removed"
out_has "not loaded" "dead runner: says the unit is not loaded"
calls_has "rm -rf --one-file-system -- $CASE/rr/r1" "dead runner: rm -rf ran"
calls_lacks "daemon-reload" "dead runner: no daemon-reload without a unit file"
out_has "gh api -X DELETE repos/acme/app/actions/runners/42" "dead runner: gh DELETE line printed"

# dead runner whose unit file still exists: file deleted, reload once
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
echo 5 > "$FIX/stop_rc"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 0 "stop exit 5 with the unit file present: exit 0"
gone "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT" "stop exit 5: the unit file is deleted"
gone "$CASE/rr/r1" "stop exit 5: the dir is removed"
calls_has "systemctl daemon-reload" "stop exit 5: daemon-reload runs"

# a different stop failure keeps the dir, even when the unit file is gone
for src in 1 3 4; do
  newcase
  export HOST_CLEANUP_EUID=0
  mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
  "$REAL_RM" -f "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT"
  echo "$src" > "$FIX/stop_rc"
  run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
  rc_is 1 "stop exit $src (not exit 5): run exits 1"
  exists "$CASE/rr/r1" "stop exit $src: the dir is kept"
  calls_lacks "rm -rf" "stop exit $src: no rm -rf"
  out_lacks "gh api -X DELETE" "stop exit $src: no gh DELETE line"
done

# stop works but disable fails while the unit file is still there: keep the dir
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
echo 1 > "$FIX/disable_rc"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 1 "failed disable with the unit file present: exit 1"
exists "$CASE/rr/r1" "failed disable keeps the dir"
exists "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT" "failed disable keeps the unit file"

echo "--- remove-runners: unit ownership ---"
newcase
export HOST_CLEANUP_EUID=0
# name, expected message
unit_refused() { # unit_refused LABEL UNITNAME MSG [JSON]
  local label="$1" unit="$2" msg="$3" json="${4:-}"
  mkdir -p "$CASE/rr/r1/bin"
  if [ -n "$json" ]; then mk_runner_json "$CASE/rr/r1" "$json"; else mk_runner "$CASE/rr/r1" 42 r1; fi
  printf '%s\n' "$unit" > "$CASE/rr/r1/.service"
  : > "$HOST_CLEANUP_SYSTEMD_DIR/other.service"
  run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
  rc_is 2 "$label: refused with exit 2"
  out_has "$msg" "$label: says why"
  no_destructive "$label: nothing destructive"
  no_calls "$label: no tool called at all"
  exists "$CASE/rr/r1" "$label: dir kept"
  exists "$HOST_CLEANUP_SYSTEMD_DIR/other.service" "$label: foreign unit file kept"
}
unit_refused "another runner's unit (other name)" actions.runner.acme-app.other.service "does not belong"
unit_refused "unit of another repo" actions.runner.acme-other.r1.service "does not belong"
unit_refused "unit of another owner" actions.runner.evil-app.r1.service "does not belong"
unit_refused "repo-style unit for an org runner" actions.runner.acme-app.r1.service "does not belong" \
  '{"agentId":7,"agentName":"r1","gitHubUrl":"https://github.com/acme"}'
unit_refused "plain other.service" other.service "unexpected unit name"
unit_refused "path in the unit name" "actions.runner.x/../y.service" "unexpected unit name"
unit_refused "dots in the unit name" "actions.runner.acme-app..r1.service" "unexpected unit name"
unit_refused "unit with a shell metacharacter" 'actions.runner.acme-app.r1;x.service' "unexpected unit name"
# org runner with the right unit passes
newcase
export HOST_CLEANUP_EUID=0
mk_runner_json "$CASE/rr/r1" '{"agentId":7,"agentName":"r1","gitHubUrl":"https://github.com/acme"}'
echo actions.runner.acme.r1.service > "$CASE/rr/r1/.service"
mk_unitfile actions.runner.acme.r1.service "$CASE/rr/r1"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 0 "org runner with the matching unit is accepted"
gone "$CASE/rr/r1" "org runner removed"

echo "--- remove-runners: unit file must run the folder ---"
unitfile_refused() { # unitfile_refused LABEL CONTENT
  newcase
  export HOST_CLEANUP_EUID=0
  mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
  printf '%s\n' "$2" > "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT"
  run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
  rc_is 2 "$1: refused with exit 2"
  out_has "does not name this folder" "$1: says why"
  no_calls "$1: no tool called (systemctl stop never ran)"
  exists "$CASE/rr/r1" "$1: dir kept"
  exists "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT" "$1: unit file kept"
}
unitfile_refused "unit file runs another folder" "$(printf '[Service]\nExecStart=%s/rr/r2/runsvc.sh\nWorkingDirectory=%s/rr/r2' "$CASE" "$CASE")"
unitfile_refused "unit file runs a sibling with a longer name" "$(printf '[Service]\nExecStart=%s/rr/r10/runsvc.sh\nWorkingDirectory=%s/rr/r10' "$CASE" "$CASE")"
unitfile_refused "empty unit file" ""
unitfile_refused "folder only in a comment" "$(printf '# %s/rr/r1\nDescription=%s/rr/r1' "$CASE" "$CASE")"
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
printf '[Service]\nWorkingDirectory=%s/rr/r1\n' "$CASE" > "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 0 "unit file with only a matching WorkingDirectory= is accepted"
gone "$CASE/rr/r1" "matching WorkingDirectory=: dir removed"
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
printf '[Service]\nExecStart=-"%s/rr/r1/runsvc.sh"\n' "$CASE" > "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 0 "unit file with only a matching (prefixed, quoted) ExecStart= is accepted"
calls_has "systemctl stop -- $UNIT" "matching ExecStart=: the unit is stopped"
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
mk_unitfile real.service "$CASE/rr/r1"
"$REAL_RM" -f "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT"
ln -s "$HOST_CLEANUP_SYSTEMD_DIR/real.service" "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 2 "symlinked unit file in the systemd dir is refused"
no_calls "symlinked unit file: no tool called"
exists "$CASE/rr/r1" "symlinked unit file: dir kept"
# one bad runner refuses the whole run, even with a good one first
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
mk_runner "$CASE/rr/r2" 43 r2 actions.runner.acme-app.r2.service
mk_unitfile actions.runner.acme-app.r2.service "$CASE/rr/r1"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1" "$CASE/rr/r2"
rc_is 2 "unit file mismatch on the second runner refuses the whole run"
no_calls "whole-run unit refusal: no tool called"
exists "$CASE/rr/r1" "whole-run unit refusal: first runner kept"

echo "--- remove-runners: symlinked or odd .runner/.service ---"
newcase
export HOST_CLEANUP_EUID=0
printf '{"agentId":99,"agentName":"SECRETNAME","gitHubUrl":"https://github.com/sec/ret"}\n' > "$CASE/secret.json"
printf 'SECRETSERVICE-content\n' > "$CASE/secret.service"
mkdir -p "$CASE/rr/r1/bin"
ln -s "$CASE/secret.json" "$CASE/rr/r1/.runner"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 2 "symlinked .runner refused"
out_lacks "SECRETNAME" "symlinked .runner: its content is not in the output"
no_destructive "symlinked .runner: nothing destructive"
exists "$CASE/rr/r1" "symlinked .runner: dir kept"
newcase
export HOST_CLEANUP_EUID=0
printf 'SECRETSERVICE-content\n' > "$CASE/secret.service"
mk_runner "$CASE/rr/r1" 42 r1
ln -s "$CASE/secret.service" "$CASE/rr/r1/.service"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 2 "symlinked .service refused"
out_lacks "SECRETSERVICE" "symlinked .service: its content is not in the output"
no_destructive "symlinked .service: nothing destructive"
exists "$CASE/rr/r1" "symlinked .service: dir kept"
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1
printf 'SECRETSERVICE-content\n' > "$CASE/rr/r1/.service"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 2 "regular .service with an unexpected name refused"
out_lacks "SECRETSERVICE" "unexpected .service content is not echoed"
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1
mkdir "$CASE/rr/r1/.service"
run bash "$RMRUN" --apply --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 2 ".service that is a directory refused"
no_destructive ".service directory: nothing destructive"

echo "--- remove-runners: malicious or malformed .runner ---"
newcase
export HOST_CLEANUP_EUID=0
BAD_LABELS=(
  "command substitution in gitHubUrl"
  "foreign host in gitHubUrl"
  "GitHub Enterprise host in gitHubUrl"
  "github.com as a subdomain prefix"
  "non-numeric agentId"
  "agentId with a command"
  "agentName with spaces and a command"
  "agentName with a slash"
  "gitHubUrl with a query"
  "missing agentId"
)
# shellcheck disable=SC2016  # the $(...) is literal test data
BAD_JSON=(
  '{"agentId":1,"agentName":"r1","gitHubUrl":"https://github.com/x/$(touch PWNED)"}'
  '{"agentId":1,"agentName":"r1","gitHubUrl":"https://evil.com/a/b"}'
  '{"agentId":1,"agentName":"r1","gitHubUrl":"https://github.corp.example.com/a/b"}'
  '{"agentId":1,"agentName":"r1","gitHubUrl":"https://github.com.evil.com/a/b"}'
  '{"agentId":"abc","agentName":"r1","gitHubUrl":"https://github.com/a/b"}'
  '{"agentId":"1;touch PWNED","agentName":"r1","gitHubUrl":"https://github.com/a/b"}'
  '{"agentId":1,"agentName":"r1 $(touch PWNED)","gitHubUrl":"https://github.com/a/b"}'
  '{"agentId":1,"agentName":"a/b","gitHubUrl":"https://github.com/a/b"}'
  '{"agentId":1,"agentName":"r1","gitHubUrl":"https://github.com/a/b?x=1"}'
  '{"agentName":"r1","gitHubUrl":"https://github.com/a/b"}'
)
i=0
while [ "$i" -lt "${#BAD_JSON[@]}" ]; do
  mk_runner_json "$CASE/rr/b$i" "${BAD_JSON[$i]}"
  run bash "$RMRUN" --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/b$i"
  rc_is 2 "${BAD_LABELS[$i]}: refused with exit 2"
  out_lacks "gh api" "${BAD_LABELS[$i]}: no gh line printed"
  no_calls "${BAD_LABELS[$i]}: no tool called"
  gone "$CASE/cwd/PWNED" "${BAD_LABELS[$i]}: no PWNED in cwd"
  gone "$CASE/PWNED" "${BAD_LABELS[$i]}: no PWNED in the case dir"
  i=$((i + 1))
done

echo "--- remove-runners: printed gh lines are shell-quoted ---"
eval_gh_lines() { # run every "gh ..." line from $OUTF in a subshell against the recording stub
  local line
  : > "$GHLOG"
  while IFS= read -r line; do
    ( cd "$CASE/cwd" && PATH="$GHBIN:$CORE" && eval "$line" ) >/dev/null 2>&1
  done < <(grep '^gh ' "$OUTF")
}
newcase
mk_runner_json "$CASE/rr/org1" '{"agentId":7,"agentName":"r1","gitHubUrl":"https://github.com/acme"}'
echo actions.runner.acme.r1.service > "$CASE/rr/org1/.service"
mk_runner "$CASE/rr/r2" 42 r2
run bash "$RMRUN" --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/org1" "$CASE/rr/r2"
rc_is 0 "org + repo runners: dry run exits 0"
out_has "gh api orgs/acme/actions/runners --paginate --jq" "org runner: scope orgs/acme in the busy check"
out_has "gh api -X DELETE orgs/acme/actions/runners/7" "org runner: orgs/OWNER/actions/runners/ID DELETE line"
out_has "gh api -X DELETE repos/acme/app/actions/runners/42" "repo runner: repos/OWNER/REPO/actions/runners/ID DELETE line"
eval_gh_lines
cat > "$CASE/expected-argv" <<'ARGV'
[api]
[orgs/acme/actions/runners]
[--paginate]
[--jq]
[.runners[] | select(.id == 7) | "\(.id) \(.name) \(.status) busy=\(.busy)"]
--
[api]
[-X]
[DELETE]
[orgs/acme/actions/runners/7]
--
[api]
[repos/acme/app/actions/runners]
[--paginate]
[--jq]
[.runners[] | select(.id == 42) | "\(.id) \(.name) \(.status) busy=\(.busy)"]
--
[api]
[-X]
[DELETE]
[repos/acme/app/actions/runners/42]
--
ARGV
if diff "$CASE/expected-argv" "$GHLOG" >/dev/null 2>&1; then ok "eval of the printed lines gives exactly the expected gh argv"; else fail "eval of the printed lines gives a different argv: $(tr '\n' ' ' < "$GHLOG")"; fi
gone "$CASE/cwd/PWNED" "evaluating the printed lines created no PWNED file"

echo "--- remove-runners: --out and stdin ---"
newcase
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
BLOCK_STDIN=1 RUN_LIMIT=15 run bash "$RMRUN" --out @OUT@ --runner-root "$CASE/rr" "$CASE/rr/r1"
if [ "$RC" -ne 143 ]; then ok "remove-runners never reads stdin"; else fail "remove-runners hung reading stdin"; fi
fi

# =================================================================
echo "=== triage.sh ==="
newcase
export HOST_CLEANUP_UNAME=Darwin
run bash "$TRIAGE"
rc_is 0 "non-Linux exits 0"
out_has "Nothing to do" "non-Linux prints a note"
no_destructive "non-Linux: nothing destructive"

newcase
export HOST_CLEANUP_UNAME=Linux
mkdir -p "$CASE/proc/123"
printf 'Name:\tnode\nPPid:\t1\nUid:\t1000\t1000\t1000\t1000\nVmSwap:\t   5000 kB\n' > "$CASE/proc/123/status"
echo "999 1 200000 runneru node $CASE/rr/r1/bin/x" > "$FIX/ps_etimes"
run bash "$TRIAGE" --runner-root "$CASE/rr"
rc_is 0 "triage on a fake Linux host exits 0"
out_has "pid 123" "triage lists the swap user from the fake proc dir"
out_has "$CASE/rr/r1" "triage groups leaked processes by runner folder"
out_has "sudo bash" "triage tells the owner to run host-report with sudo"
out_has "host-report.sh" "triage names host-report.sh"
no_destructive "triage is read-only"
BLOCK_STDIN=1 RUN_LIMIT=15 run bash "$TRIAGE" --runner-root "$CASE/rr"
if [ "$RC" -ne 143 ]; then ok "triage never reads stdin"; else fail "triage hung reading stdin"; fi
run bash "$TRIAGE" --bogus
rc_is 2 "triage: unknown argument exits 2"

# =================================================================
echo "=== all runs ==="
for forbidden in "docker volume prune" "docker system prune" "--volumes"; do
  if grep -qF -- "$forbidden" "$ALLCALLS"; then fail "no run ever called: $forbidden"; else ok "no run ever called: $forbidden"; fi
done
if grep -qF "docker image prune" "$ALLCALLS"; then ok "sanity: docker image prune was exercised in some run"; else fail "sanity: docker image prune was exercised in some run"; fi
for t in "sudo " "chown "; do
  if grep -qF -- "$t" "$ALLCALLS"; then fail "no run ever called: $t"; else ok "no run ever called: $t"; fi
done

echo "=== shellcheck ==="
SC="${SHELLCHECK:-$(command -v shellcheck || true)}"
if [ -n "$SC" ]; then
  if "$SC" "$SELF"; then ok "shellcheck passes on this test file"; else fail "shellcheck passes on this test file"; fi
else
  echo "SKIP: shellcheck not installed"
fi

echo
echo "Passed: $PASS  Failed: $FAIL"
[ "$FAIL" -eq 0 ]
