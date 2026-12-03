import {
  bootstrapAuth,
  describeServer,
  getServer,
  toNetworkError,
  UntrustedServerError,
} from "./client.js";
import {
  getAuthToken,
  getDefaultProjectId,
  getDefaultProjectName,
  setResolvedProjectId,
} from "./config.js";
import { resolveProjectName } from "./projects.js";

// --- Lazy initialization ---
//
// Auth and project-name resolution are deferred to the first tool call so the
// server connects to the MCP transport immediately. Running these operations
// before server.connect() caused intermittent startup failures: Claude Code's
// MCP connection handshake timed out while the server was still waiting on
// network requests (gh auth token + GraphQL project lookup), causing the
// mcp__issues__* tools to be absent from ~50% of sessions.

let initPromise: Promise<void> | null = null;
let serverAnnounced = false;

/** Test-only: forget the announce line and any cached init promise. */
export function resetInitForTests(): void {
  initPromise = null;
  serverAnnounced = false;
}

export async function runInit(): Promise<void> {
  // Pinned once per process (see getServer).
  const { url, source } = getServer();
  if (source === "claude-md-untrusted") {
    // Fail closed before any request or credential is sent.
    throw new UntrustedServerError(url);
  }
  if (!serverAnnounced) {
    serverAnnounced = true;
    // stderr only: stdout carries the MCP protocol.
    process.stderr.write(`issues-mcp: using issues server ${describeServer(url, source)}\n`);
  }

  if (!getAuthToken()) {
    process.stderr.write("ISSUES_AUTH_TOKEN not set, attempting auto-authentication via gh auth token...\n");
    const ok = await bootstrapAuth();
    if (!ok) {
      throw new Error(
        `Authentication failed against issues server ${describeServer(url, source)}. ` +
        "Set ISSUES_AUTH_TOKEN or ensure `gh auth token` returns a valid token.",
      );
    }
    process.stderr.write("Auto-authentication successful.\n");
  }

  const projectName = getDefaultProjectName();
  const projectId = getDefaultProjectId();

  if (projectName && !projectId) {
    process.stderr.write(`Resolving project name "${projectName}" to ID...\n`);
    try {
      const resolvedId = await resolveProjectName(projectName);
      setResolvedProjectId(resolvedId);
      process.stderr.write(`Resolved project "${projectName}" => ${resolvedId}\n`);
    } catch (error) {
      const err = toNetworkError(error, url) ?? error;
      process.stderr.write(
        `Warning: Could not resolve project name "${projectName}": ${err instanceof Error ? err.message : String(err)}\n` +
        `Warning: Project-scoped tools will fail until ISSUES_PROJECT_ID or a resolvable ISSUES_PROJECT_NAME is set.\n`
      );
      // Non-fatal: tools that don't need a default project will still work.
    }
  }
}

/** The tool-call error text shown when ensureInit() rejects. */
export function initFailureMessage(error: unknown): string {
  return `Initialization failed: ${error instanceof Error ? error.message : String(error)}`;
}

export function ensureInit(): Promise<void> {
  if (!initPromise) {
    initPromise = runInit().catch((err) => {
      // Clear the cached promise on failure so the next tool call retries
      // instead of permanently returning the same rejection.
      initPromise = null;
      throw err;
    });
  }
  return initPromise;
}
