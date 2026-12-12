import { spawn, execSync, type ChildProcess } from "node:child_process";
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";

import jwt from "jsonwebtoken";
import { randomBytes } from "node:crypto";
import { inject } from "vitest";

import { buildChildEnv } from "./childEnv.js";

// Resolve paths relative to repo root (two levels up from issues-cli/)
const REPO_ROOT = resolve(__dirname, "../../../..");
const ISSUES_SERVICE_DIR = join(REPO_ROOT, "services", "issues");
const ISSUES_CLI_DIR = join(REPO_ROOT, "services", "issues-cli");

const TEST_JWT_SECRET = "test-secret";
export const TEST_USER_ID = "test-user-id-000";
export const TEST_PROJECT_ID = "e2e-cli-project";
export const TEST_PROJECT_NAME = "E2E CLI Project";
export const TEST_PROJECT_REPO = "e2e-org/cli-repo";

/**
 * Create a throwaway HOME for child processes. The CLI keeps credentials in
 * homedir()/.issues-cli (src/config.ts), so passing the real HOME through lets
 * tests such as `auth logout` delete the developer's real login.
 */
export function createIsolatedHome(): string {
  return mkdtempSync(join(tmpdir(), "issues-e2e-home-"));
}

/**
 * Child env from the allowlist in childEnv.ts, with HOME (and USERPROFILE on
 * Windows) pointed at `home`, plus `extra`. ISSUES_AUTH_TOKEN /
 * ISSUES_REFRESH_TOKEN are not on the allowlist: src/config.ts reads them ahead
 * of the auth file, so ambient tokens from the developer's shell would make
 * `unauthenticatedCli` authenticated and send the real token to the test
 * server. Callers that want auth set ISSUES_AUTH_TOKEN explicitly.
 */
export function isolatedEnv(home: string, extra: Record<string, string>): Record<string, string> {
  return buildChildEnv({ ...extra, HOME: home, USERPROFILE: home });
}

export interface TestServer {
  url: string;
  authToken: string;
  /** A valid, unrevoked refresh token for the test user (seeded in the DB). */
  refreshToken: string;
  /** PID of the server process; also its process group id (spawned detached). */
  pid: number;
  /** Resolves when the server process exits, with its exit code or signal. */
  exited: Promise<{ code: number | null; signal: NodeJS.Signals | null }>;
  cleanup: () => void;
}

export interface TestServerOptions {
  /** Extra env for the server, over the defaults (tests use it to make startup fail). */
  env?: Record<string, string>;
  /** How long to wait for "Server ready". Default 15 s. */
  startTimeoutMs?: number;
}

// tsx's loader from issues-cli's own node_modules (a devDependency here), not the
// issues service's: in CI that service's node_modules comes from a build artifact,
// which loses the exec bit on esbuild's binary (spawn EACCES).
const TSX_LOADER = pathToFileURL(createRequire(join(ISSUES_CLI_DIR, "package.json")).resolve("tsx")).href;

// Preloaded into every test server: it exits when its stdin pipe closes, i.e. when
// the worker that started it is gone, even if that worker was SIGKILLed.
const EXIT_WITH_PARENT = pathToFileURL(join(__dirname, "exit-with-parent.mjs")).href;

// Servers this worker started and has not killed yet. Each pid is also a process
// group id (detached spawn), so killing -pid takes the whole tree. POSIX only, like
// the rest of this harness (process groups, negative-pid kill).
const liveServers = new Set<number>();
// Every server pid this worker has started, for tests that check none survive.
const startedServers: number[] = [];
let exitHooksInstalled = false;

/** Pids of every test server this worker has started, in order. */
export function startedServerPids(): number[] {
  return [...startedServers];
}

/**
 * SIGKILL the server's process group. The server does exit on SIGTERM (src/index.ts,
 * covered in server-lifecycle.e2e.ts), but SIGKILL to the group also takes anything
 * the server started, and a throwaway server on a temp SQLite DB has nothing to flush.
 */
