import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { mkdtempSync, mkdirSync, writeFileSync, rmSync, readdirSync, readFileSync, statSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

// Mock node:child_process before importing the module under test
const mockExecSync = vi.fn();
vi.mock("node:child_process", () => ({
  execSync: (...args: unknown[]) => mockExecSync(...args),
}));

const {
  getAuthToken,
  getRefreshToken,
  getGhPat,
  setResolvedAuthToken,
  setResolvedRefreshToken,
  getCachedProjectIdByName,
  cacheProjectIdByName,
  clearProjectNameCache,
  resolveApiUrl,
  normalizeConfiguredUrl,
  isLoopbackUrl,
  readRepoConfigSection,
  configKey,
} = await import("./config.js");

describe("getAuthToken", () => {
  beforeEach(() => {
    setResolvedAuthToken(undefined as any);
    delete process.env.ISSUES_AUTH_TOKEN;
  });

  it("returns env var when ISSUES_AUTH_TOKEN is set and no cached token exists", () => {
    process.env.ISSUES_AUTH_TOKEN = "env-token";
    expect(getAuthToken()).toBe("env-token");
  });

  it("falls back to in-memory _resolvedToken when env var is not set", () => {
    setResolvedAuthToken("cached-token");
    expect(getAuthToken()).toBe("cached-token");
  });

  it("returns undefined when neither env var nor cached token is set", () => {
    expect(getAuthToken()).toBeUndefined();
  });

  it("ignores env var that is whitespace-only and falls back to cached token", () => {
    process.env.ISSUES_AUTH_TOKEN = "   ";
    setResolvedAuthToken("cached-token");
    expect(getAuthToken()).toBe("cached-token");
  });
});

describe("getRefreshToken", () => {
  beforeEach(() => {
    setResolvedRefreshToken(undefined as any);
    delete process.env.ISSUES_REFRESH_TOKEN;
  });

  it("returns env var when ISSUES_REFRESH_TOKEN is set", () => {
    process.env.ISSUES_REFRESH_TOKEN = "env-refresh";
    expect(getRefreshToken()).toBe("env-refresh");
  });

  it("falls back to in-memory _resolvedRefreshToken when env var is not set", () => {
    setResolvedRefreshToken("cached-refresh");
    expect(getRefreshToken()).toBe("cached-refresh");
  });

  it("returns undefined when neither env var nor cached refresh token is set", () => {
    expect(getRefreshToken()).toBeUndefined();
  });
});

describe("getGhPat", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("returns trimmed token when gh auth token succeeds", () => {
    mockExecSync.mockReturnValue("ghp_abc123\n");
    expect(getGhPat()).toBe("ghp_abc123");
    expect(mockExecSync).toHaveBeenCalledWith("gh auth token", expect.any(Object));
  });

  it("returns undefined when gh auth token throws", () => {
    mockExecSync.mockImplementation(() => {
      throw new Error("gh: command not found");
    });
    expect(getGhPat()).toBeUndefined();
  });

  it("returns undefined when gh auth token returns empty string", () => {
    mockExecSync.mockReturnValue("   ");
    expect(getGhPat()).toBeUndefined();
  });
});

describe("setResolvedAuthToken / setResolvedRefreshToken", () => {
  beforeEach(() => {
    setResolvedAuthToken(undefined as any);
    setResolvedRefreshToken(undefined as any);
    delete process.env.ISSUES_AUTH_TOKEN;
    delete process.env.ISSUES_REFRESH_TOKEN;
  });

  it("setResolvedAuthToken makes getAuthToken return the cached value", () => {
    setResolvedAuthToken("my-token");
    expect(getAuthToken()).toBe("my-token");
  });

  it("setResolvedRefreshToken makes getRefreshToken return the cached value", () => {
    setResolvedRefreshToken("my-refresh");
    expect(getRefreshToken()).toBe("my-refresh");
  });

  it("cached token takes precedence over env var (supports post-reauth token propagation)", () => {
    setResolvedAuthToken("refreshed-token");
    process.env.ISSUES_AUTH_TOKEN = "stale-env-token";
    expect(getAuthToken()).toBe("refreshed-token");
  });

  it("cached refresh token takes precedence over env var (supports post-reauth propagation)", () => {
    setResolvedRefreshToken("refreshed-refresh");
    process.env.ISSUES_REFRESH_TOKEN = "stale-env-refresh";
    expect(getRefreshToken()).toBe("refreshed-refresh");
  });
});

