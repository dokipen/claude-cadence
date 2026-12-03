import { GraphQLClient } from "graphql-request";
import { gql } from "graphql-request";
import {
  getApiUrl,
  getAuthToken,
  getRefreshToken,
  getGhPat,
  setResolvedAuthToken,
  setResolvedRefreshToken,
} from "./config.js";

const MAX_RETRIES = 3;
const BASE_BACKOFF_MS = 1000;
const MAX_RETRY_AFTER_MS = 30_000;

const AUTHENTICATE_WITH_PAT = gql`
  mutation AuthenticateWithGitHubPAT($token: String!) {
    authenticateWithGitHubPAT(token: $token) {
      token
      refreshToken
    }
  }
`;

const REFRESH_TOKEN_MUTATION = gql`
  mutation RefreshToken($refreshToken: String!) {
    refreshToken(refreshToken: $refreshToken) {
      token
      refreshToken
    }
  }
`;

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function createRawClient(url: string, token?: string): GraphQLClient {
  const headers: Record<string, string> = {};
  if (token) {
    headers["Authorization"] = `Bearer ${token}`;
  }
  return new GraphQLClient(url, { headers });
}

export function isAuthError(error: unknown): boolean {
  const err = error as { response?: { errors?: Array<{ extensions?: { code?: string } }> } };
  return err?.response?.errors?.some(
    (e) => e?.extensions?.code === "UNAUTHENTICATED"
  ) ?? false;
}

export function is429Error(error: unknown): boolean {
  if (error === null || error === undefined) {
    return false;
  }
  const err = error as {
    response?: {
      status?: number;
      errors?: Array<{ extensions?: { code?: string } }>;
    };
  };
  if (err?.response?.status === 429) {
    return true;
  }
  return err?.response?.errors?.some(
    (e) => e?.extensions?.code === "TOO_MANY_REQUESTS"
  ) ?? false;
}

export function getRetryAfterMs(error: unknown): number | null {
  const err = error as {
    response?: {
      errors?: Array<{ extensions?: { retryAfter?: number } }>;
    };
  };
  const errors = err?.response?.errors;
  if (!errors) {
    return null;
  }
  for (const e of errors) {
    const retryAfter = e?.extensions?.retryAfter;
    if (typeof retryAfter === "number" && retryAfter > 0) {
      return Math.min(retryAfter * 1000, MAX_RETRY_AFTER_MS);
    }
  }
  return null;
}

/**
 * Raised when the issues server cannot be reached at all (DNS failure,
 * connection refused, host unreachable, ...), as opposed to the server
 * rejecting the credentials.
 */
export class NetworkError extends Error {
  constructor(message: string, options?: { cause?: unknown }) {
    super(message, options);
    this.name = "NetworkError";
  }
}

// Keep in sync with services/issues-cli/src/network.ts

interface NetFields {
  code?: unknown;
  address?: unknown;
  hostname?: unknown;
  port?: unknown;
  errors?: unknown;
  cause?: unknown;
}

// Socket errno codes (ECONNREFUSED, EAI_AGAIN...) and undici UND_ERR_* codes.
// Rejects Node ERR_* codes such as ERR_INVALID_URL: those are not network failures.
const ERROR_CODE_RE = /^(?:E(?!RR)[A-Z][A-Z0-9_]*|UND_ERR_[A-Z0-9_]+)$/;

function asFields(value: unknown): NetFields | null {
  return typeof value === "object" && value !== null ? (value as NetFields) : null;
}

/** Non-empty string, else undefined. */
function nonEmpty(value: unknown): string | undefined {
  return typeof value === "string" && value !== "" ? value : undefined;
}

/** An error code such as "ECONNREFUSED" or "UND_ERR_CONNECT_TIMEOUT", else undefined. */
function validCode(value: unknown): string | undefined {
  const s = nonEmpty(value);
  return s !== undefined && ERROR_CODE_RE.test(s) ? s : undefined;
}

