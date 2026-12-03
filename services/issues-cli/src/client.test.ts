import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { inspect } from "node:util";

// Mock graphql-request before importing the module under test
const mockRequest = vi.fn();
// One entry per request: the Authorization header of the GraphQLClient that sent it.
const sentWith: Array<{ auth: string | undefined; doc: unknown }> = [];
vi.mock("graphql-request", () => {
  class MockGraphQLClient {
    auth: string | undefined;
    constructor(_url?: string, opts?: { headers?: Record<string, string> }) {
      this.auth = opts?.headers?.["Authorization"];
    }
    request = (...args: unknown[]) => {
      sentWith.push({ auth: this.auth, doc: args[0] });
      return mockRequest(...args);
    };
  }
  return {
    GraphQLClient: MockGraphQLClient,
    gql: (strings: TemplateStringsArray) => strings.join(""),
  };
});

// Mock config
const mockGetApiUrl = vi.fn().mockReturnValue("http://localhost:4000");
const mockGetAuthToken = vi.fn();
const mockGetRefreshToken = vi.fn();
const mockSetAuthTokens = vi.fn();

const mockWithAuthLock = vi.fn(<T>(fn: () => Promise<T>) => fn());
// auth.json's access token (no env override). Defaults to tracking getAuthToken.
const mockGetStoredAuthToken = vi.fn(() => mockGetAuthToken());

vi.mock("./config.js", () => ({
  getApiUrl: () => mockGetApiUrl(),
  getAuthToken: () => mockGetAuthToken(),
  getStoredAuthToken: () => mockGetStoredAuthToken(),
  getRefreshToken: () => mockGetRefreshToken(),
  setAuthTokens: (...args: unknown[]) => mockSetAuthTokens(...args),
  withAuthLock: <T>(fn: () => Promise<T>) => mockWithAuthLock(fn),
}));

const { getClient, isAuthError, is429Error, getRetryAfterMs, RefreshFailedError } =
  (await import("./client.js")) as typeof import("./client.js") & { RefreshFailedError: any };

const isRefreshDoc = (doc: unknown) => typeof doc === "string" && doc.includes("RefreshToken");

function makeJwt(expOffsetSec: number | null): string {
  const b64 = (o: unknown) => Buffer.from(JSON.stringify(o)).toString("base64url");
  const payload = expOffsetSec === null ? { sub: "u1" } : { sub: "u1", exp: Math.floor(Date.now() / 1000) + expOffsetSec };
  return `${b64({ alg: "HS256", typ: "JWT" })}.${b64(payload)}.sig`;
}

const refreshOk = {
  refreshToken: { token: "new-access", refreshToken: "new-refresh", user: { id: "1", login: "t" } },
};

function makeAuthError() {
  return {
    response: {
      errors: [{ message: "Authentication required", extensions: { code: "UNAUTHENTICATED" } }],
    },
  };
}

function makeNonAuthError() {
  return {
    response: {
      errors: [{ message: "Not found", extensions: { code: "NOT_FOUND" } }],
    },
  };
}

function make429Error(retryAfter?: number) {
  return {
    response: {
      status: 429,
      errors: [{
        message: "Too many requests",
        extensions: {
          code: "TOO_MANY_REQUESTS",
          ...(retryAfter !== undefined ? { retryAfter } : {}),
        },
      }],
    },
  };
}

describe("isAuthError", () => {
  it("returns true for UNAUTHENTICATED error", () => {
    expect(isAuthError(makeAuthError())).toBe(true);
  });

  it("returns false for non-auth GraphQL error", () => {
    expect(isAuthError(makeNonAuthError())).toBe(false);
  });

  it("returns false for null", () => {
    expect(isAuthError(null)).toBe(false);
  });

  it("returns false for plain Error", () => {
    expect(isAuthError(new Error("something"))).toBe(false);
  });

  it("returns false for error with empty errors array", () => {
    expect(isAuthError({ response: { errors: [] } })).toBe(false);
  });

  it("returns false for error with no response", () => {
    expect(isAuthError({ message: "network error" })).toBe(false);
  });
});

describe("is429Error", () => {
  it("returns true for error with status 429", () => {
    expect(is429Error(make429Error())).toBe(true);
  });

  it("returns true for error with TOO_MANY_REQUESTS code (no status)", () => {
    const err = {
      response: {
        errors: [{ message: "Too many requests", extensions: { code: "TOO_MANY_REQUESTS" } }],
      },
    };
    expect(is429Error(err)).toBe(true);
  });

  it("returns false for non-429 errors", () => {
    expect(is429Error(makeNonAuthError())).toBe(false);
  });

  it("returns false for null", () => {
    expect(is429Error(null)).toBe(false);
  });

  it("returns false for plain Error", () => {
    expect(is429Error(new Error("something"))).toBe(false);
  });
});

describe("getRetryAfterMs", () => {
  it("returns milliseconds from retryAfter extension", () => {
    expect(getRetryAfterMs(make429Error(5))).toBe(5000);
  });

  it("returns null when no retryAfter present", () => {
    expect(getRetryAfterMs(make429Error())).toBe(null);
  });

  it("returns null for non-positive retryAfter", () => {
    expect(getRetryAfterMs(make429Error(0))).toBe(null);
    expect(getRetryAfterMs(make429Error(-1))).toBe(null);
  });

  it("caps retryAfter at 30 seconds", () => {
    expect(getRetryAfterMs(make429Error(60))).toBe(30000);
    expect(getRetryAfterMs(make429Error(300))).toBe(30000);
  });
});

