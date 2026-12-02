#!/usr/bin/env node
import { Server } from "@modelcontextprotocol/sdk/server/index.js";
import { StdioServerTransport } from "@modelcontextprotocol/sdk/server/stdio.js";
import { CallToolRequestSchema, ListToolsRequestSchema } from "@modelcontextprotocol/sdk/types.js";
import { callTool, listTools } from "./tools.js";

// Configuration (AGENT_HUB_URL / CADENCE_API_URL / HUB_API_TOKEN) is resolved
// lazily on each tool call. Nothing here touches the network or validates env
// before server.connect(), so the MCP handshake can never time out or fail
// because the hub is unreachable or unconfigured.

const server = new Server({ name: "agent-hub-mcp", version: "0.0.1" }, { capabilities: { tools: {} } });

server.setRequestHandler(ListToolsRequestSchema, async () => ({ tools: listTools() }));

server.setRequestHandler(CallToolRequestSchema, async (request) => {
  const { name, arguments: args } = request.params;
  if (process.env.DEBUG) {
    process.stderr.write(`Tool call: ${name}\n`);
  }
  return callTool(name, args as Record<string, unknown> | undefined);
});

const transport = new StdioServerTransport();
await server.connect(transport);
process.stderr.write("agent-hub-mcp server running on stdio\n");
