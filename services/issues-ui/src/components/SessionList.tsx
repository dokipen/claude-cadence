import { useEffect, useRef, useState } from "react";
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
import { sessionHarness, HARNESS_LABELS, type KnownHarness } from "../utils/sessionHarness";
import claudeLogo from "../assets/harness/claude.svg";
import antigravityLogo from "../assets/harness/antigravity.svg";
import { SIDEBAR_DEFAULT_WIDTH, SIDEBAR_MIN_WIDTH, sidebarMaxWidth, clampSidebarWidth } from "./sidebarWidth";

/** Keyboard step for the resize handle, in px (Shift for the large step). */
const RESIZE_STEP = 10;
const RESIZE_STEP_LARGE = 50;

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
  /** Width of the expanded sidebar in px. Omitted (e.g. mobile) → the CSS width applies. */
  width?: number;
  /** Called with the requested width while resizing (at most once per animation frame); the parent clamps and shows it. Omitted → no resize handle. */
  onResize?: (width: number) => void;
  /** Called with the final width when a resize ends (drag end, or each keyboard step); the parent saves it. */
  onResizeEnd?: (width: number) => void;
  /** Restores the default width (double-click on the resize handle). */
  onResetWidth?: () => void;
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

const HARNESS_LOGOS: Record<KnownHarness, string> = {
  claude: claudeLogo,
  agy: antigravityLogo,
};

/** The harness logo after the Stop button: an image, not a control. */
function HarnessLogo({ harness, profile }: { harness: KnownHarness; profile: string }) {
  const label = HARNESS_LABELS[harness];
  return (
    <img
      className={styles.sidebarSessionHarness}
      src={HARNESS_LOGOS[harness]}
      alt={label}
      title={`${label} · profile ${profile}`}
      width={14}
      height={14}
      draggable={false}
      data-testid="sidebar-session-harness"
      data-harness={harness}
    />
  );
}

// Set to true to show session state and source for debugging
const DEBUG_SESSION_STATE = false;


