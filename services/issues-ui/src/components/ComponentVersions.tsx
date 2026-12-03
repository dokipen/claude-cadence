import { useHubVersion } from "../hooks/useHubVersion";
import { compareToUi, isBehindUi, shortVersion, uiBuild, type VersionComparison } from "../utils/buildVersion";
import type { Agent } from "../types";
import styles from "../styles/component-versions.module.css";

interface ComponentVersionsProps {
  agents: Agent[];
  /**
   * "full" always shows the UI and agent-hub versions; "warnings" renders only
   * when a component is too old or behind the UI build.
   */
  mode?: "full" | "warnings";
}

/** How a component that is behind the UI build is described in a warning. */
function behindPhrase(c: VersionComparison): string {
  return c === "older" ? "is older than" : "differs from";
}

/**
 * Shows deployed component versions and flags any that are behind the UI build.
 * A component newer than the UI build is not flagged (#809): the UI redeploys
 * only when its own files change, so a newer hub or agentd is normal.
 */
export function ComponentVersions({ agents, mode = "full" }: ComponentVersionsProps) {
  const hub = useHubVersion();
  const ui = uiBuild();
  const uiShort = shortVersion(ui.sha);

  const hubComparison = hub.status === "ok" ? compareToUi(hub.version, hub.commitTime, ui) : "unknown";
  const hubBehind = isBehindUi(hubComparison);
  const behindAgents = agents
    .map((a) => ({ agent: a, comparison: compareToUi(a.version, a.commitTime, ui) }))
    .filter(({ comparison }) => isBehindUi(comparison));

  const warnings: string[] = [];
  if (hub.status === "too-old") {
    warnings.push("agent-hub is too old to report its version — redeploy agent-hub.");
  } else if (hub.status === "ok" && hubBehind) {
    warnings.push(`agent-hub ${shortVersion(hub.version)} ${behindPhrase(hubComparison)} the UI build ${uiShort} — redeploy agent-hub if UI features fail.`);
  }
  for (const c of ["older", "differs"] as const) {
    const group = behindAgents.filter(({ comparison }) => comparison === c);
    if (group.length === 0) continue;
    const names = group.map(({ agent }) => `${agent.name} (${shortVersion(agent.version)})`).join(", ");
    warnings.push(`agentd build ${behindPhrase(c)} the UI build ${uiShort}: ${names} — redeploy agentd if UI features fail.`);
  }

  if (mode === "warnings" && warnings.length === 0) return null;

  let hubLabel: string;
  switch (hub.status) {
    case "loading":
      hubLabel = "…";
      break;
    case "ok":
      hubLabel = shortVersion(hub.version);
      break;
    case "too-old":
      hubLabel = "too old";
      break;
    default:
      hubLabel = "unavailable";
  }

  return (
    <div className={styles.versions} data-testid="component-versions">
      {mode === "full" && (
        <p className={styles.line}>
          <span>
            UI <code data-testid="version-ui">{uiShort}</code>
          </span>
          <span>
            agent-hub{" "}
            <code data-testid="version-hub" className={hubBehind || hub.status === "too-old" ? styles.stale : undefined}>
              {hubLabel}
            </code>
          </span>
        </p>
      )}
      {warnings.length > 0 && (
        <ul className={styles.warnings} role="status" data-testid="version-warnings">
          {warnings.map((w, i) => (
            <li key={i}>{w}</li>
          ))}
        </ul>
      )}
    </div>
  );
}
