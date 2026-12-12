#!/usr/bin/env bash
# remove-runners.sh: host side of removing self-hosted GitHub Actions runners.
# Meant for the OWNER to run with sudo, and only for runners the owner has
# explicitly named. DRY RUN by default; --apply acts. It never prompts.
#
#   sudo bash remove-runners.sh [--apply] [--out FILE] [--runner-root DIR] RUNNER_DIR...
#
# Every named folder is validated before anything is touched; one bad folder
# refuses the whole run (exit 2). A folder must be a real (no symlinked path
# components) direct child of --runner-root, hold a regular .runner file
# whose agentName, agentId and gitHubUrl (https://github.com/OWNER[/REPO])
# are well formed, and, when it has a .service file (regular, not a symlink),
# name the unit actions.runner.<OWNER>-<REPO>.<agentName>.service
# (actions.runner.<OWNER>.<agentName>.service for an org runner); when that
# unit file exists in the systemd dir it must be a regular file whose
# WorkingDirectory= or ExecStart= names the folder.
#
# For each runner folder:
#   1. refuse it when its Runner.Worker is running (a job is in progress)
#   2. systemctl stop + disable its unit, delete the unit file; once at the
#      end systemctl daemon-reload
#   3. rm -rf the runner folder (re-checked right before)
# Then it prints, for the agent (root under sudo has no gh auth), the exact
# gh commands (shell-quoted) that check `busy` and unregister each runner on
# GitHub. Check busy on GitHub BEFORE running this with --apply.
#
# Test-only environment overrides. They are honoured ONLY when
# HOST_CLEANUP_TEST=1 is set and the script is not really running as root;
# otherwise any HOST_CLEANUP_* variable makes the script refuse (exit 2), so
# `sudo -E` cannot redirect what root acts on:
#   HOST_CLEANUP_SYSTEMD_DIR  where runner unit files live (default /etc/systemd/system)
#   HOST_CLEANUP_EUID         effective uid for the root check (default $EUID)
#   HOST_CLEANUP_OUT_RACE     symlink target planted at --out after its checks
#                             (simulates a lost open race; default unset)
#
# Exit status: 0 done (or dry run), 1 a removal step failed or the output file
# cannot be created, 2 usage, a refused folder, or --apply without root.

set -uo pipefail

PROG=remove-runners.sh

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
RUNNER_ROOT=/home/github-runner
SYSTEMD_DIR=$(ov HOST_CLEANUP_SYSTEMD_DIR /etc/systemd/system)
RUN_EUID=$(ov HOST_CLEANUP_EUID "$EUID")
DIRS=()

usage() {
  cat <<'EOF'
Usage: sudo bash remove-runners.sh [--apply] [--out FILE] [--runner-root DIR] RUNNER_DIR...

Removes the named runner folders and their systemd units (dry run unless
--apply), then prints the gh commands to unregister them on GitHub.
  --apply             act (needs root)
  --out FILE          save output here; must not exist yet (default ./remove-runners-<UTC ts>.txt)
  --runner-root DIR   runner folders must be direct children of DIR (default /home/github-runner)
EOF
}

die() {
  echo "$PROG: $*" >&2
  exit 2
}

while [ $# -gt 0 ]; do
  case "$1" in
    --apply) APPLY=1; shift ;;
    --out)
      [ $# -ge 2 ] || die "--out needs a value"
      OUT="$2"; shift 2 ;;
    --runner-root)
      [ $# -ge 2 ] || die "--runner-root needs a value"
      RUNNER_ROOT="$2"; shift 2 ;;
    -h | --help) usage; exit 0 ;;
    --) shift; while [ $# -gt 0 ]; do DIRS+=("$1"); shift; done ;;
    -*) usage >&2; die "unknown option: $1" ;;
    *) DIRS+=("$1"); shift ;;
  esac
done

[ "${#DIRS[@]}" -gt 0 ] || { usage >&2; die "name at least one runner folder"; }
command -v jq >/dev/null 2>&1 || die "jq is required to read .runner files; install jq first"

if [ "$APPLY" -eq 1 ] && [ "$RUN_EUID" != "0" ]; then
  die "--apply needs root. Ask the owner to run it with sudo (the agent never runs sudo itself)."
fi

strip_slash() {
  local p="$1"
  while [ "${#p}" -gt 1 ] && [ "${p%/}" != "$p" ]; do p="${p%/}"; done
  printf '%s' "$p"
}

