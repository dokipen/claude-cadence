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
# STUB_GH_FAIL=repo-view or =comment makes that call fail.
cat > "$BIN/gh" <<'STUB'
#!/usr/bin/env bash
set -u
echo "gh $*" >> "$STUB_DIR/calls"
case "$1 $2" in
  "repo view")
    [ "${STUB_GH_FAIL:-}" != repo-view ] || { echo "gh: no repo" >&2; exit 1; }
    echo "acme/widgets" ;;
  "pr comment")
    [ "${STUB_GH_FAIL:-}" != comment ] || { echo "gh: comment failed" >&2; exit 1; }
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
export GIT_CONFIG_GLOBAL=/dev/null

CASE_N=0
# new_repo: fresh repo in $REPO on main with an initial commit. Write the
# base config, then call on_feature.
new_repo() {
  CASE_N=$((CASE_N + 1))
  REPO="$ROOT/repo$CASE_N"
  mkdir -p "$REPO"
  git -C "$REPO" init -q -b main
  echo base > "$REPO/README"
  git -C "$REPO" add README
  git -C "$REPO" commit -q -m base
}

# on_feature: commit whatever is in the worktree on main, point origin/main at
# it, and check out a feature branch.
on_feature() {
  git -C "$REPO" add -A
  git -C "$REPO" commit -q --allow-empty -m config
  git -C "$REPO" update-ref refs/remotes/origin/main HEAD
  git -C "$REPO" checkout -q -b feature
}

# change FILE...: commit changes to FILEs on the current branch.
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
last_line() { printf '%s\n' "$OUT" | tail -n 1; }

# --- plan ---------------------------------------------------------------------

# 1. No QA Triggers section: nothing printed.
new_repo
printf '# Project\n\n## Verification\nmake test\n' > "$REPO/CLAUDE.md"
on_feature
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
on_feature
change lib/main.dart ios/Runner/App.swift android/app/build.gradle shared/b/x.kt \
  ui/view.dart deep/x next/y decoy/z fenced/q watch/w
run_script plan --dir "$REPO" --base origin/main
expect_rc "plan" 0
expect_out "plan" "ios-simulator lib/
ios-device ios/Runner/
android-device android/app/
android-device shared/(a|b)/"
check "plan: unknown capability warned" grep -q 'origin/main:CLAUDE.md:[0-9]*: unknown capability "apple-watch"' "$ROOT/err"
check "plan: trailing text warned" grep -q 'unexpected text after the capability' "$ROOT/err"

# 2b. patterns lists everything configured, regardless of the diff.
ALL="ios-simulator lib/
ios-device ios/Runner/
android-device android/app/
ios-simulator lib/
android-device shared/(a|b)/"
run_script patterns --dir "$REPO"
expect_rc "patterns" 0
expect_out "patterns" "$ALL"
run_script patterns --dir "$REPO" --base origin/main
expect_rc "patterns --base" 0
expect_out "patterns --base" "$ALL"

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
on_feature
change docs/ios/readme.md lib/a.dart
run_script plan --dir "$REPO"
expect_rc "partial match" 0
expect_out "partial match" "ios-simulator lib/"
check "partial match: invalid regex warned" grep -q "invalid pattern '\['" "$ROOT/err"

# 3b. Nothing matches: empty output.
new_repo
cp "$ROOT/repo$((CASE_N - 1))/CLAUDE.md" "$REPO/CLAUDE.md"
on_feature
change docs/readme.md
run_script plan --dir "$REPO"
expect_rc "no match" 0
expect_out "no match" ""

# 3c. Every branch of an alternation is anchored.
new_repo
printf '## QA Triggers\n### Device changes\n- `a/|b/`\n- `^c/|d/` ios-device\n' > "$REPO/CLAUDE.md"
on_feature
change docs/b/x docs/d/y
run_script plan --dir "$REPO"
expect_rc "alternation, not at start" 0
expect_out "alternation, not at start" ""
change b/x d/y
run_script plan --dir "$REPO"
expect_rc "alternation, at start" 0
expect_out "alternation, at start" "ios-simulator a/|b/
ios-device ^c/|d/"

