#!/usr/bin/env bash
# Self-test for check-plugin-mcp-servers.sh: it must pass on the real plugin
# manifest and fail, for the right reason, on manifests carrying the #802 bugs
# (literal $PATH, cwd-relative paths, a bundle that is not tracked) and on
# servers that start but misbehave.
#
# Usage: bash .github/scripts/tests/test-check-plugin-mcp-servers.sh   (from repo root)

set -euo pipefail

for tool in jq node git; do
  if ! "$tool" --version >/dev/null 2>&1; then
    echo "FAIL: $tool is required" >&2
    exit 1
  fi
done

CHECK="$PWD/.github/scripts/check-plugin-mcp-servers.sh"
MANIFEST=".claude-plugin/plugin.json"

shopt -s nullglob
BUNDLES=(services/*-mcp/dist/index.js)
shopt -u nullglob
if [[ ${#BUNDLES[@]} -eq 0 ]]; then
  echo "FAIL: no services/*-mcp/dist/index.js bundles; run from the repo root" >&2
  exit 1
fi

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

pass=0
fail=0

# A one-file MCP server stub. $1 picks how it misbehaves after initialize.
write_stub() {
  cat >"$1" <<'EOF'
const mode = process.argv[2];
let buf = "";
const reply = (m) => process.stdout.write(JSON.stringify({ jsonrpc: "2.0", ...m }) + "\n");
process.stdin.on("data", (d) => {
  buf += d;
  let nl;
  while ((nl = buf.indexOf("\n")) >= 0) {
    const msg = JSON.parse(buf.slice(0, nl));
    buf = buf.slice(nl + 1);
    if (mode === "hang") continue;
    if (msg.method === "initialize") {
      reply({ id: msg.id, result: { protocolVersion: "2025-06-18", capabilities: { tools: {} }, serverInfo: { name: "stub", version: "0" } } });
      if (mode === "crash-after-init") process.exit(3);
    } else if (msg.method === "tools/list") {
      if (mode === "tools-error") reply({ id: msg.id, error: { code: -32603, message: "boom" } });
      else reply({ id: msg.id, result: { tools: mode === "no-tools" ? [] : [{ name: "t", inputSchema: { type: "object" } }] } });
    }
  }
});
EOF
}

# Build a throwaway git repo holding the manifest (passed through the jq
# filter $2), the server bundles and a stub server. With $3 = untracked, the
# bundles exist on disk but are not committed, as in a checkout where someone
# only ran the build.
make_repo() {
  local dir="$1" filter="$2" bundles="${3:-tracked}"
  mkdir -p "$dir/.claude-plugin" "$dir/stub"
  jq "$filter" "$MANIFEST" >"$dir/$MANIFEST"
  for b in "${BUNDLES[@]}"; do
    mkdir -p "$dir/$(dirname "$b")"
    cp "$b" "$dir/$b"
  done
  write_stub "$dir/stub/server.js"
  git -C "$dir" init -q
  git -C "$dir" add "$MANIFEST" stub
  if [[ "$bundles" == tracked ]]; then
    git -C "$dir" add services
  fi
}

# jq filter: replace every server with one stub server in the given mode.
stub_only() {
  # shellcheck disable=SC2016 # ${CLAUDE_PLUGIN_ROOT} is for the check, not this shell
  printf '.mcpServers = {stub: {command: "node", args: ["${CLAUDE_PLUGIN_ROOT}/stub/server.js", "%s"]}}' "$1"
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

# shellcheck disable=SC2016 # jq filters and messages, not shell expansions
{
  make_repo "$WORK/braced-path" '.mcpServers[].env = {PATH: "${PATH}"}'
  expect pass 'env PATH "${PATH}" is expanded' "$WORK/braced-path"

  make_repo "$WORK/literal-path" '.mcpServers["issues-mcp"].env = {PATH: "$PATH"}'
  expect fail 'env PATH "$PATH" is rejected' "$WORK/literal-path" 'which Claude Code does not expand'

  make_repo "$WORK/relative" '.mcpServers["agent-hub-mcp"].args |= map(sub("^\\$\\{CLAUDE_PLUGIN_ROOT\\}"; "."))'
  expect fail "./ args are rejected" "$WORK/relative" 'agent-hub-mcp.args[0]: "./services/agent-hub-mcp/dist/index.js" is relative to the session cwd'

  make_repo "$WORK/bare-relative" '.mcpServers["issues-mcp"].args = ["index.js"]'
  expect fail "bare relative script args are rejected" "$WORK/bare-relative" 'issues-mcp.args[0]: "index.js" is relative to the session cwd'

  make_repo "$WORK/relative-command" '.mcpServers["issues-mcp"].command = "bin/node"'
  expect fail "relative commands are rejected" "$WORK/relative-command" 'issues-mcp.command: "bin/node" is relative to the session cwd'

  make_repo "$WORK/unset-var" '.mcpServers["issues-mcp"].env = {X: "${CHECK_PLUGIN_MCP_UNSET_VAR}"}'
  expect fail "unset \${VAR} is rejected" "$WORK/unset-var" 'CHECK_PLUGIN_MCP_UNSET_VAR} is not set'
}

make_repo "$WORK/no-servers" 'del(.mcpServers)'
expect fail "a manifest without mcpServers does not pass vacuously" "$WORK/no-servers" 'plugin.json has no mcpServers'

make_repo "$WORK/untracked" '.' untracked
expect fail "untracked bundle is not shipped" "$WORK/untracked" 'MODULE_NOT_FOUND'

make_repo "$WORK/stub-ok" "$(stub_only ok)"
expect pass "a well-behaved stub server passes" "$WORK/stub-ok"

# Non-path args with a "/" (the stub ignores extra args) must not be flagged.
make_repo "$WORK/non-path-args" "$(stub_only ok) | .mcpServers.stub.args += [\"--config=a/b\", \"--url=http://x/y\", \"@scope/pkg\"]"
expect pass "flag values, URLs and @scope/pkg args are not flagged as paths" "$WORK/non-path-args"

make_repo "$WORK/tools-error" "$(stub_only tools-error)"
expect fail "a tools/list error fails" "$WORK/tools-error" 'bad tools/list response'

make_repo "$WORK/no-tools" "$(stub_only no-tools)"
expect fail "an empty tools list fails" "$WORK/no-tools" 'bad tools/list response'

make_repo "$WORK/crash" "$(stub_only crash-after-init)"
expect fail "a crash after initialize fails" "$WORK/crash" 'exited (code 3'

make_repo "$WORK/hang" "$(stub_only hang)"
CHECK_PLUGIN_MCP_TIMEOUT_MS=1000 expect fail "a server that never answers times out" "$WORK/hang" 'response within 1000 ms'

echo
echo "$pass passed, $fail failed"
[[ $fail -eq 0 ]]
