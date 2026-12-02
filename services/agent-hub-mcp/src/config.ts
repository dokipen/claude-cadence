// Configuration is read from the environment on every tool call rather than at
// startup. A missing or invalid URL must not stop the server from completing
// the MCP handshake; it surfaces as a tool error explaining what to set.

export class ConfigError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "ConfigError";
  }
}

export interface HubConfig {
  /** Base URL of the agent-hub REST API, including `/api/v1`, no trailing slash. */
  baseUrl: string;
  /** Optional bearer token for the hub. Never log this value. */
  token?: string;
}

export const REQUEST_TIMEOUT_MS = 30_000;
export const MAX_TEXT_BYTES = 4096;

function nonEmpty(value: string | undefined): string | undefined {
  if (value === undefined) return undefined;
  const trimmed = value.trim();
  return trimmed === "" ? undefined : trimmed;
}

function normalizeUrl(raw: string, varName: string): string {
  let parsed: URL;
  try {
    parsed = new URL(raw);
  } catch {
    // Do not echo the value: a malformed URL may still carry credentials.
    throw new ConfigError(`${varName} is not a valid URL`);
  }
  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
    throw new ConfigError(`${varName} must use http or https (got ${parsed.protocol.replace(/:$/, "")})`);
  }
  return raw.replace(/\/+$/, "");
}

/**
 * Resolve the hub base URL:
 *   1. AGENT_HUB_URL (used as-is; should already include `/api/v1`)
 *   2. CADENCE_API_URL + `/api/v1`
 * Throws ConfigError when neither is set or the value is not an http(s) URL.
 */
export function getBaseUrl(): string {
  const hubUrl = nonEmpty(process.env.AGENT_HUB_URL);
  if (hubUrl) return normalizeUrl(hubUrl, "AGENT_HUB_URL");

  const cadenceUrl = nonEmpty(process.env.CADENCE_API_URL);
  if (cadenceUrl) return `${normalizeUrl(cadenceUrl, "CADENCE_API_URL")}/api/v1`;

  throw new ConfigError(
    "agent-hub URL is not configured. Set AGENT_HUB_URL to the hub REST base " +
      "(e.g. https://cadence.example.com/api/v1) or CADENCE_API_URL to the Cadence " +
      "base URL (e.g. https://cadence.example.com; /api/v1 is appended)."
  );
}

export function getToken(): string | undefined {
  return nonEmpty(process.env.HUB_API_TOKEN);
}

/**
 * The calling agent's messaging token (AGENTD_SESSION_TOKEN, set by agentd),
 * if any. The hub derives and verifies the sender from it. Never log it.
 */
export function getSessionToken(): string | undefined {
  return nonEmpty(process.env.AGENTD_SESSION_TOKEN);
}

/**
 * The session id a messaging token names
 * ("<session-id>.<base64url(agent-name)>.<secret>").
 * Keep in step with parseSessionToken in services/agent-hub/internal/rest/agent_messaging.go
 * and newMessageToken in services/agents/internal/session/msgtoken.go: all parse from the
 * right; neither encoded part contains ".".
 */
export function sessionIdFromToken(token: string): string | undefined {
  const j = token.lastIndexOf(".");
  if (j <= 0 || j === token.length - 1) return undefined;
  const i = token.lastIndexOf(".", j - 1);
  if (i <= 0 || i === j - 1) return undefined;
  return token.slice(0, i);
}

/** The calling agent's own session id (set by agentd), if any. */
export function getOwnSessionId(): string | undefined {
  return nonEmpty(process.env.AGENTD_SESSION_ID);
}

export function getHubConfig(): HubConfig {
  return { baseUrl: getBaseUrl(), token: getToken() };
}
