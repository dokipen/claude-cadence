#!/usr/bin/env bash
# Tests for the awk verification-command parser in pr-preflight.sh
# Run from any directory: bash skills/create-pr/scripts/tests/test-pr-preflight-parsing.sh

set -uo pipefail

PASS=0
FAIL=0

ok()   { echo "PASS: $1"; ((PASS++)); }
fail() { echo "FAIL: $1"; ((FAIL++)); }

CLEANUP_DIRS=()
cleanup() { for d in "${CLEANUP_DIRS[@]+"${CLEANUP_DIRS[@]}"}"; do rm -rf "$d"; done; }
trap cleanup EXIT

# ---------------------------------------------------------------------------
# Extract the awk command from pr-preflight.sh
# ---------------------------------------------------------------------------
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PREFLIGHT="$SCRIPT_DIR/../pr-preflight.sh"

if [[ ! -f "$PREFLIGHT" ]]; then
    echo "ERROR: pr-preflight.sh not found at $PREFLIGHT"
    exit 2
fi

EXTRACT="$SCRIPT_DIR/../extract-verify-cmd.sh"

if [[ ! -f "$EXTRACT" ]]; then
    echo "ERROR: extract-verify-cmd.sh not found at $EXTRACT"
    exit 2
fi

# pr-preflight.sh must use the shared parser, so these tests cover what it runs.
if ! grep -q 'extract-verify-cmd.sh' "$PREFLIGHT"; then
    echo "ERROR: pr-preflight.sh does not call extract-verify-cmd.sh"
    exit 2
fi

# Helper: run the verify-command parser that pr-preflight.sh uses against a
# given CLAUDE.md.
run_awk() {
    bash "$EXTRACT" "$1"
}

# Helper: write stdin to a fresh CLAUDE.md and print its path. Called inside
# $(...), so it cannot register cleanup itself; it creates dirs under
# FIXTURE_ROOT, which is registered once here.
FIXTURE_ROOT="$(mktemp -d)"
CLEANUP_DIRS+=("$FIXTURE_ROOT")
make_claude_md() {
    local dir
    dir="$(mktemp -d "$FIXTURE_ROOT/t.XXXXXX")"
    cat > "$dir/CLAUDE.md"
    echo "$dir/CLAUDE.md"
}

# Helper: assert that parsing a CLAUDE.md gives the expected command.
expect_cmd() {
    local name="$1" file="$2" expected="$3" got
    got="$(run_awk "$file")"
    if [[ "$got" = "$expected" ]]; then
        ok "$name"
    else
        fail "$name: expected '$expected', got '$got'"
    fi
}

# ---------------------------------------------------------------------------
# Test 1 — Embedded code block: skips ## Verification inside fence
# ---------------------------------------------------------------------------
echo "--- Test 1: Embedded code block: skips ## Verification inside fence ---"

TMPDIR_T1="$(mktemp -d)"
CLEANUP_DIRS+=("$TMPDIR_T1")
CLAUDE_T1="$TMPDIR_T1/CLAUDE.md"

cat > "$CLAUDE_T1" << 'EOF'
# Project

```markdown
## Verification
<your verify command here>
```

## Verification
flutter analyze && flutter test
EOF

result_t1="$(run_awk "$CLAUDE_T1")"
if [[ "$result_t1" = "flutter analyze && flutter test" ]]; then
    ok "Test1: correctly skips fenced ## Verification and extracts real command"
else
    fail "Test1: expected 'flutter analyze && flutter test', got '$result_t1'"
fi

# ---------------------------------------------------------------------------
# Test 2 — Prefix match: does not match ## Verification in examples
# ---------------------------------------------------------------------------
echo "--- Test 2: Prefix match: does not match ## Verification in examples ---"

TMPDIR_T2="$(mktemp -d)"
CLEANUP_DIRS+=("$TMPDIR_T2")
CLAUDE_T2="$TMPDIR_T2/CLAUDE.md"

cat > "$CLAUDE_T2" << 'EOF'
# Project

## Verification in examples

This section shows verification examples.

## Verification
real-command
EOF

result_t2="$(run_awk "$CLAUDE_T2")"
if [[ "$result_t2" = "real-command" ]]; then
    ok "Test2: correctly skips '## Verification in examples' and matches exact heading"
else
    fail "Test2: expected 'real-command', got '$result_t2'"
fi

# ---------------------------------------------------------------------------
# Test 3 — Normal CLAUDE.md: extracts verification command
# ---------------------------------------------------------------------------
echo "--- Test 3: Normal CLAUDE.md: extracts verification command ---"

