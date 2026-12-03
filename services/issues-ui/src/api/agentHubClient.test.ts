import { describe, it, expect, vi, beforeEach } from "vitest";
import { create } from "@bufbuild/protobuf";
import { hubFetch, fetchAgents, createSession, fetchSession, fetchAgentConfig, fetchHubVersion, HubError } from "./agentHubClient";
import { AgentSchema, SessionSchema } from "../gen/hub/v1/hub_pb";

function mockFetch(response: {
  ok?: boolean;
  status?: number;
  statusText?: string;
  json?: () => Promise<unknown>;
}) {
  const fn = vi.fn().mockResolvedValue({
    ok: response.ok ?? true,
    status: response.status ?? 200,
    statusText: response.statusText ?? "OK",
    json: response.json ?? (() => Promise.resolve({})),
  });
  vi.stubGlobal("fetch", fn);
  return fn;
}

beforeEach(() => {
  vi.restoreAllMocks();
});

describe("hubFetch", () => {
  it("returns parsed JSON on success", async () => {
    mockFetch({ json: () => Promise.resolve({ foo: "bar" }) });
    const result = await hubFetch<{ foo: string }>("/test");
    expect(result).toEqual({ foo: "bar" });
  });

  it("prepends /api/v1 to the path", async () => {
    const fn = mockFetch({});
    await hubFetch("/test");
    expect(fn).toHaveBeenCalledWith("/api/v1/test", expect.anything());
  });

  it("sets Content-Type header when body is present", async () => {
    const fn = mockFetch({});
    await hubFetch("/test", { method: "POST", body: JSON.stringify({ x: 1 }) });
    const callHeaders = fn.mock.calls[0][1].headers;
    expect(callHeaders["Content-Type"]).toBe("application/json");
  });

  it("does not set Content-Type header when no body", async () => {
    const fn = mockFetch({});
    await hubFetch("/test");
    const callHeaders = fn.mock.calls[0][1].headers;
    expect(callHeaders["Content-Type"]).toBeUndefined();
  });

  it("throws HubError with body.error on non-OK response", async () => {
    mockFetch({
      ok: false,
      status: 404,
      statusText: "Not Found",
      json: () => Promise.resolve({ error: "Agent not found" }),
    });
    const err = await hubFetch("/test").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(HubError);
    expect(err).toMatchObject({ status: 404, message: "Agent not found" });
  });

  it("truncates long error messages from server", async () => {
    mockFetch({
      ok: false,
      status: 500,
      statusText: "Error",
      json: () => Promise.resolve({ error: "x".repeat(300) }),
    });
    const err = await hubFetch("/test").catch((e: unknown) => e) as HubError;
    expect(err.message).toHaveLength(200);
  });

  it("preserves caller-supplied headers when body is present", async () => {
    const fn = mockFetch({});
    await hubFetch("/test", {
      method: "POST",
      body: JSON.stringify({ x: 1 }),
      headers: { Authorization: "Bearer token123" } as Record<string, string>,
    });
    const callHeaders = fn.mock.calls[0][1].headers;
    expect(callHeaders["Authorization"]).toBe("Bearer token123");
    expect(callHeaders["Content-Type"]).toBe("application/json");
  });

  it("falls back to statusText when body has no error field", async () => {
    mockFetch({
      ok: false,
      status: 500,
      statusText: "Internal Server Error",
      json: () => Promise.resolve({}),
    });
    await expect(hubFetch("/test")).rejects.toMatchObject({
      status: 500,
      message: "Internal Server Error",
    });
  });

  it("falls back to statusText when body JSON parsing fails", async () => {
    mockFetch({
      ok: false,
      status: 502,
      statusText: "Bad Gateway",
      json: () => Promise.reject(new Error("not json")),
    });
    await expect(hubFetch("/test")).rejects.toMatchObject({
      status: 502,
      message: "Bad Gateway",
    });
  });

  it("calls validate function when provided", async () => {
    mockFetch({ json: () => Promise.resolve({ raw: true }) });
    const validate = vi.fn().mockReturnValue({ validated: true });
    const result = await hubFetch("/test", undefined, validate);
    expect(validate).toHaveBeenCalledWith({ raw: true });
    expect(result).toEqual({ validated: true });
  });

  it("propagates validation errors", async () => {
    mockFetch({ json: () => Promise.resolve({ bad: "data" }) });
    const validate = () => {
      throw new HubError(502, "Invalid response");
    };
    await expect(hubFetch("/test", undefined, validate)).rejects.toThrow(
      "Invalid response",
    );
  });
});

