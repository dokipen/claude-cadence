#!/usr/bin/env bash
# device-qa.sh — device QA helpers for Phase 6 of /lead: decide which devices a
# PR needs QA on, and attach a device screenshot to the PR.
#
# Usage:
#   device-qa.sh plan     [--base REF] [--dir DIR]
#   device-qa.sh patterns [--base REF] [--dir DIR]
#   device-qa.sh attach   --pr N --device CAP --file PNG [--device-name TEXT]
#                         [--note TEXT] [--dry-run]
#   device-qa.sh --help
#
# Config: the "### Device changes" subsection of the "## QA Triggers" section
# in the repo's config file (the first of CLAUDE.md, AGENTS.md, GEMINI.md with
# a real "## QA Triggers" heading, found with repo-config.sh). Each list item is
#
#   - PATTERN [CAPABILITY] [# comment]
#
# PATTERN is an extended regex (ERE) matched against the start of each changed
# path: it is used as ^(PATTERN), so every branch of an alternation is
# anchored (a leading ^ in PATTERN is allowed). It may be wrapped in single
# backticks. CAPABILITY is ios-simulator (the default), ios-device or
# android-device. Lines that are not list items are prose and are ignored; a
# list item with an unknown capability or other trailing text (not a "#"
# comment), or an invalid regex, is skipped with a warning on stderr.
# Parsing follows docs/repo-config.md: headings inside fenced code blocks are
# not real, only the first real "## QA Triggers" section is read, and it ends
# at the next "#" or "##" heading ("###" and deeper headings stay inside it).
# The "### Device changes" subsection ends at the next heading of any level.
# CRs and a UTF-8 BOM are ignored.
#
# plan      Prints one "CAPABILITY PATTERN" line for each configured
#           (capability, pattern) that matches at least one file changed by
#           `git diff --name-only REF...HEAD`, de-duplicated, in config order.
#           No output means no device QA is needed. The config is read from
#           REF (CLAUDE.md, AGENTS.md and GEMINI.md as committed there), not
#           from the working tree, so a PR cannot drop or change its own
#           triggers: a trigger added by the PR takes effect only once it is
#           on REF, and a config that exists only on HEAD gives no output.
#           REF defaults to origin/HEAD's target if it resolves, else
#           origin/main. DIR defaults to the top of the current git repo.
# patterns  Prints every configured "CAPABILITY PATTERN" line, regardless of
#           the diff: from the working tree, or from REF with --base REF.
# attach    Stores PNG on the repo's screenshot branch (QA_SCREENSHOT_BRANCH,
#           default qa-screenshots) on origin as
#           pr-N/<UTC yyyymmddTHHMMSSZ>-<CAP>-<blob sha[:8]>.png, using git
#           plumbing with a temporary index (the worktree, the index and HEAD
#           are never touched; the branch is fetched into a private
#           refs/qa-tmp/<pid> ref, deleted on exit; pushes retry up to 3
#           times when the branch moved), then posts a PR comment embedding it with a commit-pinned
#           URL (https://github.com/OWNER/REPO/blob/COMMIT/PATH?raw=true).
#           Prints the image URL as the last line. --dry-run builds the
#           commit but neither pushes nor comments; it prints what it would
#           push and the comment body.
#           N: PR number. CAP: one of the capabilities above. PNG: a regular
#           file with the PNG signature, at most QA_SCREENSHOT_MAX_BYTES
#           (default 10485760), and not a symlink; it is copied once and
#           only the copy is checked and stored. --device-name: one line,
#           no control characters, "<" or "![", at most 200 bytes; backticks
#           are stripped and it is shown as an inline code span. --note: may
#           span lines (CRs are stripped), no other control characters, no
#           "<" or "![", at most 4000 bytes; a zero-width space is put after every "@"
#           so it mentions no one. QA_SCREENSHOT_BRANCH must match
#           ^qa-[A-Za-z0-9._-]+$. OWNER/REPO comes from
#           `gh repo view --json nameWithOwner`. If git has no identity,
#           commits use cadence-qa <cadence-qa@localhost> (GIT_AUTHOR_* and
#           GIT_COMMITTER_* still win).
#
# Exit codes: 0 ok; 1 error (git or gh failure, --base that does not
# resolve, push or fetch still failing after 3 attempts); 2 usage or
# validation error.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_CONFIG="$SCRIPT_DIR/../../../skills/project-ops/scripts/repo-config.sh"
CAPABILITIES="ios-simulator ios-device android-device"

usage() {
  sed -n '2,/^$/{s/^# \{0,1\}//;p;}' "${BASH_SOURCE[0]}" | sed '$d'
}