TMPDIR_T3="$(mktemp -d)"
CLEANUP_DIRS+=("$TMPDIR_T3")
CLAUDE_T3="$TMPDIR_T3/CLAUDE.md"

cat > "$CLAUDE_T3" << 'EOF'
# Project

## Verification
shellcheck scripts/**/*.sh
EOF

result_t3="$(run_awk "$CLAUDE_T3")"
if [[ "$result_t3" = "shellcheck scripts/**/*.sh" ]]; then
    ok "Test3: correctly extracts verification command from normal CLAUDE.md"
else
    fail "Test3: expected 'shellcheck scripts/**/*.sh', got '$result_t3'"
fi

# ---------------------------------------------------------------------------
# Test 4 — Blank line after heading: still extracts command
# ---------------------------------------------------------------------------
echo "--- Test 4: Blank line after heading: still extracts command ---"

TMPDIR_T4="$(mktemp -d)"
CLEANUP_DIRS+=("$TMPDIR_T4")
CLAUDE_T4="$TMPDIR_T4/CLAUDE.md"

cat > "$CLAUDE_T4" << 'EOF'
# Project

## Verification

shellcheck scripts/**/*.sh
EOF

result_t4="$(run_awk "$CLAUDE_T4")"
if [[ "$result_t4" = "shellcheck scripts/**/*.sh" ]]; then
    ok "Test4: correctly skips blank line after heading and extracts command"
else
    fail "Test4: expected 'shellcheck scripts/**/*.sh', got '$result_t4'"
fi

# ---------------------------------------------------------------------------
# Test 5 — Command inside fenced code block: extracts command not fence marker
# ---------------------------------------------------------------------------
echo "--- Test 5: Command inside fenced code block: extracts command not fence marker ---"

TMPDIR_T5="$(mktemp -d)"
CLEANUP_DIRS+=("$TMPDIR_T5")
CLAUDE_T5="$TMPDIR_T5/CLAUDE.md"

cat > "$CLAUDE_T5" << 'EOF'
# Project

## Verification
```bash
(cd subdir && make test)
```
EOF

result_t5="$(run_awk "$CLAUDE_T5")"
if [[ "$result_t5" = "(cd subdir && make test)" ]]; then
    ok "Test5: correctly extracts command from fenced code block under ## Verification"
else
    fail "Test5: expected '(cd subdir && make test)', got '$result_t5'"
fi

# ---------------------------------------------------------------------------
# Test 6 — Subshell command without fence: extracts subshell command directly
# ---------------------------------------------------------------------------
echo "--- Test 6: Subshell command without fence: extracts subshell command directly ---"

TMPDIR_T6="$(mktemp -d)"
CLEANUP_DIRS+=("$TMPDIR_T6")
CLAUDE_T6="$TMPDIR_T6/CLAUDE.md"

cat > "$CLAUDE_T6" << 'EOF'
# Project

## Verification
(cd subdir && make test)
EOF

result_t6="$(run_awk "$CLAUDE_T6")"
if [[ "$result_t6" = "(cd subdir && make test)" ]]; then
    ok "Test6: correctly extracts subshell command without fence"
else
    fail "Test6: expected '(cd subdir && make test)', got '$result_t6'"
fi

# ---------------------------------------------------------------------------
# Test 7 — Empty fenced block: returns empty VERIFY_CMD (not closing fence)
# ---------------------------------------------------------------------------
echo "--- Test 7: Empty fenced block: returns empty VERIFY_CMD ---"

TMPDIR_T7="$(mktemp -d)"
CLEANUP_DIRS+=("$TMPDIR_T7")
CLAUDE_T7="$TMPDIR_T7/CLAUDE.md"

cat > "$CLAUDE_T7" << 'EOF'
# Project

## Verification
```bash
```
EOF

result_t7="$(run_awk "$CLAUDE_T7")"
if [[ -z "$result_t7" ]]; then
    ok "Test7: empty fenced block returns empty VERIFY_CMD (not closing fence marker)"
else
    fail "Test7: expected empty string, got '$result_t7'"
fi

# ---------------------------------------------------------------------------
# Test 8 — Example heading inside a fence, then a following ## Build, then the
# real section with a bare-line command (the cadence CLAUDE.md layout, #757)
# ---------------------------------------------------------------------------
echo "--- Test 8: Fenced example with ## Build, then real bare-line section ---"

CLAUDE_T8="$(make_claude_md << 'EOF'
# Project

## Project Integration

```markdown
## Verification
<your verify command here, e.g.: flutter analyze && flutter test>

## Build
<your build command here, if needed>
```

