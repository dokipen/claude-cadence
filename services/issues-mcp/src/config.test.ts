import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { mkdtempSync, mkdirSync, writeFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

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
  getApiUrl,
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
    writeMd(section("api_url: https://md.example.test"));
    expect(resolveApiUrl({ home, cwd })).toEqual({ url: "https://md.example.test/graphql", source: "claude-md" });
  });

  it("config.json without apiUrl falls through", () => {
    writeCli(JSON.stringify({ other: 1 }));
    writeMd(section("api_url: https://md.example.test"));
    expect(resolveApiUrl({ home, cwd }).source).toBe("claude-md");
  });

  it("uses and normalizes CLAUDE.md api_url", () => {
    writeMd(section("provider: issues-api\napi_url: https://cadence.whatisbackdoor.com"));
    expect(resolveApiUrl({ home, cwd })).toEqual({
      url: "https://cadence.whatisbackdoor.com/graphql",
      source: "claude-md",
    });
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
    writeMd(section("api_url: https://md.example.test/api/graphql  # prod"));
    expect(resolveApiUrl({ home, cwd }).url).toBe("https://md.example.test/api/graphql");
  });

  it("tolerates CRLF line endings", () => {
    writeMd("## Ticket Provider  \r\nprovider: issues-api\r\napi_url: https://md.example.test\r\n");
    expect(resolveApiUrl({ home, cwd })).toEqual({ url: "https://md.example.test/graphql", source: "claude-md" });
  });

  it("falls back to default when nothing is configured", () => {
    expect(resolveApiUrl({ home, cwd })).toEqual({ url: DEFAULT, source: "default" });
  });

  it("uses CLAUDE_PROJECT_DIR as cwd when none is passed", () => {
    writeMd(section("api_url: https://projdir.example.test"));
    process.env.CLAUDE_PROJECT_DIR = cwd;
    expect(resolveApiUrl({ home })).toEqual({ url: "https://projdir.example.test/graphql", source: "claude-md" });
  });

  it("getApiUrl returns resolveApiUrl().url", () => {
    process.env.ISSUES_API_URL = "https://env.example.test";
    expect(getApiUrl()).toBe(resolveApiUrl().url);
    expect(getApiUrl()).toBe("https://env.example.test");
  });
});
