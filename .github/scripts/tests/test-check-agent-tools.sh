#!/usr/bin/env bash
# Self-test for check-agent-tools.sh: it must pass on the real agents/ and on
# good fixture agents, and fail on fixtures that break each check.
#
# Usage: bash .github/scripts/tests/test-check-agent-tools.sh   (from repo root)

set -euo pipefail

CHECK=".github/scripts/check-agent-tools.sh"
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

expect pass "real agents/" agents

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

echo "$pass passed, $fail failed"
[[ $fail -eq 0 ]]
