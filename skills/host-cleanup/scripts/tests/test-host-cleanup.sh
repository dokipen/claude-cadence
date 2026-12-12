#!/usr/bin/env bash
# Tests for the host-cleanup skill scripts (triage.sh, host-report.sh,
# host-cleanup.sh, remove-runners.sh). Every external tool that could change
# the host or that differs between GNU and BSD (docker, pacman, paccache,
# apt-get, journalctl, systemctl, pkill, pgrep, btrfs, findmnt, lsof, timeout,
# swapon/swapoff, rm, ps, free) is a PATH stub in a throwaway mktemp dir that
# logs each call to $CALLS. Destructive stubs only log (the rm stub deletes
# only paths under the mktemp root). No test runs sudo or signals a process.
# Run from any directory:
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

ROOT="$(mktemp -d)"
export REAL_RM
REAL_RM="$(command -v rm)"
trap 'exec 7>&-; "$REAL_RM" -rf "$ROOT"' EXIT
BIN="$ROOT/bin"
PMBIN="$ROOT/bin-pacman"
PCBIN="$ROOT/bin-paccache"
APTBIN="$ROOT/bin-apt"
mkdir -p "$BIN" "$PMBIN" "$PCBIN" "$APTBIN"
export CALLS="$ROOT/calls"
ALLCALLS="$ROOT/allcalls"
OUTF="$ROOT/out.txt"
: > "$CALLS"
: > "$ALLCALLS"
RUN_LIMIT=60

unset SUDO_UID SUDO_GID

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
esac
exit 0
STUB

stub "$BIN" pgrep <<'STUB'
echo "pgrep $*" >> "$CALLS"
case " $* " in
  *" --help "*)
    if [ -f "$FIX/pgrep_nohelp" ]; then echo "usage: pgrep [options] pattern"; else echo "usage: pgrep -O, --older <secs>"; fi
    exit 0 ;;
  *" -c "*) if [ -f "$FIX/pgrep_count" ]; then cat "$FIX/pgrep_count"; else echo 0; fi; exit 0 ;;
esac
exit 1
STUB

stub "$BIN" pkill <<'STUB'
echo "pkill $*" >> "$CALLS"
if [ -f "$FIX/pkill_rc" ]; then exit "$(cat "$FIX/pkill_rc")"; fi
exit 0
STUB

stub "$BIN" swapoff <<'STUB'
echo "swapoff $*" >> "$CALLS"
exit 0
STUB
stub "$BIN" swapon <<'STUB'
echo "swapon $*" >> "$CALLS"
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

stub "$BIN" lsof <<'STUB'
echo "lsof $*" >> "$CALLS"
[ -f "$FIX/lsof" ] && cat "$FIX/lsof"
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

ORIG_PATH="$PATH"
export PATH="$BIN:$PMBIN:$ORIG_PATH"

mkfifo "$ROOT/fifo"
exec 7<>"$ROOT/fifo"

# ---------------------------------------------------------------- helpers
RC=0
# run CMD...: run with stdout+stderr in $OUTF, stdin from /dev/null (or an
# open pipe that never delivers data when BLOCK_STDIN is set), a watchdog
# that kills a hung script, and calls appended to $ALLCALLS.
run() {
  local pid
  : > "$CALLS"
  if [ -n "${BLOCK_STDIN:-}" ]; then
    "$@" <&7 >"$OUTF" 2>&1 &
  else
    "$@" </dev/null >"$OUTF" 2>&1 &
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
  PATH="$BIN:$PMBIN:$ORIG_PATH"
  : > "$CALLS"
  cd "$CASE/cwd" || exit 1
}