function killServer(pid: number): void {
  // Once killed, never signal that pgid again: the pid could be reused. (A server
  // whose leader crashed stays listed until killed, so its group is signalled once
  // more at cleanup; a pgid can't be reused while any member lives, so the only
  // exposure is a fully dead group whose id was reassigned in between.)
  if (!liveServers.delete(pid)) return;
  try {
    process.kill(-pid, "SIGKILL");
  } catch {
    // group already gone
  }
}

function killAllServers(): void {
  for (const pid of [...liveServers]) killServer(pid);
}

/**
 * Kill any server still running when this worker exits or is interrupted, so an
 * aborted run (Ctrl-C, runner timeout, session ending) doesn't leave servers behind.
 * The stdin watchdog (exit-with-parent.mjs) covers a worker that is SIGKILLed.
 */
function installExitHooks(): void {
  if (exitHooksInstalled) return;
  exitHooksInstalled = true;
  process.on("exit", killAllServers);
  // A vitest fork worker talks to the main process over IPC. If the main process
  // dies (e.g. SIGINT/SIGTERM sent to it alone), the worker can live on, orphaned,
  // stuck in a hanging test and still holding the servers' stdin: kill them now.
  if (process.channel) process.on("disconnect", killAllServers);
  for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"] as const) {
    const onSignal = () => {
      killAllServers();
      process.removeListener(signal, onSignal);
      // Leave the signal to the runner's own handlers if it has any; otherwise
      // re-raise it so the worker still dies the way it would have.
      if (process.listenerCount(signal) === 0) process.kill(process.pid, signal);
    };
    process.on(signal, onSignal);
  }
}

/** Record the pid for globalSetup's teardown check (see globalSetup.ts). */
function recordServerPid(pid: number): void {
  try {
    writeFileSync(join(inject("serverPidDir") as string, String(pid)), "");
  } catch {
    // best-effort: the teardown check is a backstop, not the cleanup itself
  }
}

/**
 * Start the Apollo Server as a child process with a fresh SQLite database.
 * Waits for "Server ready" on stdout before resolving.
 * Creates a test user and returns a valid auth token.
 *
 * The server is `node --import <tsx loader> src/index.ts`, not `npx tsx`: npx doesn't pass
 * signals on to its children, so killing it left tsx and the server running.
 * It is spawned detached and killed as a process group, on cleanup and on every
 * failed start.
 */
export async function createTestServer(opts: TestServerOptions = {}): Promise<TestServer> {
  const tmpDir = mkdtempSync(join(tmpdir(), "issues-e2e-"));
  try {
    return await startServer(tmpDir, opts);
  } catch (err) {
    rmSync(tmpDir, { recursive: true, force: true });
    throw err;
  }
}