# For echoing untrusted values: no control characters, at most 200 bytes.
clean() {
  printf '%s' "$1" | LC_ALL=C tr -d '[:cntrl:]' | LC_ALL=C cut -c 1-200
}

# strip the UTF-8 BOM the runner writes, then read a field.
runner_field() {
  LC_ALL=C sed $'1s/^\xef\xbb\xbf//' "$1" 2>/dev/null | jq -r --arg f "$2" '.[$f] // empty | tostring' 2>/dev/null
}
# (no head -n 1: a value with an embedded newline must fail validation below,
# and bash =~ anchors ^...$ to the whole string)

RE_NAME='^[A-Za-z0-9_.-]+$'
RE_ID='^[0-9]+$'
RE_URL='^https://github\.com/([A-Za-z0-9_.-]+)(/([A-Za-z0-9_.-]+))?/?$'
RE_UNIT='^actions\.runner\.[A-Za-z0-9_.-]+\.service$'

ROOT_NORM=$(strip_slash "$RUNNER_ROOT")
ROOT_REAL=$(cd -- "$ROOT_NORM" 2>/dev/null && pwd -P) || die "runner root $RUNNER_ROOT is not an accessible directory"

# is_direct_child DIR: DIR resolves to itself (no symlinked components) and
# its parent is the runner root.
is_direct_child() {
  local d="$1" real parent
  [ -d "$d" ] && [ ! -L "$d" ] || return 1
  real=$(cd -- "$d" 2>/dev/null && pwd -P) || return 1
  [ "$real" = "$d" ] || return 1
  parent="${d%/*}"
  [ -n "$parent" ] || parent=/
  [ "$(cd -- "$parent" 2>/dev/null && pwd -P)" = "$ROOT_REAL" ]
}