# 4. AGENTS.md is used when CLAUDE.md lacks the section; CRLF and BOM.
new_repo
printf '# Project\n\n## Verification\nmake\n' > "$REPO/CLAUDE.md"
printf '\357\273\277## QA Triggers\r\n### Device changes\r\n- `app/` android-device\r\n' > "$REPO/AGENTS.md"
on_feature
change app/x.kt
run_script plan --dir "$REPO"
expect_rc "AGENTS.md" 0
expect_out "AGENTS.md" "android-device app/"

# 5. QA Triggers without a Device changes subsection: nothing.
new_repo
printf '## QA Triggers\n### Visual/UI changes\n- `ui/`\n' > "$REPO/CLAUDE.md"
on_feature
change ui/a
run_script plan --dir "$REPO"
expect_rc "no Device changes" 0
expect_out "no Device changes" ""

# 6. The config is read from the base ref, not the working tree.
# 6a. Config only on HEAD: nothing.
new_repo
on_feature
printf '## QA Triggers\n### Device changes\n- `lib/`\n' > "$REPO/CLAUDE.md"
git -C "$REPO" add CLAUDE.md
change lib/a
run_script plan --dir "$REPO"
expect_rc "config only on HEAD" 0
expect_out "config only on HEAD" ""
run_script patterns --dir "$REPO"
expect_out "config only on HEAD: patterns reads the worktree" "ios-simulator lib/"

# 6b. A pattern added only on HEAD has no effect.
new_repo
printf '## QA Triggers\n### Device changes\n- `lib/`\n' > "$REPO/CLAUDE.md"
on_feature
printf '## QA Triggers\n### Device changes\n- `lib/`\n- `app/` android-device\n' > "$REPO/CLAUDE.md"
git -C "$REPO" add CLAUDE.md
change app/x
run_script plan --dir "$REPO"
expect_rc "pattern added on HEAD" 0
expect_out "pattern added on HEAD" ""

# 6c. A pattern removed on HEAD still triggers.
new_repo
printf '## QA Triggers\n### Device changes\n- `ios/` ios-device\n' > "$REPO/CLAUDE.md"
on_feature
printf '# Nothing here\n' > "$REPO/CLAUDE.md"
git -C "$REPO" add CLAUDE.md
change ios/x
run_script plan --dir "$REPO"
expect_rc "pattern removed on HEAD" 0
expect_out "pattern removed on HEAD" "ios-device ios/"
run_script patterns --dir "$REPO"
expect_out "pattern removed on HEAD: patterns (worktree)" ""
run_script patterns --dir "$REPO" --base origin/main
expect_out "pattern removed on HEAD: patterns --base" "ios-device ios/"

# 7. Default base follows origin/HEAD to a non-main default branch.
new_repo
printf '## QA Triggers\n### Device changes\n- `lib/`\n' > "$REPO/CLAUDE.md"
git -C "$REPO" add CLAUDE.md
git -C "$REPO" commit -q -m config
git -C "$REPO" update-ref refs/remotes/origin/trunk HEAD
git -C "$REPO" symbolic-ref refs/remotes/origin/HEAD refs/remotes/origin/trunk
git -C "$REPO" checkout -q -b feature
change lib/a
# origin/main at the feature tip: diffing against it would find nothing.
git -C "$REPO" update-ref refs/remotes/origin/main HEAD
run_script plan --dir "$REPO"
expect_rc "origin/HEAD -> trunk" 0
expect_out "origin/HEAD -> trunk" "ios-simulator lib/"
run_script plan --dir "$REPO" --base origin/main
expect_out "origin/HEAD -> trunk: explicit origin/main" ""

# 8. Bad --base: exit 1; a --base starting with - is a usage error.
run_script plan --dir "$REPO" --base no-such-ref
expect_rc "bad --base" 1
run_script patterns --dir "$REPO" --base no-such-ref
expect_rc "patterns bad --base" 1
run_script plan --dir "$REPO" --base -x
expect_rc "plan --base -x" 2
run_script patterns --dir "$REPO" --base -x
expect_rc "patterns --base -x" 2

# 9. Usage errors.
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
LINK="$ROOT/link.png"
ln -s "$PNG" "$LINK"