export function SessionList({ agents, sessions, openKeys, minimizedKeys, onSessionClick, onKill, isCollapsed, onToggle, projectId, children, width, onResize, onResizeEnd, onResetWidth }: SessionListProps) {
  const { optimisticSetDestroying, optimisticResetState } = useSessionsContext();
  const [resizing, setResizing] = useState(false);
  // lastWidth: the latest width of this drag (applied or pending), committed at the end.
  const dragRef = useRef<{ pointerId: number; startX: number; startWidth: number; lastWidth: number | null } | null>(null);
  // Width waiting for the next animation frame, so a drag updates the parent at most once per frame.
  const pendingWidthRef = useRef<number | null>(null);
  const rafRef = useRef<number | null>(null);
  const showResizeHandle = !!onResize && !isCollapsed;
  const currentWidth = width ?? SIDEBAR_DEFAULT_WIDTH;

  // Latest callbacks for the effects below, which must not re-run on every render.
  const onResizeRef = useRef(onResize);
  const onResizeEndRef = useRef(onResizeEnd);
  useEffect(() => {
    onResizeRef.current = onResize;
    onResizeEndRef.current = onResizeEnd;
  });

  const cancelFrame = () => {
    if (rafRef.current != null) {
      cancelAnimationFrame(rafRef.current);
      rafRef.current = null;
    }
  };

  /** Cancels any scheduled frame and applies the pending width now. */
  const flushPendingWidth = () => {
    cancelFrame();
    const pending = pendingWidthRef.current;
    pendingWidthRef.current = null;
    if (pending != null) onResizeRef.current?.(pending);
  };

  // The handle unmounts mid-drag (collapse, or switch to mobile): finish the drag
  // so `.resizing` does not stick, and save the width reached so far.
  useEffect(() => {
    if (showResizeHandle) return;
    const drag = dragRef.current;
    flushPendingWidth();
    dragRef.current = null;
    setResizing(false);
    if (drag?.lastWidth != null) onResizeEndRef.current?.(drag.lastWidth);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- flushPendingWidth only reads refs
  }, [showResizeHandle]);

  // Unmount: no frame callback afterwards, and a drag in progress saves the width it reached.
  useEffect(() => () => {
    cancelFrame();
    pendingWidthRef.current = null;
    const drag = dragRef.current;
    dragRef.current = null;
    if (drag?.lastWidth != null) onResizeEndRef.current?.(drag.lastWidth);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- cancelFrame only reads refs
  }, []);

  const handleResizePointerDown = (e: React.PointerEvent<HTMLDivElement>) => {
    if (!onResize || e.button !== 0) return;
    e.preventDefault(); // no text selection while dragging
    dragRef.current = { pointerId: e.pointerId, startX: e.clientX, startWidth: currentWidth, lastWidth: null };
    try {
      e.currentTarget.setPointerCapture?.(e.pointerId);
    } catch {
      // capture is best effort
    }
    setResizing(true);
  };

  const handleResizePointerMove = (e: React.PointerEvent<HTMLDivElement>) => {
    const drag = dragRef.current;
    if (!drag || !onResize || e.pointerId !== drag.pointerId) return;
    const next = clampSidebarWidth(drag.startWidth + (e.clientX - drag.startX));
    drag.lastWidth = next;
    pendingWidthRef.current = next;
    if (rafRef.current == null) {
      rafRef.current = requestAnimationFrame(() => {
        rafRef.current = null;
        flushPendingWidth();
      });
    }
  };

  const endResize = (e: React.PointerEvent<HTMLDivElement>) => {
    const drag = dragRef.current;
    if (!drag || e.pointerId !== drag.pointerId) return;
    dragRef.current = null;
    flushPendingWidth();
    if (drag.lastWidth != null) onResizeEndRef.current?.(drag.lastWidth);
    try {
      if (e.currentTarget.hasPointerCapture?.(e.pointerId)) {
        e.currentTarget.releasePointerCapture(e.pointerId);
      }
    } catch {
      // ignore
    }
    setResizing(false);
  };

  const handleResizeKeyDown = (e: React.KeyboardEvent<HTMLDivElement>) => {
    // Leave modified keys (e.g. Alt+Left = browser back) to the browser.
    if (!onResize || e.altKey || e.ctrlKey || e.metaKey) return;
    const step = e.shiftKey ? RESIZE_STEP_LARGE : RESIZE_STEP;
    let next: number;
    switch (e.key) {
      case "ArrowLeft": next = currentWidth - step; break;
      case "ArrowRight": next = currentWidth + step; break;
      case "Home": next = SIDEBAR_MIN_WIDTH; break;
      case "End": next = sidebarMaxWidth(); break;
      default: return;
    }
    e.preventDefault();
    const clamped = clampSidebarWidth(next);
    // A keyboard step is a whole resize: saving it also shows it. Without a save
    // callback, just show it.
    (onResizeEnd ?? onResize)(clamped);
  };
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
      <div
        className={`${styles.sessionSidebar}${isCollapsed ? ` ${styles.collapsed}` : ""}${resizing ? ` ${styles.resizing}` : ""}`}
        style={width != null && !isCollapsed ? { width } : undefined}
      >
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
                  const harness = sessionHarness(agent, as.session.agentProfile);
                  const showControls = isActive && !!as.session.id && as.session.state !== "destroying";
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
                      {(showControls || harness) && (
                        <div className={styles.sidebarSessionActions}>
                          {showControls && (
                            <>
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
                            </>
                          )}
                          {/* Shown on active and inactive rows alike, always last, so the
                              logos line up at the row's right edge. With no logo, an empty
                              slot keeps the Stop buttons in line with the other rows'. */}
                          {harness ? (
                            <HarnessLogo harness={harness} profile={as.session.agentProfile} />
                          ) : (
                            <span className={styles.sidebarSessionHarness} aria-hidden="true" data-testid="sidebar-session-harness-slot" />
                          )}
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
      {showResizeHandle && (
        <div
          className={`${styles.sidebarResizeHandle}${resizing ? ` ${styles.sidebarResizeHandleActive}` : ""}`}
          role="separator"
          aria-orientation="vertical"
          aria-label="Resize agent list"
          aria-valuenow={currentWidth}
          aria-valuemin={SIDEBAR_MIN_WIDTH}
          aria-valuemax={sidebarMaxWidth()}
          tabIndex={0}
          title="Drag to resize, double-click to reset"
          data-testid="sidebar-resize-handle"
          onPointerDown={handleResizePointerDown}
          onPointerMove={handleResizePointerMove}
          onPointerUp={endResize}
          onPointerCancel={endResize}
          onLostPointerCapture={endResize}
          onKeyDown={handleResizeKeyDown}
          onDoubleClick={() => onResetWidth?.()}
        />
      )}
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
