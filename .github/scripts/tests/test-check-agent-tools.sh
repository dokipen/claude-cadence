#!/usr/bin/env bash
# Self-test for check-agent-tools.sh: it must pass on the real agents/ and on
# good fixture agents, and fail on fixtures that break each check.
#
# Usage: bash .github/scripts/tests/test-check-agent-tools.sh   (from any cwd)

set -euo pipefail

TESTS_DIR=$(cd "$(dirname "$0")" && pwd)
CHECK="$TESTS_DIR/../check-agent-tools.sh"
REPO_ROOT=$(cd "$TESTS_DIR/../../.." && pwd)
U="mcp__issues__"
P="mcp__plugin_cadence_issues-mcp__"

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

pass=0
fail=0

# expect <pass|fail> <name> <dir> [text]
# For fail, the output must contain text, so a case cannot pass by failing for
# an unrelated reason. For pass, a given text must appear on stderr.
expect() {
  local want="$1" name="$2" dir="$3" text="${4:-}" got=0 ok=0
  bash "$CHECK" "$dir" >"$WORK/stdout" 2>"$WORK/stderr" || got=$?
  if [[ "$want" == pass ]] && [[ $got -eq 0 ]]; then
    if [[ -z "$text" ]] || grep -qF -- "$text" "$WORK/stderr"; then ok=1; fi
  elif [[ "$want" == fail ]] && [[ $got -eq 1 ]] && grep -qF -- "$text" "$WORK/stderr"; then
    ok=1
  fi
  if [[ $ok -eq 1 ]]; then
    echo "PASS: $name"
    pass=$((pass + 1))
  else
    echo "FAIL: $name (wanted $want, exit $got)"
    cat "$WORK/stdout" "$WORK/stderr" | sed 's/^/    /'
    fail=$((fail + 1))
  fi
}

# agent <dir> <name> <tools>: write <dir>/<name>.md with that tools: line.
agent() {
  local dir="$1" name="$2" tools="$3"
  mkdir -p "$dir"
  printf -- '---\nname: %s\ndescription: test agent\ntools: %s\n---\n\nBody.\n' "$name" "$tools" >"$dir/$name.md"
}

expect pass "real agents/" "$REPO_ROOT/agents"

good="$WORK/good"
agent "$good" code-reviewer "Read, Grep, Bash, ${U}ticket_get, ${P}ticket_get"
agent "$good" tester "Read, Edit, Write, Bash, ${U}ticket_get, ${P}ticket_get, ${U}comment_add, ${P}comment_add"
agent "$good" plain "Read, Grep"
expect pass "good fixtures" "$good"

d="$WORK/one-sided-user"
agent "$d" tester "Read, ${U}ticket_get"
expect fail "only the user-server name" "$d" "lists ${U}ticket_get but not ${P}ticket_get"

d="$WORK/one-sided-plugin"
agent "$d" tester "Read, ${P}ticket_get"
expect fail "only the plugin name" "$d" "lists ${P}ticket_get but not ${U}ticket_get"

d="$WORK/crlf"
agent "$d" tester "Read, ${U}ticket_get"
awk '{ printf "%s\r\n", $0 }' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "CRLF file with a one-sided name" "$d" "lists ${U}ticket_get but not ${P}ticket_get"

for reviewer in code-reviewer security-engineer performance-engineer; do
  d="$WORK/reviewer-edit-$reviewer"
  agent "$d" "$reviewer" "Read, Edit, Grep"
  expect fail "$reviewer lists Edit" "$d" "lists Edit"
done

d="$WORK/reviewer-by-stem"
agent "$d" code-reviewer "Read, Write"
sed 's/^name: .*/name: renamed/' "$d/code-reviewer.md" >"$d/code-reviewer.tmp"
mv "$d/code-reviewer.tmp" "$d/code-reviewer.md"
expect fail "reviewer matched by filename lists Write" "$d" "lists Write"

d="$WORK/reviewer-notebook"
agent "$d" security-engineer "Read, NotebookEdit"
expect fail "reviewer lists NotebookEdit" "$d" "lists NotebookEdit"

d="$WORK/tester-create"
agent "$d" tester "Read, ${U}ticket_create, ${P}ticket_create"
expect fail "tester lists ticket_create" "$d" "only ticket-refiner may create tickets"

d="$WORK/refiner-create"
agent "$d" ticket-refiner "Read, ${U}ticket_create, ${P}ticket_create"
expect pass "ticket-refiner lists ticket_create in both forms" "$d"

d="$WORK/no-tools"
mkdir -p "$d"
printf -- '---\nname: open\ndescription: inherits everything\n---\n\nBody.\n' >"$d/open.md"
expect pass "no tools: line warns" "$d" "WARNING: $d/open.md: no tools: line"

d="$WORK/no-frontmatter"
mkdir -p "$d"
printf 'Just a body.\n' >"$d/bare.md"
expect pass "no frontmatter warns" "$d" "WARNING: $d/bare.md: no frontmatter"

# raw <dir> <file> <content>: write a fixture file verbatim (printf format).
raw() {
  local dir="$1" file="$2" content="$3"
  mkdir -p "$(dirname "$dir/$file")"
  # shellcheck disable=SC2059 # content is a printf format on purpose
  printf -- "$content" >"$dir/$file"
}

FORM_MSG="only the single-line comma form"

d="$WORK/block-list"
raw "$d" tester.md '---\nname: tester\ntools:\n  - Read\n  - mcp__issues__ticket_get\n---\n'
expect fail "block-list tools:" "$d" "$FORM_MSG"

d="$WORK/flow-list"
raw "$d" tester.md '---\nname: tester\ntools: [Read, mcp__issues__ticket_get]\n---\n'
expect fail "flow-list tools:" "$d" "$FORM_MSG"

