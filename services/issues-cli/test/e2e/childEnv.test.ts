import { describe, it, expect, afterEach, vi } from "vitest";
import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { buildChildEnv } from "./childEnv.js";
import { isolatedEnv } from "./helpers.js";

describe("buildChildEnv", () => {
  const parent: NodeJS.ProcessEnv = {
    PATH: "/usr/bin",
    TMPDIR: "/tmp/x",
    LANG: "en_US.UTF-8",
    LC_ALL: "C",
    TZ: "UTC",
    CI: "true",
    NODE_ENV: "test",
    NODE_OPTIONS: "--max-old-space-size=4096",
    NODE_EXTRA_CA_CERTS: "/etc/ca.pem",
    NODE_PATH: "/lib/node",
    npm_config_cache: "/cache/npm",
    PRISMA_QUERY_ENGINE_LIBRARY: "/engines/q.node",
    // Secrets, or values that can embed one: none may reach a child.
    GH_TOKEN: "sentinel",
    GITHUB_TOKEN: "sentinel",
    AWS_SECRET_ACCESS_KEY: "sentinel",
    ANTHROPIC_API_KEY: "sentinel",
    ISSUES_AUTH_TOKEN: "sentinel",
    ISSUES_REFRESH_TOKEN: "sentinel",
    NODE_AUTH_TOKEN: "sentinel",
    npm_config__authToken: "sentinel",
    "npm_config_//registry.npmjs.org/:_authToken": "sentinel",
    npm_config_userconfig: "sentinel",
    npm_config_registry: "sentinel",
    npm_config_proxy: "sentinel",
    HTTPS_PROXY: "sentinel",
    PRISMA_ACCELERATE_API_KEY: "sentinel",
    PRISMA_ENGINES_MIRROR_URL: "sentinel",
    // Not secret, but not needed either.
    NODE_TLS_REJECT_UNAUTHORIZED: "0",
    HOME: "/Users/real",
    SHELL: "/bin/zsh",
  };

  it("passes exactly the allowlisted variables through", () => {
    expect(buildChildEnv({}, parent)).toEqual({
      PATH: "/usr/bin",
      TMPDIR: "/tmp/x",
      LANG: "en_US.UTF-8",
      LC_ALL: "C",
      TZ: "UTC",
      CI: "true",
      NODE_ENV: "test",
      NODE_OPTIONS: "--max-old-space-size=4096",
      NODE_EXTRA_CA_CERTS: "/etc/ca.pem",
      NODE_PATH: "/lib/node",
      npm_config_cache: "/cache/npm",
      PRISMA_QUERY_ENGINE_LIBRARY: "/engines/q.node",
    });
  });

  it("drops secrets, credential-carrying URLs/proxies and everything not on the allowlist", () => {
    const env = buildChildEnv({}, parent);
    expect(Object.values(env)).not.toContain("sentinel");
    expect(env.HOME).toBeUndefined();
    expect(env.SHELL).toBeUndefined();
    expect(env.NODE_TLS_REJECT_UNAUTHORIZED).toBeUndefined();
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

  it("an explicit key replaces a parent key that differs only in case", () => {
    expect(buildChildEnv({ PATH: "/override" }, { Path: "C:\\bin" })).toEqual({ PATH: "/override" });
  });
});

describe("isolatedEnv (the env every e2e child gets)", () => {
  afterEach(() => {
    vi.unstubAllEnvs();
  });

  it("keeps parent secrets and ambient issues tokens out, and points HOME at the temp dir", () => {
    vi.stubEnv("GH_TOKEN", "sentinel");
    vi.stubEnv("ISSUES_AUTH_TOKEN", "sentinel");
    vi.stubEnv("ISSUES_REFRESH_TOKEN", "sentinel");
    const env = isolatedEnv("/tmp/e2e-home", {});
    expect(Object.values(env)).not.toContain("sentinel");
    expect(env.HOME).toBe("/tmp/e2e-home");
    expect(env.USERPROFILE).toBe("/tmp/e2e-home");
  });
});

describe("e2e harness sources", () => {
  const dir = __dirname;
  const sources = readdirSync(dir)
    .filter((name) => name.endsWith(".ts") && !name.startsWith("childEnv."))
    .map((name) => ({
      name,
      // Strip comments so documentation that mentions process.env doesn't count.
      code: readFileSync(join(dir, name), "utf8")
        .replace(/\/\*[\s\S]*?\*\//g, "")
        .replace(/(^|[^:])\/\/.*$/gm, "$1"),
    }));

  /**
   * Argument text of every child_process call, found by balancing parentheses.
   * A lexical scan, not a parser: it ignores string/regex literals and aliased
   * calls (e.g. promisify(exec)). Mis-parses fail the test loudly, never silently.
   */
  function childProcessCalls(code: string): string[] {
    const calls: string[] = [];
    for (const match of code.matchAll(/\b(?:execSync|execFileSync|spawnSync|spawn|exec|execFile|fork)\(/g)) {
      let depth = 1;
      let i = match.index! + match[0].length;
      for (; i < code.length && depth > 0; i++) {
        if (code[i] === "(") depth++;
        else if (code[i] === ")") depth--;
      }
      calls.push(code.slice(match.index!, i));
    }
    return calls;
  }

  it("found the harness files and their child process calls", () => {
    expect(sources.map((s) => s.name)).toEqual(expect.arrayContaining(["helpers.ts", "globalSetup.ts"]));
    const calls = (name: string) => childProcessCalls(sources.find((s) => s.name === name)!.code);
    // prisma db execute, server spawn, CLI spawn / migrate deploy, db seed, leaked-server ps /
    // git init + remote add.
    expect(calls("helpers.ts")).toHaveLength(3);
    expect(calls("globalSetup.ts")).toHaveLength(3);
    expect(calls("project-inference.e2e.ts")).toHaveLength(2);
    expect(childProcessCalls("execSync('git init', { cwd })")).toEqual(["execSync('git init', { cwd })"]);
  });

  it.each(sources.map((s) => [s.name, s.code]))("%s does not read process.env (use buildChildEnv)", (_name, code) => {
    expect(code).not.toMatch(/process\.env/);
  });

  it.each(sources.map((s) => [s.name, s.code]))("%s passes an explicit env to every child process", (_name, code) => {
    for (const call of childProcessCalls(code)) {
      // An `env` option key or shorthand, e.g. `{ env: x }` or `{ cwd, env, stdio }`.
      expect(call).toMatch(/\benv\s*[:,}]/);
    }
  });
});
