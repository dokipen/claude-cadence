#!/usr/bin/env bash
# Tests for remote-test.sh, with curl, git and issues stubbed on PATH. No
# network: the curl stub serves canned hub JSON by method and path.
# Run from any directory:
#   bash skills/remote-test/scripts/tests/test-remote-test.sh

set -uo pipefail

PASS=0
FAIL=0

ok()   { echo "PASS: $1"; PASS=$((PASS + 1)); }
fail() { echo "FAIL: $1"; FAIL=$((FAIL + 1)); }

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="$SCRIPT_DIR/../remote-test.sh"

if ! command -v jq >/dev/null 2>&1; then
  echo "ERROR: jq is required to run these tests"
  exit 2
fi

ROOT="$(mktemp -d)"
trap 'rm -rf "$ROOT"' EXIT

BIN="$ROOT/bin"
mkdir -p "$BIN"

# curl stub. Responses live in $STUB_DIR/r/<key>, where <key> is
# "<METHOD> <path>" (path after /api/v1, query dropped) with ' ' and '/' turned
# into '_', e.g. "GET__agents". <key>.<n> is served on the n-th call if present.
# <key>.code holds the HTTP status (default 200); no body file means 404.
# Every argv is appended to $STUB_DIR/calls; the -K config is copied to
# $STUB_DIR/curl.cfg and each request body to $STUB_DIR/body.<n>.
cat > "$BIN/curl" <<'STUB'
#!/usr/bin/env bash
set -u
echo "curl $*" >> "$STUB_DIR/calls"
method=GET out="" cfg="" data="" url=""
while [ $# -gt 0 ]; do
  case "$1" in
    -X) method="$2"; shift 2 ;;
    -o) out="$2"; shift 2 ;;
    -K) cfg="$2"; shift 2 ;;
    -w|-H|--max-time) shift 2 ;;
    --data-binary) data="${2#@}"; shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
[ -n "$cfg" ] && cp "$cfg" "$STUB_DIR/curl.cfg"
path="${url#*/api/v1}"
path="${path%%\?*}"
key="$(printf '%s %s' "$method" "$path" | tr ' /' '__')"
n=$(( $(cat "$STUB_DIR/n.$key" 2>/dev/null || echo 0) + 1 ))
echo "$n" > "$STUB_DIR/n.$key"
if [ -n "$data" ]; then
  m=$(( $(ls "$STUB_DIR" | grep -c '^body\.') + 1 ))
  cp "$data" "$STUB_DIR/body.$m"
fi
f="$STUB_DIR/r/$key.$n"
[ -f "$f" ] || f="$STUB_DIR/r/$key"
code=200
if [ -f "$f" ]; then
  [ -f "$STUB_DIR/r/$key.code" ] && code="$(cat "$STUB_DIR/r/$key.code")"
  cat "$f" > "${out:-/dev/stdout}"
else
  code=404
  echo '{"error":"not found"}' > "${out:-/dev/stdout}"
fi
printf '%s' "$code"
STUB

# git stub, driven by files in $STUB_DIR: remote_sha (ls-remote result; absent
# means the branch is not on origin), local_sha, branch, origin_url.
cat > "$BIN/git" <<'STUB'
#!/usr/bin/env bash
echo "git $*" >> "$STUB_DIR/calls"
case "$1 ${2-}" in
  "rev-parse --show-toplevel") echo "$STUB_DIR/repo" ;;
  "rev-parse --abbrev-ref") cat "$STUB_DIR/branch" ;;
  "rev-parse --verify") [ -f "$STUB_DIR/local_sha" ] && cat "$STUB_DIR/local_sha" ;;
  "remote get-url") cat "$STUB_DIR/origin_url" ;;
  "check-ref-format --branch") exit 0 ;;
  "ls-remote origin")
    [ -f "$STUB_DIR/remote_sha" ] && printf '%s\t%s\n' "$(cat "$STUB_DIR/remote_sha")" "$3"
    exit 0 ;;
  *) exit 1 ;;
esac
STUB

