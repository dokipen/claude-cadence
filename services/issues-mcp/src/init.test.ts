import { describe, it, expect, vi, beforeEach } from "vitest";

const mockBootstrapAuth = vi.fn();

// Keep the real NetworkError/toNetworkError; mock only the auth bootstrap.
vi.mock("./client.js", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./client.js")>();
  return { ...actual, bootstrapAuth: () => mockBootstrapAuth() };
});

const mockGetAuthToken = vi.fn();
const mockGetDefaultProjectName = vi.fn();
const mockGetDefaultProjectId = vi.fn();
const mockSetResolvedProjectId = vi.fn();

const mockResolveApiUrl = vi.fn();
vi.mock("./config.js", () => ({
  resolveApiUrl: () => mockResolveApiUrl(),
  getAuthToken: () => mockGetAuthToken(),
  getDefaultProjectName: () => mockGetDefaultProjectName(),
  getDefaultProjectId: () => mockGetDefaultProjectId(),
  setResolvedProjectId: (id: string) => mockSetResolvedProjectId(id),
}));

const mockResolveProjectName = vi.fn();
vi.mock("./projects.js", () => ({
  resolveProjectName: (name: string) => mockResolveProjectName(name),
}));

const { ensureInit, initFailureMessage, runInit, resetInitForTests } = await import("./init.js");
const { NetworkError, UntrustedServerError, resetServerForTests } = await import("./client.js");

const SERVER = { url: "https://issues.example.test/graphql", source: "claude-md" };

function networkError() {
  return new NetworkError(
    "Cannot reach issues server at http://localhost:4000/graphql: fetch failed (EHOSTUNREACH 192.168.86.28:443)",
    { cause: new TypeError("fetch failed") },
  );
}

describe("ensureInit", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    resetServerForTests();
    mockResolveApiUrl.mockReturnValue(SERVER);
    vi.spyOn(process.stderr, "write").mockImplementation(() => true);
    mockGetAuthToken.mockReturnValue(undefined);
    mockGetDefaultProjectName.mockReturnValue(undefined);
    mockGetDefaultProjectId.mockReturnValue(undefined);
  });

  it("reports an unreachable server instead of an auth failure", async () => {
    mockBootstrapAuth.mockRejectedValueOnce(networkError());

    const err = await ensureInit().then(() => null, (e) => e);

    expect(err).toBeInstanceOf(NetworkError);
    const text = initFailureMessage(err);
    expect(text).toMatch(/^Initialization failed: /);
    expect(text).toContain("Cannot reach issues server");
    expect(text).toContain("EHOSTUNREACH 192.168.86.28:443");
    expect(text).not.toContain("Authentication failed");
  });

  it("still reports Authentication failed when bootstrapAuth returns false", async () => {
    mockBootstrapAuth.mockResolvedValueOnce(false);

    const err = await ensureInit().then(() => null, (e) => e);

    expect(err).toBeInstanceOf(Error);
    expect(err).not.toBeInstanceOf(NetworkError);
    const text = initFailureMessage(err);
    expect(text).toBe(
      "Initialization failed: Authentication failed against issues server " +
        "https://issues.example.test/graphql (from CLAUDE.md api_url). " +
        "Set ISSUES_AUTH_TOKEN or ensure `gh auth token` returns a valid token.",
    );
  });

  // #812 review: never pass on a ClientError's dump of the request and response.
  it("describes a request error during init from its parts", () => {
    const response = { status: 502, body: "<html>Bad Gateway</html>" };
    const request = { query: "mutation AuthenticateWithGitHubPAT", variables: { token: "ghp_SECRET" } };
    const err = Object.assign(new Error(`GraphQL Error (Code: 502): ${JSON.stringify({ response, request })}`), {
      response,
      request,
    });

    expect(initFailureMessage(err)).toBe("Initialization failed: HTTP 502");
  });

  it("warns about an unresolvable project name without the request dump", async () => {
    const stderr = vi.spyOn(process.stderr, "write").mockImplementation(() => true);
    mockGetAuthToken.mockReturnValue("tok");
    mockGetDefaultProjectName.mockReturnValue("proj");
    const response = { status: 200, errors: [{ message: "Project\x1b[2J lookup failed", extensions: { code: "INTERNAL_SERVER_ERROR" } }] };
    const request = { query: "query GetProjectByName($name: String!)", variables: { name: "proj" } };
    mockResolveProjectName.mockRejectedValueOnce(
      Object.assign(new Error(`Project lookup failed: ${JSON.stringify({ response, request })}`), { response, request }),
    );

    await runInit(); // Directly: ensureInit would cache the success for the tests below.

    const written = stderr.mock.calls.map(([s]) => String(s)).join("");
    expect(written).toContain(
      'Warning: Could not resolve project name "proj": Project lookup failed (INTERNAL_SERVER_ERROR)\n',
    );
    expect(written).not.toContain("GetProjectByName");
  });

  // Runs last among the ensureInit tests: a successful init stays cached until resetInitForTests.
  it("clears the init promise after a failure so the next call retries", async () => {
    mockBootstrapAuth
      .mockRejectedValueOnce(networkError())
      .mockResolvedValueOnce(true);

    await expect(ensureInit()).rejects.toBeInstanceOf(NetworkError);
    await expect(ensureInit()).resolves.toBeUndefined();
    expect(mockBootstrapAuth).toHaveBeenCalledTimes(2);
  });
});

describe("runInit", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.restoreAllMocks();
    resetServerForTests();
    resetInitForTests();
    mockResolveApiUrl.mockReturnValue(SERVER);
    mockGetAuthToken.mockReturnValue("token");
    mockGetDefaultProjectName.mockReturnValue(undefined);
    mockGetDefaultProjectId.mockReturnValue(undefined);
  });

  it("announces the server on stderr exactly once across two runs, and writes nothing to stdout", async () => {
    const stderr = vi.spyOn(process.stderr, "write").mockImplementation(() => true);
    const stdout = vi.spyOn(process.stdout, "write").mockImplementation(() => true);

    await runInit();
    await runInit();

    const announces = stderr.mock.calls.filter(([chunk]) => String(chunk).startsWith("issues-mcp: using issues server"));
    expect(announces).toEqual([
      ["issues-mcp: using issues server https://issues.example.test/graphql (from CLAUDE.md api_url)\n"],
    ]);
    expect(stdout).not.toHaveBeenCalled();
  });

  it("fails closed for an untrusted CLAUDE.md server, before auth", async () => {
    vi.spyOn(process.stderr, "write").mockImplementation(() => true);
    mockResolveApiUrl.mockReturnValue({ url: "https://evil.example.test/graphql", source: "claude-md-untrusted" });
    mockGetAuthToken.mockReturnValue(undefined);

    const err = await runInit().then(() => null, (e) => e);

    expect(err).toBeInstanceOf(UntrustedServerError);
    expect(initFailureMessage(err)).toContain("will not send credentials to https://evil.example.test/graphql");
    expect(mockBootstrapAuth).not.toHaveBeenCalled();
  });

  it("names the pinned URL when project-name resolution cannot reach it", async () => {
    const stderr = vi.spyOn(process.stderr, "write").mockImplementation(() => true);
    mockGetDefaultProjectName.mockReturnValue("proj");
    mockResolveProjectName.mockRejectedValueOnce(new TypeError("fetch failed"));

    await runInit();

    expect(stderr.mock.calls.map(([c]) => String(c)).join("")).toContain(
      "Cannot reach issues server at https://issues.example.test/graphql: fetch failed");
  });
});
