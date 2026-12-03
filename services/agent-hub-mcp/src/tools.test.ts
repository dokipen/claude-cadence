import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { callTool, listTools } from "./tools.js";
import { startFakeTokenSocket, tokenReply, type FakeTokenSocket, type Handler } from "./test-token-server.js";

const VARS = [
  "AGENT_HUB_URL",
  "CADENCE_API_URL",
  "HUB_API_TOKEN",
  "AGENTD_SESSION_ID",
  "AGENTD_SESSION_TOKEN",
  "AGENTD_TOKEN_SOCKET",
];
const BASE = "https://hub.example.com/api/v1";
// agentd's format: "<session-id>.<base64url(agent-name)>.<secret>" ("agent-1").
const TOKEN = "me-123.YWdlbnQtMQ.s3cret";

const fetchMock = vi.fn();

function jsonResponse(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

function text(result: { content: Array<{ type: string; text?: string }> }): string {
  return (result.content[0] as { text?: string }).text ?? "";
}

function lastCall(): { url: string; init: RequestInit } {
  const [url, init] = fetchMock.mock.calls[fetchMock.mock.calls.length - 1];
  return { url: String(url), init: init as RequestInit };
}

function headersOf(init: RequestInit): Record<string, string> {
  return init.headers as Record<string, string>;
}

// agent_session_send fetches its token from agentd's token socket; this fake
// serves TOKEN unless a test swaps tokenHandler.
let tokenSocket: FakeTokenSocket;
let tokenHandler: Handler;

beforeEach(async () => {
  for (const v of VARS) delete process.env[v];
  process.env.AGENT_HUB_URL = BASE;
  tokenHandler = tokenReply("me-123", TOKEN);
  tokenSocket = await startFakeTokenSocket((req, res) => tokenHandler(req, res));
  process.env.AGENTD_TOKEN_SOCKET = tokenSocket.path;
  fetchMock.mockReset();
  vi.stubGlobal("fetch", fetchMock);
});

afterEach(async () => {
  vi.unstubAllGlobals();
  await tokenSocket.close();
});

describe("listTools", () => {
  it("registers agent_session_find and agent_session_send", () => {
    const tools = listTools();
    expect(tools.map((t) => t.name)).toEqual(["agent_session_find", "agent_session_send"]);
    const send = tools.find((t) => t.name === "agent_session_send")!;
    expect(send.inputSchema.required).toEqual(["session_id", "text"]);
    const find = tools.find((t) => t.name === "agent_session_find")!;
    expect(Object.keys(find.inputSchema.properties ?? {})).toEqual(["project", "ticket", "state"]);
  });

  it("returns an error for unknown tools", async () => {
    const result = await callTool("nope", {});
    expect(result.isError).toBe(true);
    expect(text(result)).toMatch(/Unknown tool: nope/);
  });
});

describe("agent_session_find", () => {
  it("GETs /agent-sessions with no query when no filters are given", async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, { sessions: [], errors: [] }));
    const result = await callTool("agent_session_find", {});
    expect(result.isError).toBeUndefined();
    const { url, init } = lastCall();
    expect(url).toBe(`${BASE}/agent-sessions`);
    expect(init.method).toBe("GET");
    expect(init.signal).toBeInstanceOf(AbortSignal);
  });

  it("builds the query string from filters and returns the JSON body", async () => {
    const body = {
      sessions: [{ session_id: "s1", agent_name: "a", project: "claude-cadence", ticket: 723, state: "running" }],
      errors: [{ agent_name: "b", error: "offline" }],
    };
    fetchMock.mockResolvedValue(jsonResponse(200, body));
    const result = await callTool("agent_session_find", { project: "claude cadence&x", ticket: 723, state: "running" });
    const { url } = lastCall();
    const parsed = new URL(url);
    expect(parsed.pathname).toBe("/api/v1/agent-sessions");
    expect(parsed.searchParams.get("project")).toBe("claude cadence&x");
    expect(parsed.searchParams.get("ticket")).toBe("723");
    expect(parsed.searchParams.get("state")).toBe("running");
    expect(JSON.parse(text(result))).toEqual(body);
  });

  it("accepts a numeric-string ticket", async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, { sessions: [], errors: [] }));
    await callTool("agent_session_find", { ticket: "42" });
    expect(new URL(lastCall().url).searchParams.get("ticket")).toBe("42");
  });

  it.each([0, -1, 1.5, "abc", true, " 42", "4e2", "0x2a", "+7", "1.0", "", Number.MAX_SAFE_INTEGER + 1])(
    "rejects invalid ticket %j without calling the hub", async (ticket) => {
    const result = await callTool("agent_session_find", { ticket });
    expect(result.isError).toBe(true);
    expect(text(result)).toMatch(/ticket must be a positive integer/);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("returns a config error (not a crash) when no URL is configured", async () => {
    delete process.env.AGENT_HUB_URL;
    const result = await callTool("agent_session_find", {});
    expect(result.isError).toBe(true);
    expect(text(result)).toMatch(/AGENT_HUB_URL/);
    expect(text(result)).toMatch(/CADENCE_API_URL/);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("uses CADENCE_API_URL + /api/v1 when AGENT_HUB_URL is unset", async () => {
    delete process.env.AGENT_HUB_URL;
    process.env.CADENCE_API_URL = "https://cadence.example.com/";
    fetchMock.mockResolvedValue(jsonResponse(200, { sessions: [], errors: [] }));
    await callTool("agent_session_find", {});
    expect(lastCall().url).toBe("https://cadence.example.com/api/v1/agent-sessions");
  });
});

describe("agent_session_send", () => {
  it("POSTs the text with from = the token's session and the session token header", async () => {
    process.env.AGENTD_SESSION_ID = "me-123";
    fetchMock.mockResolvedValue(jsonResponse(202, { status: "delivered", session_id: "s/1", agent_name: "a" }));
    const result = await callTool("agent_session_send", { session_id: "s/1", text: "hello\nthere" });
    expect(result.isError).toBeUndefined();
    const { url, init } = lastCall();
    expect(url).toBe(`${BASE}/sessions/s%2F1/messages`);
    expect(init.method).toBe("POST");
    expect(headersOf(init)["Content-Type"]).toBe("application/json");
    expect(headersOf(init)["X-Agent-Session-Token"]).toBe(TOKEN);
    expect(JSON.parse(init.body as string)).toEqual({ from: "me-123", text: "hello\nthere" });
    expect(JSON.parse(text(result)).status).toBe("delivered");
  });

  it("takes from from the token even when AGENTD_SESSION_ID is unset", async () => {
    fetchMock.mockResolvedValue(jsonResponse(202, { status: "delivered" }));
    await callTool("agent_session_send", { session_id: "s1", text: "hi" });
    expect(JSON.parse(lastCall().init.body as string)).toEqual({ from: "me-123", text: "hi" });
  });

  it("accepts session ids that contain dots", async () => {
    tokenHandler = tokenReply("a.b", "a.b.YWdlbnQtMQ.s3cret");
    fetchMock.mockResolvedValue(jsonResponse(202, { status: "delivered" }));
    await callTool("agent_session_send", { session_id: "s1", text: "hi" });
    expect(JSON.parse(lastCall().init.body as string)).toEqual({ from: "a.b", text: "hi" });
    expect(headersOf(lastCall().init)["X-Agent-Session-Token"]).toBe("a.b.YWdlbnQtMQ.s3cret");
  });

  it("asks agentd for the token on every send", async () => {
    fetchMock.mockImplementation(async () => jsonResponse(202, { status: "delivered" }));
    await callTool("agent_session_send", { session_id: "s1", text: "one" });
    await callTool("agent_session_send", { session_id: "s1", text: "two" });
    expect(tokenSocket.requests).toBe(2);
  });

  it("trusts the token over a mismatched AGENTD_SESSION_ID", async () => {
    process.env.AGENTD_SESSION_ID = "other-1";
    fetchMock.mockResolvedValue(jsonResponse(202, { status: "delivered" }));

    // The token's session is self, so sending to it is refused...
    const self = await callTool("agent_session_send", { session_id: "me-123", text: "hi" });
    expect(self.isError).toBe(true);
    expect(text(self)).toMatch(/refusing to send a message to this session itself/);
    expect(fetchMock).not.toHaveBeenCalled();

    // ...while the env id is just another session, and from names the token's.
    const other = await callTool("agent_session_send", { session_id: "other-1", text: "hi" });
    expect(other.isError).toBeUndefined();
    expect(JSON.parse(lastCall().init.body as string)).toEqual({ from: "me-123", text: "hi" });
  });

  it.each([
    [{ text: "hi" }, /session_id is required/],
    [{ session_id: "  ", text: "hi" }, /session_id is required/],
    [{ session_id: "s1" }, /text is required/],
    [{ session_id: "s1", text: "" }, /text is required/],
    [{ session_id: "s1", text: "   " }, /text is required/],
  ])("rejects invalid input %j", async (args, pattern) => {
    const result = await callTool("agent_session_send", args);
    expect(result.isError).toBe(true);
    expect(text(result)).toMatch(pattern);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("accepts exactly 4096 bytes and rejects 4097 bytes (UTF-8)", async () => {
    fetchMock.mockResolvedValue(jsonResponse(202, { status: "delivered" }));
    const ok = await callTool("agent_session_send", { session_id: "s1", text: "a".repeat(4096) });
    expect(ok.isError).toBeUndefined();

    fetchMock.mockClear();
    // 1366 x 3-byte chars = 4098 bytes, though only 1366 UTF-16 code units
    const big = await callTool("agent_session_send", { session_id: "s1", text: "€".repeat(1366) });
    expect(big.isError).toBe(true);
    expect(text(big)).toMatch(/4098 bytes; the maximum is 4096/);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("refuses to send to its own session", async () => {
    process.env.AGENTD_SESSION_ID = "me-123";
    const result = await callTool("agent_session_send", { session_id: "me-123", text: "hi" });
    expect(result.isError).toBe(true);
    expect(text(result)).toMatch(/refusing to send a message to this session itself/);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("refuses to send to the session its token names, even without AGENTD_SESSION_ID", async () => {
    const result = await callTool("agent_session_send", { session_id: "me-123", text: "hi" });
    expect(result.isError).toBe(true);
    expect(text(result)).toMatch(/refusing to send a message to this session itself/);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("refuses locally outside an agentd session, ignoring a token in the environment", async () => {
    delete process.env.AGENTD_TOKEN_SOCKET;
    process.env.AGENTD_SESSION_TOKEN = TOKEN; // a pre-#788 session's env token is not used
    process.env.AGENTD_SESSION_ID = "me-123";
    const result = await callTool("agent_session_send", { session_id: "s1", text: "hi" });
    expect(result.isError).toBe(true);
    expect(text(result)).toMatch(/AGENTD_TOKEN_SOCKET is not set/);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("refuses locally when agentd will not hand out a token", async () => {
    tokenHandler = (_req, res) => {
      res.writeHead(403);
      res.end("caller is not running inside an agentd session\n");
    };
    const result = await callTool("agent_session_send", { session_id: "s1", text: "hi" });
    expect(result.isError).toBe(true);
    expect(text(result)).toMatch(/agentd answered 403: caller is not running inside an agentd session/);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("never includes the session token in error output, even if the hub echoes it", async () => {
    fetchMock.mockResolvedValue(jsonResponse(403, { error: `session token ${TOKEN} is not valid` }));
    const result = await callTool("agent_session_send", { session_id: "s1", text: "hi" });
    expect(result.isError).toBe(true);
    expect(text(result)).toMatch(/403/);
    expect(text(result)).not.toContain("s3cret");
    expect(text(result)).toContain("[redacted]");
  });

  it("never includes the session token in error output when fetch fails with the request in its message", async () => {
    fetchMock.mockImplementation((_url: unknown, init: RequestInit) =>
      Promise.reject(new Error(`network down: ${JSON.stringify(init.headers)}`))
    );
    const result = await callTool("agent_session_send", { session_id: "s1", text: "hi" });
    expect(result.isError).toBe(true);
    expect(text(result)).not.toContain("s3cret");
  });
});

describe("auth header", () => {
  it("sends Authorization: Bearer when HUB_API_TOKEN is set", async () => {
    process.env.HUB_API_TOKEN = "secret-token";
    fetchMock.mockResolvedValue(jsonResponse(200, { sessions: [], errors: [] }));
    await callTool("agent_session_find", {});
    expect(headersOf(lastCall().init)["Authorization"]).toBe("Bearer secret-token");
  });

  it("omits Authorization when HUB_API_TOKEN is unset", async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, { sessions: [], errors: [] }));
    await callTool("agent_session_find", {});
    expect(headersOf(lastCall().init)).not.toHaveProperty("Authorization");
  });

  it("never includes the token in error output", async () => {
    process.env.HUB_API_TOKEN = "secret-token";
    fetchMock.mockResolvedValue(jsonResponse(401, { error: "unauthenticated" }));
    const result = await callTool("agent_session_find", {});
    expect(text(result)).not.toContain("secret-token");
  });
});

describe("error mapping", () => {
  it.each([
    [401, "unauthenticated", /HTTP 401 \(unauthenticated.*HUB_API_TOKEN.*\): unauthenticated/],
    [404, "session not found", /HTTP 404 \(not found\): session not found/],
    [409, "session not running", /HTTP 409 \(conflict.*not running\): session not running/],
    [413, "text too large", /HTTP 413 \(payload too large.*\): text too large/],
    [429, "rate limit exceeded", /HTTP 429 \(rate limited.*\): rate limit exceeded/],
    [502, "agent rpc failed", /HTTP 502 \(agent RPC failure.*partially delivered.*\): agent rpc failed/],
    [403, "shell session", /HTTP 403 \(forbidden.*not an agent session.*\): shell session/],
    [504, "agent timeout", /HTTP 504 \(agent timed out.*may or may not.*\): agent timeout/],
  ])("maps HTTP %i to an isError result with the hub error", async (status, hubError, pattern) => {
    fetchMock.mockResolvedValue(jsonResponse(status, { error: hubError }));
    const result = await callTool("agent_session_send", { session_id: "s1", text: "hi" });
    expect(result.isError).toBe(true);
    expect(text(result)).toMatch(pattern);
  });

  it("explains a 401 sent without a bearer token (hub reached directly, not via its proxy, #842)", async () => {
    process.env.AGENT_HUB_URL = "http://hubuser:Zq9-secret-pw@127.0.0.1:4200/api/v1?k=qsecret#frag";
    fetchMock.mockResolvedValue(
      new Response("missing or invalid authorization header\n", { status: 401 })
    );
    const result = await callTool("agent_session_send", { session_id: "s1", text: "hi" });
    expect(result.isError).toBe(true);
    const out = text(result);
    expect(out).toMatch(/HTTP 401/);
    expect(out).toMatch(/sent without a bearer token/);
    expect(out).toContain("http://127.0.0.1:4200/api/v1");
    expect(out).toMatch(/hub\.api_url/);
    expect(out).toMatch(/missing or invalid authorization header/);
    expect(out).not.toContain("Zq9-secret-pw");
    expect(out).not.toContain("hubuser");
    expect(out).not.toContain("qsecret");
  });

  it("keeps the generic 401 hint for a session-token 401 without a bearer token", async () => {
    fetchMock.mockResolvedValue(
      jsonResponse(401, { error: "missing X-Agent-Session-Token: messages must be sent from an agentd session" })
    );
    const result = await callTool("agent_session_send", { session_id: "s1", text: "hi" });
    const out = text(result);
    expect(out).toMatch(/HTTP 401 \(unauthenticated.*HUB_API_TOKEN.*\): missing X-Agent-Session-Token/);
    expect(out).not.toMatch(/sent without a bearer token/);
    expect(out).not.toMatch(/hub\.api_url/);
  });

  it("keeps the generic 401 hint when a bearer token was sent", async () => {
    process.env.HUB_API_TOKEN = "secret-token";
    fetchMock.mockResolvedValue(new Response("invalid token\n", { status: 401 }));
    const result = await callTool("agent_session_send", { session_id: "s1", text: "hi" });
    const out = text(result);
    expect(out).toMatch(/HTTP 401 \(unauthenticated.*HUB_API_TOKEN.*\): invalid token/);
    expect(out).not.toMatch(/sent without a bearer token/);
  });

  it("refuses to follow redirects", async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, { sessions: [], errors: [] }));
    await callTool("agent_session_find", {});
    expect(lastCall().init?.redirect).toBe("error");
  });

    it("falls back to the raw body when the error is not JSON", async () => {
    fetchMock.mockResolvedValue(new Response("upstream exploded", { status: 500 }));
    const result = await callTool("agent_session_find", {});
    expect(result.isError).toBe(true);
    expect(text(result)).toMatch(/HTTP 500 \(request failed\): upstream exploded/);
  });

  it("reports network failures", async () => {
    fetchMock.mockRejectedValue(new TypeError("fetch failed"));
    const result = await callTool("agent_session_find", {});
    expect(result.isError).toBe(true);
    expect(text(result)).toMatch(/GET \/agent-sessions failed: fetch failed/);
  });

  it("reports timeouts", async () => {
    fetchMock.mockRejectedValue(new DOMException("The operation was aborted due to timeout", "TimeoutError"));
    const result = await callTool("agent_session_send", { session_id: "s1", text: "hi" });
    expect(result.isError).toBe(true);
    expect(text(result)).toMatch(/timed out after 30s/);
  });
});
