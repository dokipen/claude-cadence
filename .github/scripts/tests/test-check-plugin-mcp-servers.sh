#!/usr/bin/env bash
# Self-test for check-plugin-mcp-servers.sh: it must pass on the real plugin
# manifest and fail on manifests carrying the #802 bugs (literal $PATH,
# cwd-relative args, a bundle that is not tracked).
#
# Usage: bash .github/scripts/tests/test-check-plugin-mcp-servers.sh   (from repo root)

set -euo pipefail

CHECK="$PWD/.github/scripts/check-plugin-mcp-servers.sh"
MANIFEST=".claude-plugin/plugin.json"

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

pass=0
fail=0

# Build a throwaway git repo holding the manifest (passed through the jq
# filter $2) and the server bundles. With $3 = untracked, the bundles exist on
# disk but are not committed, as in a checkout where someone only ran the build.
make_repo() {
  local dir="$1" filter="$2" bundles="${3:-tracked}"
  mkdir -p "$dir/.claude-plugin"
  jq "$filter" "$MANIFEST" >"$dir/$MANIFEST"
  for b in services/*-mcp/dist/index.js; do
    mkdir -p "$dir/$(dirname "$b")"
    cp "$b" "$dir/$b"
  done
  git -C "$dir" init -q
  git -C "$dir" add "$MANIFEST"
  if [[ "$bundles" == tracked ]]; then
    git -C "$dir" add services
  fi
}

expect() {
  # $4: text the failure output must contain, so a case cannot pass by failing
  # for an unrelated reason.
  local want="$1" name="$2" dir="$3" reason="${4:-}" got=0
  bash "$CHECK" "$dir" >"$WORK/out" 2>&1 || got=$?
  if { [[ "$want" == pass ]] && [[ $got -eq 0 ]]; } ||
     { [[ "$want" == fail ]] && [[ $got -eq 1 ]] && grep -qF -- "$reason" "$WORK/out"; }; then
    echo "PASS: $name"
    pass=$((pass + 1))
  else
    echo "FAIL: $name (wanted $want, exit $got)"
    sed 's/^/    /' "$WORK/out"
    fail=$((fail + 1))
  fi
}

make_repo "$WORK/real" '.'
expect pass "real plugin.json starts every server" "$WORK/real"

# shellcheck disable=SC2016 # jq filters, not shell expansions
{
  make_repo "$WORK/braced-path" '.mcpServers[].env = {PATH: "${PATH}"}'
  expect pass 'env PATH "${PATH}" is expanded' "$WORK/braced-path"

  make_repo "$WORK/literal-path" '.mcpServers["issues-mcp"].env = {PATH: "$PATH"}'
  expect fail 'env PATH "$PATH" is rejected' "$WORK/literal-path" 'which Claude Code does not expand'

  make_repo "$WORK/relative" '.mcpServers["agent-hub-mcp"].args |= map(sub("^\\$\\{CLAUDE_PLUGIN_ROOT\\}"; "."))'
  expect fail "cwd-relative args are rejected" "$WORK/relative" 'is relative to the session cwd'

  make_repo "$WORK/unset-var" '.mcpServers["issues-mcp"].env = {X: "${CHECK_PLUGIN_MCP_UNSET_VAR}"}'
  expect fail "unset \${VAR} is rejected" "$WORK/unset-var" 'CHECK_PLUGIN_MCP_UNSET_VAR} is not set'
}

make_repo "$WORK/untracked" '.' untracked
expect fail "untracked bundle is not shipped" "$WORK/untracked" 'before answering initialize'

echo
echo "$pass passed, $fail failed"
[[ $fail -eq 0 ]]
