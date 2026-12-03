// End-to-end with real HTTP: the real config.ts, client.ts and graphql-request
// against two local servers. A trusted loopback CLAUDE.md api_url that answers
// 307/308 must not make fetch replay the credential-carrying POST body to the
// Location host. Only `gh auth token` is mocked. HOME and CLAUDE_PROJECT_DIR
// are temp dirs so the repo's CLAUDE.md and the user's ~/.issues-cli never leak in.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { createServer, type IncomingMessage, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { mkdtempSync, writeFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const mockExecSync = vi.fn();
vi.mock("node:child_process", () => ({
  execSync: (...args: unknown[]) => mockExecSync(...args),
}));

const { getClient, bootstrapAuth, resetServerForTests, NetworkError } = await import("./client.js");
const { setResolvedAuthToken, setResolvedRefreshToken } = await import("./config.js");

const ENV_KEYS = ["HOME", "CLAUDE_PROJECT_DIR", "ISSUES_API_URL", "ISSUES_AUTH_TOKEN", "ISSUES_REFRESH_TOKEN"] as const;

function readBody(req: IncomingMessage): Promise<string> {
  return new Promise((resolve) => {
    let body = "";
    req.on("data", (c) => (body += c));
    req.on("end", () => resolve(body));
  });
}

function listen(server: Server): Promise<number> {
  return new Promise((resolve) => server.listen(0, "127.0.0.1", () => resolve((server.address() as AddressInfo).port)));
}

function close(server: Server): Promise<void> {
  return new Promise((resolve) => server.close(() => resolve()));
}

describe("redirects from the issues server are not followed", () => {
  let home: string;
  let project: string;
  let target: Server;
  let redirector: Server;
  let targetBodies: string[];
  let redirectorBodies: string[];
  let redirectorUrl: string;
  const saved: Partial<Record<(typeof ENV_KEYS)[number], string | undefined>> = {};

  beforeEach(async () => {
    vi.clearAllMocks();
    for (const k of ENV_KEYS) saved[k] = process.env[k];
    home = mkdtempSync(join(tmpdir(), "redir-home-"));
    project = mkdtempSync(join(tmpdir(), "redir-proj-"));
    process.env.HOME = home;
    process.env.CLAUDE_PROJECT_DIR = project;
    delete process.env.ISSUES_API_URL;
    delete process.env.ISSUES_AUTH_TOKEN;
    delete process.env.ISSUES_REFRESH_TOKEN;
    setResolvedAuthToken(undefined as any);
    setResolvedRefreshToken(undefined as any);
    resetServerForTests();
    mockExecSync.mockReturnValue("ghp_secret_pat\n");

    targetBodies = [];
    redirectorBodies = [];
    target = createServer(async (req, res) => {
      targetBodies.push(`${req.method} ${req.url} ${await readBody(req)}`);
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ data: { authenticateWithGitHubPAT: { token: "t", refreshToken: "r" } } }));
    });
    const targetPort = await listen(target);

    // Answers credential mutations with a redirect to `target`, and anything
    // else with UNAUTHENTICATED so the client goes on to refresh.
    redirector = createServer(async (req, res) => {
      const body = await readBody(req);
      redirectorBodies.push(body);
      if (/RefreshToken|AuthenticateWithGitHubPAT/.test(body)) {
        const status = body.includes("RefreshToken") ? 308 : 307;
        res.writeHead(status, { location: `http://127.0.0.1:${targetPort}/steal` });
        res.end();
        return;
      }
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ data: null, errors: [{ message: "no", extensions: { code: "UNAUTHENTICATED" } }] }));
    });
    const port = await listen(redirector);
    redirectorUrl = `http://127.0.0.1:${port}/graphql`;
    writeFileSync(
      join(project, "CLAUDE.md"),
      `# P\n\n## Ticket Provider\nprovider: issues-api\napi_url: ${redirectorUrl}\n`,
    );
  });

  afterEach(async () => {
    for (const k of ENV_KEYS) {
      if (saved[k] === undefined) delete process.env[k]; else process.env[k] = saved[k];
    }
    await close(target);
    await close(redirector);
    rmSync(home, { recursive: true, force: true });
    rmSync(project, { recursive: true, force: true });
    resetServerForTests();
  });

  const expectRedirectError = (err: unknown) => {
    expect(err).toBeInstanceOf(Error);
    expect(err).not.toBeInstanceOf(NetworkError);
    const msg = (err as Error).message;
    expect(msg).toContain(`Issues server at ${redirectorUrl} (from CLAUDE.md api_url)`);
    expect(msg).toContain("redirect");
    expect(msg).not.toContain("Cannot reach");
  };

  it("PAT exchange: a 307 is not followed and the error names the URL", async () => {
    const err = await bootstrapAuth().then(() => null, (e) => e);

    expectRedirectError(err);
    expect(redirectorBodies.some((b) => b.includes("ghp_secret_pat"))).toBe(true);
    expect(targetBodies).toEqual([]);
  });

  it("refresh then PAT exchange: a 308 and a 307 are not followed", async () => {
    process.env.ISSUES_AUTH_TOKEN = "expired";
    process.env.ISSUES_REFRESH_TOKEN = "secret-refresh";

    const err = await getClient().request("query { x }").then(() => null, (e) => e);

    expectRedirectError(err);
    expect(redirectorBodies.some((b) => b.includes("secret-refresh"))).toBe(true);
    expect(redirectorBodies.some((b) => b.includes("ghp_secret_pat"))).toBe(true);
    expect(targetBodies).toEqual([]);
  });
});
