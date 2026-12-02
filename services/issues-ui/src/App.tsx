import { useState, useCallback, useEffect } from "react";
import { BrowserRouter, Routes, Route, Navigate, Link, useLocation, useMatch, useNavigate } from "react-router";
import { AuthProvider, useAuth } from "./auth/AuthContext";
import { LoginPage } from "./auth/LoginPage";
import { AuthCallback } from "./auth/AuthCallback";
import { KanbanBoard } from "./components/KanbanBoard";
import { FilterBar } from "./components/FilterBar";
import { TicketDetail } from "./components/TicketDetail";
import { AgentManager } from "./components/AgentManager";
import { AgentdInstances } from "./components/AgentdInstances";
import { ProjectSelector } from "./components/ProjectSelector";
import { useProjects } from "./hooks/useProjects";
import type { TicketFilters } from "./hooks/useTickets";
import { useAllSessions } from "./hooks/useAllSessions";
import { SessionsContext } from "./hooks/SessionsContext";
import type { ActiveSessionInfo, SessionState } from "./types";
import { UpdateBanner } from "./components/UpdateBanner";
import { useVersionPolling } from "./hooks/useVersionPolling";
import type { ReactNode } from "react";
import layoutStyles from "./styles/layout.module.css";

export const STORAGE_KEY = "cadence_project_id";

// Exported for use in tests — mirrors agentd sessionNameRe: first char alphanumeric, rest [a-zA-Z0-9._~-]
export const PROJECT_ID_RE = /^[a-zA-Z0-9][a-zA-Z0-9._~-]*$/;

const loadingStyle: React.CSSProperties = {
  minHeight: "100vh",
  display: "flex",
  alignItems: "center",
  justifyContent: "center",
  background: "var(--bg)",
};

function ProtectedRoute({ children }: { children: ReactNode }) {
  const { isAuthenticated, isLoading } = useAuth();
  const location = useLocation();

  if (isLoading) {
    return (
      <div style={loadingStyle}>
        <p style={{ color: "var(--text-muted)" }}>Loading…</p>
      </div>
    );
  }

  if (!isAuthenticated) {
    const redirect = location.pathname + location.search + location.hash;
    const loginUrl = redirect && redirect !== "/"
      ? `/login?redirect=${encodeURIComponent(redirect)}`
      : "/login";
    return <Navigate to={loginUrl} replace />;
  }

  return children;
}

function ProjectRedirect() {
  const { projects, loading, error } = useProjects();

  if (loading) {
    return (
      <div style={loadingStyle}>
        <p style={{ color: "var(--text-muted)" }}>Loading…</p>
      </div>
    );
  }

  if (error && projects.length === 0) {
    return (
      <div style={loadingStyle}>
        <p style={{ color: "var(--text-muted)" }}>Failed to load projects</p>
      </div>
    );
  }

  if (projects.length > 0) {
    let savedId: string | null = null;
    try { savedId = sessionStorage.getItem(STORAGE_KEY); } catch { /* storage unavailable */ }
    if (savedId !== null && !PROJECT_ID_RE.test(savedId)) savedId = null;
    const target = savedId && projects.some((p) => p.id === savedId)
      ? savedId
      : projects[0].id;
    return <Navigate to={`/projects/${target}`} replace />;
  }

  return (
    <div style={loadingStyle}>
      <p style={{ color: "var(--text-muted)" }}>No projects available</p>
    </div>
  );
}

