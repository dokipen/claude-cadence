import { gql } from "graphql-request";
import { type CallToolResult } from "@modelcontextprotocol/sdk/types.js";
import { getClient, stripTerminalControls, toolErrorMessage } from "../client.js";
import { getDefaultProjectId } from "../config.js";
import { resolveProjectName } from "../projects.js";

// --- GraphQL Documents ---

const TICKET_ID_BY_NUMBER = gql`
  query TicketIdByNumber($projectId: ID!, $number: Int!) {
    ticketByNumber(projectId: $projectId, number: $number) {
      id
    }
  }
`;

const ADD_BLOCK_RELATION = gql`
  mutation AddBlockRelation($blockerId: ID!, $blockedId: ID!) {
    addBlockRelation(blockerId: $blockerId, blockedId: $blockedId) {
      id
      number
      title
      blockedBy {
        id
        number
        title
        state
      }
      blocks {
        id
        number
        title
        state
      }
    }
  }
`;

const REMOVE_BLOCK_RELATION = gql`
  mutation RemoveBlockRelation($blockerId: ID!, $blockedId: ID!) {
    removeBlockRelation(blockerId: $blockerId, blockedId: $blockedId) {
      id
      number
      title
      blockedBy {
        id
        number
        title
        state
      }
      blocks {
        id
        number
        title
        state
      }
    }
  }
`;

const TIME_BLOCK_RESULT = `
      id
      number
      title
      state
      blockedUntil
      blockedUntilZone
      blockedUntilReason
      isTimeBlocked
      isBlocked
`;

const SET_TICKET_BLOCKED_UNTIL = gql`
  mutation SetTicketBlockedUntil($id: ID!, $until: String!, $reason: String) {
    setTicketBlockedUntil(id: $id, until: $until, reason: $reason) {${TIME_BLOCK_RESULT}    }
  }
`;

const CLEAR_TICKET_BLOCKED_UNTIL = gql`
  mutation ClearTicketBlockedUntil($id: ID!) {
    clearTicketBlockedUntil(id: $id) {${TIME_BLOCK_RESULT}    }
  }
`;

function ok(data: unknown): CallToolResult {
  return { content: [{ type: "text", text: JSON.stringify(data, null, 2) }] };
}

function err(message: string): CallToolResult {
  return {
    content: [{ type: "text", text: `Error: ${stripTerminalControls(message, true)}` }],
    isError: true,
  };
}

export interface BlockParams {
  blockerId?: string;
  blockerNumber?: number | string;
  blockedId?: string;
  blockedNumber?: number | string;
  projectId?: string;
  projectName?: string;
}

interface TicketRefNames {
  /** Parameter name for the CUID, e.g. "blockerId" or "ticketId". */
  idName: string;
  /** Parameter name for the number, e.g. "blockerNumber" or "number". */
  numberName: string;
  /** Prefix for the not-found message, e.g. "Blocker ticket". */
  label: string;
}

const ROLE_NAMES: Record<"blocker" | "blocked", TicketRefNames> = {
  blocker: { idName: "blockerId", numberName: "blockerNumber", label: "Blocker ticket" },
  blocked: { idName: "blockedId", numberName: "blockedNumber", label: "Blocked ticket" },
};

const TICKET_NAMES: TicketRefNames = { idName: "ticketId", numberName: "number", label: "Ticket" };

/**
 * Resolves a ticket reference (CUID or project-scoped number) to a CUID.
 * Returns a string on success, or a CallToolResult error.
 */
async function resolveTicket(
  names: TicketRefNames,
  id: string | undefined,
  number: number | string | undefined,
  projectId: string | undefined
): Promise<string | CallToolResult> {
  const { idName, numberName } = names;
  if (id !== undefined && number !== undefined) {
    return err(`Provide ${idName} OR ${numberName}, not both`);
  }
  if (id !== undefined) {
    if (typeof id !== "string" || id.trim() === "") return err(`${idName} must be a non-empty string`);
    return id;
  }
  if (number === undefined) {
    return err(`${idName} or ${numberName} is required`);
  }

  const n = typeof number === "string" && /^\d+$/.test(number.trim()) ? parseInt(number, 10) : number;
  if (typeof n !== "number" || !Number.isInteger(n)) {
    return err(`${numberName} must be an integer, got ${JSON.stringify(number)}`);
  }
  if (!projectId) {
    return err(`projectId or projectName is required when using ${numberName} (or set ISSUES_PROJECT_ID)`);
  }

  const data = await getClient().request<{ ticketByNumber: { id: string } | null }>(
    TICKET_ID_BY_NUMBER,
    { projectId, number: n }
  );
  if (!data.ticketByNumber) {
    return err(`${names.label} #${n} not found`);
  }
  return data.ticketByNumber.id;
}

