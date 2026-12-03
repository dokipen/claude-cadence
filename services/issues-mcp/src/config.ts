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

/**
 * Where the API URL came from. `claude-md` is the `api_url` of a repo config
 * file (CLAUDE.md, AGENTS.md or GEMINI.md: see REPO_CONFIG_FILES); which one
 * is in `ResolvedApiUrl.file`. `claude-md-untrusted` is such an `api_url` that
 * failed the trust gate (not loopback): the client must refuse to send any
 * request or credential to it.
 */
export type ApiUrlSource = "env" | "cli-config" | "claude-md" | "claude-md-untrusted" | "default";

export interface ResolvedApiUrl {
  url: string;
  source: ApiUrlSource;
  /** For `claude-md` sources: the config file the URL came from, e.g. "AGENTS.md". */
  file?: string;
}

/**
 * Repo agent config files, in precedence order. For each section, the first
 * file holding a real (non-fenced) `## <Section>` heading wins. All three are
 * repo-controlled, so all three get the same trust gate. Port of
 * skills/project-ops/scripts/repo-config.sh; rules in docs/repo-config.md,
 * shared cases in tests/fixtures/repo-config/.
 */
export const REPO_CONFIG_FILES = ["CLAUDE.md", "AGENTS.md", "GEMINI.md"] as const;

function readFileOrUndefined(path: string): string | undefined {
  try {
    return readFileSync(path, "utf8");
  } catch {
    return undefined;
  }
}

/**
 * Normalizes a file-sourced URL: trims it, and gives a URL whose path is empty
 * or only slashes the path `/graphql`, keeping any query string. Returns
 * undefined (so the caller falls through to the next source) for a value that
 * does not parse as a URL, whose scheme is not http or https, or that carries
 * userinfo (a username or password).
 */
