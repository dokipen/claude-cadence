import { gql } from "graphql-request";
import { type CallToolResult } from "@modelcontextprotocol/sdk/types.js";
import { getClient, stripTerminalControls, toolErrorMessage } from "../client.js";
import { getDefaultProjectId } from "../config.js";
import { resolveProjectName } from "../projects.js";

// --- GraphQL Documents ---

const CREATE_TICKET = gql`
  mutation CreateTicket($input: CreateTicketInput!) {
    createTicket(input: $input) {
      id
      number
      title
      description
      acceptanceCriteria
      state
      priority
      storyPoints
      labels {
        id
        name
        color
      }
      project {
        id
        name
      }
      createdAt
      updatedAt
    }
  }
`;

const GET_TICKET = gql`
  query GetTicket($id: ID!) {
    ticket(id: $id) {
      id
      number
      title
      description
      acceptanceCriteria
      state
      storyPoints
      priority
      assignee {
        id
        login
        displayName
      }
      project {
        id
        name
      }
      labels {
        id
        name
        color
      }
      comments {
        id
        body
        author {
          login
          displayName
        }
        createdAt
      }
      blocks {
        id
        number
        title
        state
      }
      blockedBy {
        id
        number
        title
        state
      }
      blockedUntil
      blockedUntilZone
      blockedUntilReason
      isTimeBlocked
      isBlocked
      createdAt
      updatedAt
    }
  }
`;

const GET_TICKET_BY_NUMBER = gql`
  query GetTicketByNumber($projectId: ID!, $number: Int!) {
    ticketByNumber(projectId: $projectId, number: $number) {
      id
      number
      title
      description
      acceptanceCriteria
      state
      storyPoints
      priority
      assignee {
        id
        login
        displayName
      }
      project {
        id
        name
      }
      labels {
        id
        name
        color
      }
      comments {
        id
        body
        author {
          login
          displayName
        }
        createdAt
      }
      blocks {
        id
        number
        title
        state
      }
      blockedBy {
        id
        number
        title
        state
      }
      blockedUntil
      blockedUntilZone
      blockedUntilReason
      isTimeBlocked
      isBlocked
      createdAt
      updatedAt
    }
  }
`;

const LIST_TICKETS = gql`
  query ListTickets(
    $state: TicketState
    $labelNames: [String!]
    $isBlocked: Boolean
    $priority: Priority
    $projectId: ID
    $first: Int
  ) {
    tickets(
      state: $state
      labelNames: $labelNames
      isBlocked: $isBlocked
      priority: $priority
      projectId: $projectId
      first: $first
    ) {
      edges {
        node {
          id
          number
          title
          description
          acceptanceCriteria
          state
          priority
          storyPoints
          assignee {
            login
            displayName
          }
          project {
            id
            name
          }
          labels {
            id
            name
            color
          }
          blockedBy {
            id
            state
          }
          blockedUntil
          blockedUntilZone
          blockedUntilReason
          isTimeBlocked
          isBlocked
          createdAt
          updatedAt
        }
      }
      totalCount
      pageInfo {
        hasNextPage
        endCursor
      }
    }
  }
`;

const UPDATE_TICKET = gql`
  mutation UpdateTicket($id: ID!, $input: UpdateTicketInput!) {
    updateTicket(id: $id, input: $input) {
      id
      number
      title
      description
      acceptanceCriteria
      state
      storyPoints
      priority
      blockedUntil
      blockedUntilZone
      blockedUntilReason
      isTimeBlocked
      isBlocked
      updatedAt
    }
  }
`;

const TRANSITION_TICKET = gql`
  mutation TransitionTicket($id: ID!, $to: TicketState!) {
    transitionTicket(id: $id, to: $to) {
      id
      number
      title
      state
      priority
      updatedAt
    }
  }
`;

const ASSIGN_TICKET = gql`
  mutation AssignTicket($ticketId: ID!, $userId: ID!) {
    assignTicket(ticketId: $ticketId, userId: $userId) {
      id
      number
      title
      assignee {
        id
        login
        displayName
      }
      updatedAt
    }
  }
`;

const UNASSIGN_TICKET = gql`
  mutation UnassignTicket($ticketId: ID!) {
    unassignTicket(ticketId: $ticketId) {
      id
      number
      title
      assignee {
        id
        login
        displayName
      }
      updatedAt
    }
  }
`;

/**
 * Coerces a value that may arrive as a numeric string to an integer.
 * LLMs frequently pass integer fields as strings (e.g. "1" instead of 1).
 * Returns { value: number } on success or { error: string } on failure.
 * Returns undefined when the input is undefined.
 */
