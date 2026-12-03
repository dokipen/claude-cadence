import { describe, it, expect, afterEach } from "vitest";
import { spawn, type ChildProcess } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { buildChildEnv } from "./childEnv.js";

/**
 * #812: refresh tokens are single-use, so a CLI killed while its refresh is in
 * flight loses the rotated pair (the server already revoked the old one) and
 * strands auth until re-login. During a refresh the CLI must defer
 * SIGTERM/SIGINT/SIGHUP, save the new tokens, then exit with 128+signo.
 * Outside a refresh, SIGTERM must kill the CLI promptly.
 *
 * Uses an in-test fake GraphQL server so the test controls when the refresh
 * response is sent.
 *
 * Which window each test covers:
 * - Test A signals while the refresh is in flight: the server has rotated
 *   (old-refresh is already revoked) and the response is held. This is the
 *   window a kill strands auth.json in.
 * - Test B signals during an ordinary query, outside any refresh.
 * - The window between the refresh response arriving and the save cannot take
 *   a signal: Node runs signal handlers as event-loop callbacks, and the save is
 *   a synchronous write in the same microtask chain as the response, with no
 *   await in between. A subprocess test cannot aim a signal at that gap, so
 *   src/client.test.ts proves the ordering instead ("saves the rotated pair
 *   before any other work once the refresh response resolves").
 * - SIGKILL cannot be deferred at all; the ticket watcher sends SIGTERM first.
 */

const CLI_DIR = fileURLToPath(new URL("../..", import.meta.url));

interface Deferred {
  promise: Promise<void>;
  resolve: () => void;
}
function deferred(): Deferred {
  let resolve!: () => void;
  const promise = new Promise<void>((r) => {
    resolve = r;
  });
  return { promise, resolve };
}

function withTimeout<T>(p: Promise<T>, ms: number, what: string): Promise<T> {
  let timer: NodeJS.Timeout;
  const timeout = new Promise<never>((_, reject) => {
    timer = setTimeout(() => reject(new Error(`timed out waiting for ${what}`)), ms);
  });
  return Promise.race([p, timeout]).finally(() => clearTimeout(timer));
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

const ME = {
  id: "u1",
  githubId: 1,
  login: "testuser",
  displayName: "Test User",
  avatarUrl: null,
  createdAt: "2024-01-01T00:00:00.000Z",
};

interface FakeServer {
  url: string;
  server: Server;
  refreshCount: () => number;
  /** Resolves when the refreshToken mutation has arrived (and old-refresh was revoked). */
  refreshArrived: Promise<void>;
  /** Resolves when a normal query authorized with a valid access token has arrived. */
  queryArrived: Promise<void>;
  /** Let a held refresh / query response go. */
  releaseRefresh: () => void;
  releaseQuery: () => void;
}

function startFakeServer(opts: { holdQuery?: boolean }): Promise<FakeServer> {
  const revoked = new Set<string>();
  let refreshes = 0;
  const refreshArrived = deferred();
  const refreshRelease = deferred();
  const queryArrived = deferred();
  const queryRelease = deferred();
  const sockets = new Set<import("node:net").Socket>();

  const server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", async () => {
      let body: { query?: string; variables?: { refreshToken?: string } } = {};
      try {
        body = JSON.parse(Buffer.concat(chunks).toString("utf-8"));
      } catch {
        // leave empty
      }
      const send = (payload: unknown) => {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify(payload));
      };
      const unauth = (message: string) =>
        send({ errors: [{ message, extensions: { code: "UNAUTHENTICATED" } }], data: null });

      if (body.query?.includes("refreshToken(")) {
        refreshes++;
        const presented = body.variables?.refreshToken;
        if (presented !== "old-refresh" || revoked.has(presented)) {
          unauth("Invalid or revoked refresh token");
          return;
        }
        revoked.add("old-refresh");
        refreshArrived.resolve();
        await refreshRelease.promise;
        send({
          data: {
            refreshToken: {
              token: "new-access",
              refreshToken: "new-refresh",
              user: { id: "u1", login: "testuser" },
            },
          },
        });
        return;
      }

      const auth = req.headers.authorization;
      if (auth === "Bearer new-access") {
        if (opts.holdQuery) {
          queryArrived.resolve();
          await queryRelease.promise;
        }
        send({ data: { me: ME } });
        return;
      }
      unauth("Authentication required");
    });
  });
  server.on("connection", (s) => {
    sockets.add(s);
    s.on("close", () => sockets.delete(s));
  });

  return new Promise((resolve) => {
    server.listen(0, "127.0.0.1", () => {
      const { port } = server.address() as AddressInfo;
      resolve({
        url: `http://127.0.0.1:${port}/graphql`,
        server,
        refreshCount: () => refreshes,
        refreshArrived: refreshArrived.promise,
        queryArrived: queryArrived.promise,
        releaseRefresh: refreshRelease.resolve,
        releaseQuery: queryRelease.resolve,
      });
    });
  });
}