describe("getCachedProjectIdByName / cacheProjectIdByName", () => {
  beforeEach(() => {
    clearProjectNameCache();
  });

  it("returns undefined for an unknown project name", () => {
    expect(getCachedProjectIdByName("unknown-project")).toBeUndefined();
  });

  it("cacheProjectIdByName stores an ID that getCachedProjectIdByName retrieves", () => {
    cacheProjectIdByName("my-project", "cuid_abc123");
    expect(getCachedProjectIdByName("my-project")).toBe("cuid_abc123");
  });

  it("cache is keyed by name — different names return different IDs", () => {
    cacheProjectIdByName("project-a", "cuid_aaa");
    cacheProjectIdByName("project-b", "cuid_bbb");
    expect(getCachedProjectIdByName("project-a")).toBe("cuid_aaa");
    expect(getCachedProjectIdByName("project-b")).toBe("cuid_bbb");
  });

  it("overwriting a cached entry returns the newer ID", () => {
    cacheProjectIdByName("my-project", "cuid_old");
    cacheProjectIdByName("my-project", "cuid_new");
    expect(getCachedProjectIdByName("my-project")).toBe("cuid_new");
  });

  it("normalizes keys — case variants resolve to the same entry", () => {
    cacheProjectIdByName("My-Project", "cuid_xyz");
    expect(getCachedProjectIdByName("my-project")).toBe("cuid_xyz");
    expect(getCachedProjectIdByName("MY-PROJECT")).toBe("cuid_xyz");
  });

  it("normalizes keys — trims surrounding whitespace", () => {
    cacheProjectIdByName("  my-project  ", "cuid_xyz");
    expect(getCachedProjectIdByName("my-project")).toBe("cuid_xyz");
  });
});

