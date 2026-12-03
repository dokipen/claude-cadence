import { GraphQLClient } from "graphql-request";
import { gql } from "graphql-request";
import {
  getApiUrl,
  getAuthToken,
  getStoredAuthToken,
  getRefreshToken,
  setAuthTokens,
  withAuthLock,
} from "./config.js";
import { messageWithNetworkDetail } from "./network.js";
import { deferSignals } from "./signals.js";

const REFRESH_TOKEN_MUTATION = gql`
  mutation RefreshToken($refreshToken: String!) {
    refreshToken(refreshToken: $refreshToken) {
      token
      refreshToken
      user {
        id
        login
      }
    }
  }
`;

interface RefreshResult {
  refreshToken: {
    token: string;
    refreshToken: string;
    user: { id: string; login: string };
  };
}

const MAX_RETRIES = 3;
const BASE_BACKOFF_MS = 1000;
const MAX_RETRY_AFTER_MS = 30_000;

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

/**
 * A token refresh failed for a reason other than the server rejecting the
 * refresh token: network error, timeout, HTTP 5xx, rate limiting, or a GraphQL
 * error with a non-auth code (#812). The stored session is untouched and may
 * well still be valid, so this must not be reported as an expired login.
 */
export class RefreshFailedError extends Error {
  constructor(message: string, cause: unknown) {
    super(message, { cause });
    this.name = "RefreshFailedError";
  }
}

// Keep refreshRejectionReason and describeRefreshFailure in sync with
// services/issues-mcp/src/client.ts (#812): the MCP server ships a
// self-contained bundle, so it has its own copy.

interface GraphQLErrorShape {
  response?: {
    status?: unknown;
    errors?: Array<{ message?: unknown; extensions?: { code?: unknown } } | null>;
  };
}

function responseOf(error: unknown): GraphQLErrorShape["response"] {
  return typeof error === "object" && error !== null ? (error as GraphQLErrorShape).response : undefined;
}

/**
 * The server's reason when it rejected the refresh itself (UNAUTHENTICATED or
 * FORBIDDEN, which the allowlist uses, or HTTP 401/403), else null.
 */
function refreshRejectionReason(error: unknown): string | null {
  const response = responseOf(error);
  if (!response) return null;
  const errors = (response.errors ?? []).filter((e) => e !== null && typeof e === "object");
  const rejected = errors.find(
    (e) => e?.extensions?.code === "UNAUTHENTICATED" || e?.extensions?.code === "FORBIDDEN",
  );
  if (rejected) {
    return typeof rejected.message === "string" && rejected.message ? rejected.message : String(rejected.extensions?.code);
  }
  if (response.status === 401 || response.status === 403) {
    const first = errors[0]?.message;
    return typeof first === "string" && first ? first : `HTTP ${response.status}`;
  }
  return null;
}

/** What went wrong with a refresh that was not rejected, for "refresh failed: <cause>". */
function describeRefreshFailure(error: unknown): string {
  if (is429Error(error)) return "rate limited (HTTP 429)";
  const response = responseOf(error);
  const errors = (response?.errors ?? []).filter((e) => e !== null && typeof e === "object");
  const status = typeof response?.status === "number" ? response.status : undefined;
  if (errors.length > 0) {
    const messages = errors
      .map((e) => {
        const message = typeof e?.message === "string" && e.message ? e.message : "unknown error";
        const code = e?.extensions?.code;
        return typeof code === "string" && code ? `${message} (${code})` : message;
      })
      .join("; ");
    return status !== undefined && status >= 400 ? `HTTP ${status}: ${messages}` : messages;
  }
  if (status !== undefined) return `HTTP ${status}`;
  if (error instanceof Error) return messageWithNetworkDetail(error);
  return String(error);
}

type RefreshOutcome =
  | { kind: "refreshed"; token: string }
  | { kind: "rejected"; reason: string }
  | { kind: "no-refresh-token" };

