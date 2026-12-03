#!/usr/bin/env bash
# Tests for scripts/install-agy.sh. agy is never run for real: install mode
# runs against a PATH stub that logs its arguments, so ~/.gemini is never
# touched.
#
# Usage: bash scripts/tests/test-install-agy.sh   (from repo root)

set -euo pipefail

for tool in jq node git; do
  if ! "$tool" --version >/dev/null 2>&1; then
    echo "FAIL: $tool is required" >&2
    exit 1
  fi
done

INSTALLER="$PWD/scripts/install-agy.sh"
BUNDLE=".agents/plugins/cadence"
if [[ ! -f "$BUNDLE/mcp_config.json" ]]; then
  echo "FAIL: $BUNDLE/mcp_config.json not found; run from the repo root" >&2
  exit 1
fi

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

pass=0
fail=0

ok() {
  echo "PASS: $1"
  pass=$((pass + 1))
}

bad() {
  echo "FAIL: $1"
  if [[ -s "$WORK/out" ]]; then
    sed 's/^/    /' "$WORK/out"
  fi
  fail=$((fail + 1))
}

# run_installer WANT_EXIT NAME TEXT [ARGS...]: run the installer with ARGS.
# It must exit WANT_EXIT and print TEXT (empty TEXT: anything).
run_installer() {
  local want="$1" name="$2" text="$3" got=0
  shift 3
  bash "$INSTALLER_UNDER_TEST" "$@" >"$WORK/out" 2>&1 || got=$?
  if [[ $got -eq $want ]] && { [[ -z "$text" ]] || grep -qF -- "$text" "$WORK/out"; }; then
    ok "$name"
  else
    bad "$name (wanted exit $want, got $got)"
  fi
}

# --- Stage-only against the real bundle -----------------------------------

INSTALLER_UNDER_TEST="$INSTALLER"
STAGE="$WORK/real/cadence"
run_installer 0 "--stage-only stages the real bundle" "Staged agy plugin in $STAGE" --stage-only "$STAGE"

# shellcheck disable=SC2016 # ${PLUGIN_ROOT} is literal text in the config
for server in issues-mcp agent-hub-mcp; do
  want="\${PLUGIN_ROOT}/mcp/$server/index.js"
  if [[ "$(jq -r --arg s "$server" '.mcpServers[$s].args[0]' "$STAGE/mcp_config.json")" == "$want" ]]; then
    ok "$server arg rewritten to $want"
  else
    bad "$server arg not rewritten: $(jq -c --arg s "$server" '.mcpServers[$s]' "$STAGE/mcp_config.json")"
  fi
  if cmp -s "services/$server/dist/index.js" "$STAGE/mcp/$server/index.js"; then
    ok "$server bundle copied into the stage"
  else
    bad "$server bundle missing or different in the stage"
  fi
done

if grep -q '\.\.' "$STAGE/mcp_config.json"; then
  bad "staged mcp_config.json still climbs out of the plugin root"
else
  ok "staged mcp_config.json has no .. paths"
fi

# Only the server paths change: no env or URLs are added.
if [[ "$(jq -c '[.mcpServers[] | del(.args)]' "$STAGE/mcp_config.json")" == "$(jq -c '[.mcpServers[] | del(.args)]' "$BUNDLE/mcp_config.json")" ]]; then
  ok "staged config differs from the in-repo one only in args"
else
  bad "staged config changed more than args"
fi

# Every tracked bundle file is staged, and nothing else besides mcp/.
(cd "$BUNDLE" && git ls-files | sort) >"$WORK/want-files"
(cd "$STAGE" && find . -type f ! -path './mcp/*' | sed 's|^\./||' | sort) >"$WORK/got-files"
if diff -u "$WORK/want-files" "$WORK/got-files" >"$WORK/out"; then
  ok "stage holds exactly the tracked bundle files plus mcp/"
else
  bad "stage file list differs from the tracked bundle"
fi
: >"$WORK/out"

run_installer 1 "a non-empty stage dir is refused" "is not empty" --stage-only "$STAGE"