describe("getClient", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockGetApiUrl.mockReturnValue("http://localhost:4000");
  });

  it("returns data on successful request", async () => {
    mockGetAuthToken.mockReturnValue("valid-token");
    mockRequest.mockResolvedValue({ data: "success" });

    const client = getClient();
    const result = await client.request("query { me { id } }");

    expect(result).toEqual({ data: "success" });
  });

  it("throws non-auth errors without attempting refresh", async () => {
    mockGetAuthToken.mockReturnValue("valid-token");
    mockGetRefreshToken.mockReturnValue("refresh-token");
    mockRequest.mockRejectedValue(makeNonAuthError());

    const client = getClient();
    await expect(client.request("query { me { id } }")).rejects.toEqual(makeNonAuthError());
    expect(mockSetAuthTokens).not.toHaveBeenCalled();
  });

  it("refreshes token and retries on auth error", async () => {
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue("valid-refresh");

    // First call fails with auth error, refresh succeeds, retry succeeds
    mockRequest
      .mockRejectedValueOnce(makeAuthError())
      .mockResolvedValueOnce({
        refreshToken: {
          token: "new-access",
          refreshToken: "new-refresh",
          user: { id: "1", login: "test" },
        },
      })
      .mockResolvedValueOnce({ data: "retry-success" });

    const client = getClient();
    const result = await client.request("query { me { id } }");

    expect(result).toEqual({ data: "retry-success" });
    expect(mockSetAuthTokens).toHaveBeenCalledWith("new-access", "new-refresh");
  });

  it("throws original error when no refresh token available", async () => {
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue(undefined);

    const authError = makeAuthError();
    mockRequest.mockRejectedValue(authError);

    const client = getClient();
    await expect(client.request("query { me { id } }")).rejects.toEqual(authError);
    expect(mockSetAuthTokens).not.toHaveBeenCalled();
  });

  it("works with no initial auth token (unauthenticated client)", async () => {
    mockGetAuthToken.mockReturnValue(undefined);
    mockRequest.mockResolvedValue({ data: "public" });

    const client = getClient();
    const result = await client.request("query { publicField }");

    expect(result).toEqual({ data: "public" });
  });

  it("throws RefreshFailedError when the refresh mutation fails with a network error", async () => {
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue("expired-refresh");

    const netErr = Object.assign(new TypeError("fetch failed"), {
      cause: { code: "ECONNRESET", address: "10.0.0.1", port: 443 },
    });
    mockRequest
      .mockRejectedValueOnce(makeAuthError())
      .mockRejectedValueOnce(netErr);

    const client = getClient();
    const err = await client.request("query { me { id } }").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(RefreshFailedError);
    expect((err as Error).name).toBe("RefreshFailedError");
    expect((err as Error).message).toBe("refresh failed: fetch failed (ECONNRESET 10.0.0.1:443)");
    expect((err as Error).cause).toBe(netErr);
    expect(mockSetAuthTokens).not.toHaveBeenCalled();
  });

  it("retries on 429 and succeeds on second attempt", async () => {
    mockGetAuthToken.mockReturnValue("valid-token");
    mockRequest
      .mockRejectedValueOnce(make429Error())
      .mockResolvedValueOnce({ data: "success-after-retry" });

    vi.useFakeTimers();
    const client = getClient();
    const promise = client.request("query { me { id } }");
    await vi.runAllTimersAsync();
    const result = await promise;
    vi.useRealTimers();

    expect(result).toEqual({ data: "success-after-retry" });
    expect(mockRequest).toHaveBeenCalledTimes(2);
  });

  it("retries up to MAX_RETRIES times on 429", async () => {
    mockGetAuthToken.mockReturnValue("valid-token");
    mockRequest
      .mockRejectedValueOnce(make429Error())
      .mockRejectedValueOnce(make429Error())
      .mockRejectedValueOnce(make429Error())
      .mockResolvedValueOnce({ data: "success-after-3-retries" });

    vi.useFakeTimers();
    const client = getClient();
    const promise = client.request("query { me { id } }");
    await vi.runAllTimersAsync();
    const result = await promise;
    vi.useRealTimers();

    expect(result).toEqual({ data: "success-after-3-retries" });
    expect(mockRequest).toHaveBeenCalledTimes(4);
  });

  it("throws after exhausting all retries on 429", async () => {
    mockGetAuthToken.mockReturnValue("valid-token");
    const rateLimitError = make429Error();
    mockRequest
      .mockRejectedValueOnce(rateLimitError)
      .mockRejectedValueOnce(rateLimitError)
      .mockRejectedValueOnce(rateLimitError)
      .mockRejectedValueOnce(rateLimitError);

    vi.useFakeTimers();
    const client = getClient();
    const rejectAssertion = expect(client.request("query { me { id } }")).rejects.toEqual(rateLimitError);
    await vi.runAllTimersAsync();
    await rejectAssertion;
    vi.useRealTimers();

    expect(mockRequest).toHaveBeenCalledTimes(4);
  });

  it("does not retry non-429 errors", async () => {
    mockGetAuthToken.mockReturnValue("valid-token");
    mockGetRefreshToken.mockReturnValue(undefined);
    const serverError = {
      response: {
        status: 500,
        errors: [{ message: "Internal server error", extensions: { code: "INTERNAL_ERROR" } }],
      },
    };
    mockRequest.mockRejectedValueOnce(serverError);

    const client = getClient();
    await expect(client.request("query { me { id } }")).rejects.toEqual(serverError);
    expect(mockRequest).toHaveBeenCalledTimes(1);
  });

  it("logs retry message to stderr", async () => {
    mockGetAuthToken.mockReturnValue("valid-token");
    mockRequest
      .mockRejectedValueOnce(make429Error())
      .mockResolvedValueOnce({ data: "ok" });

    const errorSpy = vi.spyOn(console, "error").mockImplementation(() => {});

    vi.useFakeTimers();
    const client = getClient();
    const promise = client.request("query { me { id } }");
    await vi.runAllTimersAsync();
    await promise;
    vi.useRealTimers();

    expect(errorSpy).toHaveBeenCalledWith(
      expect.stringContaining("Retrying in 1s")
    );

    errorSpy.mockRestore();
  });
});