/**
 * Get a usable access token to replace `staleToken` (refused by the server, or
 * about to expire).
 *
 * Every `issues` process shares auth.json, and refresh tokens are single-use
 * (the server revokes one as it rotates it). Without coordination, two processes
 * whose access token expired at the same time both refresh: one wins, and the
 * other's refresh token is already revoked, so it reports an expired session (#766).
 * So: refresh under a cross-process lock, and before and after refreshing, use
 * the stored token if another process has already rotated it.
 *
 * A refresh the server rejects resolves to `rejected` with its reason. Any
 * other failure throws RefreshFailedError (#812). SIGTERM, SIGINT and SIGHUP
 * are deferred for the whole call, so a killed CLI still saves a rotated pair.
 */
async function tryRefresh(url: string, staleToken: string | undefined): Promise<RefreshOutcome> {
  // Not getAuthToken(): with ISSUES_AUTH_TOKEN set it keeps returning the env
  // token that was just rejected. getStoredAuthToken() is undefined then.
  const rotatedByOther = (): string | null => {
    const stored = getStoredAuthToken();
    return stored && stored !== staleToken ? stored : null;
  };

  // For the stderr line printed if a signal arrives meanwhile.
  let state = "no refresh was sent";

  return deferSignals(
    () =>
      withAuthLock(async (): Promise<RefreshOutcome> => {
        const already = rotatedByOther();
        if (already) {
          state = "another process had already refreshed, nothing to save";
          return { kind: "refreshed", token: already };
        }

        const refreshTokenValue = getRefreshToken();
        if (!refreshTokenValue) {
          return { kind: "no-refresh-token" };
        }

        let result: RefreshResult;
        state = "the refresh was in flight, so a rotated token pair may be lost";
        try {
          const refreshClient = createRawClient(url);
          result = await refreshClient.request<RefreshResult>(
            REFRESH_TOKEN_MUTATION,
            { refreshToken: refreshTokenValue }
          );
        } catch (error) {
          // Lost a race with a process that did not take the lock (e.g. an older CLI).
          const winner = rotatedByOther();
          if (winner) {
            state = "another process had already refreshed, nothing to save";
            return { kind: "refreshed", token: winner };
          }
          state = "the refresh failed, nothing to save";
          const reason = refreshRejectionReason(error);
          if (reason !== null) {
            return { kind: "rejected", reason };
          }
          throw new RefreshFailedError(`refresh failed: ${describeRefreshFailure(error)}`, error);
        }

        const newToken = result.refreshToken.token;
        // Save the pair before doing anything else (#812). The server revoked the
        // old refresh token when it rotated it, so if this process dies before the
        // write, auth.json keeps a dead refresh token and every later refresh fails
        // until someone logs in again. setAuthTokens writes a temp file and renames
        // it into place, so a crash mid-write cannot leave a torn auth.json.
        try {
          setAuthTokens(newToken, result.refreshToken.refreshToken);
          state = "the new tokens were saved";
        } catch (error) {
          // This command can still finish with the new token; later ones will not.
          state = "the new tokens could not be saved";
          const why = error instanceof Error ? error.message : String(error);
          process.stderr.write(`issues: warning: could not save the refreshed tokens: ${why}\n`);
        }
        return { kind: "refreshed", token: newToken };
      }),
    "token refresh",
    () => state,
  );
}

/** Refresh before a request when the access token expires within this window (#812). */
export const EARLY_REFRESH_WINDOW_MS = 60_000;

/**
 * The `exp` claim of a JWT in ms since the epoch, or null if `token` is not a
 * JWT with a numeric `exp`. Not verified: only used to decide when to refresh.
 */
export function tokenExpiryMs(token: string): number | null {
  const parts = token.split(".");
  if (parts.length !== 3) return null;
  try {
    const payload: unknown = JSON.parse(Buffer.from(parts[1], "base64url").toString("utf-8"));
    const exp = typeof payload === "object" && payload !== null ? (payload as { exp?: unknown }).exp : undefined;
    return typeof exp === "number" && Number.isFinite(exp) ? exp * 1000 : null;
  } catch {
    return null;
  }
}

/**
 * Whether to refresh before sending with `token`: it expires within
 * EARLY_REFRESH_WINDOW_MS (or has expired), it is not pinned by
 * ISSUES_AUTH_TOKEN, and a refresh token exists.
 */