new_repo
on_feature
ORIGIN="$ROOT/origin.git"
git init -q --bare "$ORIGIN"
# pre-receive hook: rejects while $STUB_DIR/rejects holds a count above 0
# (decremented each time), or always when it holds "always".
cat > "$ORIGIN/hooks/pre-receive" <<HOOK
#!/bin/sh
f="$STUB_DIR/rejects"
[ -f "\$f" ] || exit 0
n=\$(cat "\$f")
if [ "\$n" = always ]; then echo "rejected by test hook" >&2; exit 1; fi
if [ "\$n" -gt 0 ]; then echo \$((n - 1)) > "\$f"; echo "rejected by test hook" >&2; exit 1; fi
exit 0
HOOK
chmod +x "$ORIGIN/hooks/pre-receive"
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
# run_attach_env VAR=VALUE ARGS...: the same, with one extra variable set.
run_attach_env() {
  local var="$1"
  shift
  RC=0
  rm -f "$STUB_DIR/calls" "$STUB_DIR/body"
  OUT="$(cd "$REPO" && env "$var" "$SCRIPT" attach "$@" 2> "$ROOT/err")" || RC=$?
  ERR="$(cat "$ROOT/err")"
}
branch_tip() { git --git-dir="$ORIGIN" rev-parse -q --verify refs/heads/qa-screenshots 2>/dev/null; }
tmp_refs() { git -C "$REPO" for-each-ref --format='%(refname)' refs/qa-tmp/; }
comments() { grep -c '^gh pr comment' "$STUB_DIR/calls" 2>/dev/null || true; }

# 10. --dry-run pushes nothing and comments nothing.
run_attach --pr 12 --device ios-simulator --file "$PNG" --dry-run
expect_rc "dry run" 0
check "dry run: no branch on origin" [ -z "$(branch_tip)" ]
check "dry run: no comment" not grep -q 'pr comment' "$STUB_DIR/calls"
check "dry run: prints body" grep -q '### Device QA screenshot' <<<"$OUT"
check "dry run: URL last" grep -q '^https://github.com/acme/widgets/blob/[0-9a-f]\{40\}/pr-12/.*-ios-simulator-[0-9a-f]\{8\}\.png?raw=true$' <<<"$(last_line)"

# 11. First attach creates the branch.
run_attach --pr 12 --device ios-device --file "$PNG" --device-name "iPhone 15 Pro" --note "Login screen
after the fix"
expect_rc "first attach" 0
TIP1="$(branch_tip)"
check "first attach: branch created" [ -n "$TIP1" ]
URL="$(last_line)"
FILE1="$(git --git-dir="$ORIGIN" ls-tree -r --name-only "$TIP1")"
check "first attach: one file under pr-12/" grep -qx 'pr-12/[0-9]\{8\}T[0-9]\{6\}Z-ios-device-[0-9a-f]\{8\}\.png' <<<"$FILE1"
check "first attach: URL pinned to the commit" [ "$URL" = "https://github.com/acme/widgets/blob/$TIP1/$FILE1?raw=true" ]
check "first attach: stored bytes match" cmp -s "$PNG" <(git --git-dir="$ORIGIN" cat-file blob "$TIP1:$FILE1")
check "first attach: commit message" [ "$(git --git-dir="$ORIGIN" log -1 --format=%s "$TIP1")" = "qa: PR #12 screenshot (ios-device)" ]
check "first attach: root commit" [ -z "$(git --git-dir="$ORIGIN" log -1 --format=%P "$TIP1")" ]
check "first attach: commented on PR 12" grep -q '^gh pr comment 12 --repo acme/widgets --body-file ' "$STUB_DIR/calls"
check "first attach: body heading" grep -qx '### Device QA screenshot' "$STUB_DIR/body"
check "first attach: body device + name" grep -qxF '**Device:** ios-device — `iPhone 15 Pro`' "$STUB_DIR/body"
check "first attach: body host" grep -q '^\*\*Host:\*\* .' "$STUB_DIR/body"
check "first attach: body note" grep -qx 'after the fix' "$STUB_DIR/body"
check "first attach: body image" grep -qxF "![Device QA screenshot from ios-device]($URL)" "$STUB_DIR/body"

# 12. Second attach parents on the first.
run_attach --pr 12 --device android-device --file "$PNG2"
expect_rc "second attach" 0
TIP2="$(branch_tip)"
check "second attach: parent is first" [ "$(git --git-dir="$ORIGIN" log -1 --format=%P "$TIP2")" = "$TIP1" ]
check "second attach: no refs/qa-tmp left" [ -z "$(tmp_refs)" ]
check "second attach: two files" [ "$(git --git-dir="$ORIGIN" ls-tree -r --name-only "$TIP2" | wc -l | tr -d ' ')" -eq 2 ]
check "second attach: device line without name" grep -qx '\*\*Device:\*\* android-device' "$STUB_DIR/body"
check "second attach: no note paragraph" [ "$(wc -l < "$STUB_DIR/body" | tr -d ' ')" -eq 6 ]