touch "$WORK/a-file"
run_installer 1 "a stage path that is a file is refused" "is not a directory" --stage-only "$WORK/a-file"

run_installer 2 "--stage-only without a dir is a usage error" "--stage-only needs a directory" --stage-only
run_installer 2 "an unknown argument is a usage error" "unknown argument" --bogus
run_installer 0 "--help prints usage" "--stage-only <dir>" --help

# --- Fixture repos ----------------------------------------------------------

# A throwaway git repo with the installer, the real bundle (mcp_config.json
# passed through the jq filter $2) and a fake services/x-mcp bundle.
make_repo() {
  local dir="$1" filter="$2"
  mkdir -p "$dir/scripts" "$dir/$BUNDLE" "$dir/services/x-mcp/dist"
  cp "$INSTALLER" "$dir/scripts/install-agy.sh"
  cp "$BUNDLE/plugin.json" "$dir/$BUNDLE/plugin.json"
  jq "$filter" "$BUNDLE/mcp_config.json" >"$dir/$BUNDLE/mcp_config.json"
  echo '// x-mcp' >"$dir/services/x-mcp/dist/index.js"
  git -C "$dir" init -q
  git -C "$dir" add .
}

# shellcheck disable=SC2016 # jq filters, not shell expansions
X_ONLY='.mcpServers = {"x-mcp": {command: "node", args: ["${PLUGIN_ROOT}/../../../services/x-mcp/dist/index.js", "--flag=a/b"]}}'

make_repo "$WORK/fx-untracked" "$X_ONLY"
echo junk >"$WORK/fx-untracked/$BUNDLE/untracked.txt"
INSTALLER_UNDER_TEST="$WORK/fx-untracked/scripts/install-agy.sh"
run_installer 0 "fixture stages" "" --stage-only "$WORK/fx-untracked-stage"
if [[ -e "$WORK/fx-untracked-stage/untracked.txt" ]]; then
  bad "an untracked bundle file was staged"
else
  ok "untracked bundle files are not staged"
fi
# shellcheck disable=SC2016
if [[ "$(jq -c '.mcpServers["x-mcp"].args' "$WORK/fx-untracked-stage/mcp_config.json")" == '["${PLUGIN_ROOT}/mcp/x-mcp/index.js","--flag=a/b"]' ]]; then
  ok "servers are discovered from the config; other args are kept"
else
  bad "x-mcp args: $(jq -c '.mcpServers["x-mcp"].args' "$WORK/fx-untracked-stage/mcp_config.json")"
fi

# A copy that is not a git checkout (as check-agy-mcp-servers.sh runs it)
# stages every regular file.
mkdir -p "$WORK/fx-nogit"
make_repo "$WORK/fx-nogit" "$X_ONLY"
rm -rf "$WORK/fx-nogit/.git"
INSTALLER_UNDER_TEST="$WORK/fx-nogit/scripts/install-agy.sh"
run_installer 0 "a non-git copy stages" "" --stage-only "$WORK/fx-nogit-stage"
if [[ -f "$WORK/fx-nogit-stage/plugin.json" && -f "$WORK/fx-nogit-stage/mcp/x-mcp/index.js" ]]; then
  ok "a non-git copy stages its files and servers"
else
  bad "a non-git copy staged incompletely"
fi

make_repo "$WORK/fx-missing" "$X_ONLY"
rm "$WORK/fx-missing/services/x-mcp/dist/index.js"
INSTALLER_UNDER_TEST="$WORK/fx-missing/scripts/install-agy.sh"
run_installer 1 "a missing server bundle is refused" "is services/x-mcp/dist/index.js committed?" --stage-only "$WORK/fx-missing-stage"

# shellcheck disable=SC2016
make_repo "$WORK/fx-escape" '.mcpServers = {"y": {command: "node", args: ["${PLUGIN_ROOT}/../../other/y.js"]}}'
INSTALLER_UNDER_TEST="$WORK/fx-escape/scripts/install-agy.sh"
run_installer 1 "a path that leaves the plugin root is refused" "leaves the plugin root" --stage-only "$WORK/fx-escape-stage"

