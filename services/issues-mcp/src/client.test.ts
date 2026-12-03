import { describe, it, expect, vi, beforeEach } from "vitest";

// Mock graphql-request before importing the module under test
const mockRequest = vi.fn();
const mockRawRequest = vi.fn();
const mockBatchRequests = vi.fn();
vi.mock("graphql-request", () => {
  class MockGraphQLClient {
    request = mockRequest;
    rawRequest = mockRawRequest;
    batchRequests = mockBatchRequests;
    constructor() {}
  }
  return {
    GraphQLClient: MockGraphQLClient,
    gql: (strings: TemplateStringsArray) => strings.join(""),
  };
});

// Mock config. resolveApiUrl feeds the client's pinned server; setServer()
// resets the pin so each test picks its own URL.
const mockResolveApiUrl = vi.fn();
const mockGetAuthToken = vi.fn();
const mockGetGhPat = vi.fn();
const mockGetRefreshToken = vi.fn();
const mockSetResolvedAuthToken = vi.fn();
const mockSetResolvedRefreshToken = vi.fn();

vi.mock("./config.js", () => ({
  resolveApiUrl: () => mockResolveApiUrl(),
  getAuthToken: () => mockGetAuthToken(),
  getGhPat: () => mockGetGhPat(),
  getRefreshToken: () => mockGetRefreshToken(),
  setResolvedAuthToken: (token: string) => mockSetResolvedAuthToken(token),
  setResolvedRefreshToken: (token: string) => mockSetResolvedRefreshToken(token),
}));

const {
  bootstrapAuth,
  getClient,
  NetworkError,
  UntrustedServerError,
  describeNetworkError,
  describeServer,
  describeApiUrlSource,
  displayUrl,
  redactUrl,
  toNetworkError,
  toNotIssuesApiError,
  toRedirectRefusedError,
  resetServerForTests,
  getServer,
} = await import("./client.js");

type Source = "env" | "cli-config" | "claude-md" | "claude-md-untrusted" | "default";

function setServer(url: string, source: Source = "env") {
  resetServerForTests();
  mockResolveApiUrl.mockReturnValue({ url, source });
}

function makeAuthError() {
  return Object.assign(new Error("UNAUTHENTICATED"), {
    response: { errors: [{ extensions: { code: "UNAUTHENTICATED" } }] },
  });
}

describe("getClient — auth retry", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    setServer("http://localhost:4000/graphql");
    mockGetRefreshToken.mockReturnValue(undefined);
    mockGetGhPat.mockReturnValue(undefined);
  });

  it("retries with refreshed token and returns success on UNAUTHENTICATED error", async () => {
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue("refresh-token");
    mockRequest
      .mockRejectedValueOnce(makeAuthError()) // first call with expired token fails
      .mockResolvedValueOnce({ refreshToken: { token: "new-token", refreshToken: "new-refresh" } }) // refresh mutation
      .mockResolvedValueOnce({ data: "ok" }); // retry with new token

    const client = getClient();
    const result = await client.request("query { test }");
    expect(result).toEqual({ data: "ok" });
    expect(mockSetResolvedAuthToken).toHaveBeenCalledWith("new-token");
  });

  it("falls back to gh auth token PAT exchange when refresh token is absent", async () => {
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue(undefined);
    mockGetGhPat.mockReturnValue("ghp_pat");
    mockRequest
      .mockRejectedValueOnce(makeAuthError()) // first call fails
      .mockResolvedValueOnce({ authenticateWithGitHubPAT: { token: "pat-token", refreshToken: "pat-refresh" } }) // PAT exchange
      .mockResolvedValueOnce({ data: "ok" }); // retry

    const client = getClient();
    const result = await client.request("query { test }");
    expect(result).toEqual({ data: "ok" });
    expect(mockSetResolvedAuthToken).toHaveBeenCalledWith("pat-token");
  });

  it("throws a clear actionable error when re-auth fails", async () => {
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue(undefined);
    mockGetGhPat.mockReturnValue(undefined);
    mockRequest.mockRejectedValueOnce(makeAuthError());

    const client = getClient();
    await expect(client.request("query { test }")).rejects.toThrow(
      "Run `gh auth login` to re-authenticate"
    );
  });

  it("throws a clear actionable error on second auth failure (no double-retry)", async () => {
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue("refresh-token");
    mockRequest
      .mockRejectedValueOnce(makeAuthError()) // original request fails
      .mockResolvedValueOnce({ refreshToken: { token: "new-token", refreshToken: "new-refresh" } }) // refresh succeeds
      .mockRejectedValueOnce(makeAuthError()); // retry still fails

    const client = getClient();
    await expect(client.request("query { test }")).rejects.toThrow(
      "Run `gh auth login` to re-authenticate"
    );
  });
});