// #766: several CLI processes share ~/.issues-cli/auth.json. Refresh tokens are
// single-use, so when two processes refresh at once the loser's token is already
// revoked. It must pick up the winner's tokens instead of reporting an expired session.
describe("getClient refresh races between processes (#766)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockRequest.mockReset();
    mockGetAuthToken.mockReset();
    mockGetRefreshToken.mockReset();
    mockSetAuthTokens.mockReset();
    mockGetStoredAuthToken.mockReset();
    mockGetStoredAuthToken.mockImplementation(() => mockGetAuthToken());
    mockGetApiUrl.mockReturnValue("http://localhost:4000");
  });

  it("recovers with the winner's tokens when its own refresh lost the race", async () => {
    // getClient reads "expired-token"; inside the refresh it still sees the old
    // pair; after its refresh is rejected the file holds the winner's pair.
    mockGetAuthToken
      .mockReturnValueOnce("expired-token")
      .mockReturnValueOnce("expired-token")
      .mockReturnValue("rotated-access");
    mockGetRefreshToken
      .mockReturnValueOnce("old-refresh")
      .mockReturnValue("rotated-refresh");

    mockRequest
      .mockRejectedValueOnce(makeAuthError()) // original call: access token expired
      .mockRejectedValueOnce(makeAuthError()) // refresh: token already revoked by the winner
      .mockResolvedValueOnce({ data: "after-race" }); // retry with winner's access token

    const client = getClient();
    await expect(client.request("query { me { id } }")).resolves.toEqual({ data: "after-race" });
    expect(mockSetAuthTokens).not.toHaveBeenCalled();
  });

  it("skips its own refresh when another process rotated while it waited for the lock", async () => {
    mockGetAuthToken
      .mockReturnValueOnce("expired-token")
      .mockReturnValue("rotated-access");
    mockGetRefreshToken.mockReturnValue("rotated-refresh");

    mockRequest
      .mockRejectedValueOnce(makeAuthError())
      .mockResolvedValueOnce({ data: "no-refresh-needed" });

    const client = getClient();
    await expect(client.request("query { me { id } }")).resolves.toEqual({ data: "no-refresh-needed" });
    // Exactly two requests: the failed call and the retry; no refresh mutation.
    expect(mockRequest).toHaveBeenCalledTimes(2);
    expect(mockSetAuthTokens).not.toHaveBeenCalled();
  });

  it("serializes the refresh through the cross-process auth lock", async () => {
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue("valid-refresh");
    mockRequest
      .mockRejectedValueOnce(makeAuthError())
      .mockResolvedValueOnce({
        refreshToken: { token: "new-access", refreshToken: "new-refresh", user: { id: "1", login: "t" } },
      })
      .mockResolvedValueOnce({ data: "ok" });

    const client = getClient();
    await client.request("query { me { id } }");
    expect(mockWithAuthLock).toHaveBeenCalledTimes(1);
    expect(mockSetAuthTokens).toHaveBeenCalledWith("new-access", "new-refresh");
  });

  it("does not retry a rejected ISSUES_AUTH_TOKEN as if another process had rotated it", async () => {
    // Env override: getAuthToken always returns the pinned env token; there is no shared stored token.
    mockGetAuthToken.mockReturnValue("env-token");
    mockGetStoredAuthToken.mockReturnValue(undefined);
    mockGetRefreshToken.mockReturnValue("env-refresh");
    const authError = makeAuthError();
    const apiCalls: Array<string | undefined> = [];
    let refreshes = 0;
    mockRequest.mockImplementation(async (doc: string) => {
      if (typeof doc === "string" && doc.includes("RefreshToken")) {
        refreshes++;
        if (refreshes === 1) {
          return { refreshToken: { token: "fresh-access", refreshToken: "fresh-refresh", user: { id: "1", login: "t" } } };
        }
        throw authError; // second refresh: env refresh token already used
      }
      apiCalls.push(doc);
      throw authError;
    });

    const client = getClient();
    await expect(client.request("query { me { id } }")).rejects.toEqual(authError);
    // One refresh succeeded, the retry was rejected, the second recovery tried a
    // real refresh (not the stale env token) and gave up.
    expect(refreshes).toBe(2);
    expect(apiCalls).toHaveLength(2);
  });

  it("gives up after bounded recovery attempts when the server keeps rejecting", async () => {
    // A stateful fake auth.json: setAuthTokens updates what later reads return.
    const file = { token: "expired-token", refreshToken: "valid-refresh" };
    mockGetAuthToken.mockImplementation(() => file.token);
    mockGetRefreshToken.mockImplementation(() => file.refreshToken);
    mockSetAuthTokens.mockImplementation((t: string, r: string) => {
      file.token = t;
      file.refreshToken = r;
    });
    const authError = makeAuthError();
    let n = 0;
    mockRequest.mockImplementation(async (doc: string) => {
      if (typeof doc === "string" && doc.includes("RefreshToken")) {
        n++;
        return { refreshToken: { token: `access-${n}`, refreshToken: `refresh-${n}`, user: { id: "1", login: "t" } } };
      }
      throw authError;
    });

    const client = getClient();
    await expect(client.request("query { me { id } }")).rejects.toEqual(authError);
    // Exactly MAX_AUTH_RECOVERIES (2) refreshes, then the original error.
    expect(n).toBe(2);
  });
});

