import type { CallToolResult } from "@modelcontextprotocol/sdk/types.js";
import { hubRequest } from "../client.js";
import { MAX_TEXT_BYTES } from "../config.js";
import { fetchSessionToken, type SessionToken } from "../sessiontoken.js";

/** Header carrying the sender's messaging token (issues #739, #788). */
export const SESSION_TOKEN_HEADER = "X-Agent-Session-Token";

function ok(data: unknown): CallToolResult {
  return { content: [{ type: "text", text: JSON.stringify(data, null, 2) }] };
}

export function toolError(message: string): CallToolResult {
  return { content: [{ type: "text", text: `Error: ${message}` }], isError: true };
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

/**
 * Accept a positive safe integer, or a string of decimal digits only (no sign,
 * whitespace, hex, exponent or fraction) whose value is a positive safe integer.
 */
export function parseTicket(value: unknown): number | undefined {
  let n: number;
  if (typeof value === "number") {
    n = value;
  } else if (typeof value === "string" && /^\d+$/.test(value)) {
    n = Number(value);
  } else {
    return undefined;
  }
  return Number.isSafeInteger(n) && n > 0 ? n : undefined;
}

export interface FindParams {
  project?: unknown;
  ticket?: unknown;
  state?: unknown;
}

export async function agentSessionFind(params: FindParams): Promise<CallToolResult> {
  const query: Record<string, string> = {};

  if (params.project !== undefined && params.project !== null) {
    if (typeof params.project !== "string") return toolError("project must be a string");
    const project = params.project.trim();
    if (project !== "") query.project = project;
  }

  if (params.ticket !== undefined && params.ticket !== null) {
    const ticket = parseTicket(params.ticket);
    if (ticket === undefined) {
      return toolError(`ticket must be a positive integer (got ${JSON.stringify(params.ticket)})`);
    }
    query.ticket = String(ticket);
  }

  if (params.state !== undefined && params.state !== null) {
    if (typeof params.state !== "string") return toolError("state must be a string");
    const state = params.state.trim();
    if (state !== "") query.state = state;
  }

  try {
    return ok(await hubRequest({ method: "GET", path: "/agent-sessions", query }));
  } catch (error) {
    return toolError(errorMessage(error));
  }
}

export interface SendParams {
  session_id?: unknown;
  text?: unknown;
}

export async function agentSessionSend(params: SendParams): Promise<CallToolResult> {
  if (typeof params.session_id !== "string" || params.session_id.trim() === "") {
    return toolError("session_id is required");
  }
  const sessionId = params.session_id.trim();

  if (typeof params.text !== "string" || params.text.trim() === "") {
    return toolError("text is required and must be non-empty");
  }
  const text = params.text;
  const bytes = Buffer.byteLength(text, "utf8");
  if (bytes > MAX_TEXT_BYTES) {
    return toolError(`text is ${bytes} bytes; the maximum is ${MAX_TEXT_BYTES} bytes (UTF-8)`);
  }

  // The hub verifies the sender from this token; without it no message can
  // be sent. agentd hands it only to processes inside the session it names.
  let own: SessionToken;
  try {
    own = await fetchSessionToken();
  } catch (error) {
    return toolError(errorMessage(error));
  }
  const { token, sessionId: self } = own;

  // The hub derives the sender from the token, so its session is who we are.
  if (self === sessionId) {
    return toolError("refusing to send a message to this session itself (session_id is your own session)");
  }

  const body = { from: self, text };

  try {
    return ok(
      await hubRequest({
        method: "POST",
        path: `/sessions/${encodeURIComponent(sessionId)}/messages`,
        body,
        headers: { [SESSION_TOKEN_HEADER]: token },
      })
    );
  } catch (error) {
    // Defence in depth: never let the token reach tool output, even if an
    // error (or the hub's response body) were to echo the request.
    return toolError(errorMessage(error).split(token).join("[redacted]"));
  }
}
