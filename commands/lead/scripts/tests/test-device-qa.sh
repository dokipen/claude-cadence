#!/usr/bin/env bash
# Tests for device-qa.sh. Self-contained, no network: each case builds a temp
# git repo; attach pushes to a local bare repo as origin, with gh stubbed on
# PATH (it records its args and the comment body).
# Run from any directory:
#   bash commands/lead/scripts/tests/test-device-qa.sh
# Fixtures hold literal backticks in single-quoted strings.
# shellcheck disable=SC2016

set -uo pipefail

PASS=0
FAIL=0

ok()   { echo "PASS: $1"; PASS=$((PASS + 1)); }
fail() { echo "FAIL: $1"; FAIL=$((FAIL + 1)); }

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="$SCRIPT_DIR/../device-qa.sh"

ROOT="$(mktemp -d)"
trap 'rm -rf "$ROOT"' EXIT

BIN="$ROOT/bin"
mkdir -p "$BIN"
export STUB_DIR="$ROOT/stub"
mkdir -p "$STUB_DIR"

# gh stub: records each call in $STUB_DIR/calls; "repo view" prints
# acme/widgets; "pr comment ... --body-file F" copies F to $STUB_DIR/body.
cat > "$BIN/gh" <<'STUB'
#!/usr/bin/env bash
set -u
echo "gh $*" >> "$STUB_DIR/calls"
case "$1 $2" in
  "repo view") echo "acme/widgets" ;;
  "pr comment")
    prev=""
    for a in "$@"; do
      [ "$prev" = "--body-file" ] && cp "$a" "$STUB_DIR/body"
      prev="$a"
    done
    ;;
  *) exit 1 ;;
esac
STUB
chmod +x "$BIN/gh"
export PATH="$BIN:$PATH"

export GIT_AUTHOR_NAME="QA Test" GIT_AUTHOR_EMAIL="qa@example.com"
export GIT_COMMITTER_NAME="QA Test" GIT_COMMITTER_EMAIL="qa@example.com"
export GIT_CONFIG_NOSYSTEM=1

CASE_N=0
# new_repo: fresh repo in $REPO with an initial commit on main and a local
# origin/main ref pointing at it; then a feature branch is checked out.
new_repo() {
  CASE_N=$((CASE_N + 1))
  REPO="$ROOT/repo$CASE_N"
  mkdir -p "$REPO"
  git -C "$REPO" init -q -b main
  echo base > "$REPO/README"
  git -C "$REPO" add README
  git -C "$REPO" commit -q -m base
  git -C "$REPO" update-ref refs/remotes/origin/main HEAD
  git -C "$REPO" checkout -q -b feature
}

# change FILE...: commit changes to FILEs on the feature branch.
change() {
  local f
  for f in "$@"; do
    mkdir -p "$REPO/$(dirname "$f")"
    echo "change" >> "$REPO/$f"
    git -C "$REPO" add "$f"
  done
  git -C "$REPO" commit -q -m change
}

# run_script ARGS...: runs device-qa.sh, sets OUT, ERR, RC.
run_script() {
  RC=0
  OUT="$("$SCRIPT" "$@" 2> "$ROOT/err")" || RC=$?
  ERR="$(cat "$ROOT/err")"
}

expect_rc() {
  if [ "$RC" -eq "$2" ]; then ok "$1: exit $2"; else fail "$1: exit $RC, want $2 (stderr: $ERR)"; fi
}
expect_out() {
  if [ "$OUT" = "$2" ]; then ok "$1: output"; else fail "$1: output was [$OUT], want [$2]"; fi
}
check() {
  local desc="$1"
  shift
  if "$@"; then ok "$desc"; else fail "$desc"; fi
}
not() { ! "$@"; }

# --- plan ---------------------------------------------------------------------

# 1. No QA Triggers section: nothing printed.
new_repo
printf '# Project\n\n## Verification\nmake test\n' > "$REPO/CLAUDE.md"
change ios/Runner/App.swift
run_script plan --dir "$REPO"
expect_rc "no QA Triggers" 0
expect_out "no QA Triggers" ""

# 2. Full section in CLAUDE.md: default capability, backticks, comments,
# unknown capability, fenced decoy, subsection ending at the next ###.
new_repo
cat > "$REPO/CLAUDE.md" <<'EOF'
# Project

```markdown
## QA Triggers
### Device changes
- fenced/ android-device
```

## QA Triggers

Prose about QA.

```
### Device changes
- decoy/ ios-device
```

### Agent-service changes
- `services/agents/`

