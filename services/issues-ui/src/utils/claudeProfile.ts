import { normalizeRepo } from "./normalizeRepo";
import type { Agent, AgentProfile } from "../types";

// `claude` as a whole token, optionally versioned: `repo-claude`,
// `claude-reviewer`, `Claude Opus`, `repo-claude4`.
const CLAUDE_TOKEN = /(^|[^a-z0-9])claude\d*([^a-z0-9]|$)/i;

function hasClaudeToken(text: string, repoBase: string): boolean {
  // Drop a leading repo name first (`<repo>-<agent>` keys), so
  // `claude-cadence-agy` doesn't count but `claude-cadence-claude` does.
  // Only a whole leading word is dropped: repo `cl` leaves key `claude` alone,
  // and text equal to the repo name is kept as is. Known gap: for a repo named
  // `claude`, a display name like `Claude Opus` loses its token.
  const lower = text.toLowerCase();
  const next = lower.charAt(repoBase.length);
  const strip = !!repoBase && lower.startsWith(repoBase) && next !== "" && !/[a-z0-9]/.test(next);
  return CLAUDE_TOKEN.test(strip ? lower.slice(repoBase.length) : lower);
}

/**
 * Whether a profile runs Claude Code. The hub does not expose a profile's
 * command, so this is a naming heuristic, not a guarantee: it looks for a
 * `claude` token in the key or display name, after removing the repo's own
 * name (`repoUrl`) so a repo called `claude-…` doesn't match everything.
 * Slash commands such as `/cadence:lead-watch` only work in Claude profiles;
 * agy, gemini and codex profiles would fail to start them (#832).
 */
export function isClaudeProfile(
  key: string,
  profile: Pick<AgentProfile, "type" | "name">,
  repoUrl?: string,
): boolean {
  if (profile.type === "shell") return false;
  const base = repoUrl ? repoBaseName(repoUrl) : "";
  return hasClaudeToken(key, base) || (!!profile.name && hasClaudeToken(profile.name, base));
}

/** Last path segment of a repo URL, lowercased, e.g. `repandmate` for `github.com/owner/repandmate.git`. */
export function repoBaseName(repoUrl: string): string {
  const normalized = normalizeRepo(repoUrl);
  return normalized.slice(normalized.lastIndexOf("/") + 1).replace(/^.*:/, "");
}

/**
 * The Claude profile to launch on `agent` for `repoUrl`, or undefined if it
 * has none bound to the repo. Prefers `<repo>-claude`, then any other Claude
 * profile for the repo, by key. Generic profiles with no repo are skipped:
 * a watcher must run in the project's repo.
 */
export function pickClaudeProfileKey(agent: Agent, repoUrl: string): string | undefined {
  const target = normalizeRepo(repoUrl);
  const preferred = `${repoBaseName(repoUrl)}-claude`;
  const keys = Object.entries(agent.profiles)
    .filter(([key, p]) => !!p.repo && normalizeRepo(p.repo) === target && isClaudeProfile(key, p, repoUrl))
    .map(([key]) => key)
    .sort();
  return keys.find((k) => k.toLowerCase() === preferred) ?? keys[0];
}
