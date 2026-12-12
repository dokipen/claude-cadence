#!/usr/bin/env bash
# remove-runners.sh: host side of removing self-hosted GitHub Actions runners.
# Meant for the OWNER to run with sudo, and only for runners the owner has
# explicitly named. DRY RUN by default; --apply acts. It never prompts.
#
#   sudo bash remove-runners.sh [--apply] [--out FILE] [--runner-root DIR] RUNNER_DIR...
#
# For each runner folder (absolute path, must contain a .runner file):
#   1. refuse it when its Runner.Worker is running (a job is in progress)
#   2. systemctl stop + disable its actions.runner.*.service unit, delete the
#      unit file; once at the end systemctl daemon-reload
#   3. rm -rf the runner folder
# Then it prints, for the agent (root under sudo has no gh auth), the exact
# gh commands that check `busy` and unregister each runner on GitHub.
# Check busy on GitHub BEFORE running this with --apply.
#
# Environment overrides (for tests):
#   HOST_CLEANUP_SYSTEMD_DIR  where runner unit files live (default /etc/systemd/system)
#   HOST_CLEANUP_EUID         effective uid for the root check (default $EUID)
#
# Exit status: 0 done (or dry run), 1 a removal step failed or the output file
# cannot be written, 2 usage, a refused folder, or --apply without root.

set -uo pipefail

APPLY=0
OUT=""
RUNNER_ROOT=/home/github-runner
SYSTEMD_DIR="${HOST_CLEANUP_SYSTEMD_DIR:-/etc/systemd/system}"
RUN_EUID="${HOST_CLEANUP_EUID:-$EUID}"
DIRS=()

usage() {
  cat <<'EOF'
Usage: sudo bash remove-runners.sh [--apply] [--out FILE] [--runner-root DIR] RUNNER_DIR...

Removes the named runner folders and their systemd units (dry run unless
--apply), then prints the gh commands to unregister them on GitHub.
  --apply             act (needs root)
  --out FILE          save output here (default ./remove-runners-<UTC ts>.txt)
  --runner-root DIR   the runner root itself is refused (default /home/github-runner)
EOF
}

