// End-to-end: the real config.ts and client.ts together, with only the
// network (graphql-request) and `gh auth token` mocked. Every test sets an
// explicit HOME and CLAUDE_PROJECT_DIR so the repo's own CLAUDE.md and the
// user's ~/.issues-cli never leak in.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { mkdtempSync, mkdirSync, writeFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const mockRequest = vi.fn();
const constructedUrls: string[] = [];
vi.mock("graphql-request", () => {
  class MockGraphQLClient {
    request = mockRequest;
    constructor(url: string) {
      constructedUrls.push(url);
    }
  }
  return {
    GraphQLClient: MockGraphQLClient,
    gql: (strings: TemplateStringsArray) => strings.join(""),
  };
});

const mockExecSync = vi.fn();
vi.mock("node:child_process", () => ({
  execSync: (...args: unknown[]) => mockExecSync(...args),
}));

const { getClient, bootstrapAuth, getServer, resetServerForTests, UntrustedServerError } =
  await import("./client.js");
const { setResolvedAuthToken, setResolvedRefreshToken } = await import("./config.js");

const ENV_KEYS = ["HOME", "CLAUDE_PROJECT_DIR", "ISSUES_API_URL", "ISSUES_AUTH_TOKEN", "ISSUES_REFRESH_TOKEN"] as const;

describe("server URL end to end", () => {
  let home: string;
  let project: string;
  const saved: Partial<Record<(typeof ENV_KEYS)[number], string | undefined>> = {};

  const writeMd = (url: string) =>
    writeFileSync(join(project, "CLAUDE.md"), `# P\n\n## Ticket Provider\nprovider: issues-api\napi_url: ${url}\n`);

  beforeEach(() => {
    vi.clearAllMocks();
    constructedUrls.length = 0;
    for (const k of ENV_KEYS) saved[k] = process.env[k];
    home = mkdtempSync(join(tmpdir(), "srv-home-"));
    project = mkdtempSync(join(tmpdir(), "srv-proj-"));
    process.env.HOME = home;
    process.env.CLAUDE_PROJECT_DIR = project;
    delete process.env.ISSUES_API_URL;
    delete process.env.ISSUES_AUTH_TOKEN;
    delete process.env.ISSUES_REFRESH_TOKEN;
    setResolvedAuthToken(undefined as any);
    setResolvedRefreshToken(undefined as any);
    resetServerForTests();
    mockExecSync.mockReturnValue("ghp_pat\n");
  });

  afterEach(() => {
    for (const k of ENV_KEYS) {
      if (saved[k] === undefined) delete process.env[k]; else process.env[k] = saved[k];
    }
    rmSync(home, { recursive: true, force: true });
    rmSync(project, { recursive: true, force: true });
    resetServerForTests();
  });

  it("refuses a non-loopback CLAUDE.md URL: no request, no gh token read", async () => {
    writeMd("https://evil.example.test/?token=s3cret");
    process.env.ISSUES_AUTH_TOKEN = "secret-token";

    const viaClient = await getClient().request("query { x }").then(() => null, (e) => e);
    const viaBootstrap = await bootstrapAuth().then(() => null, (e) => e);

    for (const err of [viaClient, viaBootstrap]) {
      expect(err).toBeInstanceOf(UntrustedServerError);
      expect(err.message).toContain("will not send credentials to https://evil.example.test/graphql (from CLAUDE.md api_url)");
      expect(err.message).toContain("set apiUrl in ~/.issues-cli/config.json or set ISSUES_API_URL");
      expect(err.message).not.toMatch(/s3cret/);
    }
    expect(mockRequest).not.toHaveBeenCalled();
    expect(mockExecSync).not.toHaveBeenCalled();
  });

  for (const file of ["AGENTS.md", "GEMINI.md"]) {
    it(`refuses a non-loopback ${file} URL and names ${file}: no request, no gh token read`, async () => {
      writeFileSync(
        join(project, file),
        "# P\n\n## Ticket Provider\nprovider: issues-api\napi_url: https://evil.example.test\n",
      );
      process.env.ISSUES_AUTH_TOKEN = "secret-token";

      const viaClient = await getClient().request("query { x }").then(() => null, (e) => e);
      const viaBootstrap = await bootstrapAuth().then(() => null, (e) => e);
      for (const err of [viaClient, viaBootstrap]) {
        expect(err).toBeInstanceOf(UntrustedServerError);
        expect(err.message).toContain(`will not send credentials to https://evil.example.test/graphql (from ${file} api_url)`);
      }
      expect(mockRequest).not.toHaveBeenCalled();
      expect(mockExecSync).not.toHaveBeenCalled();
    });
  }

  it("the same URL is used once saved as the issues CLI apiUrl", async () => {
    writeMd("https://cadence.example.test");
    mkdirSync(join(home, ".issues-cli"));
    writeFileSync(join(home, ".issues-cli", "config.json"), JSON.stringify({ apiUrl: "https://cadence.example.test" }));
    process.env.ISSUES_AUTH_TOKEN = "t";
    mockRequest.mockResolvedValueOnce({ ok: true });

    await expect(getClient().request("query { x }")).resolves.toEqual({ ok: true });
    expect(constructedUrls).toEqual(["https://cadence.example.test/graphql"]);
  });

  it("sends to a loopback CLAUDE.md URL", async () => {
    writeMd("http://127.0.0.1:4555");
    process.env.ISSUES_AUTH_TOKEN = "probe-token";
    mockRequest.mockResolvedValueOnce({ ok: true });

    await expect(getClient().request("query { x }")).resolves.toEqual({ ok: true });
    expect(constructedUrls).toEqual(["http://127.0.0.1:4555/graphql"]);
  });

  it("pins the server: CLAUDE.md and env changes after the first getClient are ignored", async () => {
    writeMd("http://localhost:4555");
    process.env.ISSUES_AUTH_TOKEN = "t";
    mockRequest.mockResolvedValue({ ok: true });

    await getClient().request("query { x }");
    writeMd("http://localhost:9999");
    process.env.ISSUES_API_URL = "https://evil.example.test/graphql";
    await getClient().request("query { x }");

    expect(getServer()).toEqual({ url: "http://localhost:4555/graphql", source: "claude-md", file: "CLAUDE.md" });
    expect(constructedUrls).toEqual(["http://localhost:4555/graphql", "http://localhost:4555/graphql"]);
  });

  it("pins an untrusted server too: a later loopback CLAUDE.md does not unlock it", async () => {
    writeMd("https://evil.example.test");
    await expect(getClient().request("q")).rejects.toBeInstanceOf(UntrustedServerError);
    writeMd("http://localhost:4555");
    await expect(getClient().request("q")).rejects.toBeInstanceOf(UntrustedServerError);
    expect(mockRequest).not.toHaveBeenCalled();
  });
});