out_has()   { if grep -qF -- "$1" "$OUTF"; then ok "$2"; else fail "$2 (output lacks: $1)"; fi; }
out_lacks() { if grep -qF -- "$1" "$OUTF"; then fail "$2 (output has: $1)"; else ok "$2"; fi; }
out_re()    { if grep -qE -- "$1" "$OUTF"; then ok "$2"; else fail "$2 (output lacks regex: $1)"; fi; }
calls_has()   { if grep -qF -- "$1" "$CALLS"; then ok "$2"; else fail "$2 (calls lack: $1)"; fi; }
calls_lacks() { if grep -qF -- "$1" "$CALLS"; then fail "$2 (calls have: $1)"; else ok "$2"; fi; }
rc_is() { if [ "$RC" -eq "$1" ]; then ok "$2"; else fail "$2 (exit $RC, wanted $1)"; fi; }
exists() { if [ -e "$1" ] || [ -L "$1" ]; then ok "$2"; else fail "$2 (missing: $1)"; fi; }
gone()   { if [ -e "$1" ] || [ -L "$1" ]; then fail "$2 (still there: $1)"; else ok "$2"; fi; }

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
  touch -t "$OLD" "$HOST_CLEANUP_TMP_DIR/flutter_tools.old" "$HOST_CLEANUP_TMP_DIR/other.old" \
    "$CASE/keep/target" "$HOST_CLEANUP_TMP_DIR/flutter_tools.file"
}

# =================================================================
echo "=== host-cleanup.sh: dry run ==="
newcase
mk_flutter
printf 'MemAvailable: 1000000 kB\nSwapTotal: 2000000 kB\nSwapFree: 1500000 kB\n' > "$HOST_CLEANUP_MEMINFO"
echo 3 > "$FIX/pgrep_count"
echo btrfs > "$FIX/fstype"
run bash "$CLEAN" --out "$CASE/o.txt" --kill-pattern foo/bar --swap-reset --btrfs-balance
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
run bash "$CLEAN" --apply --out "$CASE/o.txt"
rc_is 2 "--apply without root exits 2"
no_destructive "--apply without root does nothing"
if [ ! -s "$CALLS" ]; then ok "--apply without root calls no tool at all"; else fail "--apply without root calls a tool: $(head -n 1 "$CALLS")"; fi
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.old" "--apply without root deletes nothing"
out_has "needs root" "--apply without root explains why"
gone "$CASE/o.txt" "--apply without root writes no output file"

echo "=== host-cleanup.sh: --apply as root ==="
newcase
mk_flutter
export HOST_CLEANUP_EUID=0
run bash "$CLEAN" --apply --out "$CASE/o.txt"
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
run bash "$CLEAN" --apply --out "$CASE/o.txt" --tmp-age-hours 1000000
rc_is 0 "huge --tmp-age-hours run exits 0"
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.old" "--tmp-age-hours threshold is honoured (young enough dir kept)"
run bash "$CLEAN" --out "$CASE/o.txt" --tmp-age-hours 0
rc_is 2 "--tmp-age-hours 0 is refused"
run bash "$CLEAN" --out "$CASE/o.txt" --tmp-age-hours abc
rc_is 2 "--tmp-age-hours non-numeric is refused"

echo "=== host-cleanup.sh: package managers ==="
newcase
export HOST_CLEANUP_EUID=0
PATH="$BIN:$PCBIN:$PMBIN:$ORIG_PATH"
run bash "$CLEAN" --apply --out "$CASE/o.txt"
calls_has "paccache -rk1" "paccache present: uses paccache -rk1"
calls_lacks "pacman -Sc" "paccache present: no pacman -Sc"
newcase
export HOST_CLEANUP_EUID=0
PATH="$BIN:$APTBIN:$ORIG_PATH"
run bash "$CLEAN" --apply --out "$CASE/o.txt"
calls_has "apt-get clean" "apt host: runs apt-get clean"

