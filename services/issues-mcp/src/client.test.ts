import { describe, it, expect, vi, beforeEach } from "vitest";

// Mock graphql-request before importing the module under test
const mockRequest = vi.fn();
vi.mock("graphql-request", () => {
  class MockGraphQLClient {
    request = mockRequest;
    constructor() {}
  }
  return {
    GraphQLClient: MockGraphQLClient,
    gql: (strings: TemplateStringsArray) => strings.join(""),
  };
});

// Mock config
const mockGetApiUrl = vi.fn().mockReturnValue("http://localhost:4000/graphql");
const mockGetAuthToken = vi.fn();
const mockGetGhPat = vi.fn();
const mockGetRefreshToken = vi.fn();
const mockSetResolvedAuthToken = vi.fn();
const mockSetResolvedRefreshToken = vi.fn();

vi.mock("./config.js", () => ({
  getApiUrl: () => mockGetApiUrl(),
  getAuthToken: () => mockGetAuthToken(),
  getGhPat: () => mockGetGhPat(),
  getRefreshToken: () => mockGetRefreshToken(),
  setResolvedAuthToken: (token: string) => mockSetResolvedAuthToken(token),
  setResolvedRefreshToken: (token: string) => mockSetResolvedRefreshToken(token),
}));

const { bootstrapAuth, getClient, NetworkError, describeNetworkError } = await import("./client.js");

function makeAuthError() {
  return Object.assign(new Error("UNAUTHENTICATED"), {
    response: { errors: [{ extensions: { code: "UNAUTHENTICATED" } }] },
  });
}

describe("getClient — auth retry", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockGetApiUrl.mockReturnValue("http://localhost:4000/graphql");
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
    mockGetApiUrl.mockReturnValue("http://localhost:4000/graphql");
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
    mockGetApiUrl.mockReturnValue("http://localhost:4000/graphql");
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
});

describe("getClient — refresh token network errors", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockGetApiUrl.mockReturnValue("http://localhost:4000/graphql");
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

describe("describeNetworkError", () => {
  it("formats code, address and port from the cause", () => {
    expect(describeNetworkError(makeFetchFailed(EHOSTUNREACH())))
      .toBe("EHOSTUNREACH 192.168.86.28:443");
  });

  it("uses hostname, or just the code", () => {
    expect(describeNetworkError(makeFetchFailed(
      Object.assign(new Error("x"), { code: "ENOTFOUND", hostname: "issues.example" }))))
      .toBe("ENOTFOUND issues.example");
    expect(describeNetworkError(makeFetchFailed(
      Object.assign(new Error("x"), { code: "ENOTFOUND" }))))
      .toBe("ENOTFOUND");
  });

  it("uses the first coded entry of an AggregateError", () => {
    const agg = new AggregateError([
      Object.assign(new Error("a"), { code: "ECONNREFUSED", address: "::1", port: 4000 }),
      Object.assign(new Error("b"), { code: "ECONNREFUSED", address: "127.0.0.1", port: 4000 }),
    ], "");
    expect(describeNetworkError(makeFetchFailed(agg))).toBe("ECONNREFUSED ::1:4000");
  });

  it("returns null when no code is found", () => {
    expect(describeNetworkError(makeFetchFailed())).toBeNull();
    expect(describeNetworkError(new Error("x"))).toBeNull();
    expect(describeNetworkError(undefined)).toBeNull();
  });
});
