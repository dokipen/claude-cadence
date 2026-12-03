#!/usr/bin/env bash
# Self-test for check-agy-mcp-servers.sh. It must pass on the real agy bundle,
# both in-repo and staged by scripts/install-agy.sh. It must fail, for the
# right reason, on:
# - configs that break under agy: empty-string env, URLs, other $VARs,
#   relative paths, and paths that escape the plugin
# - bundles or an installer that are not tracked
# - servers that start but misbehave
# - an issues-mcp that ignores ISSUES_API_URL or ~/.issues-cli apiUrl
#
# Usage: bash .github/scripts/tests/test-check-agy-mcp-servers.sh   (from repo root)

set -euo pipefail

for tool in jq node git; do
  if ! "$tool" --version >/dev/null 2>&1; then
    echo "FAIL: $tool is required" >&2
    exit 1
  fi
done

CHECK="$PWD/.github/scripts/check-agy-mcp-servers.sh"
INSTALLER="scripts/install-agy.sh"
BUNDLE=".agents/plugins/cadence"
CONFIG="$BUNDLE/mcp_config.json"

shopt -s nullglob
BUNDLES=(services/*-mcp/dist/index.js)
shopt -u nullglob
if [[ ${#BUNDLES[@]} -eq 0 || ! -f "$CONFIG" ]]; then
  echo "FAIL: no services/*-mcp/dist/index.js bundles or $CONFIG; run from the repo root" >&2
  exit 1
fi

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

pass=0
fail=0

# A one-file MCP server stub. Its first arg picks how it behaves. It answers
# tools/call with a tool error. Before that, in the URL modes it POSTs to the
# API URL that issues-mcp would use: env reads ISSUES_API_URL, cli reads
# apiUrl from $HOME/.issues-cli/config.json (adding /graphql to an empty
# path), and env-and-cli tries env, then cli.
write_stub() {
  cat >"$1" <<'EOF'
const mode = process.argv[2];
const fs = require("node:fs");
const path = require("node:path");
let buf = "";
const reply = (m) => process.stdout.write(JSON.stringify({ jsonrpc: "2.0", ...m }) + "\n");
const fromEnv = () => process.env.ISSUES_API_URL || undefined;
const fromCli = () => {
  try {
    const u = new URL(JSON.parse(fs.readFileSync(path.join(process.env.HOME, ".issues-cli", "config.json"), "utf8")).apiUrl);
    if (/^\/*$/.test(u.pathname)) u.pathname = "/graphql";
    return u.href;
  } catch { return undefined; }
};
const apiUrl = { env: fromEnv, cli: fromCli, "env-and-cli": () => fromEnv() ?? fromCli() }[mode];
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
    } else if (msg.method === "tools/call") {
      if (mode === "hang-on-call") continue;
      const done = () => reply({ id: msg.id, result: { content: [{ type: "text", text: "stub" }], isError: true } });
      const url = apiUrl?.();
      if (url) fetch(url, { method: "POST", body: "{}" }).then(done, done);
      else done();
    }
  }
});
EOF
}

# Build a throwaway git repo holding the agy bundle (its mcp_config.json
# passed through the jq filter $2), the installer, the server bundles and a
# stub server at services/stub-mcp/dist/index.js. $3 = untracked leaves the
# server bundles uncommitted; $3 = no-installer leaves the installer out.
make_repo() {
  local dir="$1" filter="$2" mode="${3:-}"
  mkdir -p "$dir/$BUNDLE" "$dir/scripts" "$dir/services/stub-mcp/dist"
  cp "$BUNDLE/plugin.json" "$dir/$BUNDLE/plugin.json"
  jq "$filter" "$CONFIG" >"$dir/$CONFIG"
  cp "$INSTALLER" "$dir/$INSTALLER"
  for b in "${BUNDLES[@]}"; do
    mkdir -p "$dir/$(dirname "$b")"
    cp "$b" "$dir/$b"
  done
  write_stub "$dir/services/stub-mcp/dist/index.js"
  git -C "$dir" init -q
  git -C "$dir" add .agents services/stub-mcp
  if [[ "$mode" != untracked ]]; then
    git -C "$dir" add services
  fi
  if [[ "$mode" != no-installer ]]; then
    git -C "$dir" add "$INSTALLER"
  fi
}

# jq filter: replace every server with one stub server named $1 in mode $2,
# started from the in-repo services path the installer stages.
stub_as() {
  # shellcheck disable=SC2016 # ${PLUGIN_ROOT} is for agy, not this shell
  printf '.mcpServers = {"%s": {command: "node", args: ["${PLUGIN_ROOT}/../../../services/stub-mcp/dist/index.js", "%s"]}}' "$1" "$2"
}

stub_only() {
  stub_as stub "$1"
}

# expect pass|fail NAME DIR [TEXT...]: every TEXT must appear in the output.
# For a failure, so a case cannot pass by failing for an unrelated reason;
# for a pass, so a check that matters (a URL probe, the staged target)
# cannot silently drop out.
expect() {
  local want="$1" name="$2" dir="$3" got=0 ok=1 reason
  shift 3
  bash "$CHECK" "$dir" >"$WORK/out" 2>&1 || got=$?
  if [[ "$want" == pass && $got -ne 0 ]] || [[ "$want" == fail && $got -ne 1 ]]; then
    ok=0
  fi
  for reason in "$@"; do
    grep -qF -- "$reason" "$WORK/out" || ok=0
  done
  if [[ $ok -eq 1 ]]; then
    echo "PASS: $name"
    pass=$((pass + 1))
  else
    echo "FAIL: $name (wanted $want, exit $got)"
    sed 's/^/    /' "$WORK/out"
    fail=$((fail + 1))
  fi
}

REAL_PASSES=()
for t in in-repo staged; do
  REAL_PASSES+=(
    "PASS: [$t] issues-mcp (ISSUES_API_URL probe) completed"
    "PASS: [$t] issues-mcp (~/.issues-cli apiUrl probe) completed"
    "PASS: [$t] agent-hub-mcp completed"
  )
done

make_repo "$WORK/real" '.'
expect pass "real bundle starts every server, in-repo and staged" "$WORK/real" "${REAL_PASSES[@]}"

# An ISSUES_API_URL leaked from the caller must not reach the server (the
# check passes servers only PATH, HOME and PLUGIN_ROOT); if it did, it would
# beat the ~/.issues-cli probe. Port 1 refuses connections.
ISSUES_API_URL=http://127.0.0.1:1 expect pass "a leaked ISSUES_API_URL cannot rescue or break the probes" "$WORK/real" "${REAL_PASSES[@]}"

# Servers get a scratch HOME: an issues-cli config in the caller's HOME (a
# temp dir here, never a real home) must not leak in.
mkdir -p "$WORK/caller-home/.issues-cli"
printf '{"apiUrl": "http://127.0.0.1:1"}\n' >"$WORK/caller-home/.issues-cli/config.json"
HOME="$WORK/caller-home" expect pass "an issues-cli config in the caller's HOME does not leak in" "$WORK/real" "${REAL_PASSES[@]}"

# shellcheck disable=SC2016 # jq filters and messages, not shell expansions
{
  make_repo "$WORK/empty-env" '.mcpServers["issues-mcp"].env = {ISSUES_API_URL: ""}'
  expect fail 'an empty-string env value is rejected' "$WORK/empty-env" \
    '[in-repo] issues-mcp' '[staged] issues-mcp' 'issues-mcp.env.ISSUES_API_URL: "" blanks the ISSUES_API_URL'

  make_repo "$WORK/url-env" '.mcpServers["issues-mcp"].env = {ISSUES_API_URL: "http://127.0.0.1:4000/graphql"}'
  expect fail 'a URL in env is rejected' "$WORK/url-env" \
    'issues-mcp.env.ISSUES_API_URL: "http://127.0.0.1:4000/graphql" is a URL'

  make_repo "$WORK/other-var" '.mcpServers["agent-hub-mcp"].env = {PATH: "${PATH}"}'
  expect fail 'a variable other than ${PLUGIN_ROOT} is rejected' "$WORK/other-var" \
    'agent-hub-mcp.env.PATH: "${PATH}" uses a variable other than ${PLUGIN_ROOT}'

  make_repo "$WORK/relative" '.mcpServers["agent-hub-mcp"].args |= map(sub("^\\$\\{PLUGIN_ROOT\\}/"; ""))'
  expect fail 'a relative server path is rejected' "$WORK/relative" \
    'agent-hub-mcp.args[0]: "../../../services/agent-hub-mcp/dist/index.js" is relative'

  # Climbs one level above the repo copy: outside in-repo, and the installer
  # has no staged copy for it.
  make_repo "$WORK/escape" '.mcpServers["agent-hub-mcp"].args = ["${PLUGIN_ROOT}/../../../../x.js"]'
  expect fail 'a server path outside the plugin is rejected' "$WORK/escape" \
    'resolves outside the in-repo plugin' \
    '[staged] scripts/install-agy.sh --stage-only failed' 'leaves the plugin root and has no staged copy'
}

make_repo "$WORK/no-servers" 'del(.mcpServers)'
expect fail "a config without mcpServers does not pass vacuously" "$WORK/no-servers" \
  '[in-repo] mcp_config.json has no mcpServers' '[staged] scripts/install-agy.sh --stage-only failed'

make_repo "$WORK/untracked" '.' untracked
expect fail "untracked server bundles are not shipped" "$WORK/untracked" \
  'MODULE_NOT_FOUND' 'services/issues-mcp/dist/index.js does not exist (is it committed?)'

make_repo "$WORK/no-installer" '.' no-installer
expect fail "an untracked installer fails the staged target" "$WORK/no-installer" \
  '[staged] scripts/install-agy.sh is not tracked' 'PASS: [in-repo] agent-hub-mcp completed'

make_repo "$WORK/stub-ok" "$(stub_only ok)"
expect pass "a well-behaved stub server passes, in-repo and staged" "$WORK/stub-ok" \
  'PASS: [in-repo] stub completed' 'PASS: [staged] stub completed'

make_repo "$WORK/non-path-args" "$(stub_only ok) | .mcpServers.stub.args += [\"--config=a/b\", \"@scope/pkg\"]"
expect pass "flag values and @scope/pkg args are not flagged as paths" "$WORK/non-path-args"

make_repo "$WORK/tools-error" "$(stub_only tools-error)"
expect fail "a tools/list error fails" "$WORK/tools-error" 'bad tools/list response'

make_repo "$WORK/no-tools" "$(stub_only no-tools)"
expect fail "an empty tools list fails" "$WORK/no-tools" 'bad tools/list response'

make_repo "$WORK/crash" "$(stub_only crash-after-init)"
expect fail "a crash after initialize fails" "$WORK/crash" 'exited (code 3'

make_repo "$WORK/hang" "$(stub_only hang)"
CHECK_AGY_MCP_TIMEOUT_MS=1000 expect fail "a server that never answers times out" "$WORK/hang" 'response within 1000 ms'

# The issues-mcp probes are keyed by name. The same stub, as issues-mcp,
# passes only if it reaches the stub API through both mechanisms.
make_repo "$WORK/issues-ignores-config" "$(stub_as issues-mcp ok)"
expect fail "an issues-mcp that ignores its config fails both probes" "$WORK/issues-ignores-config" \
  'issues-mcp did not reach the ISSUES_API_URL in its env' \
  'issues-mcp did not reach the apiUrl in ~/.issues-cli/config.json'

make_repo "$WORK/issues-env-only" "$(stub_as issues-mcp env)"
expect fail "an issues-mcp that ignores ~/.issues-cli fails" "$WORK/issues-env-only" \
  'issues-mcp did not reach the apiUrl in ~/.issues-cli/config.json' \
  'PASS: [staged] issues-mcp (ISSUES_API_URL probe) completed'

make_repo "$WORK/issues-cli-only" "$(stub_as issues-mcp cli)"
expect fail "an issues-mcp that ignores ISSUES_API_URL fails" "$WORK/issues-cli-only" \
  'issues-mcp did not reach the ISSUES_API_URL in its env' \
  'PASS: [staged] issues-mcp (~/.issues-cli apiUrl probe) completed'

make_repo "$WORK/issues-env-and-cli" "$(stub_as issues-mcp env-and-cli)"
expect pass "an issues-mcp that honours both passes" "$WORK/issues-env-and-cli" \
  'PASS: [in-repo] issues-mcp (ISSUES_API_URL probe) completed' \
  'PASS: [staged] issues-mcp (~/.issues-cli apiUrl probe) completed'

make_repo "$WORK/issues-hangs-on-call" "$(stub_as issues-mcp hang-on-call)"
CHECK_AGY_MCP_TIMEOUT_MS=1000 expect fail "an issues-mcp that never answers tools/call times out" "$WORK/issues-hangs-on-call" \
  'no tools/call response within 1000 ms'

echo
echo "$pass passed, $fail failed"
[[ $fail -eq 0 ]]
