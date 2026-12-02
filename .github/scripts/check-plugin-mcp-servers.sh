#!/usr/bin/env bash
# Start every MCP server in .claude-plugin/plugin.json the way an installed
# plugin starts it, and fail unless each answers MCP initialize and tools/list.
#
# "Installed" means: only git-tracked files (an installed plugin has no
# untracked build output or node_modules), ${CLAUDE_PLUGIN_ROOT} pointing at
# that copy, and a working directory somewhere else (the session's project).
# Like Claude Code, only ${VAR} and ${VAR:-default} are expanded; a bare $VAR
# is passed through literally, so the check rejects it.
#
# Usage: bash .github/scripts/check-plugin-mcp-servers.sh [repo-dir]
#   repo-dir defaults to the current git checkout. Tracked files are copied
#   from its working tree, so staged and modified files are what is tested.

set -euo pipefail

REPO="${1:-.}"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

ROOT="$WORK/plugin"
mkdir -p "$ROOT" "$WORK/project" "$WORK/home"

if ! node --version >/dev/null 2>&1; then
  echo "FAIL: node is required" >&2
  exit 1
fi

# Copy the tracked regular files that exist in the working tree. Symlinks are
# skipped so the copy can never reach outside the repo.
(
  cd "$REPO"
  git ls-files -z | while IFS= read -r -d '' f; do
    if [[ -f "$f" && ! -L "$f" ]]; then
      printf '%s\0' "$f"
    fi
  done | tar --null -T - -cf -
) | tar -xf - -C "$ROOT"

if [[ ! -f "$ROOT/.claude-plugin/plugin.json" ]]; then
  echo "FAIL: .claude-plugin/plugin.json is not tracked in $REPO" >&2
  exit 1
fi

# The driver runs from $WORK/project, with a scratch HOME so no user config
# leaks in. Servers inherit only PATH and HOME, plus the manifest's env.
cd "$WORK/project"
HOME="$WORK/home" CLAUDE_PLUGIN_ROOT="$ROOT" node - "$ROOT/.claude-plugin/plugin.json" <<'EOF'
const { spawn } = require("node:child_process");
const fs = require("node:fs");

const manifest = JSON.parse(fs.readFileSync(process.argv[2], "utf8"));
const servers = Object.entries(manifest.mcpServers ?? {});
// Overridable so the self-test can exercise the timeout cheaply.
const TIMEOUT_MS = Number(process.env.CHECK_PLUGIN_MCP_TIMEOUT_MS) || 20_000;
const path = require("node:path");

// A path a server is started from must not depend on the session's cwd.
// Anything with a "/" or a script extension that is still relative after
// expansion would resolve against the user's project, not the plugin.
// Flags (-x, --opt=a/b), URLs and npm package specs (@scope/pkg) are not
// paths and are left alone.
function relativePath(value) {
  if (path.isAbsolute(value) || /^[-@]/.test(value) || /^[a-z][a-z0-9+.-]*:\/\//i.test(value)) return false;
  return value.includes("/") || /\.(c|m)?[jt]s$/.test(value);
}

// Claude Code's expansion: ${VAR} and ${VAR:-default}. Anything else that
// still contains "$" reaches the server literally, which is the bug class.
function expand(value, where, problems) {
  const out = value.replace(/\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}/g, (_, name, dflt) => {
    const v = process.env[name];
    if (v !== undefined && v !== "") return v;
    if (dflt !== undefined) return dflt;
    problems.push(`${where}: \${${name}} is not set`);
    return "";
  });
  if (/\$(?!\{)/.test(value)) {
    problems.push(`${where}: ${JSON.stringify(value)} uses $VAR, which Claude Code does not expand (use \${VAR})`);
  }
  return out;
}

function handshake(name, cfg) {
  return new Promise((resolve) => {
    const problems = [];
    const command = expand(cfg.command ?? "", `${name}.command`, problems);
    const args = (cfg.args ?? []).map((a, i) => expand(a, `${name}.args[${i}]`, problems));
    const env = { PATH: process.env.PATH, HOME: process.env.HOME };
    for (const [k, v] of Object.entries(cfg.env ?? {})) env[k] = expand(v, `${name}.env.${k}`, problems);
    const relHint = "is relative to the session cwd; use ${CLAUDE_PLUGIN_ROOT}/...";
    if (relativePath(command)) problems.push(`${name}.command: ${JSON.stringify(cfg.command)} ${relHint}`);
    args.forEach((a, i) => {
      if (relativePath(a)) problems.push(`${name}.args[${i}]: ${JSON.stringify(cfg.args[i])} ${relHint}`);
    });
    if (problems.length) return resolve({ name, ok: false, problems });

    let stderr = "";
    let buf = "";
    let done = false;
    // detached: the server leads its own process group, so finish() can kill
    // any children it started too.
    const child = spawn(command, args, { env, stdio: ["pipe", "pipe", "pipe"], detached: true });
    const send = (msg) => child.stdin.write(JSON.stringify(msg) + "\n");
    const finish = (ok, problem) => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      try { process.kill(-child.pid, "SIGKILL"); } catch { child.kill("SIGKILL"); }
      resolve({ name, ok, problems: problem ? [problem] : [], stderr });
    };
    // A server that exits mid-handshake makes writes fail with EPIPE; the
    // exit handler reports it.
    child.stdin.on("error", () => {});
    const timer = setTimeout(() => finish(false, `no initialize and tools/list response within ${TIMEOUT_MS} ms`), TIMEOUT_MS);
    child.on("error", (e) => finish(false, `spawn ${command}: ${e.message}`));
    child.on("exit", (code, sig) => finish(false, `exited (code ${code}, signal ${sig}) before answering initialize and tools/list`));
    child.stderr.on("data", (d) => { stderr += d; });
    child.stdout.on("data", (d) => {
      buf += d;
      let nl;
      while ((nl = buf.indexOf("\n")) >= 0) {
        const line = buf.slice(0, nl);
        buf = buf.slice(nl + 1);
        let msg;
        try { msg = JSON.parse(line); } catch { continue; }
        // initialize proves the server starts; tools/list proves the tool
        // schemas (bundled SDK and zod included) load too.
        if (msg.id === 1) {
          if (!msg.result?.serverInfo?.name) return finish(false, `bad initialize response: ${line}`);
          send({ jsonrpc: "2.0", method: "notifications/initialized" });
          send({ jsonrpc: "2.0", id: 2, method: "tools/list" });
        } else if (msg.id === 2) {
          if (msg.result?.tools?.length) finish(true);
          else finish(false, `bad tools/list response: ${line}`);
        }
      }
    });
    send({
      jsonrpc: "2.0", id: 1, method: "initialize",
      params: { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "check-plugin-mcp-servers", version: "0" } },
    });
  });
}

(async () => {
  // The plugin is meant to ship servers; a renamed or emptied key must not
  // pass vacuously.
  if (servers.length === 0) {
    console.log("FAIL: plugin.json has no mcpServers");
    process.exit(1);
  }
  let failed = 0;
  for (const r of await Promise.all(servers.map(([n, c]) => handshake(n, c)))) {
    if (r.ok) {
      console.log(`PASS: ${r.name} completed the MCP handshake and listed tools`);
      continue;
    }
    failed++;
    console.log(`FAIL: ${r.name}`);
    for (const p of r.problems) console.log(`    ${p}`);
    if (r.stderr) console.log(r.stderr.trimEnd().split("\n").slice(-10).map((l) => `    stderr: ${l}`).join("\n"));
  }
  process.exit(failed ? 1 : 0);
})();
EOF
