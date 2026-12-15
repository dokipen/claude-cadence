import { useState, useCallback, useEffect, useRef } from "react";
import type { Project } from "../types";
import { useSearchParams } from "react-router";
import { useAgents, normalizeRepo } from "../hooks/useAgents";
import { SessionList, sessionKey } from "./SessionList";
import { TilingLayout, MIN_COLUMNS, MAX_COLUMNS } from "./TilingLayout";
import { AgentLaunchForm } from "./AgentLaunchForm";
import { WatcherLauncher } from "./WatcherLauncher";
import { ComponentVersions } from "./ComponentVersions";
import { MobileSessionView } from "./MobileSessionView";
import { useSessionsContext } from "../hooks/SessionsContext";
import { useIsMobile } from "../hooks/useIsMobile";
import {
  SIDEBAR_DEFAULT_WIDTH,
  SIDEBAR_WIDTH_STORAGE_KEY,
  clampSidebarWidth,
  readSidebarWidth,
  sidebarMaxWidth,
} from "./sidebarWidth";
import { deleteSession } from "../api/agentHubClient";
import type { TiledWindow } from "./TilingLayout";
import type { AgentSession } from "../hooks/useAllSessions";
import type { Session } from "../types";
import styles from "../styles/agents.module.css";

function storageKey(base: string, projectId?: string): string {
  return projectId ? `${base}:${projectId}` : base;
}

interface AgentManagerProps {
  sessions: AgentSession[];
  sessionsLoaded: boolean;
  selectedProject?: Project | null;
}

function columnsStorageKey(projectId?: string): string {
  return projectId ? `cadence_columns:${projectId}` : "cadence_columns";
}

function readColumns(projectId?: string): number {
  try {
    const n = parseInt(localStorage.getItem(columnsStorageKey(projectId)) ?? "", 10);
    if (Number.isFinite(n)) return Math.max(MIN_COLUMNS, Math.min(MAX_COLUMNS, n));
  } catch {
    // ignore storage errors
  }
  return MIN_COLUMNS;
}

