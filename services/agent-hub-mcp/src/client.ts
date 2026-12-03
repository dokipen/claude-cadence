import { getHubConfig, REQUEST_TIMEOUT_MS } from "./config.js";

/** Raised for any failed hub request; the message is safe to show to the agent. */
export class HubError extends Error {
  constructor(
    message: string,
    readonly status?: number
  ) {
    super(message);
    this.name = "HubError";
  }
}

const STATUS_HINTS: Record<number, string> = {
  400: "bad request",
  401:
    "unauthenticated — set HUB_API_TOKEN to a valid hub token, and send from an agentd session " +
    "(its session token is missing or malformed)",
  403:
    "forbidden — the target is not an agent session (e.g. a shell), or the hub could not verify " +
    "your session token (if agentd restarted meanwhile, just send again)",
  404: "not found",
  409: "conflict — the target session is not running",
  413: "payload too large — text exceeds the hub's 4 KiB limit",
  429: "rate limited — wait before sending again",
  502:
    "agent RPC failure — the target's agentd is offline or unreachable, or the message " +
    "was only partially delivered (do not blindly resend)",
  503: "hub unavailable",
  504: "agent timed out — the target's agentd did not answer in time; the message may or may not have been delivered",
};

function describeStatus(status: number): string {
  return STATUS_HINTS[status] ?? "request failed";
}

/** The base URL without credentials, query or fragment, safe to show. */
function displayUrl(baseUrl: string): string {
  try {
    const u = new URL(baseUrl);
    return `${u.origin}${u.pathname}`;
  } catch {
    return "(unparseable URL)";
  }
}

/**
 * Hint for a 401 when no bearer token was sent. The usual cause (#842): the
 * hub requires a REST token that its reverse proxy adds, and AGENT_HUB_URL
 * points at the hub directly (agentd on the hub's own host, with
 * hub.url ws://127.0.0.1:...), so the request skips the proxy.
 */
// The hub's bearer-auth rejection (tokenAuth in services/agent-hub/internal/rest/middleware.go).
// Session-token 401s ("missing X-Agent-Session-Token ...") must keep the generic hint.
const BEARER_AUTH_401 = /missing or invalid authorization header/;

function unauthenticatedWithoutToken(baseUrl: string): string {
  return (
    `unauthenticated — the hub rejected a request to ${displayUrl(baseUrl)} sent without a bearer token ` +
    "(HUB_API_TOKEN is unset). If the hub's proxy adds the token, point sessions at the proxy: " +
    "set hub.api_url in this host's agentd config (it becomes AGENT_HUB_URL) and restart agentd. " +
    "Otherwise provide HUB_API_TOKEN to sessions"
  );
}

/** Extract the hub's JSON `error` field, falling back to a trimmed raw body. */
function extractError(body: string): string | undefined {
  if (!body) return undefined;
  try {
    const parsed = JSON.parse(body) as unknown;
    if (parsed && typeof parsed === "object" && "error" in parsed) {
      const err = (parsed as { error: unknown }).error;
      if (typeof err === "string" && err !== "") return err;
    }
  } catch {
    // not JSON
  }
  const trimmed = body.trim();
  return trimmed === "" ? undefined : trimmed.slice(0, 500);
}

export interface HubRequest {
  method: "GET" | "POST";
  /** Path relative to the base URL, starting with `/`. */
  path: string;
  query?: Record<string, string>;
  body?: unknown;
  /** Extra request headers. Values may be secrets: never log them. */
  headers?: Record<string, string>;
}

/**
 * Perform a request against the agent-hub REST API and return the parsed JSON
 * body. Throws ConfigError (from config) or HubError.
 */
export async function hubRequest(req: HubRequest): Promise<unknown> {
  const { baseUrl, token } = getHubConfig();

  let url = `${baseUrl}${req.path}`;
  if (req.query && Object.keys(req.query).length > 0) {
    url += `?${new URLSearchParams(req.query).toString()}`;
  }

  const headers: Record<string, string> = { Accept: "application/json", ...req.headers };
  if (req.body !== undefined) headers["Content-Type"] = "application/json";
  if (token) headers["Authorization"] = `Bearer ${token}`;

  let res: Response;
  try {
    res = await fetch(url, {
      method: req.method,
      headers,
      body: req.body !== undefined ? JSON.stringify(req.body) : undefined,
      signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS),
      redirect: "error",
    });
  } catch (error) {
    const name = error instanceof Error ? error.name : "";
    if (name === "TimeoutError" || name === "AbortError") {
      throw new HubError(`${req.method} ${req.path} timed out after ${REQUEST_TIMEOUT_MS / 1000}s`);
    }
    throw new HubError(
      `${req.method} ${req.path} failed: ${error instanceof Error ? error.message : String(error)}`
    );
  }

  const text = await res.text();

  if (!res.ok) {
    const hubMsg = extractError(text);
    const hint =
      res.status === 401 && !token && hubMsg !== undefined && BEARER_AUTH_401.test(hubMsg)
        ? unauthenticatedWithoutToken(baseUrl)
        : describeStatus(res.status);
    throw new HubError(
      `agent-hub returned HTTP ${res.status} (${hint})` + (hubMsg ? `: ${hubMsg}` : ""),
      res.status
    );
  }

  if (text.trim() === "") return {};
  try {
    return JSON.parse(text) as unknown;
  } catch {
    throw new HubError(`agent-hub returned a non-JSON response (HTTP ${res.status})`, res.status);
  }
}