# unit_refs_dir FILE DIR: a WorkingDirectory= or ExecStart= line of the unit
# FILE names DIR or a path under it (path-boundary match, so /x/r1 does not
# match /x/r10). DIR goes through ENVIRON, not awk -v (no escape processing).
unit_refs_dir() {
  D="$2" awk '
    /^[ \t]*(WorkingDirectory|ExecStart)[ \t]*=/ {
      v = $0
      sub(/^[^=]*=[ \t]*/, "", v)
      n = split(v, w, /[ \t]+/)
      for (i = 1; i <= n; i++) {
        x = w[i]
        sub(/^[-@:+!]+/, "", x)
        gsub(/"/, "", x)
        if (x == ENVIRON["D"] || index(x, ENVIRON["D"] "/") == 1) found = 1
      }
    }
    END { exit !found }' "$1" 2>/dev/null
}

# Validate every folder before touching anything. Per folder, parallel arrays
# hold the validated name, id, API scope (repos/O/R or orgs/O) and unit.
CLEAN_DIRS=()
V_NAME=()
V_ID=()
V_SCOPE=()
V_UNIT=()
for raw in "${DIRS[@]}"; do
  d=$(strip_slash "$raw")
  case "$d" in
    *'*'* | *'?'* | *'['*) die "refusing '$(clean "$raw")': looks like a glob that did not expand" ;;
  esac
  case "$d" in
    /*) ;;
    *) die "refusing '$(clean "$raw")': use an absolute path" ;;
  esac
  case "/$d/" in
    */../* | */./*) die "refusing '$(clean "$raw")': no . or .. components" ;;
  esac
  [ "$d" != "/" ] || die "refusing '/'"
  [ "$d" != "$ROOT_NORM" ] && [ "$d" != "$ROOT_REAL" ] || die "refusing the runner root itself: $(clean "$d")"
  [ ! -L "$d" ] || die "refusing '$(clean "$raw")': is a symlink"
  [ -d "$d" ] || die "refusing '$(clean "$raw")': not a directory"
  is_direct_child "$d" ||
    die "refusing '$(clean "$raw")': not a direct child of the runner root $ROOT_REAL, or a path component is a symlink (pass the real path)"
  if [ -L "$d/.runner" ] || [ ! -f "$d/.runner" ]; then
    die "refusing '$(clean "$raw")': .runner is missing, a symlink or not a regular file"
  fi

  name=$(runner_field "$d/.runner" agentName)
  id=$(runner_field "$d/.runner" agentId)
  url=$(runner_field "$d/.runner" gitHubUrl)
  bad=""
  [[ $name =~ $RE_NAME ]] || bad="$bad agentName"
  [[ $id =~ $RE_ID ]] || bad="$bad agentId"
  owner=""
  repo=""
  if [[ $url =~ $RE_URL ]]; then
    owner="${BASH_REMATCH[1]}"
    repo="${BASH_REMATCH[3]}"
    case "$owner" in . | ..) bad="$bad gitHubUrl" ;; esac
    case "$repo" in . | ..) bad="$bad gitHubUrl" ;; esac
  else
    bad="$bad gitHubUrl"
  fi
  if [ -n "$bad" ]; then
    echo "$PROG: $(clean "$d"): name=$(clean "$name") agentId=$(clean "$id") url=$(clean "$url")" >&2
    echo "$PROG: unexpected or missing$bad in .runner (only https://github.com/OWNER[/REPO] is supported)." >&2
    echo "$PROG: cannot derive a safe gh command; unregister manually in the GitHub UI." >&2
    die "refusing '$(clean "$raw")': FAILED validation of .runner; nothing was changed"
  fi
  if [ -n "$repo" ]; then
    scope="repos/$owner/$repo"
    unit_mid="$owner-$repo"
  else
    scope="orgs/$owner"
    unit_mid="$owner"
  fi

  unit=""
  if [ -e "$d/.service" ] || [ -L "$d/.service" ]; then
    if [ -L "$d/.service" ] || [ ! -f "$d/.service" ]; then
      die "refusing '$(clean "$raw")': .service is a symlink or not a regular file"
    fi
    unit=$(head -n 1 "$d/.service" | tr -d '[:space:]')
    # The content is not echoed back when it is unexpected.
    [[ $unit =~ $RE_UNIT ]] || die "refusing '$(clean "$raw")': unexpected unit name in .service"
    case "$unit" in
      */* | *..*) die "refusing '$(clean "$raw")': unexpected unit name in .service" ;;
    esac
    if [ "$unit" != "actions.runner.$unit_mid.$name.service" ]; then
      die "refusing '$(clean "$raw")': unit $unit does not belong to runner $name of $owner${repo:+/$repo} (expected actions.runner.$unit_mid.$name.service)"
    fi
    # .runner and .service are written by the runner user, so also check that
    # the root-owned unit file really runs this folder before stopping it. A
    # missing unit file (dead runner) is fine.
    uf="$SYSTEMD_DIR/$unit"
    if [ -e "$uf" ] || [ -L "$uf" ]; then
      if [ -L "$uf" ] || [ ! -f "$uf" ]; then
        die "refusing '$(clean "$raw")': unit file $uf is a symlink or not a regular file; check it by hand"
      fi
      unit_refs_dir "$uf" "$d" ||
        die "refusing '$(clean "$raw")': unit file $uf does not name this folder in WorkingDirectory= or ExecStart=; it may run another runner"
    fi
  fi

  CLEAN_DIRS+=("$d")
  V_NAME+=("$name")
  V_ID+=("$id")
  V_SCOPE+=("$scope")
  V_UNIT+=("$unit")
done

# ---- output file: created once with O_EXCL, never reopened by name
[ -n "$OUT" ] || OUT="./remove-runners-$(date -u +%Y%m%dT%H%M%SZ).txt"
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
  case "${SUDO_UID:-}:${SUDO_GID:-}" in
    *[!0-9:]* | :* | *:) ;;
    *)
      # Linux: chown the file opened above through its fd, so a path swapped
      # in meanwhile is never touched. Elsewhere: chown -h (never follows).
      if [ -e /proc/self/fd/3 ]; then
        chown "$SUDO_UID:$SUDO_GID" /proc/self/fd/3 2>/dev/null || true
      else
        chown -h "$SUDO_UID:$SUDO_GID" "$OUT" 2>/dev/null || true
      fi ;;
  esac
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

act() {
  if [ "$APPLY" -eq 1 ]; then
    printf '+ %s\n' "$(printf '%q ' "$@")"
    "$@"
  else
    printf 'would run: %s\n' "$(printf '%q ' "$@")"
    return 0
  fi
}

# The worker is started as "<dir>/bin/Runner.Worker spawnclient ...": compare
# the first word exactly (a substring match would also match this awk).
worker_running() {
  ps -eo args= 2>/dev/null | P="$1/bin/Runner.Worker" awk '$1 == ENVIRON["P"] { found = 1 } END { exit !found }'
}

