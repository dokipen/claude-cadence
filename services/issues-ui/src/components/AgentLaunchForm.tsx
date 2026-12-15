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

export function AgentLaunchForm({ agents, onLaunched, repoUrl, projectId }: AgentLaunchFormProps) {
  // The user's explicit picks. An empty or stale pick falls back to the
  // defaults below, so the form never needs effects to follow the agent list.
  const [hostChoice, setHostChoice] = useState<string>("");
  const [profileChoice, setProfileChoice] = useState<string>("");
  const [name, setName] = useState<string>("");
  const [launching, setLaunching] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    setHostChoice("");
    setProfileChoice("");
  }, [repoUrl]);

  const onlineAgents = agents.filter((a) => a.status === "online");

  // The picked host while it is online, else the first online host.
  const selectedAgent =
    onlineAgents.find((a) => a.name === hostChoice) ?? onlineAgents[0];
  const selectedHost = selectedAgent?.name ?? "";
  const profileOptions = selectedAgent
    ? Object.entries(selectedAgent.profiles)
        .filter(([, profile]) =>
          !repoUrl || !profile.repo || normalizeRepo(profile.repo) === normalizeRepo(repoUrl)
        )
        .map(([key, profile]) => ({ key, label: profile.name || key }))
        .sort((a, b) => a.label.toLowerCase().localeCompare(b.label.toLowerCase()))
    : [];
  // The picked profile while the host offers it, else the host's first one.
  const selectedProfile =
    (profileOptions.find((p) => p.key === profileChoice) ?? profileOptions[0])?.key ?? "";

  const handleHostChange = useCallback(
    (e: React.ChangeEvent<HTMLSelectElement>) => {
      setHostChoice(e.target.value);
      // The new host's first profile.
      setProfileChoice("");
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
        setProfileChoice("");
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
            onChange={(e) => setProfileChoice(e.target.value)}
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
