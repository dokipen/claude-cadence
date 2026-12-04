#!/usr/bin/env bash
# release-train.sh: release status and the release hold for a mobile app repo
# that uses the dokipen/mobile-pipeline contract.
#
#   release-train.sh status [--repo OWNER/NAME]
#   release-train.sh hold --reason TEXT [--repo OWNER/NAME]
#   release-train.sh unhold [--repo OWNER/NAME]
#
# It reads only what the pipeline records in the app repo: the
# refs/pipeline/* refs, the RELEASE_HOLD repository variable (the hold switch
# the release-promote workflow reads) and the runs of the release workflows.
# The only thing it writes is RELEASE_HOLD. It never starts, re-runs or
# cancels a workflow, and never talks to a store, so it cannot submit,
# promote or resume a release.
#
# Exit status: 0 ok, 1 error (gh failed, write not confirmed), 2 usage,
# 3 the repo does not implement the contract (or does not wire the hold switch).

set -euo pipefail

NAME=release-train
HOLD_VAR=RELEASE_HOLD
PIPELINE_REPO=dokipen/mobile-pipeline

usage() {
  cat <<'EOF'
Usage:
  release-train.sh status [--repo OWNER/NAME]
  release-train.sh hold --reason TEXT [--repo OWNER/NAME]
  release-train.sh unhold [--repo OWNER/NAME]

status  Latest internal build per platform, the last release, the next build
        the train would promote, recent release-promote runs and the hold.
hold    Set the hold switch (RELEASE_HOLD) to TEXT. The next release-promote
        run promotes nothing. Builds still reach internal testers.
unhold  Delete RELEASE_HOLD. The next scheduled run promotes; this script
        does not start it.

--repo defaults to the GitHub repo of the current directory.
EOF
}

die()  { echo "$NAME: $*" >&2; exit 1; }
usage_error() { echo "$NAME: $*" >&2; usage >&2; exit 2; }
not_contract() {
  echo "NOT A CONTRACT REPO: $REPO $*" >&2
  echo "This skill works only on app repos that use $PIPELINE_REPO (docs/task-contract.md and the release-promote workflow there)." >&2
  exit 3
}

# ---------------------------------------------------------------- arguments

[ $# -ge 1 ] || usage_error "missing subcommand"
CMD=$1
shift
case "$CMD" in
  status | hold | unhold) ;;
  -h | --help | help) usage; exit 0 ;;
  *) usage_error "unknown subcommand '$CMD'" ;;
esac

REPO=''
REASON=''
HAVE_REASON=''
while [ $# -gt 0 ]; do
  case "$1" in
    --repo)
      [ $# -ge 2 ] || usage_error "--repo needs a value"
      REPO=$2; shift 2 ;;
    --reason)
      [ $# -ge 2 ] || usage_error "--reason needs a value"
      REASON=$2; HAVE_REASON=1; shift 2 ;;
    -h | --help) usage; exit 0 ;;
    *) usage_error "unknown argument '$1'" ;;
  esac
done

if [ "$CMD" = hold ]; then
  [ -n "$HAVE_REASON" ] || usage_error "hold needs --reason TEXT"
elif [ -n "$HAVE_REASON" ]; then
  usage_error "--reason is only for hold"
fi

command -v gh >/dev/null 2>&1 || die "gh CLI not found"
command -v jq >/dev/null 2>&1 || die "jq not found"

if [ -z "$REPO" ]; then
  REPO=$(gh repo view --json nameWithOwner --jq .nameWithOwner 2>/dev/null) ||
    usage_error "no --repo given and the current directory is not a GitHub repo"