# gh_line ARGS...: one shell-quoted command line.
gh_line() {
  local s
  s=$(printf '%q ' "$@")
  printf '%s' "${s% }"
}

main() {
  local i d name id scope unit failed=0 reload=0 rc stop_rc
  local gh_lines=() rm_dirs=()
  local jqf
  if [ "$APPLY" -eq 1 ]; then
    echo "MODE: APPLY"
  else
    echo "MODE: DRY RUN (nothing is changed; rerun with --apply to act)"
  fi

  for i in "${!CLEAN_DIRS[@]}"; do
    d="${CLEAN_DIRS[$i]}"
    name="${V_NAME[$i]}"
    id="${V_ID[$i]}"
    scope="${V_SCOPE[$i]}"
    unit="${V_UNIT[$i]}"
    echo
    echo "--- $(clean "$d")"
    echo "runner: name=$name agentId=$id url=https://github.com/${scope#*/}"
    du -sh "$d" 2>/dev/null | LC_ALL=C tr -d '\000-\011\013-\037\177'

    if worker_running "$d"; then
      echo "SKIPPED: $(clean "$d")/bin/Runner.Worker is running (a job is in progress); try again when it is idle"
      failed=1
      continue
    fi

    if [ -n "$unit" ]; then
      act systemctl stop -- "$unit"
      stop_rc=$?
      if [ "$stop_rc" -eq 5 ]; then
        echo "unit $unit is not loaded (systemctl exit 5): already stopped, continuing"
      elif [ "$stop_rc" -ne 0 ]; then
        echo "FAILED: systemctl stop $unit (exit $stop_rc); leaving $(clean "$d") in place"
        failed=1
        continue
      fi
      if ! act systemctl disable -- "$unit"; then
        if [ "$stop_rc" -eq 5 ] || { [ ! -e "$SYSTEMD_DIR/$unit" ] && [ ! -L "$SYSTEMD_DIR/$unit" ]; }; then
          echo "systemctl disable $unit failed because the unit is gone; continuing"
        else
          echo "FAILED: systemctl disable $unit; leaving $(clean "$d") in place"
          failed=1
          continue
        fi
      fi
      if [ -e "$SYSTEMD_DIR/$unit" ] || [ -L "$SYSTEMD_DIR/$unit" ]; then
        if ! act rm -f -- "$SYSTEMD_DIR/$unit"; then
          echo "FAILED: could not delete $SYSTEMD_DIR/$unit; leaving $(clean "$d") in place"
          failed=1
          continue
        fi
        reload=1
      else
        echo "unit file $SYSTEMD_DIR/$unit not present"
      fi
    else
      echo "no .service file: no systemd unit to remove"
    fi
    rm_dirs+=("$d")

    jqf=".runners[] | select(.id == $id) | \"\\(.id) \\(.name) \\(.status) busy=\\(.busy)\""
    gh_lines+=("$(gh_line gh api "$scope/actions/runners" --paginate --jq "$jqf")")
    gh_lines+=("$(gh_line gh api -X DELETE "$scope/actions/runners/$id")")
  done

  if [ "$reload" -eq 1 ]; then
    echo
    act systemctl daemon-reload || failed=1
  fi

  for d in ${rm_dirs[@]+"${rm_dirs[@]}"}; do
    # Re-check right before deleting: still a real direct child of the root.
    if ! is_direct_child "$d"; then
      echo "FAILED: $(clean "$d") changed since validation (gone, a symlink, or moved); not deleting it"
      failed=1
      continue
    fi
    act rm -rf --one-file-system -- "$d"
    rc=$?
    [ "$rc" -eq 0 ] || { echo "FAILED: rm -rf $(clean "$d")"; failed=1; }
  done

  echo
  echo "===== GitHub side (the agent runs these with its own gh auth, one line at a time) ====="
  echo "Before running them, compare owner/repo and runner name with the runners the owner approved."
  echo "Run each busy check first and skip any runner that reports busy=true."
  local line
  for line in ${gh_lines[@]+"${gh_lines[@]}"}; do
    printf '%s\n' "$line"
  done
  echo
  [ "$APPLY" -eq 1 ] || echo "(dry run: nothing was changed)"
  echo "Output saved to $OUT"
  return "$failed"
}

main 3>&- 2>&1 | tee_out
status=${PIPESTATUS[0]}
exec 3>&-
exit "$status"
