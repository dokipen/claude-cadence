import type { Agent, ActiveSessionInfo, SessionState } from "../types";
import type { AgentSession } from "../hooks/useAllSessions";
import { useSessionsContext } from "../hooks/SessionsContext";
import { deleteSession, sendSessionInput } from "../api/agentHubClient";
import { validateAgentProfile, validateSessionId } from "../utils/validateSession";
import { StopCircle, CornerDownLeft } from "lucide-react";
import styles from "../styles/agents.module.css";
import { parseSessionName, stripProjectPrefix } from "../utils/sessionName";
import { useTicketStates, ticketRefKey, type TicketRef } from "../hooks/useTicketStates";
import { SessionOutputTooltip } from "./SessionOutputTooltip";
import { TicketStateIcon } from "./TicketStateIcon";

interface SessionListProps {
  agents: Agent[];
  sessions: AgentSession[];
  openKeys: Set<string>;
  minimizedKeys: Set<string>;
  onSessionClick: (session: AgentSession) => void;
  onKill?: (key: string) => void;
  isCollapsed: boolean;
  onToggle: () => void;
  /** Selected project, used for the ticket of a session whose name has no project prefix. */
  projectId?: string;
  /** Extra sidebar content (e.g. the watcher launcher), rendered under the header. */
  children?: React.ReactNode;
}

function sessionKey(s: AgentSession): string {
  return `${s.agentName}:${s.session.id}`;
}

/** The ticket a session works on, from its name (as in the window title bar), or null. */
function sessionTicketRef(name: string, projectId?: string): TicketRef | null {
  const parsed = parseSessionName(name);
  const ticketProject = parsed.projectId ?? projectId;
  if (parsed.ticketNumber == null || !ticketProject) return null;
  return { projectId: ticketProject, number: parsed.ticketNumber };
}

// Set to true to show session state and source for debugging
const DEBUG_SESSION_STATE = false;


export function SessionList({ agents, sessions, openKeys, minimizedKeys, onSessionClick, onKill, isCollapsed, onToggle, projectId, children }: SessionListProps) {
  const { optimisticSetDestroying, optimisticResetState } = useSessionsContext();
  // One batched, polled lookup for every row's ticket, not one request per row.
  const ticketRefs: TicketRef[] = [];
  for (const s of sessions) {
    const ref = sessionTicketRef(s.session.name, projectId);
    if (ref) ticketRefs.push(ref);
  }
  const ticketStates = useTicketStates(ticketRefs);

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
                  <span className={styles.sidebarAgentName} title={agent.name}>{agent.name}</span>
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
                  const ticketRef = sessionTicketRef(as.session.name, projectId);
                  const ticketState = ticketRef ? ticketStates.get(ticketRefKey(ticketRef)) : undefined;
                  const sessionContent = (
                    <span className={styles.sessionRowContent}>
                      <span className={styles.sessionDot}>
                        {as.session.waitingForInput ? "◉" : isMinimized ? "▼" : isCreating ? "◌" : isRunning || isDestroying ? "●" : "○"}
                      </span>
                      {/* Before the name, so the name's ellipsis never hides it. */}
                      {ticketState ? <TicketStateIcon state={ticketState} /> : null}
                      <span className={styles.sessionName} data-testid="sidebar-session-name">
                        {stripProjectPrefix(as.session.name)}
                        {DEBUG_SESSION_STATE && ` [${as.session.state}][${as.stateSource ?? "?"}]`}
                      </span>
                    </span>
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