function hasLocation(f: NetFields): boolean {
  return nonEmpty(f.address) !== undefined || nonEmpty(f.hostname) !== undefined;
}

/**
 * Formats a code with the address (or hostname) of `loc`: "CODE", "CODE addr",
 * "CODE addr:port", "CODE [ipv6]:port" or "CODE host".
 */
function formatCoded(code: string, loc: NetFields | undefined): string {
  const address = nonEmpty(loc?.address);
  if (address) {
    const port = loc?.port;
    if (typeof port === "number" || nonEmpty(port) !== undefined) {
      const host = address.includes(":") ? `[${address}]` : address;
      return `${code} ${host}:${String(port)}`;
    }
    return `${code} ${address}`;
  }
  const hostname = nonEmpty(loc?.hostname);
  return hostname ? `${code} ${hostname}` : code;
}

/**
 * Describes the low-level network failure behind a fetch error, e.g.
 * "EHOSTUNREACH 192.168.86.28:443", "ENOTFOUND issues.example" or "ECONNREFUSED".
 * Reads `err.cause`; undici wraps multi-address connect failures in an
 * AggregateError whose `errors` entries carry the code/address.
 * The code is the cause's own (if valid), else the first entry's valid code.
 * The address/hostname comes from the cause, else the first coded entry, else
 * the first entry with an address/hostname.
 * Returns null when no valid error code can be found.
 */
export function describeNetworkError(err: unknown): string | null {
  const cause = asFields(asFields(err)?.cause);
  if (!cause) return null;

  const entries = Array.isArray(cause.errors)
    ? cause.errors.map(asFields).filter((e): e is NetFields => e !== null)
    : [];
  const entry =
    entries.find((e) => validCode(e.code) !== undefined) ?? entries.find(hasLocation);

  const code = validCode(cause.code) ?? validCode(entry?.code);
  if (!code) return null;

  return formatCoded(code, hasLocation(cause) ? cause : entry);
}

/**
 * Removes any `user:pass@` userinfo from a URL (with or without a scheme) so
 * credentials never reach error messages. An `@` in the path or query is kept.
 */