### Device changes
Some prose line mentioning lib/ that is not a list item.
- `lib/`
- `ios/Runner/` ios-device   # the iPhone
- android/app/ android-device
- `lib/` ios-simulator
- watch/ apple-watch
- (oops)/ ios-device extra words
* `shared/(a|b)/` android-device

### Visual/UI changes
- `ui/` ios-device

#### Deeper heading
- `deep/` ios-device

## Next Section
- `next/` ios-device
EOF
change lib/main.dart ios/Runner/App.swift android/app/build.gradle shared/b/x.kt \
  ui/view.dart deep/x next/y decoy/z fenced/q watch/w
run_script plan --dir "$REPO" --base origin/main
expect_rc "plan" 0
expect_out "plan" "ios-simulator lib/
ios-device ios/Runner/
android-device android/app/
android-device shared/(a|b)/"
check "plan: unknown capability warned" grep -q 'CLAUDE.md:[0-9]*: unknown capability "apple-watch"' "$ROOT/err"
check "plan: unknown capability line named" grep -q -- '- watch/ apple-watch' "$ROOT/err"
check "plan: trailing text warned" grep -q 'unexpected text after the capability' "$ROOT/err"

# 2b. patterns lists everything configured, regardless of the diff.
run_script patterns --dir "$REPO"
expect_rc "patterns" 0
expect_out "patterns" "ios-simulator lib/
ios-device ios/Runner/
android-device android/app/
ios-simulator lib/
android-device shared/(a|b)/"

# 2c. Default --base (origin/main, no origin/HEAD) and --dir (current repo).
RC=0
OUT="$(cd "$REPO" && "$SCRIPT" plan 2> "$ROOT/err")" || RC=$?
ERR="$(cat "$ROOT/err")"
expect_rc "plan defaults" 0
check "plan defaults: matches" [ "$(printf '%s\n' "$OUT" | wc -l | tr -d ' ')" -eq 4 ]

# 3. Only some patterns match; patterns are anchored at the path start; a
# pattern already anchored with ^ works; dedup of the same cap+pattern.
new_repo
cat > "$REPO/CLAUDE.md" <<'EOF'
## QA Triggers
### Device changes
- `ios/` ios-device
- `^android/` android-device
- `lib/`
- lib/ ios-simulator
- `[` ios-device
EOF
change docs/ios/readme.md lib/a.dart
run_script plan --dir "$REPO"
expect_rc "partial match" 0
expect_out "partial match" "ios-simulator lib/"
check "partial match: invalid regex warned" grep -q "invalid pattern '\['" "$ROOT/err"

# 3b. Nothing matches: empty output.
new_repo
cp "$ROOT/repo$((CASE_N - 1))/CLAUDE.md" "$REPO/CLAUDE.md"
change docs/readme.md
run_script plan --dir "$REPO"
expect_rc "no match" 0
expect_out "no match" ""

# 4. AGENTS.md is used when CLAUDE.md lacks the section; CRLF and BOM.
new_repo
printf '# Project\n\n## Verification\nmake\n' > "$REPO/CLAUDE.md"
printf '\357\273\277## QA Triggers\r\n### Device changes\r\n- `app/` android-device\r\n' > "$REPO/AGENTS.md"
change app/x.kt
run_script plan --dir "$REPO"
expect_rc "AGENTS.md" 0
expect_out "AGENTS.md" "android-device app/"

# 5. QA Triggers without a Device changes subsection: nothing.
new_repo
printf '## QA Triggers\n### Visual/UI changes\n- `ui/`\n' > "$REPO/CLAUDE.md"
change ui/a
run_script plan --dir "$REPO"
expect_rc "no Device changes" 0
expect_out "no Device changes" ""

# 6. Bad --base: exit 1.
new_repo
printf '## QA Triggers\n### Device changes\n- `lib/`\n' > "$REPO/CLAUDE.md"
change lib/a
run_script plan --dir "$REPO" --base no-such-ref
expect_rc "bad --base" 1

# 7. Usage errors.
run_script plan --bogus
expect_rc "plan unknown flag" 2
run_script frobnicate
expect_rc "unknown subcommand" 2
run_script --help
expect_rc "--help" 0
check "--help mentions attach" grep -q 'attach' <<<"$OUT"

# --- attach -------------------------------------------------------------------

PNG="$ROOT/shot.png"
printf '\211PNG\r\n\032\n' > "$PNG"
printf 'pretend image data' >> "$PNG"
PNG2="$ROOT/shot2.png"
cp "$PNG" "$PNG2"
printf 'more' >> "$PNG2"
NOTPNG="$ROOT/shot.jpg"
printf 'JFIFxxxxxxxxxxxx' > "$NOTPNG"

