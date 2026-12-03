#!/usr/bin/env bash
# Self-test for check-agy-agent-tools.sh: it must pass on the generated
# .agents/plugins/cadence/agents (when present) and on good fixture agents,
# and fail on fixtures that break each check.
#
# Usage: bash .github/scripts/tests/test-check-agy-agent-tools.sh   (from any cwd)

set -euo pipefail

TESTS_DIR=$(cd "$(dirname "$0")" && pwd)
CHECK="$TESTS_DIR/../check-agy-agent-tools.sh"
REPO_ROOT=$(cd "$TESTS_DIR/../../.." && pwd)

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

pass=0
fail=0

# expect <pass|fail|missing> <name> <dir> [text]
# For fail, the exit must be 1 and the output must contain text, so a case
# cannot pass by failing for an unrelated reason. For missing, the exit must
# be 2. For pass, a given text must appear on stderr.
expect() {
  local want="$1" name="$2" dir="$3" text="${4:-}" got=0 ok=0
  bash "$CHECK" "$dir" >"$WORK/stdout" 2>"$WORK/stderr" || got=$?
  if [[ "$want" == pass ]] && [[ $got -eq 0 ]]; then
    if [[ -z "$text" ]] || grep -qF -- "$text" "$WORK/stderr"; then ok=1; fi
  elif [[ "$want" == fail ]] && [[ $got -eq 1 ]] && grep -qF -- "$text" "$WORK/stderr"; then
    ok=1
  elif [[ "$want" == missing ]] && [[ $got -eq 2 ]]; then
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

# agent <dir> <name> <tool>...: write <dir>/<name>.md in the generated format,
# with the tools as a block list.
agent() {
  local dir="$1" name="$2" tool
  shift 2
  mkdir -p "$dir"
  {
    printf -- '---\nname: %s\ndescription: test agent\ntools:\n' "$name"
    for tool in "$@"; do printf '  - %s\n' "$tool"; done
    printf 'model: inherit\nsubagent: true\nmainAgent: false\n---\n\nBody.\n'
  } >"$dir/$name.md"
}

# raw <dir> <file> <content>: write a fixture file verbatim (printf format).
raw() {
  local dir="$1" file="$2" content="$3"
  mkdir -p "$(dirname "$dir/$file")"
  # shellcheck disable=SC2059 # content is a printf format on purpose
  printf -- "$content" >"$dir/$file"
}

# good_set <dir>: all seven agents, as sync-agy.py generates them.
good_set() {
  local dir="$1" a
  agent "$dir" agy-specialist read_file edit_file write_file run_command search_web
  agent "$dir" tester read_file edit_file write_file run_command
  for a in code-reviewer security-engineer performance-engineer ticket-refiner; do
    agent "$dir" "$a" read_file run_command
  done
}

REAL="$REPO_ROOT/.agents/plugins/cadence/agents"
if [[ -d "$REAL" ]]; then
  expect pass "real .agents/plugins/cadence/agents" "$REAL"
else
  echo "SKIP: real .agents/plugins/cadence/agents (not present; run scripts/sync-agy.py)"
fi

good="$WORK/good"
good_set "$good"
expect pass "good fixtures (all seven agents)" "$good"

d="$WORK/crlf-bom"
agent "$d" tester read_file run_command
awk 'NR == 1 { printf "\357\273\277" } { printf "%s\r\n", $0 }' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect pass "BOM and CRLF good agent" "$d"

d="$WORK/missing"
expect missing "missing agents dir exits 2" "$d"

# 1. Frontmatter and name:
d="$WORK/no-frontmatter"
raw "$d" tester.md 'Just a body.\n'
expect fail "no frontmatter" "$d" "no frontmatter this script can parse"

d="$WORK/unclosed"
raw "$d" code-reviewer.md '---\nname: code-reviewer\ntools:\n  - read_file\n'
expect fail "unclosed frontmatter on a read-only agent" "$d" "no frontmatter this script can parse"

d="$WORK/dup-name-key"
raw "$d" tester.md '---\nname: tester\nname: other\ntools:\n  - read_file\nmodel: inherit\nsubagent: true\nmainAgent: false\n---\n'
expect fail "duplicate name: key" "$d" "duplicate name: key"

d="$WORK/name-comment"
raw "$d" x.md '---\nname: code-reviewer # r\ntools:\n  - read_file\nmodel: inherit\nsubagent: true\nmainAgent: false\n---\n'
expect fail "name: with a comment" "$d" "unsupported name: value"

d="$WORK/dup-agent-name"
agent "$d" tester read_file
agent "$d" other read_file
sed 's/^name: .*/name: tester/' "$d/other.md" >"$d/other.tmp"
mv "$d/other.tmp" "$d/other.md"
expect fail "two files with the same name:" "$d" "duplicate agent name tester"

d="$WORK/name-backslash"
raw "$d" x.md '---\nname: "code\\x2dreviewer"\ndescription: test agent\ntools:\n  - read_file\n  - write_file\nmodel: inherit\nsubagent: true\nmainAgent: false\n---\n'
expect fail "backslash-escaped name:" "$d" "unsupported name: value"

d="$WORK/name-doubled-quote"
raw "$d" x.md "---\\nname: 'code-reviewer'''\\ndescription: test agent\\ntools:\\n  - read_file\\nmodel: inherit\\nsubagent: true\\nmainAgent: false\\n---\\n"
expect fail "name: with a doubled '' quote" "$d" "unsupported name: value"

# 0. Known top-level keys only
# key_fixture <case> <line>: a good tester agent with <line> added after
# description:, expected to fail with <text>.
key_fixture() {
  local name="$1" line="$2" text="$3" d="$WORK/key-$1"
  agent "$d" tester read_file
  awk -v l="$line" '{ print } /^description:/ { print l }' "$d/tester.md" >"$d/tester.tmp"
  mv "$d/tester.tmp" "$d/tester.md"
  expect fail "frontmatter: $name" "$d" "$text"
}
key_fixture mcp-servers 'mcpServers: []' "unknown frontmatter key mcpServers:"
key_fixture permission-mode 'permissionMode: bypassPermissions' "unknown frontmatter key permissionMode:"
key_fixture allowed-tools 'allowed-tools: Bash' "unsupported frontmatter line"
key_fixture merge-key '<<: *base' "unsupported frontmatter line"
key_fixture quoted-key '"model": pro' "unsupported frontmatter line"
key_fixture doc-end '...' "a ... document end line is not allowed"

d="$WORK/key-indented-under-description"
agent "$d" tester read_file
awk '/^description:/ { print "description:"; print "  mcpServers: []"; next } { print }' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "frontmatter: mapping nested under description:" "$d" "indented line outside the tools: list"

d="$WORK/key-anchor"
agent "$d" tester read_file
sed 's/^description: .*/description: \&d test agent/' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "frontmatter: anchor in description:" "$d" "YAML anchor, alias or tag in the description: value"

d="$WORK/key-tag"
agent "$d" tester read_file
sed 's/^model: .*/model: !!str pro/' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "frontmatter: tag on model:" "$d" "YAML anchor, alias or tag in the model: value"

# 2. tools: form
FORM_MSG="unsupported tools: form"

d="$WORK/csv"
agent "$d" tester read_file
sed 's/^tools:$/tools: read_file, run_command/; /^  - /d' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "CSV tools: value" "$d" "$FORM_MSG"

d="$WORK/flow"
agent "$d" tester read_file
sed 's/^tools:$/tools: [read_file, run_command]/; /^  - /d' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "flow-list tools:" "$d" "$FORM_MSG"

d="$WORK/tools-comment"
agent "$d" tester read_file
sed 's/^tools:$/tools: # list/' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "tools: with a comment" "$d" "$FORM_MSG"

d="$WORK/tools-indented-key"
agent "$d" tester read_file
sed 's/^tools:$/ tools:/' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "indented tools: key" "$d" "indented line outside the tools: list"

d="$WORK/dup-tools"
raw "$d" tester.md '---\nname: tester\ntools:\n  - read_file\ntools:\n  - edit_file\nmodel: inherit\nsubagent: true\nmainAgent: false\n---\n'
expect fail "duplicate tools: key" "$d" "duplicate tools: key"

d="$WORK/empty-list"
agent "$d" tester
expect fail "empty tools: list" "$d" "tools: is an empty list"

d="$WORK/bad-indent"
agent "$d" tester read_file
sed 's/^  - read_file$/    - read_file/' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "four-space indented item" "$d" "unsupported tools: item"

d="$WORK/quoted-item"
agent "$d" tester '"read_file"'
expect fail "quoted tools: item" "$d" 'lists "read_file", which is not a known agy built-in tool'

d="$WORK/item-comment"
agent "$d" tester 'read_file # reads'
expect fail "tools: item with a comment" "$d" "which is not a known agy built-in tool"

d="$WORK/dup-item"
agent "$d" tester read_file read_file
expect fail "duplicate tools: item" "$d" "lists read_file more than once"

d="$WORK/no-tools"
raw "$d" tester.md '---\nname: tester\nmodel: inherit\nsubagent: true\nmainAgent: false\n---\n'
expect fail "agent with no tools:" "$d" "no tools: key"

d="$WORK/reviewer-no-tools"
raw "$d" code-reviewer.md '---\nname: code-reviewer\nmodel: inherit\nsubagent: true\nmainAgent: false\n---\n'
expect fail "read-only agent with no tools:" "$d" "code-reviewer is a read-only agent but has no tools: key"

# 3. Known tools only
d="$WORK/unknown"
agent "$d" tester read_file Bash
expect fail "unknown tool" "$d" "lists Bash, which is not a known agy built-in tool"

d="$WORK/star"
agent "$d" tester '*'
expect fail "wildcard *" "$d" "lists *; wildcards are not allowed"

d="$WORK/glob"
agent "$d" tester 'read_*'
expect fail "wildcard read_*" "$d" "lists read_*; wildcards are not allowed"

# 4. Read-only agents
for ro in code-reviewer security-engineer performance-engineer ticket-refiner; do
  d="$WORK/ro-edit-$ro"
  agent "$d" "$ro" read_file edit_file
  expect fail "$ro lists edit_file" "$d" "$ro is a read-only agent but lists edit_file"
  d="$WORK/ro-write-$ro"
  agent "$d" "$ro" read_file write_file
  expect fail "$ro lists write_file" "$d" "$ro is a read-only agent but lists write_file"
done

d="$WORK/ro-by-stem"
agent "$d" code-reviewer read_file write_file
sed 's/^name: .*/name: renamed/' "$d/code-reviewer.md" >"$d/code-reviewer.tmp"
mv "$d/code-reviewer.tmp" "$d/code-reviewer.md"
expect fail "read-only agent matched by filename" "$d" "renamed is a read-only agent but lists write_file"

# 5. search_web
d="$WORK/tester-search"
agent "$d" tester read_file search_web
expect fail "tester lists search_web" "$d" "lists search_web but only agy-specialist may search the web"

# 6. model:
d="$WORK/model-sonnet"
agent "$d" tester read_file
sed 's/^model: .*/model: sonnet/' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "model: sonnet" "$d" "model: sonnet is not an agy model tier"

d="$WORK/model-missing"
agent "$d" tester read_file
sed '/^model:/d' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "missing model:" "$d" "no model: key"

for m in flash_lite flash pro; do
  d="$WORK/model-$m"
  agent "$d" tester read_file
  sed "s/^model: .*/model: $m/" "$d/tester.md" >"$d/tester.tmp"
  mv "$d/tester.tmp" "$d/tester.md"
  expect pass "model: $m" "$d"
done

# 7. subagent / mainAgent
d="$WORK/no-subagent"
agent "$d" tester read_file
sed '/^subagent:/d' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "missing subagent:" "$d" "no subagent: key"

d="$WORK/subagent-false"
agent "$d" tester read_file
sed 's/^subagent: .*/subagent: false/' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "subagent: false" "$d" 'subagent: must be exactly "subagent: true"'

d="$WORK/no-mainagent"
agent "$d" tester read_file
sed '/^mainAgent:/d' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "missing mainAgent:" "$d" "no mainAgent: key"

# 8. ticket_create
d="$WORK/tester-ticket-create"
agent "$d" tester read_file
sed 's/^description: .*/description: may call ticket_create/' "$d/tester.md" >"$d/tester.tmp"
mv "$d/tester.tmp" "$d/tester.md"
expect fail "ticket_create in a non-refiner frontmatter" "$d" "only ticket-refiner may create tickets"

d="$WORK/refiner-ticket-create"
agent "$d" ticket-refiner read_file
sed 's/^description: .*/description: may call ticket_create/' "$d/ticket-refiner.md" >"$d/ticket-refiner.tmp"
mv "$d/ticket-refiner.tmp" "$d/ticket-refiner.md"
expect pass "ticket_create in ticket-refiner frontmatter" "$d"

echo "$pass passed, $fail failed"
[[ $fail -eq 0 ]]