## Plugin Structure

```
commands/
```

## Verification
shellcheck commands/**/*.sh skills/**/*.sh

## Ticket Provider
provider: issues-api
EOF
)"
expect_cmd "Test8: skips fenced example section, finds real bare-line command" \
    "$CLAUDE_T8" "shellcheck commands/**/*.sh skills/**/*.sh"

# ---------------------------------------------------------------------------
# Test 9 — Example heading inside a fence, then the real fenced command
# ---------------------------------------------------------------------------
echo "--- Test 9: Fenced example, then real fenced command ---"

CLAUDE_T9="$(make_claude_md << 'EOF'
```markdown
## Verification
<example>
```

## Verification

```bash
make test
```
EOF
)"
expect_cmd "Test9: skips fenced example, extracts real fenced command" "$CLAUDE_T9" "make test"

# ---------------------------------------------------------------------------
# Test 10 — Tilde fence around the example, with a backtick line inside
# ---------------------------------------------------------------------------
echo "--- Test 10: Tilde fence with backticks inside ---"

CLAUDE_T10="$(make_claude_md << 'EOF'
~~~markdown
## Verification
```
nope
```
~~~

## Verification
npm test
EOF
)"
expect_cmd "Test10: tilde fence hides its contents, including backtick lines" "$CLAUDE_T10" "npm test"

# ---------------------------------------------------------------------------
# Test 11 — No ## Verification section at all: empty (preflight skips)
# ---------------------------------------------------------------------------
echo "--- Test 11: No section ---"

CLAUDE_T11="$(make_claude_md << 'EOF'
# Project

## Build
make
EOF
)"
expect_cmd "Test11: no section returns empty VERIFY_CMD" "$CLAUDE_T11" ""

# ---------------------------------------------------------------------------
# Test 12 — Only a fenced example section: empty (preflight skips)
# ---------------------------------------------------------------------------
echo "--- Test 12: Only a fenced example section ---"

CLAUDE_T12="$(make_claude_md << 'EOF'
```markdown
## Verification
<your verify command here>
```
EOF
)"
expect_cmd "Test12: fenced-only section returns empty VERIFY_CMD" "$CLAUDE_T12" ""

# ---------------------------------------------------------------------------
# Test 13 — Empty real section followed by another heading: empty
# ---------------------------------------------------------------------------
echo "--- Test 13: Empty real section ---"

CLAUDE_T13="$(make_claude_md << 'EOF'
## Verification

## Build
make
EOF
)"
expect_cmd "Test13: empty section does not read the next section's body" "$CLAUDE_T13" ""

# ---------------------------------------------------------------------------
# Test 16 — Prose lead-in before a fenced command: the fenced line wins
# ---------------------------------------------------------------------------
echo "--- Test 16: Prose before fenced command ---"

CLAUDE_T16="$(make_claude_md << 'EOF'
## Verification

Run this:

```bash
make test
```
EOF
)"
expect_cmd "Test16: prose lead-in is skipped in favour of the fenced command" "$CLAUDE_T16" "make test"

# ---------------------------------------------------------------------------
# Test 17 — HTML comment before a bare command is skipped
# ---------------------------------------------------------------------------
echo "--- Test 17: HTML comment before bare command ---"

CLAUDE_T17="$(make_claude_md << 'EOF'
## Verification
<!-- keep this in sync with CI -->
npm test
EOF
)"
expect_cmd "Test17: HTML comment line is skipped" "$CLAUDE_T17" "npm test"

# ---------------------------------------------------------------------------
# Test 18 — A level-3 heading ends the section
# ---------------------------------------------------------------------------
echo "--- Test 18: Level-3 heading ends the section ---"

CLAUDE_T18="$(make_claude_md << 'EOF'
## Verification

### Notes
not a command
EOF
)"
expect_cmd "Test18: subheading ends an empty section" "$CLAUDE_T18" ""

# ---------------------------------------------------------------------------
# Test 19 — Prose lead-in before a bare command is skipped
# ---------------------------------------------------------------------------
echo "--- Test 19: Prose lead-in before bare command ---"

CLAUDE_T19="$(make_claude_md << 'EOF'
## Verification
Run these:

make test
EOF
)"
expect_cmd "Test19: line ending in ':' is skipped, later bare command used" "$CLAUDE_T19" "make test"

# ---------------------------------------------------------------------------
# Test 20 — Prose-only section: empty (preflight skips, does not eval prose)
# ---------------------------------------------------------------------------
echo "--- Test 20: Prose-only section ---"