# 13. Worktree, index and HEAD untouched.
check "worktree: HEAD unchanged" [ "$(git -C "$REPO" rev-parse HEAD)" = "$HEAD_BEFORE" ]
check "worktree: status unchanged" [ "$(git -C "$REPO" status --porcelain)" = "$STATUS_BEFORE" ]
check "worktree: index unchanged" [ "$(git -C "$REPO" ls-files -s)" = "$INDEX_BEFORE" ]
check "worktree: still on feature" [ "$(git -C "$REPO" symbolic-ref --short HEAD)" = "feature" ]

# 14. Branch moved before attach: parent is the other commit.
OTHER="$ROOT/other"
git clone -q "$ORIGIN" "$OTHER" 2>/dev/null
git -C "$OTHER" checkout -q qa-screenshots
echo x > "$OTHER/other.txt"
git -C "$OTHER" add other.txt
git -C "$OTHER" commit -q -m other
git -C "$OTHER" push -q origin qa-screenshots
# A pre-push hook in $REPO would block a normal push; attach uses --no-verify.
mkdir -p "$REPO/.git/hooks"
printf '#!/bin/sh\nexit 1\n' > "$REPO/.git/hooks/pre-push"
chmod +x "$REPO/.git/hooks/pre-push"
run_attach --pr 13 --device ios-simulator --file "$PNG"
expect_rc "branch moved before attach" 0
TIP3="$(branch_tip)"
check "branch moved before attach: parent is the other commit" \
  [ "$(git --git-dir="$ORIGIN" log -1 --format=%P "$TIP3")" = "$(git -C "$OTHER" rev-parse HEAD)" ]

# 15. Push rejected twice, then accepted.
echo 2 > "$STUB_DIR/rejects"
run_attach --pr 13 --device ios-simulator --file "$PNG2"
expect_rc "rejected twice" 0
TIP4="$(branch_tip)"
check "rejected twice: two retry warnings" [ "$(grep -c 'rejected, retrying' "$ROOT/err")" -eq 2 ]
check "rejected twice: parent is previous tip" [ "$(git --git-dir="$ORIGIN" log -1 --format=%P "$TIP4")" = "$TIP3" ]
check "rejected twice: one comment" [ "$(comments)" -eq 1 ]
check "rejected twice: no refs/qa-tmp left" [ -z "$(tmp_refs)" ]

# 16. Push always rejected: exit 1, no comment, tip unchanged.
echo always > "$STUB_DIR/rejects"
run_attach --pr 13 --device ios-simulator --file "$PNG"
expect_rc "always rejected" 1
check "always rejected: message" grep -q 'still failing after 3 attempts' "$ROOT/err"
check "always rejected: no comment" [ "$(comments)" -eq 0 ]
check "always rejected: tip unchanged" [ "$(branch_tip)" = "$TIP4" ]
check "always rejected: no refs/qa-tmp left" [ -z "$(tmp_refs)" ]
rm -f "$STUB_DIR/rejects"

# 17. gh failures.
run_attach_env STUB_GH_FAIL=comment --pr 13 --device ios-simulator --file "$PNG"
expect_rc "comment fails" 1
check "comment fails: no refs/qa-tmp left" [ -z "$(tmp_refs)" ]
check "comment fails: stderr has the image URL" grep -q 'blob/[0-9a-f]\{40\}/pr-13/.*?raw=true' "$ROOT/err"
TIP_BEFORE="$(branch_tip)"
run_attach_env STUB_GH_FAIL=repo-view --pr 13 --device ios-simulator --file "$PNG"
expect_rc "repo view fails" 1
check "repo view fails: nothing pushed" [ "$(branch_tip)" = "$TIP_BEFORE" ]

# 18. No git identity: falls back to cadence-qa.
RC=0
rm -f "$STUB_DIR/calls"
OUT="$(cd "$REPO" && env -u GIT_AUTHOR_NAME -u GIT_AUTHOR_EMAIL -u GIT_COMMITTER_NAME -u GIT_COMMITTER_EMAIL \
  GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=user.useConfigOnly GIT_CONFIG_VALUE_0=true \
  "$SCRIPT" attach --pr 13 --device ios-simulator --file "$PNG" 2> "$ROOT/err")" || RC=$?
