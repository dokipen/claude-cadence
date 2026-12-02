// Test helper: a fake agentd token socket on a unix socket in a temp dir.
import { createServer, type IncomingMessage, type ServerResponse, type Server } from "node:http";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

export interface FakeTokenSocket {
  path: string;
  requests: number;
  close(): Promise<void>;
}

export type Handler = (req: IncomingMessage, res: ServerResponse) => void;

/** Serve a token for sessionId, the way agentd does. */
export function tokenReply(sessionId: string, token: string): Handler {
  return (_req, res) => {
    res.writeHead(200, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ session_id: sessionId, token }));
  };
}

export async function startFakeTokenSocket(handler: Handler): Promise<FakeTokenSocket> {
  const dir = mkdtempSync(join(tmpdir(), "tk"));
  const path = join(dir, "token.sock");
  const fake: FakeTokenSocket = {
    path,
    requests: 0,
    close: async () => {
      await new Promise<void>((r) => {
        server.closeAllConnections();
        server.close(() => r());
      });
      rmSync(dir, { recursive: true, force: true });
    },
  };
  const server: Server = createServer((req, res) => {
    fake.requests++;
    handler(req, res);
  });
  await new Promise<void>((resolve, reject) => {
    server.once("error", reject);
    server.listen(path, () => resolve());
  });
  return fake;
}
