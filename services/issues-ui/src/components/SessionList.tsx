import type { Agent, ActiveSessionInfo, SessionState } from "../types";
import type { AgentSession } from "../hooks/useAllSessions";
import { useSessionsContext } from "../hooks/SessionsContext";
import { deleteSession, sendSessionInput } from "../api/agentHubClient";
import { validateAgentProfile, validateSessionId } from "../utils/validateSession";
import { StopCircle, CornerDownLeft } from "lucide-react";
import styles from "../styles/agents.module.css";
import { stripProjectPrefix } from "../utils/sessionName";
import { SessionOutputTooltip } from "./SessionOutputTooltip";

interface SessionListProps {
  agents: Agent[];
  sessions: AgentSession[];
  openKeys: Set<string>;
  minimizedKeys: Set<string>;
  onSessionClick: (session: AgentSession) => void;
  onKill?: (key: string) => void;
  isCollapsed: boolean;
  onToggle: () => void;
  /** Extra sidebar content (e.g. the watcher launcher), rendered under the header. */
  children?: React.ReactNode;
}

function sessionKey(s: AgentSession): string {
  return `${s.agentName}:${s.session.id}`;
}

// Set to true to show session state and source for debugging
const DEBUG_SESSION_STATE = false;

// Shown on sessions agentd flags with stale_network (#835).
const STALE_NETWORK_TOOLTIP =
  "Created before the last agentd restart: on macOS this session has lost Local Network access for node (EHOSTUNREACH). Recreate it.";


