import { useHubVersion } from "../hooks/useHubVersion";
import { compareToUi, shortVersion, uiBuildSha } from "../utils/buildVersion";
import type { Agent } from "../types";
import styles from "../styles/component-versions.module.css";

interface ComponentVersionsProps {
  agents: Agent[];
  /**
   * "full" always shows the UI and agent-hub versions; "warnings" renders only
   * when a component is too old or differs from the UI build.
   */
  mode?: "full" | "warnings";
}

/** Shows deployed component versions and flags any that differ from the UI build. */
export function ComponentVersions({ agents, mode = "full" }: ComponentVersionsProps) {
  const hub = useHubVersion();
  const uiSha = uiBuildSha();

  const hubDiffers = hub.status === "ok" && compareToUi(hub.version, uiSha) === "differs";
  const staleAgents = agents.filter((a) => compareToUi(a.version, uiSha) === "differs");

  const warnings: string[] = [];
  if (hub.status === "too-old") {
    warnings.push("agent-hub is too old to report its version — redeploy agent-hub.");
  } else if (hubDiffers) {
    warnings.push(`agent-hub ${shortVersion(hub.version)} differs from the UI build ${shortVersion(uiSha)} — redeploy agent-hub if UI features fail.`);
  }
  if (staleAgents.length > 0) {
    const names = staleAgents.map((a) => `${a.name} (${shortVersion(a.version)})`).join(", ");
    warnings.push(`agentd build differs from the UI build ${shortVersion(uiSha)}: ${names} — redeploy agentd if UI features fail.`);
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
            UI <code data-testid="version-ui">{shortVersion(uiSha)}</code>
          </span>
          <span>
            agent-hub{" "}
            <code data-testid="version-hub" className={hubDiffers || hub.status === "too-old" ? styles.stale : undefined}>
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
