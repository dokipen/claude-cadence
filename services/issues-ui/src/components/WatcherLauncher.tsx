import { useState, useRef, useCallback } from "react";
import { createSession } from "../api/agentHubClient";
import { pickClaudeProfileKey } from "../utils/claudeProfile";
import type { Agent, Session } from "../types";
import type { AgentSession } from "../hooks/useAllSessions";
import styles from "../styles/agents.module.css";

export type WatcherMode = "lead" | "refine";

export const WATCHER_MODES: readonly WatcherMode[] = ["lead", "refine"];

/**
 * Slash command each watcher session is started with. Both watchers work
 * every existing ticket by default (#833), so neither needs `--include all`.
 */
export const WATCHER_PROMPTS: Record<WatcherMode, string> = {
  lead: "/cadence:lead-watch",
  refine: "/cadence:refine-watch",
};

/** Session name for a project's watcher, e.g. `<projectId>-lead-watcher`. */
export function watcherSessionName(projectId: string, mode: WatcherMode): string {
  return `${projectId}-${mode}-watcher`;
}

/**
 * The profile to launch a watcher with on the given agent: its Claude profile
 * for the project's repo (watchers run Claude Code slash commands), or
 * undefined if it has none.
 */
export function watcherProfileKey(agent: Agent, repoUrl: string): string | undefined {
  return pickClaudeProfileKey(agent, repoUrl);
}

/** The live (creating/running) watcher session for the mode, if any. */
function findRunningWatcher(
  sessions: AgentSession[],
  projectId: string,
  mode: WatcherMode,
): AgentSession | undefined {
  const name = watcherSessionName(projectId, mode);
  return sessions.find(
    (s) => s.session.name === name && (s.session.state === "creating" || s.session.state === "running"),
  );
}

interface WatcherLauncherProps {
  agents: Agent[];
  /** Unfiltered sessions: a watcher may run on any host. */
  sessions: AgentSession[];
  projectId?: string;
  repoUrl?: string;
  onLaunched: (session: Session, agentName: string) => void;
}

/**
 * Per-project state (selected host, error) is not reset on project change:
 * the parent remounts this component with `key` set to the project id.
 */
export function WatcherLauncher({ agents, sessions, projectId, repoUrl, onLaunched }: WatcherLauncherProps) {
  // The user's explicit pick; empty or stale falls back to the first online host.
  const [hostChoice, setHostChoice] = useState("");
  const [launching, setLaunching] = useState<WatcherMode | null>(null);
  const [error, setError] = useState<string | null>(null);
  // Synchronous in-flight guard: `launching` state only updates on re-render,
  // so two quick clicks could otherwise both start a launch.
  const inFlightRef = useRef(false);

  const onlineAgents = agents.filter((a) => a.status === "online");
  // The picked host while it is online (ticket 867). Otherwise the first online
  // host with a Claude profile for the repo, else the first online host.
  const selectedAgent =
    onlineAgents.find((a) => a.name === hostChoice) ??
    (repoUrl ? onlineAgents.find((a) => watcherProfileKey(a, repoUrl)) : undefined) ??
    onlineAgents[0];
  const profileKey = selectedAgent && repoUrl ? watcherProfileKey(selectedAgent, repoUrl) : undefined;

  const handleLaunch = useCallback(
    async (mode: WatcherMode) => {
      if (!projectId || !selectedAgent || !profileKey || inFlightRef.current) return;
      inFlightRef.current = true;
      const host = selectedAgent.name;
      setLaunching(mode);
      setError(null);
      try {
        const session = await createSession(host, profileKey, watcherSessionName(projectId, mode), [
          WATCHER_PROMPTS[mode],
        ]);
        onLaunched(session, host);
      } catch (err) {
        setError(err instanceof Error ? err.message : "Failed to launch watcher");
      } finally {
        inFlightRef.current = false;
        setLaunching(null);
      }
    },
    [projectId, selectedAgent, profileKey, onLaunched],
  );

  if (!projectId || !repoUrl) return null;

  return (
    <div className={styles.watcherSection} data-testid="watcher-launcher">
      <h3 className={styles.sidebarTitle}>Watchers</h3>
      <div className={styles.watcherBody}>
        <label className={styles.profileLabel} htmlFor="watcher-host-select">
          Host
        </label>
        <select
          id="watcher-host-select"
          className={`${styles.select} ${styles.watcherSelect}`}
          value={selectedAgent?.name ?? ""}
          onChange={(e) => setHostChoice(e.target.value)}
          disabled={onlineAgents.length === 0}
          autoComplete="off"
          data-testid="watcher-host-select"
        >
          {onlineAgents.length === 0 && (
            <option value="" disabled>
              no hosts online
            </option>
          )}
          {onlineAgents.map((a) => (
            <option key={a.name} value={a.name}>
              {a.name}
            </option>
          ))}
        </select>
        {selectedAgent && !profileKey && (
          <p className={styles.watcherHint} data-testid="watcher-profile-hint">
            No Claude profile for this project on {selectedAgent.name}
          </p>
        )}
        {profileKey && (
          <p className={styles.watcherHint} data-testid="watcher-profile">
            Profile: <code>{profileKey}</code>
          </p>
        )}
        {WATCHER_MODES.map((mode) => {
          const running = findRunningWatcher(sessions, projectId, mode);
          const isLaunching = launching === mode;
          const label = running
            ? `${mode}-watch running on ${running.agentName}`
            : isLaunching
              ? "Launching…"
              : `Launch ${mode}-watch`;
          return (
            <button
              key={mode}
              type="button"
              className={`${styles.launchButton} ${styles.watcherButton}`}
              disabled={!profileKey || !!running || launching !== null}
              onClick={() => void handleLaunch(mode)}
              data-testid={`launch-${mode}-watch`}
              // Only the running label is long enough to be cut off.
              title={running ? label : undefined}
            >
              {label}
            </button>
          );
        })}
        <div aria-live="polite">
          {error && (
            <p className={styles.launcherError} data-testid="watcher-error" role="alert">
              {error}
            </p>
          )}
        </div>
      </div>
    </div>
  );
}
