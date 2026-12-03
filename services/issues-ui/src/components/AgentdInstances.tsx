import { useState } from "react";
import { useAgents } from "../hooks/useAgents";
import { useAgentConfig } from "../hooks/useAgentConfig";
import type { AgentConfigReport } from "../api/agentHubClient";
import type { AgentSession } from "../hooks/useAllSessions";
import type { Agent } from "../types";
import { ComponentVersions } from "./ComponentVersions";
import { compareToUi, isBehindUi, shortVersion } from "../utils/buildVersion";
import styles from "../styles/agentd-instances.module.css";

interface AgentdInstancesProps {
  sessions: AgentSession[] | null | undefined;
}

const REDACTED = "[REDACTED]";
const NOT_ALIVE_STATES = new Set(["stopped", "error"]);

export function formatLastSeen(iso: string): string {
  if (!iso) return "never";
  const t = new Date(iso).getTime();
  if (Number.isNaN(t)) return iso;
  const seconds = Math.max(0, Math.floor((Date.now() - t) / 1000));
  if (seconds < 60) return `${seconds}s ago`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `${minutes}m ago`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return `${hours}h ago`;
  return `${Math.floor(hours / 24)}d ago`;
}

function hostLabel(a: Agent): string {
  const platform = [a.os, a.arch].filter(Boolean).join("/");
  return [a.hostname, platform].filter(Boolean).join(" · ") || "—";
}

/** An agentd's version, marked when it is behind the UI build (a newer one is not, #809). */
function AgentdVersion({ version, commitTime }: { version: string; commitTime: string }) {
  const comparison = compareToUi(version, commitTime);
  if (!isBehindUi(comparison)) return <>{shortVersion(version)}</>;
  const relation = comparison === "older" ? "Older than" : "Differs from";
  return (
    <span className={styles.stale} title={`${relation} the UI build — redeploy agentd if UI features fail`}>
      {shortVersion(version)} ⚠
    </span>
  );
}

/** Render text in a <pre>, highlighting every occurrence of `marker` as redacted. */
function RedactedText({ text, marker, testId }: { text: string; marker: string; testId: string }) {
  const parts = text.split(marker);
  return (
    <pre className={styles.configText} data-testid={testId}>
      {parts.map((part, i) => (
        <span key={i}>
          {part}
          {i < parts.length - 1 && <span className={styles.redacted}>{REDACTED}</span>}
        </span>
      ))}
    </pre>
  );
}

/**
 * Render the config: the YAML as reported by the hub when available, otherwise
 * (older hubs) pretty-printed JSON of the parsed config.
 */
function ConfigView({ report }: { report: AgentConfigReport }) {
  if (report.configYaml != null) {
    return (
      <>
        {report.configSource === "parsed" && (
          <p className={styles.notice} data-testid="agentd-config-parsed-notice">
            agentd did not report its config file (an older agentd, or the file is unreadable, too large or invalid) —
            showing the parsed config, which includes defaults and has no comments.
          </p>
        )}
        <RedactedText text={report.configYaml} marker={REDACTED} testId="agentd-config-yaml" />
      </>
    );
  }
  return (
    <RedactedText
      text={JSON.stringify(report.config, null, 2)}
      marker={JSON.stringify(REDACTED)}
      testId="agentd-config-json"
    />
  );
}

function ConfigPane({ name }: { name: string }) {
  const { report, loading, error, notFound, hubTooOld, refresh } = useAgentConfig(name);

  if (loading) return <p data-testid="agentd-config-loading">Loading config…</p>;
  if (hubTooOld) {
    return (
      <p className={styles.notice} data-testid="agentd-config-hub-too-old">
        agent-hub is too old for the config viewer — redeploy agent-hub.
      </p>
    );
  }
  if (notFound) {
    return <p className={styles.notice} data-testid="agentd-config-offline">Agent is offline and no config is available.</p>;
  }
  if (error || !report) {
    return <p className={styles.error} data-testid="agentd-config-error">{error ?? "Failed to load config"}</p>;
  }
  return (
    <div data-testid="agentd-config-pane">
      <h2 className={styles.paneTitle}>{report.name}</h2>
      {report.status === "offline" && (
        <p className={styles.notice} data-testid="agentd-offline-notice">
          This agent is offline. Showing last-known config.
        </p>
      )}
      <p className={styles.notice} data-testid="agentd-config-asof">
        Config as of last registration
        {" "}
        <button type="button" className={styles.refreshButton} onClick={refresh} data-testid="agentd-config-refresh">Refresh</button>
      </p>
      <p className={styles.path}>
        Config path: <code data-testid="agentd-config-path">{report.path || "—"}</code>
      </p>
      {report.config === null && report.configYaml == null ? (
        <p className={styles.notice} data-testid="agentd-config-missing">
          agentd{report.version ? ` ${shortVersion(report.version)}` : ""} is too old to report its config — redeploy agentd.
        </p>
      ) : (
        <ConfigView report={report} />
      )}
    </div>
  );
}

export function AgentdInstances({ sessions }: AgentdInstancesProps) {
  const { agents, loading, error } = useAgents();
  const [selected, setSelected] = useState<string | null>(null);

  const liveCount = (name: string) =>
    (sessions ?? []).filter((s) => s.agentName === name && !NOT_ALIVE_STATES.has(s.session.state)).length;

  return (
    <div className={styles.page} data-testid="agentd-instances">
      <div className={styles.header}>
        <h1 className={styles.title}>Agentd instances</h1>
        {/* install.html is a static page outside the SPA, so a router Link cannot reach it. */}
        <a className={styles.installLink} href="/install.html" data-testid="agentd-install-link">
          Install agentd
        </a>
      </div>
      <ComponentVersions agents={agents} />
      {error && <p className={styles.error}>{error}</p>}
      {loading && agents.length === 0 ? (
        <p>Loading agents…</p>
      ) : agents.length === 0 ? (
        <p>No agentd instances registered.</p>
      ) : (
        <table className={styles.table}>
          <thead>
            <tr>
              <th>Name</th>
              <th>Status</th>
              <th>Version</th>
              <th>Host / OS</th>
              <th>Last seen</th>
              <th>Live sessions</th>
            </tr>
          </thead>
          <tbody>
            {agents.map((a) => (
              <tr key={a.name} className={a.name === selected ? styles.rowSelected : undefined} data-testid={`agentd-row-${a.name}`}>
                <td>
                  <button
                    type="button"
                    className={styles.nameButton}
                    aria-pressed={a.name === selected}
                    onClick={() => setSelected(a.name)}
                  >
                    {a.name}
                  </button>
                </td>
                <td data-testid={`agentd-status-${a.name}`}>{a.status}</td>
                <td data-testid={`agentd-version-${a.name}`}>
                  <AgentdVersion version={a.version} commitTime={a.commitTime} />
                </td>
                <td>{hostLabel(a)}</td>
                <td>{formatLastSeen(a.lastSeen)}</td>
                <td data-testid={`agentd-sessions-${a.name}`}>{liveCount(a.name)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {selected && (
        <section className={styles.pane} aria-label="Agentd config">
          <ConfigPane name={selected} />
        </section>
      )}
    </div>
  );
}
