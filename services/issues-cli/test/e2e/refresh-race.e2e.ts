import { describe, it, expect, beforeAll, afterAll } from "vitest";
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { join } from "node:path";
import { runCli, setupTestSuite, type TestSuite } from "./helpers.js";

/**
 * A proxy that holds requests until `size` are waiting (or `maxWaitMs` passes)
 * and then forwards them together. Processes start seconds apart, but a refresh
 * against a local server takes milliseconds, so without this barrier they would
 * almost never collide. Against the real remote API, network round trips make
 * the window wide enough to hit regularly.
 */
function startBarrierProxy(target: string, size: number, maxWaitMs: number): Promise<{ url: string; server: Server }> {
  let batch: Array<() => void> = [];
  let timer: NodeJS.Timeout | undefined;
  const release = () => {
    clearTimeout(timer);
    timer = undefined;
    const go = batch;
    batch = [];
    for (const fn of go) fn();
  };

  const server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      batch.push(async () => {
        try {
          const upstream = await fetch(new URL(target).origin + (req.url ?? "/"), {
            method: req.method,
            headers: { "content-type": req.headers["content-type"] ?? "application/json", ...(req.headers.authorization ? { authorization: req.headers.authorization } : {}) },
            body: req.method === "GET" ? undefined : Buffer.concat(chunks),
          });
          res.writeHead(upstream.status, { "content-type": upstream.headers.get("content-type") ?? "application/json" });
          res.end(Buffer.from(await upstream.arrayBuffer()));
        } catch (err) {
          res.writeHead(502);
          res.end(String(err));
        }
      });
      if (batch.length >= size) release();
      else if (!timer) timer = setTimeout(release, maxWaitMs);
    });
  });

  return new Promise((resolve) => {
    server.listen(0, "127.0.0.1", () => {
      const { port } = server.address() as AddressInfo;
      resolve({ url: `http://127.0.0.1:${port}${new URL(target).pathname.replace(/\/$/, "")}`, server });
    });
  });
}

/**
 * #766: watchers, interactive shells and agent sessions all run `issues` against
 * the same ~/.issues-cli/auth.json. Refresh tokens are single-use, so when the
 * access token expires and several processes refresh at once, every loser used
 * to fail with "Your session has expired". This runs that race with real
 * processes against a real server.
 */
describe("concurrent token refresh across CLI processes (#766)", () => {
  let suite: TestSuite;
  let proxy: { url: string; server: Server };
  const PROCESSES = 6;

  beforeAll(async () => {
    suite = await setupTestSuite();
    // Hold requests until all processes have sent one, or 5 s (well under the
    // CLI's 15 s auth-lock wait, so a lock holder's held request still lands).
    proxy = await startBarrierProxy(suite.url, PROCESSES, 5_000);
  });

  afterAll(() => {
    proxy?.server.close();
    suite?.cleanup();
  });

  it("every process succeeds when they all hit an expired access token at once", async () => {
    const configDir = join(suite.home, ".issues-cli");
    mkdirSync(configDir, { recursive: true, mode: 0o700 });
    // An access token the server rejects (as an expired one is) plus a valid refresh token.
    writeFileSync(
      join(configDir, "auth.json"),
      JSON.stringify({ token: "expired-access-token", refreshToken: suite.refreshToken }),
      { mode: 0o600 },
    );

    // No authToken option: the CLI must read auth.json, not ISSUES_AUTH_TOKEN.
    const results = await Promise.all(
      Array.from({ length: PROCESSES }, () =>
        runCli(proxy.url, ["auth", "whoami", "--json"], { home: suite.home }),
      ),
    );

    for (const r of results) {
      expect(r.stderr).not.toContain("session has expired");
      expect(r.exitCode).toBe(0);
      expect(JSON.parse(r.stdout).login).toBe("testuser");
    }

    const stored = JSON.parse(readFileSync(join(configDir, "auth.json"), "utf-8"));
    expect(stored.token).not.toBe("expired-access-token");
    expect(stored.refreshToken).not.toBe(suite.refreshToken);
    expect(existsSync(join(configDir, "auth.lock"))).toBe(false);
  }, 120_000);
});