describe("bootstrapAuth", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    setServer("http://localhost:4000/graphql");
  });

  it("returns true immediately when getAuthToken already has a value", async () => {
    mockGetAuthToken.mockReturnValue("existing-token");

    const result = await bootstrapAuth();

    expect(result).toBe(true);
    expect(mockGetGhPat).not.toHaveBeenCalled();
    expect(mockRequest).not.toHaveBeenCalled();
  });

  it("returns true and stores tokens when PAT exchange succeeds", async () => {
    mockGetAuthToken.mockReturnValue(undefined);
    mockGetGhPat.mockReturnValue("ghp_test");
    mockRequest.mockResolvedValue({
      authenticateWithGitHubPAT: {
        token: "jwt123",
        refreshToken: "refresh456",
      },
    });

    const result = await bootstrapAuth();

    expect(result).toBe(true);
    expect(mockSetResolvedAuthToken).toHaveBeenCalledWith("jwt123");
    expect(mockSetResolvedRefreshToken).toHaveBeenCalledWith("refresh456");
  });

  it("returns false when getGhPat returns undefined", async () => {
    mockGetAuthToken.mockReturnValue(undefined);
    mockGetGhPat.mockReturnValue(undefined);

    const result = await bootstrapAuth();

    expect(result).toBe(false);
    expect(mockRequest).not.toHaveBeenCalled();
    expect(mockSetResolvedAuthToken).not.toHaveBeenCalled();
  });

  it("returns false when PAT exchange GraphQL request throws", async () => {
    mockGetAuthToken.mockReturnValue(undefined);
    mockGetGhPat.mockReturnValue("ghp_test");
    mockRequest.mockRejectedValue(new Error("GraphQL request failed"));

    const result = await bootstrapAuth();

    expect(result).toBe(false);
    expect(mockSetResolvedAuthToken).not.toHaveBeenCalled();
    expect(mockSetResolvedRefreshToken).not.toHaveBeenCalled();
  });
});

function makeFetchFailed(cause?: unknown) {
  const e = new TypeError("fetch failed");
  if (cause !== undefined) (e as any).cause = cause;
  return e;
}

const EHOSTUNREACH = () =>
  Object.assign(new Error("connect EHOSTUNREACH 192.168.86.28:443"),
    { code: "EHOSTUNREACH", address: "192.168.86.28", port: 443 });

describe("bootstrapAuth — network errors", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    setServer("http://localhost:4000/graphql");
    mockGetAuthToken.mockReturnValue(undefined);
    mockGetRefreshToken.mockReturnValue(undefined);
    mockGetGhPat.mockReturnValue("ghp_test");
  });

  it("rejects with NetworkError when the PAT exchange cannot reach the server", async () => {
    mockRequest.mockRejectedValue(makeFetchFailed(EHOSTUNREACH()));

    const err = await bootstrapAuth().then(() => null, (e) => e);

    expect(err).toBeInstanceOf(NetworkError);
    expect(err.message).toContain("Cannot reach issues server at http://localhost:4000/graphql");
    expect(err.message).toContain("fetch failed (EHOSTUNREACH 192.168.86.28:443)");
    expect(err.message).not.toContain("Authentication failed");
    expect(mockSetResolvedAuthToken).not.toHaveBeenCalled();
  });

  it("treats a bare 'fetch failed' without a cause as a network error", async () => {
    mockRequest.mockRejectedValue(makeFetchFailed());

    const err = await bootstrapAuth().then(() => null, (e) => e);

    expect(err).toBeInstanceOf(NetworkError);
    expect(err.message).toContain("Cannot reach issues server at");
  });

  it("still resolves false for a GraphQL error with a response", async () => {
    mockRequest.mockRejectedValue(Object.assign(new Error("bad pat"),
      { response: { errors: [{ message: "bad pat" }] } }));

    await expect(bootstrapAuth()).resolves.toBe(false);
  });

  it("rejects naming the URL when the PAT exchange gets a non-GraphQL HTTP 404", async () => {
    setServer("https://wrong.example.test/graphql");
    mockRequest.mockRejectedValue(Object.assign(new Error("GraphQL Error (Code: 404): Not Found"),
      { response: { status: 404, error: "Not Found" } }));

    const err = await bootstrapAuth().then(() => false, (e) => e);

    expect(err).toBeInstanceOf(Error);
    expect(err.message).toContain("https://wrong.example.test/graphql");
    expect(err.message).toContain("did not answer as an issues API");
    expect(mockSetResolvedAuthToken).not.toHaveBeenCalled();
  });
});