# issues stub: serves $STUB_DIR/projects.json, or fails if absent.
cat > "$BIN/issues" <<'STUB'
#!/usr/bin/env bash
[ -f "$STUB_DIR/projects.json" ] || exit 1
cat "$STUB_DIR/projects.json"
STUB
chmod +x "$BIN/curl" "$BIN/git" "$BIN/issues"

REMOTE_SHA="0123456789abcdef0123456789abcdef01234567"
LOCAL_SHA="fedcba9876543210fedcba9876543210fedcba98"
TOKEN="s3cr3t-token-value"

# agent <name> <os> <status> [profile]
agent() {
  local p="${4:-widgets-claude}"
  printf '{"name":"%s","os":"%s","arch":"arm64","status":"%s","profiles":{"%s":{}}}' "$1" "$2" "$3" "$p"
}

# new_case <name>: fresh fixture dir with a default world; sets STUB_DIR.
new_case() {
  STUB_DIR="$ROOT/$1"
  mkdir -p "$STUB_DIR/r" "$STUB_DIR/repo"
  : > "$STUB_DIR/calls"
  echo "$REMOTE_SHA" > "$STUB_DIR/remote_sha"
  echo "$REMOTE_SHA" > "$STUB_DIR/local_sha"
  echo "817-remote-test" > "$STUB_DIR/branch"
  echo "git@github.com:acme/widgets.git" > "$STUB_DIR/origin_url"
  printf '## Ticket Provider\nprovider: issues-api\nproject_id: widgets\n' > "$STUB_DIR/repo/CLAUDE.md"
  echo '[{"id":"wid","name":"widgets"}]' > "$STUB_DIR/projects.json"
  set_agents "$(agent mac-b darwin online)" "$(agent mac-a darwin online)" "$(agent linux-1 linux online)"
  echo '{"sessions":[]}' > "$STUB_DIR/r/GET__agents_mac-a_sessions"
  echo '{"sessions":[]}' > "$STUB_DIR/r/GET__agents_mac-b_sessions"
  echo '{"sessions":[]}' > "$STUB_DIR/r/GET__agents_pixel-mac_sessions"
  for h in mac-a mac-b pixel-mac; do
    echo '{"session":{"id":"sess-new","name":"x","state":"creating"}}' > "$STUB_DIR/r/POST__agents_${h}_sessions"
  done
  export STUB_DIR
}

set_agents() {
  local IFS=,
  echo "{\"agents\":[$*]}" > "$STUB_DIR/r/GET__agents"
}

# run_rt <args...>: run with stubs; sets RC, OUT, ERR.
run_rt() {
  (cd "$STUB_DIR/repo" && PATH="$BIN:$PATH" CADENCE_API_URL="http://hub.test:4200/" \
    HUB_API_TOKEN="${TOK-$TOKEN}" AGENTD_SESSION_ID="${CALLER-caller-123}" \
    REMOTE_TEST_HOST="${RT_HOST-}" \
    bash "$SCRIPT" "$@" >"$STUB_DIR/out" 2>"$STUB_DIR/err")
  RC=$?
  OUT=$(cat "$STUB_DIR/out")
  ERR=$(cat "$STUB_DIR/err")
}

START=(start --ticket 42 --slug sim-check --instructions "run: xcrun simctl list runtimes")

expect_rc() {
  if [ "$RC" -eq "$2" ]; then ok "$1: exit $2"; else fail "$1: exit $RC, want $2 (stderr: $ERR)"; fi
}

check() {
  local desc="$1"
  shift
  if "$@"; then ok "$desc"; else fail "$desc"; fi
}

no_post()   { ! grep -q -- '-X POST' "$STUB_DIR/calls"; }
no_delete() { ! grep -q -- '-X DELETE' "$STUB_DIR/calls"; }
out_field() { printf '%s' "$OUT" | jq -r "$1"; }
body_prompt() { jq -r '.extra_args[0]' "$STUB_DIR/body.1"; }

