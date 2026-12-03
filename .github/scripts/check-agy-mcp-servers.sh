#!/usr/bin/env bash
# Start every MCP server of the Antigravity (agy) plugin bundle the way agy
# starts it, and fail unless each answers MCP initialize and tools/list.
# Sibling of check-plugin-mcp-servers.sh (the Claude Code plugin); the two
# harnesses start servers differently, so the checks are kept apart.
#
# Two configs are checked, both from a copy of the git-tracked files only:
#   in-repo  .agents/plugins/cadence/mcp_config.json, with PLUGIN_ROOT at that
#            dir inside the copy (agy --add-dir <clone>). Server paths may
#            climb to services/ but must stay inside the copy.
#   staged   the bundle scripts/install-agy.sh --stage-only builds, staged
#            outside the copy (what `agy plugin install` copies into
#            ~/.gemini). Server paths must stay inside the stage.
#
# Like agy (docs/spike-agy-plugin-runtime.md): the server's cwd is
# PLUGIN_ROOT, PLUGIN_ROOT is exported, and only ${PLUGIN_ROOT} is expanded;
# any other $VAR fails. Servers get only PATH, HOME (a scratch dir) and
# PLUGIN_ROOT, plus the config's env. The config must hold no URLs and no
# empty-string env values ("" blanks the var the server would inherit).
#
# issues-mcp (keyed by name; skipped if absent) also gets a URL probe, run
# twice: once with ISSUES_API_URL in its env, once with apiUrl in the scratch
# HOME's ~/.issues-cli/config.json. Both point at a local stub GraphQL server
# and one tool call must reach it. Under agy the cwd is the plugin root, so a
# consumer repo's CLAUDE.md is never in reach; these are the two ways a
# session configures the server.
#
# Usage: bash .github/scripts/check-agy-mcp-servers.sh [repo-dir]
#   repo-dir defaults to the current git checkout. Only tracked files are
#   copied, from its working tree: modified tracked files are tested, but a
#   new file is not until it is `git add`ed (as in CI, where only committed
#   files exist).

set -euo pipefail

REPO="${1:-.}"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

COPY="$WORK/repo"
STAGE="$WORK/stage/cadence"
mkdir -p "$COPY" "$WORK/homes"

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
) | tar -xf - -C "$COPY"

BUNDLE="$COPY/.agents/plugins/cadence"
if [[ ! -f "$BUNDLE/mcp_config.json" ]]; then
  echo "FAIL: .agents/plugins/cadence/mcp_config.json is not tracked in $REPO" >&2
  exit 1
fi

# Targets for the driver: label, config, plugin root, containment root.
TARGETS=(in-repo "$BUNDLE/mcp_config.json" "$BUNDLE" "$COPY")
status=0
if [[ ! -f "$COPY/scripts/install-agy.sh" ]]; then
  echo "FAIL: [staged] scripts/install-agy.sh is not tracked in $REPO"
  status=1
elif ! bash "$COPY/scripts/install-agy.sh" --stage-only "$STAGE" >"$WORK/stage.log" 2>&1; then
  echo "FAIL: [staged] scripts/install-agy.sh --stage-only failed"
  sed 's/^/    /' "$WORK/stage.log"
  status=1
else
  TARGETS+=(staged "$STAGE/mcp_config.json" "$STAGE" "$STAGE")
fi

# Run from a neutral dir; each server gets its own cwd (its plugin root).
cd "$WORK"
CHECK_AGY_HOMES="$WORK/homes" node - "${TARGETS[@]}" <<'EOF' || status=1
const { spawn } = require("node:child_process");
const fs = require("node:fs");
const path = require("node:path");
const http = require("node:http");

// Overridable so the self-test can exercise the timeout cheaply.
const TIMEOUT_MS = Number(process.env.CHECK_AGY_MCP_TIMEOUT_MS) || 20_000;
const HOMES = process.env.CHECK_AGY_HOMES;

const targets = [];
for (let i = 2; i < process.argv.length; i += 4) {
  const [label, config, root, contain] = process.argv.slice(i, i + 4);
  targets.push({ label, config, root, contain });
}

