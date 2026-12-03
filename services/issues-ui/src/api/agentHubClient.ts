import { fromJson } from "@bufbuild/protobuf";
import type { JsonValue } from "@bufbuild/protobuf";
import type { Agent, Session } from "../types";
import { AgentSchema, SessionSchema } from "../gen/hub/v1/hub_pb";

const BASE_PATH = "/api/v1";

export class HubError extends Error {
  constructor(
    public status: number,
    message: string,
    /**
     * True for a 404 that did not come from a hub handler (no JSON error body),
     * i.e. the running agent-hub predates the route. Handler 404s such as
     * "agent not found" always carry a JSON `error`.
     */
    public routeMissing = false,
  ) {
    super(message);
    this.name = "HubError";
  }
}

/** @internal Use typed endpoint wrappers (e.g. fetchAgents) instead of calling hubFetch directly. */
export async function hubFetch<T>(
  path: string,
  options?: RequestInit,
  validate?: (data: unknown) => T,
): Promise<T> {
  const url = `${BASE_PATH}${path}`;
  const headers: Record<string, string> = { ...options?.headers as Record<string, string> };
  if (options?.body != null) {
    headers["Content-Type"] = "application/json";
  }
  const res = await fetch(url, { ...options, headers });

  if (!res.ok) {
    let message = res.statusText;
    let handlerError = false;
    try {
      const body = await res.json();
      if (typeof body.error === "string") {
        message = body.error.slice(0, 200);
        handlerError = true;
      }
    } catch {
      // use statusText
    }
    throw new HubError(res.status, message, res.status === 404 && !handlerError);
  }

  const data = await res.json();

  if (validate) {
    return validate(data);
  }

  return data as T;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function parseAgent(data: unknown, index: number): Agent {
  try {
    // ignoreUnknownFields: server may add new fields before proto is updated
    // Cast to Agent: fromJson returns the generated type (status: string); our
    // exported Agent narrows status to AgentStatus. The cast is intentional —
    // proto3 strings can carry unexpected values at runtime, but we enforce the
    // union at the type level for all downstream consumers.
    return fromJson(AgentSchema, data as JsonValue, { ignoreUnknownFields: true }) as unknown as Agent;
  } catch (e) {
    throw new HubError(502, `Invalid agent at index ${index}: ${e instanceof Error ? e.message : String(e)}`);
  }
}

function validateAgentsResponse(data: unknown): { agents: Agent[] } {
  if (!isRecord(data)) {
    throw new HubError(502, "Invalid response: expected object");
  }
  if (!Array.isArray(data.agents)) {
    throw new HubError(502, 'Invalid response: missing or invalid "agents" array');
  }
  return { agents: data.agents.map(parseAgent) };
}

export async function fetchAgents(repo?: string): Promise<{ agents: Agent[] }> {
  const path = repo ? `/agents?repo=${encodeURIComponent(repo)}` : "/agents";
  return hubFetch(path, undefined, validateAgentsResponse);
}

export interface AgentConfigReport {
  name: string;
  status: string;
  lastSeen: string;
  version: string;
  hostname: string;
  os: string;
  arch: string;
  path: string;
  /** Redacted config as reported by agentd; null when the agent has not reported one. */
  config: Record<string, unknown> | null;
  /** Redacted config rendered as YAML; null when the hub does not send it (older hubs). */
  configYaml: string | null;
  /**
   * Where configYaml came from: "file" = the config file as written (comments
   * and order preserved); "parsed" = agentd is too old to send the file, so the
   * hub rendered the parsed config (defaults included, no comments).
   */
  configSource: AgentConfigSource | null;
}

export type AgentConfigSource = "file" | "parsed";

function configSource(v: unknown): AgentConfigSource | null {
  return v === "file" || v === "parsed" ? v : null;
}

function str(v: unknown): string {
  return typeof v === "string" ? v : "";
}

function validateAgentConfigReport(data: unknown): AgentConfigReport {
  if (!isRecord(data) || typeof data.name !== "string") {
    throw new HubError(502, "Invalid agent config response: expected object with name");
  }
  const config = data.config;
  if (config != null && !isRecord(config)) {
    throw new HubError(502, 'Invalid agent config response: "config" must be an object or null');
  }
  return {
    name: data.name,
    status: str(data.status),
    lastSeen: str(data.last_seen),
    version: str(data.version),
    hostname: str(data.hostname),
    os: str(data.os),
    arch: str(data.arch),
    path: str(data.path),
    config: config ?? null,
    configYaml: typeof data.config_yaml === "string" ? data.config_yaml : null,
    configSource: configSource(data.config_source),
  };
}

/** Fetch the read-only, hub-redacted config of an agentd instance. */
export async function fetchAgentConfig(name: string): Promise<AgentConfigReport> {
  return hubFetch(`/agents/${encodeURIComponent(name)}/config`, undefined, validateAgentConfigReport);
}

export interface HubVersion {
  version: string;
  /** RFC 3339 commit time of the hub build; "" when the hub does not report one. */
  commitTime: string;
}

function validateHubVersion(data: unknown): HubVersion {
  if (!isRecord(data) || typeof data.version !== "string") {
    throw new HubError(502, 'Invalid version response: missing "version"');
  }
  return { version: data.version, commitTime: str(data.commit_time) };
}

/**
 * Fetch the agent-hub build version and commit time. Throws HubError with
 * routeMissing=true when the running hub predates the version endpoint.
 */
export async function fetchHubVersion(): Promise<HubVersion> {
  return hubFetch("/version", { cache: "no-store" }, validateHubVersion);
}

export const VALID_SESSION_STATES = ["creating", "running", "stopped", "error", "destroying"] as const;

function parseSession(data: unknown): Session {
  try {
    // ignoreUnknownFields: server may add new fields before proto is updated
    return fromJson(SessionSchema, data as JsonValue, { ignoreUnknownFields: true });
  } catch (e) {
    throw new HubError(502, `Invalid session response: ${e instanceof Error ? e.message : String(e)}`);
  }
}

export interface AgentSessions {
  agentName: string;
  sessions: Session[];
}

function validateAllSessionsResponse(data: unknown): AgentSessions[] {
  if (!isRecord(data) || !Array.isArray(data.agents)) {
    throw new HubError(502, 'Invalid sessions response: missing "agents" array');
  }
  return (data.agents as unknown[]).map((entry, i) => {
    if (!isRecord(entry) || typeof entry.agent_name !== "string") {
      throw new HubError(502, `Invalid sessions response: entry ${i} missing agent_name`);
    }
    const sessions = Array.isArray(entry.sessions)
      ? entry.sessions.map((s) => parseSession(s))
      : [];
    return { agentName: entry.agent_name, sessions };
  });
}

export async function fetchAllSessions(): Promise<AgentSessions[]> {
  return hubFetch("/sessions", undefined, validateAllSessionsResponse);
}

function validateSessionEnvelope(data: unknown): Session {
  if (!isRecord(data) || !isRecord(data.session)) {
    throw new HubError(502, 'Invalid session response: expected object with "session" key');
  }
  return parseSession(data.session);
}

/**
 * Fetch a single session. Unlike the bulk list (which is metadata-only, see
 * issue #685), this response includes promptContext/promptType.
 */
export async function fetchSession(agentName: string, sessionId: string): Promise<Session> {
  return hubFetch(
    `/agents/${encodeURIComponent(agentName)}/sessions/${encodeURIComponent(sessionId)}`,
    undefined,
    validateSessionEnvelope,
  );
}

export async function deleteSession(agentName: string, sessionId: string): Promise<void> {
  try {
    await hubFetch(
      `/agents/${encodeURIComponent(agentName)}/sessions/${encodeURIComponent(sessionId)}?force=true`,
      { method: "DELETE" },
    );
  } catch (err) {
    if (err instanceof HubError && err.status === 404) {
      // Session already gone — treat as success
      return;
    }
    throw err;
  }
}

export async function sendSessionInput(
  agentName: string,
  sessionId: string,
  text: string,
): Promise<void> {
  await hubFetch(`/agents/${encodeURIComponent(agentName)}/sessions/${encodeURIComponent(sessionId)}/input`, {
    method: "POST",
    body: JSON.stringify({ text }),
  });
}

export async function createSession(
  agentName: string,
  profile: string,
  sessionName: string,
  extraArgs?: string[],
): Promise<Session> {
  const body: Record<string, unknown> = {
    agent_profile: profile,
    session_name: sessionName,
    ...(extraArgs ? { extra_args: extraArgs } : {}),
  };
  return hubFetch(
    `/agents/${encodeURIComponent(agentName)}/sessions`,
    { method: "POST", body: JSON.stringify(body) },
    validateSessionEnvelope,
  );
}
