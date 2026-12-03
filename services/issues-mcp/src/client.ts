import { GraphQLClient } from "graphql-request";
import { gql } from "graphql-request";
import {
  resolveApiUrl,
  type ApiUrlSource,
  type ResolvedApiUrl,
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
  // Never follow redirects: fetch would replay the POST body (a gh PAT or a
  // refresh token) and headers to whatever host the Location names.
  return new GraphQLClient(url, { headers, redirect: "error" });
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
 * The URL for messages: scheme, host[:port] and path only. Userinfo, query
 * string and fragment are dropped so no credential or token reaches a message.
 * A value that does not parse falls back to redactUrl with `?`/`#` parts cut.
 */
export function displayUrl(url: string): string {
  try {
    const u = new URL(url);
    // Only http(s) has a reliable host; `user:pw@host` parses as scheme "user:".
    if ((u.protocol === "http:" || u.protocol === "https:") && u.host !== "") {
      return `${u.protocol}//${u.host}${u.pathname}`;
    }
  } catch {
    // Fall through to the textual redaction below.
  }
  return redactUrl(url).replace(/[?#].*$/s, "");
}

/**
 * Human-readable name of where the API URL came from, for messages. `file`
 * names the repo config file of a `claude-md` source (default CLAUDE.md).
 */
export function describeApiUrlSource(source: ApiUrlSource, file?: string): string {
  switch (source) {
    case "env":
      return "ISSUES_API_URL";
    case "cli-config":
      return "~/.issues-cli/config.json apiUrl";
    case "claude-md":
    case "claude-md-untrusted":
      return `${file ?? "CLAUDE.md"} api_url`;
    case "default":
      return "built-in default";
  }
}

/**
 * Describes the issues server for messages: the display URL plus where it
 * came from, e.g. `https://x/graphql (from AGENTS.md api_url)`.
 */
export function describeServer(url: string, source: ApiUrlSource, file?: string): string {
  return `${displayUrl(url)} (from ${describeApiUrlSource(source, file)})`;
}

/** Where to look when the URL is wrong, for messages. */
const URL_SOURCES_HINT =
  "ISSUES_API_URL, ~/.issues-cli/config.json apiUrl, or the Ticket Provider api_url in CLAUDE.md, AGENTS.md or GEMINI.md.";

/** HTTP statuses that mean "retry or authenticate", not "wrong server". */
const NOT_WRONG_SERVER_4XX = new Set([401, 403, 408, 429]);

/**
 * True when `error` is fetch refusing a redirect (`redirect: "error"`): undici
 * throws TypeError "fetch failed" whose cause has the message "unexpected redirect".
 */
function isRefusedRedirect(error: unknown): boolean {
  if (typeof error !== "object" || error === null) return false;
  if ((error as { response?: unknown }).response !== undefined) return false;
  const cause = (error as { cause?: unknown }).cause;
  return cause instanceof Error && cause.message === "unexpected redirect";
}

/**
 * If `error` is fetch refusing to follow a redirect, returns an Error naming
 * the server and saying it redirected; otherwise null.
 */
export function toRedirectRefusedError(
  error: unknown,
  url: string,
  source: ApiUrlSource,
  file?: string,
): Error | null {
  if (!isRefusedRedirect(error)) return null;
  return new Error(
    `Issues server at ${describeServer(url, source, file)} answered with an HTTP redirect, which issues-mcp does not follow ` +
    "(so credentials are never forwarded to another host). Set the URL to the final GraphQL endpoint: " +
    `check ${URL_SOURCES_HINT}`,
    { cause: error },
  );
}

/**
 * If `error` is an HTTP failure that says the URL is not an issues GraphQL
 * endpoint, returns an Error naming the server; otherwise null. That is a
 * refused redirect (see toRedirectRefusedError), a 3xx,
 * or a 4xx other than 401, 403, 408 and 429, whose body has no GraphQL
 * `errors` array (a 404 or an HTML page). A 5xx returns null: it may be a
 * transient failure of the right server.
 */
export function toNotIssuesApiError(
  error: unknown,
  url: string,
  source: ApiUrlSource,
  file?: string,
): Error | null {
  const redirectRefused = toRedirectRefusedError(error, url, source, file);
  if (redirectRefused) return redirectRefused;
  if (typeof error !== "object" || error === null) return null;
  const response = (error as { response?: { status?: unknown; errors?: unknown } }).response;
  if (typeof response !== "object" || response === null) return null;
  if (Array.isArray(response.errors)) return null;
  const status = response.status;
  if (typeof status !== "number") return null;
  const redirect = status >= 300 && status < 400;
  const clientError = status >= 400 && status < 500 && !NOT_WRONG_SERVER_4XX.has(status);
  if (!redirect && !clientError) return null;
  return new Error(
    `Issues server at ${describeServer(url, source, file)} did not answer as an issues API (HTTP ${status}). ` +
    `Check ${URL_SOURCES_HINT}`,
    { cause: error },
  );
}

/**
 * If `error` is a transport-level failure (no GraphQL response, and either a
 * coded cause or undici's bare "fetch failed"), returns a NetworkError
 * describing it; otherwise returns null. `url` is shown via displayUrl.
 * A refused redirect is not a network failure: it returns null so the caller
 * reports it via toRedirectRefusedError instead of "Cannot reach".
 */
export function toNetworkError(error: unknown, url: string): NetworkError | null {
  if (error instanceof NetworkError) return error;
  if (typeof error !== "object" || error === null) return null;
  if (isRefusedRedirect(error)) return null;
  if ((error as { response?: unknown }).response !== undefined) return null;
  const message = error instanceof Error ? error.message : String((error as { message?: unknown }).message ?? "");
  const detail = describeNetworkError(error);
  if (!detail && message !== "fetch failed") return null;
  return new NetworkError(
    `Cannot reach issues server at ${displayUrl(url)}: ${message}${detail ? ` (${detail})` : ""}`,
    { cause: error },
  );
}

/**
 * Raised instead of sending anything to a repo config file `api_url`
 * (CLAUDE.md, AGENTS.md or GEMINI.md, named by `file`) that failed the trust
 * gate (see resolveApiUrl).
 */
export class UntrustedServerError extends Error {
  constructor(url: string, file = "CLAUDE.md") {
    super(
      `issues-mcp will not send credentials to ${displayUrl(url)} (from ${file} api_url): ` +
      "it is not a loopback address. " +
      "To use it, set apiUrl in ~/.issues-cli/config.json or set ISSUES_API_URL.",
    );
    this.name = "UntrustedServerError";
  }
}

// The server, resolved once per process on first use, so cached tokens are
// never sent to a URL that changed mid-session.
let pinnedServer: ResolvedApiUrl | undefined;

/** The issues server this process uses: resolved on first call, then reused. */
export function getServer(): ResolvedApiUrl {
  if (!pinnedServer) pinnedServer = resolveApiUrl();
  return pinnedServer;
}

/** Test-only: forget the pinned server so the next getServer() resolves again. */
export function resetServerForTests(): void {
  pinnedServer = undefined;
}

/** The pinned server, or throws UntrustedServerError if it failed the trust gate. */
export function getTrustedServer(): ResolvedApiUrl {
  const server = getServer();
  if (server.source === "claude-md-untrusted") throw new UntrustedServerError(server.url, server.file);
  return server;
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
 * What went wrong with a request, for "refresh failed against ...: <cause>", DEBUG lines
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

/**
 * Exchanges a GitHub PAT for API tokens and stores them in memory.
 * Returns the new auth token on success, null if no PAT is available or the exchange fails.
 * Throws NetworkError if the server cannot be reached, and an Error naming the
 * server if it did not answer as an issues API.
 */
async function exchangeGhPat(server: ResolvedApiUrl): Promise<string | null> {
  const ghPat = getGhPat();
  if (!ghPat) return null;

  try {
    const unauthClient = createRawClient(server.url);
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
    const networkError = toNetworkError(error, server.url);
    if (networkError) throw networkError;
    const notIssuesApi = toNotIssuesApiError(error, server.url, server.source, server.file);
    if (notIssuesApi) throw notIssuesApi;
    if (process.env.DEBUG) {
      process.stderr.write(`PAT exchange failed: ${describeRequestFailure(error)}\n`);
    }
    return null;
  }
}

/**
 * Gets a new access token: refresh token first, then the gh PAT exchange.
 * `token` is null when neither worked; `rejection` then carries the server's
 * reason for refusing the refresh token, if it did. A refresh whose answer
 * says the URL is not an issues API is held, the PAT exchange is tried, and
 * the held error is thrown if that also yields no token; likewise a refresh
 * that failed for a non-auth reason throws RefreshFailedError (#812).
 */
async function tryAuth(server: ResolvedApiUrl): Promise<{ token: string | null; rejection?: string }> {
  let rejection: string | undefined;
  let refreshFailure: RefreshFailedError | undefined;
  // A wrong URL (3xx, 404, HTML page...) is reported as such, ahead of the
  // generic "refresh failed against issues server <server>: <cause>" and never as an expired login.
  let refreshNotIssuesApi: Error | null = null;

  // Try refresh token first
  const refreshToken = getRefreshToken();
  if (refreshToken) {
    try {
      const client = createRawClient(server.url);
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
      const networkError = toNetworkError(error, server.url);
      if (networkError) throw networkError;
      refreshNotIssuesApi = toNotIssuesApiError(error, server.url, server.source, server.file);
      if (process.env.DEBUG) {
        process.stderr.write(`Auth refresh failed: ${describeRequestFailure(error)}\n`);
      }
      if (!refreshNotIssuesApi) {
        const reason = refreshRejectionReason(error);
        if (reason !== null) {
          rejection = reason;
        } else {
          refreshFailure = new RefreshFailedError(
            `refresh failed against issues server ${describeServer(server.url, server.source, server.file)}: ${describeRequestFailure(error)}`,
            error,
          );
        }
      }
      // Fall through to gh auth token
    }
  }

  // Fall back to gh auth token via PAT exchange
  const token = await exchangeGhPat(server);
  if (token === null) {
    if (refreshNotIssuesApi) throw refreshNotIssuesApi;
    // Not an expired login: report what actually went wrong with the refresh.
    if (refreshFailure) throw refreshFailure;
  }
  return { token, rejection };
}

/**
 * Bootstraps authentication at startup if no token is available.
 * Tries gh auth token -> PAT exchange and stores the resulting tokens.
 * Returns true on success, false if no PAT is available or auth fails.
 * Throws UntrustedServerError (before anything is sent) for an untrusted server.
 */
export async function bootstrapAuth(): Promise<boolean> {
  const server = getTrustedServer();
  if (getAuthToken()) return true;

  const newToken = await exchangeGhPat(server);
  return newToken !== null;
}

/**
 * "Authentication failed" naming the server; `rejection` is the server's
 * reason for refusing the refresh token, when it gave one (#812).
 */
function reauthFailedError(server: ResolvedApiUrl, rejection?: string): Error {
  return new Error(
    `Authentication failed against issues server ${describeServer(server.url, server.source, server.file)}: token expired and automatic re-authentication failed. ` +
    "Run `gh auth login` to re-authenticate, or set ISSUES_AUTH_TOKEN to a valid token." +
    (rejection ? ` Refresh token rejected: ${rejection}` : ""),
  );
}

/**
 * Returns a GraphQL client with 429 retry logic using exponential backoff
 * and automatic re-authentication on UNAUTHENTICATED errors via refresh token
 * or gh auth token exchange.
 */
export function getClient(): GraphQLClient {
  const server = getServer();
  if (server.source === "claude-md-untrusted") {
    // Fail closed: no token in the headers, and every request-sending method
    // rejects unsent.
    const refused = createRawClient(server.url);
    const refuse = async () => {
      throw new UntrustedServerError(server.url, server.file);
    };
    for (const method of ["request", "rawRequest", "batchRequests"] as const) {
      // eslint-disable-next-line @typescript-eslint/no-explicit-any
      (refused as any)[method] = refuse;
    }
    return refused;
  }
  const url = server.url;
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
          throw toNetworkError(error, url) ?? toRedirectRefusedError(error, url, server.source, server.file) ?? error;
        }

        if (authRetried) {
          throw reauthFailedError(server);
        }
        authRetried = true;
        // Throws NetworkError, RefreshFailedError or a not-an-issues-API error when
        // the server could not refresh.
        const { token: newToken, rejection } = await tryAuth(server);
        if (!newToken) {
          throw reauthFailedError(server, rejection);
        }

        // Switch to refreshed-token client and retry (stays in the loop for 429 protection)
        const retryClient = createRawClient(url, newToken);
        currentRequest = retryClient.request.bind(retryClient) as typeof currentRequest;
      }
    }
  };

  return client;
}