// A loopback stub GraphQL server that counts requests to /graphql.
async function startStub() {
  let hits = 0;
  const stub = http.createServer((req, res) => {
    if (req.url.split("?")[0] === "/graphql") hits++;
    req.resume();
    req.on("end", () => {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ data: null, errors: [{ message: "stub" }] }));
    });
  });
  const close = () => {
    stub.close();
    stub.closeAllConnections?.();
  };
  try {
    await new Promise((resolve, reject) => {
      stub.once("error", reject);
      stub.listen(0, "127.0.0.1", resolve);
    });
  } catch (e) {
    close();
    throw e;
  }
  return { port: stub.address().port, hit: () => hits > 0, close };
}

// Per-server probes, keyed by mcpServers name. Each variant runs as its own
// handshake. setup(home) runs before spawn and returns { env, call, hit(),
// problem, close() }: env is merged into the server env, call is the
// tools/call params sent after tools/list, and the server passes only if
// hit() is true by the time the call is answered. ISSUES_AUTH_TOKEN skips
// the gh PAT exchange, so the first tool call goes straight to the API.
const probes = {
  "issues-mcp": [
    {
      variant: "ISSUES_API_URL probe",
      setup: async () => {
        const s = await startStub();
        return {
          env: { ISSUES_AUTH_TOKEN: "probe-token", ISSUES_API_URL: `http://127.0.0.1:${s.port}/graphql` },
          call: { name: "ticket_get", arguments: { id: "probe" } },
          hit: s.hit,
          problem: "issues-mcp did not reach the ISSUES_API_URL in its env",
          close: s.close,
        };
      },
    },
    {
      // No /graphql suffix, so the server's normalization is exercised too.
      variant: "~/.issues-cli apiUrl probe",
      setup: async (home) => {
        const s = await startStub();
        try {
          fs.mkdirSync(path.join(home, ".issues-cli"), { recursive: true });
          fs.writeFileSync(
            path.join(home, ".issues-cli", "config.json"),
            JSON.stringify({ apiUrl: `http://127.0.0.1:${s.port}` }) + "\n",
          );
        } catch (e) {
          s.close();
          throw e;
        }
        return {
          env: { ISSUES_AUTH_TOKEN: "probe-token" },
          call: { name: "ticket_get", arguments: { id: "probe" } },
          hit: s.hit,
          problem: "issues-mcp did not reach the apiUrl in ~/.issues-cli/config.json",
          close: s.close,
        };
      },
    },
  ],
};

const URL_RE = /[a-z][a-z0-9+.-]*:\/\//i;

// Path-like: has a "/" or a script extension, and is not a flag, URL or
// npm package spec (@scope/pkg).
function pathLike(value) {
  if (/^[-@]/.test(value) || URL_RE.test(value)) return false;
  return value.includes("/") || /\.(c|m)?[jt]s$/.test(value);
}

function inside(child, parent) {
  const rel = path.relative(parent, child);
  return rel === "" || (rel !== ".." && !rel.startsWith(`..${path.sep}`) && !path.isAbsolute(rel));
}

// agy's expansion as observed: ${PLUGIN_ROOT}. Nothing else is relied on.
function expand(value, where, root, problems) {
  if (typeof value !== "string") {
    problems.push(`${where}: ${JSON.stringify(value)} is not a string`);
    return "";
  }
  const out = value.replace(/\$\{PLUGIN_ROOT\}/g, root);
  if (out.includes("$")) {
    problems.push(`${where}: ${JSON.stringify(value)} uses a variable other than \${PLUGIN_ROOT}, which agy is not known to expand`);
  }
  if (URL_RE.test(value)) {
    problems.push(`${where}: ${JSON.stringify(value)} is a URL; mcp_config.json must not carry URLs (servers find their API from the session env)`);
  }
  return out;
}

function lint(name, cfg, target) {
  const problems = [];
  const where = (w) => `${name}.${w}`;
  const command = expand(cfg.command ?? "", where("command"), target.root, problems);
  const args = (cfg.args ?? []).map((a, i) => expand(a, where(`args[${i}]`), target.root, problems));
  const env = {};
  for (const [k, v] of Object.entries(cfg.env ?? {})) {
    if (v === "") problems.push(`${where(`env.${k}`)}: "" blanks the ${k} the server would inherit from the session; leave the key out`);
    env[k] = expand(v, where(`env.${k}`), target.root, problems);
  }
  const checkPath = (value, raw, w) => {
    if (!pathLike(value)) return;
    if (!path.isAbsolute(value)) {
      problems.push(`${where(w)}: ${JSON.stringify(raw)} is relative; use \${PLUGIN_ROOT}/...`);
    } else if (!inside(path.resolve(value), target.contain)) {
      problems.push(`${where(w)}: ${JSON.stringify(raw)} resolves outside the ${target.label} plugin (${path.resolve(value)})`);
    }
  };
  checkPath(command, cfg.command, "command");
  args.forEach((a, i) => checkPath(a, cfg.args[i], `args[${i}]`));
  return { command, args, env, problems };
}