describe("fetchAgents", () => {
  // Mock response uses snake_case JSON field names (as the server sends them).
  // fromJson maps them to camelCase on the parsed Agent object.
  const validAgentJson = {
    name: "agent-1",
    status: "online",
    profiles: {
      default: { description: "A profile", repo: "https://github.com/test/repo" },
    },
    last_seen: "2026-03-16T00:00:00Z",
  };

  // Expected parsed Agent (camelCase, with $typeName)
  const validAgent = create(AgentSchema, {
    name: "agent-1",
    status: "online",
    profiles: {
      default: { description: "A profile", repo: "https://github.com/test/repo" },
    },
    lastSeen: "2026-03-16T00:00:00Z",
  });

  it("returns validated agents on valid response", async () => {
    mockFetch({ json: () => Promise.resolve({ agents: [validAgentJson] }) });
    const result = await fetchAgents();
    expect(result.agents).toHaveLength(1);
    expect(result.agents[0]).toEqual(validAgent);
  });

  it("returns empty array when agents is empty", async () => {
    mockFetch({ json: () => Promise.resolve({ agents: [] }) });
    const result = await fetchAgents();
    expect(result.agents).toEqual([]);
  });

  it("ignores extra fields in agent response (forward-compatible)", async () => {
    // ignoreUnknownFields: true — server may add new fields before proto is updated
    const agentWithExtra = { ...validAgentJson, extraField: "should be ignored" };
    mockFetch({ json: () => Promise.resolve({ agents: [agentWithExtra] }) });
    const result = await fetchAgents();
    expect(result.agents).toHaveLength(1);
    expect(result.agents[0].name).toBe(validAgent.name);
  });

  it("throws HubError when response is not an object", async () => {
    mockFetch({ json: () => Promise.resolve("not an object") });
    await expect(fetchAgents()).rejects.toThrow("Invalid response: expected object");
  });

  it("throws HubError when response is null", async () => {
    mockFetch({ json: () => Promise.resolve(null) });
    await expect(fetchAgents()).rejects.toThrow("Invalid response: expected object");
  });

  it("throws HubError when agents field is missing", async () => {
    mockFetch({ json: () => Promise.resolve({}) });
    await expect(fetchAgents()).rejects.toThrow(
      'Invalid response: missing or invalid "agents" array',
    );
  });

  it("throws HubError when agents is not an array", async () => {
    mockFetch({ json: () => Promise.resolve({ agents: "not array" }) });
    await expect(fetchAgents()).rejects.toThrow(
      'Invalid response: missing or invalid "agents" array',
    );
  });

  it("throws HubError when agent is not an object", async () => {
    mockFetch({ json: () => Promise.resolve({ agents: ["not an object"] }) });
    const err = await fetchAgents().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(HubError);
    expect(err).toMatchObject({ status: 502 });
    expect((err as HubError).message).toContain("Invalid agent at index 0");
  });

  it("throws HubError when agent is null", async () => {
    mockFetch({ json: () => Promise.resolve({ agents: [null] }) });
    const err = await fetchAgents().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(HubError);
    expect(err).toMatchObject({ status: 502 });
    expect((err as HubError).message).toContain("Invalid agent at index 0");
  });

  it("throws HubError when agent.name is missing", async () => {
    mockFetch({
      json: () => Promise.resolve({ agents: [{ ...validAgentJson, name: undefined }] }),
    });
    const err = await fetchAgents().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(HubError);
    expect(err).toMatchObject({ status: 502 });
    expect((err as HubError).message).toContain("Invalid agent at index 0");
  });

  it("throws HubError when agent.name is not a string", async () => {
    mockFetch({
      json: () => Promise.resolve({ agents: [{ ...validAgentJson, name: 123 }] }),
    });
    const err = await fetchAgents().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(HubError);
    expect(err).toMatchObject({ status: 502 });
    expect((err as HubError).message).toContain("Invalid agent at index 0");
  });

  it("succeeds when agent.status has an unrecognized value (proto3 string field)", async () => {
    // proto3 string fields accept any string value — no enum validation.
    // Agent.status is narrowed to AgentStatus at the type level, but the cast in
    // parseAgent() is intentional: unknown values pass through at runtime so callers
    // can handle forward-compat cases without crashing.
    mockFetch({
      json: () => Promise.resolve({ agents: [{ ...validAgentJson, status: "unknown" }] }),
    });
    const result = await fetchAgents();
    expect(result.agents).toHaveLength(1);
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    expect((result.agents[0] as any).status).toBe("unknown");
  });

  it("throws HubError (502) when agent.profiles field has an unexpected type", async () => {
    // fromJson rejects 'undefined' as an explicit JSON value for a map field
    mockFetch({
      json: () =>
        Promise.resolve({ agents: [{ ...validAgentJson, profiles: undefined }] }),
    });
    const err = await fetchAgents().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(HubError);
    expect(err).toMatchObject({ status: 502 });
    expect((err as HubError).message).toContain("Invalid agent at index 0");
  });

  it("throws HubError (502) when agent.lastSeen field has an unexpected type", async () => {
    // fromJson rejects 'undefined' as an explicit JSON value for a string field
    mockFetch({
      json: () =>
        Promise.resolve({ agents: [{ ...validAgentJson, last_seen: undefined }] }),
    });
    const err = await fetchAgents().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(HubError);
    expect(err).toMatchObject({ status: 502 });
    expect((err as HubError).message).toContain("Invalid agent at index 0");
  });

  it("throws HubError when profile value is not an object", async () => {
    mockFetch({
      json: () =>
        Promise.resolve({
          agents: [{ ...validAgentJson, profiles: { bad: 42 } }],
        }),
    });
    const err = await fetchAgents().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(HubError);
    expect(err).toMatchObject({ status: 502 });
    expect((err as HubError).message).toContain("Invalid agent at index 0");
  });

  it("accepts agent with profile missing description (defaults to empty string)", async () => {
    // proto3 string fields default to "" — description is not required at proto level
    mockFetch({
      json: () =>
        Promise.resolve({
          agents: [{ ...validAgentJson, profiles: { ok: { repo: "r" } } }],
        }),
    });
    const result = await fetchAgents();
    expect(result.agents[0].profiles["ok"].description).toBe("");
    expect(result.agents[0].profiles["ok"].repo).toBe("r");
  });

  it("defaults repo to empty string when missing", async () => {
    mockFetch({
      json: () =>
        Promise.resolve({
          agents: [
            { ...validAgentJson, profiles: { noRepo: { description: "d" } } },
          ],
        }),
    });
    const result = await fetchAgents();
    expect(result.agents[0].profiles.noRepo.repo).toBe("");
  });

  it("validates multiple agents independently", async () => {
    const agents = [
      validAgentJson,
      { ...validAgentJson, name: "agent-2", status: "offline" },
    ];
    mockFetch({ json: () => Promise.resolve({ agents }) });
    const result = await fetchAgents();
    expect(result.agents).toHaveLength(2);
    expect(result.agents[1].name).toBe("agent-2");
    expect(result.agents[1].status).toBe("offline");
  });

  it("uses 502 status code for validation errors", async () => {
    mockFetch({ json: () => Promise.resolve("bad") });
    const err = await fetchAgents().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(HubError);
    expect(err).toMatchObject({ status: 502 });
  });
});

