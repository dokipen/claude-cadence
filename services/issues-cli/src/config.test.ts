import { describe, it, expect, beforeAll, afterAll, vi } from "vitest";
import {
  mkdtempSync,
  rmSync,
  readdirSync,
  readFileSync,
  statSync,
  writeFileSync,
  utimesSync,
  existsSync,
  chmodSync,
} from "node:fs";
import { join } from "node:path";
import { tmpdir } from "node:os";

// config.ts resolves ~/.issues-cli at import time, so point HOME at a temp dir first.
// Safe only because vitest.config.ts runs each test file in its own forked
// process (pool "forks", isolate on); with threads or isolate: false this
// HOME change would leak into other files.
const home = mkdtempSync(join(tmpdir(), "issues-cli-config-test-"));
const configDir = join(home, ".issues-cli");
const savedHome = process.env.HOME;
process.env.HOME = home;
delete process.env.ISSUES_AUTH_TOKEN;
delete process.env.ISSUES_REFRESH_TOKEN;

const config = await import("./config.js");

afterAll(() => {
  if (savedHome === undefined) delete process.env.HOME;
  else process.env.HOME = savedHome;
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

  it("tightens a pre-existing looser config dir to 0700", () => {
    chmodSync(configDir, 0o755);
    config.setAuthTokens("access-3", "refresh-3");
    expect(statSync(configDir).mode & 0o777).toBe(0o700);
  });

  // #812: a writer killed between write and rename leaves its temp file behind.
  it("removes stale temp files a killed writer left, but not fresh ones or other files", () => {
    const old = (Date.now() - config.STALE_AUTH_TMP_MS - 5_000) / 1000;
    const stale = join(configDir, "auth.json.4242.deadbeef.tmp");
    const fresh = join(configDir, "auth.json.4243.cafef00d.tmp"); // another process mid-write
    const unrelated = join(configDir, "auth.json.backup.tmp");
    for (const f of [stale, fresh, unrelated]) writeFileSync(f, "{}", { mode: 0o600 });
    utimesSync(stale, old, old);
    utimesSync(unrelated, old, old);

    config.setAuthTokens("access-4", "refresh-4");

    expect(existsSync(stale)).toBe(false);
    expect(existsSync(fresh)).toBe(true);
    expect(existsSync(unrelated)).toBe(true);
    expect(config.getAuthToken()).toBe("access-4");
    rmSync(fresh);
    rmSync(unrelated);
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

  it("waits for a live lock held by another process", async () => {
    const lock = join(configDir, "auth.lock");
    writeFileSync(lock, "other-process\n");
    setTimeout(() => rmSync(lock, { force: true }), 300);

    const started = Date.now();
    await expect(config.withAuthLock(async () => "after-wait")).resolves.toBe("after-wait");
    expect(Date.now() - started).toBeGreaterThanOrEqual(250);
    expect(existsSync(lock)).toBe(false);
  });

  it("does not remove a lock another process took over while it was held", async () => {
    const lock = join(configDir, "auth.lock");
    await config.withAuthLock(async () => {
      // Simulate a takeover: another process now owns the lock.
      rmSync(lock);
      writeFileSync(lock, "new-owner\n");
    });
    expect(readFileSync(lock, "utf-8")).toBe("new-owner\n");
    rmSync(lock);
  });

  it("does not take over a live lock", async () => {
    const lock = join(configDir, "auth.lock");
    writeFileSync(lock, "live-owner\n");
    vi.useFakeTimers({ toFake: ["setTimeout"] });
    try {
      const p = config.withAuthLock(async () => "ran");
      // Let a few poll cycles run while the lock is fresh.
      await vi.advanceTimersByTimeAsync(500);
      expect(readFileSync(lock, "utf-8")).toBe("live-owner\n");
      rmSync(lock);
      await vi.advanceTimersByTimeAsync(100);
      await expect(p).resolves.toBe("ran");
    } finally {
      vi.useRealTimers();
    }
  });

  it("runs unlocked after AUTH_LOCK_WAIT_MS rather than hanging, and leaves the other owner's lock", async () => {
    const lock = join(configDir, "auth.lock");
    writeFileSync(lock, "slow-owner\n");
    vi.useFakeTimers({ toFake: ["setTimeout", "Date"] });
    try {
      const p = config.withAuthLock(async () => "ran-unlocked");
      // Past the wait deadline but short of the 30 s stale threshold.
      await vi.advanceTimersByTimeAsync(config.AUTH_LOCK_WAIT_MS + 200);
      await expect(p).resolves.toBe("ran-unlocked");
      expect(readFileSync(lock, "utf-8")).toBe("slow-owner\n");
    } finally {
      vi.useRealTimers();
      rmSync(lock, { force: true });
    }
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
    expect(readdirSync(configDir).filter((f) => f.endsWith(".stale"))).toEqual([]);
  });
});
