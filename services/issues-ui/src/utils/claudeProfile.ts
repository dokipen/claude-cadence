import { normalizeRepo } from "./normalizeRepo";
import type { Agent, AgentProfile } from "../types";

// `claude` as a whole token: `repo-claude`, `claude-reviewer`, `Claude Opus`.
const CLAUDE_TOKEN = /(^|[^a-z0-9])claude([^a-z0-9]|$)/i;

/**
 * Whether a profile runs Claude Code. The hub does not expose a profile's
 * command, so this goes by the `claude` token in its key or display name.
 * Slash commands such as `/cadence:lead-watch` only work in Claude profiles;
 * agy, gemini and codex profiles would fail to start them (#832).
 */
export function isClaudeProfile(key: string, profile: Pick<AgentProfile, "type" | "name">): boolean {
  if (profile.type === "shell") return false;
  return CLAUDE_TOKEN.test(key) || (!!profile.name && CLAUDE_TOKEN.test(profile.name));
}

/** Last path segment of a repo URL, e.g. `repandmate` for `github.com/owner/repandmate.git`. */
function repoBaseName(repoUrl: string): string {
  const normalized = normalizeRepo(repoUrl);
  return normalized.slice(normalized.lastIndexOf("/") + 1).replace(/^.*:/, "");
}

/**
 * The Claude profile to launch on `agent` for `repoUrl`, or undefined if it
 * has none bound to the repo. Prefers `<repo>-claude`, then any other Claude
 * profile for the repo, by key.
 */
export function pickClaudeProfileKey(agent: Agent, repoUrl: string): string | undefined {
  const target = normalizeRepo(repoUrl);
  const preferred = `${repoBaseName(repoUrl)}-claude`;
  const keys = Object.entries(agent.profiles)
    .filter(([key, p]) => !!p.repo && normalizeRepo(p.repo) === target && isClaudeProfile(key, p))
    .map(([key]) => key)
    .sort();
  return keys.find((k) => k.toLowerCase() === preferred) ?? keys[0];
}