describe("createSession", () => {
  // Mock response JSON uses snake_case (as the server sends).
  // fromJson parses it into camelCase Session.
  const validSessionJson = {
    id: "sess-1",
    name: "my-session",
    agent_profile: "default",
    state: "creating",
    created_at: "2026-03-22T00:00:00Z",
    agent_pid: 42,
    base_ref: "main",
  };

  // Expected parsed Session (camelCase, with $typeName)
  const validSession = create(SessionSchema, {
    id: "sess-1",
    name: "my-session",
    agentProfile: "default",
    state: "creating",
    createdAt: "2026-03-22T00:00:00Z",
    agentPid: 42,
    baseRef: "main",
    waitingForInput: false,
  });

  // Server wraps the session in a {session: {...}} envelope — fix for bug #269
  it("POSTs to correct URL with correct body and returns typed Session", async () => {
    const fn = mockFetch({ json: () => Promise.resolve({ session: validSessionJson }) });
    const result = await createSession("my-agent", "default", "my-session");
    expect(fn).toHaveBeenCalledWith(
      "/api/v1/agents/my-agent/sessions",
      expect.objectContaining({
        method: "POST",
        body: JSON.stringify({ agent_profile: "default", session_name: "my-session" }),
      }),
    );
    expect(result).toEqual(validSession);
    expect(result.id).toBe("sess-1");
    expect(result.agentProfile).toBe("default");
  });

  it("includes extra_args in request body when provided", async () => {
    const fn = mockFetch({ json: () => Promise.resolve({ session: validSessionJson }) });
    await createSession("my-agent", "default", "my-session", ["--foo", "--bar"]);
    const sentBody = JSON.parse(fn.mock.calls[0][1].body as string);
    expect(sentBody).toEqual({
      agent_profile: "default",
      session_name: "my-session",
      extra_args: ["--foo", "--bar"],
    });
  });

  it("omits extra_args from request body when not provided", async () => {
    const fn = mockFetch({ json: () => Promise.resolve({ session: validSessionJson }) });
    await createSession("my-agent", "default", "my-session");
    const sentBody = JSON.parse(fn.mock.calls[0][1].body as string);
    expect(sentBody).not.toHaveProperty("extra_args");
  });

  it("URL encodes agent names with special characters", async () => {
    const fn = mockFetch({ json: () => Promise.resolve({ session: validSessionJson }) });
    await createSession("my agent/v2", "default", "my-session");
    const calledUrl = fn.mock.calls[0][0] as string;
    expect(calledUrl).toBe("/api/v1/agents/my%20agent%2Fv2/sessions");
  });

  it("throws HubError on non-OK response", async () => {
    mockFetch({
      ok: false,
      status: 503,
      statusText: "Service Unavailable",
      json: () => Promise.resolve({ error: "agent offline" }),
    });
    const err = await createSession("my-agent", "default", "my-session").catch(
      (e: unknown) => e,
    );
    expect(err).toBeInstanceOf(HubError);
    expect(err).toMatchObject({ status: 503, message: "agent offline" });
  });

  it("succeeds when optional proto3 field id is absent (defaults to empty string)", async () => {
    // proto3 does not have required fields — missing 'id' defaults to empty string
    const { id: _id, ...withoutId } = validSessionJson;
    mockFetch({ json: () => Promise.resolve({ session: withoutId }) });
    const result = await createSession("my-agent", "default", "my-session");
    expect(result.id).toBe("");
  });

  it("succeeds when optional field base_ref is absent from response", async () => {
    const { base_ref: _baseRef, ...withoutBaseRef } = validSessionJson;
    mockFetch({ json: () => Promise.resolve({ session: withoutBaseRef }) });
    const result = await createSession("my-agent", "default", "my-session");
    expect(result.id).toBe("sess-1");
    expect(result.baseRef).toBeUndefined();
  });

  it("throws HubError with status 502 when response envelope is missing the session key", async () => {
    mockFetch({ json: () => Promise.resolve({ notSession: validSessionJson }) });
    const err = await createSession("my-agent", "default", "my-session").catch(
      (e: unknown) => e,
    );
    expect(err).toBeInstanceOf(HubError);
    expect(err).toMatchObject({ status: 502 });
  });

  it("throws HubError with status 502 when response is not an object", async () => {
    mockFetch({ json: () => Promise.resolve("invalid") });
    const err = await createSession("my-agent", "default", "my-session").catch(
      (e: unknown) => e,
    );
    expect(err).toBeInstanceOf(HubError);
    expect(err).toMatchObject({ status: 502 });
  });
});

