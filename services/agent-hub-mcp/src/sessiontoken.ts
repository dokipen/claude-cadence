import { request } from "node:http";
import { sessionIdFromToken } from "./config.js";

// The calling session's messaging token comes from agentd's token socket
// (#788), not the environment: every session runs as the same user, so any
// session could read another's environment. agentd identifies this process
// by its socket peer pid and answers with the token of the session it runs
// in, and no other. The token is fetched for every send and never cached, so
// a token agentd re-mints after a restart is picked up at once.

/** Env var agentd sets in each session to the token socket's path. */
export const TOKEN_SOCKET_ENV = "AGENTD_TOKEN_SOCKET";
/** HTTP path on the token socket; keep in step with TokenSocketPath in tokensock.go. */
export const TOKEN_SOCKET_PATH = "/v1/session-token";

export const TOKEN_SOCKET_TIMEOUT_MS = 10_000;
const MAX_REPLY_BYTES = 8 * 1024;

/** Raised when the token cannot be obtained; the message is safe to show (it never holds a token). */
export class SessionTokenError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "SessionTokenError";
  }
}

export interface SessionToken {
  /** The session the token names; the hub derives the sender from it. */
  sessionId: string;
  /** The messaging token. Never log it. */
  token: string;
}

function socketPath(): string {
  const raw = process.env[TOKEN_SOCKET_ENV]?.trim();
  if (!raw) {
    throw new SessionTokenError(
      `${TOKEN_SOCKET_ENV} is not set. Messages can only be sent from an agentd session; agentd ` +
        "sets this variable in every session it starts when it has a hub configured and its token " +
        "socket started (check agentd's log for \"token socket disabled\"). Sessions created before " +
        "the token socket existed do not have it and must be restarted."
    );
  }
  return raw;
}

/** Ask agentd's token socket for this session's messaging token. */
export function fetchSessionToken(timeoutMs = TOKEN_SOCKET_TIMEOUT_MS): Promise<SessionToken> {
  let path: string;
  try {
    path = socketPath();
  } catch (e) {
    return Promise.reject(e);
  }
  return new Promise((resolve, reject) => {
    const fail = (msg: string) => reject(new SessionTokenError(`cannot get the session token from agentd: ${msg}`));
    const req = request(
      { socketPath: path, path: TOKEN_SOCKET_PATH, method: "GET", host: "agentd", timeout: timeoutMs },
      (res) => {
        const chunks: Buffer[] = [];
        let size = 0;
        res.on("data", (c: Buffer) => {
          size += c.length;
          if (size > MAX_REPLY_BYTES) {
            req.destroy();
            fail("reply too large");
            return;
          }
          chunks.push(c);
        });
        res.on("error", (e) => fail(e.message));
        res.on("end", () => {
          if (size > MAX_REPLY_BYTES) return;
          const body = Buffer.concat(chunks).toString("utf8");
          if (res.statusCode !== 200) {
            // agentd's error bodies never contain a token.
            fail(`agentd answered ${res.statusCode}: ${body.trim().slice(0, 200) || "no detail"}`);
            return;
          }
          let parsed: unknown;
          try {
            parsed = JSON.parse(body);
          } catch {
            fail("malformed reply");
            return;
          }
          const { session_id: sessionId, token } = (parsed ?? {}) as { session_id?: unknown; token?: unknown };
          if (
            typeof sessionId !== "string" ||
            typeof token !== "string" ||
            sessionId === "" ||
            sessionIdFromToken(token) !== sessionId
          ) {
            fail("malformed reply");
            return;
          }
          resolve({ sessionId, token });
        });
      }
    );
    req.on("timeout", () => {
      req.destroy();
      fail(`no answer within ${timeoutMs} ms`);
    });
    // Connection errors (missing socket, refused) carry the path, not a secret.
    req.on("error", (e) => fail(e.message));
    req.end();
  });
}