CLAUDE_T20="$(make_claude_md << 'EOF'
## Verification
Run `make test` before PRs.

## Build
make
EOF
)"
expect_cmd "Test20: sentence ending in '.' is not a command" "$CLAUDE_T20" ""

# ---------------------------------------------------------------------------
# Test 21 — List-item lines only: empty
# ---------------------------------------------------------------------------
echo "--- Test 21: List items only ---"

CLAUDE_T21="$(make_claude_md << 'EOF'
## Verification
- run make test
* run lint
+ run fmt
> quoted note
1. numbered step
EOF
)"
expect_cmd "Test21: -, *, +, > and numbered lines are skipped" "$CLAUDE_T21" ""

# ---------------------------------------------------------------------------
# Test 22 — Placeholder-only real section: empty
# ---------------------------------------------------------------------------
echo "--- Test 22: Placeholder-only section ---"

CLAUDE_T22="$(make_claude_md << 'EOF'
## Verification
<your verify command here, e.g.: flutter analyze && flutter test>
EOF
)"
expect_cmd "Test22: <placeholder> line is not a command" "$CLAUDE_T22" ""

# ---------------------------------------------------------------------------
# Tests 26-32 — prose, comments and env-prefixed commands in bare sections
# ---------------------------------------------------------------------------
echo "--- Tests 26-32: prose, comments, env prefixes ---"

CLAUDE_T26="$(printf '%s\n' '## Verification' 'Run the tests before every PR:' 'make test' | make_claude_md)"
expect_cmd "Test26: prose lead-in before a bare command is skipped" "$CLAUDE_T26" "make test"

CLAUDE_T27="$(printf '%s\n' '## Verification' 'Run the tests before PR.' '' '## Build' 'make' | make_claude_md)"
expect_cmd "Test27: prose-only section is empty (prose is never run)" "$CLAUDE_T27" ""

# shellcheck disable=SC2016  # backticks are literal markdown, not substitution
CLAUDE_T28="$(printf '%s\n' '## Verification' 'Run `make test` before a PR.' 'make test' | make_claude_md)"
expect_cmd "Test28: prose with backticks is skipped" "$CLAUDE_T28" "make test"

CLAUDE_T29="$(printf '%s\n' '## Verification' 'GOFLAGS=-mod=vendor go test ./...' | make_claude_md)"
expect_cmd "Test29: env-prefixed command ending in ./... is kept" "$CLAUDE_T29" "GOFLAGS=-mod=vendor go test ./..."

CLAUDE_T30="$(printf '%s\n' '## Verification' 'PYTHONPATH=. pytest .' | make_claude_md)"
expect_cmd "Test30: env-prefixed command ending in . is kept" "$CLAUDE_T30" "PYTHONPATH=. pytest ."

CLAUDE_T31="$(printf '%s\n' '## Verification' '<!--' 'foo' '-->' 'make lint' | make_claude_md)"
expect_cmd "Test31: multi-line HTML comment is skipped" "$CLAUDE_T31" "make lint"

CLAUDE_T32="$(printf '%s\n' '## Verification' 'make <!-- runs everything -->' | make_claude_md)"
expect_cmd "Test32: trailing HTML comment is stripped" "$CLAUDE_T32" "make"

# ---------------------------------------------------------------------------
# Test 14 — Missing CLAUDE.md: empty, exit 0
# ---------------------------------------------------------------------------
echo "--- Test 14: Missing file ---"

MISSING_DIR="$(mktemp -d)"
CLEANUP_DIRS+=("$MISSING_DIR")
if out="$(bash "$EXTRACT" "$MISSING_DIR/CLAUDE.md")" && [[ -z "$out" ]]; then
    ok "Test14: missing CLAUDE.md prints nothing and exits 0"
else
    fail "Test14: expected empty output and exit 0, got '$out'"
fi

# ---------------------------------------------------------------------------
# Test 15 — End to end: pr-preflight.sh reports the skip message with no section
# ---------------------------------------------------------------------------
echo "--- Test 15: pr-preflight.sh end to end ---"

E2E_DIR="$(mktemp -d)"
CLEANUP_DIRS+=("$E2E_DIR")
(
    cd "$E2E_DIR" || exit 1
    git init -q -b main . && git checkout -q -b 1-test
    printf '# Project\n' > CLAUDE.md
    # Stub gh so step 4 never depends on real auth or network.
    mkdir -p stubbin
    printf '#!/bin/sh\nexit 1\n' > stubbin/gh
    chmod +x stubbin/gh
) >/dev/null 2>&1
E2E_PATH="$E2E_DIR/stubbin:$PATH"
e2e_skip="$(cd "$E2E_DIR" && PATH="$E2E_PATH" bash "$PREFLIGHT" 2>&1)"
if [[ "$e2e_skip" == *"No ## Verification section in CLAUDE.md, AGENTS.md or GEMINI.md — skipping"* ]]; then
    ok "Test15a: no section prints the existing skip message"
