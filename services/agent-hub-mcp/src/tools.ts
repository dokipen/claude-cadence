import type { CallToolResult, Tool } from "@modelcontextprotocol/sdk/types.js";
import { agentSessionFind, agentSessionSend, toolError } from "./tools/sessions.js";

export const TOOLS: Tool[] = [
  {
    name: "agent_session_find",
    description:
      "Find agentd sessions across all online agents via the agent-hub. Filters are optional and combined with AND. " +
      "Returns JSON `{ sessions: [{ session_id, agent_name, session_name, profile, project, ticket, state, waiting_for_input }], errors: [{ agent_name, error }] }`; " +
      "`errors` lists agents that could not be queried.",
    inputSchema: {
      type: "object",
      properties: {
        project: {
          type: "string",
          description: "Project name (profile repo basename or profile name), case-insensitive",
        },
        ticket: {
          type: "integer",
          minimum: 1,
          description: "Ticket number the session is working on (positive integer)",
        },
        state: {
          type: "string",
          description: 'Session state filter, e.g. "running"',
        },
      },
    },
  },
  {
    name: "agent_session_send",
    description:
      "Send a short text message into another running agentd session's terminal. The recipient sees " +
      "`[agent message from <your session id>] <text>` as a new prompt; the hub verifies your session id " +
      "from a token agentd gives only to processes inside your session, so this only works from inside an agentd session. Newlines and control characters are " +
      "flattened to spaces. Delivery is fire-and-forget: no reply is returned. Rate limited per sender and per target. " +
      "Use agent_session_find to discover session ids. You cannot message your own session.",
    inputSchema: {
      type: "object",
      properties: {
        session_id: {
          type: "string",
          description: "Target session id (from agent_session_find)",
        },
        text: {
          type: "string",
          minLength: 1,
          description: "Message text; non-empty, at most 4096 bytes UTF-8",
        },
      },
      required: ["session_id", "text"],
    },
  },
];

export function listTools(): Tool[] {
  return TOOLS;
}

export async function callTool(name: string, args: Record<string, unknown> | undefined): Promise<CallToolResult> {
  const params = args ?? {};
  switch (name) {
    case "agent_session_find":
      return agentSessionFind({ project: params.project, ticket: params.ticket, state: params.state });
    case "agent_session_send":
      return agentSessionSend({ session_id: params.session_id, text: params.text });
    default:
      return toolError(`Unknown tool: ${name}`);
  }
}