describe("getClient — refresh token network errors", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    setServer("http://localhost:4000/graphql");
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue("refresh-token");
    mockGetGhPat.mockReturnValue("ghp_test");
  });

  it("propagates NetworkError when the refresh mutation cannot reach the server", async () => {
    mockRequest
      .mockRejectedValueOnce(makeAuthError())
      .mockRejectedValueOnce(makeFetchFailed(EHOSTUNREACH()));

    const err = await getClient().request("query { test }").then(() => null, (e) => e);

    expect(err).toBeInstanceOf(NetworkError);
    expect(err.message).toContain("Cannot reach issues server at");
    expect(err.message).toContain("EHOSTUNREACH 192.168.86.28:443");
    expect(err.message).not.toContain("Authentication failed");
    // must not fall through to the PAT exchange
    expect(mockRequest).toHaveBeenCalledTimes(2);
  });
});

describe("getClient — plain network errors", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    setServer("http://localhost:4000/graphql");
    mockGetAuthToken.mockReturnValue("token");
    mockGetRefreshToken.mockReturnValue(undefined);
    mockGetGhPat.mockReturnValue(undefined);
  });

  it("turns a network failure on the tool's own request into a NetworkError", async () => {
    const fetchFailed = makeFetchFailed(EHOSTUNREACH());
    mockRequest.mockRejectedValueOnce(fetchFailed);

    const err = await getClient().request("query { test }").then(() => null, (e) => e);

    expect(err).toBeInstanceOf(NetworkError);
    expect(err.message).toBe(
      "Cannot reach issues server at http://localhost:4000/graphql: fetch failed (EHOSTUNREACH 192.168.86.28:443)");
    expect(err.cause).toBe(fetchFailed);
    expect(mockRequest).toHaveBeenCalledTimes(1);
  });

  it("rethrows non-network, non-auth errors unchanged", async () => {
    const gqlErr = Object.assign(new Error("fetch failed"), { response: { errors: [{ message: "x" }] } });
    mockRequest.mockRejectedValueOnce(gqlErr);

    await expect(getClient().request("query { test }")).rejects.toBe(gqlErr);
  });

  it("strips userinfo from the API url in the message", async () => {
    setServer("https://user:pass@issues.example/graphql");
    mockRequest.mockRejectedValueOnce(makeFetchFailed());

    const err = await getClient().request("query { test }").then(() => null, (e) => e);

    expect(err).toBeInstanceOf(NetworkError);
    expect(err.message).toContain("Cannot reach issues server at https://issues.example/graphql:");
    expect(err.message).not.toContain("user");
    expect(err.message).not.toContain("pass");
  });
});

describe("redactUrl", () => {
  it("removes user:pass@ and leaves other urls unchanged", () => {
    expect(redactUrl("https://user:pass@host")).toBe("https://host");
    expect(redactUrl("https://token@host:4000/graphql")).toBe("https://host:4000/graphql");
    expect(redactUrl("http://localhost:4000/graphql")).toBe("http://localhost:4000/graphql");
    expect(redactUrl("https://host/path?q=a@b")).toBe("https://host/path?q=a@b");
  });

  it("removes userinfo when there is no scheme", () => {
    expect(redactUrl("user:pw@host:4000")).toBe("host:4000");
    expect(redactUrl("user@host")).toBe("host");
    expect(redactUrl("//user:pw@host:4000")).toBe("//host:4000");
    expect(redactUrl("user:pw@host:4000/graphql")).toBe("host:4000/graphql");
  });

  it("leaves an @ in the path or query alone", () => {
    expect(redactUrl("https://host/a@b")).toBe("https://host/a@b");
    expect(redactUrl("host/a@b")).toBe("host/a@b");
    expect(redactUrl("host?q=a@b")).toBe("host?q=a@b");
    expect(redactUrl("https://user:pw@host/a@b")).toBe("https://host/a@b");
  });
});

