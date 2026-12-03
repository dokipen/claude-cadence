import { execSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";

const DEFAULT_API_URL = "http://localhost:4000/graphql";

// Holds the project ID resolved at startup from ISSUES_PROJECT_NAME.
// Avoids mutating process.env with derived state.
let resolvedProjectId: string | undefined;

// In-session cache: project name → CUID
const projectNameCache = new Map<string, string>();

export function getCachedProjectIdByName(name: string): string | undefined {
  return projectNameCache.get(name.trim().toLowerCase());
}

export function cacheProjectIdByName(name: string, id: string): void {
  projectNameCache.set(name.trim().toLowerCase(), id);
}

export function clearProjectNameCache(): void {
  projectNameCache.clear();
}

// In-memory token cache (set at startup or after refresh)
let _resolvedToken: string | undefined;
let _resolvedRefreshToken: string | undefined;

export function setResolvedProjectId(id: string): void {
  resolvedProjectId = id;
}

export function setResolvedAuthToken(token: string): void {
  _resolvedToken = token;
}

export function setResolvedRefreshToken(token: string): void {
  _resolvedRefreshToken = token;
}

export type ApiUrlSource = "env" | "cli-config" | "claude-md" | "default";

export interface ResolvedApiUrl {
  url: string;
  source: ApiUrlSource;
}

function readFileOrUndefined(path: string): string | undefined {
  try {
    return readFileSync(path, "utf8");
  } catch {
    return undefined;
  }
}

/**
 * Appends `/graphql` when the URL has no path (empty or `/`), keeping any query
 * string. A value that does not parse as a URL is returned unchanged.
 */
function normalizeConfiguredUrl(raw: string): string {
  let parsed: URL;
  try {
    parsed = new URL(raw);
  } catch {
    return raw;
  }
  if (parsed.pathname !== "" && parsed.pathname !== "/") return raw;
  const queryAt = raw.search(/[?#]/);
  const base = (queryAt === -1 ? raw : raw.slice(0, queryAt)).replace(/\/+$/, "");
  const rest = queryAt === -1 ? "" : raw.slice(queryAt);
  return `${base}/graphql${rest}`;
}

/** `apiUrl` from `<home>/.issues-cli/config.json`, if set; missing or malformed files are skipped. */
function readCliConfigApiUrl(home: string): string | undefined {
  const text = readFileOrUndefined(join(home, ".issues-cli", "config.json"));
  if (text === undefined) return undefined;
  try {
    const parsed: unknown = JSON.parse(text);
    if (parsed && typeof parsed === "object") {
      const apiUrl = (parsed as { apiUrl?: unknown }).apiUrl;
      if (typeof apiUrl === "string" && apiUrl.trim() !== "") return apiUrl.trim();
    }
  } catch {
    // Malformed JSON: fall through to the next source.
  }
  return undefined;
}

/**
 * `api_url` from the `## Ticket Provider` section of `<cwd>/CLAUDE.md`, parsed
 * like skills/ticket-provider/scripts/detect-provider.sh: fenced blocks are
 * skipped, the section ends at the next `## ` heading, keys sit at column 0 and
 * the value is the first whitespace token. Returns undefined when the section
 * names a provider other than issues-api.
 */
function readClaudeMdApiUrl(cwd: string): string | undefined {
  const text = readFileOrUndefined(join(cwd, "CLAUDE.md"));
  if (text === undefined) return undefined;
  let inFence = false;
  let inSection = false;
  let provider: string | undefined;
  let apiUrl: string | undefined;
  for (const rawLine of text.split("\n")) {
    const line = rawLine.replace(/\r/g, "");
    if (line.startsWith("```")) {
      inFence = !inFence;
      continue;
    }
    if (inFence) continue;
    if (/^## Ticket Provider\s*$/.test(line)) {
      inSection = true;
      continue;
    }
    if (!inSection) continue;
    if (line.startsWith("## ")) {
      inSection = false;
      continue;
    }
    const value = (key: string) => line.slice(key.length).trim().split(/\s+/)[0] || undefined;
    if (line.startsWith("provider:")) provider = value("provider:");
    else if (line.startsWith("api_url:")) apiUrl = value("api_url:");
  }
  if (provider !== undefined && provider !== "issues-api") return undefined;
  return apiUrl;
}

/**
 * Resolves the issues API URL. Read fresh on every call, in order:
 *   1. ISSUES_API_URL (verbatim)
 *   2. `<home>/.issues-cli/config.json` `apiUrl`
 *   3. `<cwd>/CLAUDE.md` `## Ticket Provider` `api_url` (provider must be issues-api if set)
 *   4. http://localhost:4000/graphql
 * Sources 2 and 3 get `/graphql` appended when they have no path.
 * `cwd` defaults to CLAUDE_PROJECT_DIR when set, else process.cwd().
 */
export function resolveApiUrl(opts: { cwd?: string; home?: string } = {}): ResolvedApiUrl {
  const envUrl = process.env.ISSUES_API_URL;
  if (envUrl !== undefined && envUrl.trim() !== "") {
    return { url: envUrl, source: "env" };
  }

  const home = opts.home ?? homedir();
  const cliUrl = readCliConfigApiUrl(home);
  if (cliUrl) return { url: normalizeConfiguredUrl(cliUrl), source: "cli-config" };

  const projectDir = process.env.CLAUDE_PROJECT_DIR;
  const cwd = opts.cwd ?? (projectDir && projectDir.trim() !== "" ? projectDir : process.cwd());
  const mdUrl = readClaudeMdApiUrl(cwd);
  if (mdUrl) return { url: normalizeConfiguredUrl(mdUrl), source: "claude-md" };

  return { url: DEFAULT_API_URL, source: "default" };
}

export function getApiUrl(): string {
  return resolveApiUrl().url;
}

export function getAuthToken(): string | undefined {
  // Prefer _resolvedToken when set: it was obtained (or refreshed) at runtime
  // and is always at least as fresh as the env var. This ensures that after a
  // successful re-auth the refreshed token is used for subsequent requests
  // instead of the stale ISSUES_AUTH_TOKEN that triggered the auth failure.
  //
  // Note: mid-session rotation of ISSUES_AUTH_TOKEN via env var is not supported —
  // once _resolvedToken is set, the env var is ignored until the process restarts.
  if (_resolvedToken) return _resolvedToken;
  const envToken = process.env.ISSUES_AUTH_TOKEN;
  if (envToken !== undefined && envToken.trim() !== "") {
    return envToken;
  }
  return undefined;
}

export function getRefreshToken(): string | undefined {
  // Prefer _resolvedRefreshToken when set: same rationale as getAuthToken — it was
  // written by the most recent successful re-auth and is fresher than any static env var.
  if (_resolvedRefreshToken) return _resolvedRefreshToken;
  return process.env.ISSUES_REFRESH_TOKEN || undefined;
}

export function getDefaultProjectId(): string | undefined {
  return resolvedProjectId ?? process.env.ISSUES_PROJECT_ID;
}

export function getDefaultProjectName(): string | undefined {
  return process.env.ISSUES_PROJECT_NAME;
}

export function getGhPat(): string | undefined {
  try {
    // Safety: the command string is a constant — never interpolate user input here,
    // as that would create a command injection vector.
    const token = execSync("gh auth token", { encoding: "utf8", stdio: ["pipe", "pipe", "pipe"] }).trim();
    return token || undefined;
  } catch {
    return undefined;
  }
}
