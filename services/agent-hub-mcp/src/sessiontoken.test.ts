import { describe, it, expect, beforeEach, afterEach } from "vitest";
import { fetchSessionToken, SessionTokenError, TOKEN_SOCKET_ENV, TOKEN_SOCKET_PATH } from "./sessiontoken.js";
import { startFakeTokenSocket, tokenReply, type FakeTokenSocket } from "./test-token-server.js";

const TOKEN = "me-123.YWdlbnQtMQ.s3cret";

let fake: FakeTokenSocket | undefined;

beforeEach(() => {
  delete process.env[TOKEN_SOCKET_ENV];
  delete process.env.AGENTD_SESSION_TOKEN;
});

afterEach(async () => {
  await fake?.close();
  fake = undefined;
});

async function serve(handler: Parameters<typeof startFakeTokenSocket>[0]): Promise<void> {
  fake = await startFakeTokenSocket(handler);
  process.env[TOKEN_SOCKET_ENV] = fake.path;
}

async function failure(timeoutMs?: number): Promise<string> {
  try {
    await fetchSessionToken(timeoutMs);
  } catch (e) {
    expect(e).toBeInstanceOf(SessionTokenError);
    return (e as Error).message;
  }
  throw new Error("fetchSessionToken resolved; want an error");
}

describe("fetchSessionToken", () => {
  it("GETs the token path and returns the session and token", async () => {
    let seen = "";
    await serve((req, res) => {
      seen = `${req.method} ${req.url}`;
      tokenReply("me-123", TOKEN)(req, res);
    });
    await expect(fetchSessionToken()).resolves.toEqual({ sessionId: "me-123", token: TOKEN });
    expect(seen).toBe(`GET ${TOKEN_SOCKET_PATH}`);
  });

  it("asks agentd on every call (no cache), so a re-minted token is picked up", async () => {
    let n = 0;
    await serve((req, res) => tokenReply("me-123", `me-123.YWdlbnQtMQ.s${++n}`)(req, res));
    expect((await fetchSessionToken()).token).toBe("me-123.YWdlbnQtMQ.s1");
    expect((await fetchSessionToken()).token).toBe("me-123.YWdlbnQtMQ.s2");
    expect(fake!.requests).toBe(2);
  });

  it("ignores AGENTD_SESSION_TOKEN and refuses without the socket variable", async () => {
    process.env.AGENTD_SESSION_TOKEN = TOKEN;
    expect(await failure()).toMatch(/AGENTD_TOKEN_SOCKET is not set/);
  });

  it("reports a missing socket", async () => {
    process.env[TOKEN_SOCKET_ENV] = "/nonexistent-dir-788/token.sock";
    expect(await failure()).toMatch(/cannot get the session token from agentd: .*ENOENT/);
  });

  it("reports agentd refusing the caller", async () => {
    await serve((_req, res) => {
      res.writeHead(403);
      res.end("caller is not running inside an agentd session\n");
    });
    expect(await failure()).toMatch(/agentd answered 403: caller is not running inside an agentd session/);
  });

  it.each([
    ["not JSON", "nope"],
    ["missing token", JSON.stringify({ session_id: "me-123" })],
    ["missing session", JSON.stringify({ token: TOKEN })],
    ["token for another session", JSON.stringify({ session_id: "other", token: TOKEN })],
    ["token without agent part", JSON.stringify({ session_id: "me-123", token: "me-123.s3cret" })],
    ["null", "null"],
  ])("rejects a malformed reply (%s) without echoing it", async (_name, body) => {
    await serve((_req, res) => {
      res.writeHead(200);
      res.end(body);
    });
    const msg = await failure();
    expect(msg).toMatch(/malformed reply/);
    expect(msg).not.toContain("s3cret");
  });

  it("rejects an oversized reply", async () => {
    await serve((_req, res) => {
      res.writeHead(200);
      res.end("x".repeat(64 * 1024));
    });
    expect(await failure()).toMatch(/reply too large/);
  });

  it("times out when agentd does not answer", async () => {
    await serve(() => {
      /* never answers */
    });
    expect(await failure(100)).toMatch(/no answer within 100 ms/);
  });
});