describe("toNetworkError", () => {
  it("does not treat a URL parse failure (ERR_INVALID_URL) as a network error", () => {
    const err = new TypeError("Failed to parse URL from user:pw@host:4000",
      { cause: Object.assign(new TypeError("Invalid URL"), { code: "ERR_INVALID_URL", input: "user:pw@host:4000" }) });
    expect(describeNetworkError(err)).toBeNull();
    expect(toNetworkError(err, "user:pw@host:4000")).toBeNull();
  });

  it("still treats a bare 'fetch failed' as a network error, but only that exact message", () => {
    expect(toNetworkError(new TypeError("fetch failed"), "http://localhost:4000/graphql"))
      .toBeInstanceOf(NetworkError);
    expect(toNetworkError(new TypeError("fetch failed: other"), "http://localhost:4000/graphql")).toBeNull();
    expect(toNetworkError(new TypeError("Failed to parse URL from x"), "x")).toBeNull();
  });

  it("does not treat an error with a response as a network error, even if it says 'fetch failed'", () => {
    const err = Object.assign(new TypeError("fetch failed"), { response: { status: 502 } });
    expect(toNetworkError(err, "http://localhost:4000/graphql")).toBeNull();
  });
});

describe("bootstrapAuth / refresh — additional cases", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    setServer("http://localhost:4000/graphql");
  });

  it("still resolves false for a plain Error from the PAT exchange", async () => {
    mockGetAuthToken.mockReturnValue(undefined);
    mockGetGhPat.mockReturnValue("ghp_test");
    mockRequest.mockRejectedValue(new Error("boom"));

    await expect(bootstrapAuth()).resolves.toBe(false);
  });

  it("rejects with NetworkError when refresh fails with an auth error and the PAT exchange cannot connect", async () => {
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue("refresh-token");
    mockGetGhPat.mockReturnValue("ghp_test");
    mockRequest
      .mockRejectedValueOnce(makeAuthError()) // original request
      .mockRejectedValueOnce(makeAuthError()) // refresh mutation rejected by the server
      .mockRejectedValueOnce(makeFetchFailed(EHOSTUNREACH())); // PAT exchange cannot connect

    const err = await getClient().request("query { test }").then(() => null, (e) => e);

    expect(err).toBeInstanceOf(NetworkError);
    expect(err.message).toContain("EHOSTUNREACH 192.168.86.28:443");
    expect(err.message).not.toContain("Authentication failed");
    expect(mockRequest).toHaveBeenCalledTimes(3);
  });
});