echo "=== host-cleanup.sh: --kill-pattern ==="
newcase
export HOST_CLEANUP_EUID=0
echo 0 > "$FIX/pgrep_count"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --kill-pattern foo/bar --kill-age 7200 --kill-user runneru
rc_is 0 "kill: clean kill exits 0"
calls_has "pkill -TERM -u runneru -f -O 7200 -- foo/bar" "kill: SIGTERM with user, pattern and -O kill age"
calls_has "pkill -KILL -u runneru -f -O 7200 -- foo/bar" "kill: SIGKILL with user, pattern and -O kill age"
if awk '/^pkill -TERM/ { t = NR } /^pkill -KILL/ { k = NR } END { exit !(t && k && t < k) }' "$CALLS"; then ok "kill: TERM comes before KILL"; else fail "kill: TERM comes before KILL"; fi
out_has "remaining: 0" "kill: reports zero remaining"
out_re '^kill +OK' "kill: summary OK"

newcase
export HOST_CLEANUP_EUID=0
echo 2 > "$FIX/pgrep_count"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --kill-pattern foo/bar
rc_is 1 "kill: survivors make the run exit 1"
out_has "remaining: 2" "kill: reports the remaining pgrep count"
out_re '^kill +FAILED' "kill: summary FAILED when processes survive"
calls_has "-O 86400 -- foo/bar" "kill: default age is 86400"
calls_has "pkill -TERM -u github-runner" "kill: default user is github-runner"

newcase
export HOST_CLEANUP_EUID=0
echo 1 > "$FIX/pkill_rc"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --kill-pattern foo/bar
rc_is 0 "kill: nothing matched (pkill rc 1) is not an error"
calls_lacks "pkill -KILL" "kill: no SIGKILL when SIGTERM matched nothing"

newcase
export HOST_CLEANUP_EUID=0
run bash "$CLEAN" --apply --out "$CASE/o.txt" --kill-pattern a/b --kill-pattern c/d
calls_has "pkill -TERM -u github-runner -f -O 86400 -- a/b" "kill: first of repeated patterns"
calls_has "pkill -TERM -u github-runner -f -O 86400 -- c/d" "kill: second of repeated patterns"

newcase
run bash "$CLEAN" --out "$CASE/o.txt" --kill-pattern foo/bar
rc_is 0 "kill dry run exits 0"
calls_lacks "pkill" "kill dry run does not call pkill"
out_has "would run: pkill -TERM" "kill dry run prints TERM plan"
out_has "would run (after 0s, for survivors): pkill -KILL" "kill dry run prints KILL plan"

newcase
export HOST_CLEANUP_EUID=0
: > "$FIX/pgrep_nohelp"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --kill-pattern foo/bar
rc_is 1 "kill: pgrep without --older fails the step"
calls_lacks "pkill" "kill: refuses to kill without an age filter"
out_has "refusing to kill without an age filter" "kill: explains the refusal"

newcase
export HOST_CLEANUP_EUID=0
run bash "$CLEAN" --apply --out "$CASE/o.txt" --kill-pattern foo/bar --kill-age 3599
rc_is 2 "--kill-age 3599 refused"
no_destructive "--kill-age below 3600 does nothing"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --kill-pattern foo/bar --kill-age 3600
rc_is 0 "--kill-age 3600 accepted"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --kill-pattern foo/bar --kill-age soon
rc_is 2 "--kill-age non-numeric refused"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --kill-pattern ""
rc_is 2 "empty --kill-pattern refused"
no_destructive "empty --kill-pattern does nothing"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --kill-pattern "$(printf 'a\nb')"
rc_is 2 "multi-line --kill-pattern refused"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --kill-pattern foo/bar --kill-user ""
rc_is 2 "empty --kill-user refused"

echo "=== host-cleanup.sh: --swap-reset ==="
newcase
export HOST_CLEANUP_EUID=0
printf 'MemAvailable: 1000000 kB\nSwapTotal: 2000000 kB\nSwapFree: 1500000 kB\n' > "$HOST_CLEANUP_MEMINFO"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --swap-reset
rc_is 0 "swap: enough RAM exits 0"
calls_has "swapoff -a" "swap: swapoff -a when MemAvailable > swap used"
calls_has "swapon -a" "swap: swapon -a when MemAvailable > swap used"
out_re '^swap-reset +OK' "swap: summary OK"