function coerceToInt(
  value: number | string | undefined,
  fieldName: string
): { value: number } | { error: string } | undefined {
  if (value === undefined) return undefined;
  if (typeof value === "number") {
    if (!Number.isInteger(value)) return { error: `${fieldName} must be an integer, got ${value}` };
    return { value };
  }
  if (typeof value === "string") {
    const trimmed = value.trim();
    if (!/^-?\d+$/.test(trimmed)) {
      return { error: `${fieldName} must be an integer, got "${value}"` };
    }
    return { value: parseInt(trimmed, 10) };
  }
  return { error: `${fieldName} must be an integer` };
}

/**
 * Normalizes an array parameter that may arrive as a JSON-encoded string.
 * The MCP framework sometimes serializes array arguments as JSON strings
 * (e.g. '["id1","id2"]') instead of passing them as proper arrays.
 * A bare string (e.g. "abc123") is treated as a single-element array.
 */
function parseStringArray(value: string[] | string | undefined): string[] | undefined {
  if (value === undefined) return undefined;
  if (Array.isArray(value)) return value;
  if (typeof value === "string") {
    try {
      const parsed: unknown = JSON.parse(value);
      if (Array.isArray(parsed) && parsed.every((el) => typeof el === "string")) {
        return parsed as string[];
      }
    } catch {
      // not valid JSON — treat as single bare string
    }
    return [value];
  }
  return undefined;
}

function ok(data: unknown): CallToolResult {
  return { content: [{ type: "text", text: JSON.stringify(data, null, 2) }] };
}

function err(message: string): CallToolResult {
  return {
    content: [{ type: "text", text: `Error: ${stripTerminalControls(message, true)}` }],
    isError: true,
  };
}

async function resolveProjectId(
  projectId: string | undefined,
  projectName: string | undefined
): Promise<string | undefined> {
  if (projectId !== undefined) return projectId;
  if (projectName !== undefined) return resolveProjectName(projectName);
  return getDefaultProjectId();
}

// --- Tool handlers ---

export interface TicketCreateParams {
  title: string;
  description?: string;
  acceptanceCriteria?: string;
  labelIds?: string[];
  priority?: string;
  storyPoints?: number | string;
  projectId?: string;
  projectName?: string;
}

export async function ticketCreate(params: TicketCreateParams): Promise<CallToolResult> {
  try {
    const client = getClient();
    const pid = await resolveProjectId(params.projectId, params.projectName);
    if (!pid) {
      return err("projectId is required (pass it explicitly or set ISSUES_PROJECT_ID)");
    }

    const input: Record<string, unknown> = {
      title: params.title,
      projectId: pid,
    };
    if (params.description !== undefined) input.description = params.description;
    if (params.acceptanceCriteria !== undefined) input.acceptanceCriteria = params.acceptanceCriteria;
    const labelIds = parseStringArray(params.labelIds);
    if (labelIds !== undefined && labelIds.length > 0) input.labelIds = labelIds;
    if (params.priority !== undefined) input.priority = params.priority;
    if (params.storyPoints !== undefined) {
      const sp = coerceToInt(params.storyPoints, "storyPoints");
      if (sp && "error" in sp) return err(sp.error);
      if (sp) input.storyPoints = sp.value;
    }

    const data = await client.request<{ createTicket: unknown }>(CREATE_TICKET, { input });
    return ok(data.createTicket);
  } catch (error) {
    return err(toolErrorMessage(error));
  }
}

export interface TicketGetParams {
  id?: string;
  number?: number | string;
  projectId?: string;
  projectName?: string;
}

export async function ticketGet(params: TicketGetParams): Promise<CallToolResult> {
  try {
    const client = getClient();

    if (params.number !== undefined) {
      const n = coerceToInt(params.number, "number") as { value: number } | { error: string };
      if ("error" in n) return err(n.error);
      const pid = await resolveProjectId(params.projectId, params.projectName);
      if (!pid) {
        return err("projectId is required when fetching by ticket number");
      }
      const data = await client.request<{ ticketByNumber: unknown }>(
        GET_TICKET_BY_NUMBER,
        { projectId: pid, number: n.value }
      );
      if (!data.ticketByNumber) {
        return err(`Ticket #${params.number} not found`);
      }
      return ok(data.ticketByNumber);
    }

    if (params.id !== undefined) {
      const data = await client.request<{ ticket: unknown }>(GET_TICKET, { id: params.id });
      if (!data.ticket) {
        return err(`Ticket ${params.id} not found`);
      }
      return ok(data.ticket);
    }

    return err("Either id or number is required");
  } catch (error) {
    return err(toolErrorMessage(error));
  }
}

export interface TicketListParams {
  state?: string;
  labelNames?: string[];
  priority?: string;
  isBlocked?: boolean;
  limit?: number;
  projectId?: string;
  projectName?: string;
}

