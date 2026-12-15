import { useState, useCallback, useEffect } from "react";
import { createSession } from "../api/agentHubClient";
import { normalizeRepo } from "../hooks/useAgents";
import { normalizeSessionName } from "../utils/sessionName";
import type { Agent, Session } from "../types";
import styles from "../styles/agents.module.css";

interface AgentLaunchFormProps {
  agents: Agent[];
  onLaunched: (session: Session, agentName: string) => void;
  repoUrl?: string;
  projectId?: string;
}

interface ProfileOption {
  key: string;
  label: string;
  /** Scoped to the project's repo (not a repo-less, generic profile). */
  matchesRepo: boolean;
}

/** The agent's profiles usable for repoUrl, sorted by label. */
function profileOptionsFor(agent: Agent, repoUrl: string | undefined): ProfileOption[] {
  return Object.entries(agent.profiles)
    .filter(([, profile]) =>
      !repoUrl || !profile.repo || normalizeRepo(profile.repo) === normalizeRepo(repoUrl)
    )
    .map(([key, profile]) => ({
      key,
      label: profile.name || key,
      matchesRepo: !!repoUrl && !!profile.repo,
    }))
    .sort((a, b) => a.label.toLowerCase().localeCompare(b.label.toLowerCase()));
}

/**
 * The default profile: the first one scoped to the project's repo, so a
 * repo-less generic profile is not preselected ahead of it, else the first.
 */
function defaultProfile(options: ProfileOption[]): ProfileOption | undefined {
  return options.find((p) => p.matchesRepo) ?? options[0];
}

export function AgentLaunchForm({ agents, onLaunched, repoUrl, projectId }: AgentLaunchFormProps) {
  // The user's explicit picks. An empty or stale pick falls back to the
  // defaults below, so the form never needs effects to follow the agent list.
  const [hostChoice, setHostChoice] = useState<string>("");
  // A profile pick only counts on the host it was made on, so it never
  // carries over when the selection falls back to another host.
  const [profileChoice, setProfileChoice] = useState<{ host: string; key: string } | null>(null);
  const [name, setName] = useState<string>("");
  const [launching, setLaunching] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    setHostChoice("");
    setProfileChoice(null);
  }, [repoUrl]);

  const onlineAgents = agents.filter((a) => a.status === "online");

  // The picked host while it is online. Otherwise the first online host with
  // a usable profile, else the first online host. A pick whose host goes
  // offline is kept, so it comes back if the host does (e.g. a list blip).
  const selectedAgent =
    onlineAgents.find((a) => a.name === hostChoice) ??
    onlineAgents.find((a) => profileOptionsFor(a, repoUrl).length > 0) ??
    onlineAgents[0];
  const selectedHost = selectedAgent?.name ?? "";
  const profileOptions = selectedAgent ? profileOptionsFor(selectedAgent, repoUrl) : [];
  // The picked profile while this host offers it, else the host's default.
  const pickedProfile =
    profileChoice?.host === selectedHost
      ? profileOptions.find((p) => p.key === profileChoice.key)
      : undefined;
  const selectedProfile = (pickedProfile ?? defaultProfile(profileOptions))?.key ?? "";

  const handleHostChange = useCallback(
    (e: React.ChangeEvent<HTMLSelectElement>) => {
      setHostChoice(e.target.value);
      // The new host's default profile.
      setProfileChoice(null);
    },
    [],
  );

  const handleSubmit = useCallback(
    async (e: React.FormEvent) => {
      e.preventDefault();

      if (!selectedHost || !selectedProfile) {
        setError("Host and profile are required.");
        return;
      }

      const normalized = normalizeSessionName(name);
      if (!normalized) {
        setError("Session name cannot be empty.");
        return;
      }

      setLaunching(true);
      setError(null);

      try {
        const session = await createSession(selectedHost, selectedProfile, projectId ? `${projectId}-${normalized}` : normalized);
        onLaunched(session, selectedHost);
        // Back to the defaults: first online host and its first profile.
        setHostChoice("");
        setProfileChoice(null);
        setName("");
      } catch (err) {
        setError(
          err instanceof Error ? err.message : "Failed to launch session",
        );
      } finally {
        setLaunching(false);
      }
    },
    [selectedHost, selectedProfile, name, onLaunched, projectId],
  );

  return (
    <form
      className={styles.launchForm}
      onSubmit={handleSubmit}
      data-testid="agent-launch-form"
    >
      <div className={styles.launchFormFields}>
        <div className={styles.profileSelect}>
          <label className={styles.profileLabel} htmlFor="launch-host-select">
            Host
          </label>
          <select
            id="launch-host-select"
            className={styles.select}
            value={selectedHost}
            onChange={handleHostChange}
            autoComplete="off"
            disabled={onlineAgents.length === 0}
            data-testid="host-select"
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
        </div>

        <div className={styles.profileSelect}>
          <label
            className={styles.profileLabel}
            htmlFor="launch-profile-select"
          >
            Profile
          </label>
          <select
            id="launch-profile-select"
            className={styles.select}
            value={selectedProfile}
            onChange={(e) => setProfileChoice({ host: selectedHost, key: e.target.value })}
            disabled={profileOptions.length === 0}
            autoComplete="off"
            data-testid="profile-select"
          >
            {profileOptions.length === 0 && (
              <option value="" disabled>
                no profiles
              </option>
            )}
            {profileOptions.map(({ key, label }) => (
              <option key={key} value={key}>
                {label}
              </option>
            ))}
          </select>
        </div>

        <div className={styles.profileSelect}>
          <label className={styles.profileLabel} htmlFor="launch-name-input">
            Name
          </label>
          <input
            id="launch-name-input"
            type="text"
            className={styles.nameInput}
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder="Session name"
            maxLength={100}
            autoComplete="off"
            data-testid="name-input"
          />
        </div>
      </div>

      {error && <div className={styles.launcherError}>{error}</div>}

      <button
        type="submit"
        className={styles.launchButton}
        disabled={launching || !selectedHost || !selectedProfile}
        data-testid="launch-submit"
      >
        {launching ? "Launching…" : "Launch Session"}
      </button>
    </form>
  );
}