async function startServer(tmpDir: string, opts: TestServerOptions): Promise<TestServer> {
  const home = join(tmpDir, "home");
  mkdirSync(home);
  const dbPath = join(tmpDir, "test.db");
  const databaseUrl = `file:${dbPath}`;

  // Copy the pre-migrated and pre-seeded template DB (created once in globalSetup).
  // Also copy WAL and SHM files if present — SQLite WAL mode keeps committed writes
  // in a separate -wal file until checkpointed, so omitting it would lose seeded data.
  const templateDbPath = inject("templateDbPath") as string;
  copyFileSync(templateDbPath, dbPath);
  for (const suffix of ["-wal", "-shm"]) {
    if (existsSync(`${templateDbPath}${suffix}`)) {
      copyFileSync(`${templateDbPath}${suffix}`, `${dbPath}${suffix}`);
    }
  }

  const env = isolatedEnv(home, {
    DATABASE_URL: databaseUrl,
    PORT: "0",
    JWT_SECRET: TEST_JWT_SECRET,
    ...opts.env,
  });

  // Create a test user directly via SQL
  const sqlFile = join(tmpDir, "create-test-user.sql");
  const now = new Date().toISOString();
  const refreshToken = randomBytes(32).toString("hex");
  const refreshExpires = new Date(Date.now() + 30 * 24 * 60 * 60 * 1000).toISOString();
  writeFileSync(sqlFile, [
    `INSERT INTO User (id, githubId, login, displayName, avatarUrl, createdAt, updatedAt) VALUES ('${TEST_USER_ID}', 12345, 'testuser', 'Test User', NULL, '${now}', '${now}');`,
    `INSERT INTO Project (id, name, repository, createdAt, updatedAt) VALUES ('${TEST_PROJECT_ID}', '${TEST_PROJECT_NAME}', '${TEST_PROJECT_REPO}', '${now}', '${now}');`,
    `INSERT INTO RefreshToken (id, token, userId, expiresAt, revoked, createdAt) VALUES ('test-refresh-token-0', '${refreshToken}', '${TEST_USER_ID}', '${refreshExpires}', 0, '${now}');`,
  ].join("\n"));

  execSync(`npx prisma db execute --file ${sqlFile} --schema prisma/schema.prisma`, {
    cwd: ISSUES_SERVICE_DIR,
    env,
    stdio: "pipe",
  });

  // Sign a JWT for the test user (includes jti for revocation support)
  const jti = randomBytes(16).toString("hex");
  const authToken = jwt.sign({ userId: TEST_USER_ID, jti }, TEST_JWT_SECRET, { expiresIn: "1h" });

  // Start the server as a child process. stdin stays an open pipe: the watchdog
  // preload exits the server when it closes.
  installExitHooks();
  const serverProcess = spawn(
    process.execPath,
    ["--import", TSX_LOADER, "--import", EXIT_WITH_PARENT, join(ISSUES_SERVICE_DIR, "src", "index.ts")],
    {
      env,
      cwd: ISSUES_SERVICE_DIR,
      stdio: ["pipe", "pipe", "pipe"],
      detached: true,
    },
  );
  const pid = serverProcess.pid;
  const exited = new Promise<{ code: number | null; signal: NodeJS.Signals | null }>((r) =>
    serverProcess.on("exit", (code, signal) => r({ code, signal })),
  );
  if (pid !== undefined) {
    liveServers.add(pid);
    startedServers.push(pid);
    recordServerPid(pid);
  }
  const kill = () => {
    if (pid !== undefined) killServer(pid);
  };

  // Wait for "Server ready at <url>" in stdout and extract the actual bound URL.
  // Every way out other than "ready" kills the server before rejecting.
  const startTimeoutMs = opts.startTimeoutMs ?? 15_000;
  const url = await new Promise<string>((resolvePromise, reject) => {
    let settled = false;
    let stderr = "";
    const fail = (message: string) => {
      if (settled) return;
      settled = true;
      clearTimeout(timeout);
      kill();
      reject(new Error(`${message}\nStderr: ${stderr}`));
    };
    const timeout = setTimeout(() => {
      fail(`Server did not start within ${startTimeoutMs} ms`);
    }, startTimeoutMs);

    serverProcess.stdout.on("data", (data: Buffer) => {
      const match = data.toString().match(/Server ready at (http:\/\/localhost:\d+)/);
      if (match && !settled) {
        settled = true;
        clearTimeout(timeout);
        resolvePromise(match[1]);
      }
    });

    serverProcess.stderr.on("data", (data: Buffer) => {
      stderr += data.toString();
    });

    serverProcess.on("error", (err) => {
      fail(`Server process error: ${err.message}`);
    });

    // The pid stays in liveServers after the leader exits: anything it left in
    // its group is still killed by cleanup or the exit hooks.
    serverProcess.on("exit", (code, signal) => {
      fail(`Server exited before it was ready (code ${code}, signal ${signal})`);
    });
  });

  const cleanup = () => {
    kill();
    try {
      rmSync(tmpDir, { recursive: true, force: true });
    } catch {
      // best-effort cleanup
    }
  };

  return { url, authToken, refreshToken, pid: pid!, exited, cleanup };
}

export interface CliResult {
  stdout: string;
  stderr: string;
  exitCode: number | null;
}

/**
 * Run the issues CLI as a child process pointing at the given server URL.
 * Optionally pass an auth token via ISSUES_AUTH_TOKEN env var.
 */