export async function ticketList(params: TicketListParams): Promise<CallToolResult> {
  try {
    const client = getClient();
    const pid = await resolveProjectId(params.projectId, params.projectName);
    const limit = Math.min(params.limit ?? 20, 100);

    const variables: Record<string, unknown> = { first: limit };
    if (params.state !== undefined) variables.state = params.state;
    const labelNames = parseStringArray(params.labelNames);
    if (labelNames !== undefined && labelNames.length > 0) variables.labelNames = labelNames;
    if (params.priority !== undefined) variables.priority = params.priority;
    if (params.isBlocked !== undefined) variables.isBlocked = params.isBlocked;
    if (pid !== undefined) variables.projectId = pid;

    const data = await client.request<{
      tickets: {
        edges: Array<{ node: unknown }>;
        totalCount: number;
        pageInfo: { hasNextPage: boolean; endCursor: string | null };
      };
    }>(LIST_TICKETS, variables);

    const result = {
      tickets: data.tickets.edges.map((e) => e.node),
      totalCount: data.tickets.totalCount,
      hasNextPage: data.tickets.pageInfo.hasNextPage,
    };
    return ok(result);
  } catch (error) {
    return err(toolErrorMessage(error));
  }
}

export interface TicketUpdateParams {
  id: string;
  title?: string;
  description?: string;
  acceptanceCriteria?: string;
  priority?: string;
  storyPoints?: number | string;
}

export async function ticketUpdate(params: TicketUpdateParams): Promise<CallToolResult> {
  try {
    const client = getClient();
    const input: Record<string, unknown> = {};
    if (params.title !== undefined) input.title = params.title;
    if (params.description !== undefined) input.description = params.description;
    if (params.acceptanceCriteria !== undefined) input.acceptanceCriteria = params.acceptanceCriteria;
    if (params.priority !== undefined) input.priority = params.priority;
    if (params.storyPoints !== undefined) {
      const sp = coerceToInt(params.storyPoints, "storyPoints");
      if (sp && "error" in sp) return err(sp.error);
      if (sp) input.storyPoints = sp.value;
    }

    if (Object.keys(input).length === 0) {
      return err("At least one field to update must be specified");
    }

    const data = await client.request<{ updateTicket: unknown }>(UPDATE_TICKET, { id: params.id, input });
    return ok(data.updateTicket);
  } catch (error) {
    return err(toolErrorMessage(error));
  }
}

export interface TicketTransitionParams {
  id: string;
  to: string;
}

const VALID_TICKET_STATES = ["BACKLOG", "REFINED", "IN_PROGRESS", "CLOSED"] as const;

export async function ticketTransition(params: TicketTransitionParams): Promise<CallToolResult> {
  if (!params.id) {
    return err("id is required");
  }
  if (!params.to) {
    return err(`to (target state) is required. Valid states: ${VALID_TICKET_STATES.join(", ")}`);
  }

  const normalizedTo = params.to.toUpperCase();
  if (!(VALID_TICKET_STATES as readonly string[]).includes(normalizedTo)) {
    return err(`Invalid state "${params.to}". Valid states: ${VALID_TICKET_STATES.join(", ")}`);
  }

  try {
    const client = getClient();
    const data = await client.request<{ transitionTicket: unknown }>(
      TRANSITION_TICKET,
      { id: params.id, to: normalizedTo }
    );
    return ok(data.transitionTicket);
  } catch (error) {
    const message = toolErrorMessage(error);
    // Augment enum-related errors with the list of valid states so callers can self-correct.
    if (message.includes("does not exist in")) {
      return err(`${message} Valid states: ${VALID_TICKET_STATES.join(", ")}`);
    }
    return err(message);
  }
}

export interface TicketAssignParams {
  ticketId: string;
  userId: string;
}

export async function ticketAssign(params: TicketAssignParams): Promise<CallToolResult> {
  try {
    const client = getClient();
    const data = await client.request<{ assignTicket: unknown }>(
      ASSIGN_TICKET,
      { ticketId: params.ticketId, userId: params.userId }
    );
    return ok(data.assignTicket);
  } catch (error) {
    return err(toolErrorMessage(error));
  }
}

export interface TicketUnassignParams {
  ticketId: string;
}

export async function ticketUnassign(params: TicketUnassignParams): Promise<CallToolResult> {
  try {
    const client = getClient();
    const data = await client.request<{ unassignTicket: unknown }>(
      UNASSIGN_TICKET,
      { ticketId: params.ticketId }
    );
    return ok(data.unassignTicket);
  } catch (error) {
    return err(toolErrorMessage(error));
  }
}