// #812: a refresh that fails for a non-auth reason (network blip, 5xx) must not be
// reported as an expired session, and a server rejection must carry its reason.
describe("getClient refresh failure causes (#812)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockRequest.mockReset();
    mockGetAuthToken.mockReset();
    mockGetRefreshToken.mockReset();
    mockSetAuthTokens.mockReset();
    mockGetStoredAuthToken.mockReset();
    mockGetStoredAuthToken.mockImplementation(() => mockGetAuthToken());
    mockGetApiUrl.mockReturnValue("http://localhost:4000");
    sentWith.length = 0;
  });

  /** First (non-refresh) request gets `first`; the refresh mutation gets `refreshError`. */
  function failRefreshWith(refreshError: unknown, first: unknown = makeAuthError()) {
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue("some-refresh");
    mockRequest.mockImplementation(async (doc: unknown) => {
      if (isRefreshDoc(doc)) throw refreshError;
      throw first;
    });
  }

  const nonAuthCases: Array<[string, unknown, string]> = [
    [
      "network error",
      Object.assign(new TypeError("fetch failed"), { cause: { code: "ECONNRESET", address: "10.0.0.1", port: 443 } }),
      "refresh failed: fetch failed (ECONNRESET 10.0.0.1:443)",
    ],
    [
      "network error whose message already names the code",
      Object.assign(new Error("connect ECONNREFUSED 1.2.3.4:443"), {
        cause: { code: "ECONNREFUSED", address: "1.2.3.4", port: 443 },
      }),
      "refresh failed: connect ECONNREFUSED 1.2.3.4:443",
    ],
    ["HTTP 5xx", { response: { status: 502 } }, "refresh failed: HTTP 502"],
    // The issues server never sends a bare 403 (it answers with GraphQL errors),
    // so one comes from a proxy or captive portal: not a verdict on the session.
    ["bare HTTP 403", { response: { status: 403 } }, "refresh failed: HTTP 403"],
    ["HTTP 429", { response: { status: 429 } }, "refresh failed: rate limited (HTTP 429)"],
    [
      "TOO_MANY_REQUESTS code",
      { response: { status: 200, errors: [{ message: "slow down", extensions: { code: "TOO_MANY_REQUESTS" } }] } },
      "refresh failed: rate limited (HTTP 429)",
    ],
    [
      "GraphQL error with a non-auth code",
      {
        response: {
          status: 200,
          errors: [{ message: "Token refresh failed", extensions: { code: "INTERNAL_SERVER_ERROR" } }],
        },
      },
      "refresh failed: Token refresh failed (INTERNAL_SERVER_ERROR)",
    ],
  ];

  it.each(nonAuthCases)("rejects with RefreshFailedError on %s", async (_name, refreshError, message) => {
    failRefreshWith(refreshError);
    // 429 on the refresh must not trigger the backoff loop of the outer request.
    vi.useFakeTimers();
    const client = getClient();
    const result = client.request("query { me { id } }").catch((e: unknown) => e);
    await vi.runAllTimersAsync();
    const err = await result;
    vi.useRealTimers();

    expect(err).toBeInstanceOf(RefreshFailedError);
    expect((err as Error).name).toBe("RefreshFailedError");
    expect((err as Error).message).toBe(message);
    expect((err as Error).cause).toBe(refreshError);
    expect(isAuthError(err)).toBe(false);
    expect(mockSetAuthTokens).not.toHaveBeenCalled();
  });

  it("rethrows the original auth error with the server's reason when the refresh is rejected (UNAUTHENTICATED)", async () => {
    const authError = makeAuthError();
    failRefreshWith(
      { response: { errors: [{ message: "Invalid or revoked refresh token", extensions: { code: "UNAUTHENTICATED" } }] } },
      authError,
    );

    const client = getClient();
    const err = await client.request("query { me { id } }").catch((e: unknown) => e);
    expect(err).toBe(authError);
    expect(isAuthError(err)).toBe(true);
    expect((err as { refreshRejection?: string }).refreshRejection).toBe("Invalid or revoked refresh token");
    expect(mockSetAuthTokens).not.toHaveBeenCalled();
  });

  it("rethrows the original auth error when the refresh gets a bare HTTP 401", async () => {
    const authError = makeAuthError();
    failRefreshWith({ response: { status: 401 } }, authError);

    const client = getClient();
    const err = await client.request("query { me { id } }").catch((e: unknown) => e);
    expect(err).toBe(authError);
    expect(isAuthError(err)).toBe(true);
    expect((err as { refreshRejection?: string }).refreshRejection).toBe("HTTP 401");
  });

  it("uses the token another process stored when its own refresh failed with a network error", async () => {
    const file = { token: "expired-token" };
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetStoredAuthToken.mockImplementation(() => file.token);
    mockGetRefreshToken.mockReturnValue("old-refresh");
    mockRequest.mockImplementation(async (doc: unknown) => {
      if (isRefreshDoc(doc)) {
        file.token = "rotated-access"; // the other process wins while ours is in flight
        throw new TypeError("fetch failed");
      }
      if (sentWith[sentWith.length - 1].auth === "Bearer rotated-access") return { data: "ok" };
      throw makeAuthError();
    });

    const client = getClient();
    await expect(client.request("query { me { id } }")).resolves.toEqual({ data: "ok" });
    expect(mockSetAuthTokens).not.toHaveBeenCalled();
  });

  it("uses the token another process stored when its refresh was rejected", async () => {
    const file = { token: "expired-token" };
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetStoredAuthToken.mockImplementation(() => file.token);
    mockGetRefreshToken.mockReturnValue("old-refresh");
    mockRequest.mockImplementation(async (doc: unknown) => {
      if (isRefreshDoc(doc)) {
        file.token = "rotated-access";
        throw { response: { errors: [{ message: "revoked", extensions: { code: "UNAUTHENTICATED" } }] } };
      }
      if (sentWith[sentWith.length - 1].auth === "Bearer rotated-access") return { data: "ok" };
      throw makeAuthError();
    });

    const client = getClient();
    await expect(client.request("query { me { id } }")).resolves.toEqual({ data: "ok" });
  });
});