# --- unpushed branch refused
new_case unpushed
rm "$STUB_DIR/remote_sha"
run_rt "${START[@]}"
expect_rc "unpushed branch" 1
check "unpushed: message says push" grep -q "not on origin" "$STUB_DIR/err"
check "unpushed: no POST" no_post

# --- origin SHA used, host picked by os (first by name), session created
new_case create
echo "$LOCAL_SHA" > "$STUB_DIR/local_sha"
run_rt "${START[@]}"
expect_rc "create" 0
check "create: warns local differs" grep -q "differs from origin" "$STUB_DIR/err"
check "create: output sha is origin" test "$(out_field .sha)" = "$REMOTE_SHA"
check "create: host is first darwin by name" test "$(out_field .host)" = "mac-a"
check "create: says several matched" grep -q "2 hosts match" "$STUB_DIR/err"
check "create: session id" test "$(out_field .session_id)" = "sess-new"
check "create: session name uses project id" test "$(out_field .session_name)" = "wid-test-42-sim-check"
check "create: profile" test "$(out_field .profile)" = "widgets-claude"
check "create: branch" test "$(out_field .branch)" = "817-remote-test"
check "create: POST body profile" test "$(jq -r .agent_profile "$STUB_DIR/body.1")" = "widgets-claude"
check "create: POST body name" test "$(jq -r .session_name "$STUB_DIR/body.1")" = "wid-test-42-sim-check"
check "create: prompt has origin SHA" grep -q "$REMOTE_SHA" <(body_prompt)
check "create: prompt lacks local SHA" bash -c "! grep -q $LOCAL_SHA '$STUB_DIR/body.1'"
check "create: token not in curl argv" bash -c "! grep -q '$TOKEN' '$STUB_DIR/calls'"
check "create: token sent via -K config" grep -q "Authorization: Bearer $TOKEN" "$STUB_DIR/curl.cfg"
check "create: hub URL has /api/v1" grep -q "http://hub.test:4200/api/v1/agents/mac-a/sessions" "$STUB_DIR/calls"

# --- prompt contents and size
new_case prompt
run_rt "${START[@]}" --device android-device --host mac-b --pr 77
expect_rc "prompt" 0
P="$(body_prompt)"
has() { printf '%s' "$P" | grep -qF -- "$1"; }
check "prompt: header" has "Remote test for ticket #42 (project wid)"
check "prompt: branch" has "Branch: 817-remote-test"
check "prompt: SHA" has "SHA: $REMOTE_SHA"
check "prompt: PR" has "PR: #77"
check "prompt: device" has "Device: android-device"
check "prompt: caller id" has "Caller session: caller-123"
check "prompt: agent_session_send" has "agent_session_send tool"
check "prompt: worktree" has "git worktree add --detach .worktrees/test-42-sim-check $REMOTE_SHA"
check "prompt: adb devices" has "adb devices"
check "prompt: device lock" has "device-lock.sh acquire --wait 600"
check "prompt: gh pr comment" has "gh pr comment 77"
check "prompt: test-only rule" has "test only: no edits, commits, pushes"
check "prompt: no-restart rule" has "Never restart, redeploy or touch installed agentd"
check "prompt: instructions verbatim" has "run: xcrun simctl list runtimes"
check "prompt: <= 4096 bytes" test "$(printf '%s' "$P" | LC_ALL=C wc -c | tr -d ' ')" -le 4096

# --- no android steps for ios
new_case ios
run_rt "${START[@]}" --device ios-simulator
check "ios: no adb step" bash -c "! jq -r '.extra_args[0]' '$STUB_DIR/body.1' | grep -q 'adb devices'"
check "ios: ticket comment" grep -q "on ticket #42" <(body_prompt)

# --- --host override
new_case host-ok
run_rt "${START[@]}" --host mac-b
expect_rc "--host online" 0
check "--host: uses mac-b" test "$(out_field .host)" = "mac-b"

new_case host-offline
set_agents "$(agent mac-a darwin online)" "$(agent mac-b darwin offline)"
run_rt "${START[@]}" --host mac-b
expect_rc "--host offline" 3
check "--host offline: message" grep -q "not online" "$STUB_DIR/err"
check "--host offline: no POST" no_post