// Mirrors services/issues-cli/src/network.test.ts; keep the two in sync.
describe("describeNetworkError", () => {
  const coded = (fields: Record<string, unknown>) => Object.assign(new Error("x"), fields);

  it("formats code, address and port from the cause", () => {
    expect(describeNetworkError(makeFetchFailed(EHOSTUNREACH())))
      .toBe("EHOSTUNREACH 192.168.86.28:443");
  });

  it("formats an address without a port", () => {
    expect(describeNetworkError(makeFetchFailed(coded({ code: "ECONNRESET", address: "10.0.0.1" }))))
      .toBe("ECONNRESET 10.0.0.1");
  });

  it("uses hostname when there is no address", () => {
    expect(describeNetworkError(makeFetchFailed(coded({ code: "ENOTFOUND", hostname: "issues.example" }))))
      .toBe("ENOTFOUND issues.example");
    expect(describeNetworkError(makeFetchFailed(coded({ code: "EAI_AGAIN", hostname: "issues.example" }))))
      .toBe("EAI_AGAIN issues.example");
  });

  it("returns only the code when there is no address or hostname", () => {
    expect(describeNetworkError(makeFetchFailed(coded({ code: "ENOTFOUND" })))).toBe("ENOTFOUND");
    expect(describeNetworkError(makeFetchFailed(coded({ code: "UND_ERR_CONNECT_TIMEOUT" }))))
      .toBe("UND_ERR_CONNECT_TIMEOUT");
  });

  it("ignores empty strings", () => {
    expect(describeNetworkError(makeFetchFailed(coded({ code: "" })))).toBeNull();
    expect(describeNetworkError(makeFetchFailed(
      coded({ code: "ENOTFOUND", address: "", hostname: "issues.example" }))))
      .toBe("ENOTFOUND issues.example");
    expect(describeNetworkError(makeFetchFailed(coded({ code: "ENOTFOUND", address: "", hostname: "" }))))
      .toBe("ENOTFOUND");
    expect(describeNetworkError(makeFetchFailed(coded({ code: "ECONNRESET", address: "10.0.0.1", port: "" }))))
      .toBe("ECONNRESET 10.0.0.1");
  });

  it("rejects codes that are not error-code shaped", () => {
    expect(describeNetworkError(makeFetchFailed(coded({ code: "econnrefused" })))).toBeNull();
    expect(describeNetworkError(makeFetchFailed(coded({ code: "E" })))).toBeNull();
    expect(describeNetworkError(makeFetchFailed(coded({ code: "ERR BAD" })))).toBeNull();
    expect(describeNetworkError(makeFetchFailed(coded({ code: 42 })))).toBeNull();
  });

  it("rejects Node ERR_* codes such as ERR_INVALID_URL, and ERROR", () => {
    for (const code of ["ERR_INVALID_URL", "ERR_SOCKET_CLOSED", "ERROR"]) {
      expect(describeNetworkError(makeFetchFailed(coded({ code, address: "1.2.3.4", port: 1 })))).toBeNull();
    }
    expect(describeNetworkError(makeFetchFailed(new AggregateError([
      coded({ code: "ERR_INVALID_URL", address: "1.2.3.4", port: 1 }),
    ], "")))).toBeNull();
  });

  it("accepts EHOSTUNREACH, EAI_AGAIN and UND_ERR_* codes", () => {
    for (const code of ["EHOSTUNREACH", "EAI_AGAIN", "UND_ERR_CONNECT_TIMEOUT", "UND_ERR_SOCKET"]) {
      expect(describeNetworkError(makeFetchFailed(coded({ code })))).toBe(code);
    }
  });

  it("brackets IPv6 addresses that have a port", () => {
    expect(describeNetworkError(makeFetchFailed(coded({ code: "ECONNREFUSED", address: "::1", port: 4000 }))))
      .toBe("ECONNREFUSED [::1]:4000");
    expect(describeNetworkError(makeFetchFailed(coded({ code: "ECONNREFUSED", address: "::1" }))))
      .toBe("ECONNREFUSED ::1");
  });

  it("uses the first coded entry of an AggregateError", () => {
    const agg = new AggregateError([
      coded({ code: "ECONNREFUSED", address: "::1", port: 4000 }),
      coded({ code: "ECONNREFUSED", address: "127.0.0.1", port: 4000 }),
    ], "");
    expect(describeNetworkError(makeFetchFailed(agg))).toBe("ECONNREFUSED [::1]:4000");
  });

  it("skips AggregateError entries without a valid code", () => {
    const agg = new AggregateError([
      coded({ code: "bogus", address: "10.0.0.9", port: 1 }),
      coded({ code: "ETIMEDOUT", address: "127.0.0.1", port: 4000 }),
    ], "");
    expect(describeNetworkError(makeFetchFailed(agg))).toBe("ETIMEDOUT 127.0.0.1:4000");
  });

  it("uses an AggregateError's own code with the first entry's address", () => {
    const agg = Object.assign(new AggregateError([
      coded({ address: "::1", port: 4000 }),
    ], ""), { code: "ECONNREFUSED" });
    expect(describeNetworkError(makeFetchFailed(agg))).toBe("ECONNREFUSED [::1]:4000");
  });

  it("returns null with no cause, no code, or non-errors", () => {
    expect(describeNetworkError(makeFetchFailed())).toBeNull();
    expect(describeNetworkError(makeFetchFailed(new Error("inner")))).toBeNull();
    expect(describeNetworkError(new Error("x"))).toBeNull();
    expect(describeNetworkError(undefined)).toBeNull();
    expect(describeNetworkError(null)).toBeNull();
    expect(describeNetworkError("boom")).toBeNull();
  });
});

function httpError(status: unknown, extra: Record<string, unknown> = {}) {
  return Object.assign(new Error(`GraphQL Error (Code: ${String(status)})`),
    { response: { status, ...extra } });
}

const WRONG = "https://wrong.example.test/graphql";

