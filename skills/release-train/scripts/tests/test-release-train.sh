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
# Fixture-driven gh. Fixtures are simple text files; the stub turns them into
# the JSON the real API returns and runs the caller's --jq filter through real
# jq, so the script's filters are tested too. Only an allowlist of read calls
# plus `variable set/delete` is served; anything else is logged FORBIDDEN.
echo "$*" >> "$CALLS"
forbid() { echo "FORBIDDEN $*" >> "$CALLS"; echo "stub gh: unexpected call: $*" >&2; exit 99; }
jqexpr=''
args=("$@")
for ((i = 0; i < ${#args[@]}; i++)); do
  [ "${args[$i]}" = --jq ] && jqexpr=${args[$((i + 1))]}
done
emit() { if [ -n "$jqexpr" ]; then jq -r "$jqexpr"; else cat; fi; }
# "a<TAB>b..." lines -> JSON array of objects; "-" is null.
tsv_json() {
  jq -R -s --arg keys "$1" '
    ($keys | split(",")) as $k
    | split("\n") | map(select(length > 0) | split("\t")
      | [range(0; $k | length) as $i | {key: $k[$i], value: (if .[$i] == "-" then null else .[$i] end)}]
      | from_entries)'
}
sub="$1 ${2:-}"
case "$sub" in
  "repo view") echo "acme/app"; exit 0 ;;
  "variable get")
    if [ -f "$FIX/var_error" ]; then echo "HTTP 403: Resource not accessible by integration" >&2; exit 1; fi
    if [ -f "$FIX/var" ]; then cat "$FIX/var"; exit 0; fi
    echo "variable $3 was not found" >&2; exit 1 ;;
  "variable set" | "variable delete")
    # Only RELEASE_HOLD on the repo under test.
    [ "${3:-}" = RELEASE_HOLD ] || forbid "$@"
    [ "${*: -2:1}" = --repo ] && [ "${*: -1}" = acme/app ] || forbid "$@"
    ;;