ERR="$(cat "$ROOT/err")"
expect_rc "no identity" 0
check "no identity: author" [ "$(git --git-dir="$ORIGIN" log -1 --format='%an <%ae>|%cn <%ce>' refs/heads/qa-screenshots)" = "cadence-qa <cadence-qa@localhost>|cadence-qa <cadence-qa@localhost>" ]

# 19. Comment body sanitising (dry run prints the body).
NAME200="$(printf '%0200d' 0)"
run_attach --pr 12 --device ios-simulator --file "$PNG" --device-name "$NAME200" --dry-run
expect_rc "device name 200 chars" 0
run_attach --pr 12 --device ios-simulator --file "$PNG" --device-name "${NAME200}1" --dry-run
expect_rc "device name 201 chars" 2
run_attach --pr 12 --device android-device --file "$PNG" --device-name 'Pixel `8`' --dry-run
expect_rc "device name backticks" 0
check "device name backticks: stripped, code span" grep -qxF '**Device:** android-device — `Pixel 8`' <<<"$OUT"
run_attach --pr 12 --device ios-simulator --file "$PNG" --device-name 'iPhone <b>' --dry-run
expect_rc "device name with <" 2
run_attach --pr 12 --device ios-simulator --file "$PNG" --note "see <img src=x>" --dry-run
expect_rc "note with <" 2
run_attach --pr 12 --device ios-simulator --file "$PNG" --note "look ![x](https://example.com/a.png)" --dry-run
expect_rc "note with ![" 2
run_attach --pr 12 --device ios-simulator --file "$PNG" --device-name 'Pixel ![x]' --dry-run
expect_rc "device name with ![" 2
run_attach --pr 12 --device ios-simulator --file "$PNG" --note "ping @someone" --dry-run
expect_rc "note mention" 0
check "note mention: zero-width space after @" grep -qxF "ping @$(printf '\342\200\213')someone" <<<"$OUT"
run_attach --pr 12 --device ios-simulator --file "$PNG" --note "$(printf 'one\r\ntwo\tcol')" --dry-run
expect_rc "note CR and tab" 0
check "note CR stripped" grep -qx 'one' <<<"$OUT"
check "note tab kept" grep -qx "$(printf 'two\tcol')" <<<"$OUT"
run_attach --pr 12 --device ios-simulator --file "$PNG" --note "$(printf '%04001d' 0)" --dry-run
expect_rc "note 4001 chars" 2

# 20. Validation errors (exit 2), nothing pushed.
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
run_attach --pr 12 --device ios-simulator --file "$LINK"
expect_rc "symlink file" 2
run_attach --pr 12 --device ios-simulator --file "$PNG" --device-name "two
lines"
expect_rc "multi-line device name" 2
run_attach --pr 12 --device ios-simulator --file "$PNG" --note "bell $(printf '\007')"
expect_rc "control char in note" 2
run_attach_env QA_SCREENSHOT_MAX_BYTES=10 --pr 12 --device ios-simulator --file "$PNG"
expect_rc "too large" 2
run_attach_env QA_SCREENSHOT_MAX_BYTES=abc --pr 12 --device ios-simulator --file "$PNG"
expect_rc "max bytes not a number" 2
run_attach_env 'QA_SCREENSHOT_BRANCH=bad branch' --pr 12 --device ios-simulator --file "$PNG"
expect_rc "branch with space" 2
run_attach_env QA_SCREENSHOT_BRANCH=main --pr 12 --device ios-simulator --file "$PNG"
expect_rc "branch main" 2
run_attach_env QA_SCREENSHOT_BRANCH=qa/x --pr 12 --device ios-simulator --file "$PNG"
expect_rc "branch qa/x" 2
run_attach --pr 12 --device ios-simulator
expect_rc "missing --file" 2
check "validation: nothing pushed" [ "$(branch_tip)" = "$TIP_BEFORE" ]
check "validation: main untouched on origin" not git --git-dir="$ORIGIN" rev-parse -q --verify refs/heads/main

# 21. Unreachable origin: exit 1.
git -C "$REPO" remote set-url origin "$ROOT/no-such-origin.git"
run_attach --pr 12 --device ios-simulator --file "$PNG"
expect_rc "unreachable origin" 1

echo
echo "Results: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