export function normalizeConfiguredUrl(raw: string): string | undefined {
  let parsed: URL;
  try {
    parsed = new URL(raw.trim());
  } catch {
    return undefined;
  }
  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") return undefined;
  if (parsed.username !== "" || parsed.password !== "") return undefined;
  if (/^\/*$/.test(parsed.pathname)) parsed.pathname = "/graphql";
  return parsed.href;
}

/**
 * True when `url` points at this machine: `localhost`, 127.0.0.0/8 or `[::1]`.
 * `*.localhost` is not trusted: how it resolves depends on the system resolver.
 */
export function isLoopbackUrl(url: string): boolean {
  let host: string;
  try {
    host = new URL(url).hostname.toLowerCase();
  } catch {
    return false;
  }
  if (host === "localhost") return true;
  if (host === "[::1]") return true;
  // WHATWG URL parsing canonicalizes IPv4 (e.g. 127.1 -> 127.0.0.1).
  return /^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(host);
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

const FENCE_RE = /^ *(`{3,}|~{3,})/;
// Whitespace is ASCII only (awk's [[:space:]] under LC_ALL=C, less CR/LF), so
// NBSP and other Unicode spaces are not separators: the shell, Python and
// TypeScript parsers must split a line identically.
const HEADING_RE = /^#+([ \t\v\f]|$)/;
const ONLY_WS_RE = /^[ \t\v\f]*$/;
const TRAILING_WS_RE = /[ \t\v\f]+$/;
const LEADING_WS_RE = /^[ \t\v\f]+/;
const WS_RUN_RE = /[ \t\v\f]+/;

/**
 * Body lines of the first real `## <section>` in `text`, or undefined if there
 * is none. A fence opens on optional spaces then 3+ backticks or tildes, and
 * closes only on the same character, at least as long, with nothing after it;
 * headings inside fences are not real. The section ends at the next heading of
 * any level. CR characters and a leading UTF-8 BOM are dropped.
 */
export function configSectionLines(text: string, section: string): string[] | undefined {
  const want = `## ${section}`;
  if (text.startsWith("\uFEFF")) text = text.slice(1);
  let inCode = false;
  let openFence = "";
  let body: string[] | undefined;
  for (const rawLine of text.split("\n")) {
    const line = rawLine.replace(/\r/g, "");
    const m = FENCE_RE.exec(line);
    if (inCode) {
      if (
        m &&
        m[1][0] === openFence[0] &&
        m[1].length >= openFence.length &&
        ONLY_WS_RE.test(line.slice(m[0].length))
      ) {
        inCode = false;
        openFence = "";
      }
      continue;
    }
    if (m) {
      inCode = true;
      openFence = m[1];
      continue;
    }
    if (body === undefined) {
      if (line.replace(TRAILING_WS_RE, "") === want) body = [];
      continue;
    }
    if (HEADING_RE.test(line)) break;
    body.push(line);
  }
  return body;
}

/**
 * Value of a column-0 `key:` line (its first whitespace token); the first line
 * with a non-empty value wins.
 */
export function configKey(lines: string[], key: string): string | undefined {
  const prefix = `${key}:`;
  for (const line of lines) {
    if (!line.startsWith(prefix)) continue;
    const value = line.slice(prefix.length).replace(LEADING_WS_RE, "").split(WS_RUN_RE)[0];
    if (value) return value;
  }
  return undefined;
}

/**
 * The first of REPO_CONFIG_FILES in `dir` holding a real `## <section>`, with
 * that section's body lines; undefined if none has one.
 */
export function readRepoConfigSection(
  dir: string,
  section: string,
): { file: string; lines: string[] } | undefined {
  for (const file of REPO_CONFIG_FILES) {
    const text = readFileOrUndefined(join(dir, file));
    if (text === undefined) continue;
    const lines = configSectionLines(text, section);
    if (lines !== undefined) return { file, lines };
  }
  return undefined;
}

/**
 * `api_url` from the `## Ticket Provider` section of the first of CLAUDE.md,
 * AGENTS.md, GEMINI.md in `cwd` that has one, with the file it came from.
 * Returns undefined when that section has no api_url or names a provider
 * other than issues-api (the other files are not consulted: per-section, not
 * per-key, precedence).
 */
function readRepoConfigApiUrl(cwd: string): { url: string; file: string } | undefined {
  const section = readRepoConfigSection(cwd, "Ticket Provider");
  if (section === undefined) return undefined;
  const provider = configKey(section.lines, "provider");
  if (provider !== undefined && provider !== "issues-api") return undefined;
  const url = configKey(section.lines, "api_url");
  return url === undefined ? undefined : { url, file: section.file };
}

/**
 * Resolves the issues API URL. Pure: reads fresh on every call (the client
 * pins the result once per process). In order:
 *   1. ISSUES_API_URL (verbatim)
 *   2. `<home>/.issues-cli/config.json` `apiUrl`
 *   3. `## Ticket Provider` `api_url` of the first of `<cwd>/CLAUDE.md`,
 *      `AGENTS.md`, `GEMINI.md` holding that section (provider must be
 *      issues-api if set)
 *   4. http://localhost:4000/graphql
 * Sources 2 and 3 are normalized (see normalizeConfiguredUrl); a value that
 * does not parse, is not http/https, or carries userinfo is skipped. A config
 * file URL whose host is not loopback is returned as `claude-md-untrusted`
 * (with `file` naming CLAUDE.md, AGENTS.md or GEMINI.md) and does NOT fall
 * through to the default: the client fails closed naming it. To use such a
 * server, set it as the CLI apiUrl or ISSUES_API_URL; both rank above the
 * config files.
 * `cwd` defaults to CLAUDE_PROJECT_DIR when set, else process.cwd().
 */
export function resolveApiUrl(opts: { cwd?: string; home?: string } = {}): ResolvedApiUrl {
  const envUrl = process.env.ISSUES_API_URL;
  if (envUrl !== undefined && envUrl.trim() !== "") {
    return { url: envUrl, source: "env" };
  }

  const home = opts.home ?? homedir();
  const cliUrl = readCliConfigApiUrl(home);
  const cliNormalized = cliUrl === undefined ? undefined : normalizeConfiguredUrl(cliUrl);
  if (cliNormalized) return { url: cliNormalized, source: "cli-config" };

  const projectDir = process.env.CLAUDE_PROJECT_DIR;
  const cwd = opts.cwd ?? (projectDir && projectDir.trim() !== "" ? projectDir : process.cwd());
  const md = readRepoConfigApiUrl(cwd);
  const mdNormalized = md === undefined ? undefined : normalizeConfiguredUrl(md.url);
  if (md && mdNormalized) {
    return {
      url: mdNormalized,
      source: isLoopbackUrl(mdNormalized) ? "claude-md" : "claude-md-untrusted",
      file: md.file,
    };
  }

  return { url: DEFAULT_API_URL, source: "default" };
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
