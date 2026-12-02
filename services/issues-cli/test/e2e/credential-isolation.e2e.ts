import { describe, it, expect, beforeAll, afterAll } from "vitest";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, readdirSync, readFileSync, statSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { setupTestSuite, type TestSuite } from "./helpers.js";

// The developer's real CLI config dir. Tests only read it, never write it.
const REAL_CONFIG_DIR = join(homedir(), ".issues-cli");

/** Fingerprint of a directory (names, sizes, mtimes, content hashes) without exposing contents. */
function fingerprint(dir: string): string {
  if (!existsSync(dir)) return "absent";
  return readdirSync(dir)
    .sort()
    .map((name) => {
      const path = join(dir, name);
      const stat = statSync(path);
      const hash = stat.isFile() ? createHash("sha256").update(readFileSync(path)).digest("hex") : "dir";
      return `${name}:${stat.size}:${stat.mtimeMs}:${hash}`;
    })
    .join("\n");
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

  it("runs the CLI with a temp HOME, not the real one", () => {
    expect(suite.home).not.toBe(homedir());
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

  it("leaves the real ~/.issues-cli untouched by login attempts and unauthenticated calls", async () => {
    await suite.cliWithStdin("fake-token", "auth", "login", "--pat", "-");
    await suite.unauthenticatedCli("auth", "whoami");
    expect(fingerprint(REAL_CONFIG_DIR)).toBe(before);
  });
});