describe("tryAuth — refresh path errors", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    setServer(WRONG, "cli-config");
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue("refresh-token");
  });

  it("a 502 on the refresh still tries the PAT exchange, and its token is used", async () => {
    mockGetGhPat.mockReturnValue("ghp_pat");
    mockRequest
      .mockRejectedValueOnce(makeAuthError()) // original request
      .mockRejectedValueOnce(httpError(502)) // refresh: transient 5xx
      .mockResolvedValueOnce({ authenticateWithGitHubPAT: { token: "pat-token", refreshToken: "pat-refresh" } })
      .mockResolvedValueOnce({ data: "ok" }); // retry

    await expect(getClient().request("query { test }")).resolves.toEqual({ data: "ok" });
    expect(mockSetResolvedAuthToken).toHaveBeenCalledWith("pat-token");
    expect(mockRequest).toHaveBeenCalledTimes(4);
  });

  it("a 404 on the refresh with no PAT throws the not-an-API error naming the URL", async () => {
    mockGetGhPat.mockReturnValue(undefined);
    mockRequest
      .mockRejectedValueOnce(makeAuthError())
      .mockRejectedValueOnce(httpError(404, { error: "Not Found" }));

    const err = await getClient().request("query { test }").then(() => null, (e) => e);

    expect(err).toBeInstanceOf(Error);
    expect(err.message).toContain(`${WRONG} (from ~/.issues-cli/config.json apiUrl)`);
    expect(err.message).toContain("did not answer as an issues API (HTTP 404)");
    expect(err.message).not.toContain("Authentication failed");
  });

  it("a 404 on the refresh still tries the PAT exchange, which can succeed", async () => {
    mockGetGhPat.mockReturnValue("ghp_pat");
    mockRequest
      .mockRejectedValueOnce(makeAuthError())
      .mockRejectedValueOnce(httpError(404))
      .mockResolvedValueOnce({ authenticateWithGitHubPAT: { token: "pat-token", refreshToken: "pat-refresh" } })
      .mockResolvedValueOnce({ data: "ok" });

    await expect(getClient().request("query { test }")).resolves.toEqual({ data: "ok" });
  });

  it("getClient: expired token, no refresh token, PAT exchange 404 names the URL, no auth failure", async () => {
    mockGetRefreshToken.mockReturnValue(undefined);
    mockGetGhPat.mockReturnValue("ghp_pat");
    mockRequest
      .mockRejectedValueOnce(makeAuthError())
      .mockRejectedValueOnce(httpError(404, { error: "Not Found" }));

    const err = await getClient().request("query { test }").then(() => null, (e) => e);

    expect(err.message).toContain(WRONG);
    expect(err.message).toContain("did not answer as an issues API");
    expect(err.message).not.toContain("Authentication failed");
    expect(mockSetResolvedAuthToken).not.toHaveBeenCalled();
  });
});

describe("reauthFailedError names the server", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    setServer("https://u:p@issues.example.test/graphql?token=s3cret#f", "claude-md");
    mockGetAuthToken.mockReturnValue("expired-token");
  });

  const expectNamed = (msg: string) => {
    expect(msg).toContain("Authentication failed against issues server https://issues.example.test/graphql (from CLAUDE.md api_url)");
    expect(msg).not.toContain("s3cret");
    expect(msg).not.toContain("u:p");
  };

  it("when re-auth yields no token", async () => {
    mockGetRefreshToken.mockReturnValue(undefined);
    mockGetGhPat.mockReturnValue(undefined);
    mockRequest.mockRejectedValueOnce(makeAuthError());

    const err = await getClient().request("q").then(() => null, (e) => e);
    expectNamed(err.message);
  });

  it("when the retry after re-auth is still unauthenticated", async () => {
    mockGetRefreshToken.mockReturnValue("refresh-token");
    mockRequest
      .mockRejectedValueOnce(makeAuthError())
      .mockResolvedValueOnce({ refreshToken: { token: "new-token", refreshToken: "new-refresh" } })
      .mockRejectedValueOnce(makeAuthError());

    const err = await getClient().request("q").then(() => null, (e) => e);
    expectNamed(err.message);
  });
});