fi
[[ "$REPO" =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] || usage_error "--repo must be OWNER/NAME, not '$REPO'"

# ---------------------------------------------------------------- helpers

# Raw file content from the repo's default branch, or nothing (status 1) when
# the file is not there.
repo_file() {
  gh api -H 'Accept: application/vnd.github.raw+json' "repos/$REPO/contents/$1" 2>/dev/null
}

# The hold rule of release-promote.yml: trim, lowercase; empty, false, 0, no
# and off run the train, anything else holds it.
is_held_value() {
  local v=$1
  v=${v#"${v%%[![:space:]]*}"}
  v=${v%"${v##*[![:space:]]}"}
  v=$(printf '%s' "$v" | tr '[:upper:]' '[:lower:]')
  case "$v" in
    '' | false | 0 | no | off) return 1 ;;
    *) return 0 ;;
  esac
}

# Prints the variable's value and returns 0, returns 1 when it is not set,
# and returns 2 (with the error on stderr) on any other gh failure, such as no
# access, so "unreadable" is never taken for "not held". It runs inside $(),
# so callers go through hold_state, which turns 2 into an exit.
read_hold() {
  local out err
  err=$(mktemp)
  if out=$(gh variable get "$HOLD_VAR" --repo "$REPO" 2>"$err"); then
    rm -f "$err"
    printf '%s' "$out"
    return 0
  fi
  if grep -qi 'not found' "$err"; then
    rm -f "$err"
    return 1
  fi
  echo "$NAME: could not read $HOLD_VAR on $REPO:" >&2
  cat "$err" >&2
  rm -f "$err"
  return 2
}

# Sets HOLD_SET (1 or empty) and HOLD_VALUE; exits on a read error.
HOLD_SET=''
HOLD_VALUE=''
hold_state() {
  local rc=0
  HOLD_VALUE=$(read_hold) || rc=$?
  case "$rc" in
    0) HOLD_SET=1 ;;
    1) HOLD_SET=''; HOLD_VALUE='' ;;
    *) exit 1 ;;
  esac
}

# Printable characters only, cut at 100: what the workflow shows in its summary.
clean_reason() {
  printf '%s' "$1" | LC_ALL=C tr -cd '[:print:]' | cut -c1-100
}

# ---------------------------------------------------------------- contract

PROMOTE_WF=''
INTERNAL_WF=''
HOLD_WIRED=''
APP_PATH='.'
PLATFORMS_INPUT=''

find_contract() {
  local list path content
  list=$(gh api "repos/$REPO/contents/.github/workflows" \
    --jq '.[] | select(.type == "file") | .path' 2>/dev/null) ||
    not_contract "has no .github/workflows folder."
  while IFS= read -r path; do
    case "$path" in *.yml | *.yaml) ;; *) continue ;; esac
    content=$(repo_file "$path") || continue
    if [ -z "$PROMOTE_WF" ] &&
      printf '%s\n' "$content" | grep -Eq "uses:[[:space:]]*['\"]?$PIPELINE_REPO/\.github/workflows/release-promote\.yml@"; then
      PROMOTE_WF=$path
      if printf '%s\n' "$content" | grep -Eq '^[[:space:]]*hold:[[:space:]]*['"'"'"]?[$][{][{][[:space:]]*vars[.]'"${HOLD_VAR}"'[[:space:]]*[}][}]'; then
        HOLD_WIRED=1
      fi
      local ap pl
      ap=$(printf '%s\n' "$content" | sed -n "s/^[[:space:]]*app-path:[[:space:]]*['\"]\{0,1\}\([^'\"#]*\)['\"]\{0,1\}.*$/\1/p" | head -n1 | tr -d '[:space:]')
      [ -n "$ap" ] && APP_PATH=$ap
      pl=$(printf '%s\n' "$content" | sed -n "s/^[[:space:]]*platforms:[[:space:]]*['\"]\{0,1\}\([a-z ]*\)['\"]\{0,1\}[[:space:]]*$/\1/p" | head -n1)
      [ -n "$pl" ] && PLATFORMS_INPUT=$pl
    fi
    if [ -z "$INTERNAL_WF" ] &&
      printf '%s\n' "$content" | grep -Eq "uses:[[:space:]]*['\"]?$PIPELINE_REPO/\.github/workflows/release-internal\.yml@"; then
      INTERNAL_WF=$path
    fi
  done <<<"$list"

  [ -n "$PROMOTE_WF" ] ||
    not_contract "has no workflow that calls $PIPELINE_REPO/.github/workflows/release-promote.yml, so there is no release train to report on or hold."
  if [[ ! "$APP_PATH" =~ ^[A-Za-z0-9._/-]+$ ]] || [[ "$APP_PATH" == *..* ]]; then
    die "app-path '$APP_PATH' in $PROMOTE_WF is not a plain relative path"
  fi
}

