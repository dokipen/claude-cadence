import type { Agent } from "../types";

/** A harness the session list has a logo for. */
export type KnownHarness = "claude" | "agy";

/** Display names, for the logo's accessible name and tooltip. */
export const HARNESS_LABELS: Record<KnownHarness, string> = {
  claude: "Claude Code",
  agy: "Antigravity",
};

/**
 * The watcher's name rule (`harness_of` in skills/ticket-watcher/watcher.py):
 * a profile named `agy` or ending in `-agy` runs agy, any other runs Claude.
 */
export function harnessFromProfileName(profile: string): KnownHarness {
  const p = profile.trim().toLowerCase();
  return p === "agy" || p.endsWith("-agy") ? "agy" : "claude";
}

/**
 * The harness a session's profile runs, or null when unknown (no logo).
 *
 * The hub's report comes first (agentd's `harness:` setting, else inferred
 * from the profile's command; ticket 869): `claude` and `agy` are known, any
 * other harness is unknown. When the hub reports none (an older agentd, or a
 * profile the agent no longer lists), the name rule decides, except for a
 * shell profile, which runs no harness.
 */
export function sessionHarness(agent: Agent | undefined, profileName: string): KnownHarness | null {
  if (!profileName) return null;
  const profile = agent?.profiles?.[profileName];
  const reported = profile?.harness?.trim().toLowerCase();
  if (reported) {
    return reported === "claude" || reported === "agy" ? reported : null;
  }
  if (profile?.type === "shell") return null;
  return harnessFromProfileName(profileName);
}