new_repo
ORIGIN="$ROOT/origin.git"
git init -q --bare "$ORIGIN"
git -C "$REPO" remote add origin "$ORIGIN"
git -C "$REPO" push -q origin feature
echo "dirty" >> "$REPO/README"
echo "untracked" > "$REPO/untracked.txt"
HEAD_BEFORE="$(git -C "$REPO" rev-parse HEAD)"
STATUS_BEFORE="$(git -C "$REPO" status --porcelain)"
INDEX_BEFORE="$(git -C "$REPO" ls-files -s)"

# run_attach ARGS...: device-qa.sh attach from inside $REPO.
run_attach() {
  RC=0
  rm -f "$STUB_DIR/calls" "$STUB_DIR/body"
  OUT="$(cd "$REPO" && "$SCRIPT" attach "$@" 2> "$ROOT/err")" || RC=$?
  ERR="$(cat "$ROOT/err")"
}
branch_tip() { git --git-dir="$ORIGIN" rev-parse -q --verify refs/heads/qa-screenshots 2>/dev/null; }

# 8. --dry-run pushes nothing and comments nothing.
run_attach --pr 12 --device ios-simulator --file "$PNG" --dry-run
expect_rc "dry run" 0
check "dry run: no branch on origin" [ -z "$(branch_tip)" ]
check "dry run: no comment" not grep -q 'pr comment' "$STUB_DIR/calls"
check "dry run: prints body" grep -q '### Device QA screenshot' <<<"$OUT"
check "dry run: URL last" grep -q '^https://github.com/acme/widgets/blob/[0-9a-f]\{40\}/pr-12/.*-ios-simulator-[0-9a-f]\{8\}\.png?raw=true$' <<<"$(printf '%s\n' "$OUT" | tail -n 1)"

# 9. First attach creates the branch.
run_attach --pr 12 --device ios-device --file "$PNG" --device-name "iPhone 15 Pro" --note "Login screen
after the fix"
expect_rc "first attach" 0
TIP1="$(branch_tip)"
check "first attach: branch created" [ -n "$TIP1" ]
URL="$(printf '%s\n' "$OUT" | tail -n 1)"
FILE1="$(git --git-dir="$ORIGIN" ls-tree -r --name-only "$TIP1")"
check "first attach: one file under pr-12/" grep -qx 'pr-12/[0-9]\{8\}T[0-9]\{6\}Z-ios-device-[0-9a-f]\{8\}\.png' <<<"$FILE1"
check "first attach: URL pinned to the commit" [ "$URL" = "https://github.com/acme/widgets/blob/$TIP1/$FILE1?raw=true" ]
check "first attach: stored bytes match" cmp -s "$PNG" <(git --git-dir="$ORIGIN" cat-file blob "$TIP1:$FILE1")
check "first attach: commit message" [ "$(git --git-dir="$ORIGIN" log -1 --format=%s "$TIP1")" = "qa: PR #12 screenshot (ios-device)" ]
check "first attach: root commit" [ -z "$(git --git-dir="$ORIGIN" log -1 --format=%P "$TIP1")" ]
check "first attach: commented on PR 12" grep -q '^gh pr comment 12 --repo acme/widgets --body-file ' "$STUB_DIR/calls"
check "first attach: body heading" grep -qx '### Device QA screenshot' "$STUB_DIR/body"
check "first attach: body device + name" grep -qx '\*\*Device:\*\* ios-device — iPhone 15 Pro' "$STUB_DIR/body"
check "first attach: body host" grep -q '^\*\*Host:\*\* .' "$STUB_DIR/body"
check "first attach: body note" grep -qx 'after the fix' "$STUB_DIR/body"
check "first attach: body image" grep -qxF "![Device QA screenshot from ios-device]($URL)" "$STUB_DIR/body"

# 10. Second attach parents on the first.
run_attach --pr 12 --device android-device --file "$PNG2"
expect_rc "second attach" 0
TIP2="$(branch_tip)"
check "second attach: parent is first" [ "$(git --git-dir="$ORIGIN" log -1 --format=%P "$TIP2")" = "$TIP1" ]
check "second attach: two files" [ "$(git --git-dir="$ORIGIN" ls-tree -r --name-only "$TIP2" | wc -l | tr -d ' ')" -eq 2 ]
check "second attach: device line without name" grep -qx '\*\*Device:\*\* android-device' "$STUB_DIR/body"
check "second attach: no note paragraph" [ "$(wc -l < "$STUB_DIR/body" | tr -d ' ')" -eq 6 ]