export function redactUrl(url: string): string {
  return url.replace(/^((?:(?:[a-z][a-z0-9+.-]*:)?\/\/)?)[^/?#]*@/i, "$1");
}

/**
 * If `error` is a transport-level failure (no GraphQL response, and either a
 * coded cause or undici's bare "fetch failed"), returns a NetworkError
 * describing it; otherwise returns null. Credentials in `url` are redacted.
 */
export function toNetworkError(error: unknown, url: string): NetworkError | null {
  if (error instanceof NetworkError) return error;
  if (typeof error !== "object" || error === null) return null;
  if ((error as { response?: unknown }).response !== undefined) return null;
  const message = error instanceof Error ? error.message : String((error as { message?: unknown }).message ?? "");
  const detail = describeNetworkError(error);
  if (!detail && message !== "fetch failed") return null;
  return new NetworkError(
    `Cannot reach issues server at ${redactUrl(url)}: ${message}${detail ? ` (${detail})` : ""}`,
    { cause: error },
  );
}

/**
 * A token refresh failed for a reason other than the server rejecting the
 * refresh token: HTTP 5xx, rate limiting, or a GraphQL error with a non-auth
 * code (#812). Not an expired login, so it must not be reported as one.
 * (An unreachable server is a NetworkError instead.)
 */
export class RefreshFailedError extends Error {
  constructor(message: string, cause: unknown) {
    super(message, { cause });
    this.name = "RefreshFailedError";
  }
}

// Keep stripTerminalControls, sanitizeServerText, capText and redactSecret in
// sync with services/issues-cli/src/sanitize.ts, and isRequestError, graphQLErrorsOf,
// refreshRejectionReason, describeUnexpectedResponse and describeRequestFailure
// with services/issues-cli/src/request-errors.ts (#812): the MCP server ships
// a self-contained bundle, so it has its own copy.

/** Longest server-supplied text passed on in one piece. */
export const SERVER_TEXT_MAX = 200;

// Escape sequences: CSI (ESC [ ... final byte), OSC (ESC ] ... BEL or ST),
// DCS/SOS/PM/APC strings (ESC P/X/^/_ ... ST), any other escape (ESC, optional
// intermediates, final byte: ESC c, ESC 7, ESC ( B ...), and 8-bit CSI.
// An unterminated OSC or DCS string swallows the rest: dropping text is safer.
const ESCAPE_SEQUENCE_RE =
  /\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?|\x1b[PX^_][^\x1b]*(?:\x1b\\)?|\x1b[ -/]*[0-~]|\x9b[0-?]*[ -/]*[@-~]/g;
// C0 controls, DEL and C1 controls.
const CONTROL_RE = /[\x00-\x1f\x7f-\x9f]/g;
// The same, except line feed and tab.
const CONTROL_KEEP_LINES_RE = /[\x00-\x08\x0b-\x1f\x7f-\x9f]/g;
// Invisible format characters, removed outright: bidi marks, embeddings,
// overrides and isolates (which can reorder what is displayed), zero-width
// space, non-joiner and joiner, word joiner, BOM, and the tag block (which can
// hide text from a reader but not from an agent). Written as escapes: the
// characters themselves in this source would be a Trojan Source hazard.
const INVISIBLE_RE = /[\u{61c}\u{200b}-\u{200f}\u{202a}-\u{202e}\u{2060}\u{2066}-\u{2069}\u{feff}\u{e0000}-\u{e007f}]/gu;

/**
 * Strip escape sequences, control characters and invisible format characters
 * (bidi controls, zero-width characters, tags). Each control becomes a space;
 * with `keepLineBreaks`, line feeds and tabs are kept.
 */
export function stripTerminalControls(text: string, keepLineBreaks = false): string {
  return text
    .replace(ESCAPE_SEQUENCE_RE, "")
    .replace(keepLineBreaks ? CONTROL_KEEP_LINES_RE : CONTROL_RE, " ")
    .replace(INVISIBLE_RE, "");
}

/**
 * Make text that came from the server safe to pass to a terminal, a log or an
 * agent as one line: strips escape sequences, control characters and invisible
 * format characters, collapses whitespace (line breaks included), and caps the
 * length.
 */
export function sanitizeServerText(text: string, max: number = SERVER_TEXT_MAX): string {
  return capText(stripTerminalControls(text).replace(/\s+/g, " ").trim(), max);
}

/** Cap `text` at `max` code points, ending in an ellipsis when cut. */
export function capText(text: string, max: number): string {
  const chars = Array.from(text); // By code point, so the cut never splits a surrogate pair.
  return chars.length > max ? `${chars.slice(0, max - 1).join("")}…` : text;
}

/**
 * Replace `secret` in a request error, in place, with "[redacted]".
 *
 * A graphql-request ClientError embeds the request variables in its message
 * (and so its stack) and keeps them in `request.variables`. When such an error
 * is kept as a `cause`, Node prints all of that if the error is ever logged
 * or goes uncaught.
 */
export function redactSecret(error: unknown, secret: string): void {
  if (typeof error !== "object" || error === null || !secret) return;
  const scrub = (holder: unknown, key: string): void => {
    if (typeof holder !== "object" || holder === null) return;
    const value = (holder as Record<string, unknown>)[key];
    if (typeof value === "string" && value.includes(secret)) {
      (holder as Record<string, unknown>)[key] = value.split(secret).join("[redacted]");
    }
  };
  const e = error as { request?: { variables?: unknown }; response?: { errors?: unknown } };
  try {
    scrub(e, "message");
    scrub(e, "stack");
    const variables = e.request?.variables;
    if (typeof variables === "object" && variables !== null) {
      for (const key of Object.keys(variables)) scrub(variables, key);
    }
    const errors = e.response?.errors;
    if (Array.isArray(errors)) {
      for (const entry of errors) scrub(entry, "message");
    }
  } catch {
    // A frozen or exotic error object: nothing more we can do.
  }
}

interface GraphQLErrorShape {
  response?: {
    status?: unknown;
    errors?: Array<{ message?: unknown; extensions?: { code?: unknown } } | null>;
  };
}

function responseOf(error: unknown): GraphQLErrorShape["response"] {
  return typeof error === "object" && error !== null ? (error as GraphQLErrorShape).response : undefined;
}

/** Longest error code passed on; real codes are short. */
const CODE_MAX = 64;
/** GraphQL errors listed in one description; the rest are counted. */
const ERRORS_LISTED = 3;
/** Longest piece of an unexpected response body passed on. */
const BODY_SNIPPET_MAX = 80;

/** Whether `error` carries a server response, as graphql-request's ClientError does. */
export function isRequestError(error: unknown): boolean {
  const response = responseOf(error);
  return typeof response === "object" && response !== null;
}

function graphQLErrorsOf(response: GraphQLErrorShape["response"]) {
  return (Array.isArray(response?.errors) ? response.errors : []).filter(
    (e): e is { message?: unknown; extensions?: { code?: unknown } } => e !== null && typeof e === "object",
  );
}

/**
 * The server's reason when it rejected the refresh itself, else null: a
 * GraphQL UNAUTHENTICATED or FORBIDDEN error (the issues server answers a bad
 * refresh token with UNAUTHENTICATED and an allowlist removal with FORBIDDEN,
 * both as HTTP 200), or a 401. A bare 403 is not a rejection: the issues
 * server never sends one, so it comes from a proxy or captive portal in
 * between, and the stored session may be fine.
 */
export function refreshRejectionReason(error: unknown): string | null {
  const response = responseOf(error);
  if (!response) return null;
  const errors = graphQLErrorsOf(response);
  const rejected = errors.find(
    (e) => e.extensions?.code === "UNAUTHENTICATED" || e.extensions?.code === "FORBIDDEN",
  );
  if (rejected) {
    const text = typeof rejected.message === "string" && rejected.message ? rejected.message : String(rejected.extensions?.code);
    return sanitizeServerText(text);
  }
  if (response.status === 401) {
    const first = errors[0]?.message;
    return typeof first === "string" && first ? sanitizeServerText(first) : "HTTP 401";
  }
  return null;
}

/**
 * graphql-request's errors for a 2xx response that is not a GraphQL result (a
 * captive portal's HTML page, say): "Invalid execution result: ... Got: <body>",
 * or a SyntaxError from parsing a JSON content type. Returns a short
 * description with at most a sanitized snippet of the body, or null for any
 * other error.
 */
export function describeUnexpectedResponse(error: unknown): string | null {
  if (!(error instanceof Error)) return null;
  if (error.message.startsWith("Invalid execution result")) {
    const at = error.message.indexOf("Got:");
    const snippet = at >= 0 ? sanitizeServerText(error.message.slice(at + "Got:".length), BODY_SNIPPET_MAX) : "";
    return `unexpected response from the server (not a GraphQL result)${snippet ? `: ${snippet}` : ""}`;
  }
  if (error instanceof SyntaxError && error.message.includes("JSON")) {
    return "unexpected response from the server (not valid JSON)";
  }
  return null;
}

/**
 * What went wrong with a request, for "refresh failed: <cause>", DEBUG lines
 * and tool errors: "rate limited (HTTP 429)", the sanitized GraphQL messages
 * and codes (prefixed "HTTP <status>: " for an error status), "HTTP <status>",
 * an unexpected response, or the network cause. Never a ClientError's message,
 * which embeds the request (query and variables) and the raw response.
 */
export function describeRequestFailure(error: unknown): string {
  if (is429Error(error)) return "rate limited (HTTP 429)";
  const response = responseOf(error);
  const errors = graphQLErrorsOf(response);
  const status = typeof response?.status === "number" ? response.status : undefined;
  if (errors.length > 0) {
    const listed = errors.slice(0, ERRORS_LISTED).map((e) => {
      const message = typeof e.message === "string" && e.message ? sanitizeServerText(e.message) : "unknown error";
      const code = typeof e.extensions?.code === "string" ? sanitizeServerText(e.extensions.code, CODE_MAX) : "";
      return code ? `${message} (${code})` : message;
    });
    if (errors.length > ERRORS_LISTED) listed.push(`and ${errors.length - ERRORS_LISTED} more`);
    const messages = listed.join("; ");
    return status !== undefined && status >= 400 ? `HTTP ${status}: ${messages}` : messages;
  }
  if (isRequestError(error)) return status !== undefined ? `HTTP ${status}` : "unexpected response from the server";
  const unexpected = describeUnexpectedResponse(error);
  if (unexpected) return unexpected;
  if (error instanceof Error) {
    const detail = describeNetworkError(error);
    const code = detail?.split(" ")[0];
    return sanitizeServerText(
      detail && code && !error.message.includes(code) ? `${error.message} (${detail})` : error.message,
    );
  }
  return sanitizeServerText(String(error));
}

/** Longest message of this server's own passed on; longer than server text, still bounded. */
export const LOCAL_TEXT_MAX = 500;

/**
 * The text a tool returns for an error it caught. A request error is described
 * from its parts (describeRequestFailure, which also lists at most
 * ERRORS_LISTED GraphQL errors): a ClientError's own message is a JSON dump of
 * the request (query and variables) and the raw response, so it is never
 * passed on. Errors built in this server (validation messages, NetworkError,
 * RefreshFailedError...) keep their text, line breaks included, stripped of
 * escape and control characters and capped at LOCAL_TEXT_MAX: they can still
 * embed server text, such as a project name.
 */
export function toolErrorMessage(error: unknown): string {
  if (error instanceof NetworkError || error instanceof RefreshFailedError) {
    return capText(stripTerminalControls(error.message, true), LOCAL_TEXT_MAX);
  }
  if (isRequestError(error) || describeUnexpectedResponse(error) !== null || describeNetworkError(error) !== null) {
    return describeRequestFailure(error);
  }
  const text = error instanceof Error ? error.message : String(error);
  return capText(stripTerminalControls(text, true), LOCAL_TEXT_MAX);
}

const AUTH_FAILED_MESSAGE =
  "Authentication failed: token expired and automatic re-authentication failed. " +
  "Run `gh auth login` to re-authenticate, or set ISSUES_AUTH_TOKEN to a valid token.";

/**
 * Exchanges a GitHub PAT for API tokens and stores them in memory.
 * Returns the new auth token on success, null if no PAT is available or the exchange fails.
 * Throws NetworkError if the server cannot be reached.
 */
async function exchangeGhPat(url: string): Promise<string | null> {
  const ghPat = getGhPat();
  if (!ghPat) return null;

  try {
    const unauthClient = createRawClient(url);
    const result = await unauthClient.request<{ authenticateWithGitHubPAT: { token: string; refreshToken: string } }>(
      AUTHENTICATE_WITH_PAT,
      { token: ghPat }
    );
    const newToken = result.authenticateWithGitHubPAT.token;
    setResolvedAuthToken(newToken);
    setResolvedRefreshToken(result.authenticateWithGitHubPAT.refreshToken);
    return newToken;
  } catch (error) {
    // The error's message and variables hold the GitHub PAT.
    redactSecret(error, ghPat);
    const networkError = toNetworkError(error, url);
    if (networkError) throw networkError;
    if (process.env.DEBUG) {
      process.stderr.write(`PAT exchange failed: ${describeRequestFailure(error)}\n`);
    }
    return null;
  }
}

/**
 * Gets a new access token: refresh token first, then the gh PAT exchange.
 * `token` is null when neither worked; `rejection` then carries the server's
 * reason for refusing the refresh token, if it did. A refresh that failed for
 * a non-auth reason, with no PAT exchange to fall back on, throws
 * RefreshFailedError (#812).
 */
async function tryAuth(url: string): Promise<{ token: string | null; rejection?: string }> {
  let rejection: string | undefined;
  let refreshFailure: RefreshFailedError | undefined;

  // Try refresh token first
  const refreshToken = getRefreshToken();
  if (refreshToken) {
    try {
      const client = createRawClient(url);
      const result = await client.request<{ refreshToken: { token: string; refreshToken: string } }>(
        REFRESH_TOKEN_MUTATION,
        { refreshToken }
      );
      const newToken = result.refreshToken.token;
      setResolvedAuthToken(newToken);
      setResolvedRefreshToken(result.refreshToken.refreshToken);
      return { token: newToken };
    } catch (error) {
      // The error's message and variables hold the refresh token.
      redactSecret(error, refreshToken);
      // An unreachable server will not be reachable for the PAT exchange either;
      // surface the network failure instead of a misleading auth error.
      const networkError = toNetworkError(error, url);
      if (networkError) throw networkError;
      if (process.env.DEBUG) {
        process.stderr.write(`Auth refresh failed: ${describeRequestFailure(error)}\n`);
      }
      const reason = refreshRejectionReason(error);
      if (reason !== null) {
        rejection = reason;
      } else {
        refreshFailure = new RefreshFailedError(`refresh failed: ${describeRequestFailure(error)}`, error);
      }
      // Fall through to gh auth token
    }
  }

  // Fall back to gh auth token via PAT exchange
  const token = await exchangeGhPat(url);
  if (token === null && refreshFailure) {
    // Not an expired login: report what actually went wrong with the refresh.
    throw refreshFailure;
  }
  return { token, rejection };
}

/**
 * Bootstraps authentication at startup if no token is available.
 * Tries gh auth token -> PAT exchange and stores the resulting tokens.
 * Returns true on success, false if no PAT is available or auth fails.
 */
export async function bootstrapAuth(): Promise<boolean> {
  if (getAuthToken()) return true;

  const url = getApiUrl();
  const newToken = await exchangeGhPat(url);
  return newToken !== null;
}

/**
 * Returns a GraphQL client with 429 retry logic using exponential backoff
 * and automatic re-authentication on UNAUTHENTICATED errors via refresh token
 * or gh auth token exchange.
 */
export function getClient(): GraphQLClient {
  const url = getApiUrl();
  const token = getAuthToken();
  const client = createRawClient(url, token);

  const originalRequest = client.request.bind(client) as typeof client.request;

  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  (client as any).request = async (documentOrOptions: any, variables?: any, requestHeaders?: any) => {
    let attempt = 0;
    let currentRequest = originalRequest;
    let authRetried = false;

    while (true) {
      try {
        return await currentRequest(documentOrOptions, variables, requestHeaders);
      } catch (error: unknown) {
        if (is429Error(error)) {
          if (attempt >= MAX_RETRIES) {
            throw error;
          }
          const retryAfterMs = getRetryAfterMs(error);
          const backoffMs = retryAfterMs ?? BASE_BACKOFF_MS * Math.pow(2, attempt);
          const delaySec = Math.ceil(backoffMs / 1000);
          process.stderr.write(`Rate limited. Retrying in ${delaySec}s... (attempt ${attempt + 1}/${MAX_RETRIES})\n`);
          await sleep(backoffMs);
          attempt++;
          continue;
        }

        if (!isAuthError(error)) {
          throw toNetworkError(error, url) ?? error;
        }

        if (authRetried) {
          throw new Error(AUTH_FAILED_MESSAGE);
        }
        authRetried = true;
        // Throws NetworkError or RefreshFailedError when the server could not refresh.
        const { token: newToken, rejection } = await tryAuth(url);
        if (!newToken) {
          throw new Error(rejection ? `${AUTH_FAILED_MESSAGE} Refresh token rejected: ${rejection}` : AUTH_FAILED_MESSAGE);
        }

        // Switch to refreshed-token client and retry (stays in the loop for 429 protection)
        const retryClient = createRawClient(url, newToken);
        currentRequest = retryClient.request.bind(retryClient) as typeof currentRequest;
      }
    }
  };

  return client;
}