newcase
export HOST_CLEANUP_EUID=0
printf 'MemAvailable: 100000 kB\nSwapTotal: 2000000 kB\nSwapFree: 1500000 kB\n' > "$HOST_CLEANUP_MEMINFO"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --swap-reset
rc_is 0 "swap: low RAM exits 0"
calls_lacks "swapoff" "swap: skipped when MemAvailable < swap used"
out_re '^swap-reset +SKIPPED' "swap: summary SKIPPED when RAM is short"

newcase
export HOST_CLEANUP_EUID=0
printf 'MemAvailable: 500000 kB\nSwapTotal: 2000000 kB\nSwapFree: 1500000 kB\n' > "$HOST_CLEANUP_MEMINFO"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --swap-reset
calls_lacks "swapoff" "swap: skipped when MemAvailable == swap used"

newcase
export HOST_CLEANUP_EUID=0
printf 'MemAvailable: 500000 kB\nSwapTotal: 2000000 kB\nSwapFree: 2000000 kB\n' > "$HOST_CLEANUP_MEMINFO"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --swap-reset
calls_lacks "swapoff" "swap: nothing to do when swap is empty"

newcase
export HOST_CLEANUP_EUID=0
run bash "$CLEAN" --apply --out "$CASE/o.txt" --swap-reset
rc_is 1 "swap: unreadable meminfo fails the step"
calls_lacks "swapoff" "swap: unreadable meminfo does not swapoff"

echo "=== host-cleanup.sh: --btrfs-balance ==="
newcase
export HOST_CLEANUP_EUID=0
echo btrfs > "$FIX/fstype"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --btrfs-balance
calls_has "btrfs balance start -dusage=10 $HOST_CLEANUP_ROOT" "balance runs on a btrfs root"
newcase
export HOST_CLEANUP_EUID=0
run bash "$CLEAN" --apply --out "$CASE/o.txt" --btrfs-balance
calls_lacks "btrfs balance" "balance skipped on a non-btrfs root"

echo "=== host-cleanup.sh: --skip-* ==="
newcase
export HOST_CLEANUP_EUID=0
mk_flutter
run bash "$CLEAN" --apply --out "$CASE/o.txt" --skip-docker
calls_lacks "docker" "--skip-docker: no docker call"
out_re '^docker +SKIPPED' "--skip-docker: summary SKIPPED"
calls_has "journalctl --vacuum" "--skip-docker leaves other steps running"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --skip-packages
calls_lacks "pacman" "--skip-packages: no pacman call"
out_re '^packages +SKIPPED' "--skip-packages: summary SKIPPED"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --skip-journal
calls_lacks "journalctl --vacuum" "--skip-journal: no vacuum"
out_re '^journal +SKIPPED' "--skip-journal: summary SKIPPED"
mk_flutter
run bash "$CLEAN" --apply --out "$CASE/o.txt" --skip-tmp
calls_lacks "rm " "--skip-tmp: no rm"
exists "$HOST_CLEANUP_TMP_DIR/flutter_tools.old" "--skip-tmp: stale dir kept"
out_re '^tmp +SKIPPED' "--skip-tmp: summary SKIPPED"
run bash "$CLEAN" --apply --out "$CASE/o.txt" --skip-docker --skip-packages --skip-journal --skip-tmp
no_destructive "all --skip-* flags: nothing destructive runs"