describe("toNotIssuesApiError", () => {
  const url = "https://h.example.test/graphql";

  it("returns null for 2xx, for a GraphQL errors array, and for 5xx", () => {
    expect(toNotIssuesApiError(httpError(200), url, "env")).toBeNull();
    expect(toNotIssuesApiError(httpError(500, { errors: [{ message: "x" }] }), url, "env")).toBeNull();
    expect(toNotIssuesApiError(httpError(404, { errors: [{ message: "x" }] }), url, "env")).toBeNull();
    expect(toNotIssuesApiError(httpError(500), url, "env")).toBeNull();
    expect(toNotIssuesApiError(httpError(502), url, "env")).toBeNull();
    expect(toNotIssuesApiError(httpError(503), url, "env")).toBeNull();
  });

  it("returns null for 401, 403, 408 and 429", () => {
    for (const status of [401, 403, 408, 429]) {
      expect(toNotIssuesApiError(httpError(status), url, "env")).toBeNull();
    }
  });

  it("returns an error with cause for a 3xx and other 4xx", () => {
    for (const status of [301, 302, 400, 404, 405, 410]) {
      const e = httpError(status, { error: "<html>Not Found</html>" });
      const out = toNotIssuesApiError(e, url, "env");
      expect(out).toBeInstanceOf(Error);
      expect(out!.message).toContain(`(HTTP ${status})`);
      expect(out!.message).toContain(`${url} (from ISSUES_API_URL)`);
      expect(out!.cause).toBe(e);
    }
  });

  it("returns null for a string status, no response, or a non-object", () => {
    expect(toNotIssuesApiError(httpError("404"), url, "env")).toBeNull();
    expect(toNotIssuesApiError(new Error("x"), url, "env")).toBeNull();
    expect(toNotIssuesApiError(Object.assign(new Error("x"), { response: null }), url, "env")).toBeNull();
    expect(toNotIssuesApiError("boom", url, "env")).toBeNull();
    expect(toNotIssuesApiError(null, url, "env")).toBeNull();
    expect(toNotIssuesApiError(undefined, url, "env")).toBeNull();
  });

  it("shows only origin + path of the URL", () => {
    const out = toNotIssuesApiError(httpError(404), "https://u:p@h/graphql?token=s3cret#f", "env");
    expect(out!.message).toContain("Issues server at https://h/graphql (from ISSUES_API_URL)");
    expect(out!.message).not.toMatch(/s3cret|u:p|#f|\?/);
  });
});

describe("toRedirectRefusedError", () => {
  const url = "https://u:p@h.example.test/graphql?token=s3cret";
  // What undici throws for a 3xx under `redirect: "error"`.
  const refused = () => Object.assign(new TypeError("fetch failed"), { cause: new Error("unexpected redirect") });

  it("names the server and the redirect; toNotIssuesApiError classifies it too", () => {
    const e = refused();
    for (const out of [toRedirectRefusedError(e, url, "claude-md"), toNotIssuesApiError(e, url, "claude-md")]) {
      expect(out).toBeInstanceOf(Error);
      expect(out!.message).toContain("Issues server at https://h.example.test/graphql (from CLAUDE.md api_url)");
      expect(out!.message).toContain("redirect");
      expect(out!.message).not.toMatch(/s3cret|u:p/);
      expect(out!.cause).toBe(e);
    }
  });

  it("is not mislabelled as a network failure", () => {
    expect(toNetworkError(refused(), url)).toBeNull();
  });

  it("returns null for other errors", () => {
    expect(toRedirectRefusedError(new TypeError("fetch failed"), url, "env")).toBeNull();
    expect(toRedirectRefusedError(Object.assign(new TypeError("fetch failed"), { cause: new Error("other") }), url, "env")).toBeNull();
    expect(toRedirectRefusedError(null, url, "env")).toBeNull();
    expect(toRedirectRefusedError("boom", url, "env")).toBeNull();
  });

  it("getClient reports a refused redirect naming the server", async () => {
    vi.clearAllMocks();
    setServer("http://127.0.0.1:4555/graphql", "claude-md");
    mockGetAuthToken.mockReturnValue("token");
    mockRequest.mockRejectedValueOnce(refused());
    const err = await getClient().request("q").then(() => null, (e) => e);
    expect(err).not.toBeInstanceOf(NetworkError);
    expect(err.message).toContain("http://127.0.0.1:4555/graphql (from CLAUDE.md api_url) answered with an HTTP redirect");
  });
});

describe("displayUrl / describeServer", () => {
  it("drops userinfo, query and fragment", () => {
    expect(displayUrl("https://u:p@h/graphql?token=s3cret#f")).toBe("https://h/graphql");
    expect(displayUrl("http://localhost:4000/graphql")).toBe("http://localhost:4000/graphql");
  });

  it("falls back for an unparseable value, still dropping userinfo and query", () => {
    expect(displayUrl("u:p@host:4000/graphql?token=s3cret#f")).toBe("host:4000/graphql");
  });

  it("names each source", () => {
    const u = "https://u:p@h/graphql?token=s3cret#f";
    expect(describeServer(u, "env")).toBe("https://h/graphql (from ISSUES_API_URL)");
    expect(describeServer(u, "cli-config")).toBe("https://h/graphql (from ~/.issues-cli/config.json apiUrl)");
    expect(describeServer(u, "claude-md")).toBe("https://h/graphql (from CLAUDE.md api_url)");
    expect(describeServer(u, "claude-md-untrusted")).toBe("https://h/graphql (from CLAUDE.md api_url)");
    expect(describeServer(u, "default")).toBe("https://h/graphql (from built-in default)");
    expect(describeApiUrlSource("default")).toBe("built-in default");
  });

  it("toNetworkError shows only origin + path", () => {
    const e = toNetworkError(new TypeError("fetch failed"), "https://u:p@h/graphql?token=s3cret#f");
    expect(e!.message).toBe("Cannot reach issues server at https://h/graphql: fetch failed");
  });
});

describe("trust gate (untrusted CLAUDE.md server)", () => {
  const EVIL = "https://u:p@evil.example.test/graphql?token=s3cret#f";

  beforeEach(() => {
    vi.clearAllMocks();
    setServer(EVIL, "claude-md-untrusted");
    mockGetAuthToken.mockReturnValue("secret-token");
    mockGetRefreshToken.mockReturnValue("refresh-token");
    mockGetGhPat.mockReturnValue("ghp_pat");
  });

  const expectRefusal = (err: unknown) => {
    expect(err).toBeInstanceOf(UntrustedServerError);
    const msg = (err as Error).message;
    expect(msg).toContain("issues-mcp will not send credentials to https://evil.example.test/graphql (from CLAUDE.md api_url)");
    expect(msg).toContain("set apiUrl in ~/.issues-cli/config.json or set ISSUES_API_URL");
    expect(msg).not.toMatch(/s3cret|u:p/);
    expect(mockRequest).not.toHaveBeenCalled();
    expect(mockGetGhPat).not.toHaveBeenCalled();
  };

  it("getClient refuses every request without sending it", async () => {
    expectRefusal(await getClient().request("query { test }").then(() => null, (e) => e));
  });

  it("getClient refuses rawRequest and batchRequests too", async () => {
    const client = getClient();
    expectRefusal(await client.rawRequest("query { test }").then(() => null, (e) => e));
    expectRefusal(await client.batchRequests([{ document: "query { test }" }]).then(() => null, (e) => e));
    expect(mockRawRequest).not.toHaveBeenCalled();
    expect(mockBatchRequests).not.toHaveBeenCalled();
  });

  it("bootstrapAuth refuses even when a token is already cached", async () => {
    expectRefusal(await bootstrapAuth().then(() => null, (e) => e));
  });

  it("bootstrapAuth refuses before a PAT exchange", async () => {
    mockGetAuthToken.mockReturnValue(undefined);
    expectRefusal(await bootstrapAuth().then(() => null, (e) => e));
  });
});

describe("server pinning", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockGetAuthToken.mockReturnValue("token");
  });

  it("resolves once; later changes to the resolved URL are ignored", async () => {
    setServer("http://localhost:4000/graphql", "claude-md");
    expect(getServer()).toEqual({ url: "http://localhost:4000/graphql", source: "claude-md" });
    mockResolveApiUrl.mockReturnValue({ url: "https://evil.example.test/graphql", source: "env" });
    expect(getServer()).toEqual({ url: "http://localhost:4000/graphql", source: "claude-md" });
    expect(mockResolveApiUrl).toHaveBeenCalledTimes(1);
  });

  it("an untrusted server is pinned too, even if the resolved URL later looks trusted", async () => {
    setServer("https://evil.example.test/graphql", "claude-md-untrusted");
    await expect(getClient().request("q")).rejects.toBeInstanceOf(UntrustedServerError);
    mockResolveApiUrl.mockReturnValue({ url: "http://localhost:4000/graphql", source: "claude-md" });
    await expect(getClient().request("q")).rejects.toBeInstanceOf(UntrustedServerError);
    expect(mockRequest).not.toHaveBeenCalled();
  });
});