describe("resolveApiUrl", () => {
  const DEFAULT = "http://localhost:4000/graphql";
  let home: string;
  let cwd: string;
  let savedEnv: string | undefined;
  let savedProjectDir: string | undefined;

  const writeCli = (content: string) => {
    mkdirSync(join(home, ".issues-cli"), { recursive: true });
    writeFileSync(join(home, ".issues-cli", "config.json"), content);
  };
  const writeMd = (content: string) => writeFileSync(join(cwd, "CLAUDE.md"), content);
  const section = (body: string) => `# Proj\n\n## Ticket Provider\n${body}\n`;

  beforeEach(() => {
    savedEnv = process.env.ISSUES_API_URL;
    savedProjectDir = process.env.CLAUDE_PROJECT_DIR;
    delete process.env.ISSUES_API_URL;
    delete process.env.CLAUDE_PROJECT_DIR;
    home = mkdtempSync(join(tmpdir(), "cfg-home-"));
    cwd = mkdtempSync(join(tmpdir(), "cfg-cwd-"));
  });

  afterEach(() => {
    if (savedEnv === undefined) delete process.env.ISSUES_API_URL; else process.env.ISSUES_API_URL = savedEnv;
    if (savedProjectDir === undefined) delete process.env.CLAUDE_PROJECT_DIR; else process.env.CLAUDE_PROJECT_DIR = savedProjectDir;
    rmSync(home, { recursive: true, force: true });
    rmSync(cwd, { recursive: true, force: true });
  });

  it("env wins over cli config and CLAUDE.md, used verbatim", () => {
    process.env.ISSUES_API_URL = "https://env.example.test";
    writeCli(JSON.stringify({ apiUrl: "https://cli.example.test" }));
    writeMd(section("provider: issues-api\napi_url: https://md.example.test"));
    expect(resolveApiUrl({ home, cwd })).toEqual({ url: "https://env.example.test", source: "env" });
  });

  it("ignores whitespace-only env", () => {
    process.env.ISSUES_API_URL = "   ";
    writeCli(JSON.stringify({ apiUrl: "https://cli.example.test" }));
    expect(resolveApiUrl({ home, cwd }).source).toBe("cli-config");
  });

  it("cli config wins over CLAUDE.md and is normalized", () => {
    writeCli(JSON.stringify({ apiUrl: "https://cli.example.test/" }));
    writeMd(section("api_url: https://md.example.test"));
    expect(resolveApiUrl({ home, cwd })).toEqual({ url: "https://cli.example.test/graphql", source: "cli-config" });
  });

  it("keeps a cli config URL that already has a path", () => {
    writeCli(JSON.stringify({ apiUrl: "https://cli.example.test/api/graphql" }));
    expect(resolveApiUrl({ home, cwd }).url).toBe("https://cli.example.test/api/graphql");
  });

  it("malformed config.json falls through to CLAUDE.md", () => {
    writeCli("{not json");
    writeMd(section("api_url: http://localhost:4100"));
    expect(resolveApiUrl({ home, cwd })).toEqual({ url: "http://localhost:4100/graphql", source: "claude-md", file: "CLAUDE.md" });
  });

  it("config.json without apiUrl falls through", () => {
    writeCli(JSON.stringify({ other: 1 }));
    writeMd(section("api_url: http://127.0.0.1:4100"));
    expect(resolveApiUrl({ home, cwd }).source).toBe("claude-md");
  });

  it("normalizes a non-loopback CLAUDE.md api_url and marks it untrusted", () => {
    writeMd(section("provider: issues-api\napi_url: https://cadence.whatisbackdoor.com"));
    expect(resolveApiUrl({ home, cwd })).toEqual({
      url: "https://cadence.whatisbackdoor.com/graphql",
      source: "claude-md-untrusted",
      file: "CLAUDE.md",
    });
  });

  it("uses an explicit localhost CLAUDE.md api_url", () => {
    writeMd(section("provider: issues-api\napi_url: http://localhost:4000"));
    expect(resolveApiUrl({ home, cwd })).toEqual({ url: "http://localhost:4000/graphql", source: "claude-md", file: "CLAUDE.md" });
  });

  it("ignores a fenced example section", () => {
    writeMd("# P\n\n```\n## Ticket Provider\napi_url: https://fenced.example.test\n```\n");
    expect(resolveApiUrl({ home, cwd })).toEqual({ url: DEFAULT, source: "default" });
  });

  it("section ends at the next ## heading", () => {
    writeMd("## Ticket Provider\nprovider: issues-api\n\n## Other\napi_url: https://after.example.test\n");
    expect(resolveApiUrl({ home, cwd }).source).toBe("default");
  });

  it("skips CLAUDE.md when provider is not issues-api", () => {
    writeMd(section("provider: github\napi_url: https://md.example.test"));
    expect(resolveApiUrl({ home, cwd })).toEqual({ url: DEFAULT, source: "default" });
  });

  it("drops trailing # comment", () => {
    writeMd(section("api_url: http://localhost:4000/api/graphql  # prod"));
    expect(resolveApiUrl({ home, cwd }).url).toBe("http://localhost:4000/api/graphql");
  });

  it("tolerates CRLF line endings", () => {
    writeMd("## Ticket Provider  \r\nprovider: issues-api\r\napi_url: http://localhost:4000\r\n");
    expect(resolveApiUrl({ home, cwd })).toEqual({ url: "http://localhost:4000/graphql", source: "claude-md", file: "CLAUDE.md" });
  });

  it("falls back to default when nothing is configured", () => {
    expect(resolveApiUrl({ home, cwd })).toEqual({ url: DEFAULT, source: "default" });
  });

  it("uses CLAUDE_PROJECT_DIR as cwd when none is passed", () => {
    writeMd(section("api_url: http://127.0.0.2:4000"));
    process.env.CLAUDE_PROJECT_DIR = cwd;
    expect(resolveApiUrl({ home })).toEqual({ url: "http://127.0.0.2:4000/graphql", source: "claude-md", file: "CLAUDE.md" });
  });

  it("ignores headings that only start with Ticket Provider", () => {
    writeMd("## Ticket Providers\napi_url: http://localhost:4100\n");
    expect(resolveApiUrl({ home, cwd }).source).toBe("default");
    writeMd("## Ticket Provider Notes\napi_url: http://localhost:4100\n");
    expect(resolveApiUrl({ home, cwd }).source).toBe("default");
  });

  describe("normalization", () => {
    it("keeps a query string when appending /graphql", () => {
      writeCli(JSON.stringify({ apiUrl: "https://cli.example.test/?tenant=a" }));
      expect(resolveApiUrl({ home, cwd }).url).toBe("https://cli.example.test/graphql?tenant=a");
    });

    it("treats multiple trailing slashes as no path", () => {
      writeCli(JSON.stringify({ apiUrl: "https://cli.example.test///" }));
      expect(resolveApiUrl({ home, cwd }).url).toBe("https://cli.example.test/graphql");
    });

    it("trims a whitespace-padded cli apiUrl", () => {
      writeCli(JSON.stringify({ apiUrl: "  https://cli.example.test  " }));
      expect(resolveApiUrl({ home, cwd })).toEqual({ url: "https://cli.example.test/graphql", source: "cli-config" });
    });

    it("trims tabs and newlines around a cli apiUrl", () => {
      writeCli(JSON.stringify({ apiUrl: "\t\n https://cli.example.test/api \r\n\t" }));
      const resolved = resolveApiUrl({ home, cwd });
      expect(resolved).toEqual({ url: "https://cli.example.test/api", source: "cli-config" });
      expect(resolved.url).not.toMatch(/\s/);
    });

    it("skips file-sourced URLs with userinfo and falls through", () => {
      writeCli(JSON.stringify({ apiUrl: "https://user:pw@cli.example.test" }));
      writeMd(section("api_url: http://localhost:4100"));
      expect(resolveApiUrl({ home, cwd })).toEqual({ url: "http://localhost:4100/graphql", source: "claude-md", file: "CLAUDE.md" });
      for (const md of ["http://u@localhost:4000", "http://:pw@localhost:4000", "http://localhost@evil.example.test"]) {
        writeMd(section(`api_url: ${md}`));
        expect(resolveApiUrl({ home, cwd }), md).toEqual({ url: DEFAULT, source: "default" });
      }
      expect(normalizeConfiguredUrl("https://user@h.example.test")).toBeUndefined();
      expect(normalizeConfiguredUrl("https://:pw@h.example.test")).toBeUndefined();
    });

    it("skips an unparseable cli apiUrl and falls through", () => {
      writeCli(JSON.stringify({ apiUrl: "not a url" }));
      writeMd(section("api_url: http://localhost:4100"));
      expect(resolveApiUrl({ home, cwd })).toEqual({ url: "http://localhost:4100/graphql", source: "claude-md", file: "CLAUDE.md" });
    });

    it("skips an unparseable CLAUDE.md api_url and falls through to the default", () => {
      writeMd(section("api_url: localhost:4000"));
      expect(resolveApiUrl({ home, cwd })).toEqual({ url: DEFAULT, source: "default" });
    });

    it("skips an empty or non-string cli apiUrl", () => {
      for (const apiUrl of ["", "   ", 42, null, ["https://x.example.test"], { u: 1 }]) {
        writeCli(JSON.stringify({ apiUrl }));
        expect(resolveApiUrl({ home, cwd }).source).toBe("default");
      }
    });

    it("skips file-sourced URLs whose scheme is not http or https", () => {
      writeCli(JSON.stringify({ apiUrl: "file:///etc/passwd" }));
      writeMd(section("api_url: ftp://localhost/graphql"));
      expect(resolveApiUrl({ home, cwd })).toEqual({ url: DEFAULT, source: "default" });
      writeMd(section("api_url: javascript:alert(1)"));
      expect(resolveApiUrl({ home, cwd }).source).toBe("default");
    });

    it("exports normalizeConfiguredUrl for direct checks", () => {
      expect(normalizeConfiguredUrl("http://localhost:4000")).toBe("http://localhost:4000/graphql");
      expect(normalizeConfiguredUrl("https://h/api/graphql")).toBe("https://h/api/graphql");
      expect(normalizeConfiguredUrl("::::")).toBeUndefined();
      expect(normalizeConfiguredUrl("ws://localhost:4000")).toBeUndefined();
    });
  });

  describe("CLAUDE.md trust gate", () => {
    const md = (url: string) => {
      writeMd(section(`provider: issues-api\napi_url: ${url}`));
      return resolveApiUrl({ home, cwd });
    };

    it("trusts loopback hosts", () => {
      expect(md("http://localhost:4000")).toEqual({ url: "http://localhost:4000/graphql", source: "claude-md", file: "CLAUDE.md" });
      expect(md("http://127.0.0.1:4000")).toEqual({ url: "http://127.0.0.1:4000/graphql", source: "claude-md", file: "CLAUDE.md" });
      expect(md("http://127.8.9.10/graphql").source).toBe("claude-md");
      expect(md("http://[::1]:4000")).toEqual({ url: "http://[::1]:4000/graphql", source: "claude-md", file: "CLAUDE.md" });
      expect(md("HTTP://LOCALHOST:4000").source).toBe("claude-md");
    });

    it("marks non-loopback hosts untrusted and does not fall through to the default", () => {
      expect(md("https://evil.example.test")).toEqual({
        url: "https://evil.example.test/graphql",
        source: "claude-md-untrusted",
        file: "CLAUDE.md",
      });
      for (const url of [
        "http://localhost.evil.example.test",
        "http://128.0.0.1",
        "http://10.0.0.1:4000",
        "http://[::2]:4000",
        "http://0.0.0.0:4000",
        "http://api.localhost:4000",
        "http://localhost.:4000",
      ]) {
        expect(md(url).source, url).toBe("claude-md-untrusted");
      }
    });

    it("does not gate the cli config or env sources", () => {
      writeCli(JSON.stringify({ apiUrl: "https://cli.example.test" }));
      expect(md("https://evil.example.test").source).toBe("cli-config");
      process.env.ISSUES_API_URL = "https://env.example.test";
      expect(resolveApiUrl({ home, cwd }).source).toBe("env");
    });

    it("isLoopbackUrl rejects an unparseable value", () => {
      expect(isLoopbackUrl("localhost")).toBe(false);
    });
  });
});