async function mutateBlock(
  params: BlockParams,
  document: string,
  field: "addBlockRelation" | "removeBlockRelation"
): Promise<CallToolResult> {
  try {
    let projectId = params.projectId;
    if (projectId === undefined && params.projectName !== undefined) {
      projectId = await resolveProjectName(params.projectName);
    }
    projectId ??= getDefaultProjectId();

    const blockerId = await resolveTicket(ROLE_NAMES.blocker, params.blockerId, params.blockerNumber, projectId);
    if (typeof blockerId !== "string") return blockerId;
    const blockedId = await resolveTicket(ROLE_NAMES.blocked, params.blockedId, params.blockedNumber, projectId);
    if (typeof blockedId !== "string") return blockedId;

    const data = await getClient().request<Record<string, unknown>>(document, { blockerId, blockedId });
    return ok(data[field]);
  } catch (error) {
    return err(toolErrorMessage(error));
  }
}

/** Makes the blocker ticket block the blocked ticket. Returns the blocked ticket. */
export function ticketBlockAdd(params: BlockParams): Promise<CallToolResult> {
  return mutateBlock(params, ADD_BLOCK_RELATION, "addBlockRelation");
}

/** Removes the blocking relationship. Returns the blocked ticket. */
export function ticketBlockRemove(params: BlockParams): Promise<CallToolResult> {
  return mutateBlock(params, REMOVE_BLOCK_RELATION, "removeBlockRelation");
}

export interface TimeBlockParams {
  ticketId?: string;
  number?: number | string;
  projectId?: string;
  projectName?: string;
}

export interface TimeBlockSetParams extends TimeBlockParams {
  until?: string;
  reason?: string;
}

async function resolveTimeBlockTicket(params: TimeBlockParams): Promise<string | CallToolResult> {
  let projectId = params.projectId;
  if (projectId === undefined && params.projectName !== undefined && params.number !== undefined) {
    projectId = await resolveProjectName(params.projectName);
  }
  projectId ??= getDefaultProjectId();
  return resolveTicket(TICKET_NAMES, params.ticketId, params.number, projectId);
}

/**
 * Blocks a ticket until a time. `until` is passed to the server as written; the
 * server parses it and rejects a missing zone or a time not in the future.
 */
export async function ticketBlockUntil(params: TimeBlockSetParams): Promise<CallToolResult> {
  if (typeof params.until !== "string" || params.until.trim() === "") {
    return err('until is required, with a zone, e.g. "2026-12-10 10:00 America/New_York"');
  }
  if (params.reason !== undefined && typeof params.reason !== "string") {
    return err("reason must be a string");
  }
  try {
    const id = await resolveTimeBlockTicket(params);
    if (typeof id !== "string") return id;
    const variables: Record<string, unknown> = { id, until: params.until };
    if (params.reason !== undefined) variables.reason = params.reason;
    const data = await getClient().request<{ setTicketBlockedUntil: unknown }>(SET_TICKET_BLOCKED_UNTIL, variables);
    return ok(data.setTicketBlockedUntil);
  } catch (error) {
    return err(toolErrorMessage(error));
  }
}

/** Clears a ticket's time block (a no-op when none is set). */
export async function ticketBlockClear(params: TimeBlockParams): Promise<CallToolResult> {
  try {
    const id = await resolveTimeBlockTicket(params);
    if (typeof id !== "string") return id;
    const data = await getClient().request<{ clearTicketBlockedUntil: unknown }>(CLEAR_TICKET_BLOCKED_UNTIL, { id });
    return ok(data.clearTicketBlockedUntil);
  } catch (error) {
    return err(toolErrorMessage(error));
  }
}
