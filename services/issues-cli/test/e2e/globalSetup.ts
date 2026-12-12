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

  return () => {
    // Runs after every test file is done: no test server may still be running.
    const leaked = leakedServers(serverPidDir);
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

/**
 * Recorded server pids that are still running this checkout's issues server.
 * Each one is SIGKILLed (with its process group) and returned as "pid command".
 * A pid whose command is something else was reused by another process: left alone.
 */
function leakedServers(pidDir: string): string[] {
  const leaked: string[] = [];
  for (const name of readdirSync(pidDir)) {
    const pid = Number(name);
    if (!Number.isInteger(pid) || pid <= 0) continue;
    let command: string;
    try {
      command = execFileSync("ps", ["-ww", "-o", "command=", "-p", String(pid)], {
        encoding: "utf8",
        env: buildChildEnv({}),
      }).trim();
    } catch {
      continue; // ps exits 1: no such process
    }
    if (!command.includes(SERVER_ENTRY)) continue;
    for (const target of [-pid, pid]) {
      try {
        process.kill(target, "SIGKILL");
      } catch {
        // already gone
      }
    }
    leaked.push(`${pid} ${command}`);
  }
  return leaked;
}