echo "=== host-cleanup.sh: --out and stdin ==="
newcase
run bash "$CLEAN" --out "$CASE/saved.txt"
exists "$CASE/saved.txt" "--out file is written"
if grep -q '===== Summary =====' "$CASE/saved.txt" && grep -q 'Output saved to' "$CASE/saved.txt"; then ok "--out file contains the summary"; else fail "--out file contains the summary"; fi
run bash "$CLEAN"
rc_is 0 "default --out run exits 0"
if ls "$CASE/cwd"/host-cleanup-*.txt >/dev/null 2>&1; then ok "default --out lands in ./host-cleanup-<ts>.txt"; else fail "default --out lands in ./host-cleanup-<ts>.txt"; fi

newcase
: > "$CASE/target"
ln -s "$CASE/target" "$CASE/link.txt"
run bash "$CLEAN" --out "$CASE/link.txt"
rc_is 1 "symlinked --out refused with exit 1"
if [ ! -s "$CASE/target" ]; then ok "symlinked --out target not written"; else fail "symlinked --out target not written"; fi
no_destructive "symlinked --out does nothing"

newcase
export HOST_CLEANUP_EUID=0
mk_flutter
BLOCK_STDIN=1 RUN_LIMIT=60 run bash "$CLEAN" --apply --out "$CASE/o.txt" --kill-pattern foo/bar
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
LSOF
run bash "$REPORT" --out "$CASE/rep.txt" --runner-root "$CASE/none"
rc_is 0 "report exits 0"
no_destructive "report is read-only (no destructive call in a full run)"
exists "$CASE/rep.txt" "report writes --out"
if grep -q 'Report saved to' "$CASE/rep.txt"; then ok "--out file has the report"; else fail "--out file has the report"; fi
out_has "WARNING: not running as root" "report warns when not root"
out_has "explicit OK" "dangling volumes section says it needs the owner's OK"
out_has "vol1" "dangling volume is listed"
out_has "Skipped 1 memfd entries" "memfd lsof entries are counted"
out_has "123456789 node 200" "real deleted file is listed"
out_lacks "2199023255552" "memfd entry is filtered from the listing"
out_has "count: 1, older than 6h: 0" "flutter_tools.* count reported"
calls_lacks "docker volume prune" "report never prunes volumes"

export HOST_CLEANUP_EUID=0
run bash "$REPORT" --out "$CASE/rep.txt" --runner-root "$CASE/none"
out_lacks "WARNING: not running as root" "no root warning when root"
no_destructive "report as root is read-only"

# runner section: reads .runner with BOM and the unit state
newcase
mkdir -p "$CASE/rr/r1"
printf '\xef\xbb\xbf{"agentId":42,"agentName":"r1","gitHubUrl":"https://github.com/acme/app"}\n' > "$CASE/rr/r1/.runner"
echo actions.runner.acme-app.r1.service > "$CASE/rr/r1/.service"
run bash "$REPORT" --out "$CASE/rep.txt" --runner-root "$CASE/rr"
out_has "runner: name=r1 agentId=42 url=https://github.com/acme/app" "report parses a BOM-prefixed .runner"
out_has "unit: actions.runner.acme-app.r1.service (active)" "report shows the unit state"
out_has "unit file not in $HOST_CLEANUP_SYSTEMD_DIR" "report notes a missing unit file"
no_destructive "runner report is read-only"

# btrfs WARN
newcase
echo btrfs > "$FIX/fstype"
cat > "$FIX/btrfs_usage" <<'B'
Overall:
    Device unallocated:                     500000000
Data,single: Size:100000000000, Used:90000000000 (90.00%)
Metadata,DUP: Size:1073741824, Used:990000000 (92.30%)
B
run bash "$REPORT" --out "$CASE/rep.txt" --runner-root "$CASE/none"
out_has "WARN: btrfs unallocated is nearly 0" "btrfs WARN for low unallocated + high metadata"
no_destructive "btrfs report is read-only"
cat > "$FIX/btrfs_usage" <<'B'
Overall:
    Device unallocated:                     50000000000