# 11. Worktree, index and HEAD untouched.
check "worktree: HEAD unchanged" [ "$(git -C "$REPO" rev-parse HEAD)" = "$HEAD_BEFORE" ]
check "worktree: status unchanged" [ "$(git -C "$REPO" status --porcelain)" = "$STATUS_BEFORE" ]
check "worktree: index unchanged" [ "$(git -C "$REPO" ls-files -s)" = "$INDEX_BEFORE" ]
check "worktree: still on feature" [ "$(git -C "$REPO" symbolic-ref --short HEAD)" = "feature" ]

# 12. Push rejected because the branch moved: retried on top of it.
OTHER="$ROOT/other"
git clone -q "$ORIGIN" "$OTHER" 2>/dev/null
git -C "$OTHER" checkout -q qa-screenshots
echo x > "$OTHER/other.txt"
git -C "$OTHER" add other.txt
git -C "$OTHER" commit -q -m other
# A pre-push hook in $REPO would block a normal push; attach uses --no-verify.
mkdir -p "$REPO/.git/hooks"
printf '#!/bin/sh\nexit 1\n' > "$REPO/.git/hooks/pre-push"
chmod +x "$REPO/.git/hooks/pre-push"
git -C "$OTHER" push -q origin qa-screenshots
run_attach --pr 13 --device ios-simulator --file "$PNG"
expect_rc "attach after branch moved" 0
TIP3="$(branch_tip)"
check "attach after branch moved: parent is other's commit" \
  [ "$(git --git-dir="$ORIGIN" log -1 --format=%P "$TIP3")" = "$(git -C "$OTHER" rev-parse HEAD)" ]

# 13. Validation errors (exit 2), nothing pushed.
TIP_BEFORE="$(branch_tip)"
run_attach --pr 12 --device ios-simulator --file "$NOTPNG"
expect_rc "non-PNG" 2
run_attach --pr 12x --device ios-simulator --file "$PNG"
expect_rc "bad PR number" 2
run_attach --pr 0 --device ios-simulator --file "$PNG"
expect_rc "PR 0" 2
run_attach --pr 12 --device apple-watch --file "$PNG"
expect_rc "bad device" 2
run_attach --pr 12 --device ios-simulator --file "$ROOT/missing.png"
expect_rc "missing file" 2
run_attach --pr 12 --device ios-simulator --file "$ROOT"
expect_rc "directory as file" 2
run_attach --pr 12 --device ios-simulator --file "$PNG" --device-name "two
lines"
expect_rc "multi-line device name" 2
run_attach --pr 12 --device ios-simulator --file "$PNG" --note "bell $(printf '\007')"
expect_rc "control char in note" 2
RC=0
OUT="$(cd "$REPO" && QA_SCREENSHOT_MAX_BYTES=10 "$SCRIPT" attach --pr 12 --device ios-simulator --file "$PNG" 2> "$ROOT/err")" || RC=$?
ERR="$(cat "$ROOT/err")"
expect_rc "too large" 2
RC=0
OUT="$(cd "$REPO" && QA_SCREENSHOT_BRANCH='bad branch' "$SCRIPT" attach --pr 12 --device ios-simulator --file "$PNG" 2> "$ROOT/err")" || RC=$?
ERR="$(cat "$ROOT/err")"
expect_rc "bad branch name" 2
RC=0
OUT="$(cd "$REPO" && QA_SCREENSHOT_REPO='not a repo' "$SCRIPT" attach --pr 12 --device ios-simulator --file "$PNG" 2> "$ROOT/err")" || RC=$?
ERR="$(cat "$ROOT/err")"
expect_rc "bad repo override" 2
run_attach --pr 12 --device ios-simulator
expect_rc "missing --file" 2
check "validation: nothing pushed" [ "$(branch_tip)" = "$TIP_BEFORE" ]

# 14. QA_SCREENSHOT_REPO override skips gh repo view.
RC=0
rm -f "$STUB_DIR/calls"
OUT="$(cd "$REPO" && QA_SCREENSHOT_REPO=other/repo "$SCRIPT" attach --pr 14 --device ios-simulator --file "$PNG" 2> "$ROOT/err")" || RC=$?
ERR="$(cat "$ROOT/err")"
expect_rc "repo override" 0
check "repo override: no gh repo view" not grep -q 'repo view' "$STUB_DIR/calls"
check "repo override: URL" grep -q '^https://github.com/other/repo/blob/' <<<"$(printf '%s\n' "$OUT" | tail -n 1)"

# 15. Unreachable origin: exit 1.
git -C "$REPO" remote set-url origin "$ROOT/no-such-origin.git"
run_attach --pr 12 --device ios-simulator --file "$PNG"
expect_rc "unreachable origin" 1

echo
echo "Results: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