esac
case "$sub" in
  "variable set")
    [ -f "$FIX/set_fail" ] && { echo "HTTP 403: Must have admin rights" >&2; exit 1; }
    [ -f "$FIX/set_noop" ] && exit 0
    shift 3
    while [ $# -gt 0 ]; do
      case "$1" in --body) printf '%s' "$2" > "$FIX/var"; shift 2 ;; *) shift ;; esac
    done
    exit 0 ;;
  "variable delete")
    [ -f "$FIX/del_fail" ] && { echo "HTTP 403: Must have admin rights" >&2; exit 1; }
    [ -f "$FIX/del_noop" ] && exit 0
    rm -f "$FIX/var"; exit 0 ;;
  "run list")
    wf=''
    while [ $# -gt 0 ]; do case "$1" in --workflow) wf=$2; shift 2 ;; *) shift ;; esac; done
    f="$FIX/runs/$wf"
    { [ -f "$f" ] && cat "$f"; true; } | tsv_json databaseId,status,conclusion,createdAt,event,url |
      jq 'map(.databaseId |= tonumber)' | emit
    exit 0 ;;
  "run view")
    f="$FIX/jobs/$3"
    { [ -f "$f" ] && cat "$f"; true; } | tsv_json databaseId,name,conclusion |
      jq '{jobs: map(.databaseId |= tonumber)}' | emit
    exit 0 ;;
  api*)
    path=''
    # GET only: the flags the script needs and nothing else.
    shift
    while [ $# -gt 0 ]; do
      case "$1" in
        repos/*) path=$1; shift ;;
        --paginate) shift ;;
        --jq) shift 2 ;;
        -H) [ "${2:-}" = 'Accept: application/vnd.github.raw+json' ] || forbid api "$@"; shift 2 ;;
        *) forbid api "$@" ;;
      esac
    done
    if [ -f "$FIX/api_fail" ] && [ "${path%"$(cat "$FIX/api_fail")"}" != "$path" ]; then
      echo "gh: Bad Gateway (HTTP 502)" >&2; exit 1
    fi
    notfound() { echo '{"message":"Not Found","status":"404"}'; echo "gh: Not Found (HTTP 404)" >&2; exit 1; }
    [ "$path" = repos/acme/app ] && { echo '{"full_name": "acme/app"}' | emit; exit 0; }
    case "$path" in repos/acme/app/*) ;; *) notfound ;; esac
    rest=${path#repos/acme/app/}
    case "$rest" in
      contents/.github/workflows)
        [ -f "$FIX/workflows.list" ] || notfound
        jq -R -s 'split("\n") | map(select(length > 0) | {path: ., type: "file", name: (split("/") | last)})
          + [{path: ".github/workflows/shared", type: "dir", name: "shared"}]' "$FIX/workflows.list" | emit
        exit 0 ;;
      contents/*)
        f="$FIX/files/${rest#contents/}"
        [ -f "$f" ] || notfound
        cat "$f"; exit 0 ;;
      git/matching-refs/pipeline/*)
        key=${rest#git/matching-refs/pipeline/}; key=${key%/}; key=${key//\//_}
        f="$FIX/refs/$key"
        # versions fixtures are bare ref names; give them a sha.
        { [ -f "$f" ] && awk -F'\t' '{ print $1 "\t" ($2 == "" ? "0000000000000000000000000000000000000000" : $2) }' "$f"; true; } |
          tsv_json ref,sha | jq 'map({ref, object: {sha, type: "commit"}})' | emit
        exit 0 ;;
      check-runs/*/annotations)
        id=${rest#check-runs/}; id=${id%/annotations}
        f="$FIX/annotations/$id"
        { [ -f "$f" ] && cat "$f"; true; } | tsv_json title | jq 'map(. + {annotation_level: "notice"})' | emit
        exit 0 ;;
    esac ;;
esac
forbid "$@"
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
  [ -f "$CALLS" ] && cat "$CALLS" >> "$ROOT/every-call"
  rm -rf "$FIX" "$CALLS"
  mkdir -p "$FIX/files/.github/workflows" "$FIX/refs" "$FIX/runs" "$FIX/jobs" "$FIX/annotations"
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
has "status: train running when unset" "Train: running (RELEASE_HOLD not set on the repo; an organization-level"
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
hasnt "status: no warning" "WARNING"
hasnt "status: not NOT held" "NOT held"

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

# Runs not yet finished have no conclusion; the columns must not shift.
setup_fixture
printf '601\tin_progress\t-\t2026-12-04T09:00:00Z\tpush\thttps://github.com/acme/app/actions/runs/601\n' > "$FIX/runs/release-internal.yml"
printf '403\tqueued\t-\t2026-12-08T14:00:00Z\tschedule\thttps://github.com/acme/app/actions/runs/403\n' > "$FIX/runs/release-promote.yml"
run status --repo acme/app
has "in-progress internal run keeps its columns" "Latest .github/workflows/release-internal.yml run: in_progress (2026-12-04T09:00:00Z) https://github.com/acme/app/actions/runs/601"
has "queued promote run keeps its columns" "2026-12-08T14:00:00Z schedule: queued https://github.com/acme/app/actions/runs/403"

setup_fixture
printf '405\tcompleted\tsuccess\t2026-12-02T14:00:00Z\tworkflow_dispatch\thttps://github.com/acme/app/actions/runs/405\n' > "$FIX/runs/release-promote.yml"
printf '9051\tpromote / plan\tsuccess\n9052\tpromote / promote (ios)\tsuccess\n9053\tpromote / record\tskipped\n' > "$FIX/jobs/405"
run status --repo acme/app
has "dry run promote is labelled dry-run" "workflow_dispatch: dry-run (success)"

setup_fixture
printf '406\tcompleted\tsuccess\t2026-12-02T14:00:00Z\tschedule\thttps://github.com/acme/app/actions/runs/406\n' > "$FIX/runs/release-promote.yml"
printf '9061\tpromote / plan\tsuccess\n9063\tpromote / record\tskipped\n' > "$FIX/jobs/406"
echo "Nothing new to promote" > "$FIX/annotations/9061"
run status --repo acme/app
has "nothing-new run from plan annotation" "schedule: nothing-new (success)"

setup_fixture
printf 'refs/pipeline/versions/2026.11.9\nrefs/pipeline/versions/2026.12.12\n' > "$FIX/refs/versions"
run status --repo acme/app
has "next build without a version ref warns" "WARNING: build 11 has no refs/pipeline/versions/ ref"

# gh failures are errors, never "absent" (matched as a path suffix).
for frag in contents/.github/workflows contents/.github/workflows/release-promote.yml contents/mise.toml matching-refs/pipeline/internal/ios/ matching-refs/pipeline/releases/ matching-refs/pipeline/versions/; do
  setup_fixture
  printf '%s' "$frag" > "$FIX/api_fail"
  run status --repo acme/app
  rc_is "gh failure on $frag exits 1" 1
  hasnt "gh failure on $frag is not 'not a contract'" "NOT A CONTRACT REPO"
  hasnt "gh failure on $frag never says no build" "no internal build yet"
  has "gh failure on $frag shows the error" "HTTP 502"
done

# Numeric, not lexical: 100 > 99 > 9, all in one ref list.
setup_fixture
printf 'refs/pipeline/internal/ios/9\t%s\nrefs/pipeline/internal/ios/100\t%s\nrefs/pipeline/internal/ios/99\t%s\n' "$SHA_A" "$SHA_C" "$SHA_B" > "$FIX/refs/internal_ios"
printf 'refs/pipeline/releases/9\t%s\nrefs/pipeline/releases/10\t%s\n' "$SHA_A" "$SHA_D" > "$FIX/refs/releases"
run status --repo acme/app
has "latest ios build compared numerically" "ios: build 100 at cccccccccccc"
has "last release compared numerically" "Last release (refs/pipeline/releases/<N>): build 10 at dddddddddddd"

# Several builds on every platform: the newest common one is next.
setup_fixture
printf 'refs/pipeline/internal/ios/12\t%s\nrefs/pipeline/internal/ios/10\t%s\nrefs/pipeline/internal/ios/11\t%s\n' "$SHA_C" "$SHA_D" "$SHA_B" > "$FIX/refs/internal_ios"
printf 'refs/pipeline/internal/android/9\t%s\nrefs/pipeline/internal/android/11\t%s\nrefs/pipeline/internal/android/10\t%s\n' "$SHA_A" "$SHA_B" "$SHA_D" > "$FIX/refs/internal_android"
run status --repo acme/app
has "next train is the newest build on every platform" "Next train: build 11 (2026.12.11)"
called "matching-refs is paginated" "api --paginate repos/acme/app/git/matching-refs/pipeline/internal/ios/"
called "versions refs are paginated" "api --paginate repos/acme/app/git/matching-refs/pipeline/versions/"

setup_fixture
printf '407\tcompleted\tfailure\t2026-12-02T14:00:00Z\tschedule\thttps://github.com/acme/app/actions/runs/407\n408\tcompleted\tcancelled\t2026-12-01T14:00:00Z\tschedule\thttps://github.com/acme/app/actions/runs/408\n' > "$FIX/runs/release-promote.yml"
printf '9071\tpromote / plan\tsuccess\n9072\tpromote / promote (ios)\tfailure\n' > "$FIX/jobs/407"
printf '9081\tpromote / plan\tcancelled\n' > "$FIX/jobs/408"
run status --repo acme/app
has "failed promote run" "schedule: failed (failure)"
has "cancelled promote run" "schedule: cancelled (cancelled)"

setup_fixture
printf '   ' > "$FIX/var"
run status --repo acme/app
has "whitespace-only hold does not hold" "which does not hold"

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

for bad in 'acme/app;rm' 'acme/..' '../x' '-x/app' 'acme/.' 'acme'; do
  run status --repo "$bad"
  rc_is "bad --repo '$bad' is a usage error" 2
done

# Only the release-promote job's own inputs count, and comments never match.
setup_fixture
cat > "$FIX/files/.github/workflows/release-promote.yml" <<'YML'
# uses: dokipen/mobile-pipeline/.github/workflows/release-promote.yml@0123
jobs:
  internal:
    uses: dokipen/mobile-pipeline/.github/workflows/release-internal.yml@0123456789abcdef0123456789abcdef01234567
    with:
      app-path: wrong
      platforms: web
      hold: ${{ vars.RELEASE_HOLD }}
  promote:
    # the train
    uses: dokipen/mobile-pipeline/.github/workflows/release-promote.yml@0123456789abcdef0123456789abcdef01234567
    with:
      pipeline-ref: 0123456789abcdef0123456789abcdef01234567
  after:
    runs-on: ubuntu-latest
    steps:
      - run: echo "hold: ${{ vars.RELEASE_HOLD }}"
YML
run status --repo acme/app
rc_is "two jobs in one file: status ok" 0
has "two jobs: platforms not taken from the internal job" "Platforms: ios android"
has "two jobs: hold under another job does not count" "Train: NOT held."

setup_fixture
printf '# uses: dokipen/mobile-pipeline/.github/workflows/release-promote.yml@0123\n' > "$FIX/files/.github/workflows/release-promote.yml"
run status --repo acme/app
rc_is "commented-out caller is not a contract" 3

for bad in 'ios *' 'ios ../x' 'IOS' 'ios;rm'; do
  setup_fixture
  printf '[vars]\npipeline_platforms = "%s"\n' "$bad" > "$FIX/files/mise.toml"
  run status --repo acme/app
  rc_is "platforms '$bad' refused" 1
done

setup_fixture
printf '[vars]\npipeline_platforms = "  ios\t android "\n' > "$FIX/files/mise.toml"
run status --repo acme/app
has "platforms whitespace normalised" "Platforms: ios android"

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
printf '403\tin_progress\t-\t2026-12-08T14:00:00Z\tschedule\thttps://github.com/acme/app/actions/runs/403\n' >> "$FIX/runs/release-promote.yml"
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
has "status says NOT held when the hold is not wired" "Train: NOT held. .github/workflows/release-promote.yml does not pass hold"
printf 'stop' > "$FIX/var"
run status --repo acme/app
has "unwired hold set: says nothing reads it" "(the variable is set to 'stop', but nothing reads it)"
hasnt "unwired hold set: never says HELD" "Train: HELD"

setup_fixture
rm -f "$FIX/workflows.list"
run hold --repo acme/app --reason 'x'
rc_is "hold on a non-contract repo: exit 3" 3
notcalled "hold on a non-contract repo sets nothing" "variable set"

# Writes must be confirmed by reading back.
setup_fixture
touch "$FIX/set_noop"
run hold --repo acme/app --reason 'stop'
rc_is "hold not confirmed on read-back: exit 1" 1
has "hold not confirmed: says so" "still not set on acme/app after setting it"
hasnt "hold not confirmed: never says HELD" "HELD:"

setup_fixture
printf 'old' > "$FIX/var"
touch "$FIX/set_noop"
run hold --repo acme/app --reason 'new'
rc_is "hold read-back mismatch: exit 1" 1
has "hold read-back mismatch: says so" "reads 'old', not 'new', after setting it"

setup_fixture
touch "$FIX/set_fail"
run hold --repo acme/app --reason 'stop'
rc_is "gh variable set failing: exit 1" 1
has "gh variable set failing: nothing changed" "Nothing changed."

setup_fixture
touch "$FIX/var_error"
run hold --repo acme/app --reason 'stop'
rc_is "hold with unreadable hold: exit 1" 1
notcalled "hold with unreadable hold sets nothing" "variable set"

setup_fixture
printf 'waiting' > "$FIX/var"
touch "$FIX/del_noop"
run unhold --repo acme/app
rc_is "unhold not confirmed on read-back: exit 1" 1
has "unhold not confirmed: says so" "still set on acme/app after deleting it"

setup_fixture
printf 'waiting' > "$FIX/var"
touch "$FIX/del_fail"
run unhold --repo acme/app
rc_is "gh variable delete failing: exit 1" 1
has "gh variable delete failing: nothing changed" "Nothing changed."

setup_fixture
run hold --repo acme/app --reason '--repo other/app'
rc_is "reason that looks like a flag is just text" 0
if [ "$(cat "$FIX/var")" = '--repo other/app' ]; then ok "flag-like reason stored as the value"; else fail "flag-like reason stored as the value"; fi

for args in '' 'bogus' 'status --bogus' 'status --repo'; do
  # shellcheck disable=SC2086 # split on purpose
  run $args
  rc_is "usage error for '$args'" 2
done
run --help
rc_is "--help exits 0" 0

# CRLF workflow with blank lines inside the job.
setup_fixture
# shellcheck disable=SC2016 # literal ${{ }} for the workflow
printf 'jobs:\r\n\r\n  promote:\r\n\r\n    uses: dokipen/mobile-pipeline/.github/workflows/release-promote.yml@0123456789abcdef0123456789abcdef01234567\r\n\r\n    with:\r\n      platforms: ios\r\n\r\n      hold: ${{ vars.RELEASE_HOLD }}\r\n' > "$FIX/files/.github/workflows/release-promote.yml"
printf '[vars]\r\npipeline_platforms = "ios android"\r\n' > "$FIX/files/mise.toml"
run status --repo acme/app
rc_is "CRLF workflow: status ok" 0
has "CRLF workflow: platforms from the job" "Platforms: ios"
hasnt "CRLF workflow: hold is wired" "NOT held"

# A repo that does not exist or cannot be seen is not "not a contract".
setup_fixture
run status --repo acme/other
rc_is "unknown repo: exit 1" 1
has "unknown repo: says so" "repo acme/other not found, or this gh login cannot see it"
hasnt "unknown repo: not 'not a contract'" "NOT A CONTRACT REPO"

setup_fixture
run hold --repo acme/app --reason '   stop now  '
rc_is "reason with surrounding spaces is trimmed" 0
if [ "$(cat "$FIX/var")" = 'stop now' ]; then ok "trimmed reason stored"; else fail "trimmed reason stored"; fi

setup_fixture
printf 'x' > "$FIX/var_error"
run status --repo acme/app
has "hold read error names the API failure" "could not read RELEASE_HOLD on acme/app"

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
cat "$CALLS" "$ROOT/every-call" >> "$ALL_CALLS" 2>/dev/null
if grep -q FORBIDDEN "$ALL_CALLS"; then fail "no unknown gh call"; grep FORBIDDEN "$ALL_CALLS"; else ok "no unknown gh call"; fi
if grep -Eq '^(workflow|run (rerun|cancel|delete|watch))' "$ALL_CALLS"; then fail "no workflow start/re-run/cancel"; else ok "no workflow start/re-run/cancel"; fi
if grep -Ev '^(api |variable (get|set|delete) |run (list|view) |repo view)' "$ALL_CALLS" | grep -q .; then
  fail "every gh call is on the allowlist"
  grep -Ev '^(api |variable (get|set|delete) |run (list|view) |repo view)' "$ALL_CALLS" | sort -u
else
  ok "every gh call is on the allowlist"
fi
# Source: no store tooling, no release tasks, no workflow triggers.
if grep -Eq 'gh api[^|]*(-X|--method|-f |-F |--field|--raw-field|--input)' "$SCRIPT"; then
  fail "script has no gh api write"
else
  ok "script has no gh api write"
fi
if grep -Eqi 'fastlane|mise run|gh workflow|run rerun|ship_|release:promote|release:internal' "$SCRIPT"; then
  fail "script has no release, store or workflow-trigger command"
  grep -Eni 'fastlane|mise run|gh workflow|run rerun|ship_|release:promote|release:internal' "$SCRIPT"
else
  ok "script has no release, store or workflow-trigger command"
fi

echo
echo "Passed: $PASS  Failed: $FAIL"
[ "$FAIL" -eq 0 ]
