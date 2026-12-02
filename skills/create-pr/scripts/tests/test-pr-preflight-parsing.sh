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

# Helper: run the live verification-command parser from pr-preflight.sh
# (via its --print-verify-cmd mode, which runs no checks) against a given
# CLAUDE.md file.
run_awk() {
    bash "$PREFLIGHT" --print-verify-cmd "$1"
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

# Helper for the remaining cases: write CLAUDE.md content (stdin) to a fresh
# temp dir and assert the parsed command equals $2.
check_case() {
    local name="$1" expected="$2" dir result
    dir="$(mktemp -d)"
    CLEANUP_DIRS+=("$dir")
    cat > "$dir/CLAUDE.md"
    result="$(run_awk "$dir/CLAUDE.md")"
    if [[ "$result" = "$expected" ]]; then
        ok "$name"
    else
        fail "$name: expected '$expected', got '$result'"
    fi
}

echo "--- Test 8: Bare command followed by another section (repo CLAUDE.md shape) ---"
check_case "Test8: bare command, stops at next ## heading" \
    'shellcheck commands/**/*.sh skills/**/*.sh' << 'EOF'
# Project

```markdown
## Verification
<your verify command here, e.g.: flutter analyze && flutter test>
```

## Verification
shellcheck commands/**/*.sh skills/**/*.sh

## Ticket Provider
provider: issues-api
EOF

echo "--- Test 9: Missing section: empty ---"
check_case "Test9: no ## Verification section returns empty" '' << 'EOF'
# Project

## Build
make
EOF

echo "--- Test 10: Section with no command before next heading: empty ---"
check_case "Test10: empty section does not borrow the next section's line" '' << 'EOF'
## Verification

## Build
make
EOF

echo "--- Test 11: Placeholder line only: empty ---"
check_case "Test11: <placeholder> line is not a command" '' << 'EOF'
## Verification
<your verify command here, e.g.: flutter analyze && flutter test>
EOF

echo "--- Test 12: HTML comments and sub-headings skipped ---"
check_case "Test12: skips HTML comments (single and multi-line) and ### headings" \
    'npm test' << 'EOF'
## Verification
<!-- one-line comment -->
<!--
multi-line comment
-->
### Notes
npm test
EOF

echo "--- Test 13: Fence wins over prose line before it ---"
check_case "Test13: fenced command preferred over preceding prose" \
    'make check' << 'EOF'
## Verification
Run the following:

```bash
make check
```
EOF

echo "--- Test 14: ## Verification inside a ~~~ fence is ignored ---"
check_case "Test14: tilde-fenced example heading skipped, real bare command used" \
    'cargo test' << 'EOF'
~~~markdown
## Verification
example-command
~~~

## Verification
cargo test
EOF

echo "--- Test 16: Prose intro line then bare command ---"
check_case "Test16: prose line ending in ':' skipped, later command used" \
    'make test' << 'EOF'
## Verification
Run these:

make test
EOF

echo "--- Test 17: Prose-only section: empty ---"
check_case "Test17: prose sentence ending in '.' is not a command" '' << 'EOF'
## Verification
Run `make test` before PRs.

## Build
make
EOF

echo "--- Test 18: List items skipped ---"
check_case "Test18: -, *, +, > and numbered lines skipped" '' << 'EOF'
## Verification
- run make test
* run lint
+ run fmt
> quoted note
1. numbered step
EOF

echo "--- Test 19: List items then bare command ---"
check_case "Test19: command after list items is used" \
    'npm run verify' << 'EOF'
## Verification
- Must pass before PR
npm run verify
EOF

echo "--- Test 15: Missing CLAUDE.md: empty, exit 0 ---"
TMPDIR_T15="$(mktemp -d)"
CLEANUP_DIRS+=("$TMPDIR_T15")
if result_t15="$(run_awk "$TMPDIR_T15/CLAUDE.md")" && [[ -z "$result_t15" ]]; then
    ok "Test15: missing CLAUDE.md returns empty with exit 0"
else
    fail "Test15: expected empty output and exit 0, got '$result_t15'"
fi

# ---------------------------------------------------------------------------
# Summary
# ---------------------------------------------------------------------------
echo ""
echo "Results: $PASS passed, $FAIL failed"
[ $FAIL -eq 0 ]
