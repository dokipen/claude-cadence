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
    const networkError = toNetworkError(error, url);
    if (networkError) throw networkError;
    if (process.env.DEBUG) {
      process.stderr.write(`Auth refresh failed: ${error instanceof Error ? error.message : String(error)}\n`);
    }
    return null;
  }
}

async function tryAuth(url: string): Promise<string | null> {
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
      return newToken;
    } catch (error) {
      // An unreachable server will not be reachable for the PAT exchange either;
      // surface the network failure instead of a misleading auth error.
      const networkError = toNetworkError(error, url);
      if (networkError) throw networkError;
      if (process.env.DEBUG) {
        process.stderr.write(`Auth refresh failed: ${error instanceof Error ? error.message : String(error)}\n`);
      }
      // Fall through to gh auth token
    }
  }

  // Fall back to gh auth token via PAT exchange
  return exchangeGhPat(url);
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
          throw new Error(
            "Authentication failed: token expired and automatic re-authentication failed. " +
            "Run `gh auth login` to re-authenticate, or set ISSUES_AUTH_TOKEN to a valid token."
          );
        }
        authRetried = true;
        const newToken = await tryAuth(url);
        if (!newToken) {
          throw new Error(
            "Authentication failed: token expired and automatic re-authentication failed. " +
            "Run `gh auth login` to re-authenticate, or set ISSUES_AUTH_TOKEN to a valid token."
          );
        }

        // Switch to refreshed-token client and retry (stays in the loop for 429 protection)
        const retryClient = createRawClient(url, newToken);
        currentRequest = retryClient.request.bind(retryClient) as typeof currentRequest;
      }
    }
  };

  return client;
}