describe("fetchSession", () => {
  // Per-session endpoint: unlike the bulk list, this carries the prompt payload (#685).
  const sessionJson = {
    id: "sess-1",
    name: "lead-42",
    agent_profile: "default",
    state: "running",
    created_at: "2026-03-22T00:00:00Z",
    waiting_for_input: true,
    idle_since: "2026-03-22T00:05:00Z",
    prompt_context: "? Continue\n❯ Yes\n  No",
    prompt_type: "select",
  };

  it("GETs the per-session URL and returns a typed Session with prompt fields", async () => {
    const fn = mockFetch({ json: () => Promise.resolve({ session: sessionJson }) });
    const result = await fetchSession("my agent/v2", "id:with/slash");
    expect(fn).toHaveBeenCalledWith(
      "/api/v1/agents/my%20agent%2Fv2/sessions/id%3Awith%2Fslash",
      expect.objectContaining({ headers: {} }),
    );
    expect(result).toEqual(
      create(SessionSchema, {
        id: "sess-1",
        name: "lead-42",
        agentProfile: "default",
        state: "running",
        createdAt: "2026-03-22T00:00:00Z",
        waitingForInput: true,
        idleSince: "2026-03-22T00:05:00Z",
        promptContext: "? Continue\n❯ Yes\n  No",
        promptType: "select",
      }),
    );
  });

  it("parses stale_network (#835) into staleNetwork, defaulting to false when absent", async () => {
    mockFetch({
      json: () => Promise.resolve({ session: { ...sessionJson, stale_network: true } }),
    });
    const stale = await fetchSession("a", "s");
    expect(stale.staleNetwork).toBe(true);

    mockFetch({ json: () => Promise.resolve({ session: sessionJson }) });
    const fresh = await fetchSession("a", "s");
    expect(fresh.staleNetwork).toBe(false);
  });

  it("throws HubError when the session envelope is missing", async () => {
    mockFetch({ json: () => Promise.resolve(sessionJson) });
    const err = await fetchSession("a", "s").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(HubError);
    expect(err).toMatchObject({ status: 502 });
  });

  it("throws HubError on non-OK response", async () => {
    mockFetch({
      ok: false,
      status: 404,
      statusText: "Not Found",
      json: () => Promise.resolve({ error: "session not found" }),
    });
    const err = await fetchSession("a", "missing").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(HubError);
    expect(err).toMatchObject({ status: 404, message: "session not found" });
  });
});

