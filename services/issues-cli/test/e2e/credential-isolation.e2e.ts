import { describe, it, expect, beforeAll, afterAll } from "vitest";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { setupTestSuite, type TestSuite } from "./helpers.js";

// The developer's real CLI config dir. Tests only read it, never write it.
const REAL_CONFIG_DIR = join(homedir(), ".issues-cli");

/**
 * One sha256 digest over a directory's sorted entry names, sizes and file
 * contents, or "absent" if it doesn't exist. No mtimes (they flake) and no
 * per-file hashes, so assertion output reveals nothing about the contents.
 */
function fingerprint(dir: string): string {
  if (!existsSync(dir)) return "absent";
  const hash = createHash("sha256");
  for (const name of readdirSync(dir).sort()) {
    const path = join(dir, name);
    const stat = statSync(path);
    hash.update(`${name}\0${stat.size}\0`);
    hash.update(stat.isFile() ? readFileSync(path) : "dir");
    hash.update("\0");
  }
  return hash.digest("hex");
}

describe("credential isolation", () => {
  let suite: TestSuite;
  let before: string;

  beforeAll(async () => {
    before = fingerprint(REAL_CONFIG_DIR);
    suite = await setupTestSuite();
  });

  afterAll(() => {
    suite?.cleanup();
  });

  it("reads credentials from the temp HOME", async () => {
    // Same layout and format as src/config.ts: homedir()/.issues-cli/auth.json.
    const tempConfigDir = join(suite.home, ".issues-cli");
    mkdirSync(tempConfigDir, { recursive: true });
    const tempAuth = join(tempConfigDir, "auth.json");
    writeFileSync(tempAuth, JSON.stringify({ token: suite.authToken, refreshToken: "unused" }));
    try {
      // No ISSUES_AUTH_TOKEN is passed, so the only way to authenticate is the temp file.
      const result = await suite.unauthenticatedCli("auth", "whoami");
      expect(result.exitCode).toBe(0);
      expect(result.stdout).toContain("testuser");
    } finally {
      rmSync(tempAuth, { force: true });
    }
    expect(fingerprint(REAL_CONFIG_DIR)).toBe(before);
  });

  it("auth logout clears the temp HOME's credentials, not the real ones", async () => {
    const tempConfigDir = join(suite.home, ".issues-cli");
    mkdirSync(tempConfigDir, { recursive: true });
    const tempAuth = join(tempConfigDir, "auth.json");
    writeFileSync(tempAuth, JSON.stringify({ token: "fake", refreshToken: "fake" }));

    const result = await suite.cli("auth", "logout");
    expect(result.exitCode).toBe(0);
    expect(existsSync(tempAuth)).toBe(false);
    expect(fingerprint(REAL_CONFIG_DIR)).toBe(before);
  });
});
