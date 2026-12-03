// Describing errors from graphql-request without printing what they carry.
//
// A graphql-request ClientError's message is a JSON dump of the request (query
// and variables, which can hold a PAT or a refresh token) and the raw response.
// So these helpers describe a request error from its parts instead: status,
// sanitized GraphQL messages and codes, or the network cause (#812).
//
// Keep is429Error, isRequestError, graphQLErrorsOf, refreshRejectionReason,
// describeUnexpectedResponse and describeRequestFailure in sync with
// services/issues-mcp/src/client.ts: the MCP server ships a self-contained
// bundle, so it has its own copy.

import { messageWithNetworkDetail } from "./network.js";
import { sanitizeServerText } from "./sanitize.js";

interface GraphQLErrorShape {
  response?: {
    status?: unknown;
    errors?: Array<{ message?: unknown; extensions?: { code?: unknown } } | null>;
  };
}

function responseOf(error: unknown): GraphQLErrorShape["response"] {
  return typeof error === "object" && error !== null ? (error as GraphQLErrorShape).response : undefined;
}

/** Longest error code printed; real codes are short. */
const CODE_MAX = 64;
/** GraphQL errors listed in one description or printout; the rest are counted. */
export const ERRORS_LISTED = 3;
/** Longest piece of an unexpected response body printed. */
const BODY_SNIPPET_MAX = 80;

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
 * What went wrong with a request, for "refresh failed: <cause>" and error
 * output: "rate limited (HTTP 429)", the sanitized GraphQL messages and codes
 * (prefixed "HTTP <status>: " for an error status), "HTTP <status>", an
 * unexpected response, or the network cause. Never a ClientError's message.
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
  if (error instanceof Error) return sanitizeServerText(messageWithNetworkDetail(error));
  return sanitizeServerText(String(error));
}