export function AgentManager({ sessions, sessionsLoaded, selectedProject }: AgentManagerProps) {
  const filteredSessions = selectedProject?.repository
    ? sessions.filter(
        (s) => normalizeRepo(s.session.repoUrl) === normalizeRepo(selectedProject.repository)
      )
    : sessions;
  const { agents, loading: agentsLoading } = useAgents(selectedProject?.repository);
  const isMobile = useIsMobile();
  const [mobileView, setMobileView] = useState<"list" | "session">("list");
  // hasRestoredRef guards the persist effects from overwriting stored layout data
  // before the deferred restore has had a chance to run (sessions load asynchronously).
  const hasRestoredRef = useRef(false);
  // currentProjectIdRef: the project ID to use in persist effects.
  // Updated BEFORE state changes to avoid writing stale data to the wrong project key.
  const currentProjectIdRef = useRef<string | undefined>(undefined);
  // prevProjectIdRef: tracks the last project ID that was restored.
  // undefined = initial restore hasn't run yet.
  // null = last restore was done with no project selected.
  const prevProjectIdRef = useRef<string | null | undefined>(undefined);
  const [openWindows, setOpenWindows] = useState<TiledWindow[]>([]);
  // Ref kept in sync with openWindows state so callbacks can read current value
  // without listing openWindows in their dep arrays (which would invalidate
  // stable references on every window change).
  const openWindowsRef = useRef<TiledWindow[]>([]);
  openWindowsRef.current = openWindows;
  const [minimizedKeys, setMinimizedKeys] = useState<Set<string>>(new Set());
  const [isCollapsed, setIsCollapsed] = useState<boolean>(() => {
    try {
      return localStorage.getItem("cadence_sidebar_collapsed") === "true";
    } catch {
      return false;
    }
  });

  const projectId = selectedProject?.id;
  const [columns, setColumns] = useState<number>(() => readColumns(projectId));
  const columnsProjectRef = useRef(projectId);
  useEffect(() => {
    // Project switched: load that project's saved column count.
    if (columnsProjectRef.current === projectId) return;
    columnsProjectRef.current = projectId;
    setColumns(readColumns(projectId));
  }, [projectId]);
  const changeColumns = useCallback((delta: number) => {
    setColumns((prev) => {
      const next = Math.max(MIN_COLUMNS, Math.min(MAX_COLUMNS, prev + delta));
      try {
        localStorage.setItem(columnsStorageKey(columnsProjectRef.current), String(next));
      } catch {
        // ignore storage errors
      }
      return next;
    });
  }, []);

  // Deferred restore: sessions load asynchronously, so we can't restore from
  // sessionStorage in a lazy initializer (sessions would be [] at mount time,
  // causing the persist effect to overwrite stored keys before they're resolved).
  // Instead, restore once sessionsLoaded becomes true.
  useEffect(() => {
    if (hasRestoredRef.current || !sessionsLoaded) return;
    hasRestoredRef.current = true;
    // Set refs BEFORE state changes so persist effects always target the correct key.
    currentProjectIdRef.current = selectedProject?.id;
    prevProjectIdRef.current = selectedProject?.id ?? null;
    const sessionMap = new Map(sessions.map((s) => [sessionKey(s), s]));
    try {
      const stored = sessionStorage.getItem(storageKey("cadence_open_windows", selectedProject?.id));
      if (stored) {
        const storedKeys: string[] = JSON.parse(stored);
        const toRestore = storedKeys.flatMap((key) => {
          const s = sessionMap.get(key);
          if (!s) return [];
          return [{ key, session: s.session, agentName: s.agentName, projectId: selectedProject?.id }];
        });
        if (toRestore.length > 0) setOpenWindows(toRestore);
        if (isMobile && toRestore.length > 0) setMobileView("session");
      }
    } catch {
      // ignore storage errors
    }
    try {
      const stored = sessionStorage.getItem(storageKey("cadence_minimized_windows", selectedProject?.id));
      if (stored) {
        const storedKeys: string[] = JSON.parse(stored);
        const liveKeys = new Set(sessions.map((s) => sessionKey(s)));
        const valid = storedKeys.filter((k) => liveKeys.has(k));
        if (valid.length > 0) setMinimizedKeys(new Set(valid));
      }
    } catch {
      // ignore storage errors
    }
  }, [sessionsLoaded, sessions, selectedProject?.id, isMobile]);

  // Project-switch effect: save/restore per-project window state when selectedProject changes.
  useEffect(() => {
    if (!hasRestoredRef.current) return; // wait for initial restore
    const newProjectId = selectedProject?.id ?? null;
    if (prevProjectIdRef.current === newProjectId) return; // no change

    // Capture before updating: used below to detect the initial auto-selection.
    const prevProjectId = prevProjectIdRef.current;
    prevProjectIdRef.current = newProjectId;
    currentProjectIdRef.current = selectedProject?.id;

    const sessionMap = new Map(sessions.map((s) => [sessionKey(s), s]));

    // When transitioning from no-project to the first auto-selected project,
    // preserve any windows opened via the ?session= URL param (hasAutoOpened).
    // Subsequent manual project switches always restore from storage (or clear).
    const isInitialAutoSelect = prevProjectId === null && newProjectId !== null;

    try {
      const stored = sessionStorage.getItem(storageKey("cadence_open_windows", selectedProject?.id));
      if (stored) {
        const storedKeys: string[] = JSON.parse(stored);
        const toRestore = storedKeys.flatMap((k) => {
          const s = sessionMap.get(k);
          if (!s) return [];
          return [{ key: k, session: s.session, agentName: s.agentName, projectId: selectedProject?.id }];
        });
        setOpenWindows(toRestore);
        if (isMobile && toRestore.length > 0) setMobileView("session");
        else if (isMobile) setMobileView("list");
      } else if (!isInitialAutoSelect) {
        // Only clear on explicit project switches; preserve URL-param-opened windows
        // on the first auto-selection that happens after the initial restore.
        setOpenWindows([]);
        if (isMobile) setMobileView("list");
      }
    } catch {
      // ignore
    }

    try {
      const stored = sessionStorage.getItem(storageKey("cadence_minimized_windows", selectedProject?.id));
      if (stored) {
        const storedKeys: string[] = JSON.parse(stored);
        const liveKeys = new Set(sessions.map((s) => sessionKey(s)));
        const valid = storedKeys.filter((k) => liveKeys.has(k));
        setMinimizedKeys(new Set(valid));
      } else if (!isInitialAutoSelect) {
        setMinimizedKeys(new Set());
      }
    } catch {
      // ignore
    }
  }, [selectedProject?.id, sessions, isMobile]);

  useEffect(() => {
    if (!hasRestoredRef.current) return;
    try {
      sessionStorage.setItem(storageKey("cadence_open_windows", currentProjectIdRef.current), JSON.stringify(openWindows.map((w) => w.key)));
    } catch {
      // ignore storage errors
    }
  }, [openWindows]);

  useEffect(() => {
    if (!hasRestoredRef.current) return;
    try {
      sessionStorage.setItem(storageKey("cadence_minimized_windows", currentProjectIdRef.current), JSON.stringify([...minimizedKeys]));
    } catch {
      // ignore storage errors
    }
  }, [minimizedKeys]);

  const toggleSidebar = useCallback(() => {
    setIsCollapsed((prev) => {
      const next = !prev;
      try {
        localStorage.setItem("cadence_sidebar_collapsed", String(next));
      } catch {
        // ignore
      }
      return next;
    });
  }, []);

  // Saved (unclamped) width of the left agent list; the displayed width is
  // clamped to the current viewport at render, so a narrower window shrinks it
  // without overwriting what the user chose.
  const [sidebarWidth, setSidebarWidth] = useState<number>(readSidebarWidth);
  // The current max width (half the viewport). Kept in state so a window resize
  // re-renders only when the max, and so the displayed width, actually changes
  // (setState with an unchanged value bails out).
  const [, setSidebarMax] = useState<number>(sidebarMaxWidth);
  useEffect(() => {
    if (isMobile) return;
    const onResize = () => setSidebarMax(sidebarMaxWidth());
    onResize(); // catch up on changes while the listener was off (e.g. on mobile)
    window.addEventListener("resize", onResize);
    return () => window.removeEventListener("resize", onResize);
  }, [isMobile]);

  // Live width while resizing: state only. Saving happens in commitSidebarWidth.
  const resizeSidebar = useCallback((width: number) => {
    setSidebarWidth(clampSidebarWidth(width));
  }, []);

  // Saves the width at the end of a drag and after each keyboard step.
  const commitSidebarWidth = useCallback((width: number) => {
    const next = clampSidebarWidth(width);
    setSidebarWidth(next);
    try {
      localStorage.setItem(SIDEBAR_WIDTH_STORAGE_KEY, String(next));
    } catch {
      // ignore storage errors
    }
  }, []);

  const resetSidebarWidth = useCallback(() => {
    setSidebarWidth(SIDEBAR_DEFAULT_WIDTH);
    try {
      localStorage.removeItem(SIDEBAR_WIDTH_STORAGE_KEY);
    } catch {
      // ignore storage errors
    }
  }, []);

  const [searchParams] = useSearchParams();
  const initialSessionKey = searchParams.get("session");
  // useRef (not useState) so the one-shot guard doesn't trigger a re-render.
  // The ref resets if the component is unmounted and remounted, which is fine —
  // the URL param will still be present and the session will re-open.
  const hasAutoOpened = useRef(false);

  // Auto-open the session specified in the ?session= query param (set by notification links).
  // Searches the unfiltered `sessions` prop intentionally: the notification link targets a
  // specific session and should open it regardless of any active project filter.
  useEffect(() => {
    if (hasAutoOpened.current || !initialSessionKey) return;
    const target = sessions.find((s) => sessionKey(s) === initialSessionKey);
    if (!target) return;
    hasAutoOpened.current = true;
    setOpenWindows((prev) => {
      if (prev.some((w) => w.key === initialSessionKey)) return prev;
      return [
        ...prev,
        {
          key: initialSessionKey,
          session: target.session,
          agentName: target.agentName,
          projectId: selectedProject?.id,
        },
      ];
    });
    if (isMobile) setMobileView("session");
  }, [initialSessionKey, sessions, selectedProject?.id, isMobile]);

  const openKeys = new Set(openWindows.map((w) => w.key));

  const handleSessionClick = useCallback((as: AgentSession) => {
    const key = sessionKey(as);

    // If minimized, restore it
    if (minimizedKeys.has(key)) {
      setMinimizedKeys((prev) => {
        const next = new Set(prev);
        next.delete(key);
        return next;
      });
      // Re-add to open windows if not already there
      setOpenWindows((prev) => {
        if (prev.some((w) => w.key === key)) return prev;
        return [...prev, { key, session: as.session, agentName: as.agentName, projectId: selectedProject?.id }];
      });
      if (isMobile) setMobileView("session");
      return;
    }

    // If already open, minimize it (toggle off).
    // Read from ref instead of state so openWindows is not needed in the dep
    // array, keeping this callback reference stable across unrelated state changes.
    if (openWindowsRef.current.some((w) => w.key === key)) {
      setMinimizedKeys((prev) => new Set(prev).add(key));
      setOpenWindows((prev) => prev.filter((w) => w.key !== key));
      if (isMobile) setMobileView("list");
      return;
    }

    // Open new window
    setOpenWindows((prev) => [
      ...prev,
      { key, session: as.session, agentName: as.agentName, projectId: selectedProject?.id },
    ]);
    if (isMobile) setMobileView("session");
  }, [minimizedKeys, selectedProject, isMobile]);

  const handleMinimize = useCallback((key: string) => {
    setMinimizedKeys((prev) => new Set(prev).add(key));
    setOpenWindows((prev) => prev.filter((w) => w.key !== key));
    if (isMobile) setMobileView("list");
  }, [isMobile]);

  const handleTerminated = useCallback((key: string) => {
    setOpenWindows((prev) => prev.filter((w) => w.key !== key));
    setMinimizedKeys((prev) => {
      const next = new Set(prev);
      next.delete(key);
      return next;
    });
    if (isMobile) setMobileView("list");
  }, [isMobile]);

  const handleReorder = useCallback((dragKey: string, dropKey: string) => {
    setOpenWindows((prev) => {
      const dragIdx = prev.findIndex((w) => w.key === dragKey);
      const dropIdx = prev.findIndex((w) => w.key === dropKey);
      if (dragIdx === -1 || dropIdx === -1 || dragIdx === dropIdx) return prev;
      const next = [...prev];
      [next[dragIdx], next[dropIdx]] = [next[dropIdx], next[dragIdx]];
      return next;
    });
  }, []);

  const handleReorderAll = useCallback((keys: string[]) => {
    setOpenWindows((prev) => {
      const byKey = new Map(prev.map((w) => [w.key, w]));
      const restored = keys.flatMap((k) => {
        const w = byKey.get(k);
        return w ? [w] : [];
      });
      // Keep any windows not in keys (shouldn't happen, but be safe)
      const inKeys = new Set(keys);
      const extras = prev.filter((w) => !inKeys.has(w.key));
      return [...restored, ...extras];
    });
  }, []);

  const { optimisticAddSession } = useSessionsContext();

  const handleLaunched = useCallback((session: Session, agentName: string) => {
    optimisticAddSession(session, agentName);
    const key = `${agentName}:${session.id}`;
    setOpenWindows((prev) => {
      if (prev.some((w) => w.key === key)) return prev;
      return [...prev, { key, session, agentName, projectId: selectedProject?.id }];
    });
    if (isMobile) setMobileView("session");
  }, [optimisticAddSession, selectedProject?.id, isMobile]);

  const loading = agentsLoading;

  // Back = minimize (keep session alive). Sessions are added to minimizedKeys so
  // they can be resumed from the list. This is intentionally asymmetric with
  // handleMobileClose, which terminates the backend session via deleteSession.
  const handleMobileBack = useCallback(() => {
    openWindowsRef.current.forEach((w) => {
      setMinimizedKeys((prev) => new Set(prev).add(w.key));
    });
    setOpenWindows([]);
    setMobileView("list");
  }, []);

  const handleMobileClose = useCallback(() => {
    const win = openWindowsRef.current[openWindowsRef.current.length - 1];
    if (!win) return;
    deleteSession(win.agentName, win.session.id).catch((err) => {
      // Session may already be gone (404 absorbed by deleteSession).
      // Non-404 failures leave the session running on the backend; the next
      // poll will reconcile UI state.
      console.warn("[AgentManager] deleteSession failed on mobile close:", err);
    });
    setOpenWindows((prev) => prev.filter((w) => w.key !== win.key));
    setMinimizedKeys((prev) => {
      const next = new Set(prev);
      next.delete(win.key);
      return next;
    });
    setMobileView("list");
  }, []);

  return (
    <div className={styles.agentManager} data-testid="agent-manager">
      <ComponentVersions agents={agents} mode="warnings" />
      <AgentLaunchForm agents={agents} onLaunched={handleLaunched} repoUrl={selectedProject?.repository} projectId={selectedProject?.id} />
      <div className={styles.agentManagerBody}>
        <SessionList
          agents={agents}
          sessions={filteredSessions}
          openKeys={openKeys}
          minimizedKeys={minimizedKeys}
          onSessionClick={handleSessionClick}
          onKill={handleTerminated}
          isCollapsed={isCollapsed}
          onToggle={toggleSidebar}
          projectId={selectedProject?.id}
          // Desktop only: on mobile the list is full width (CSS), so no inline width or handle.
          width={isMobile ? undefined : clampSidebarWidth(sidebarWidth)}
          onResize={isMobile ? undefined : resizeSidebar}
          onResizeEnd={isMobile ? undefined : commitSidebarWidth}
          onResetWidth={isMobile ? undefined : resetSidebarWidth}
        >
          {/* Keyed by project so host selection and errors reset on project switch. */}
          <WatcherLauncher
            key={selectedProject?.id ?? "none"}
            agents={agents}
            sessions={sessions}
            projectId={selectedProject?.id}
            repoUrl={selectedProject?.repository}
            onLaunched={handleLaunched}
          />
        </SessionList>
        {!isMobile && (
          <div className={styles.tilingContainer}>
            <div className={styles.columnControls} role="group" aria-label="Column controls">
              <button
                type="button"
                aria-label="Remove column"
                title="Remove column"
                disabled={columns <= MIN_COLUMNS}
                onClick={() => changeColumns(-1)}
              >
                −
              </button>
              <span data-testid="column-count" aria-live="polite">{columns} columns</span>
              <button
                type="button"
                aria-label="Add column"
                title="Add column"
                disabled={columns >= MAX_COLUMNS}
                onClick={() => changeColumns(1)}
              >
                +
              </button>
            </div>
            {loading && filteredSessions.length === 0 ? (
              <div className={styles.tilingEmpty} data-testid="tiling-area">
                <p>Loading sessions…</p>
              </div>
            ) : selectedProject && filteredSessions.length === 0 && openWindows.length === 0 ? (
              <div className={styles.tilingEmpty} data-testid="tiling-area">
                <p>No sessions for {selectedProject.name}.</p>
              </div>
            ) : (
              <TilingLayout
                windows={openWindows}
                projectId={selectedProject?.id}
                columns={columns}
                onMinimize={handleMinimize}
                onTerminated={handleTerminated}
                onReorder={handleReorder}
                onReorderAll={handleReorderAll}
              />
            )}
          </div>
        )}
      </div>
      {isMobile && mobileView === "session" && openWindows.length > 0 && (
        <MobileSessionView
          win={openWindows[openWindows.length - 1]}
          onBack={handleMobileBack}
          onClose={handleMobileClose}
        />
      )}
    </div>
  );
}