async function handshake(target, name, cfg, variant) {
  const id = `[${target.label}] ${name}${variant ? ` (${variant.variant})` : ""}`;
  let probe = null;
  try {
    const { command, args, env, problems } = lint(name, cfg, target);
    if (problems.length) return { id, ok: false, problems };
    const home = fs.mkdtempSync(path.join(HOMES, "h-"));
    probe = variant ? await variant.setup(home) : null;
    const childEnv = { PATH: process.env.PATH, HOME: home, PLUGIN_ROOT: target.root, ...probe?.env, ...env };
    return await run(id, command, args, childEnv, target.root, probe);
  } catch (e) {
    // A throw in probe setup or the handshake fails this server only.
    return { id, ok: false, problems: [`check error: ${e?.stack ?? e}`] };
  } finally {
    probe?.close();
  }
}

function run(id, command, args, env, cwd, probe) {
  return new Promise((resolve) => {
    let stderr = "";
    let buf = "";
    let done = false;
    // detached: the server leads its own process group, so finish() can kill
    // any children it started too.
    const child = spawn(command, args, { cwd, env, stdio: ["pipe", "pipe", "pipe"], detached: true });
    const send = (msg) => child.stdin.write(JSON.stringify(msg) + "\n");
    const finish = (ok, problem) => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      try { process.kill(-child.pid, "SIGKILL"); } catch { child.kill("SIGKILL"); }
      resolve({ id, ok, problems: problem ? [problem] : [], stderr });
    };
    child.stdin.on("error", () => {});
    let probing = false;
    const timer = setTimeout(() => finish(false, probing
      ? `${probe.problem}: no tools/call response within ${TIMEOUT_MS} ms`
      : `no initialize and tools/list response within ${TIMEOUT_MS} ms`), TIMEOUT_MS);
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
        if (msg.id === 1) {
          if (!msg.result?.serverInfo?.name) return finish(false, `bad initialize response: ${line}`);
          send({ jsonrpc: "2.0", method: "notifications/initialized" });
          send({ jsonrpc: "2.0", id: 2, method: "tools/list" });
        } else if (msg.id === 2) {
          if (!msg.result?.tools?.length) return finish(false, `bad tools/list response: ${line}`);
          if (!probe) return finish(true);
          probing = true;
          send({ jsonrpc: "2.0", id: 3, method: "tools/call", params: probe.call });
        } else if (msg.id === 3) {
          // A tool error is fine; only whether the request reached the stub
          // matters.
          if (probe.hit()) finish(true);
          else finish(false, `${probe.problem}; tools/call answered: ${line.slice(0, 300)}`);
        }
      }
    });
    send({
      jsonrpc: "2.0", id: 1, method: "initialize",
      params: { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "check-agy-mcp-servers", version: "0" } },
    });
  });
}

(async () => {
  let failed = 0;
  const jobs = [];
  for (const target of targets) {
    let servers;
    try {
      servers = Object.entries(JSON.parse(fs.readFileSync(target.config, "utf8")).mcpServers ?? {});
    } catch (e) {
      console.log(`FAIL: [${target.label}] cannot read ${target.config}: ${e.message}`);
      failed++;
      continue;
    }
    // The bundle is meant to ship servers; a renamed or emptied key must
    // not pass vacuously.
    if (servers.length === 0) {
      console.log(`FAIL: [${target.label}] mcp_config.json has no mcpServers`);
      failed++;
      continue;
    }
    for (const [name, cfg] of servers) {
      for (const variant of probes[name] ?? [null]) jobs.push(handshake(target, name, cfg, variant));
    }
  }
  for (const r of await Promise.all(jobs)) {
    if (r.ok) {
      console.log(`PASS: ${r.id} completed the MCP handshake and listed tools`);
      continue;
    }
    failed++;
    console.log(`FAIL: ${r.id}`);
    for (const p of r.problems) console.log(`    ${p}`);
    if (r.stderr) console.log(r.stderr.trimEnd().split("\n").slice(-10).map((l) => `    stderr: ${l}`).join("\n"));
  }
  process.exit(failed ? 1 : 0);
})();
EOF

exit "$status"
