import { execFileSync, execSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readdirSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

import { buildChildEnv } from "./childEnv.js";

const REPO_ROOT = resolve(__dirname, "../../../..");
const ISSUES_SERVICE_DIR = join(REPO_ROOT, "services", "issues");

export async function setup({ provide }: { provide: (key: string, value: unknown) => void }) {
  const templateDir = mkdtempSync(join(tmpdir(), "issues-e2e-template-"));
  const templateDbPath = join(templateDir, "template.db");
  const databaseUrl = `file:${templateDbPath}`;

  // Allowlisted env only (see childEnv.ts), with a throwaway HOME like the other children.
  const home = join(templateDir, "home");
  mkdirSync(home);
  const env = buildChildEnv({ DATABASE_URL: databaseUrl, HOME: home, USERPROFILE: home });

  try {
    // Run migrations once for all test files
    execSync("npx prisma migrate deploy", {
      cwd: ISSUES_SERVICE_DIR,
      env,
      stdio: "pipe",
    });

    // Seed the template DB once
    execSync("npx prisma db seed", {
      cwd: ISSUES_SERVICE_DIR,
      env,
      stdio: "pipe",
    });
  } catch (err) {
    // Clean up on failure so we don't leave orphaned temp dirs
    rmSync(templateDir, { recursive: true, force: true });
    throw new Error(
      `CLI E2E globalSetup failed: ${err instanceof Error ? err.message : String(err)}`
    );
  }

  provide("templateDbPath", templateDbPath);

  // helpers.ts writes one empty file per test server it starts, named by pid.
  const serverPidDir = join(templateDir, "server-pids");
  mkdirSync(serverPidDir);
  provide("serverPidDir", serverPidDir);

  return async () => {
    // Runs after every test file is done: no test server may still be running.
    const leaked = await leakedServers(serverPidDir);
    try {
      rmSync(templateDir, { recursive: true, force: true });
    } catch {
      // best-effort cleanup
    }
    if (leaked.length > 0) {
      throw new Error(
        `CLI E2E teardown: ${leaked.length} issues test server(s) were still running and have been killed:\n` +
          leaked.join("\n"),
      );
    }
  };
}

const SERVER_ENTRY = join(ISSUES_SERVICE_DIR, "src", "index.ts");
// Only harness-started servers carry this preload (helpers.ts), so a developer's own
// server or editor on src/index.ts never matches.
const SERVER_PRELOAD = "exit-with-parent.mjs";

/** Command line of pid, or undefined if there is no such process. */
function commandOf(pid: number): string | undefined {
  try {
    return execFileSync("ps", ["-ww", "-o", "command=", "-p", String(pid)], {
      encoding: "utf8",
      env: buildChildEnv({}),
    }).trim();
  } catch {
    return undefined; // ps exits 1: no such process
  }
}

function isTestServer(command: string | undefined): command is string {
  return command !== undefined && command.includes(SERVER_ENTRY) && command.includes(SERVER_PRELOAD);
}

/**
 * Recorded server pids still running this checkout's test server, each returned as
 * "pid command" after its process group is SIGKILLed. A pid running anything else
 * was reused by another process and is left alone. A match is re-checked for up to
 * 300 ms first, so a server SIGKILLed a moment ago isn't reported.
 */
async function leakedServers(pidDir: string): Promise<string[]> {
  let candidates: { pid: number; command: string }[] = [];
  for (const name of readdirSync(pidDir)) {
    if (!/^\d+$/.test(name)) continue;
    const pid = Number(name);
    const command = commandOf(pid);
    if (isTestServer(command)) candidates.push({ pid, command });
  }
  for (let i = 0; i < 3 && candidates.length > 0; i++) {
    await new Promise((r) => setTimeout(r, 100));
    candidates = candidates.filter((c) => isTestServer(commandOf(c.pid)));
  }
  for (const { pid } of candidates) {
    try {
      process.kill(-pid, "SIGKILL"); // spawned detached: pid is its group id
    } catch {
      // already gone
    }
  }
  return candidates.map((c) => `${c.pid} ${c.command}`);
}