describe("getClient early refresh of an expiring access token (#812)", () => {
  const savedEnv = process.env.ISSUES_AUTH_TOKEN;

  beforeEach(() => {
    vi.clearAllMocks();
    mockRequest.mockReset();
    mockGetAuthToken.mockReset();
    mockGetRefreshToken.mockReset();
    mockSetAuthTokens.mockReset();
    mockGetStoredAuthToken.mockReset();
    mockGetStoredAuthToken.mockImplementation(() => mockGetAuthToken());
    mockGetApiUrl.mockReturnValue("http://localhost:4000");
    sentWith.length = 0;
    delete process.env.ISSUES_AUTH_TOKEN;
  });

  afterEach(() => {
    if (savedEnv === undefined) delete process.env.ISSUES_AUTH_TOKEN;
    else process.env.ISSUES_AUTH_TOKEN = savedEnv;
  });

  const apiCalls = () => sentWith.filter((c) => !isRefreshDoc(c.doc));
  const refreshCalls = () => sentWith.filter((c) => isRefreshDoc(c.doc));

  function serverAccepting(token: string) {
    mockRequest.mockImplementation(async (doc: unknown) => {
      if (isRefreshDoc(doc)) return refreshOk;
      if (sentWith[sentWith.length - 1].auth === `Bearer ${token}`) return { data: "ok" };
      throw makeAuthError();
    });
  }

  it.each([
    ["expires in 30 s", 30],
    ["already expired", -120],
  ])("refreshes first and sends the request with the new token when the token %s", async (_n, offset) => {
    const old = makeJwt(offset);
    mockGetAuthToken.mockReturnValue(old);
    mockGetRefreshToken.mockReturnValue("valid-refresh");
    serverAccepting("new-access");

    const client = getClient();
    await expect(client.request("query { me { id } }")).resolves.toEqual({ data: "ok" });

    expect(mockSetAuthTokens).toHaveBeenCalledWith("new-access", "new-refresh");
    expect(refreshCalls()).toHaveLength(1);
    // No round trip with the stale token: the only API request used the new one.
    expect(apiCalls()).toHaveLength(1);
    expect(apiCalls()[0].auth).toBe("Bearer new-access");
  });

  it("does not refresh a token that is 10 minutes from expiry", async () => {
    const tok = makeJwt(600);
    mockGetAuthToken.mockReturnValue(tok);
    mockGetRefreshToken.mockReturnValue("valid-refresh");
    serverAccepting(tok);

    const client = getClient();
    await client.request("query { me { id } }");
    expect(refreshCalls()).toHaveLength(0);
    expect(apiCalls()[0].auth).toBe(`Bearer ${tok}`);
  });

  it("uses a token with no decodable exp as is", async () => {
    mockGetAuthToken.mockReturnValue("valid-token");
    mockGetRefreshToken.mockReturnValue("valid-refresh");
    serverAccepting("valid-token");

    const client = getClient();
    await client.request("query { me { id } }");
    expect(refreshCalls()).toHaveLength(0);

    sentWith.length = 0;
    const jwtNoExp = makeJwt(null);
    mockGetAuthToken.mockReturnValue(jwtNoExp);
    serverAccepting(jwtNoExp);
    await getClient().request("query { me { id } }");
    expect(refreshCalls()).toHaveLength(0);
  });

  it("does not refresh early when ISSUES_AUTH_TOKEN is set", async () => {
    process.env.ISSUES_AUTH_TOKEN = "env-token";
    const expired = makeJwt(-120);
    mockGetAuthToken.mockReturnValue(expired);
    mockGetStoredAuthToken.mockReturnValue(undefined);
    mockGetRefreshToken.mockReturnValue("valid-refresh");
    serverAccepting(expired);

    const client = getClient();
    await client.request("query { me { id } }");
    expect(refreshCalls()).toHaveLength(0);
  });

  it("does not refresh early without a refresh token", async () => {
    const expired = makeJwt(-120);
    mockGetAuthToken.mockReturnValue(expired);
    mockGetRefreshToken.mockReturnValue(undefined);
    serverAccepting(expired);

    const client = getClient();
    await client.request("query { me { id } }");
    expect(refreshCalls()).toHaveLength(0);
    expect(apiCalls()[0].auth).toBe(`Bearer ${expired}`);
  });

  it.each([
    ["network error", new TypeError("fetch failed")],
    ["HTTP 502", { response: { status: 502 } }],
    [
      "rejected refresh token",
      { response: { errors: [{ message: "revoked", extensions: { code: "UNAUTHENTICATED" } }] } },
    ],
  ])("still sends the request with the current token when the early refresh fails (%s), and tries only once per client", async (_n, refreshError) => {
    const old = makeJwt(-120);
    mockGetAuthToken.mockReturnValue(old);
    mockGetRefreshToken.mockReturnValue("valid-refresh");
    mockRequest.mockImplementation(async (doc: unknown) => {
      if (isRefreshDoc(doc)) throw refreshError;
      return { data: "ok" };
    });

    const client = getClient();
    await expect(client.request("query { me { id } }")).resolves.toEqual({ data: "ok" });
    await expect(client.request("query { me { id } }")).resolves.toEqual({ data: "ok" });

    expect(refreshCalls()).toHaveLength(1);
    expect(apiCalls()).toHaveLength(2);
    expect(apiCalls()[0].auth).toBe(`Bearer ${old}`);
    expect(mockSetAuthTokens).not.toHaveBeenCalled();
  });

  it("refreshes at most once per client even across successful requests", async () => {
    mockGetAuthToken.mockReturnValue(makeJwt(-120));
    mockGetRefreshToken.mockReturnValue("valid-refresh");
    serverAccepting("new-access");

    const client = getClient();
    await client.request("query { me { id } }");
    await client.request("query { me { id } }");
    expect(refreshCalls()).toHaveLength(1);
    expect(apiCalls().map((c) => c.auth)).toEqual(["Bearer new-access", "Bearer new-access"]);
  });
});