# shellcheck disable=SC2016
make_repo "$WORK/fx-traverse-name" '.mcpServers = {"z": {command: "node", args: ["${PLUGIN_ROOT}/../../../services/../dist/index.js"]}}'
INSTALLER_UNDER_TEST="$WORK/fx-traverse-name/scripts/install-agy.sh"
run_installer 1 "a server name of .. is not staged" "leaves the plugin root" --stage-only "$WORK/fx-traverse-stage"

make_repo "$WORK/fx-empty" '.mcpServers = {}'
INSTALLER_UNDER_TEST="$WORK/fx-empty/scripts/install-agy.sh"
run_installer 1 "a config without servers is refused" "has no mcpServers" --stage-only "$WORK/fx-empty-stage"

# --- Install mode, against a PATH stub agy ------------------------------------

# The stub logs each call. On validate it also records whether the staged
# servers are in place; AGY_STUB_FAIL makes the named subcommand fail.
mkdir -p "$WORK/bin"
cat >"$WORK/bin/agy" <<'EOF'
#!/usr/bin/env bash
echo "agy $*" >>"$AGY_STUB_LOG"
if [[ "${1:-}" == --version ]]; then
  [[ "${AGY_STUB_FAIL:-}" == version ]] && exit 127
  echo "agy stub 0"
  exit 0
fi
if [[ "${2:-}" == "${AGY_STUB_FAIL:-}" ]]; then
  exit 1
fi
if [[ "${1:-} ${2:-}" == "plugin validate" ]]; then
  dir="${*: -1}"
  echo "$dir" >"$AGY_STUB_LOG.dir"
  if [[ -f "$dir/mcp/issues-mcp/index.js" && -f "$dir/mcp/agent-hub-mcp/index.js" ]]; then
    echo "staged servers present" >>"$AGY_STUB_LOG"
  fi
fi
EOF
chmod +x "$WORK/bin/agy"

INSTALLER_UNDER_TEST="$INSTALLER"
export AGY_STUB_LOG="$WORK/agy.log"

: >"$AGY_STUB_LOG"
PATH="$WORK/bin:$PATH" run_installer 0 "install mode validates and installs" "Installed the cadence agy plugin."
dir="$(cat "$AGY_STUB_LOG.dir")"
if grep -qxF "agy plugin validate --strict $dir" "$AGY_STUB_LOG" &&
   grep -qxF "staged servers present" "$AGY_STUB_LOG" &&
   grep -qxF "agy plugin install $dir" "$AGY_STUB_LOG" &&
   [[ "$(basename "$dir")" == cadence ]]; then
  ok "agy plugin validate --strict then install run on the staged cadence/ dir"
else
  : >"$WORK/out"
  bad "agy calls: $(tr '\n' ';' <"$AGY_STUB_LOG")"
fi
if [[ "$(grep -n 'plugin validate' "$AGY_STUB_LOG" | cut -d: -f1)" -lt "$(grep -n 'plugin install' "$AGY_STUB_LOG" | cut -d: -f1)" ]]; then
  ok "validate runs before install"
else
  bad "validate did not run before install"
fi
if [[ -e "$dir" ]]; then
  bad "the temp stage $dir was left behind"
else
  ok "the temp stage is removed afterwards"
fi

: >"$AGY_STUB_LOG"
AGY_STUB_FAIL=validate PATH="$WORK/bin:$PATH" run_installer 1 "a failed validate stops the install" ""
if grep -q 'plugin install' "$AGY_STUB_LOG"; then
  bad "install ran after a failed validate"
else
  ok "install does not run after a failed validate"
fi

: >"$AGY_STUB_LOG"
AGY_STUB_FAIL=version PATH="$WORK/bin:$PATH" run_installer 1 "a missing agy is reported" "agy is not installed"

echo
echo "$pass passed, $fail failed"
[[ $fail -eq 0 ]]
