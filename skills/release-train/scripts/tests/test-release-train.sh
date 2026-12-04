#!/usr/bin/env bash
# Tests for release-train.sh. gh is a PATH stub that serves fixtures from a
# throwaway mktemp dir and logs every call, so no real repo, variable or
# workflow is touched. Any gh call the stub does not know (such as
# `gh workflow run`) fails and is logged as FORBIDDEN.
# Run from any directory:
#   bash skills/release-train/scripts/tests/test-release-train.sh

set -uo pipefail

PASS=0
FAIL=0
ok()   { echo "PASS: $1"; PASS=$((PASS + 1)); }
fail() { echo "FAIL: $1"; FAIL=$((FAIL + 1)); }

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="$SCRIPT_DIR/../release-train.sh"

ROOT="$(mktemp -d)"
trap 'rm -rf "$ROOT"' EXIT
FAKE_BIN="$ROOT/bin"
mkdir -p "$FAKE_BIN"
export FIX="$ROOT/fix"
export CALLS="$ROOT/calls"

cat > "$FAKE_BIN/gh" <<'STUB'
#!/usr/bin/env bash
# Fixture-driven gh. Ignores --jq and prints what the real jq would print.
echo "$*" >> "$CALLS"
sub="$1 ${2:-}"
case "$sub" in
  "repo view") echo "acme/app"; exit 0 ;;
  "variable get")
    if [ -f "$FIX/var_error" ]; then echo "HTTP 403: Resource not accessible" >&2; exit 1; fi
    if [ -f "$FIX/var" ]; then cat "$FIX/var"; exit 0; fi
    echo "variable RELEASE_HOLD was not found" >&2; exit 1 ;;
  "variable set")
    shift 2; shift   # NAME
    while [ $# -gt 0 ]; do
      case "$1" in --body) printf '%s' "$2" > "$FIX/var"; shift 2 ;; *) shift ;; esac
    done
    exit 0 ;;
  "variable delete") rm -f "$FIX/var"; exit 0 ;;
  "run list")
    wf=''; json=''
    while [ $# -gt 0 ]; do
      case "$1" in --workflow) wf=$2; shift 2 ;; --json) json=$2; shift 2 ;; *) shift ;; esac
    done
    if [ "$json" = status,url ]; then f="$FIX/active/$wf"; else f="$FIX/runs/$wf"; fi
    [ -f "$f" ] && cat "$f"; exit 0 ;;
  "run view") f="$FIX/jobs/$3"; [ -f "$f" ] && cat "$f"; exit 0 ;;
  api*)
    path=''
    for a in "$@"; do case "$a" in repos/*) path=$a ;; esac; done
    rest=${path#repos/acme/app/}
    case "$rest" in
      contents/.github/workflows)
        [ -f "$FIX/workflows.list" ] || { echo "HTTP 404" >&2; exit 1; }
        cat "$FIX/workflows.list"; exit 0 ;;
      contents/*)
        f="$FIX/files/${rest#contents/}"
        [ -f "$f" ] || { echo "HTTP 404" >&2; exit 1; }
        cat "$f"; exit 0 ;;
      git/matching-refs/pipeline/versions/)
        [ -f "$FIX/refs/versions" ] && cut -f1 "$FIX/refs/versions"; exit 0 ;;
      git/matching-refs/pipeline/*)
        key=${rest#git/matching-refs/pipeline/}; key=${key%/}; key=${key//\//_}
        [ -f "$FIX/refs/$key" ] && cat "$FIX/refs/$key"; exit 0 ;;
      check-runs/*/annotations)
        id=${rest#check-runs/}; id=${id%/annotations}
        [ -f "$FIX/annotations/$id" ] && cat "$FIX/annotations/$id"; exit 0 ;;
    esac ;;
esac
echo "FORBIDDEN $*" >> "$CALLS"
echo "stub gh: unexpected call: $*" >&2
exit 99
STUB
chmod +x "$FAKE_BIN/gh"
export PATH="$FAKE_BIN:$PATH"

SHA_A=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
SHA_B=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
SHA_C=cccccccccccccccccccccccccccccccccccccccc
SHA_D=dddddddddddddddddddddddddddddddddddddddd

# A conforming app: promote caller with the hold wired, internal caller,
# ios + android, ios at 12, android at 11, last release 9.
setup_fixture() {
  rm -rf "$FIX" "$CALLS"
  mkdir -p "$FIX/files/.github/workflows" "$FIX/refs" "$FIX/runs" "$FIX/active" "$FIX/jobs" "$FIX/annotations"
  : > "$CALLS"
  printf '%s\n' .github/workflows/release-promote.yml .github/workflows/release-internal.yml .github/workflows/ci.yml README.md > "$FIX/workflows.list"
  cat > "$FIX/files/.github/workflows/release-promote.yml" <<'EOF'
jobs:
  promote:
    uses: dokipen/mobile-pipeline/.github/workflows/release-promote.yml@0123456789abcdef0123456789abcdef01234567
    with:
      pipeline-ref: 0123456789abcdef0123456789abcdef01234567
      hold: ${{ vars.RELEASE_HOLD }}
EOF
  cat > "$FIX/files/.github/workflows/release-internal.yml" <<'EOF'
jobs:
  release:
    uses: dokipen/mobile-pipeline/.github/workflows/release-internal.yml@0123456789abcdef0123456789abcdef01234567
EOF
  echo "name: CI" > "$FIX/files/.github/workflows/ci.yml"
  cat > "$FIX/files/mise.toml" <<'EOF'
[settings]
locked = true

[vars]
pipeline_platforms = "ios android"  # shipped

[tasks.verify]
run = "true"
EOF
  printf 'refs/pipeline/internal/ios/12\t%s\nrefs/pipeline/internal/ios/11\t%s\n' "$SHA_C" "$SHA_B" > "$FIX/refs/internal_ios"
  printf 'refs/pipeline/internal/android/10\t%s\nrefs/pipeline/internal/android/11\t%s\n' "$SHA_D" "$SHA_B" > "$FIX/refs/internal_android"
  printf 'refs/pipeline/releases/9\t%s\nrefs/pipeline/releases/7\t%s\n' "$SHA_A" "$SHA_D" > "$FIX/refs/releases"
  printf 'refs/pipeline/versions/2026.11.9\nrefs/pipeline/versions/2026.12.11\nrefs/pipeline/versions/2026.12.12\n' > "$FIX/refs/versions"
  printf '501\tcompleted\tsuccess\t2026-12-03T10:00:00Z\tpush\thttps://github.com/acme/app/actions/runs/501\n' > "$FIX/runs/release-internal.yml"
  {
    printf '402\tcompleted\tsuccess\t2026-12-01T14:00:00Z\tschedule\thttps://github.com/acme/app/actions/runs/402\n'
    printf '401\tcompleted\tsuccess\t2026-11-24T14:00:00Z\tschedule\thttps://github.com/acme/app/actions/runs/401\n'
    printf '400\tcompleted\tfailure\t2026-11-17T14:00:00Z\tschedule\thttps://github.com/acme/app/actions/runs/400\n'
  } > "$FIX/runs/release-promote.yml"
  printf '9001\tpromote / plan\tsuccess\n9002\tpromote / promote (ios)\tsuccess\n9003\tpromote / record\tsuccess\n' > "$FIX/jobs/402"
  printf '9011\tpromote / plan\tsuccess\n9013\tpromote / record\tskipped\n' > "$FIX/jobs/401"
  echo "Release train held" > "$FIX/annotations/9011"
  printf '9021\tpromote / plan\tsuccess\n9022\tpromote / smoke-android\tfailure\n9023\tpromote / record\tskipped\n' > "$FIX/jobs/400"
}

run() { OUT=$(bash "$SCRIPT" "$@" 2>&1); RC=$?; }
has()    { if printf '%s\n' "$OUT" | grep -qF -- "$2"; then ok "$1"; else fail "$1 (missing '$2')"; printf '%s\n' "$OUT" | sed -e 's/^/    /'; fi; }
hasnt()  { if printf '%s\n' "$OUT" | grep -qF -- "$2"; then fail "$1 (unexpected '$2')"; else ok "$1"; fi; }
rc_is()  { if [ "$RC" = "$2" ]; then ok "$1"; else fail "$1 (exit $RC, want $2)"; printf '%s\n' "$OUT" | sed -e 's/^/    /'; fi; }
called()    { if grep -qF -- "$2" "$CALLS"; then ok "$1"; else fail "$1 (no call '$2')"; fi; }
notcalled() { if grep -qF -- "$2" "$CALLS"; then fail "$1 (called '$2')"; else ok "$1"; fi; }

# ------------------------------------------------------------------ status
setup_fixture
run status --repo acme/app
rc_is "status exits 0" 0
has "status names platforms" "Platforms: ios android"
has "status: train running when unset" "Train: running (RELEASE_HOLD not set)"
has "status: latest ios build" "ios: build 12 (2026.12.12) at cccccccccccc"
has "status: latest android build (numeric, not lexical)" "android: build 11 (2026.12.11) at bbbbbbbbbbbb"
has "status: latest internal run" "Latest .github/workflows/release-internal.yml run: success"
has "status: last release" "build 9 (2026.11.9) at aaaaaaaaaaaa"
has "status: what is in review / phased" "Submitted for review on Apple"
has "status: says rollout % is not recorded" "the pipeline records none of it"
has "status: next train is the build on every platform" "Next train: build 11 (2026.12.11)"
has "status: promoted run from record job" "schedule: promoted (success)"
has "status: held run from plan annotation" "schedule: held (success)"
has "status: smoke-failed run" "schedule: smoke-failed (failure)"
hasnt "status: no wiring warning" "WARNING"

setup_fixture
rm -f "$FIX/runs/release-internal.yml"
cat > "$FIX/files/.github/workflows/release-promote.yml" <<'EOF'
jobs:
  promote:
    uses: "dokipen/mobile-pipeline/.github/workflows/release-promote.yml@0123456789abcdef0123456789abcdef01234567"
    with:
      hold: "${{ vars.RELEASE_HOLD }}"
EOF
run status
rc_is "status with repo from cwd and quoted uses/hold" 0
called "repo from gh repo view" "repo view"
hasnt "quoted hold still counts as wired" "WARNING"

setup_fixture
printf 'waiting for the login fix' > "$FIX/var"
run status --repo acme/app
has "status: held" "Train: HELD (RELEASE_HOLD = 'waiting for the login fix')"
has "status: next train held" "would promote build 11 (2026.12.11), but the train is held"

for v in false OFF ' No ' 0; do
  setup_fixture
  printf '%s' "$v" > "$FIX/var"
  run status --repo acme/app
  has "status: '$v' does not hold" "which does not hold"
done

setup_fixture
printf 'refs/pipeline/releases/11\t%s\n' "$SHA_B" > "$FIX/refs/releases"
run status --repo acme/app
has "status: nothing new when newest common build is released" "Next train: nothing new"

setup_fixture
rm -f "$FIX/refs/internal_android" "$FIX/refs/releases"
run status --repo acme/app
has "status: platform with no build" "android: no internal build yet"
has "status: nothing on every platform" "Next train: nothing to promote"
has "status: no release yet" "Last release: none recorded yet"

setup_fixture
touch "$FIX/var_error"
run status --repo acme/app
rc_is "status: unreadable hold is an error, not 'running'" 1
hasnt "status: unreadable hold never says running" "Train: running"

# ------------------------------------------------------------------ contract
setup_fixture
rm -f "$FIX/workflows.list"
run status --repo acme/app
rc_is "no workflows: exit 3" 3
has "no workflows: says so plainly" "NOT A CONTRACT REPO: acme/app"

setup_fixture
printf '%s\n' .github/workflows/ci.yml > "$FIX/workflows.list"
run status --repo acme/app
rc_is "no promote caller: exit 3" 3
has "no promote caller: names the workflow" "release-promote.yml"

setup_fixture
printf '[vars]\nother = "x"\n[tasks.x]\npipeline_platforms = "ios"\n' > "$FIX/files/mise.toml"
run status --repo acme/app
rc_is "no pipeline_platforms under [vars]: exit 3" 3
has "no pipeline_platforms: says so" "sets no pipeline_platforms under [vars]"

setup_fixture
mkdir -p "$FIX/files/app"
mv "$FIX/files/mise.toml" "$FIX/files/app/mise.toml"
printf '      app-path: app\n' >> "$FIX/files/.github/workflows/release-promote.yml"
run status --repo acme/app
rc_is "app-path: reads app/mise.toml" 0
has "app-path: platforms from app/mise.toml" "Platforms: ios android"

setup_fixture
printf '      app-path: ../evil\n' >> "$FIX/files/.github/workflows/release-promote.yml"
run status --repo acme/app
rc_is "app-path with .. is refused" 1

setup_fixture
printf '      platforms: "ios"\n' >> "$FIX/files/.github/workflows/release-promote.yml"
run status --repo acme/app
has "platforms input overrides mise.toml" "Platforms: ios"

run status --repo 'acme/app;rm'
rc_is "bad --repo is a usage error" 2

# ------------------------------------------------------------------ hold
setup_fixture
run hold --repo acme/app --reason 'waiting for the login fix'
rc_is "hold exits 0" 0
has "hold says what it changed" "HELD: set RELEASE_HOLD on acme/app to 'waiting for the login fix' (was not set)."
if [ "$(cat "$FIX/var")" = 'waiting for the login fix' ]; then ok "hold set the variable"; else fail "hold set the variable"; fi
called "hold uses gh variable set" "variable set RELEASE_HOLD --body waiting for the login fix --repo acme/app"

setup_fixture
printf 'old reason' > "$FIX/var"
run hold --repo acme/app --reason 'new reason'
has "hold reports the previous value" "(was 'old reason')"

setup_fixture
printf 'https://github.com/acme/app/actions/runs/403\n' > "$FIX/active/release-promote.yml"
run hold --repo acme/app --reason 'stop'
has "hold warns about a run in progress" "applies from the next run"
has "hold lists the run in progress" "  https://github.com/acme/app/actions/runs/403"

for v in off FALSE 0 ' no ' ''; do
  setup_fixture
  run hold --repo acme/app --reason "$v"
  rc_is "hold refuses reason '$v' that would not hold" 2
  notcalled "hold '$v' sets nothing" "variable set"
done

setup_fixture
run hold --repo acme/app --reason "$(printf 'line1\nline2\t%0120d' 0)"
rc_is "hold with control chars and long text" 0
v=$(cat "$FIX/var")
if [ "${#v}" -le 100 ] && ! printf '%s' "$v" | LC_ALL=C grep -q '[[:cntrl:]]'; then ok "hold reason cleaned and cut at 100"; else fail "hold reason cleaned (got '${v}')"; fi

setup_fixture
sed -i.bak '/hold:/d' "$FIX/files/.github/workflows/release-promote.yml"
run hold --repo acme/app --reason 'x'
rc_is "hold when caller does not wire RELEASE_HOLD: exit 3" 3
has "hold not wired: says nothing changed" "Nothing changed."
notcalled "hold not wired: sets nothing" "variable set"
run status --repo acme/app
has "status warns when the hold is not wired" "WARNING"

setup_fixture
rm -f "$FIX/workflows.list"
run hold --repo acme/app --reason 'x'
rc_is "hold on a non-contract repo: exit 3" 3
notcalled "hold on a non-contract repo sets nothing" "variable set"

run hold --repo acme/app
rc_is "hold without --reason is a usage error" 2
run unhold --repo acme/app --reason x
rc_is "unhold with --reason is a usage error" 2

# ------------------------------------------------------------------ unhold
setup_fixture
printf 'waiting' > "$FIX/var"
run unhold --repo acme/app
rc_is "unhold exits 0" 0
has "unhold says what it changed" "RELEASED HOLD: deleted RELEASE_HOLD on acme/app (was 'waiting')."
has "unhold says it starts nothing" "This script does not start it."
if [ ! -f "$FIX/var" ]; then ok "unhold deleted the variable"; else fail "unhold deleted the variable"; fi

setup_fixture
printf 'false' > "$FIX/var"
run unhold --repo acme/app
has "unhold of a non-holding value says so" "which did not hold the train"

setup_fixture
run unhold --repo acme/app
rc_is "unhold when not held exits 0" 0
has "unhold when not held: nothing changed" "NOT HELD: RELEASE_HOLD is not set on acme/app. Nothing changed."
notcalled "unhold when not held deletes nothing" "variable delete"

setup_fixture
touch "$FIX/var_error"
run unhold --repo acme/app
rc_is "unhold with unreadable hold is an error" 1
notcalled "unhold with unreadable hold deletes nothing" "variable delete"

# ------------------------------------------------------------------ no release path
# Every test above ran through the stub; none may have reached a gh call the
# stub does not know, and none may start, re-run or cancel a workflow.
ALL_CALLS="$ROOT/all-calls"
: > "$ALL_CALLS"
for sub in status hold unhold; do
  setup_fixture
  printf 'x' > "$FIX/var"
  if [ "$sub" = hold ]; then bash "$SCRIPT" hold --repo acme/app --reason r >/dev/null 2>&1; else bash "$SCRIPT" "$sub" --repo acme/app >/dev/null 2>&1; fi
  cat "$CALLS" >> "$ALL_CALLS"
done
if grep -q FORBIDDEN "$ALL_CALLS"; then fail "no unknown gh call"; grep FORBIDDEN "$ALL_CALLS"; else ok "no unknown gh call"; fi
if grep -Eq '^(workflow|run (rerun|cancel|delete|watch))' "$ALL_CALLS"; then fail "no workflow start/re-run/cancel"; else ok "no workflow start/re-run/cancel"; fi
if grep -Eq -- '--method|-X|-f |-F ' "$ALL_CALLS"; then fail "no gh api write"; else ok "no gh api write"; fi
# Source: no store tooling, no release tasks, no workflow triggers.
if grep -Eqi 'fastlane|mise run|gh workflow|run rerun|ship_|release:promote|release:internal' "$SCRIPT"; then
  fail "script has no release, store or workflow-trigger command"
  grep -Eni 'fastlane|mise run|gh workflow|run rerun|ship_|release:promote|release:internal' "$SCRIPT"
else
  ok "script has no release, store or workflow-trigger command"
fi

echo
echo "Passed: $PASS  Failed: $FAIL"
[ "$FAIL" -eq 0 ]