new_case host-noprofile
set_agents "$(agent mac-a darwin online)" "$(agent mac-b darwin online other-claude)"
run_rt "${START[@]}" --host mac-b
expect_rc "--host without profile" 3
check "--host without profile: message" grep -q "no profile widgets-claude" "$STUB_DIR/err"

new_case host-unknown
run_rt "${START[@]}" --host nope
expect_rc "--host unknown" 3

new_case env-host
RT_HOST=mac-b run_rt "${START[@]}"
expect_rc "REMOTE_TEST_HOST" 0
check "REMOTE_TEST_HOST: uses mac-b" test "$(out_field .host)" = "mac-b"

# --- CLAUDE.md android_host
new_case android-host
set_agents "$(agent mac-a darwin online)" "$(agent pixel-mac darwin online)"
printf '\n## Remote Test\nios_host: mac-a\nandroid_host: pixel-mac   # the phone\n\n## Other\nandroid_host: wrong\n' \
  >> "$STUB_DIR/repo/CLAUDE.md"
run_rt "${START[@]}" --device android-device
expect_rc "android_host" 0
check "android_host: uses pixel-mac" test "$(out_field .host)" = "pixel-mac"
check "android_host: device in output" test "$(out_field .device)" = "android-device"

# --- no matching host
new_case nohost
set_agents "$(agent linux-1 linux online)" "$(agent mac-a darwin offline)"
run_rt "${START[@]}"
expect_rc "no host" 3
check "no host: lists online hosts with os" grep -q "linux-1 (os=linux" "$STUB_DIR/err"
check "no host: no POST" no_post

# --- duplicate live session
new_case dup-live
echo '{"sessions":[{"id":"s-old","name":"wid-test-42-sim-check","state":"running"}]}' \
  > "$STUB_DIR/r/GET__agents_mac-a_sessions"
run_rt "${START[@]}"
expect_rc "duplicate live" 4
check "duplicate live: prints existing" test "$(out_field .id)" = "s-old"
check "duplicate live: no POST" no_post
check "duplicate live: no DELETE" no_delete

# --- stale stopped duplicate deleted
new_case dup-stale
echo '{"sessions":[{"id":"s-old","name":"wid-test-42-sim-check","state":"stopped"},{"id":"s-other","name":"wid-test-1-x","state":"stopped"}]}' \
  > "$STUB_DIR/r/GET__agents_mac-a_sessions"
echo '{}' > "$STUB_DIR/r/DELETE__agents_mac-a_sessions_s-old"
run_rt "${START[@]}"
expect_rc "duplicate stale" 0
check "duplicate stale: deleted with force" grep -q -- "-X DELETE .*sessions/s-old?force=true" "$STUB_DIR/calls"
check "duplicate stale: other session untouched" bash -c "! grep -q s-other '$STUB_DIR/calls'"
check "duplicate stale: created" test "$(out_field .session_id)" = "sess-new"

# --- dry run: no POST/DELETE, prompt included, caller placeholder
new_case dry
echo '{"sessions":[{"id":"s-old","name":"wid-test-42-sim-check","state":"error"}]}' \
  > "$STUB_DIR/r/GET__agents_mac-a_sessions"
CALLER="" run_rt "${START[@]}" --dry-run
expect_rc "dry run" 0
check "dry run: no POST" no_post
check "dry run: no DELETE" no_delete
check "dry run: prompt in output" bash -c "jq -e '.prompt | test(\"Remote test for ticket #42\")' '$STUB_DIR/out' >/dev/null"

# --- caller id required without --dry-run
new_case nocaller
CALLER="" run_rt "${START[@]}"
expect_rc "no AGENTD_SESSION_ID" 1
check "no AGENTD_SESSION_ID: no POST" no_post

# --- oversized prompt
new_case oversize
head -c 4000 /dev/zero | tr '\0' 'x' > "$STUB_DIR/big.txt"
run_rt start --ticket 42 --slug sim-check --instructions-file "$STUB_DIR/big.txt"
expect_rc "oversized prompt" 5
check "oversized: says shorten" grep -q "shorten the instructions" "$STUB_DIR/err"
check "oversized: no POST" no_post

