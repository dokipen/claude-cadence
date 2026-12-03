#!/usr/bin/env bash
# Stage the Antigravity (agy) plugin bundle as a self-contained directory and
# install it with `agy plugin install`.
#
# The checked-in bundle, .agents/plugins/cadence/, starts its MCP servers from
# ${PLUGIN_ROOT}/../../../services/<server>/dist/index.js. That path resolves
# only inside a clone. `agy plugin install <dir>` copies <dir> into
# ~/.gemini/config/plugins/cadence/, where it no longer resolves. This script
# stages a copy that carries its own servers:
#
#   <stage>/                       tracked files of .agents/plugins/cadence/
#   <stage>/mcp/<server>/index.js  copy of services/<server>/dist/index.js
#   <stage>/mcp_config.json        args rewritten to ${PLUGIN_ROOT}/mcp/<server>/index.js
#
# Only the server paths change. mcp_config.json never gets URLs or env
# entries: the servers inherit the session env (see
# docs/spike-agy-plugin-runtime.md).
#
# Usage:
#   scripts/install-agy.sh                     stage to a temp dir, then run
#                                              agy plugin validate --strict and
#                                              agy plugin install
#   scripts/install-agy.sh --stage-only <dir>  stage into <dir> (absent or
#                                              empty) and stop; agy is not run
#                                              and ~/.gemini is not touched
#
# In a git checkout, only committed files are staged: the tracked bundle
# files, and server bundles that git tracks. Symlinks are never staged.
#
# Install mode hands the stage to `agy plugin install`, which writes
# ~/.gemini/config/plugins/cadence/. What agy does with an existing install
# there (replace, refuse, or need a flag) is up to agy; if it refuses, remove
# the old install with agy first.
#
# Requires node (the MCP servers need it anyway), plus agy in install mode.

set -euo pipefail

usage() {
  sed -n '2,/^$/s/^# \{0,1\}//p' "$0" >&2
}