describe("fetchAgentConfig", () => {
  it("URL-encodes the name and maps fields", async () => {
    const fn = mockFetch({
      json: () =>
        Promise.resolve({
          name: "a/b", status: "online", last_seen: "t", version: "1", hostname: "h",
          os: "linux", arch: "amd64", path: "/p", config: { token: "[REDACTED]" },
        }),
    });
    const r = await fetchAgentConfig("a/b");
    expect(fn.mock.calls[0][0]).toBe("/api/v1/agents/a%2Fb/config");
    expect(r).toEqual({
      name: "a/b", status: "online", lastSeen: "t", version: "1", hostname: "h",
      os: "linux", arch: "amd64", path: "/p", config: { token: "[REDACTED]" },
      configYaml: null, configSource: null,
    });
  });

  it("maps config_yaml and config_source", async () => {
    const yaml = "# hub\nhub:\n  token: \"[REDACTED]\"\n";
    mockFetch({ json: () => Promise.resolve({ name: "a", config: {}, config_yaml: yaml, config_source: "file" }) });
    const r = await fetchAgentConfig("a");
    expect(r.configYaml).toBe(yaml);
    expect(r.configSource).toBe("file");
    mockFetch({ json: () => Promise.resolve({ name: "a", config: {}, config_yaml: "a: 1\n", config_source: "parsed" }) });
    expect((await fetchAgentConfig("a")).configSource).toBe("parsed");
  });

  it("normalizes missing or unknown config_yaml/config_source to null", async () => {
    mockFetch({ json: () => Promise.resolve({ name: "a", config: null, config_yaml: null, config_source: null }) });
    let r = await fetchAgentConfig("a");
    expect(r.configYaml).toBeNull();
    expect(r.configSource).toBeNull();
    mockFetch({ json: () => Promise.resolve({ name: "a", config: {}, config_yaml: 42, config_source: "bogus" }) });
    r = await fetchAgentConfig("a");
    expect(r.configYaml).toBeNull();
    expect(r.configSource).toBeNull();
  });

  it("accepts null config", async () => {
    mockFetch({ json: () => Promise.resolve({ name: "a", config: null }) });
    expect((await fetchAgentConfig("a")).config).toBeNull();
  });

  it("rejects invalid payloads", async () => {
    mockFetch({ json: () => Promise.resolve({ name: "a", config: [1] }) });
    await expect(fetchAgentConfig("a")).rejects.toMatchObject({ status: 502 });
  });

  it("propagates 404 as HubError", async () => {
    mockFetch({ ok: false, status: 404, statusText: "Not Found", json: () => Promise.resolve({ error: "gone" }) });
    await expect(fetchAgentConfig("a")).rejects.toMatchObject({ status: 404, message: "gone", routeMissing: false });
  });

  it("marks a non-JSON 404 (route missing on an old hub) as routeMissing", async () => {
    mockFetch({ ok: false, status: 404, statusText: "Not Found", json: () => Promise.reject(new SyntaxError("bad json")) });
    await expect(fetchAgentConfig("a")).rejects.toMatchObject({ status: 404, routeMissing: true });
  });
});