export function SessionList({ agents, sessions, openKeys, minimizedKeys, onSessionClick, onKill, isCollapsed, onToggle, children }: SessionListProps) {
  const { optimisticSetDestroying, optimisticResetState } = useSessionsContext();

  const handleKill = async (e: React.MouseEvent, agentName: string, sessionId: string, originalState: string) => {
    e.stopPropagation();
    optimisticSetDestroying(sessionId);
    try {
      await deleteSession(agentName, sessionId);
      onKill?.(`${agentName}:${sessionId}`);
    } catch (err) {
      optimisticResetState(sessionId, originalState);
    }
  };

  const handleSendInput = async (e: React.MouseEvent, agentName: string, sessionId: string, text: string) => {
    e.stopPropagation();
    if (!validateAgentProfile(agentName) || !validateSessionId(sessionId)) return;
    try {
      await sendSessionInput(agentName, sessionId, text);
    } catch (err) {
      console.error("Failed to send input to session:", err);
    }
  };

  // Group sessions by agent
  const sessionsByAgent = new Map<string, AgentSession[]>();
  for (const s of sessions) {
    const list = sessionsByAgent.get(s.agentName) || [];
    list.push(s);
    sessionsByAgent.set(s.agentName, list);
  }

  return (
    <div className={styles.sidebarWrapper} data-testid="session-list">
      <div className={`${styles.sessionSidebar}${isCollapsed ? ` ${styles.collapsed}` : ""}`}>
        <div
          inert={isCollapsed || undefined}
          aria-hidden={isCollapsed}
          className={`${styles.sidebarContent}${isCollapsed ? ` ${styles.sidebarContentHidden}` : ""}`}
        >
          {children}
          <div className={styles.sidebarHeaderContainer}>
            <h3 className={styles.sidebarTitle}>Agents</h3>
          </div>
          {agents.length === 0 && (
            <p className={styles.sidebarEmpty}>No agents registered.</p>
          )}
          {[...agents].sort((a, b) => a.name.toLowerCase().localeCompare(b.name.toLowerCase())).map((agent) => {
            const agentSessions = (sessionsByAgent.get(agent.name) || []).slice().sort((a, b) => a.session.createdAt.localeCompare(b.session.createdAt));
            return (
              <div key={agent.name} className={styles.sidebarAgent} data-testid="sidebar-agent">
                <div className={styles.sidebarAgentHeader}>
                  <span
                    className={
                      agent.status === "online"
                        ? styles.statusDotOnline
                        : styles.statusDotOffline
                    }
                    data-testid={`status-${agent.status}`}
                  />
                  <span className={styles.sidebarAgentName}>{agent.name}</span>
                </div>
                {agentSessions.length === 0 && (
                  <p className={styles.sidebarNoSessions}>No sessions</p>
                )}
                {agentSessions.map((as) => {
                  const key = sessionKey(as);
                  const isOpen = openKeys.has(key);
                  const isMinimized = minimizedKeys.has(key);
                  const isRunning = as.session.state === "running";
                  const isDestroying = as.session.state === "destroying";
                  const isCreating = as.session.state === "creating";
                  const isActive = isRunning || isCreating || isDestroying;
                  const sessionInfo: ActiveSessionInfo | null =
                    isActive && as.session.id && as.agentName
                      ? {
                          name: as.session.name,
                          state: as.session.state as SessionState,
                          sessionId: as.session.id,
                          agentName: as.agentName,
                          repoUrl: as.session.repoUrl,
                        }
                      : null;
                  const sessionContent = (
                    <>
                      <span className={styles.sessionDot}>
                        {as.session.waitingForInput ? "◉" : isMinimized ? "▼" : isCreating ? "◌" : isRunning || isDestroying ? "●" : "○"}
                      </span>
                      <span className={styles.sessionName}>
                        {stripProjectPrefix(as.session.name)}
                        {DEBUG_SESSION_STATE && ` [${as.session.state}][${as.stateSource ?? "?"}]`}
                      </span>
                      {as.session.staleNetwork && (
                        <span
                          className={styles.staleNetworkBadge}
                          title={STALE_NETWORK_TOOLTIP}
                          data-testid="stale-network-badge"
                        >
                          lost LAN
                        </span>
                      )}
                    </>
                  );
                  // Compute a single, mutually exclusive display state.
                  // Priority: closing > open (panel visible) > waiting > creating > stopped > closed
                  const displayState =
                    isDestroying ? "closing" :
                    isOpen ? "open" :
                    as.session.waitingForInput ? "waiting" :
                    isCreating ? "creating" :
                    !isRunning ? "stopped" :
                    "closed";
                  const statusClass =
                    displayState === "closing" ? styles.sidebarSessionDestroying :
                    displayState === "open" ? styles.sidebarSessionOpen :
                    displayState === "waiting" ? styles.sidebarSessionWaiting :
                    displayState === "creating" ? styles.sidebarSessionCreating :
                    displayState === "stopped" ? styles.sidebarSessionStopped :
                    ""; // "closed" = running, panel not open, not waiting
                  return (
                    <div key={as.session.id} className={styles.sidebarSessionWrapper}>
                      <button
                        className={`${styles.sidebarSession} ${statusClass} ${isMinimized ? styles.sidebarSessionMinimized : ""}`}
                        onClick={() => !isDestroying && onSessionClick(as)}
                        onKeyDown={(e) => {
                          if (e.key === "Escape" && (isOpen || isMinimized)) onSessionClick(as);
                        }}
                        disabled={isDestroying}
                        data-testid="sidebar-session"
                        data-session-id={as.session.id}
                        data-status={displayState}
                        title={`${as.session.name} (${as.session.state})`}
                      >
                        {sessionInfo ? (
                          <SessionOutputTooltip session={sessionInfo}>
                            {sessionContent}
                          </SessionOutputTooltip>
                        ) : (
                          sessionContent
                        )}
                      </button>
                      {isActive && as.session.id && as.session.state !== "destroying" && (
                        <div className={styles.sidebarSessionActions}>
                          <button
                            type="button"
                            className={styles.sidebarSessionInputButton}
                            onClick={(e) => { void handleSendInput(e, as.agentName, as.session.id!, "\r"); }}
                            aria-label="Send return"
                            title="Send return"
                            data-testid="sidebar-session-return"
                          >
                            <CornerDownLeft size={12} />
                          </button>
                          <button
                            type="button"
                            className={styles.sidebarSessionInputButton}
                            onClick={(e) => { void handleSendInput(e, as.agentName, as.session.id!, "\x1b"); }}
                            aria-label="Send escape"
                            title="Send escape"
                            data-testid="sidebar-session-esc"
                          >
                            ⎋
                          </button>
                          <button
                            type="button"
                            className={styles.sidebarSessionKillButton}
                            onClick={(e) => handleKill(e, as.agentName, as.session.id!, as.session.state)}
                            aria-label="Stop session"
                            title="Stop session"
                            data-testid="sidebar-session-kill"
                          >
                            <StopCircle size={14} />
                          </button>
                        </div>
                      )}
                    </div>
                  );
                })}
              </div>
            );
          })}
        </div>
      </div>
      <button
        className={styles.sidebarToggle}
        onClick={onToggle}
        aria-expanded={!isCollapsed}
        aria-label={isCollapsed ? "Expand sidebar" : "Collapse sidebar"}
        data-testid="sidebar-toggle"
      >
        {isCollapsed ? "▶" : "◀"}
      </button>
    </div>
  );
}

export { sessionKey };