die() { echo "device-qa: $*" >&2; exit 1; }
usage_error() { echo "device-qa: $*" >&2; echo "run 'device-qa.sh --help' for usage" >&2; exit 2; }

need_arg() { [ $# -ge 2 ] || usage_error "$1 needs a value"; }

is_capability() {
  case " $CAPABILITIES " in *" $1 "*) [ -n "$1" ] ;; *) return 1 ;; esac
}

# --- config parsing ----------------------------------------------------------

# device_entries DIR [LABEL]: prints "P<TAB>CAP<TAB>PATTERN" and
# "W<TAB>message" lines for the config files in DIR. LABEL prefixes the file
# name in warnings (e.g. "origin/main:").
device_entries() {
  local dir="$1" label="${2:-}" file
  [ -f "$REPO_CONFIG" ] || die "repo-config.sh not found at $REPO_CONFIG"
  file="$(bash "$REPO_CONFIG" file "QA Triggers" "$dir")"
  [ -n "$file" ] || return 0
  DQ_FILE="$label$file" DQ_CAPS="$CAPABILITIES" LC_ALL=C awk '
    function fence_marker(line,   m) {
      if (match(line, /^[ ]*(```+|~~~+)/)) {
        m = substr(line, RSTART, RLENGTH)
        sub(/^[ ]*/, "", m)
        return m
      }
      return ""
    }
    function rtrim(s) { sub(/[[:space:]]+$/, "", s); return s }
    function warn(msg) { print "W\t" fname ":" NR ": " msg ": " raw }
    BEGIN {
      fname = ENVIRON["DQ_FILE"]
      n = split(ENVIRON["DQ_CAPS"], c, " ")
      for (i = 1; i <= n; i++) caps[c[i]] = 1
      in_code = 0; open_fence = ""; state = 0
    }
    {
      if (NR == 1 && substr($0, 1, 3) == "\357\273\277") $0 = substr($0, 4)
      gsub(/\r/, "")
      raw = $0
      marker = fence_marker($0)
      if (in_code) {
        rest = $0
        sub(/^[ ]*/, "", rest)
        rest = substr(rest, length(marker) + 1)
        if (marker != "" && substr(marker, 1, 1) == substr(open_fence, 1, 1) \
            && length(marker) >= length(open_fence) && rest ~ /^[[:space:]]*$/) {
          in_code = 0
          open_fence = ""
        }
        next
      }
      if (marker != "") { in_code = 1; open_fence = marker; next }

      if (state == 0) {
        if (rtrim($0) == "## QA Triggers") state = 1
        next
      }
      # A "#" or "##" heading ends the QA Triggers section.
      if ($0 ~ /^##?([[:space:]]|$)/) exit
      if (state == 1) {
        if (rtrim($0) == "### Device changes") state = 2
        next
      }
      # Any heading ends the Device changes subsection.
      if ($0 ~ /^#+([[:space:]]|$)/) exit
      if (!match($0, /^[[:blank:]]*[-*][[:blank:]]+/)) next
      item = rtrim(substr($0, RLENGTH + 1))
      if (substr(item, 1, 1) == "`") {
        rest = substr(item, 2)
        i = index(rest, "`")
        if (i == 0) { warn("unclosed backtick"); next }
        pat = substr(rest, 1, i - 1)
        rest = substr(rest, i + 1)
      } else {
        match(item, /^[^[:blank:]]+/)
        pat = substr(item, 1, RLENGTH)
        rest = substr(item, RLENGTH + 1)
      }
      sub(/^[[:blank:]]+/, "", rest)
      cap = "ios-simulator"
      if (rest != "" && substr(rest, 1, 1) != "#") {
        match(rest, /^[^[:blank:]]+/)
        cap = substr(rest, 1, RLENGTH)
        rest = substr(rest, RLENGTH + 1)
        sub(/^[[:blank:]]+/, "", rest)
        gsub(/`/, "", cap)
      }
      if (pat == "") { warn("empty pattern, skipped"); next }
      if (!(cap in caps)) { warn("unknown capability \"" cap "\", skipped"); next }
      if (rest != "" && substr(rest, 1, 1) != "#") {
        warn("unexpected text after the capability (use \"# ...\" for comments), skipped")
        next
      }
      print "P\t" cap "\t" pat
    }
  ' "$dir/$file"
}

default_dir() {
  git rev-parse --show-toplevel 2>/dev/null || die "not in a git repository (use --dir DIR)"
}

# check_base DIR REF: exit 1 unless REF names a commit in DIR's repo.
check_base() {
  git -C "$1" rev-parse -q --verify "$2^{commit}" >/dev/null 2>&1 \
    || die "--base '$2' does not resolve to a commit"
}

# config_at DIR REF OUT: copies the config files committed at REF into OUT.
config_at() {
  local dir="$1" ref="$2" out="$3" f
  for f in CLAUDE.md AGENTS.md GEMINI.md; do
    if git -C "$dir" cat-file -e "$ref:$f" 2>/dev/null; then
      git -C "$dir" show "$ref:$f" > "$out/$f" || die "git show $ref:$f failed"
    fi
  done
}

# --- plan / patterns ---------------------------------------------------------

cmd_patterns() {
  local dir="" base=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --dir) need_arg "$@"; dir="$2"; shift 2 ;;
      --base) need_arg "$@"; base="$2"; shift 2 ;;
      -h|--help) usage; exit 0 ;;
      *) usage_error "patterns: unknown argument: $1" ;;
    esac
  done
  case "$base" in -*) usage_error "--base: invalid ref: $base" ;; esac
  [ -n "$dir" ] || dir="$(default_dir)"
  [ -d "$dir" ] || usage_error "--dir: not a directory: $dir"
  local entries tag a b
  if [ -n "$base" ]; then
    check_base "$dir" "$base"
    local tmp
    tmp="$(mktemp -d)"
    # shellcheck disable=SC2064
    trap "rm -rf '$tmp'" EXIT
    config_at "$dir" "$base" "$tmp"
    entries="$(device_entries "$tmp" "$base:")"
  else
    entries="$(device_entries "$dir")"
  fi
  [ -n "$entries" ] || return 0
  while IFS=$'\t' read -r tag a b; do
    case "$tag" in
      W) echo "device-qa: warning: $a" >&2 ;;
      P) printf '%s %s\n' "$a" "$b" ;;
    esac
  done <<<"$entries"
}

cmd_plan() {
  local dir="" base=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --dir) need_arg "$@"; dir="$2"; shift 2 ;;
      --base) need_arg "$@"; base="$2"; shift 2 ;;
      -h|--help) usage; exit 0 ;;
      *) usage_error "plan: unknown argument: $1" ;;
    esac
  done
  case "$base" in -*) usage_error "--base: invalid ref: $base" ;; esac
  [ -n "$dir" ] || dir="$(default_dir)"
  [ -d "$dir" ] || usage_error "--dir: not a directory: $dir"
  if [ -z "$base" ]; then
    base="$(git -C "$dir" symbolic-ref -q --short refs/remotes/origin/HEAD 2>/dev/null || true)"
    [ -n "$base" ] || base="origin/main"
  fi
  check_base "$dir" "$base"

  local tmp entries
  tmp="$(mktemp -d)"
  # shellcheck disable=SC2064
  trap "rm -rf '$tmp'" EXIT
  mkdir "$tmp/config"
  config_at "$dir" "$base" "$tmp/config"
  entries="$(device_entries "$tmp/config" "$base:")"
  [ -n "$entries" ] || return 0

  if ! git -C "$dir" diff --name-only "$base...HEAD" -- > "$tmp/changed" 2> "$tmp/err"; then
    cat "$tmp/err" >&2
    die "git diff against '$base' failed"
  fi

  local tag cap pat re rc seen=""
  while IFS=$'\t' read -r tag cap pat; do
    case "$tag" in
      W) echo "device-qa: warning: $cap" >&2; continue ;;
      P) ;;
      *) continue ;;
    esac
    # Group the pattern so every branch of an alternation is anchored.
    re="^(${pat#^})"
    rc=0
    grep -E -q -e "$re" "$tmp/changed" 2>/dev/null || rc=$?
    if [ "$rc" -eq 2 ]; then
      echo "device-qa: warning: invalid pattern '$pat' ($cap), skipped" >&2
      continue
    fi
    [ "$rc" -eq 0 ] || continue
    if printf '%s\n' "$seen" | grep -Fxq -e "$cap $pat"; then continue; fi
    seen="$seen"$'\n'"$cap $pat"
    printf '%s %s\n' "$cap" "$pat"
  done <<<"$entries"
}

# --- attach ------------------------------------------------------------------

DQ_TMP=""
DQ_TMPREF=""
# attach_cleanup: removes attach's temp dir and private fetch ref (EXIT trap).
attach_cleanup() {
  if [ -n "$DQ_TMPREF" ]; then
    git update-ref -d "$DQ_TMPREF" >/dev/null 2>&1 || true
  fi
  if [ -n "$DQ_TMP" ]; then
    rm -rf "$DQ_TMP"
  fi
}

cmd_attach() {
  local pr="" cap="" file="" device_name="" note="" dry_run=0
  while [ $# -gt 0 ]; do
    case "$1" in
      --pr) need_arg "$@"; pr="$2"; shift 2 ;;
      --device) need_arg "$@"; cap="$2"; shift 2 ;;
      --file) need_arg "$@"; file="$2"; shift 2 ;;
      --device-name) need_arg "$@"; device_name="$2"; shift 2 ;;
      --note) need_arg "$@"; note="$2"; shift 2 ;;
      --dry-run) dry_run=1; shift ;;
      -h|--help) usage; exit 0 ;;
      *) usage_error "attach: unknown argument: $1" ;;
    esac
  done

  export LC_ALL=C
  [ -n "$pr" ] || usage_error "attach: --pr is required"
  [ -n "$cap" ] || usage_error "attach: --device is required"
  [ -n "$file" ] || usage_error "attach: --file is required"
  [[ "$pr" =~ ^[1-9][0-9]{0,9}$ ]] || usage_error "--pr: not a PR number: $pr"
  is_capability "$cap" || usage_error "--device: must be one of: $CAPABILITIES (got: $cap)"

  local max="${QA_SCREENSHOT_MAX_BYTES:-10485760}"
  [[ "$max" =~ ^[0-9]+$ ]] || usage_error "QA_SCREENSHOT_MAX_BYTES must be a number"
  [ ! -L "$file" ] || usage_error "--file: is a symlink: $file"
  [ -e "$file" ] || usage_error "--file: no such file: $file"
  [ -f "$file" ] || usage_error "--file: not a regular file: $file"
  [ -r "$file" ] || usage_error "--file: not readable: $file"

  # Work on a private copy, so the file checked is the file stored.
  DQ_TMP="$(mktemp -d)"
  trap attach_cleanup EXIT
  trap 'exit 1' INT TERM
  local tmp="$DQ_TMP" shot="$DQ_TMP/shot.png"
  cp -P -- "$file" "$shot" || die "--file: could not copy $file"
  [ -f "$shot" ] && [ ! -L "$shot" ] || usage_error "--file: not a regular file: $file"
  local sig size
  sig="$(head -c 8 < "$shot" | od -An -tx1 | tr -d ' \n')"
  [ "$sig" = "89504e470d0a1a0a" ] || usage_error "--file: not a PNG: $file"
  size="$(wc -c < "$shot" | tr -d ' ')"
  [ "$size" -le "$max" ] || usage_error "--file: $size bytes, over the $max byte limit"

  case "$device_name" in *[[:cntrl:]]*) usage_error "--device-name: must be one line with no control characters" ;; esac
  case "$device_name" in *"<"*|*"!["*) usage_error "--device-name: '<' and '![' are not allowed" ;; esac
  [ "${#device_name}" -le 200 ] || usage_error "--device-name: longer than 200 bytes"
  device_name="${device_name//\`/}"
  note="${note//$'\r'/}"
  local note_check="${note//$'\n'/}"
  note_check="${note_check//$'\t'/}"
  case "$note_check" in *[[:cntrl:]]*) usage_error "--note: control characters are not allowed" ;; esac
  case "$note" in *"<"*|*"!["*) usage_error "--note: '<' and '![' are not allowed" ;; esac
  [ "${#note}" -le 4000 ] || usage_error "--note: longer than 4000 bytes"
  # A zero-width space (U+200B) after every @ keeps the note from mentioning anyone.
  note="${note//@/@$'\xe2\x80\x8b'}"

  local branch="${QA_SCREENSHOT_BRANCH:-qa-screenshots}"
  [[ "$branch" =~ ^qa-[A-Za-z0-9._-]+$ ]] || usage_error "QA_SCREENSHOT_BRANCH: must match ^qa-[A-Za-z0-9._-]+\$ (got: $branch)"
  git check-ref-format "refs/heads/$branch" || usage_error "QA_SCREENSHOT_BRANCH: invalid branch name: $branch"

  git rev-parse --git-dir >/dev/null 2>&1 || die "not in a git repository"

  local repo
  repo="$(gh repo view --json nameWithOwner -q .nameWithOwner)" || die "gh repo view failed"
  [[ "$repo" =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]] || die "gh repo view gave an invalid OWNER/REPO: $repo"

  # Commit with a fallback identity when git has none.
  if ! git var GIT_AUTHOR_IDENT >/dev/null 2>&1 || ! git var GIT_COMMITTER_IDENT >/dev/null 2>&1; then
    export GIT_AUTHOR_NAME="${GIT_AUTHOR_NAME:-cadence-qa}"
    export GIT_AUTHOR_EMAIL="${GIT_AUTHOR_EMAIL:-cadence-qa@localhost}"
    export GIT_COMMITTER_NAME="${GIT_COMMITTER_NAME:-cadence-qa}"
    export GIT_COMMITTER_EMAIL="${GIT_COMMITTER_EMAIL:-cadence-qa@localhost}"
  fi

  local blob stamp path
  blob="$(git hash-object -w --stdin < "$shot")" || die "git hash-object failed"
  stamp="$(date -u +%Y%m%dT%H%M%SZ)"
  path="pr-$pr/$stamp-$cap-$(printf '%s' "$blob" | cut -c1-8).png"
  local msg="qa: PR #$pr screenshot ($cap)"

  local attempt=0 parent commit tree rc
  # retry_or_die WHAT: after a failed attempt, warn and go again, or give up
  # after the third.
  retry_or_die() {
    if [ "$attempt" -ge 3 ]; then
      cat "$tmp/err" >&2 2>/dev/null || true
      die "$1, still failing after $attempt attempts"
    fi
    echo "device-qa: $1, retrying ($attempt/3)" >&2
  }
  while :; do
    attempt=$((attempt + 1))
    : > "$tmp/err"
    # ls-remote only tells whether the branch exists (exit 2: it does not).
    parent=""
    rc=0
    git ls-remote --exit-code origin "refs/heads/$branch" > /dev/null 2> "$tmp/err" || rc=$?
    if [ "$rc" -ne 0 ] && [ "$rc" -ne 2 ]; then
      cat "$tmp/err" >&2
      die "git ls-remote origin failed"
    fi
    if [ "$rc" -eq 0 ]; then
      # Fetch into a private ref (removed on exit), not the shared FETCH_HEAD.
      DQ_TMPREF="refs/qa-tmp/$$"
      if ! git fetch -q --no-tags origin "+refs/heads/$branch:$DQ_TMPREF" 2> "$tmp/err"; then
        retry_or_die "git fetch origin $branch failed"
        continue
      fi
      if ! parent="$(git rev-parse -q --verify "$DQ_TMPREF^{commit}" 2> "$tmp/err")"; then
        retry_or_die "fetched $branch but $DQ_TMPREF is not a commit"
        continue
      fi
    fi

    rm -f "$tmp/index"
    if [ -n "$parent" ]; then
      GIT_INDEX_FILE="$tmp/index" git read-tree "$parent" || die "git read-tree failed"
    fi
    GIT_INDEX_FILE="$tmp/index" git update-index --add --cacheinfo "100644,$blob,$path" || die "git update-index failed"
    tree="$(GIT_INDEX_FILE="$tmp/index" git write-tree)" || die "git write-tree failed"
    if [ -n "$parent" ]; then
      commit="$(git commit-tree "$tree" -p "$parent" -m "$msg")" || die "git commit-tree failed"
    else
      commit="$(git commit-tree "$tree" -m "$msg")" || die "git commit-tree failed"
    fi

    [ "$dry_run" -eq 0 ] || break
    if git push -q --no-verify origin "$commit:refs/heads/$branch" 2> "$tmp/err"; then
      break
    fi
    retry_or_die "push to origin $branch rejected"
  done

  local url="https://github.com/$repo/blob/$commit/$path?raw=true"
  local host
  host="$(hostname -s 2>/dev/null || uname -n)"
  {
    echo "### Device QA screenshot"
    echo
    if [ -n "$device_name" ]; then
      echo "**Device:** $cap — \`$device_name\`"
    else
      echo "**Device:** $cap"
    fi
    echo "**Host:** $host"
    echo
    if [ -n "$note" ]; then
      printf '%s\n' "$note"
      echo
    fi
    echo "![Device QA screenshot from $cap]($url)"
  } > "$tmp/body.md"

  if [ "$dry_run" -eq 1 ]; then
    echo "dry run: would push $commit to origin refs/heads/$branch (parent: ${parent:-none}) adding $path"
    echo "dry run: would comment on PR #$pr in $repo:"
    cat "$tmp/body.md"
    echo "$url"
    return 0
  fi

  gh pr comment "$pr" --repo "$repo" --body-file "$tmp/body.md" >/dev/null \
    || die "pushed $path to $branch ($commit), but gh pr comment failed; image: $url"
  echo "$url"
}

# --- main --------------------------------------------------------------------

[ $# -ge 1 ] || { usage >&2; exit 2; }
cmd="$1"
shift
case "$cmd" in
  plan) cmd_plan "$@" ;;
  patterns) cmd_patterns "$@" ;;
  attach) cmd_attach "$@" ;;
  -h|--help|help) usage ;;
  *) usage_error "unknown subcommand: $cmd" ;;
esac
