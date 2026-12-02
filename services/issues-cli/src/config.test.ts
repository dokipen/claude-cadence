import { describe, it, expect, beforeAll, afterAll, vi } from "vitest";
import { mkdtempSync, rmSync, readdirSync, statSync, writeFileSync, utimesSync, existsSync } from "node:fs";
import { join } from "node:path";
import { tmpdir } from "node:os";

// config.ts resolves ~/.issues-cli at import time, so point HOME at a temp dir first.
const home = mkdtempSync(join(tmpdir(), "issues-cli-config-test-"));
const configDir = join(home, ".issues-cli");
const savedHome = process.env.HOME;
process.env.HOME = home;
delete process.env.ISSUES_AUTH_TOKEN;
delete process.env.ISSUES_REFRESH_TOKEN;

vi.resetModules();
const config = await import("./config.js");

afterAll(() => {
  process.env.HOME = savedHome;
  rmSync(home, { recursive: true, force: true });
});

describe("setAuthTokens (#766)", () => {
  beforeAll(() => {
    rmSync(configDir, { recursive: true, force: true });
  });

  it("writes auth.json with mode 0600 and leaves no temp files", () => {
    config.setAuthTokens("access-1", "refresh-1");
    config.setAuthTokens("access-2", "refresh-2");

    expect(config.getAuthToken()).toBe("access-2");
    expect(config.getRefreshToken()).toBe("refresh-2");
    expect(statSync(join(configDir, "auth.json")).mode & 0o777).toBe(0o600);
    expect(readdirSync(configDir).filter((f) => f.endsWith(".tmp"))).toEqual([]);
  });
});

describe("withAuthLock (#766)", () => {
  it("runs callers one at a time", async () => {
    let inside = 0;
    let maxInside = 0;
    const order: number[] = [];
    const work = (id: number) =>
      config.withAuthLock(async () => {
        inside++;
        maxInside = Math.max(maxInside, inside);
        await new Promise((r) => setTimeout(r, 20));
        order.push(id);
        inside--;
        return id;
      });

    const results = await Promise.all([work(1), work(2), work(3)]);
    expect(results).toEqual([1, 2, 3]);
    expect(maxInside).toBe(1);
    expect(order).toHaveLength(3);
    expect(existsSync(join(configDir, "auth.lock"))).toBe(false);
  });

  it("releases the lock when the callback throws", async () => {
    await expect(config.withAuthLock(async () => { throw new Error("boom"); })).rejects.toThrow("boom");
    expect(existsSync(join(configDir, "auth.lock"))).toBe(false);
  });

  it("takes over a stale lock left by a crashed process", async () => {
    const lock = join(configDir, "auth.lock");
    writeFileSync(lock, "99999\n");
    const old = (Date.now() - config.AUTH_LOCK_STALE_MS - 5_000) / 1000;
    utimesSync(lock, old, old);

    const started = Date.now();
    await expect(config.withAuthLock(async () => "ran")).resolves.toBe("ran");
    expect(Date.now() - started).toBeLessThan(config.AUTH_LOCK_WAIT_MS);
    expect(existsSync(lock)).toBe(false);
  });
});