die() {
  echo "remove-runners.sh: $*" >&2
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

ROOT_NORM=$(strip_slash "$RUNNER_ROOT")

# Validate every folder before touching anything.
CLEAN_DIRS=()
for raw in "${DIRS[@]}"; do
  d=$(strip_slash "$raw")
  case "$d" in
    *'*'* | *'?'* | *'['*) die "refusing '$raw': looks like a glob that did not expand" ;;
  esac
  case "$d" in
    /*) ;;
    *) die "refusing '$raw': use an absolute path" ;;
  esac
  case "/$d/" in
    */../* | */./*) die "refusing '$raw': no . or .. components" ;;
  esac
  [ "$d" != "/" ] || die "refusing '/'"
  [ "$d" != "$ROOT_NORM" ] || die "refusing the runner root itself: $d"
  [ ! -L "$d" ] || die "refusing '$raw': is a symlink"
  [ -d "$d" ] || die "refusing '$raw': not a directory"
  [ -f "$d/.runner" ] || die "refusing '$raw': no .runner file (not a configured runner folder)"
  CLEAN_DIRS+=("$d")
done

[ -n "$OUT" ] || OUT="./remove-runners-$(date -u +%Y%m%dT%H%M%SZ).txt"
if [ -L "$OUT" ]; then
  echo "remove-runners.sh: refusing to write through a symlink: $OUT" >&2
  exit 1
fi
umask 022
if ! : >"$OUT"; then
  echo "remove-runners.sh: cannot write $OUT" >&2
  exit 1
fi

act() {
  if [ "$APPLY" -eq 1 ]; then
    printf '+ %s\n' "$(printf '%q ' "$@")"
    "$@"
  else
    printf 'would run: %s\n' "$(printf '%q ' "$@")"
    return 0
  fi
}

# strip the UTF-8 BOM the runner writes, then read a field.
runner_field() {
  LC_ALL=C sed $'1s/^\xef\xbb\xbf//' "$1" 2>/dev/null | jq -r --arg f "$2" '.[$f] // empty' 2>/dev/null
}

# The worker is started as "<dir>/bin/Runner.Worker spawnclient ...": compare
# the first word exactly (a substring match would also match this awk).
worker_running() {
  ps -eo args= 2>/dev/null | awk -v p="$1/bin/Runner.Worker" '$1 == p { found = 1 } END { exit !found }'
}

main() {
  local d name id url path owner repo unit failed=0 reload=0
  local gh_lines=() rm_dirs=()
  if [ "$APPLY" -eq 1 ]; then
    echo "MODE: APPLY"
  else
    echo "MODE: DRY RUN (nothing is changed; rerun with --apply to act)"
  fi

  for d in "${CLEAN_DIRS[@]}"; do
    echo
    echo "--- $d"
    name=$(runner_field "$d/.runner" agentName)
    id=$(runner_field "$d/.runner" agentId)
    url=$(runner_field "$d/.runner" gitHubUrl)
    echo "runner: name=${name:-?} agentId=${id:-?} url=${url:-?}"
    du -sh "$d" 2>/dev/null

    if worker_running "$d"; then
      echo "SKIPPED: $d/bin/Runner.Worker is running (a job is in progress); try again when it is idle"
      failed=1
      continue
    fi

    unit=""
    [ -f "$d/.service" ] && unit=$(head -n 1 "$d/.service" | tr -d '[:space:]')
    if [ -n "$unit" ]; then
      case "$unit" in
        actions.runner.*.service) ;;
        *)
          echo "SKIPPED: unexpected unit name in $d/.service: '$unit'"
          failed=1
          continue ;;
      esac
      case "$unit" in
        */*)
          echo "SKIPPED: unit name contains '/': '$unit'"
          failed=1
          continue ;;
      esac
      if ! act systemctl stop "$unit"; then
        echo "FAILED: systemctl stop $unit; leaving $d in place"
        failed=1
        continue
      fi
      act systemctl disable "$unit" || echo "warning: systemctl disable $unit failed (unit may already be gone)"
      if [ -e "$SYSTEMD_DIR/$unit" ] || [ -L "$SYSTEMD_DIR/$unit" ]; then
        if ! act rm -f -- "$SYSTEMD_DIR/$unit"; then
          echo "FAILED: could not delete $SYSTEMD_DIR/$unit; leaving $d in place"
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

    path="${url#*://}"
    path="${path#*/}"
    path="${path%/}"
    owner="${path%%/*}"
    repo=""
    [ "$path" != "$owner" ] && repo="${path#*/}"
    if [ -z "$id" ] || [ -z "$owner" ] || [ "$path" = "${url#*://}" ]; then
      gh_lines+=("# $d: could not read agentId/gitHubUrl from .runner; find it with: gh api repos/OWNER/REPO/actions/runners")
    elif [ -n "$repo" ]; then
      gh_lines+=("gh api repos/$owner/$repo/actions/runners --paginate --jq '.runners[] | select(.id == $id) | \"\\(.id) \\(.name) \\(.status) busy=\\(.busy)\"'")
      gh_lines+=("gh api -X DELETE repos/$owner/$repo/actions/runners/$id")
    else
      gh_lines+=("gh api orgs/$owner/actions/runners --paginate --jq '.runners[] | select(.id == $id) | \"\\(.id) \\(.name) \\(.status) busy=\\(.busy)\"'")
      gh_lines+=("gh api -X DELETE orgs/$owner/actions/runners/$id")
    fi
  done

  if [ "$reload" -eq 1 ]; then
    echo
    act systemctl daemon-reload || failed=1
  fi

  for d in ${rm_dirs[@]+"${rm_dirs[@]}"}; do
    act rm -rf --one-file-system -- "$d" || { echo "FAILED: rm -rf $d"; failed=1; }
  done

  echo
  echo "===== GitHub side (the agent runs these with its own gh auth, one line at a time) ====="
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

main 2>&1 | tee "$OUT"
status=${PIPESTATUS[0]}

case "${SUDO_UID:-}${SUDO_GID:-}" in
  '' | *[!0-9]*) ;;
  *) [ -n "${SUDO_UID:-}" ] && [ -n "${SUDO_GID:-}" ] && chown "$SUDO_UID:$SUDO_GID" "$OUT" 2>/dev/null ;;
esac
exit "$status"