describe("getClient refresh outcomes beyond the basic causes (#812)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockRequest.mockReset();
    mockGetAuthToken.mockReset();
    mockGetRefreshToken.mockReset();
    mockSetAuthTokens.mockReset();
    mockGetStoredAuthToken.mockReset();
    mockGetStoredAuthToken.mockImplementation(() => mockGetAuthToken());
    mockGetApiUrl.mockReturnValue("http://localhost:4000");
    sentWith.length = 0;
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue("some-refresh");
  });

  it("treats a FORBIDDEN refresh (allowlist removal) as a rejection, not a refresh failure", async () => {
    const authError = makeAuthError();
    mockRequest.mockImplementation(async (doc: unknown) => {
      if (isRefreshDoc(doc)) {
        throw {
          response: {
            errors: [{ message: "User is not authorized to access this application", extensions: { code: "FORBIDDEN" } }],
          },
        };
      }
      throw authError;
    });

    const err = await getClient().request("query { me { id } }").catch((e: unknown) => e);
    expect(err).toBe(authError);
    expect((err as { refreshRejection?: string }).refreshRejection).toBe(
      "User is not authorized to access this application",
    );
  });

  it("names the HTTP status of a 5xx whose body carries GraphQL errors", async () => {
    mockRequest.mockImplementation(async (doc: unknown) => {
      if (isRefreshDoc(doc)) {
        throw { response: { status: 503, errors: [{ message: "Service unavailable", extensions: { code: "UNAVAILABLE" } }] } };
      }
      throw makeAuthError();
    });

    const err = await getClient().request("query { me { id } }").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(RefreshFailedError);
    expect((err as Error).message).toBe("refresh failed: HTTP 503: Service unavailable (UNAVAILABLE)");
  });

  it("still finishes the request with the new token when saving it fails, and warns what that means", async () => {
    mockSetAuthTokens.mockImplementation(() => {
      throw new Error("EACCES: permission denied\x1b[2J\n, open '/x/auth.json.tmp'");
    });
    mockRequest.mockImplementation(async (doc: unknown) => {
      if (isRefreshDoc(doc)) return refreshOk;
      if (sentWith[sentWith.length - 1].auth === "Bearer new-access") return { data: "ok" };
      throw makeAuthError();
    });
    const stderr = vi.spyOn(process.stderr, "write").mockImplementation(() => true);

    try {
      await expect(getClient().request("query { me { id } }")).resolves.toEqual({ data: "ok" });
      expect(stderr).toHaveBeenCalledTimes(1);
      const line = String(stderr.mock.calls[0][0]);
      expect(line).toMatch(
        /^issues: warning: could not save the refreshed tokens \(EACCES: permission denied , open '\/x\/auth\.json\.tmp'\)\. /,
      );
      expect(line).toContain("the stored refresh token is now revoked");
      expect(line).toContain("run `issues auth login`");
      expect(line).not.toContain("\x1b");
      expect(line.indexOf("\n")).toBe(line.length - 1);
    } finally {
      stderr.mockRestore();
    }
  });

  it("decodes the exp of a JWT and tolerates garbage", async () => {
    const { tokenExpiryMs } = await import("./client.js");
    const jwt = makeJwt(30);
    const exp = JSON.parse(Buffer.from(jwt.split(".")[1], "base64url").toString()).exp;
    expect(tokenExpiryMs(jwt)).toBe(exp * 1000);
    expect(tokenExpiryMs(makeJwt(null))).toBeNull();
    expect(tokenExpiryMs("not-a-jwt")).toBeNull();
    expect(tokenExpiryMs("a.!!!.c")).toBeNull();
    expect(tokenExpiryMs(`a.${Buffer.from('{"exp":"soon"}').toString("base64url")}.c`)).toBeNull();
    expect(tokenExpiryMs(`a.${Buffer.from("null").toString("base64url")}.c`)).toBeNull();
  });
});

