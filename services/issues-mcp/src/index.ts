import { Server } from "@modelcontextprotocol/sdk/server/index.js";
import { StdioServerTransport } from "@modelcontextprotocol/sdk/server/stdio.js";
import {
  CallToolRequestSchema,
  ListToolsRequestSchema,
  type CallToolResult,
} from "@modelcontextprotocol/sdk/types.js";
import { ensureInit, initFailureMessage } from "./init.js";
import {
  ticketCreate,
  ticketGet,
  ticketList,
  ticketUpdate,
  ticketTransition,
  ticketAssign,
  ticketUnassign,
} from "./tools/tickets.js";
import { labelList, labelAdd, labelRemove } from "./tools/labels.js";
import { commentAdd } from "./tools/comments.js";
import { ticketBlockAdd, ticketBlockClear, ticketBlockRemove, ticketBlockUntil } from "./tools/blocks.js";

// Auth and project-name resolution run lazily on the first tool call; see init.ts.

// --- Tool definitions ---

const TOOLS = [
  {
    name: "ticket_create",
    description: "Create a new ticket in the issues tracker",
    inputSchema: {
      type: "object",
      properties: {
        title: { type: "string", description: "Ticket title (required)" },
        description: { type: "string", description: "Ticket description" },
        acceptanceCriteria: { type: "string", description: "Acceptance criteria" },
        labelIds: {
          type: "array",
          items: { type: "string" },
          description: "Array of label IDs to attach",
        },
        priority: {
          type: "string",
          enum: ["HIGHEST", "HIGH", "MEDIUM", "LOW", "LOWEST"],
          description: "Ticket priority",
        },
        storyPoints: {
          type: "number",
          description: "Story point estimate (Fibonacci scale: 1, 2, 3, 5, 8, 13)",
        },
        projectId: {
          type: "string",
          description: "Project CUID (takes precedence over projectName; falls back to ISSUES_PROJECT_ID env var)",
        },
        projectName: {
          type: "string",
          description: "Project name (resolved to CUID if projectId is not provided)",
        },
      },
      required: ["title"],
    },
  },
  {
    name: "ticket_get",
    description:
      "Get a ticket by CUID (`id`) or by project-scoped number (`number` + `projectId`). " +
      "Exactly one of `id` or `number` must be provided.",
    inputSchema: {
      type: "object",
      properties: {
        id: {
          type: "string",
          description: "Ticket CUID. Provide id OR number (not both).",
        },
        number: {
          type: "number",
          description: "Ticket number (integer). Provide number OR id (not both). Requires projectId, projectName, or ISSUES_PROJECT_ID env var.",
        },
        projectId: {
          type: "string",
          description: "Project CUID (takes precedence over projectName; falls back to ISSUES_PROJECT_ID). Ignored when id is used.",
        },
        projectName: {
          type: "string",
          description: "Project name (resolved to CUID if projectId is not provided). Ignored when id is used.",
        },
      },
    },
  },
  {
    name: "ticket_list",
    description: "List and filter tickets",
    inputSchema: {
      type: "object",
      properties: {
        state: {
          type: "string",
          enum: ["BACKLOG", "REFINED", "IN_PROGRESS", "CLOSED"],
          description: "Filter by ticket state",
        },
        labelNames: {
          type: "array",
          items: { type: "string" },
          description: "Filter by label names (OR logic)",
        },
        priority: {
          type: "string",
          enum: ["HIGHEST", "HIGH", "MEDIUM", "LOW", "LOWEST"],
          description: "Filter by priority",
        },
        isBlocked: {
          type: "boolean",
          description: "Filter to only blocked tickets: an open blocker ticket, or a time block (blockedUntil) still in the future",
        },
        limit: {
          type: "number",
          description: "Max tickets to return (default: 20, max: 100)",
        },
        projectId: {
          type: "string",
          description: "Project CUID filter (takes precedence over projectName; falls back to ISSUES_PROJECT_ID env var)",
        },
        projectName: {
          type: "string",
          description: "Project name filter (resolved to CUID if projectId is not provided)",
        },
      },
    },
  },
  {
    name: "ticket_update",
    description: "Update ticket fields",
    inputSchema: {
      type: "object",
      properties: {
        id: { type: "string", description: "Ticket CUID (required)" },
        title: { type: "string", description: "New title" },
        description: { type: "string", description: "New description" },
        acceptanceCriteria: { type: "string", description: "New acceptance criteria" },
        priority: {
          type: "string",
          enum: ["HIGHEST", "HIGH", "MEDIUM", "LOW", "LOWEST"],
          description: "New priority",
        },
        storyPoints: { type: "number", description: "New story points" },
      },
      required: ["id"],
    },
  },
  {
    name: "ticket_transition",
    description: "Transition a ticket to a new state",
    inputSchema: {
      type: "object",
      properties: {
        id: { type: "string", description: "Ticket CUID (required)" },
        to: {
          type: "string",
          enum: ["BACKLOG", "REFINED", "IN_PROGRESS", "CLOSED"],
          description: "Target state (required)",
        },
      },
      required: ["id", "to"],
    },
  },
  {
    name: "label_list",
    description: "List all available labels",
    inputSchema: {
      type: "object",
      properties: {},
    },
  },
  {
    name: "label_add",
    description: "Add a label to a ticket",
    inputSchema: {
      type: "object",
      properties: {
        ticketId: { type: "string", description: "Ticket CUID (required)" },
        labelId: { type: "string", description: "Label CUID (required)" },
      },
      required: ["ticketId", "labelId"],
    },
  },
  {
    name: "label_remove",
    description: "Remove a label from a ticket",
    inputSchema: {
      type: "object",
      properties: {
        ticketId: { type: "string", description: "Ticket CUID (required)" },
        labelId: { type: "string", description: "Label CUID (required)" },
      },
      required: ["ticketId", "labelId"],
    },
  },
  {
    name: "comment_add",
    description: "Add a comment to a ticket",
    inputSchema: {
      type: "object",
      properties: {
        ticketId: { type: "string", description: "Ticket CUID (required)" },
        body: { type: "string", description: "Comment body (required)" },
      },
      required: ["ticketId", "body"],
    },
  },
  {
    name: "ticket_assign",
    description: "Assign a ticket to a user",
    inputSchema: {
      type: "object",
      properties: {
        ticketId: { type: "string", description: "Ticket CUID (required)" },
        userId: { type: "string", description: "User CUID to assign the ticket to (required). Obtain via `issues auth whoami --json | jq -r '.id'`." },
      },
      required: ["ticketId", "userId"],
    },
  },
  {
    name: "ticket_unassign",
    description: "Remove the assignee from a ticket",
    inputSchema: {
      type: "object",
      properties: {
        ticketId: { type: "string", description: "Ticket CUID (required)" },
      },
      required: ["ticketId"],
    },
  },
  {
    name: "ticket_block_add",
    description:
      "Record that one ticket blocks another. Identify each ticket by CUID (`blockerId`/`blockedId`) " +
      "or by project-scoped number (`blockerNumber`/`blockedNumber`, which needs projectId, projectName, or ISSUES_PROJECT_ID). " +
      "Returns the blocked ticket with its updated `blockedBy` and `blocks` lists.",
    inputSchema: {
      type: "object",
      properties: {
        blockerId: { type: "string", description: "CUID of the ticket that blocks. Provide blockerId OR blockerNumber." },
        blockerNumber: { type: "number", description: "Number of the ticket that blocks. Provide blockerNumber OR blockerId." },
        blockedId: { type: "string", description: "CUID of the ticket being blocked. Provide blockedId OR blockedNumber." },
        blockedNumber: { type: "number", description: "Number of the ticket being blocked. Provide blockedNumber OR blockedId." },
        projectId: {
          type: "string",
          description: "Project CUID for resolving ticket numbers (takes precedence over projectName; falls back to ISSUES_PROJECT_ID)",
        },
        projectName: {
          type: "string",
          description: "Project name for resolving ticket numbers (resolved to CUID if projectId is not provided)",
        },
      },
    },
  },
  {
    name: "ticket_block_remove",
    description:
      "Remove a blocking relationship between two tickets. Takes the same inputs as `ticket_block_add`. " +
      "Returns the blocked ticket with its updated `blockedBy` and `blocks` lists.",
    inputSchema: {
      type: "object",
      properties: {
        blockerId: { type: "string", description: "CUID of the ticket that blocks. Provide blockerId OR blockerNumber." },
        blockerNumber: { type: "number", description: "Number of the ticket that blocks. Provide blockerNumber OR blockerId." },
        blockedId: { type: "string", description: "CUID of the ticket being blocked. Provide blockedId OR blockedNumber." },
        blockedNumber: { type: "number", description: "Number of the ticket being blocked. Provide blockedNumber OR blockedId." },
        projectId: {
          type: "string",
          description: "Project CUID for resolving ticket numbers (takes precedence over projectName; falls back to ISSUES_PROJECT_ID)",
        },
        projectName: {
          type: "string",
          description: "Project name for resolving ticket numbers (resolved to CUID if projectId is not provided)",
        },
      },
    },
  },
  {
    name: "ticket_block_until",
    description:
      "Block a ticket until a point in time (e.g. waiting on an external review or a date). While the time is in the future " +
      "the ticket counts as blocked (`isBlocked`, `isTimeBlocked`) and cannot move to IN_PROGRESS; it unblocks on its own once the time passes. " +
      "Setting a new time replaces any earlier time block. `until` must include a zone; accepted forms: " +
      "ISO 8601 with Z or an offset (`2026-12-10T15:00:00Z`, `2026-12-10T10:00-05:00`), or `YYYY-MM-DD HH:MM[:SS] <ZONE>` where ZONE is " +
      "an IANA name (`America/New_York`), UTC/GMT/Z, an offset (`+02:00`), or ET/CT/MT/PT (also EST/EDT etc.). " +
      "EST/EDT, CST/CDT, MST/MDT and PST/PDT map to the region's IANA zone, not a fixed offset, so `10:00 EST` in July means 10:00 New York wall time (EDT); " +
      "use an offset such as `-05:00` for a fixed offset. blockedUntilZone is stored normalized (ET -> America/New_York, Z/GMT -> UTC). " +
      "A time without a zone, in a DST gap, or not in the future is rejected. The server adds a ticket comment recording the block. " +
      "Identify the ticket by `ticketId` or by `number` (needs projectId, projectName, or ISSUES_PROJECT_ID). " +
      "Returns the ticket's id, number, title, state, blockedUntil (UTC), blockedUntilZone, blockedUntilReason, isTimeBlocked and isBlocked.",
    inputSchema: {
      type: "object",
      properties: {
        ticketId: { type: "string", description: "Ticket CUID. Provide ticketId OR number." },
        number: { type: "number", description: "Project-scoped ticket number. Provide number OR ticketId." },
        projectId: {
          type: "string",
          description: "Project CUID for resolving the ticket number (takes precedence over projectName; falls back to ISSUES_PROJECT_ID)",
        },
        projectName: {
          type: "string",
          description: "Project name for resolving the ticket number (resolved to CUID if projectId is not provided)",
        },
        until: {
          type: "string",
          description: 'When the block ends, with a zone, e.g. "2026-12-10 10:00 America/New_York", "2026-12-10 10:00 ET", "2026-12-10T15:00:00Z"',
        },
        reason: { type: "string", description: "Optional reason, e.g. \"waiting on Google review\" (max 500 characters)" },
      },
      required: ["until"],
    },
  },
  {
    name: "ticket_block_clear",
    description:
      "Remove a ticket's time block (set by `ticket_block_until`), whether it is still active or already expired. " +
      "Does nothing if no time block is set. Blocker-ticket relationships are not affected (use `ticket_block_remove`). " +
      "Identify the ticket by `ticketId` or by `number` (needs projectId, projectName, or ISSUES_PROJECT_ID).",
    inputSchema: {
      type: "object",
      properties: {
        ticketId: { type: "string", description: "Ticket CUID. Provide ticketId OR number." },
        number: { type: "number", description: "Project-scoped ticket number. Provide number OR ticketId." },
        projectId: {
          type: "string",
          description: "Project CUID for resolving the ticket number (takes precedence over projectName; falls back to ISSUES_PROJECT_ID)",
        },
        projectName: {
          type: "string",
          description: "Project name for resolving the ticket number (resolved to CUID if projectId is not provided)",
        },
      },
    },
  },
] as const;