function shouldRefreshEarly(token: string | undefined): boolean {
  if (process.env.ISSUES_AUTH_TOKEN || !token) return false;
  const expiry = tokenExpiryMs(token);
  if (expiry === null || expiry - Date.now() > EARLY_REFRESH_WINDOW_MS) return false;
  return getRefreshToken() !== undefined;
}

/**
 * Auth recoveries allowed per request: one for the expected expiry, one more in
 * case the token another process stored was itself stale. Stops a request from
 * refreshing forever when the server keeps refusing (e.g. allowlist removal).
 */
const MAX_AUTH_RECOVERIES = 2;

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
 * Returns a GraphQL client that automatically refreshes the access token
 * when it receives an UNAUTHENTICATED error and a refresh token is available.
 * Also retries with exponential backoff on 429 Too Many Requests errors.
 *
 * Before its first request with an access token that expires within
 * EARLY_REFRESH_WINDOW_MS, the client refreshes first, so the request does not
 * hit the expiry boundary (#812). That happens at most once per client.
 */
export function getClient(): GraphQLClient {
  const url = getApiUrl();
  let currentToken = getAuthToken();
  const client = createRawClient(url, currentToken);

  // Wrap the request method to intercept auth errors and rate limit errors
  let originalRequest = client.request.bind(client) as typeof client.request;

  // Send this and later requests with `token`.
  const switchToken = (token: string): void => {
    currentToken = token;
    const refreshedClient = createRawClient(url, token);
    originalRequest = refreshedClient.request.bind(refreshedClient) as typeof originalRequest;
  };

  // Set once the early refresh has been tried; concurrent requests wait for it.
  let earlyRefresh: Promise<void> | undefined;

  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  (client as any).request = async (documentOrOptions: any, variables?: any, requestHeaders?: any) => {
    let attempt = 0;
    let authRecoveries = 0;

    if (!earlyRefresh && shouldRefreshEarly(currentToken)) {
      earlyRefresh = (async () => {
        try {
          const outcome = await tryRefresh(url, currentToken);
          if (outcome.kind === "refreshed") {
            switchToken(outcome.token);
          }
        } catch {
          // Send with the current token anyway: it may still be valid, and if it
          // is not, the reactive refresh below reports the real cause.
        }
      })();
    }
    if (earlyRefresh) {
      await earlyRefresh;
    }

    while (true) {
      try {
        return await originalRequest(documentOrOptions, variables, requestHeaders);
      } catch (error: unknown) {
        // A RefreshFailedError never lands here: tryRefresh runs below, outside
        // this try, so a rate-limited refresh is reported, not retried.
        if (is429Error(error)) {
          if (attempt >= MAX_RETRIES) {
            throw error;
          }
          const retryAfterMs = getRetryAfterMs(error);
          const backoffMs = retryAfterMs ?? BASE_BACKOFF_MS * Math.pow(2, attempt);
          const delaySec = Math.ceil(backoffMs / 1000);
          console.error(`Rate limited. Retrying in ${delaySec}s... (attempt ${attempt + 1}/${MAX_RETRIES})`);
          await sleep(backoffMs);
          attempt++;
          continue;
        }

        if (!isAuthError(error) || authRecoveries >= MAX_AUTH_RECOVERIES) {
          throw error;
        }
        authRecoveries++;

        // Throws RefreshFailedError when the refresh fails for a non-auth reason.
        const outcome = await tryRefresh(url, currentToken);
        if (outcome.kind === "rejected") {
          // Keep the original auth error (callers and the ticket watcher key on
          // it), and say why the server refused the refresh.
          if (typeof error === "object" && error !== null) {
            (error as { refreshRejection?: string }).refreshRejection = outcome.reason;
          }
          throw error;
        }
        if (outcome.kind === "no-refresh-token") {
          throw error;
        }

        // Switch to refreshed-token client and retry (stays in the loop for 429 protection)
        switchToken(outcome.token);
      }
    }
  };

  return client;
}