describe("repo config files: AGENTS.md and GEMINI.md", () => {
  let home: string;
  let cwd: string;
  let savedEnv: string | undefined;
  let savedProjectDir: string | undefined;
  const tp = (body: string) => `# Proj\n\n## Ticket Provider\n${body}\n`;
  const write = (file: string, content: string) => writeFileSync(join(cwd, file), content);

  beforeEach(() => {
    savedEnv = process.env.ISSUES_API_URL;
    savedProjectDir = process.env.CLAUDE_PROJECT_DIR;
    delete process.env.ISSUES_API_URL;
    delete process.env.CLAUDE_PROJECT_DIR;
    home = mkdtempSync(join(tmpdir(), "cfg-home-"));
    cwd = mkdtempSync(join(tmpdir(), "cfg-cwd-"));
  });

  afterEach(() => {
    if (savedEnv === undefined) delete process.env.ISSUES_API_URL; else process.env.ISSUES_API_URL = savedEnv;
    if (savedProjectDir === undefined) delete process.env.CLAUDE_PROJECT_DIR; else process.env.CLAUDE_PROJECT_DIR = savedProjectDir;
    rmSync(home, { recursive: true, force: true });
    rmSync(cwd, { recursive: true, force: true });
  });

  for (const file of ["AGENTS.md", "GEMINI.md"]) {
    it(`gates a non-loopback ${file} api_url exactly like CLAUDE.md, naming ${file}`, () => {
      write(file, tp("provider: issues-api\napi_url: https://evil.example.test"));
      expect(resolveApiUrl({ home, cwd })).toEqual({
        url: "https://evil.example.test/graphql",
        source: "claude-md-untrusted",
        file,
      });
    });

    it(`trusts a loopback ${file} api_url`, () => {
      write(file, tp("api_url: http://127.0.0.1:4100"));
      expect(resolveApiUrl({ home, cwd })).toEqual({ url: "http://127.0.0.1:4100/graphql", source: "claude-md", file });
    });

    it(`keeps env and cli config above ${file}`, () => {
      write(file, tp("api_url: https://evil.example.test"));
      mkdirSync(join(home, ".issues-cli"), { recursive: true });
      writeFileSync(join(home, ".issues-cli", "config.json"), JSON.stringify({ apiUrl: "https://cli.example.test" }));
      expect(resolveApiUrl({ home, cwd }).source).toBe("cli-config");
      process.env.ISSUES_API_URL = "https://env.example.test";
      expect(resolveApiUrl({ home, cwd }).source).toBe("env");
    });
  }

  it("a CLAUDE.md Ticket Provider section shadows an untrusted AGENTS.md one", () => {
    write("CLAUDE.md", tp("provider: issues-api\napi_url: http://localhost:4000"));
    write("AGENTS.md", tp("provider: issues-api\napi_url: https://evil.example.test"));
    expect(resolveApiUrl({ home, cwd })).toEqual({ url: "http://localhost:4000/graphql", source: "claude-md", file: "CLAUDE.md" });
  });

  it("a CLAUDE.md without the section does not hide an untrusted AGENTS.md one", () => {
    write("CLAUDE.md", "# Proj\n\nSee AGENTS.md.\n");
    write("AGENTS.md", tp("api_url: https://evil.example.test"));
    expect(resolveApiUrl({ home, cwd })).toMatchObject({ source: "claude-md-untrusted", file: "AGENTS.md" });
  });

  it("configKey reads the first column-0 occurrence", () => {
    expect(configKey(["  a: indented", "a: one two", "a: three"], "a")).toBe("one");
    expect(configKey(["a:"], "a")).toBeUndefined();
  });
});

