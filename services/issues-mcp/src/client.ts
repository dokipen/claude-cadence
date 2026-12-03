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

/** Human-readable name of where the API URL came from, for messages. */
export function describeApiUrlSource(source: ApiUrlSource): string {
  switch (source) {
    case "env":
      return "ISSUES_API_URL";
    case "cli-config":
      return "~/.issues-cli/config.json apiUrl";
    case "claude-md":
    case "claude-md-untrusted":
      return "CLAUDE.md api_url";
    case "default":
      return "built-in default";
  }
}

/**
 * Describes the issues server for messages: the display URL plus where it
 * came from, e.g. `https://x/graphql (from CLAUDE.md api_url)`.
 */
export function describeServer(url: string, source: ApiUrlSource): string {
  return `${displayUrl(url)} (from ${describeApiUrlSource(source)})`;
}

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
export function toRedirectRefusedError(error: unknown, url: string, source: ApiUrlSource): Error | null {
  if (!isRefusedRedirect(error)) return null;
  return new Error(
    `Issues server at ${describeServer(url, source)} answered with an HTTP redirect, which issues-mcp does not follow ` +
    "(so credentials are never forwarded to another host). Set the URL to the final GraphQL endpoint: " +
    "check ISSUES_API_URL, ~/.issues-cli/config.json apiUrl, or the CLAUDE.md Ticket Provider api_url.",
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
export function toNotIssuesApiError(error: unknown, url: string, source: ApiUrlSource): Error | null {
  const redirectRefused = toRedirectRefusedError(error, url, source);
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
    `Issues server at ${describeServer(url, source)} did not answer as an issues API (HTTP ${status}). ` +
    "Check ISSUES_API_URL, ~/.issues-cli/config.json apiUrl, or the CLAUDE.md Ticket Provider api_url.",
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
 * Raised instead of sending anything to a CLAUDE.md `api_url` that failed the
 * trust gate (see resolveApiUrl).
 */
export class UntrustedServerError extends Error {
  constructor(url: string) {
    super(
      `issues-mcp will not send credentials to ${displayUrl(url)} (from CLAUDE.md api_url): ` +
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
  if (server.source === "claude-md-untrusted") throw new UntrustedServerError(server.url);
  return server;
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
    const networkError = toNetworkError(error, server.url);
    if (networkError) throw networkError;
    const notIssuesApi = toNotIssuesApiError(error, server.url, server.source);
    if (notIssuesApi) throw notIssuesApi;
    if (process.env.DEBUG) {
      process.stderr.write(`Auth refresh failed: ${error instanceof Error ? error.message : String(error)}\n`);
    }
    return null;
  }
}

async function tryAuth(server: ResolvedApiUrl): Promise<string | null> {
  // A refresh that says "not an issues API" is held, not thrown: the PAT
  // exchange still gets a chance, and the held error is thrown only if it
  // also yields no token.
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
      return newToken;
    } catch (error) {
      // An unreachable server will not be reachable for the PAT exchange either;
      // surface the network failure instead of a misleading auth error.
      const networkError = toNetworkError(error, server.url);
      if (networkError) throw networkError;
      refreshNotIssuesApi = toNotIssuesApiError(error, server.url, server.source);
      if (process.env.DEBUG) {
        process.stderr.write(`Auth refresh failed: ${error instanceof Error ? error.message : String(error)}\n`);
      }
      // Fall through to gh auth token
    }
  }

  // Fall back to gh auth token via PAT exchange
  const newToken = await exchangeGhPat(server);
  if (newToken === null && refreshNotIssuesApi) throw refreshNotIssuesApi;
  return newToken;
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

function reauthFailedError(server: ResolvedApiUrl): Error {
  return new Error(
    `Authentication failed against issues server ${describeServer(server.url, server.source)}: token expired and automatic re-authentication failed. ` +
    "Run `gh auth login` to re-authenticate, or set ISSUES_AUTH_TOKEN to a valid token."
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
      throw new UntrustedServerError(server.url);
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
          throw toNetworkError(error, url) ?? toRedirectRefusedError(error, url, server.source) ?? error;
        }

        if (authRetried) {
          throw reauthFailedError(server);
        }
        authRetried = true;
        const newToken = await tryAuth(server);
        if (!newToken) {
          throw reauthFailedError(server);
        }

        // Switch to refreshed-token client and retry (stays in the loop for 429 protection)
        const retryClient = createRawClient(url, newToken);
        currentRequest = retryClient.request.bind(retryClient) as typeof currentRequest;
      }
    }
  };

  return client;
}
