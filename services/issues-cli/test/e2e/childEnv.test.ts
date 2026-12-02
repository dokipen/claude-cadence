import { describe, it, expect } from "vitest";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { buildChildEnv } from "./childEnv.js";

describe("buildChildEnv", () => {
  const parent: NodeJS.ProcessEnv = {
    PATH: "/usr/bin",
    TMPDIR: "/tmp/x",
    LANG: "en_US.UTF-8",
    LC_ALL: "C",
    CI: "true",
    NODE_OPTIONS: "--max-old-space-size=4096",
    NODE_EXTRA_CA_CERTS: "/etc/ca.pem",
    npm_config_cache: "/cache/npm",
    PRISMA_QUERY_ENGINE_LIBRARY: "/engines/q.node",
    // Secrets that must never reach a child.
    GH_TOKEN: "sentinel",
    GITHUB_TOKEN: "sentinel",
    AWS_SECRET_ACCESS_KEY: "sentinel",
    ANTHROPIC_API_KEY: "sentinel",
    ISSUES_AUTH_TOKEN: "sentinel",
    ISSUES_REFRESH_TOKEN: "sentinel",
    NODE_AUTH_TOKEN: "sentinel",
    npm_config__authToken: "sentinel",
    "npm_config_//registry.npmjs.org/:_authToken": "sentinel",
    PRISMA_ACCELERATE_API_KEY: "sentinel",
    // Not secret, but not needed either.
    HOME: "/Users/real",
    SHELL: "/bin/zsh",
  };

  it("passes allowlisted variables through", () => {
    const env = buildChildEnv({}, parent);
    expect(env).toEqual({
      PATH: "/usr/bin",
      TMPDIR: "/tmp/x",
      LANG: "en_US.UTF-8",
      LC_ALL: "C",
      CI: "true",
      NODE_OPTIONS: "--max-old-space-size=4096",
      NODE_EXTRA_CA_CERTS: "/etc/ca.pem",
      npm_config_cache: "/cache/npm",
      PRISMA_QUERY_ENGINE_LIBRARY: "/engines/q.node",
    });
  });

  it("drops secrets and everything not on the allowlist", () => {
    const env = buildChildEnv({}, parent);
    expect(Object.values(env)).not.toContain("sentinel");
    expect(env.HOME).toBeUndefined();
    expect(env.SHELL).toBeUndefined();
  });

  it("drops a GH_TOKEN set in the real process.env (default parent)", () => {
    const saved = process.env.GH_TOKEN;
    process.env.GH_TOKEN = "sentinel";
    try {
      expect(buildChildEnv().GH_TOKEN).toBeUndefined();
    } finally {
      if (saved === undefined) delete process.env.GH_TOKEN;
      else process.env.GH_TOKEN = saved;
    }
  });

  it("layers explicit test variables on top, including ISSUES_AUTH_TOKEN", () => {
    const env = buildChildEnv({ HOME: "/tmp/home", ISSUES_AUTH_TOKEN: "test-jwt", PATH: "/override" }, parent);
    expect(env.HOME).toBe("/tmp/home");
    expect(env.ISSUES_AUTH_TOKEN).toBe("test-jwt");
    expect(env.PATH).toBe("/override");
    expect(env.GH_TOKEN).toBeUndefined();
  });

  it("matches exact names case-insensitively (Windows Path, SystemRoot)", () => {
    const env = buildChildEnv({}, { Path: "C:\\bin", SYSTEMROOT: "C:\\Windows", ComSpec: "cmd.exe" });
    expect(env).toEqual({ Path: "C:\\bin", SYSTEMROOT: "C:\\Windows", ComSpec: "cmd.exe" });
  });

  it("is used by every child spawn: no file spreads process.env into a child env", () => {
    for (const file of ["helpers.ts", "globalSetup.ts"]) {
      const source = readFileSync(join(__dirname, file), "utf8");
      expect(source, file).not.toMatch(/\.\.\.\s*process\.env/);
      expect(source, file).toContain("buildChildEnv(");
    }
  });
});