export function AppShell() {
  const { user, logout } = useAuth();
  const { projects } = useProjects();
  const { sessions, loading: sessionsLoading, optimisticSetDestroying, optimisticResetState, optimisticAddSession } = useAllSessions();
  const { updateAvailable } = useVersionPolling();
  const [dismissed, setDismissed] = useState(false);
  const location = useLocation();
  const navigate = useNavigate();
  const boardMatch = useMatch("/projects/:projectId/*");
  const projectId = boardMatch?.params.projectId ?? null;
  const projectIdInvalid = projectId !== null && !PROJECT_ID_RE.test(projectId);
  const [globalProjectId, setGlobalProjectId] = useState<string | null>(() => {
    try {
      const saved = sessionStorage.getItem(STORAGE_KEY);
      return saved !== null && PROJECT_ID_RE.test(saved) ? saved : null;
    } catch { return null; }
  });
  const [filters, setFilters] = useState<TicketFilters>({});
  const showFilters = projectId && !projectIdInvalid && !location.pathname.startsWith("/ticket/") && !location.pathname.startsWith("/agents") && !location.pathname.startsWith("/agentd");

  useEffect(() => {
    if (projectId && !projectIdInvalid) {
      setGlobalProjectId(projectId);
      try { sessionStorage.setItem(STORAGE_KEY, projectId); } catch { /* storage unavailable */ }
    }
  }, [projectId, projectIdInvalid]);

  // Use URL-derived projectId when on a board route (immediate), fall back to globalProjectId (e.g. agents page)
  const effectiveProjectId = projectId ?? globalProjectId;
  const selectedProject = projects.find((p) => p.id === effectiveProjectId) ?? null;
  const repoUrl = selectedProject?.repository;

  const isOnBoard = !!boardMatch;
  const activeSessions = sessions?.map((s): ActiveSessionInfo => ({
    name: s.session.name,
    state: s.session.state as SessionState,
    sessionId: s.session.id,
    agentName: s.agentName,
    repoUrl: s.session.repoUrl,
  }));
  const handleProjectChange = useCallback((id: string) => {
    if (!projects.some((p) => p.id === id)) return;
    setGlobalProjectId(id);
    try { sessionStorage.setItem(STORAGE_KEY, id); } catch { /* storage unavailable */ }
    if (isOnBoard) {
      navigate(`/projects/${id}`);
      setFilters({});
    }
  }, [projects, navigate, isOnBoard]);

  return (
    <SessionsContext.Provider value={{ optimisticSetDestroying, optimisticResetState, optimisticAddSession }}>
    <div className={layoutStyles.shell}>
      <header className={layoutStyles.header}>
        <div className={layoutStyles.headerLeft}>
          <Link to="/" className={layoutStyles.logoLink}>
            <img src="/cadence-icon-light.svg" alt="" width={24} height={24} />
            <span className={layoutStyles.logoText}>Cadence</span>
          </Link>
          <div style={{ marginLeft: "0.75rem", marginRight: "0.5rem" }}>
            <ProjectSelector
              selectedProjectId={globalProjectId}
              onProjectChange={handleProjectChange}
            />
          </div>
          <Link to="/agents" className={layoutStyles.navLink} data-testid="agents-nav-link">
            Agents
          </Link>
          <Link to="/agentd" className={layoutStyles.navLink} data-testid="agentd-nav-link">
            Agentd
          </Link>
        </div>
        <div className={layoutStyles.headerRight}>
          {user && (
            <>
              <span className={layoutStyles.userInfo} data-testid="user-info">
                {user.displayName || user.login}
              </span>
              <button onClick={logout} className={layoutStyles.logoutButton}>
                Sign out
              </button>
            </>
          )}
        </div>
      </header>
      {updateAvailable && !dismissed && (
        <UpdateBanner onDismiss={() => setDismissed(true)} />
      )}
      {showFilters && (
        <FilterBar filters={filters} onChange={setFilters} />
      )}
      <main className={layoutStyles.main}>
        <Routes>
          <Route path="/agentd" element={<AgentdInstances sessions={sessions} />} />
          <Route path="/agents" element={<AgentManager sessions={sessions} sessionsLoaded={!sessionsLoading} selectedProject={selectedProject} />} />
          <Route
            path="/projects/:projectId/*"
            element={projectIdInvalid
              ? <div data-testid="invalid-project-id-error" style={loadingStyle}><p style={{ color: "var(--text-muted)" }}>Invalid project ID in URL</p></div>
              : <KanbanBoard projectId={projectId} filters={filters} repoUrl={repoUrl} sessions={activeSessions} />
            }
          />
          <Route path="/ticket/:id" element={<TicketDetail sessions={activeSessions} />} />
          <Route path="/*" element={<ProjectRedirect />} />
        </Routes>
      </main>
    </div>
    </SessionsContext.Provider>
  );
}

function App() {
  return (
    <BrowserRouter>
      <AuthProvider>
        <Routes>
          <Route path="/login" element={<LoginPage />} />
          <Route path="/auth/callback" element={<AuthCallback />} />
          <Route
            path="/*"
            element={
              <ProtectedRoute>
                <AppShell />
              </ProtectedRoute>
            }
          />
        </Routes>
      </AuthProvider>
    </BrowserRouter>
  );
}

export default App;
