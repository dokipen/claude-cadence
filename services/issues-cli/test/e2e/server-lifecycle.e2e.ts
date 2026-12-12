import { execFileSync, spawn } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { afterEach, describe, expect, it } from "vitest";

import { buildChildEnv } from "./childEnv.js";
import { createTestServer, startedServerPids } from "./helpers.js";

const CLI_DIR = resolve(__dirname, "../..");

/** pid and all its descendants (pgrep -P, recursively). */
function processTree(pid: number): number[] {
  const out = [pid];
  for (let i = 0; i < out.length; i++) {
    let children = "";
    try {
      children = execFileSync("pgrep", ["-P", String(out[i])], { encoding: "utf8", env: buildChildEnv({}) });
    } catch {
      // pgrep exits 1 when there are no children
    }
    out.push(...children.split(/\s+/).filter(Boolean).map(Number));
  }
  return out;
}

function isAlive(pid: number): boolean {
  try {
    process.kill(pid, 0);
    return true;
  } catch (err) {
    return (err as NodeJS.ErrnoException).code === "EPERM";
  }
}

async function waitFor(cond: () => boolean, ms: number): Promise<boolean> {
  const deadline = Date.now() + ms;
  while (!cond()) {
    if (Date.now() > deadline) return false;
    await new Promise((r) => setTimeout(r, 100));
  }
  return true;
}

/** The pids still alive after waiting up to `ms` for all of them to exit. */
async function survivors(pids: number[], ms = 5_000): Promise<number[]> {
  await waitFor(() => pids.every((p) => !isAlive(p)), ms);
  return pids.filter(isAlive);
}

describe("test server lifecycle (#856)", () => {
  it("cleanup() kills the whole server process tree", async () => {
    const server = await createTestServer();
    const tree = processTree(server.pid);
    server.cleanup();
    expect(await survivors(tree)).toEqual([]);
  });

  it("a server that exits during startup leaves no process behind", async () => {
    const before = startedServerPids().length;
    // An out-of-range port makes listen() throw, so the server exits non-zero.
    await expect(createTestServer({ env: { PORT: "99999" } })).rejects.toThrow(/exited before it was ready/);
    const started = startedServerPids().slice(before);
    expect(started).toHaveLength(1);
    expect(await survivors(started)).toEqual([]);
  });

  it("a server that does not start in time leaves no process behind", async () => {
    const before = startedServerPids().length;
    await expect(createTestServer({ startTimeoutMs: 1 })).rejects.toThrow(/did not start within 1 ms/);
    const started = startedServerPids().slice(before);
    expect(started).toHaveLength(1);
    expect(await survivors(started)).toEqual([]);
  });
});

// Interrupting a run: start a nested vitest on abort-fixture.ts, which starts a
// server, reports its pid and then hangs; kill the run and check the server is gone.
describe("an interrupted test run leaves no server behind (#856)", () => {
  let dir: string | undefined;
  let runPid: number | undefined;

  afterEach(() => {
    if (runPid !== undefined) {
      try {
        process.kill(-runPid, "SIGKILL");
      } catch {
        // already gone
      }
    }
    runPid = undefined;
    if (dir) rmSync(dir, { recursive: true, force: true });
    dir = undefined;
  });

  async function startHangingRun(): Promise<{ serverPid: number; exited: Promise<void> }> {
    dir = mkdtempSync(join(tmpdir(), "issues-e2e-abort-"));
    // The fixture writes the server pid to $HOME/server.pid.
    const pidFile = join(dir, "server.pid");
    const run = spawn(
      process.execPath,
      [join(CLI_DIR, "node_modules", "vitest", "vitest.mjs"), "run", "--config", "test/e2e/abort-fixture.config.ts"],
      {
        cwd: CLI_DIR,
        env: buildChildEnv({ HOME: dir, USERPROFILE: dir }),
        stdio: "ignore",
        // Own process group, so a test can signal the whole run (runner and workers) at once.
        detached: true,
      },
    );
    runPid = run.pid;
    const exited = new Promise<void>((r) => run.on("exit", () => r()));
    const ready = await waitFor(() => existsSync(pidFile) && readFileSync(pidFile, "utf8") !== "", 45_000);
    expect(ready, "nested run never reported its server pid").toBe(true);
    const serverPid = Number(readFileSync(pidFile, "utf8"));
    expect(isAlive(serverPid)).toBe(true);
    return { serverPid, exited };
  }

  for (const signal of ["SIGINT", "SIGTERM"] as const) {
    it(`${signal} to the runner alone`, { timeout: 90_000 }, async () => {
      const { serverPid, exited } = await startHangingRun();
      process.kill(runPid!, signal);
      await exited;
      expect(await survivors([serverPid])).toEqual([]);
    });
  }

  it("SIGINT to the runner and its workers (Ctrl-C in a terminal)", { timeout: 90_000 }, async () => {
    const { serverPid, exited } = await startHangingRun();
    process.kill(-runPid!, "SIGINT");
    await exited;
    expect(await survivors([serverPid])).toEqual([]);
  });

  it("SIGKILL to the runner and its workers (no handler gets to run)", { timeout: 90_000 }, async () => {
    const { serverPid, exited } = await startHangingRun();
    process.kill(-runPid!, "SIGKILL");
    await exited;
    expect(await survivors([serverPid])).toEqual([]);
  });
});