interface Run {
  child: ChildProcess;
  stderr: () => string;
  stdout: () => string;
  exited: Promise<{ code: number | null; signal: NodeJS.Signals | null }>;
}

function startCli(home: string, url: string): Run {
  // node --import tsx (not npx tsx) so the signal reaches the process running the CLI code.
  const child = spawn(
    process.execPath,
    ["--import", "tsx", "src/index.ts", "auth", "whoami", "--json"],
    {
      cwd: CLI_DIR,
      env: buildChildEnv({
        HOME: home,
        USERPROFILE: home,
        ISSUES_API_URL: url,
        FORCE_COLOR: "0",
        NO_COLOR: "1",
      }),
      stdio: ["ignore", "pipe", "pipe"],
    },
  );
  let stdout = "";
  let stderr = "";
  child.stdout!.on("data", (d: Buffer) => (stdout += d.toString()));
  child.stderr!.on("data", (d: Buffer) => (stderr += d.toString()));
  const exited = new Promise<{ code: number | null; signal: NodeJS.Signals | null }>((resolve) => {
    child.on("close", (code, signal) => resolve({ code, signal }));
  });
  return { child, stderr: () => stderr, stdout: () => stdout, exited };
}

describe("signals during token refresh (#812)", () => {
  let fake: FakeServer | undefined;
  let home: string | undefined;
  const children: ChildProcess[] = [];

  afterEach(() => {
    for (const c of children.splice(0)) {
      if (c.exitCode === null && c.signalCode === null) c.kill("SIGKILL");
    }
    fake?.releaseRefresh();
    fake?.releaseQuery();
    fake?.server.closeAllConnections();
    fake?.server.close();
    fake = undefined;
    if (home) rmSync(home, { recursive: true, force: true });
    home = undefined;
  });

  function writeAuth(token: string, refreshToken: string): string {
    home = mkdtempSync(join(tmpdir(), "issues-e2e-signal-"));
    const dir = join(home, ".issues-cli");
    mkdirSync(dir, { recursive: true, mode: 0o700 });
    writeFileSync(join(dir, "auth.json"), JSON.stringify({ token, refreshToken }), { mode: 0o600 });
    return join(dir, "auth.json");
  }

  it("defers SIGTERM during a refresh, saves the rotated tokens, then exits 143", async () => {
    fake = await startFakeServer({});
    const authFile = writeAuth("old-access", "old-refresh");

    const run = startCli(home!, fake.url);
    children.push(run.child);

    await withTimeout(fake.refreshArrived, 60_000, "the refresh request to reach the server");
    run.child.kill("SIGTERM");
    // The CLI must stay alive the whole time the refresh is in flight.
    const watchUntil = Date.now() + 300;
    while (Date.now() < watchUntil) {
      expect(run.child.exitCode).toBeNull();
      expect(run.child.signalCode).toBeNull();
      await sleep(20);
    }
    expect(run.child.exitCode).toBeNull();
    expect(run.child.signalCode).toBeNull();
    fake.releaseRefresh();

    const { code } = await withTimeout(run.exited, 30_000, "the CLI to exit");
    expect(code).toBe(143);
    expect(run.stderr()).toContain("issues: received SIGTERM during token refresh");
    expect(run.stderr()).toContain("issues: received SIGTERM during token refresh (the new tokens were saved); exiting");

    const stored = JSON.parse(readFileSync(authFile, "utf-8"));
    expect(stored.token).toBe("new-access");
    expect(stored.refreshToken).toBe("new-refresh");

    // The next run uses the saved tokens and needs no refresh.
    const refreshesBefore = fake.refreshCount();
    const second = startCli(home!, fake.url);
    children.push(second.child);
    const result = await withTimeout(second.exited, 60_000, "the second CLI run to exit");
    expect(second.stderr()).not.toContain("Authentication required");
    expect(result.code).toBe(0);
    expect(JSON.parse(second.stdout()).login).toBe("testuser");
    expect(fake.refreshCount()).toBe(refreshesBefore);
  }, 180_000);

  it("SIGTERM outside a refresh kills the CLI promptly (no deferral)", async () => {
    fake = await startFakeServer({ holdQuery: true });
    writeAuth("new-access", "new-refresh");

    const run = startCli(home!, fake.url);
    children.push(run.child);

    await withTimeout(fake.queryArrived, 60_000, "the query to reach the server");
    const sentAt = Date.now();
    run.child.kill("SIGTERM");
    const { code, signal } = await withTimeout(run.exited, 10_000, "the CLI to exit");

    // Well under the 10 s deferral grace, with room for a loaded host.
    expect(Date.now() - sentAt).toBeLessThan(5_000);
    expect(code === 143 || signal === "SIGTERM").toBe(true);
    expect(run.stderr()).not.toContain("during token refresh");
    expect(fake.refreshCount()).toBe(0);
  }, 120_000);
});