STAGE_ONLY=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --stage-only)
      if [[ $# -lt 2 || -z "$2" ]]; then
        echo "ERROR: --stage-only needs a directory" >&2
        exit 2
      fi
      STAGE_ONLY="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "ERROR: unknown argument: $1" >&2
      usage
      exit 2
      ;;
  esac
done

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SRC="$REPO_ROOT/.agents/plugins/cadence"

if [[ ! -f "$SRC/plugin.json" || ! -f "$SRC/mcp_config.json" ]]; then
  echo "ERROR: $SRC is not an agy plugin bundle (no plugin.json or mcp_config.json)" >&2
  exit 1
fi
if ! node --version >/dev/null 2>&1; then
  echo "ERROR: node is required" >&2
  exit 1
fi

# NUL-separated bundle files, relative to $SRC. In a git checkout only
# tracked files ship, so build output or editor junk in the bundle dir never
# does. Outside git (e.g. a copy of the tracked files), every regular file.
# Symlinks are skipped either way, so the stage never points outside itself.
list_bundle_files() {
  if git -C "$SRC" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    git -C "$SRC" ls-files -z -- . | while IFS= read -r -d '' f; do
      if [[ -f "$SRC/$f" && ! -L "$SRC/$f" ]]; then
        printf '%s\0' "$f"
      fi
    done
  else
    (cd "$SRC" && find . -type f -print0)
  fi
}

stage() {
  local dest="$1"
  if [[ -e "$dest" && ! -d "$dest" ]]; then
    echo "ERROR: $dest exists and is not a directory" >&2
    return 1
  fi
  mkdir -p "$dest"
  if [[ -n "$(ls -A "$dest")" ]]; then
    echo "ERROR: $dest is not empty" >&2
    return 1
  fi

  (cd "$SRC" && list_bundle_files | tar --null -T - -cf -) | tar -xf - -C "$dest"
  if [[ ! -f "$dest/plugin.json" || ! -f "$dest/mcp_config.json" ]]; then
    echo "ERROR: plugin.json or mcp_config.json was not staged; are the files in $SRC tracked by git?" >&2
    return 1
  fi

  # Rewrite each in-repo server path to a staged copy of its bundle. Anything
  # else that still climbs out of the plugin root would break once agy copies
  # the stage, so it is refused.
  node - "$REPO_ROOT" "$dest" <<'EOF'
const fs = require("node:fs");
const path = require("node:path");
const { execFileSync } = require("node:child_process");
const [repo, stage] = process.argv.slice(2);
const cfgPath = path.join(stage, "mcp_config.json");
const cfg = JSON.parse(fs.readFileSync(cfgPath, "utf8"));
const servers = Object.entries(cfg.mcpServers ?? {});
if (servers.length === 0) {
  console.error("ERROR: mcp_config.json has no mcpServers");
  process.exit(1);
}
const IN_REPO = /^\$\{PLUGIN_ROOT\}\/\.\.\/\.\.\/\.\.\/services\/([A-Za-z0-9_-][A-Za-z0-9._-]*)\/dist\/index\.js$/;
const ESCAPES = /(^|[\\/])\.\.([\\/]|$)/;
const problems = [];
// In a git checkout, only a committed bundle ships, as with the bundle files.
let inGit = false;
try {
  execFileSync("git", ["-C", repo, "rev-parse", "--is-inside-work-tree"], { stdio: "ignore" });
  inGit = true;
} catch {}
// The bundle must be a regular file with no symlink on the way, so the stage
// (and the agy install made from it) can never pick up a file from outside
// the repo.
const bundleProblem = (name) => {
  const rel = path.join("services", name, "dist", "index.js");
  let p = repo;
  for (const part of rel.split(path.sep)) {
    p = path.join(p, part);
    const st = fs.lstatSync(p, { throwIfNoEntry: false });
    if (!st) return `${rel} does not exist (is it committed?)`;
    if (st.isSymbolicLink()) return `${rel}: ${p} is a symlink; refusing to stage it`;
  }
  if (!fs.statSync(p).isFile()) return `${rel} is not a regular file`;
  if (inGit) {
    try {
      execFileSync("git", ["-C", repo, "ls-files", "--error-unmatch", "--", rel], { stdio: "ignore" });
    } catch {
      return `${rel} is not tracked by git (is it committed?)`;
    }
  }
  return undefined;
};
const stageValue = (value, where) => {
  if (typeof value !== "string") return value;
  const m = IN_REPO.exec(value);
  if (m) {
    const name = m[1];
    const from = path.join(repo, "services", name, "dist", "index.js");
    const problem = bundleProblem(name);
    if (problem) {
      problems.push(`${where}: ${problem}`);
      return value;
    }
    const to = path.join(stage, "mcp", name, "index.js");
    fs.mkdirSync(path.dirname(to), { recursive: true });
    fs.copyFileSync(from, to);
    return `\${PLUGIN_ROOT}/mcp/${name}/index.js`;
  }
  if (ESCAPES.test(value)) {
    problems.push(`${where}: ${JSON.stringify(value)} leaves the plugin root and has no staged copy`);
  }
  return value;
};
for (const [name, server] of servers) {
  server.command = stageValue(server.command, `${name}.command`);
  server.args = (server.args ?? []).map((a, i) => {
    // An absolute arg names a file outside the plugin, which the installed
    // copy does not carry. (command may be absolute: it is the interpreter.)
    if (typeof a === "string" && a.startsWith("/")) {
      problems.push(`${name}.args[${i}]: ${JSON.stringify(a)} is an absolute path outside the plugin; use \${PLUGIN_ROOT}/...`);
    }
    return stageValue(a, `${name}.args[${i}]`);
  });
  if (server.env) {
    for (const [k, v] of Object.entries(server.env)) server.env[k] = stageValue(v, `${name}.env.${k}`);
  }
}
if (problems.length) {
  for (const p of problems) console.error(`ERROR: ${p}`);
  process.exit(1);
}
fs.writeFileSync(cfgPath, JSON.stringify(cfg, null, 2) + "\n");
for (const [name, server] of servers) console.log(`staged ${name}: ${server.command} ${server.args.join(" ")}`);
EOF
}

if [[ -n "$STAGE_ONLY" ]]; then
  stage "$STAGE_ONLY"
  echo "Staged agy plugin in $STAGE_ONLY"
  exit 0
fi

if ! agy --version >/dev/null 2>&1; then
  echo "ERROR: agy is not installed or not on PATH (use --stage-only <dir> to stage without it)" >&2
  exit 1
fi

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
# Stage under a dir named after the plugin, in case agy names the install
# after the directory rather than plugin.json.
STAGE="$TMP/cadence"
stage "$STAGE"

echo "Validating $STAGE"
agy plugin validate --strict "$STAGE"
echo "Installing $STAGE"
agy plugin install "$STAGE"
echo "Installed the cadence agy plugin."
echo "issues-mcp under agy needs ISSUES_API_URL in the session env or apiUrl in ~/.issues-cli/config.json."