export function runCli(serverUrl: string, args: string[], opts: ExecCliOptions): Promise<CliResult> {
  return new Promise((resolve) => {
    const child = execCliProcess(serverUrl, args, opts);

    let stdout = "";
    let stderr = "";

    child.stdout.on("data", (data: Buffer) => {
      stdout += data.toString();
    });

    child.stderr.on("data", (data: Buffer) => {
      stderr += data.toString();
    });

    child.on("close", (code) => {
      resolve({ stdout, stderr, exitCode: code });
    });

    child.on("error", (err) => {
      resolve({ stdout, stderr: stderr + err.message, exitCode: 1 });
    });
  });
}

export interface ExecCliOptions {
  /** Temp HOME for the CLI (from createIsolatedHome). Required: never the real one. */
  home: string;
  authToken?: string;
  cwd?: string;
}

function execCliProcess(serverUrl: string, args: string[], opts: ExecCliOptions): ChildProcess {

  // Disable chalk colors and ora spinners for predictable output
  const env = isolatedEnv(opts.home, {
    ISSUES_API_URL: serverUrl,
    FORCE_COLOR: "0",
    NO_COLOR: "1",
    ...(opts.authToken ? { ISSUES_AUTH_TOKEN: opts.authToken } : {}),
  });

  // node with issues-cli's own tsx loader, not `npx tsx`: from a cwd outside
  // issues-cli (project-inference tests) npx can't see the local tsx and fetches
  // the latest from the registry, which fails offline or on a fresh release (#858).
  return spawn(
    process.execPath,
    ["--import", TSX_LOADER, join(ISSUES_CLI_DIR, "src", "index.ts"), ...args],
    {
      env,
      cwd: opts.cwd ?? ISSUES_CLI_DIR,
      stdio: ["pipe", "pipe", "pipe"],
    }
  );
}

/**
 * Run the issues CLI with data written to stdin.
 */
export function runCliWithStdin(
  serverUrl: string,
  args: string[],
  stdinData: string,
  opts: ExecCliOptions,
): Promise<CliResult> {
  return new Promise((resolve) => {
    const child = execCliProcess(serverUrl, args, opts);

    let stdout = "";
    let stderr = "";

    child.stdout.on("data", (data: Buffer) => {
      stdout += data.toString();
    });

    child.stderr.on("data", (data: Buffer) => {
      stderr += data.toString();
    });

    child.on("close", (code) => {
      resolve({ stdout, stderr, exitCode: code });
    });

    child.on("error", (err) => {
      resolve({ stdout, stderr: stderr + err.message, exitCode: 1 });
    });

    child.stdin.write(stdinData);
    child.stdin.end();
  });
}

export interface TestSuite {
  url: string;
  authToken: string;
  /** Valid refresh token for the test user; see TestServer.refreshToken. */
  refreshToken: string;
  /** Temp HOME every CLI call in this suite runs with. */
  home: string;
  cleanup: () => void;
  cli: (...args: string[]) => Promise<CliResult>;
  cliInDir: (cwd: string, ...args: string[]) => Promise<CliResult>;
  unauthenticatedCli: (...args: string[]) => Promise<CliResult>;
  cliWithStdin: (stdinData: string, ...args: string[]) => Promise<CliResult>;
}

/**
 * Setup helper for use in beforeAll/afterAll.
 *
 * Usage:
 *   let suite: TestSuite;
 *   beforeAll(async () => { suite = await setupTestSuite(); });
 *   afterAll(() => suite.cleanup());
 */
export async function setupTestSuite(): Promise<TestSuite> {
  const server = await createTestServer();
  const { url, authToken, refreshToken } = server;
  const home = createIsolatedHome();
  const cli = (...args: string[]) => runCli(url, args, { home, authToken });
  const cliInDir = (cwd: string, ...args: string[]) => runCli(url, args, { home, authToken, cwd });
  const unauthenticatedCli = (...args: string[]) => runCli(url, args, { home });
  const cliWithStdin = (stdinData: string, ...args: string[]) =>
    runCliWithStdin(url, args, stdinData, { home });
  const cleanup = () => {
    server.cleanup();
    rmSync(home, { recursive: true, force: true });
  };
  return { url, authToken, refreshToken, home, cleanup, cli, cliInDir, unauthenticatedCli, cliWithStdin };
}
