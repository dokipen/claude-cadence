import { describe, it, expect, vi, beforeEach, afterAll } from "vitest";

// Mock chalk to pass through strings without ANSI codes
vi.mock("chalk", () => ({
  default: {
    red: (s: string) => s,
    yellow: (s: string) => s,
  },
}));

// Mock client.js isAuthError and is429Error
const mockIsAuthError = vi.fn();
const mockIs429Error = vi.fn();
vi.mock("./client.js", async () => {
  // RefreshFailedError comes from the real module (undefined until #812 adds it),
  // so only the new tests below fail while it is missing.
  const actual = await vi.importActual<Record<string, unknown>>("./client.js");
  return {
    isAuthError: (...args: unknown[]) => mockIsAuthError(...args),
    is429Error: (...args: unknown[]) => mockIs429Error(...args),
    RefreshFailedError: actual.RefreshFailedError,
  };
});

const mockExit = vi.spyOn(process, "exit").mockImplementation(() => undefined as never);
const mockConsoleError = vi.spyOn(console, "error").mockImplementation(() => {});

// Dynamic import after mocks are hoisted
const { handleError } = await import("./errors.js");

describe("handleError", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockExit.mockImplementation(() => undefined as never);
    mockIs429Error.mockReturnValue(false);
  });

  afterAll(() => {
    mockExit.mockRestore();
    mockConsoleError.mockRestore();
  });

  it("shows re-auth hint for auth errors", () => {
    mockIsAuthError.mockReturnValue(true);
    const error = new Error("Authentication required");
    (error as any).response = { errors: [{ message: "Authentication required" }] };

    handleError(error);

    const output = mockConsoleError.mock.calls.map(([msg]) => msg).join("\n");
    expect(output).toContain("Authentication required");
    expect(output).toContain("issues auth login");
    expect(mockExit).toHaveBeenCalledWith(1);
  });

  it("does not show re-auth hint for non-auth errors", () => {
    mockIsAuthError.mockReturnValue(false);

    handleError(new Error("Something else"));

    const output = mockConsoleError.mock.calls.map(([msg]) => msg).join("\n");
    expect(output).not.toContain("issues auth login");
    expect(output).toContain("Something else");
    expect(mockExit).toHaveBeenCalledWith(1);
  });

  it("shows generic message for non-Error values", () => {
    mockIsAuthError.mockReturnValue(false);

    handleError("string error");

    const output = mockConsoleError.mock.calls.map(([msg]) => msg).join("\n");
    expect(output).toContain("An unexpected error occurred");
    expect(mockExit).toHaveBeenCalledWith(1);
  });

  it("shows GraphQL error messages for Error with response.errors", () => {
    mockIsAuthError.mockReturnValue(false);
    const error = new Error("request failed");
    (error as any).response = { errors: [{ message: "Not found" }, { message: "Invalid input" }] };

    handleError(error);

    const output = mockConsoleError.mock.calls.map(([msg]) => msg).join("\n");
    expect(output).toContain("Not found");
    expect(output).toContain("Invalid input");
  });

  it("shows error.message for Error without response.errors", () => {
    mockIsAuthError.mockReturnValue(false);

    handleError(new Error("Network timeout"));

    const output = mockConsoleError.mock.calls.map(([msg]) => msg).join("\n");
    expect(output).toContain("Network timeout");
  });

  it("shows clean rate-limit message for 429 errors", () => {
    mockIs429Error.mockReturnValue(true);
    mockIsAuthError.mockReturnValue(false);
    const error = new Error("rate limited");
    (error as any).response = { errors: [{ message: "Too Many Requests" }] };

    handleError(error);

    const output = mockConsoleError.mock.calls.map(([msg]) => msg).join("\n");
    expect(output).toContain("Rate limit exceeded after retries");
    expect(output).not.toContain("Too Many Requests");
    expect(mockExit).toHaveBeenCalledWith(1);
  });

  it("does not show rate-limit message for non-429 errors", () => {
    mockIs429Error.mockReturnValue(false);
    mockIsAuthError.mockReturnValue(false);

    handleError(new Error("Something else"));

    const output = mockConsoleError.mock.calls.map(([msg]) => msg).join("\n");
    expect(output).not.toContain("Rate limit");
    expect(mockExit).toHaveBeenCalledWith(1);
  });

  // #812: a failed refresh (network blip, 5xx) is not an expired session, and a
  // refresh the server rejected should say why.
  describe("refresh failures (#812)", () => {
    function output(): string {
      return mockConsoleError.mock.calls.map(([msg]) => msg).join("\n");
    }

    it("prints 'Error: refresh failed: <cause>' and no re-login hint for RefreshFailedError", async () => {
      const { RefreshFailedError } = (await import("./client.js")) as any;
      // Like the real isAuthError: a RefreshFailedError carries no UNAUTHENTICATED response.
      mockIsAuthError.mockReturnValue(false);
      const err = new RefreshFailedError(
        "refresh failed: fetch failed (ECONNRESET 10.0.0.1:443)",
        Object.assign(new TypeError("fetch failed"), { cause: { code: "ECONNRESET" } }),
      );

      handleError(err);

      expect(output()).toContain("Error: refresh failed: fetch failed (ECONNRESET 10.0.0.1:443)");
      expect(output()).not.toContain("Authentication required");
      expect(output()).not.toContain("session has expired");
      expect(mockExit).toHaveBeenCalledWith(1);
    });

    it("does not repeat the network cause suffix on a RefreshFailedError", async () => {
      const { RefreshFailedError } = (await import("./client.js")) as any;
      mockIsAuthError.mockReturnValue(false);
      handleError(new RefreshFailedError("refresh failed: HTTP 502", new Error("HTTP 502")));

      expect(mockConsoleError).toHaveBeenCalledWith("Error: refresh failed: HTTP 502");
    });

    it("still leads with 'Authentication required' and adds the rejection reason", () => {
      mockIsAuthError.mockReturnValue(true);
      const error = Object.assign(new Error("Authentication required"), {
        response: { errors: [{ message: "Authentication required", extensions: { code: "UNAUTHENTICATED" } }] },
        refreshRejection: "Invalid or revoked refresh token",
      });

      handleError(error);

      const first = String(mockConsoleError.mock.calls[0][0]);
      expect(first).toMatch(/^(Error: )?Authentication required/);
      expect(output()).toContain("Invalid or revoked refresh token");
      expect(output()).toContain("issues auth login");
      expect(mockExit).toHaveBeenCalledWith(1);
    });

    it("prints no rejection line for an auth error without refreshRejection", () => {
      mockIsAuthError.mockReturnValue(true);
      handleError(Object.assign(new Error("x"), { response: { errors: [{ message: "x" }] } }));

      expect(output()).toContain("Authentication required");
      expect(output()).not.toContain("Invalid or revoked");
    });
  });

  describe("network errors", () => {
    function fetchFailed(cause?: unknown): Error {
      const e = new TypeError("fetch failed");
      if (cause !== undefined) (e as any).cause = cause;
      return e;
    }
    beforeEach(() => {
      mockIsAuthError.mockReturnValue(false);
    });

    // Edge cases of the cause formatting live in network.test.ts; these only
    // check that handleError wires the detail into its message.
    it("appends the cause detail to the message", () => {
      handleError(fetchFailed(Object.assign(new Error("connect EHOSTUNREACH 192.168.86.28:443"),
        { code: "EHOSTUNREACH", address: "192.168.86.28", port: 443 })));
      expect(mockConsoleError).toHaveBeenCalledTimes(1);
      expect(mockConsoleError).toHaveBeenCalledWith(
        "Error: fetch failed (EHOSTUNREACH 192.168.86.28:443)");
      expect(mockExit).toHaveBeenCalledWith(1);
    });

    it("leaves the message unchanged with no cause", () => {
      handleError(fetchFailed());
      expect(mockConsoleError).toHaveBeenCalledTimes(1);
      expect(mockConsoleError).toHaveBeenCalledWith("Error: fetch failed");
    });

    it("does not repeat the detail when the message already names the code", () => {
      const e = Object.assign(new Error("connect ECONNREFUSED 1.2.3.4:443"), {
        cause: { code: "ECONNREFUSED", address: "1.2.3.4", port: 443 },
      });
      handleError(e);
      expect(mockConsoleError).toHaveBeenCalledTimes(1);
      expect(mockConsoleError).toHaveBeenCalledWith("Error: connect ECONNREFUSED 1.2.3.4:443");
    });
  });

  // PR #896 review: never print secrets from a request error, and sanitize server text.
  describe("secrets and server text (#812 review)", () => {
    function output(): string {
      return mockConsoleError.mock.calls.map(([msg]) => msg).join("\n");
    }

    beforeEach(() => {
      mockIsAuthError.mockReturnValue(false);
    });

    it("prints only the HTTP status for a request error without GraphQL errors, never its message", () => {
      // graphql-request's ClientError for a proxy's 502 page, e.g. during `auth login --pat`.
      const pat = "ghp_SECRETsecret123";
      const err = Object.assign(
        new Error(`GraphQL Error (Code: 502): {"response":{"status":502},"request":{"variables":{"token":"${pat}"}}}`),
        { response: { status: 502, body: "<html>Bad Gateway</html>" }, request: { variables: { token: pat } } },
      );

      handleError(err);

      expect(output()).toBe("Error: HTTP 502");
      expect(output()).not.toContain(pat);
    });

    it("never prints a RefreshFailedError's cause", async () => {
      const { RefreshFailedError } = (await import("./client.js")) as any;
      const secret = "rt-SECRET-77";
      const cause = Object.assign(new Error(`GraphQL Error (Code: 502): {"variables":{"refreshToken":"${secret}"}}`), {
        response: { status: 502 },
        request: { variables: { refreshToken: secret } },
      });

      handleError(new RefreshFailedError("refresh failed: HTTP 502", cause));

      expect(output()).toContain("Error: refresh failed: HTTP 502");
      expect(output()).not.toContain(secret);
    });

    it("sanitizes GraphQL error messages", () => {
      const err = Object.assign(new Error("x"), {
        response: { errors: [{ message: "\x1b[2J\x1b]0;pwned\x07Not\nfound\u{202e}" }] },
      });

      handleError(err);

      expect(output()).toBe("Error: Not found");
    });

    it("prints at most 3 GraphQL errors, then counts the rest", () => {
      const errors = Array.from({ length: 1000 }, (_, i) => ({ message: `boom ${i}` }));
      handleError(Object.assign(new Error("x"), { response: { errors } }));

      expect(output()).toBe("Error: boom 0\nError: boom 1\nError: boom 2\nand 997 more");
    });

    it("prints exactly 3 GraphQL errors without a count", () => {
      const errors = [{ message: "a" }, { message: "b" }, { message: "c" }];
      handleError(Object.assign(new Error("x"), { response: { errors } }));

      expect(output()).toBe("Error: a\nError: b\nError: c");
    });

    it("reduces a non-GraphQL 2xx body (captive portal) to a short sanitized snippet", () => {
      handleError(
        new Error(`Invalid execution result: result is not object or array. \nGot:\n<html>\x1b]0;x\x07Hotel WiFi ${"w".repeat(400)}`),
      );

      expect(mockConsoleError).toHaveBeenCalledTimes(1);
      expect(output()).toMatch(
        /^Error: unexpected response from the server \(not a GraphQL result\): <html>Hotel WiFi w+…$/,
      );
      expect(Array.from(output()).length).toBeLessThan(170);
    });

    it("does not echo a body that failed to parse as JSON", () => {
      handleError(new SyntaxError(`Unexpected token '<', "<html>\x1b[2Jsecret"... is not valid JSON`));

      expect(output()).toBe("Error: unexpected response from the server (not valid JSON)");
    });

    it("describes a request error without status or GraphQL errors without its message", () => {
      handleError(Object.assign(new Error('GraphQL Error: {"request":{"variables":{"token":"ghp_x"}}}'), { response: {} }));

      expect(output()).toBe("Error: unexpected response from the server");
    });

    it("strips escape and control characters from the CLI's own messages and keeps them on one line", () => {
      handleError(
        new Error('Multiple projects match repository "o/r":\n  - \x1b[2Jevil\u{202e} (p1)\n  - b (p2)\nPass --project <name-or-id> to select one.'),
      );

      expect(output()).toBe(
        'Error: Multiple projects match repository "o/r": - evil (p1) - b (p2) Pass --project <name-or-id> to select one.',
      );
    });

    it("caps the CLI's own messages at 500 characters", () => {
      handleError(new Error("m".repeat(2000)));

      expect(Array.from(output())).toHaveLength("Error: ".length + 500);
    });

    it("sanitizes the refresh rejection reason", () => {
      mockIsAuthError.mockReturnValue(true);
      handleError(
        Object.assign(new Error("x"), {
          response: { errors: [{ message: "Authentication required", extensions: { code: "UNAUTHENTICATED" } }] },
          refreshRejection: "revoked\x1b[31m\n\u{2066}token",
        }),
      );

      expect(output()).toContain("Refresh token rejected: revoked token");
    });
  });
});