PLATFORMS=''
read_platforms() {
  if [ -n "$PLATFORMS_INPUT" ]; then
    PLATFORMS=$PLATFORMS_INPUT
    return
  fi
  local toml_path toml
  toml_path=mise.toml
  [ "$APP_PATH" = . ] || toml_path="${APP_PATH%/}/mise.toml"
  toml=$(repo_file "$toml_path") || not_contract "has no committed $toml_path."
  PLATFORMS=$(printf '%s\n' "$toml" | awk '
    /^[[:space:]]*\[/ { invars = ($0 ~ /^[[:space:]]*\[vars\][[:space:]]*$/); next }
    invars && /^[[:space:]]*pipeline_platforms[[:space:]]*=/ {
      sub(/^[^=]*=[[:space:]]*/, ""); gsub(/["\047]/, ""); sub(/[[:space:]]*#.*$/, ""); print; exit
    }')
  [ -n "$PLATFORMS" ] || not_contract "sets no pipeline_platforms under [vars] in $toml_path."
}

# ---------------------------------------------------------------- refs

# "N SHA" lines for refs/pipeline/<prefix>/<N>, sorted by N descending.
ref_numbers() {
  gh api --paginate "repos/$REPO/git/matching-refs/pipeline/$1/" \
    --jq '.[] | [.ref, .object.sha] | @tsv' 2>/dev/null |
    awk -F'\t' -v p="refs/pipeline/$1/" 'index($1, p) == 1 {
      n = substr($1, length(p) + 1); if (n ~ /^[1-9][0-9]*$/) print n, $2 }' |
    sort -k1,1nr || true
}

# Version name recorded for build N (refs/pipeline/versions/YYYY.M.N).
VERSIONS=''
version_of() {
  printf '%s\n' "$VERSIONS" | awk -v n="$1" '{ split($1, a, "."); if (a[3] == n) { print $1; exit } }'
}

short() { printf '%s' "$1" | cut -c1-12; }

# ---------------------------------------------------------------- runs

# Latest runs of a workflow file: "id<TAB>status<TAB>conclusion<TAB>createdAt<TAB>event<TAB>url".
runs_of() {
  gh run list --repo "$REPO" --workflow "$(basename "$1")" --limit "$2" \
    --json databaseId,status,conclusion,createdAt,event,url \
    --jq '.[] | [.databaseId, .status, (.conclusion // ""), .createdAt, .event, .url] | @tsv' 2>/dev/null || true
}

# The outcome of a finished release-promote run, from its jobs and the
# notices its plan job writes. Best effort: "unknown" when it cannot tell.
promote_outcome() {
  local id=$1 conclusion=$2 jobs plan_id titles
  jobs=$(gh run view "$id" --repo "$REPO" --json jobs \
    --jq '.jobs[] | [.databaseId, .name, (.conclusion // "")] | @tsv' 2>/dev/null) || { echo unknown; return; }
  if printf '%s\n' "$jobs" | awk -F'\t' '$2 ~ /(^|[ \/])record$/ && $3 == "success" { f = 1 } END { exit !f }'; then
    echo promoted; return
  fi
  plan_id=$(printf '%s\n' "$jobs" | awk -F'\t' '$2 ~ /(^|[ \/])plan$/ { print $1; exit }')
  if [ -n "$plan_id" ]; then
    titles=$(gh api "repos/$REPO/check-runs/$plan_id/annotations" --jq '.[].title' 2>/dev/null || true)
    case "$titles" in
      *'Release train held'*) echo held; return ;;
      *'Nothing new to promote'*) echo nothing-new; return ;;
    esac
  fi
  if printf '%s\n' "$jobs" | awk -F'\t' '$2 ~ /smoke/ && $3 == "failure" { f = 1 } END { exit !f }'; then
    echo smoke-failed; return
  fi
  case "$conclusion" in
    failure) echo failed ;;
    cancelled) echo cancelled ;;
    *) echo unknown ;;
  esac
}