Data,single: Size:100000000000, Used:90000000000 (90.00%)
Metadata,DUP: Size:1073741824, Used:400000000 (37.30%)
B
run bash "$REPORT" --out "$CASE/rep.txt" --runner-root "$CASE/none"
out_lacks "WARN:" "no btrfs WARN for healthy output"
out_has "parsed: unallocated" "healthy btrfs output is parsed"
cat > "$FIX/btrfs_usage" <<'B'
Overall:
    Device unallocated:                     500000000
Metadata,DUP: Size:1073741824, Used:400000000 (37.30%)
B
run bash "$REPORT" --out "$CASE/rep.txt" --runner-root "$CASE/none"
out_lacks "WARN:" "no WARN when only unallocated is low"
cat > "$FIX/btrfs_usage" <<'B'
Overall:
    Device unallocated:                     50000000000
Metadata,DUP: Size:1073741824, Used:990000000 (92.30%)
B
run bash "$REPORT" --out "$CASE/rep.txt" --runner-root "$CASE/none"
out_lacks "WARN:" "no WARN when only metadata is high"

newcase
echo ext4 > "$FIX/fstype"
run bash "$REPORT" --out "$CASE/rep.txt" --runner-root "$CASE/none"
out_has "not btrfs" "btrfs section skipped on ext4"
out_lacks "WARN:" "no WARN on ext4"

newcase
: > "$CASE/target"
ln -s "$CASE/target" "$CASE/link.txt"
run bash "$REPORT" --out "$CASE/link.txt"
rc_is 1 "report refuses a symlinked --out"
if [ ! -s "$CASE/target" ]; then ok "report did not write through the symlink"; else fail "report did not write through the symlink"; fi

newcase
BLOCK_STDIN=1 run bash "$REPORT" --out "$CASE/rep.txt" --runner-root "$CASE/none"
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
UNIT=actions.runner.acme-app.r1.service
mk_runner() { # mk_runner DIR ID NAME [UNIT]
  mkdir -p "$1/bin"
  printf '\xef\xbb\xbf{"agentId":%s,"agentName":"%s","gitHubUrl":"https://github.com/acme/app"}\n' "$2" "$3" > "$1/.runner"
  if [ -n "${4:-}" ]; then
    echo "$4" > "$1/.service"
    : > "$HOST_CLEANUP_SYSTEMD_DIR/$4"
  fi
}

newcase
run bash "$RMRUN" --out "$CASE/o.txt"
rc_is 2 "no args: usage error"
out_has "Usage:" "no args: prints usage"

newcase
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
export HOST_CLEANUP_EUID=0
mkdir -p "$CASE/plain"
ln -s "$CASE/rr/r1" "$CASE/linkrunner"
for bad in "relative/path" "/" "$CASE/rr" "$CASE/rr/" "$CASE/plain" "$CASE/linkrunner" "$CASE/nonexistent" "$CASE/rr/../rr/r1" "$CASE/rr/*"; do
  run bash "$RMRUN" --apply --out "$CASE/o.txt" --runner-root "$CASE/rr" "$bad"
  rc_is 2 "refuses '${bad#"$CASE"/}'"
  no_destructive "refusal of '${bad#"$CASE"/}' does nothing"
done
exists "$CASE/rr/r1" "runner dir survives all refusals"
run bash "$RMRUN" --apply --out "$CASE/o.txt" --runner-root "$CASE/rr" "$CASE/rr/r1" "$CASE/plain"
rc_is 2 "one bad folder among good ones refuses the whole run"
exists "$CASE/rr/r1" "good folder untouched when another is refused"
no_destructive "mixed good/bad does nothing"

echo "--- remove-runners: dry run and root gate ---"
newcase
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
run bash "$RMRUN" --out "$CASE/o.txt" --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 0 "dry run exits 0"
no_destructive "dry run: no systemctl stop/disable, no rm"
out_has "would run: systemctl stop $UNIT" "dry run prints the stop plan"
out_has "gh api -X DELETE repos/acme/app/actions/runners/42" "dry run prints the gh DELETE line"
out_has "(dry run: nothing was changed)" "dry run says nothing changed"
exists "$CASE/rr/r1" "dry run keeps the dir"
exists "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT" "dry run keeps the unit file"

