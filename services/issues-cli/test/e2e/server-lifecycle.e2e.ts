import { execFileSync, spawn, type ChildProcess } from "node:child_process";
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

function psField(pid: number, field: "command" | "pgid"): string {
  return execFileSync("ps", ["-ww", "-o", `${field}=`, "-p", String(pid)], {
    encoding: "utf8",
    env: buildChildEnv({}),
  }).trim();
}

/** Run a nested vitest on one fixture (see abort-fixture.config.ts) in `home`. */
function spawnNestedRun(home: string, fixture: string): ChildProcess {
  return spawn(
    process.execPath,
    [join(CLI_DIR, "node_modules", "vitest", "vitest.mjs"), "run", "--config", "test/e2e/abort-fixture.config.ts", fixture],
    {
      cwd: CLI_DIR,
      // TMPDIR too: a killed run skips its teardown, and its template DB dir then
      // goes away with `home` instead of piling up in the real temp dir.
      env: buildChildEnv({ HOME: home, USERPROFILE: home, TMPDIR: home }),
      stdio: ["ignore", "pipe", "pipe"],
      // Own process group, so a test can signal the whole run (runner and workers) at once.
      detached: true,
    },
  );
}

function exitOf(run: ChildProcess): Promise<number | null> {
  return new Promise((r) => run.on("exit", (code) => r(code)));
}

/** Resolves false if `p` doesn't settle within `ms`. */
function within(p: Promise<unknown>, ms: number): Promise<boolean> {
  return Promise.race([p.then(() => true), new Promise<boolean>((r) => setTimeout(() => r(false), ms))]);
}

describe("test server lifecycle (#856)", () => {
  it("runs the server as node --import <tsx loader> with the watchdog, as its own process group", async () => {
    const server = await createTestServer();
    try {
      const command = psField(server.pid, "command");
      expect(command).not.toMatch(/\bnpx\b|npm exec/);
      expect(command).toMatch(/--import \S*\/tsx\/dist\/loader\.mjs/);
      expect(command).toContain("exit-with-parent.mjs");
      // Group leader, so killing -pid takes everything it starts.
      expect(Number(psField(server.pid, "pgid"))).toBe(server.pid);
    } finally {
      server.cleanup();
    }
  });

  it("cleanup() kills the whole server process tree", async () => {
    const server = await createTestServer();
    const tree = processTree(server.pid);
    server.cleanup();
    expect(await survivors(tree)).toEqual([]);
  });

  // The server must stop on its own when a supervisor (systemd, Docker, pkill, a test
  // runner) sends SIGTERM or SIGINT to it alone, with no SIGKILL needed (#858).
  for (const signal of ["SIGTERM", "SIGINT"] as const) {
    it(`${signal} to the server alone makes it exit cleanly within 5 s`, async () => {
      const server = await createTestServer();
      try {
        process.kill(server.pid, signal);
        const result = await Promise.race([
          server.exited,
          new Promise<"timeout">((r) => setTimeout(() => r("timeout"), 5_000)),
        ]);
        expect(result).toEqual({ code: 0, signal: null });
      } finally {
        server.cleanup();
      }
    });
  }

  // Checks the rejection and that nothing survives. The server is already dead
  // when the helper sees the exit, so this can't tell whether the helper killed it;
  // the timeout case below covers the kill on a failed start.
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
    // Far less than tsx's startup time, so the timeout always wins.
    await expect(createTestServer({ startTimeoutMs: 50 })).rejects.toThrow(/did not start within 50 ms/);
    const started = startedServerPids().slice(before);
    expect(started).toHaveLength(1);
    expect(await survivors(started)).toEqual([]);
  });
});

// Nested runs: a fresh vitest on one fixture, in its own temp HOME and TMPDIR.
describe("nested runs (#856)", () => {
  let dir: string | undefined;
  let runPid: number | undefined;
  let serverPid: number | undefined;

  afterEach(() => {
    // Kill whatever a failing test left, so a regression doesn't leak on the dev machine.
    // The run's group is ours (detached) and its workers can outlive the runner, so
    // it is always killed. The server or stand-in has no children: only if alive.
    const targets = [runPid !== undefined ? -runPid : undefined];
    if (serverPid !== undefined && isAlive(serverPid)) targets.push(-serverPid);
    for (const target of targets) {
      if (target === undefined) continue;
      try {
        process.kill(target, "SIGKILL");
      } catch {
        // already gone
      }
    }
    runPid = serverPid = undefined;
    if (dir) rmSync(dir, { recursive: true, force: true });
    dir = undefined;
  });

  // abort-fixture.ts starts a server, writes its pid to $HOME/server.pid and hangs.
  async function startHangingRun(): Promise<{ serverPid: number; exited: Promise<number | null> }> {
    dir = mkdtempSync(join(tmpdir(), "issues-e2e-abort-"));
    const pidFile = join(dir, "server.pid");
    const run = spawnNestedRun(dir, "abort-fixture");
    runPid = run.pid;
    const exited = exitOf(run);
    const ready = await waitFor(() => existsSync(pidFile) && readFileSync(pidFile, "utf8") !== "", 45_000);
    expect(ready, "nested run never reported its server pid").toBe(true);
    serverPid = Number(readFileSync(pidFile, "utf8"));
    expect(isAlive(serverPid)).toBe(true);
    return { serverPid, exited };
  }

  async function expectGone(pid: number, exited: Promise<number | null>): Promise<void> {
    expect(await within(exited, 30_000), "nested run did not exit").toBe(true);
    expect(await survivors([pid])).toEqual([]);
  }

  for (const signal of ["SIGINT", "SIGTERM"] as const) {
    it(`${signal} to the runner alone leaves no server behind`, { timeout: 90_000 }, async () => {
      const { serverPid, exited } = await startHangingRun();
      process.kill(runPid!, signal);
      await expectGone(serverPid, exited);
    });
  }

  it("SIGINT to the runner and its workers (Ctrl-C in a terminal) leaves no server behind", { timeout: 90_000 }, async () => {
    const { serverPid, exited } = await startHangingRun();
    process.kill(-runPid!, "SIGINT");
    await expectGone(serverPid, exited);
  });

  it("SIGKILL to the runner and its workers (no handler gets to run) leaves no server behind", { timeout: 90_000 }, async () => {
    const { serverPid, exited } = await startHangingRun();
    process.kill(-runPid!, "SIGKILL");
    await expectGone(serverPid, exited);
  });

  it("teardown fails the run and kills a server that is still running", { timeout: 90_000 }, async () => {
    dir = mkdtempSync(join(tmpdir(), "issues-e2e-leak-"));
    const run = spawnNestedRun(dir, "leak-fixture");
    runPid = run.pid;
    let output = "";
    run.stdout!.on("data", (d: Buffer) => (output += d.toString()));
    run.stderr!.on("data", (d: Buffer) => (output += d.toString()));
    const exited = exitOf(run);
    expect(await within(exited, 60_000), "nested run did not exit").toBe(true);
    // Read before any assertion, so afterEach can kill the stand-in if teardown didn't.
    const standinFile = join(dir, "standin.pid");
    if (existsSync(standinFile)) serverPid = Number(readFileSync(standinFile, "utf8"));
    expect(serverPid, "leak fixture never reported its stand-in pid").toBeDefined();
    expect(await exited).not.toBe(0);
    expect(output).toMatch(new RegExp(`still running and have been killed:\\s+${serverPid} `));
    expect(await survivors([serverPid!])).toEqual([]);
  });
});