# ---------------------------------------------------------------- status

cmd_status() {
  find_contract
  read_platforms

  echo "Release status: $REPO"
  echo "Platforms: $PLATFORMS"
  echo "Promotion workflow: $PROMOTE_WF"
  echo

  # Hold
  local held=''
  hold_state
  if [ -n "$HOLD_SET" ]; then
    if is_held_value "$HOLD_VALUE"; then
      held=1
      echo "Train: HELD ($HOLD_VAR = '$(clean_reason "$HOLD_VALUE")')"
    else
      echo "Train: running ($HOLD_VAR = '$(clean_reason "$HOLD_VALUE")', which does not hold)"
    fi
  else
    echo "Train: running ($HOLD_VAR not set)"
  fi
  if [ -z "$HOLD_WIRED" ]; then
    echo "WARNING: $PROMOTE_WF does not pass hold: \${{ vars.$HOLD_VAR }}, so the hold switch has no effect on this repo."
  fi
  echo

  # Internal builds
  VERSIONS=$(gh api --paginate "repos/$REPO/git/matching-refs/pipeline/versions/" \
    --jq '.[].ref' 2>/dev/null | sed -n 's|^refs/pipeline/versions/||p' || true)
  local p list n sha ver common='' first=1
  echo "Internal testers (refs/pipeline/internal/<platform>/<N>):"
  for p in $PLATFORMS; do
    list=$(ref_numbers "internal/$p")
    if [ -z "$list" ]; then
      echo "  $p: no internal build yet"
      common=''
      first=0
      continue
    fi
    read -r n sha <<<"$(printf '%s\n' "$list" | head -n1)"
    ver=$(version_of "$n")
    echo "  $p: build $n${ver:+ ($ver)} at $(short "$sha")"
    local nums
    nums=$(printf '%s\n' "$list" | awk '{ print $1 }')
    if [ "$first" = 1 ]; then
      common=$nums
      first=0
    elif [ -n "$common" ]; then
      common=$(printf '%s\n%s\n' "$common" "$nums" | sort -n | uniq -d)
    fi
  done
  if [ -n "$INTERNAL_WF" ]; then
    local r
    r=$(runs_of "$INTERNAL_WF" 1)
    if [ -n "$r" ]; then
      IFS=$'\t' read -r _ st co cr _ url <<<"$r"
      echo "  Latest $INTERNAL_WF run: ${co:-$st} ($cr) $url"
    fi
  fi
  echo

  # Releases
  local rel rel_n='' rel_sha='' rel_ver
  rel=$(ref_numbers releases)
  if [ -n "$rel" ]; then
    read -r rel_n rel_sha <<<"$(printf '%s\n' "$rel" | head -n1)"
    rel_ver=$(version_of "$rel_n")
    echo "Last release (refs/pipeline/releases/<N>): build $rel_n${rel_ver:+ ($rel_ver)} at $(short "$rel_sha")"
    echo "  Submitted for review on Apple (phased release once approved) and a staged rollout on Google Play."
    echo "  Review state and rollout percentage live in the stores; the pipeline records none of it."
  else
    echo "Last release: none recorded yet"
  fi

  # Next train
  local next
  next=$(printf '%s\n' "$common" | sed '/^$/d' | sort -n | tail -n1)
  if [ -z "$next" ]; then
    echo "Next train: nothing to promote (no build is with internal testers on every platform)"
  elif [ -n "$rel_n" ] && [ "$next" -le "$rel_n" ]; then
    echo "Next train: nothing new (build $next is the newest on every platform and is not above the last release)"
  else
    ver=$(version_of "$next")
    if [ -n "$held" ]; then
      echo "Next train: would promote build $next${ver:+ ($ver)}, but the train is held"
    else
      echo "Next train: build $next${ver:+ ($ver)}"
    fi
  fi
  echo

  # Promotion runs
  local runs id st co cr ev url outcome
  runs=$(runs_of "$PROMOTE_WF" 3)
  echo "Recent $PROMOTE_WF runs:"
  if [ -z "$runs" ]; then
    echo "  none"
  fi
  while IFS=$'\t' read -r id st co cr ev url; do
    [ -n "$id" ] || continue
    if [ "$st" = completed ]; then
      outcome=$(promote_outcome "$id" "$co")
      echo "  $cr $ev: $outcome ($co) $url"
    else
      echo "  $cr $ev: $st $url"
    fi
  done <<<"$runs"
}