else
    fail "Test15a: skip message missing from output: $e2e_skip"
fi

cat > "$E2E_DIR/CLAUDE.md" << 'EOF'
# Project

```markdown
## Verification
<example>
```

## Verification
echo VERIFY-RAN
EOF
e2e_run="$(cd "$E2E_DIR" && PATH="$E2E_PATH" bash "$PREFLIGHT" 2>&1)"
if [[ "$e2e_run" == *"Running (from CLAUDE.md): echo VERIFY-RAN"* && "$e2e_run" == *"Verification passed"* ]]; then
    ok "Test15b: pr-preflight.sh runs the bare-line command from the real section"
else
    fail "Test15b: verify command did not run: $e2e_run"
fi

# A CLAUDE.md with no real Verification section falls through to AGENTS.md.
printf '# Project\n\n## Ticket Provider\nprovider: github\n' > "$E2E_DIR/CLAUDE.md"
printf '# Agents\n\n## Verification\necho AGENTS-VERIFY-RAN\n' > "$E2E_DIR/AGENTS.md"
e2e_agents="$(cd "$E2E_DIR" && PATH="$E2E_PATH" bash "$PREFLIGHT" 2>&1)"
if [[ "$e2e_agents" == *"Running (from AGENTS.md): echo AGENTS-VERIFY-RAN"* && "$e2e_agents" == *"Verification passed"* ]]; then
    ok "Test15c: pr-preflight.sh falls back to AGENTS.md"
else
    fail "Test15c: AGENTS.md verify command did not run: $e2e_agents"
fi

# A real but prose-only section names its file in the notice.
printf '# Agents\n\n## Verification\nRun the usual checks.\n' > "$E2E_DIR/AGENTS.md"
e2e_prose="$(cd "$E2E_DIR" && PATH="$E2E_PATH" bash "$PREFLIGHT" 2>&1)"
if [[ "$e2e_prose" == *"Notice: AGENTS.md has a ## Verification heading but no command was parsed from it"* ]]; then
    ok "Test15d: prose-only section notice names AGENTS.md"
else
    fail "Test15d: notice missing: $e2e_prose"
fi
rm -f "$E2E_DIR/AGENTS.md"

# ---------------------------------------------------------------------------
# Shared fixtures — tests/fixtures/repo-config/<case>/expected.json
# .verification: extract-verify-cmd.sh with no argument picks the file by the
# shared precedence and prints the command.
# ---------------------------------------------------------------------------
echo "--- Shared fixtures (tests/fixtures/repo-config) ---"

REPO_CONFIG="$SCRIPT_DIR/../../../project-ops/scripts/repo-config.sh"
FIXTURES="$SCRIPT_DIR/../../../../tests/fixtures/repo-config"
if [[ ! -d "$FIXTURES" ]]; then
    fail "shared fixtures not found at $FIXTURES"
else
    n_cases=0
    for case_dir in "$FIXTURES"/*/; do
        [[ -f "$case_dir/expected.json" ]] || continue
        n_cases=$((n_cases+1))
        case_dir="${case_dir%/}"
        name="$(basename "$case_dir")"
        expected="$case_dir/expected.json"
        want_file="$(jq -r '.verification.file // ""' "$expected")"
        want_cmd="$(jq -r '.verification.command // ""' "$expected")"
        got_file="$(cd "$case_dir" && bash "$REPO_CONFIG" file Verification)"
        got_cmd="$(cd "$case_dir" && bash "$EXTRACT")"
        if [[ "$got_file" == "$want_file" ]]; then
            ok "fixture $name: file"
        else
            fail "fixture $name: file — expected '$want_file', got '$got_file'"
        fi
        if [[ "$got_cmd" == "$want_cmd" ]]; then
            ok "fixture $name: command"
        else
            fail "fixture $name: command — expected '$want_cmd', got '$got_cmd'"
        fi
    done
    if [[ $n_cases -gt 10 ]]; then ok "fixtures: ran $n_cases cases"; else fail "fixtures: only $n_cases cases found"; fi
fi

# ---------------------------------------------------------------------------
# Summary
# ---------------------------------------------------------------------------
echo ""
echo "Results: $PASS passed, $FAIL failed"
[ $FAIL -eq 0 ]