describe("fetchHubVersion", () => {
  it("returns the hub version, with an empty commit time from older hubs", async () => {
    const fn = mockFetch({ json: () => Promise.resolve({ version: "adcac39" }) });
    await expect(fetchHubVersion()).resolves.toEqual({ version: "adcac39", commitTime: "" });
    expect(fn.mock.calls[0][0]).toBe("/api/v1/version");
  });

  it("returns the hub commit time", async () => {
    mockFetch({ json: () => Promise.resolve({ version: "adcac39", commit_time: "2026-12-03T12:27:20Z" }) });
    await expect(fetchHubVersion()).resolves.toEqual({ version: "adcac39", commitTime: "2026-12-03T12:27:20Z" });
  });

  it("ignores a non-string commit time", async () => {
    mockFetch({ json: () => Promise.resolve({ version: "adcac39", commit_time: 12 }) });
    await expect(fetchHubVersion()).resolves.toEqual({ version: "adcac39", commitTime: "" });
  });

  it("rejects a payload without a version", async () => {
    mockFetch({ json: () => Promise.resolve({}) });
    await expect(fetchHubVersion()).rejects.toMatchObject({ status: 502 });
  });

  it("flags a hub that predates the endpoint", async () => {
    mockFetch({ ok: false, status: 404, statusText: "Not Found", json: () => Promise.reject(new SyntaxError("bad json")) });
    await expect(fetchHubVersion()).rejects.toMatchObject({ status: 404, routeMissing: true });
  });

  it("flags an HTML 404 (e.g. a proxy page) as routeMissing", async () => {
    mockFetch({ ok: false, status: 404, statusText: "Not Found", json: () => Promise.reject(new SyntaxError("Unexpected token <")) });
    await expect(fetchHubVersion()).rejects.toMatchObject({ status: 404, routeMissing: true });
  });

  it("does not flag a handler 404 with a JSON error as routeMissing", async () => {
    mockFetch({ ok: false, status: 404, statusText: "Not Found", json: () => Promise.resolve({ error: "nope" }) });
    await expect(fetchHubVersion()).rejects.toMatchObject({ status: 404, message: "nope", routeMissing: false });
  });

  it("requests the version uncached", async () => {
    const fn = mockFetch({ json: () => Promise.resolve({ version: "x" }) });
    await fetchHubVersion();
    expect(fn.mock.calls[0][1]).toMatchObject({ cache: "no-store" });
  });

  it("does not flag other failures as routeMissing", async () => {
    mockFetch({ ok: false, status: 502, statusText: "Bad Gateway", json: () => Promise.reject(new SyntaxError("bad json")) });
    await expect(fetchHubVersion()).rejects.toMatchObject({ status: 502, routeMissing: false });
  });
});