d="$WORK/quoted-scalar"
raw "$d" tester.md '---\nname: tester\ntools: "Read, mcp__issues__ticket_get"\n---\n'
expect fail "quoted tools: value" "$d" "$FORM_MSG"

d="$WORK/trailing-comment"
mkdir -p "$d"
printf -- '---\nname: tester\ntools: Read, %sticket_get # note\n---\n' "$U" >"$d/tester.md"
expect fail "tools: with a trailing comment" "$d" "$FORM_MSG"

d="$WORK/dup-tools"
mkdir -p "$d"
printf -- '---\nname: tester\ntools: Read\ntools: Read, %sticket_get\n---\n' "$U" >"$d/tester.md"
expect fail "duplicate tools: key" "$d" "duplicate tools: key"

d="$WORK/dup-name"
raw "$d" tester.md '---\nname: tester\nname: ticket-refiner\ntools: Read\n---\n'
expect fail "duplicate name: key" "$d" "duplicate name: key"

d="$WORK/reviewer-no-tools"
raw "$d" code-reviewer.md '---\nname: code-reviewer\ndescription: reviewer\n---\n'
expect fail "reviewer with no tools: line" "$d" "has no tools: line"

d="$WORK/reviewer-write-pattern"
agent "$d" security-engineer 'Read, Write(*)'
expect fail "reviewer lists Write(*)" "$d" "lists Write(*)"

d="$WORK/tester-bare-server"
agent "$d" tester "Read, mcp__issues"
expect fail "tester lists bare mcp__issues" "$d" "lists mcp__issues, which can grant ticket_create"

d="$WORK/tester-wildcard"
agent "$d" tester "Read, ${U}*, ${P}*"
expect fail "tester lists mcp__issues__*" "$d" "which can grant ticket_create"

d="$WORK/bom"
mkdir -p "$d"
printf '\357\273\277---\nname: tester\ntools: Read, %sticket_get\n---\n' "$U" >"$d/tester.md"
expect fail "BOM file with a one-sided name" "$d" "lists ${U}ticket_get but not ${P}ticket_get"

d="$WORK/delim-space"
mkdir -p "$d"
printf -- '--- \nname: tester\ntools: Read, %sticket_get\n---  \n' "$U" >"$d/tester.md"
expect fail "--- with trailing whitespace, one-sided name" "$d" "lists ${U}ticket_get but not ${P}ticket_get"

d="$WORK/quoted-name"
raw "$d" other.md '---\nname: "code-reviewer"\ntools: Read, Edit\n---\n'
expect fail "quoted name code-reviewer in other file lists Edit" "$d" "code-reviewer is a read-only review agent but lists Edit"

d="$WORK/subdir"
agent "$d/nested/deeper" tester "Read, ${U}ticket_get"
expect fail "agent in a subdirectory with a one-sided name" "$d" "nested/deeper/tester.md: lists ${U}ticket_get but not ${P}ticket_get"

NAME_MSG="unsupported name: value"

d="$WORK/name-comment"
raw "$d" x.md '---\nname: code-reviewer # r\ntools: Read, Write\n---\n'
expect fail "name: with a trailing comment" "$d" "$NAME_MSG"

d="$WORK/name-quoted-comment"
raw "$d" x.md "---\nname: 'code-reviewer' # r\ntools: Read, Write\n---\n"
expect fail "quoted name: with a trailing comment" "$d" "$NAME_MSG"

d="$WORK/name-folded"
raw "$d" x.md '---\nname: >-\n  code-reviewer\ntools: Read, Write\n---\n'
expect fail "name: as a folded block scalar" "$d" "$NAME_MSG"

d="$WORK/name-flow"
raw "$d" x.md '---\nname: [code-reviewer]\ntools: Read, Write\n---\n'
expect fail "name: as a flow list" "$d" "$NAME_MSG"

d="$WORK/name-empty-indented"
raw "$d" x.md '---\nname:\n  code-reviewer\ntools: Read, Write\n---\n'
expect fail "empty name: followed by an indented line" "$d" "$NAME_MSG"

d="$WORK/tester-mid-glob"
agent "$d" tester "Read, ${U}ticket_*, ${P}ticket_*"
expect fail "tester lists ticket_* in both name forms" "$d" "lists ${U}ticket_*, which can grant ticket_create"

d="$WORK/upper-ext"
mkdir -p "$d"
printf -- '---\nname: tester\ntools: Read, %sticket_get\n---\n' "$U" >"$d/x.MD"
expect fail "x.MD with a one-sided name" "$d" "x.MD: lists ${U}ticket_get but not ${P}ticket_get"

d="$WORK/upper-reviewer"
raw "$d" CODE-REVIEWER.MD '---\ndescription: no name\ntools: Read, Edit\n---\n'
expect fail "CODE-REVIEWER.MD lists Edit" "$d" "is a read-only review agent but lists Edit"

d="$WORK/reviewer-no-frontmatter"
raw "$d" code-reviewer.md 'Just a body.\n'
expect fail "code-reviewer.md with no frontmatter" "$d" "read-only review agent file has no frontmatter"

d="$WORK/reviewer-dots-close"
raw "$d" security-engineer.md '---\nname: security-engineer\ntools: Read, Edit\n...\n'
expect fail "reviewer frontmatter closed with ..." "$d" "read-only review agent file has no frontmatter"

d="$WORK/reviewer-bare-cr"
raw "$d" performance-engineer.md '---\rname: performance-engineer\rtools: Read, Edit\r---\r'
expect fail "reviewer file with bare-CR line endings" "$d" "read-only review agent file has no frontmatter"

echo "$pass passed, $fail failed"
[[ $fail -eq 0 ]]