# --- validation
new_case badslug
run_rt start --ticket 42 --slug Bad_Slug --instructions x
expect_rc "bad slug" 2
run_rt start --ticket 4x --slug ok --instructions x
expect_rc "bad ticket" 2
run_rt start --ticket 42 --slug ok --instructions x --device watch
expect_rc "bad device" 2

# --- prefix fallbacks
new_case prefix-noissues
rm "$STUB_DIR/projects.json"
run_rt "${START[@]}"
check "issues CLI failing: repo-name prefix" test "$(out_field .session_name)" = "widgets-test-42-sim-check"
run_rt "${START[@]}" --prefix custom
check "--prefix wins" test "$(out_field .session_name)" = "custom-test-42-sim-check"

# --- no token: no -K
new_case notoken
TOK="" run_rt "${START[@]}"
expect_rc "no token" 0
check "no token: no -K" bash -c "! grep -q -- ' -K ' '$STUB_DIR/calls'"

# --- status
new_case status
echo '{"session":{"id":"s1","state":"running","waiting_for_input":false}}' > "$STUB_DIR/r/GET__agents_mac-a_sessions_s1"
run_rt status mac-a s1
expect_rc "status" 0
check "status: unwrapped" test "$(out_field .state)" = "running"
run_rt status mac-a gone-id
expect_rc "status 404" 0
check "status 404: gone" test "$(out_field .state)" = "gone"

# --- stop
new_case stop
run_rt stop mac-a missing
expect_rc "stop tolerates 404" 0
echo '{}' > "$STUB_DIR/r/DELETE__agents_mac-a_sessions_s1"
echo 500 > "$STUB_DIR/r/DELETE__agents_mac-a_sessions_s1.code"
run_rt stop mac-a s1
expect_rc "stop on 500" 1

# --- wait
new_case wait-timeout
echo '{"session":{"id":"s1","state":"running","waiting_for_input":false}}' > "$STUB_DIR/r/GET__agents_mac-a_sessions_s1"
run_rt wait mac-a s1 --timeout 1 --interval 0.2
expect_rc "wait timeout" 124
check "wait timeout: prints status" test "$(out_field .state)" = "running"

new_case wait-done
echo '{"session":{"id":"s1","state":"running","waiting_for_input":true}}' > "$STUB_DIR/r/GET__agents_mac-a_sessions_s1.1"
echo '{"session":{"id":"s1","state":"running","waiting_for_input":false}}' > "$STUB_DIR/r/GET__agents_mac-a_sessions_s1.2"
echo '{"session":{"id":"s1","state":"running","waiting_for_input":true}}' > "$STUB_DIR/r/GET__agents_mac-a_sessions_s1"
run_rt wait mac-a s1 --timeout 10 --interval 0.1
expect_rc "wait idle after busy" 0
check "wait: needed busy before idle (3 polls)" test "$(cat "$STUB_DIR/n.GET__agents_mac-a_sessions_s1")" = 3

new_case wait-stopped
echo '{"session":{"id":"s1","state":"stopped"}}' > "$STUB_DIR/r/GET__agents_mac-a_sessions_s1"
run_rt wait mac-a s1 --timeout 10 --interval 0.1
expect_rc "wait stopped" 0
check "wait stopped: state" test "$(out_field .state)" = "stopped"

new_case wait-gone
run_rt wait mac-a s1 --timeout 10 --interval 0.1
expect_rc "wait gone" 0
check "wait gone: state" test "$(out_field .state)" = "gone"

# --- bad hub URL
new_case badurl
(cd "$STUB_DIR/repo" && PATH="$BIN:$PATH" CADENCE_API_URL="ftp://x" bash "$SCRIPT" status a b >/dev/null 2>&1)
RC=$?
ERR=""
expect_rc "non-http hub URL" 1

echo
echo "Passed: $PASS  Failed: $FAIL"
[ "$FAIL" -eq 0 ]