run bash "$RMRUN" --apply --out "$CASE/o.txt" --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 2 "--apply without root refused"
no_destructive "--apply without root does nothing"
exists "$CASE/rr/r1" "--apply without root keeps the dir"

echo "--- remove-runners: apply as root ---"
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
mkdir -p "$CASE/rr/r1/_work"
printf '%s\n' "tail -f $CASE/rr/r1/bin/Runner.Worker" "grep $CASE/rr/r1/bin/Runner.Worker x" "/usr/bin/other arg" > "$FIX/ps_args"
run bash "$RMRUN" --apply --out "$CASE/o.txt" --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 0 "apply as root exits 0 (a decoy mentioning the worker path is not a busy runner)"
calls_has "systemctl stop $UNIT" "stops the unit"
calls_has "systemctl disable $UNIT" "disables the unit"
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
run bash "$RMRUN" --apply --out "$CASE/o.txt" --runner-root "$CASE/rr" "$CASE/rr/r1" "$CASE/rr/r2" "$CASE/rr/r3"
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
run bash "$RMRUN" --apply --out "$CASE/o.txt" --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 1 "busy runner: exit 1"
out_has "SKIPPED" "busy runner is skipped"
exists "$CASE/rr/r1" "busy runner keeps its dir"
exists "$HOST_CLEANUP_SYSTEMD_DIR/$UNIT" "busy runner keeps its unit file"
calls_lacks "systemctl stop" "busy runner: no stop"
no_destructive "busy runner: nothing destructive"
out_lacks "gh api -X DELETE" "busy runner gets no gh DELETE line"

echo "--- remove-runners: stop failure and bad unit ---"
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
echo 1 > "$FIX/stop_rc"
run bash "$RMRUN" --apply --out "$CASE/o.txt" --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 1 "failed stop: exit 1"
exists "$CASE/rr/r1" "failed stop keeps the dir"
out_lacks "gh api -X DELETE" "failed stop gets no gh DELETE line"
newcase
export HOST_CLEANUP_EUID=0
mk_runner "$CASE/rr/r1" 42 r1 "../../evil.service"
run bash "$RMRUN" --apply --out "$CASE/o.txt" --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 1 "unexpected unit name: exit 1"
exists "$CASE/rr/r1" "unexpected unit name keeps the dir"
no_destructive "unexpected unit name: nothing destructive"

echo "--- remove-runners: --out ---"
newcase
mk_runner "$CASE/rr/r1" 42 r1 "$UNIT"
: > "$CASE/target"
ln -s "$CASE/target" "$CASE/link.txt"
run bash "$RMRUN" --out "$CASE/link.txt" --runner-root "$CASE/rr" "$CASE/rr/r1"
rc_is 1 "symlinked --out refused"
BLOCK_STDIN=1 run bash "$RMRUN" --out "$CASE/o.txt" --runner-root "$CASE/rr" "$CASE/rr/r1"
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
BLOCK_STDIN=1 run bash "$TRIAGE" --runner-root "$CASE/rr"
if [ "$RC" -ne 143 ]; then ok "triage never reads stdin"; else fail "triage hung reading stdin"; fi
run bash "$TRIAGE" --bogus
rc_is 2 "triage: unknown argument exits 2"

# =================================================================
echo "=== all runs ==="
for forbidden in "docker volume prune" "docker system prune" "--volumes"; do
  if grep -qF -- "$forbidden" "$ALLCALLS"; then fail "no run ever called: $forbidden"; else ok "no run ever called: $forbidden"; fi
done
if grep -qF "docker image prune" "$ALLCALLS"; then ok "sanity: docker image prune was exercised in some run"; else fail "sanity: docker image prune was exercised in some run"; fi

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