// PR #896 review: server text is sanitized, the refresh token never reaches
// any output, and the save happens before anything else once the response is in.
describe("getClient refresh hardening (#812 review)", () => {
  const savedDebug = process.env.DEBUG;
  const savedEnvToken = process.env.ISSUES_AUTH_TOKEN;

  beforeEach(() => {
    vi.clearAllMocks();
    mockRequest.mockReset();
    mockGetAuthToken.mockReset();
    mockGetRefreshToken.mockReset();
    mockSetAuthTokens.mockReset();
    mockGetStoredAuthToken.mockReset();
    mockGetStoredAuthToken.mockImplementation(() => mockGetAuthToken());
    mockGetApiUrl.mockReturnValue("http://localhost:4000");
    sentWith.length = 0;
    delete process.env.DEBUG;
    delete process.env.ISSUES_AUTH_TOKEN;
  });

  afterEach(() => {
    if (savedDebug === undefined) delete process.env.DEBUG;
    else process.env.DEBUG = savedDebug;
    if (savedEnvToken === undefined) delete process.env.ISSUES_AUTH_TOKEN;
    else process.env.ISSUES_AUTH_TOKEN = savedEnvToken;
  });

  const apiCalls = () => sentWith.filter((c) => !isRefreshDoc(c.doc));
  const refreshCalls = () => sentWith.filter((c) => isRefreshDoc(c.doc));

  /** Refresh mutation throws `refreshError`; API requests answer per `api`. */
  function serve(refreshError: unknown, api: (auth: string | undefined) => unknown = () => { throw makeAuthError(); }) {
    mockRequest.mockImplementation(async (doc: unknown) => {
      if (isRefreshDoc(doc)) throw refreshError;
      return api(sentWith[sentWith.length - 1].auth);
    });
  }

  describe("server text", () => {
    beforeEach(() => {
      mockGetAuthToken.mockReturnValue("expired-token");
      mockGetRefreshToken.mockReturnValue("some-refresh");
    });

    it("sanitizes a rejection reason", async () => {
      const authError = makeAuthError();
      serve(
        {
          response: {
            errors: [{ message: "\x1b[31mrevoked\x1b[0m\n\u{202e}evil\x07  token", extensions: { code: "UNAUTHENTICATED" } }],
          },
        },
        () => { throw authError; },
      );

      const err = await getClient().request("query { me { id } }").catch((e: unknown) => e);
      expect(err).toBe(authError);
      expect((err as { refreshRejection?: string }).refreshRejection).toBe("revoked evil token");
    });

    it("sanitizes and caps a refresh failure", async () => {
      const long = "x".repeat(500);
      serve({
        response: {
          status: 200,
          errors: [{ message: `\x1b]8;;http://evil\x07click\x1b]8;;\x07 ${long}`, extensions: { code: "BOOM\x1b[2J" } }],
        },
      });

      const err = (await getClient().request("query { me { id } }").catch((e: unknown) => e)) as Error;
      expect(err).toBeInstanceOf(RefreshFailedError);
      expect(err.message).not.toMatch(/[\x00-\x1f\x7f-\x9f]/);
      expect(err.message).toMatch(/^refresh failed: click x+… \(BOOM\)$/);
      expect(Array.from(err.message).length).toBeLessThan(300);
    });

    it("reduces a non-JSON 2xx body that graphql-request put in the error message to a sanitized snippet", async () => {
      serve(new Error(`Invalid execution result: result is not object or array. \nGot:\n<html>\x1b[2J portal ${"z".repeat(300)}</html>`));

      const err = (await getClient().request("query { me { id } }").catch((e: unknown) => e)) as Error;
      expect(err.message).toMatch(
        /^refresh failed: unexpected response from the server \(not a GraphQL result\): <html> portal z+…$/,
      );
      expect(Array.from(err.message).length).toBeLessThan(170);
    });
  });

  it("never lets the refresh token reach the error, its cause, its stack or its inspection", async () => {
    const secret = "rt-SECRET-4f9c";
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue(secret);
    // What graphql-request throws for a proxy's 502 page: the message embeds the variables.
    const clientError = Object.assign(
      new Error(
        `GraphQL Error (Code: 502): ${JSON.stringify({
          response: { status: 502, body: "<html>Bad Gateway</html>" },
          request: { query: "mutation RefreshToken", variables: { refreshToken: secret } },
        })}`,
      ),
      {
        response: { status: 502, body: "<html>Bad Gateway</html>" },
        request: { query: "mutation RefreshToken", variables: { refreshToken: secret } },
      },
    );
    serve(clientError);

    const err = (await getClient().request("query { me { id } }").catch((e: unknown) => e)) as Error;

    expect(err).toBeInstanceOf(RefreshFailedError);
    expect(err.message).toBe("refresh failed: HTTP 502");
    expect(err.cause).toBe(clientError);
    // What Node prints for an uncaught or logged error, cause included.
    expect(inspect(err, { depth: 10 })).not.toContain(secret);
    expect(String(err.stack)).not.toContain(secret);
    expect(JSON.stringify(clientError.request)).not.toContain(secret);
  });

  describe("reusing the early refresh's outcome", () => {
    const old = makeJwt(-120);

    beforeEach(() => {
      mockGetAuthToken.mockReturnValue(old);
      mockGetRefreshToken.mockReturnValue("valid-refresh");
    });

    it("does not refresh again with a refresh token the early refresh saw rejected", async () => {
      const authError = makeAuthError();
      serve(
        { response: { errors: [{ message: "Invalid or revoked refresh token", extensions: { code: "UNAUTHENTICATED" } }] } },
        () => { throw authError; },
      );

      const err = await getClient().request("query { me { id } }").catch((e: unknown) => e);

      expect(err).toBe(authError);
      expect((err as { refreshRejection?: string }).refreshRejection).toBe("Invalid or revoked refresh token");
      expect(refreshCalls()).toHaveLength(1);
      expect(apiCalls()).toHaveLength(1);
    });

    // PR #896 round 2: the 401 shows the server is reachable again, so a failed early refresh is retried.
    it("refreshes again after a failed early refresh once the server answers 401", async () => {
      let refreshes = 0;
      mockRequest.mockImplementation(async (doc: unknown) => {
        if (isRefreshDoc(doc)) {
          refreshes++;
          if (refreshes === 1) throw { response: { status: 502 } };
          return refreshOk;
        }
        if (sentWith[sentWith.length - 1].auth === "Bearer new-access") return { data: "ok" };
        throw makeAuthError();
      });

      await expect(getClient().request("query { me { id } }")).resolves.toEqual({ data: "ok" });

      expect(refreshCalls()).toHaveLength(2);
      expect(apiCalls().map((c) => c.auth)).toEqual([`Bearer ${old}`, "Bearer new-access"]);
      expect(mockSetAuthTokens).toHaveBeenCalledWith("new-access", "new-refresh");
    });

    it("reports the second refresh's failure when that one fails too", async () => {
      let refreshes = 0;
      mockRequest.mockImplementation(async (doc: unknown) => {
        if (isRefreshDoc(doc)) {
          refreshes++;
          throw refreshes === 1 ? { response: { status: 502 } } : new TypeError("fetch failed");
        }
        throw makeAuthError();
      });

      const err = (await getClient().request("query { me { id } }").catch((e: unknown) => e)) as Error;

      expect(err).toBeInstanceOf(RefreshFailedError);
      expect(err.message).toBe("refresh failed: fetch failed");
      expect(refreshCalls()).toHaveLength(2);
      expect(apiCalls()).toHaveLength(1);
    });

    it("reports a rejection of the second refresh as an auth error", async () => {
      let refreshes = 0;
      const authError = makeAuthError();
      mockRequest.mockImplementation(async (doc: unknown) => {
        if (isRefreshDoc(doc)) {
          refreshes++;
          throw refreshes === 1
            ? { response: { status: 502 } }
            : { response: { errors: [{ message: "Invalid or revoked refresh token", extensions: { code: "UNAUTHENTICATED" } }] } };
        }
        throw authError;
      });

      const err = await getClient().request("query { me { id } }").catch((e: unknown) => e);

      expect(err).toBe(authError);
      expect((err as { refreshRejection?: string }).refreshRejection).toBe("Invalid or revoked refresh token");
      expect(refreshCalls()).toHaveLength(2);
    });

    it("uses a token another process stored after the early refresh failed", async () => {
      const file = { token: old };
      mockGetStoredAuthToken.mockImplementation(() => file.token);
      serve({ response: { status: 502 } }, (auth) => {
        if (auth === "Bearer rotated-access") return { data: "ok" };
        file.token = "rotated-access"; // another process refreshes meanwhile
        throw makeAuthError();
      });

      await expect(getClient().request("query { me { id } }")).resolves.toEqual({ data: "ok" });
      expect(refreshCalls()).toHaveLength(1);
      expect(apiCalls().map((c) => c.auth)).toEqual([`Bearer ${old}`, "Bearer rotated-access"]);
    });

    it("prints one sanitized line with DEBUG set, and nothing without it", async () => {
      serve({ response: { status: 200, errors: [{ message: "db\x1b[2J down", extensions: { code: "INTERNAL_SERVER_ERROR" } }] } }, () => ({ data: "ok" }));
      const stderr = vi.spyOn(process.stderr, "write").mockImplementation(() => true);
      try {
        await getClient().request("query { me { id } }");
        expect(stderr).not.toHaveBeenCalled();

        process.env.DEBUG = "1";
        await getClient().request("query { me { id } }");
        expect(stderr.mock.calls.map(([s]) => String(s))).toEqual([
          "issues: early token refresh: refresh failed: db down (INTERNAL_SERVER_ERROR); sending with the current token\n",
        ]);
      } finally {
        stderr.mockRestore();
      }
    });
  });

  describe("auth.json reads", () => {
    it("reads the refresh token once and auth.json's access token once for an early refresh", async () => {
      const tok = makeJwt(30);
      mockGetAuthToken.mockReturnValue(tok);
      mockGetStoredAuthToken.mockReturnValue(tok);
      mockGetRefreshToken.mockReturnValue("valid-refresh");
      mockRequest.mockImplementation(async (doc: unknown) => (isRefreshDoc(doc) ? refreshOk : { data: "ok" }));

      const client = getClient();
      await client.request("query { me { id } }");
      await client.request("query { me { id } }");

      expect(refreshCalls()).toHaveLength(1);
      expect(mockGetRefreshToken).toHaveBeenCalledTimes(1);
      expect(mockGetStoredAuthToken).toHaveBeenCalledTimes(1);
      expect(mockGetAuthToken).toHaveBeenCalledTimes(1); // getClient's own read
    });

    it("does not read the refresh token for a token far from expiry", async () => {
      mockGetAuthToken.mockReturnValue(makeJwt(600));
      mockRequest.mockResolvedValue({ data: "ok" });

      const client = getClient();
      for (let i = 0; i < 3; i++) await client.request("query { me { id } }");

      expect(mockGetRefreshToken).not.toHaveBeenCalled();
      expect(mockGetStoredAuthToken).not.toHaveBeenCalled();
    });
  });

  // AC: "a test kills the CLI right after the refresh response". A signal can
  // only be handled between event-loop callbacks (macrotasks). This proves the
  // save runs in the same microtask chain as the response: before any
  // macrotask, before the lock is released and before the retried request.
  it("saves the rotated pair before any other work once the refresh response resolves", async () => {
    mockGetAuthToken.mockReturnValue("expired-token");
    mockGetRefreshToken.mockReturnValue("valid-refresh");
    let releaseRefresh!: () => void;
    const refreshHeld = new Promise<void>((r) => (releaseRefresh = r));
    let lockReleased = false;
    mockWithAuthLock.mockImplementationOnce(async <T>(fn: () => Promise<T>) => {
      try {
        return await fn();
      } finally {
        lockReleased = true;
      }
    });
    mockRequest.mockImplementation(async (doc: unknown) => {
      if (isRefreshDoc(doc)) {
        await refreshHeld;
        return refreshOk;
      }
      if (sentWith[sentWith.length - 1].auth === "Bearer new-access") return { data: "ok" };
      throw makeAuthError();
    });
    let macrotaskRan = false;
    const atSave: Array<{ macrotaskRan: boolean; lockReleased: boolean; requestsSent: number }> = [];
    mockSetAuthTokens.mockImplementation(() => {
      atSave.push({ macrotaskRan, lockReleased, requestsSent: sentWith.length });
    });

    const result = getClient().request("query { me { id } }");
    await vi.waitFor(() => expect(refreshCalls()).toHaveLength(1));
    // Queued as the response arrives, like a signal handler would be.
    setImmediate(() => {
      macrotaskRan = true;
    });
    releaseRefresh();

    await expect(result).resolves.toEqual({ data: "ok" });
    expect(atSave).toEqual([{ macrotaskRan: false, lockReleased: false, requestsSent: 2 }]);
  });
});