# ---------------------------------------------------------------- hold

cmd_hold() {
  find_contract
  [ -n "$HOLD_WIRED" ] ||
    not_contract "calls release-promote from $PROMOTE_WF but does not pass hold: \${{ vars.$HOLD_VAR }}, so setting $HOLD_VAR would not hold the train. Nothing changed."

  local reason was='not set'
  reason=$(clean_reason "$REASON")
  is_held_value "$reason" ||
    usage_error "the reason '$reason' would not hold the train (empty, false, 0, no and off run it). Give a reason such as 'waiting for the login fix'."

  hold_state
  [ -z "$HOLD_SET" ] || was="'$(clean_reason "$HOLD_VALUE")'"
  gh variable set "$HOLD_VAR" --body "$reason" --repo "$REPO" >/dev/null ||
    die "gh variable set $HOLD_VAR failed on $REPO. Nothing changed."
  hold_state
  [ -n "$HOLD_SET" ] || die "$HOLD_VAR is still not set on $REPO after setting it."
  [ "$HOLD_VALUE" = "$reason" ] || die "$HOLD_VAR on $REPO reads '$(clean_reason "$HOLD_VALUE")', not '$reason', after setting it."

  echo "HELD: set $HOLD_VAR on $REPO to '$reason' (was $was)."
  echo "The next $PROMOTE_WF run smoke-tests and promotes nothing. Merges still reach internal testers."
  warn_active_run
}

cmd_unhold() {
  find_contract
  local before
  hold_state
  if [ -z "$HOLD_SET" ]; then
    echo "NOT HELD: $HOLD_VAR is not set on $REPO. Nothing changed."
    return 0
  fi
  before=$HOLD_VALUE
  gh variable delete "$HOLD_VAR" --repo "$REPO" >/dev/null ||
    die "gh variable delete $HOLD_VAR failed on $REPO. Nothing changed."
  hold_state
  [ -z "$HOLD_SET" ] || die "$HOLD_VAR is still set on $REPO after deleting it."
  if is_held_value "$before"; then
    echo "RELEASED HOLD: deleted $HOLD_VAR on $REPO (was '$(clean_reason "$before")')."
  else
    echo "CLEARED: deleted $HOLD_VAR on $REPO (was '$(clean_reason "$before")', which did not hold the train)."
  fi
  echo "The next scheduled $PROMOTE_WF run promotes the newest build. This script does not start it."
  warn_active_run
}

# The hold is read when a run plans, so a run already past plan goes on.
warn_active_run() {
  local runs
  runs=$(gh run list --repo "$REPO" --workflow "$(basename "$PROMOTE_WF")" --limit 5 \
    --json status,url --jq '.[] | select(.status != "completed") | .url' 2>/dev/null || true)
  if [ -n "$runs" ]; then
    echo "NOTE: a $PROMOTE_WF run is in progress. It read the hold when it started, so this change applies from the next run:"
    printf '%s\n' "$runs" | sed 's/^/  /'
  fi
}

case "$CMD" in
  status) cmd_status ;;
  hold) cmd_hold ;;
  unhold) cmd_unhold ;;
esac