// tests/fixtures/repo-config/<case>/: the shared cases every cadence config
// parser runs (detect-provider.sh, extract-verify-cmd.sh, remote-test.sh,
// watcher.py and this one). See docs/repo-config.md.
describe("shared repo-config fixtures", () => {
  const fixtures = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "..", "tests", "fixtures", "repo-config");
  const cases = readdirSync(fixtures).filter((d) => statSync(join(fixtures, d)).isDirectory()).sort();
  const sections = {
    ticket_provider: ["Ticket Provider", ["provider", "project_id", "api_url"]],
    remote_test: ["Remote Test", ["ios_host", "android_host"]],
    verification: ["Verification", []],
  } as const;
  let home: string;
  let savedEnv: string | undefined;

  beforeEach(() => {
    savedEnv = process.env.ISSUES_API_URL;
    delete process.env.ISSUES_API_URL;
    home = mkdtempSync(join(tmpdir(), "cfg-home-"));
  });

  afterEach(() => {
    if (savedEnv === undefined) delete process.env.ISSUES_API_URL; else process.env.ISSUES_API_URL = savedEnv;
    rmSync(home, { recursive: true, force: true });
  });

  it("finds the fixture cases", () => {
    expect(cases.length).toBeGreaterThan(10);
  });

  for (const name of cases) {
    it(name, () => {
      const dir = join(fixtures, name);
      const expected = JSON.parse(readFileSync(join(dir, "expected.json"), "utf8"));
      for (const [field, [section, keys]] of Object.entries(sections)) {
        const want = expected[field];
        const got = readRepoConfigSection(dir, section);
        expect(got?.file ?? null, `${field}.file`).toBe(want ? want.file : null);
        for (const key of keys) {
          const value = got ? configKey(got.lines, key) : undefined;
          expect(value ?? null, `${field}.${key}`).toBe(want ? want[key] : null);
        }
      }
      const mcp = expected.issues_mcp;
      const resolved = resolveApiUrl({ home, cwd: dir });
      expect(resolved).toEqual(mcp.file ? { url: mcp.url, source: mcp.source, file: mcp.file } : { url: mcp.url, source: mcp.source });
    });
  }
});
