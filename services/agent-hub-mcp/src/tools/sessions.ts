import type { CallToolResult } from "@modelcontextprotocol/sdk/types.js";
import { hubRequest } from "../client.js";
import { getOwnSessionId, MAX_TEXT_BYTES } from "../config.js";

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

  const from = getOwnSessionId();
  if (from !== undefined && from === sessionId) {
    return toolError("refusing to send a message to this session itself (session_id equals AGENTD_SESSION_ID)");
  }

  const body: { from?: string; text: string } = { text };
  if (from !== undefined) body.from = from;

  try {
    return ok(
      await hubRequest({
        method: "POST",
        path: `/sessions/${encodeURIComponent(sessionId)}/messages`,
        body,
      })
    );
  } catch (error) {
    return toolError(errorMessage(error));
  }
}
