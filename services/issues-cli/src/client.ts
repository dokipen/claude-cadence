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
import { describeRequestFailure, is429Error, refreshRejectionReason } from "./request-errors.js";
import { redactSecret, sanitizeServerText } from "./sanitize.js";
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
 *
 * `refreshTokenHint` is the refresh token the caller just read. It is used
 * only if auth.json still holds `staleToken` under the lock: every writer
 * stores the pair together, so an unchanged access token means an unchanged
 * refresh token, and auth.json need not be read a third time.
 */
async function tryRefresh(
  url: string,
  staleToken: string | undefined,
  refreshTokenHint?: string,
): Promise<RefreshOutcome> {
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

        const refreshTokenValue = refreshTokenHint ?? getRefreshToken();
        if (!refreshTokenValue) {
          return { kind: "no-refresh-token" };
        }

        let result: RefreshResult;
        state = "the refresh was in flight, so a rotated token pair may be lost";
        try {
          const refreshClient = createRawClient(url);
          // Deliberately no timeout (#812). Once the server has rotated the pair,
          // aborting here loses it and strands auth.json with a revoked refresh
          // token, the very failure deferSignals exists to prevent. A slow refresh
          // that succeeds (166 s was seen in #812) should be allowed to finish.
          // The caller bounds it: SIGTERM, then deferSignals' grace period.
          result = await refreshClient.request<RefreshResult>(
            REFRESH_TOKEN_MUTATION,
            { refreshToken: refreshTokenValue }
          );
        } catch (error) {
          // The error keeps the request variables; it must never print the token.
          redactSecret(error, refreshTokenValue);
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
          throw new RefreshFailedError(`refresh failed: ${describeRequestFailure(error)}`, error);
        }

        const newToken = result.refreshToken.token;
        // Save the pair before doing anything else (#812): no await between the
        // response and this synchronous write, so no signal handler (they run as
        // event-loop callbacks) can land in between. The server revoked the old
        // refresh token when it rotated it, so if this process dies before the
        // write, auth.json keeps a dead refresh token and every later refresh
        // fails until someone logs in again. setAuthTokens writes a temp file and
        // renames it into place, so a crash mid-write cannot leave a torn auth.json.
        try {
          setAuthTokens(newToken, result.refreshToken.refreshToken);
          state = "the new tokens were saved";
        } catch (error) {
          state = "the new tokens could not be saved";
          const why = sanitizeServerText(error instanceof Error ? error.message : String(error));
          process.stderr.write(
            `issues: warning: could not save the refreshed tokens (${why}). ` +
              "The server has already rotated them, so the stored refresh token is now revoked: " +
              "this command goes on with the new access token, but once the stored one expires, " +
              "run `issues auth login`.\n",
          );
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

/** How an early refresh for `token` went, when it did not produce a new token. */
type EarlyOutcome =
  | { token: string; kind: "rejected"; reason: string }
  | { token: string; kind: "failed"; error: RefreshFailedError };

/** One stderr line under DEBUG; the CLI otherwise stays quiet about an early refresh. */
function debugEarlyRefresh(what: string): void {
  if (process.env.DEBUG) {
    process.stderr.write(`issues: early token refresh: ${what}; sending with the current token\n`);
  }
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

export { is429Error };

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

  // The decoded `exp` of the current token, so requests do not decode it again.
  let expiry: { token: string; ms: number | null } | undefined;
  const expiryOf = (token: string): number | null => {
    if (expiry?.token !== token) expiry = { token, ms: tokenExpiryMs(token) };
    return expiry.ms;
  };

  /**
   * The refresh token to refresh early with, or undefined to send as is: the
   * token expires within EARLY_REFRESH_WINDOW_MS (or has expired), it is not
   * pinned by ISSUES_AUTH_TOKEN, and a refresh token exists. auth.json is only
   * read once the token is close to expiry.
   */
  const earlyRefreshToken = (token: string | undefined): string | undefined => {
    if (process.env.ISSUES_AUTH_TOKEN || !token) return undefined;
    const ms = expiryOf(token);
    if (ms === null || ms - Date.now() > EARLY_REFRESH_WINDOW_MS) return undefined;
    return getRefreshToken();
  };

  // Set once the early refresh has been tried; concurrent requests wait for it.
  let earlyRefresh: Promise<void> | undefined;
  // Set when that refresh did not produce a token, for the reactive path below.
  let earlyOutcome: EarlyOutcome | undefined;

  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  (client as any).request = async (documentOrOptions: any, variables?: any, requestHeaders?: any) => {
    let attempt = 0;
    let authRecoveries = 0;

    const hint = earlyRefresh ? undefined : earlyRefreshToken(currentToken);
    if (!earlyRefresh && hint && currentToken) {
      const token = currentToken;
      earlyRefresh = (async () => {
        try {
          const outcome = await tryRefresh(url, token, hint);
          if (outcome.kind === "refreshed") {
            switchToken(outcome.token);
          } else if (outcome.kind === "rejected") {
            earlyOutcome = { token, kind: "rejected", reason: outcome.reason };
            debugEarlyRefresh(`refresh token rejected: ${outcome.reason}`);
          }
        } catch (error) {
          // Send with the current token anyway: it may still be valid.
          if (error instanceof RefreshFailedError) {
            earlyOutcome = { token, kind: "failed", error };
            debugEarlyRefresh(error.message);
          } else {
            debugEarlyRefresh(sanitizeServerText(String(error)));
          }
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

        // Keep the original auth error (callers and the ticket watcher key on
        // it), and say why the server refused the refresh.
        const rejectWith = (reason: string): never => {
          if (typeof error === "object" && error !== null) {
            (error as { refreshRejection?: string }).refreshRejection = reason;
          }
          throw error;
        };

        // The early refresh already tried this token's refresh and it did not
        // work. Unless another process has stored a new pair since, refreshing
        // again would only repeat it (#812).
        if (earlyOutcome && earlyOutcome.token === currentToken && getStoredAuthToken() === currentToken) {
          if (earlyOutcome.kind === "rejected") rejectWith(earlyOutcome.reason);
          if (earlyOutcome.kind === "failed") throw earlyOutcome.error;
        }

        // Throws RefreshFailedError when the refresh fails for a non-auth reason.
        const outcome = await tryRefresh(url, currentToken);
        if (outcome.kind === "rejected") {
          return rejectWith(outcome.reason);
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