// --- Server setup ---

const server = new Server(
  { name: "issues-mcp", version: "0.0.1" },
  { capabilities: { tools: {} } }
);

server.setRequestHandler(ListToolsRequestSchema, async () => {
  return { tools: TOOLS };
});

server.setRequestHandler(CallToolRequestSchema, async (request) => {
  const { name, arguments: args } = request.params;
  const params = (args ?? {}) as Record<string, unknown>;

  if (process.env.DEBUG) {
    process.stderr.write(`Tool call: ${name}\n`);
  }

  // Ensure auth and project resolution are complete before handling any tool call.
  // This is a no-op after the first successful call.
  try {
    await ensureInit();
  } catch (error) {
    return {
      content: [{ type: "text", text: initFailureMessage(error) }],
      isError: true,
    } satisfies CallToolResult;
  }

  switch (name) {
    case "ticket_create":
      return ticketCreate({
        title: params.title as string,
        description: params.description as string | undefined,
        acceptanceCriteria: params.acceptanceCriteria as string | undefined,
        labelIds: params.labelIds as string[] | undefined,
        priority: params.priority as string | undefined,
        storyPoints: params.storyPoints as number | undefined,
        projectId: params.projectId as string | undefined,
        projectName: params.projectName as string | undefined,
      });

    case "ticket_get":
      return ticketGet({
        id: params.id as string | undefined,
        number: params.number as number | undefined,
        projectId: params.projectId as string | undefined,
        projectName: params.projectName as string | undefined,
      });

    case "ticket_list":
      return ticketList({
        state: params.state as string | undefined,
        labelNames: params.labelNames as string[] | undefined,
        priority: params.priority as string | undefined,
        isBlocked: params.isBlocked as boolean | undefined,
        limit: params.limit as number | undefined,
        projectId: params.projectId as string | undefined,
        projectName: params.projectName as string | undefined,
      });

    case "ticket_update":
      return ticketUpdate({
        id: params.id as string,
        title: params.title as string | undefined,
        description: params.description as string | undefined,
        acceptanceCriteria: params.acceptanceCriteria as string | undefined,
        priority: params.priority as string | undefined,
        storyPoints: params.storyPoints as number | undefined,
      });

    case "ticket_transition":
      return ticketTransition({
        id: params.id as string,
        to: params.to as string,
      });

    case "label_list":
      return labelList();

    case "label_add":
      return labelAdd({
        ticketId: params.ticketId as string,
        labelId: params.labelId as string,
      });

    case "label_remove":
      return labelRemove({
        ticketId: params.ticketId as string,
        labelId: params.labelId as string,
      });

    case "comment_add":
      return commentAdd({
        ticketId: params.ticketId as string,
        body: params.body as string,
      });

    case "ticket_assign":
      return ticketAssign({
        ticketId: params.ticketId as string,
        userId: params.userId as string,
      });

    case "ticket_unassign":
      return ticketUnassign({
        ticketId: params.ticketId as string,
      });

    case "ticket_block_add":
    case "ticket_block_remove": {
      const blockParams = {
        blockerId: params.blockerId as string | undefined,
        blockerNumber: params.blockerNumber as number | undefined,
        blockedId: params.blockedId as string | undefined,
        blockedNumber: params.blockedNumber as number | undefined,
        projectId: params.projectId as string | undefined,
        projectName: params.projectName as string | undefined,
      };
      return name === "ticket_block_add" ? ticketBlockAdd(blockParams) : ticketBlockRemove(blockParams);
    }

    case "ticket_block_until":
      return ticketBlockUntil({
        ticketId: params.ticketId as string | undefined,
        number: params.number as number | undefined,
        projectId: params.projectId as string | undefined,
        projectName: params.projectName as string | undefined,
        until: params.until as string | undefined,
        reason: params.reason as string | undefined,
      });

    case "ticket_block_clear":
      return ticketBlockClear({
        ticketId: params.ticketId as string | undefined,
        number: params.number as number | undefined,
        projectId: params.projectId as string | undefined,
        projectName: params.projectName as string | undefined,
      });

    default:
      return {
        content: [{ type: "text", text: `Error: Unknown tool: ${name}` }],
        isError: true,
      };
  }
});

// --- Start server ---
//
// Connect to the MCP transport immediately so the server is registered before
// any network operations occur. Auth and project-name resolution happen lazily
// on the first tool call via ensureInit(). This prevents the connection
// handshake timeout that caused mcp__issues__* tools to be missing from ~50%
// of sessions when network latency or gh CLI startup was slow.

const transport = new StdioServerTransport();
await server.connect(transport);
process.stderr.write("issues-mcp server running on stdio\n");
