// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, fireEvent, act, cleanup, screen } from "@testing-library/react";
import { create } from "@bufbuild/protobuf";
import { SessionSchema } from "../gen/hub/v1/hub_pb";
import type { AgentSession } from "../hooks/useAllSessions";
import type { Session } from "../types";
import { makeSessionStorageMock } from '../test-utils/makeSessionStorageMock';

// ---------------------------------------------------------------------------
// Hoisted mutable state
// ---------------------------------------------------------------------------
const { mockOptimisticAddSession, mockIsMobile, mockDeleteSession, mockCreateSession } = vi.hoisted(() => ({
  mockOptimisticAddSession: vi.fn(),
  mockIsMobile: { value: false },
  mockDeleteSession: vi.fn().mockResolvedValue(undefined),
  mockCreateSession: vi.fn(),
}));

vi.mock("../api/agentHubClient", () => ({
  deleteSession: mockDeleteSession,
  createSession: mockCreateSession,
}));

// Mock CSS modules
vi.mock("../styles/agents.module.css", () => ({
  default: {
    sidebarSessionOpen: "open",
    sidebarSession: "session",
    sidebarSessionMinimized: "sidebarSessionMinimized",
    mobileBackButton: "mobileBackButton",
    mobileEscButton: "mobileEscButton",
    mobileSessionView: "mobileSessionView",
    mobileSessionContent: "mobileSessionContent",
    tilingContainer: "tilingContainer",
    agentManagerBody: "agentManagerBody",
    sessionSidebar: "sessionSidebar",
    resizing: "resizing",
  },
}));

// Mock useIsMobile
vi.mock("../hooks/useIsMobile", () => ({
  useIsMobile: () => mockIsMobile.value,
}));

// Mock SessionsContext
vi.mock("../hooks/SessionsContext", () => ({
  useSessionsContext: vi.fn(() => ({
    optimisticAddSession: mockOptimisticAddSession,
    optimisticSetDestroying: vi.fn(),
    optimisticResetState: vi.fn(),
  })),
}));

// Mock useAgents hook
vi.mock("../hooks/useAgents", () => ({
  useAgents: vi.fn(() => ({
    agents: [
      {
        name: "test-agent",
        profiles: {},
        status: "online",
        lastSeen: "2024-01-01T00:00:00Z",
      },
    ],
    loading: false,
  })),
  normalizeRepo: (repo: string) => repo,
  useAgentProfiles: vi.fn(() => []),
}));

// Capture repoUrl prop from AgentLaunchForm for assertions
let capturedRepoUrl: string | undefined;
const FAKE_LAUNCHED_SESSION = { id: "launched-sess-1", name: "my-session" } as unknown as Session;
const FAKE_LAUNCHED_AGENT = "test-agent";
// SessionList's ticket state lookup is covered in SessionList.test.tsx.
vi.mock("../hooks/useTicketStates", () => ({
  useTicketStates: () => new Map(),
  ticketRefKey: (r: { projectId: string; number: number }) => `${r.projectId}:${r.number}`,
}));

vi.mock("./AgentLaunchForm", () => ({
  AgentLaunchForm: ({ repoUrl, onLaunched }: { repoUrl?: string; onLaunched: (s: Session, agentName: string) => void }) => {
    capturedRepoUrl = repoUrl;
    return (
      <div data-testid="agent-launch-form">
        <button
          data-testid="launch-trigger"
          onClick={() => onLaunched(FAKE_LAUNCHED_SESSION, FAKE_LAUNCHED_AGENT)}
        >
          Launch
        </button>
      </div>
    );
  },
}));

// Capture onMinimize and windows from TilingLayout so the tests can inspect them
let capturedOnMinimize: ((key: string) => void) | undefined;
let capturedWindows: { key: string }[] = [];
let capturedColumns: number | undefined;
vi.mock("./TilingLayout", () => ({
  MIN_COLUMNS: 2,
  MAX_COLUMNS: 6,
  TilingLayout: ({ onMinimize, windows, columns }: { onMinimize: (key: string) => void; windows: { key: string }[]; columns?: number }) => {
    capturedOnMinimize = onMinimize;
    capturedWindows = windows;
    capturedColumns = columns;
    return <div data-testid="tiling-layout" />;
  },
}));

vi.mock("./ComponentVersions", () => ({
  ComponentVersions: ({ mode }: { mode?: string }) => <div data-testid="component-versions" data-mode={mode} />,
}));

vi.mock("./MobileSessionView", () => ({
  MobileSessionView: ({ onBack, onClose }: { onBack: () => void; onClose: () => void; win: unknown }) => (
    <div data-testid="mobile-session-view">
      <button onClick={onBack} aria-label="Back to agent list">← Back</button>
      <button onClick={onClose} aria-label="Close session">✕</button>
    </div>
  ),
}));

import { MemoryRouter } from "react-router";
import { AgentManager } from "./AgentManager";
import { useAgents } from "../hooks/useAgents";

afterEach(() => {
  capturedOnMinimize = undefined;
  capturedWindows = [];
  capturedRepoUrl = undefined;
  mockOptimisticAddSession.mockReset();
  cleanup();
});

const makeSession = (id: string, agentName: string): AgentSession => ({
  agentName,
  session: create(SessionSchema, {
    id,
    name: `session-${id}`,
    agentProfile: "default",
    state: "running",
    createdAt: "2024-01-01T00:00:00Z",
    agentPid: 1234,
    repoUrl: "https://github.com/example/repo",
    baseRef: "main",
    waitingForInput: false,
  }),
});

describe("AgentManager", () => {
  it("renders the stale-version banner in warnings-only mode", () => {
    render(
      <MemoryRouter>
        <AgentManager sessions={[]} sessionsLoaded={true} />
      </MemoryRouter>,
    );
    expect(screen.getByTestId("component-versions").getAttribute("data-mode")).toBe("warnings");
  });

  it("minimized session button no longer has the open CSS class", async () => {
    const agentName = "test-agent";
    const sessionId = "sess-1";
    const sessions = [makeSession(sessionId, agentName)];

    const { getAllByTestId } = render(
      <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    // Click the session button to open it
    const sessionButtons = getAllByTestId("sidebar-session");
    expect(sessionButtons).toHaveLength(1);
    const sessionBtn = sessionButtons[0];

    await act(async () => {
      fireEvent.click(sessionBtn);
    });

    // After clicking, the session should be open and have the 'open' class
    expect(sessionBtn.className).toContain("open");

    // Now trigger minimize via the captured callback
    const expectedKey = `${agentName}:${sessionId}`;
    await act(async () => {
      capturedOnMinimize!(expectedKey);
    });

    // After minimizing, the session should no longer be highlighted
    expect(sessionBtn.className).not.toContain("open");
  });

  it("restoring a minimized session re-applies the open CSS class", async () => {
    const agentName = "test-agent";
    const sessionId = "sess-1";
    const sessions = [makeSession(sessionId, agentName)];
    const expectedKey = `${agentName}:${sessionId}`;

    const { getAllByTestId } = render(
      <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    const sessionButtons = getAllByTestId("sidebar-session");
    const sessionBtn = sessionButtons[0];

    // Open the session
    await act(async () => {
      fireEvent.click(sessionBtn);
    });
    expect(sessionBtn.className).toContain("open");

    // Minimize it
    await act(async () => {
      capturedOnMinimize!(expectedKey);
    });
    expect(sessionBtn.className).not.toContain("open");

    // Restore by clicking again
    await act(async () => {
      fireEvent.click(sessionBtn);
    });
    expect(sessionBtn.className).toContain("open");
  });

  it("passes selectedProject.repository as repoUrl to AgentLaunchForm", () => {
    render(
      <MemoryRouter>
        <AgentManager
          sessions={[]}
          sessionsLoaded={true}
          selectedProject={{ id: "p1", name: "my-project", repository: "https://github.com/owner/repo" }}
        />
      </MemoryRouter>,
    );
    expect(capturedRepoUrl).toBe("https://github.com/owner/repo");
  });

  it("passes undefined repoUrl to AgentLaunchForm when no project is selected", () => {
    render(
      <MemoryRouter>
        <AgentManager sessions={[]} sessionsLoaded={true} selectedProject={null} />
      </MemoryRouter>,
    );
    expect(capturedRepoUrl).toBeUndefined();
  });

  it("clicking an open session button minimizes it and removes the open CSS class", async () => {
    const agentName = "test-agent";
    const sessionId = "sess-1";
    const sessions = [makeSession(sessionId, agentName)];

    const { getAllByTestId } = render(
      <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    const sessionButtons = getAllByTestId("sidebar-session");
    expect(sessionButtons).toHaveLength(1);
    const sessionBtn = sessionButtons[0];

    // First click: open the session — button should gain the open class
    await act(async () => {
      fireEvent.click(sessionBtn);
    });
    expect(sessionBtn.className).toContain("open");

    // Second click: session is already open, so it should be minimized
    await act(async () => {
      fireEvent.click(sessionBtn);
    });
    expect(sessionBtn.className).not.toContain("open");
    expect(sessionBtn.className).toContain("sidebarSessionMinimized");
  });
});

describe("sessionStorage persistence", () => {
  let mockSessionStorage: ReturnType<typeof makeSessionStorageMock>;

  beforeEach(() => {
    mockSessionStorage = makeSessionStorageMock();
    vi.stubGlobal("sessionStorage", mockSessionStorage);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    cleanup();
  });

  it("writes open windows to sessionStorage when a window is opened", async () => {
    const agentName = "test-agent";
    const sessionId = "sess-persist-1";
    const sessions = [makeSession(sessionId, agentName)];
    const expectedKey = `${agentName}:${sessionId}`;

    const { getAllByTestId } = render(
      <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    const sessionBtn = getAllByTestId("sidebar-session")[0];
    await act(async () => {
      fireEvent.click(sessionBtn);
    });

    const setItemCalls = mockSessionStorage.setItem.mock.calls;
    const openWindowsCalls = setItemCalls.filter(([key]) => key === "cadence_open_windows");
    expect(openWindowsCalls.length).toBeGreaterThan(0);
    const lastCall = openWindowsCalls[openWindowsCalls.length - 1];
    const stored: string[] = JSON.parse(lastCall[1]);
    expect(stored).toContain(expectedKey);
  });

  it("writes minimized windows to sessionStorage when a window is minimized", async () => {
    const agentName = "test-agent";
    const sessionId = "sess-persist-2";
    const sessions = [makeSession(sessionId, agentName)];
    const expectedKey = `${agentName}:${sessionId}`;

    const { getAllByTestId } = render(
      <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    const sessionBtn = getAllByTestId("sidebar-session")[0];

    // Open it
    await act(async () => {
      fireEvent.click(sessionBtn);
    });

    // Minimize it by clicking again
    await act(async () => {
      fireEvent.click(sessionBtn);
    });

    const setItemCalls = mockSessionStorage.setItem.mock.calls;
    const minimizedCalls = setItemCalls.filter(([key]) => key === "cadence_minimized_windows");
    expect(minimizedCalls.length).toBeGreaterThan(0);
    const lastCall = minimizedCalls[minimizedCalls.length - 1];
    const stored: string[] = JSON.parse(lastCall[1]);
    expect(stored).toContain(expectedKey);
  });

  it("rehydrates open windows from sessionStorage on mount", async () => {
    const agentName = "test-agent";
    const sessionId = "sess-rehydrate-1";
    const sessions = [makeSession(sessionId, agentName)];
    const key = `${agentName}:${sessionId}`;

    // Pre-populate sessionStorage
    mockSessionStorage.setItem("cadence_open_windows", JSON.stringify([key]));

    // Wrap in act so the deferred restore useEffect flushes before asserting
    await act(async () => {
      render(
        <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
      );
    });

    // The window should have been restored
    expect(capturedWindows.map((w) => w.key)).toContain(key);
  });

  it("defers open window rehydration until sessionsLoaded becomes true", async () => {
    const agentName = "test-agent";
    const sessionId = "sess-deferred-1";
    const sessions = [makeSession(sessionId, agentName)];
    const key = `${agentName}:${sessionId}`;

    mockSessionStorage.setItem("cadence_open_windows", JSON.stringify([key]));

    let rerender!: ReturnType<typeof render>["rerender"];

    // Mount with sessionsLoaded=false (sessions still loading) — windows should NOT be restored yet
    await act(async () => {
      ({ rerender } = render(
        <MemoryRouter><AgentManager sessions={[]} sessionsLoaded={false} selectedProject={null} /></MemoryRouter>,
      ));
    });

    // No windows should be open yet
    expect(capturedWindows).toHaveLength(0);

    // Simulate sessions finishing load: sessionsLoaded becomes true with sessions populated
    await act(async () => {
      rerender(
        <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
      );
    });

    // Now the window should be restored
    expect(capturedWindows.map((w) => w.key)).toContain(key);
  });

  it("drops stale keys from sessionStorage on mount when session no longer exists", async () => {
    const agentName = "test-agent";
    const staleKey = `${agentName}:stale-session-id`;

    // Pre-populate with a key that matches no provided session
    mockSessionStorage.setItem("cadence_open_windows", JSON.stringify([staleKey]));

    // Render with sessionsLoaded=true and no matching sessions — stale key should be dropped.
    // Wrap in act to ensure all effects (including the persistence useEffect) flush.
    await act(async () => {
      render(
        <MemoryRouter><AgentManager sessions={[]} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
      );
    });

    // The effect should have written an empty array back to sessionStorage
    const setItemCalls = mockSessionStorage.setItem.mock.calls;
    const openWindowsCalls = setItemCalls.filter(([key]) => key === "cadence_open_windows");
    expect(openWindowsCalls.length).toBeGreaterThan(0);
    const lastCall = openWindowsCalls[openWindowsCalls.length - 1];
    const stored: string[] = JSON.parse(lastCall[1]);
    expect(stored).toHaveLength(0);
  });

  it("rehydrates minimized windows from sessionStorage on mount", async () => {
    const agentName = "test-agent";
    const sessionId = "sess-rehydrate-min-1";
    const sessions = [makeSession(sessionId, agentName)];
    const key = `${agentName}:${sessionId}`;

    // Pre-populate minimized windows
    mockSessionStorage.setItem("cadence_minimized_windows", JSON.stringify([key]));

    let getAllByTestId!: ReturnType<typeof render>["getAllByTestId"];
    // Wrap in act so the deferred restore useEffect flushes before asserting
    await act(async () => {
      ({ getAllByTestId } = render(
        <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
      ));
    });

    // The session button should have the minimized CSS class
    const sessionBtn = getAllByTestId("sidebar-session")[0];
    expect(sessionBtn.className).toContain("sidebarSessionMinimized");
  });
});

describe("projectId race condition — #532", () => {
  let mockSessionStorage: ReturnType<typeof makeSessionStorageMock>;

  beforeEach(() => {
    mockSessionStorage = makeSessionStorageMock();
    vi.stubGlobal("sessionStorage", mockSessionStorage);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    cleanup();
  });

  it("loads project-specific window state when selectedProject loads after sessionsLoaded", async () => {
    // Race condition: sessions finish loading before the selected project is known.
    // The initial restore runs with no project (reads global key). When the project
    // then loads, the project-switch effect fires and restores from the project-scoped key.
    const agentName = "test-agent";
    const sessionId = "sess-lead-42";
    const sessionName = "proj-cuid-lead-42";
    const projectId = "proj-cuid";

    const sessions: AgentSession[] = [
      {
        agentName,
        session: create(SessionSchema, {
          id: sessionId,
          name: sessionName,
          agentProfile: "default",
          state: "running",
          createdAt: "2024-01-01T00:00:00Z",
          agentPid: 1234,
          repoUrl: "https://github.com/example/repo",
          baseRef: "main",
          waitingForInput: false,
        }),
      },
    ];

    const key = `${agentName}:${sessionId}`;

    // Pre-seed project-scoped storage (not the global key) as if the window was open for this project
    mockSessionStorage.setItem(`cadence_open_windows:${projectId}`, JSON.stringify([key]));

    let rerender!: ReturnType<typeof render>["rerender"];

    // Step 1: Mount with sessionsLoaded=false and no project — restore effect is blocked
    await act(async () => {
      ({ rerender } = render(
        <MemoryRouter>
          <AgentManager sessions={[]} sessionsLoaded={false} selectedProject={null} />
        </MemoryRouter>,
      ));
    });

    expect(capturedWindows).toHaveLength(0);

    // Step 2: Sessions finish loading, but selectedProject is still null (race condition).
    // Initial restore runs with no project: reads global key (empty) → no windows restored.
    await act(async () => {
      rerender(
        <MemoryRouter>
          <AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} />
        </MemoryRouter>,
      );
    });

    expect(capturedWindows).toHaveLength(0);

    // Step 3: The project finally loads — project-switch effect fires, restores from project-scoped key.
    await act(async () => {
      rerender(
        <MemoryRouter>
          <AgentManager
            sessions={sessions}
            sessionsLoaded={true}
            selectedProject={{ id: projectId, name: "My Project" }}
          />
        </MemoryRouter>,
      );
    });

    // The window should now be restored from the project-scoped key with the correct projectId.
    const restoredWindow = capturedWindows.find((w) => w.key === key) as
      | { key: string; projectId?: string }
      | undefined;

    expect(restoredWindow).toBeDefined();
    expect(restoredWindow?.projectId).toBe(projectId);
  });
});

describe("AgentManager — auto-open on launch", () => {
  it("opens a tiled window for the new session after form submission", async () => {
    const { getByTestId } = render(
      <MemoryRouter><AgentManager sessions={[]} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    await act(async () => {
      fireEvent.click(getByTestId("launch-trigger"));
    });

    const expectedKey = `${FAKE_LAUNCHED_AGENT}:${FAKE_LAUNCHED_SESSION.id}`;
    expect(capturedWindows.some((w) => w.key === expectedKey)).toBe(true);
  });

  it("calls optimisticAddSession with the new session", async () => {
    const { getByTestId } = render(
      <MemoryRouter><AgentManager sessions={[]} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    await act(async () => {
      fireEvent.click(getByTestId("launch-trigger"));
    });

    expect(mockOptimisticAddSession).toHaveBeenCalledWith(FAKE_LAUNCHED_SESSION, FAKE_LAUNCHED_AGENT);
  });

  it("does not add a duplicate window if launched twice with the same session", async () => {
    const { getByTestId } = render(
      <MemoryRouter><AgentManager sessions={[]} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    await act(async () => {
      fireEvent.click(getByTestId("launch-trigger"));
    });
    await act(async () => {
      fireEvent.click(getByTestId("launch-trigger"));
    });

    const expectedKey = `${FAKE_LAUNCHED_AGENT}:${FAKE_LAUNCHED_SESSION.id}`;
    const matches = capturedWindows.filter((w) => w.key === expectedKey);
    expect(matches).toHaveLength(1);
  });
});

describe("AgentManager — mobile layout", () => {
  beforeEach(() => {
    mockIsMobile.value = true;
  });

  afterEach(() => {
    mockIsMobile.value = false;
    mockDeleteSession.mockReset();
    mockDeleteSession.mockResolvedValue(undefined);
    cleanup();
  });

  it("shows the session list and no session overlay by default on mobile", () => {
    const sessions = [makeSession("sess-m1", "test-agent")];
    const { queryByTestId, getAllByTestId } = render(
      <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    // No MobileSessionView overlay in list view
    expect(queryByTestId("mobile-session-view")).toBeNull();

    // Session list is rendered
    expect(getAllByTestId("sidebar-session").length).toBeGreaterThan(0);

    // TilingLayout is not rendered on mobile
    expect(queryByTestId("tiling-layout")).toBeNull();
  });

  it("shows MobileSessionView when a session is clicked on mobile", async () => {
    const sessions = [makeSession("sess-m2", "test-agent")];
    const { queryByTestId, getAllByTestId } = render(
      <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    await act(async () => {
      fireEvent.click(getAllByTestId("sidebar-session")[0]);
    });

    // MobileSessionView overlay is shown
    expect(queryByTestId("mobile-session-view")).not.toBeNull();

    // TilingLayout is still not rendered (mobile uses MobileSessionView)
    expect(queryByTestId("tiling-layout")).toBeNull();
  });

  it("shows the Back button in session view on mobile", async () => {
    const sessions = [makeSession("sess-m3", "test-agent")];
    const { getAllByTestId, getByRole } = render(
      <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    await act(async () => {
      fireEvent.click(getAllByTestId("sidebar-session")[0]);
    });

    const backButton = getByRole("button", { name: /back to agent list/i });
    expect(backButton).not.toBeNull();
  });

  it("clicking the Back button returns to list view on mobile", async () => {
    const sessions = [makeSession("sess-m4", "test-agent")];
    const { queryByTestId, getAllByTestId, getByRole } = render(
      <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    // Open a session
    await act(async () => {
      fireEvent.click(getAllByTestId("sidebar-session")[0]);
    });

    // Click Back
    await act(async () => {
      fireEvent.click(getByRole("button", { name: /back to agent list/i }));
    });

    // Should be back to list view: no MobileSessionView overlay
    expect(queryByTestId("mobile-session-view")).toBeNull();
  });

  it("switches to session view when a session is launched on mobile", async () => {
    const { queryByTestId, getByTestId } = render(
      <MemoryRouter><AgentManager sessions={[]} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    await act(async () => {
      fireEvent.click(getByTestId("launch-trigger"));
    });

    // Should be in session view
    expect(queryByTestId("mobile-session-view")).not.toBeNull();
  });

  it("clicking the Close button terminates the session on the backend and dismisses the overlay", async () => {
    const sessions = [makeSession("sess-close1", "test-agent")];
    const { queryByTestId, getAllByTestId, getByRole } = render(
      <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    // Open a session
    await act(async () => {
      fireEvent.click(getAllByTestId("sidebar-session")[0]);
    });
    expect(queryByTestId("mobile-session-view")).not.toBeNull();

    // Click the Close button
    await act(async () => {
      fireEvent.click(getByRole("button", { name: /close session/i }));
    });

    // Overlay should be gone
    expect(queryByTestId("mobile-session-view")).toBeNull();

    // Backend DELETE must have been called to terminate the session
    expect(mockDeleteSession).toHaveBeenCalledWith("test-agent", "sess-close1");
  });

  it("clicking the Back button does NOT terminate the backend session (minimize behavior)", async () => {
    // Back = minimize/keep-alive. deleteSession must NOT be called so the session
    // continues running and can be resumed from the list.
    const sessions = [makeSession("sess-m5", "test-agent")];
    const { queryByTestId, getAllByTestId, getByRole } = render(
      <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    await act(async () => {
      fireEvent.click(getAllByTestId("sidebar-session")[0]);
    });
    expect(queryByTestId("mobile-session-view")).not.toBeNull();

    await act(async () => {
      fireEvent.click(getByRole("button", { name: /back to agent list/i }));
    });

    expect(mockDeleteSession).not.toHaveBeenCalled();
  });

});

describe("per-project window state — #564", () => {
  let mockSessionStorage: ReturnType<typeof makeSessionStorageMock>;

  beforeEach(() => {
    mockSessionStorage = makeSessionStorageMock();
    vi.stubGlobal("sessionStorage", mockSessionStorage);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    cleanup();
  });

  // Helper to build a session with a specific repoUrl
  const makeSessionWithRepo = (id: string, agentName: string, repoUrl: string): import("../hooks/useAllSessions").AgentSession => ({
    agentName,
    session: create(SessionSchema, {
      id,
      name: `session-${id}`,
      agentProfile: "default",
      state: "running",
      createdAt: "2024-01-01T00:00:00Z",
      agentPid: 1234,
      repoUrl,
      baseRef: "main",
      waitingForInput: false,
    }),
  });

  // AC#1: Only sessions belonging to the currently selected project are visible
  it("shows only sessions for the selected project (AC#1)", () => {
    const repoA = "https://github.com/owner/repo-a";
    const repoB = "https://github.com/owner/repo-b";
    const sessA = makeSessionWithRepo("sess-a1", "test-agent", repoA);
    const sessB = makeSessionWithRepo("sess-b1", "test-agent", repoB);

    const { getAllByTestId } = render(
      <MemoryRouter>
        <AgentManager
          sessions={[sessA, sessB]}
          sessionsLoaded={true}
          selectedProject={{ id: "proj-a", name: "Project A", repository: repoA }}
        />
      </MemoryRouter>,
    );

    // Only sessA should be rendered; sessB belongs to a different repo
    const sessionButtons = getAllByTestId("sidebar-session");
    expect(sessionButtons).toHaveLength(1);
    // The rendered button should correspond to sessA's session name
    expect(sessionButtons[0].textContent).toContain("sess-a1");
  });

  // AC#2: Switching projects filters session list to new project's sessions
  it("filters session list when switching between projects (AC#2)", async () => {
    const repoA = "https://github.com/owner/repo-a";
    const repoB = "https://github.com/owner/repo-b";
    const sessA1 = makeSessionWithRepo("sess-a1", "test-agent", repoA);
    const sessA2 = makeSessionWithRepo("sess-a2", "test-agent", repoA);
    const sessB1 = makeSessionWithRepo("sess-b1", "test-agent", repoB);

    let rerender!: ReturnType<typeof render>["rerender"];

    await act(async () => {
      ({ rerender } = render(
        <MemoryRouter>
          <AgentManager
            sessions={[sessA1, sessA2, sessB1]}
            sessionsLoaded={true}
            selectedProject={{ id: "proj-a", name: "Project A", repository: repoA }}
          />
        </MemoryRouter>,
      ));
    });

    // With project A selected, both A sessions should be shown
    expect(document.querySelectorAll('[data-testid="sidebar-session"]')).toHaveLength(2);

    // Switch to project B
    await act(async () => {
      rerender(
        <MemoryRouter>
          <AgentManager
            sessions={[sessA1, sessA2, sessB1]}
            sessionsLoaded={true}
            selectedProject={{ id: "proj-b", name: "Project B", repository: repoB }}
          />
        </MemoryRouter>,
      );
    });

    // Now only project B's session should be shown
    expect(document.querySelectorAll('[data-testid="sidebar-session"]')).toHaveLength(1);
  });

  // AC#3 + AC#4: Per-project open window state persisted independently; returning restores it
  it("restores per-project open windows independently and on project return (AC#3, AC#4)", async () => {
    const repoA = "https://github.com/owner/repo-a";
    const repoB = "https://github.com/owner/repo-b";
    const sessA = makeSessionWithRepo("sess-a1", "test-agent", repoA);
    const sessB = makeSessionWithRepo("sess-b1", "test-agent", repoB);
    const keyA = `test-agent:sess-a1`;
    const keyB = `test-agent:sess-b1`;

    // Pre-seed per-project open window state
    mockSessionStorage.setItem(`cadence_open_windows:proj-a`, JSON.stringify([keyA]));
    mockSessionStorage.setItem(`cadence_open_windows:proj-b`, JSON.stringify([keyB]));

    let rerender!: ReturnType<typeof render>["rerender"];

    // Mount with project A — initial restore should load keyA
    await act(async () => {
      ({ rerender } = render(
        <MemoryRouter>
          <AgentManager
            sessions={[sessA, sessB]}
            sessionsLoaded={true}
            selectedProject={{ id: "proj-a", name: "Project A", repository: repoA }}
          />
        </MemoryRouter>,
      ));
    });

    expect(capturedWindows.map((w) => w.key)).toContain(keyA);
    expect(capturedWindows.map((w) => w.key)).not.toContain(keyB);

    // Switch to project B — should restore keyB, clear keyA
    await act(async () => {
      rerender(
        <MemoryRouter>
          <AgentManager
            sessions={[sessA, sessB]}
            sessionsLoaded={true}
            selectedProject={{ id: "proj-b", name: "Project B", repository: repoB }}
          />
        </MemoryRouter>,
      );
    });

    expect(capturedWindows.map((w) => w.key)).toContain(keyB);
    expect(capturedWindows.map((w) => w.key)).not.toContain(keyA);

    // Switch back to project A — should restore keyA again (AC#4)
    await act(async () => {
      rerender(
        <MemoryRouter>
          <AgentManager
            sessions={[sessA, sessB]}
            sessionsLoaded={true}
            selectedProject={{ id: "proj-a", name: "Project A", repository: repoA }}
          />
        </MemoryRouter>,
      );
    });

    expect(capturedWindows.map((w) => w.key)).toContain(keyA);
    expect(capturedWindows.map((w) => w.key)).not.toContain(keyB);
  });

  // AC#3: Per-project minimized state persisted independently
  it("restores per-project minimized window state independently (AC#3)", async () => {
    const repoA = "https://github.com/owner/repo-a";
    const sessA = makeSessionWithRepo("sess-a1", "test-agent", repoA);
    const keyA = `test-agent:sess-a1`;

    // Pre-seed minimized state for project A
    mockSessionStorage.setItem(`cadence_minimized_windows:proj-a`, JSON.stringify([keyA]));

    let getAllByTestId!: ReturnType<typeof render>["getAllByTestId"];
    await act(async () => {
      ({ getAllByTestId } = render(
        <MemoryRouter>
          <AgentManager
            sessions={[sessA]}
            sessionsLoaded={true}
            selectedProject={{ id: "proj-a", name: "Project A", repository: repoA }}
          />
        </MemoryRouter>,
      ));
    });

    // The session button for sessA should have the minimized CSS class
    const sessionBtn = getAllByTestId("sidebar-session")[0];
    expect(sessionBtn.className).toContain("sidebarSessionMinimized");
  });

  // AC#5: Empty state shown when project has no sessions
  it("shows empty state message when selected project has no sessions (AC#5)", async () => {
    const { getByTestId } = render(
      <MemoryRouter>
        <AgentManager
          sessions={[]}
          sessionsLoaded={true}
          selectedProject={{ id: "proj-empty", name: "Empty Project", repository: "https://github.com/owner/empty" }}
        />
      </MemoryRouter>,
    );

    const tilingArea = getByTestId("tiling-area");
    expect(tilingArea.textContent).toContain("No sessions for");
  });

  it("killing a session from the sidebar closes its open window panel", async () => {
    const agentName = "test-agent";
    const sessionId = "sess-kill-1";
    const sessions = [makeSession(sessionId, agentName)];
    const key = `${agentName}:${sessionId}`;

    const { getAllByTestId, queryByTestId } = render(
      <MemoryRouter><AgentManager sessions={sessions} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

    // Open the window by clicking the session in the sidebar
    await act(async () => {
      fireEvent.click(getAllByTestId("sidebar-session")[0]);
    });
    expect(capturedWindows.map((w) => w.key)).toContain(key);
    expect(queryByTestId("tiling-layout")).toBeTruthy();

    // Kill the session from the sidebar
    mockDeleteSession.mockResolvedValueOnce(undefined);
    await act(async () => {
      fireEvent.click(getAllByTestId("sidebar-session-kill")[0]);
    });

    // Window should be removed from the tiling layout
    expect(capturedWindows.map((w) => w.key)).not.toContain(key);
  });

  // selectedProject → null: switching from a project to no project restores global state
  it("restores global window state when switching from a project to no project", async () => {
    const repoA = "https://github.com/owner/repo-a";
    const sessA = makeSessionWithRepo("sess-a1", "test-agent", repoA);
    const keyA = "test-agent:sess-a1";
    const keyGlobal = "test-agent:sess-global";
    const sessGlobal = makeSessionWithRepo("sess-global", "test-agent", "https://github.com/owner/other");

    // Pre-seed project-scoped key and global key
    mockSessionStorage.setItem(`cadence_open_windows:proj-a`, JSON.stringify([keyA]));
    mockSessionStorage.setItem(`cadence_open_windows`, JSON.stringify([keyGlobal]));

    let rerender!: ReturnType<typeof render>["rerender"];

    // Mount with project A — restores keyA
    await act(async () => {
      ({ rerender } = render(
        <MemoryRouter>
          <AgentManager
            sessions={[sessA, sessGlobal]}
            sessionsLoaded={true}
            selectedProject={{ id: "proj-a", name: "Project A", repository: repoA }}
          />
        </MemoryRouter>,
      ));
    });

    expect(capturedWindows.map((w) => w.key)).toContain(keyA);

    // Deselect project (null) — project-switch should restore global key
    await act(async () => {
      rerender(
        <MemoryRouter>
          <AgentManager
            sessions={[sessA, sessGlobal]}
            sessionsLoaded={true}
            selectedProject={null}
          />
        </MemoryRouter>,
      );
    });

    expect(capturedWindows.map((w) => w.key)).toContain(keyGlobal);
    expect(capturedWindows.map((w) => w.key)).not.toContain(keyA);
  });
});

describe("AgentManager — column controls (#703)", () => {
  beforeEach(() => {
    vi.stubGlobal("localStorage", makeSessionStorageMock());
    capturedColumns = undefined;
  });

  const renderManager = () =>
    render(
      <MemoryRouter><AgentManager sessions={[makeSession("s1", "a")]} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

  it("defaults to 2 columns with remove disabled", () => {
    const { getByLabelText } = renderManager();
    expect(capturedColumns).toBe(2);
    expect((getByLabelText("Remove column") as HTMLButtonElement).disabled).toBe(true);
    expect((getByLabelText("Add column") as HTMLButtonElement).disabled).toBe(false);
  });

  it("add increases and remove decreases the column count", () => {
    const { getByLabelText } = renderManager();
    fireEvent.click(getByLabelText("Add column"));
    expect(capturedColumns).toBe(3);
    fireEvent.click(getByLabelText("Add column"));
    expect(capturedColumns).toBe(4);
    fireEvent.click(getByLabelText("Remove column"));
    expect(capturedColumns).toBe(3);
  });

  it("disables add at the maximum of 6 columns", () => {
    const { getByLabelText } = renderManager();
    for (let i = 0; i < 10; i++) fireEvent.click(getByLabelText("Add column"));
    expect(capturedColumns).toBe(6);
    expect((getByLabelText("Add column") as HTMLButtonElement).disabled).toBe(true);
  });

  it("persists the column count in localStorage across remounts", () => {
    const first = renderManager();
    fireEvent.click(first.getByLabelText("Add column"));
    fireEvent.click(first.getByLabelText("Add column"));
    first.unmount();
    renderManager();
    expect(capturedColumns).toBe(4);
  });

  it("falls back to 2 for invalid stored values and clamps out-of-range ones", () => {
    localStorage.setItem("cadence_columns", "abc");
    const a = renderManager();
    expect(capturedColumns).toBe(2);
    a.unmount();
    localStorage.setItem("cadence_columns", "99");
    renderManager();
    expect(capturedColumns).toBe(6);
  });

  it("keeps a separate column count per project", () => {
    const project = (id: string) => ({ id, name: id, repository: "https://github.com/example/repo" }) as never;
    const ui = (id: string) => (
      <MemoryRouter><AgentManager sessions={[makeSession("s1", "a")]} sessionsLoaded={true} selectedProject={project(id)} /></MemoryRouter>
    );
    const { getByLabelText, rerender } = render(ui("p1"));
    fireEvent.click(getByLabelText("Add column"));
    expect(capturedColumns).toBe(3);
    rerender(ui("p2"));
    expect(capturedColumns).toBe(2);
    rerender(ui("p1"));
    expect(capturedColumns).toBe(3);
  });
});

describe("AgentManager — watcher launcher", () => {
  const repo = "https://github.com/owner/repo";
  const projectA = { id: "proj-a", name: "Project A", repository: repo };
  const projectB = { id: "proj-b", name: "Project B", repository: repo };

  beforeEach(() => {
    vi.mocked(useAgents).mockReturnValue({
      agents: [
        {
          name: "test-agent",
          profiles: { claude: { description: "", repo, type: "claude" } },
          status: "online",
          lastSeen: "2024-01-01T00:00:00Z",
        },
      ],
      loading: false,
    } as unknown as ReturnType<typeof useAgents>);
  });

  afterEach(() => {
    vi.mocked(useAgents).mockReset();
    vi.mocked(useAgents).mockImplementation(() => ({
      agents: [{ name: "test-agent", profiles: {}, status: "online", lastSeen: "2024-01-01T00:00:00Z" }],
      loading: false,
    }) as unknown as ReturnType<typeof useAgents>);
    mockCreateSession.mockReset();
  });

  const ui = (project: typeof projectA) => (
    <MemoryRouter><AgentManager sessions={[]} sessionsLoaded={true} selectedProject={project} /></MemoryRouter>
  );

  it("resets the watcher host selection to the default when the project changes", () => {
    const agent = (name: string) => ({
      name,
      profiles: { claude: { description: "", repo, type: "claude" } },
      status: "online",
      lastSeen: "2024-01-01T00:00:00Z",
    });
    vi.mocked(useAgents).mockReturnValue({
      agents: [agent("test-agent"), agent("other-agent")],
      loading: false,
    } as unknown as ReturnType<typeof useAgents>);
    const { getByTestId, rerender } = render(ui(projectA));
    const select = () => getByTestId("watcher-host-select") as HTMLSelectElement;
    expect(select().value).toBe("test-agent");
    fireEvent.change(select(), { target: { value: "other-agent" } });
    expect(select().value).toBe("other-agent");
    rerender(ui(projectB));
    expect(select().value).toBe("test-agent");
  });

  it("launches a watcher for the selected project and opens its window", async () => {
    const session = { id: "watch-1", name: "proj-a-lead-watcher" } as unknown as Session;
    mockCreateSession.mockResolvedValueOnce(session);
    const { getByTestId } = render(ui(projectA));
    expect(getByTestId("watcher-launcher")).toBeTruthy();
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "test-agent" } });
    await act(async () => {
      fireEvent.click(getByTestId("launch-lead-watch"));
    });
    expect(mockCreateSession).toHaveBeenCalledWith("test-agent", "claude", "proj-a-lead-watcher", [
      "/cadence:lead-watch",
    ]);
    expect(mockOptimisticAddSession).toHaveBeenCalledWith(session, "test-agent");
    expect(capturedWindows.some((w) => w.key === "test-agent:watch-1")).toBe(true);
  });
});

describe("AgentManager — resizable agent list (#866)", () => {
  const OriginalPointerEvent = window.PointerEvent;
  const originalInnerWidth = window.innerWidth;
  // Drag updates are coalesced to one per animation frame: queue frames and run them on demand.
  let frames: Map<number, FrameRequestCallback>;
  let nextFrameId: number;
  const flushFrames = () =>
    act(() => {
      const pending = [...frames.values()];
      frames.clear();
      pending.forEach((cb) => cb(performance.now()));
    });

  beforeEach(() => {
    vi.stubGlobal("localStorage", makeSessionStorageMock());
    frames = new Map();
    nextFrameId = 1;
    vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback) => {
      const id = nextFrameId++;
      frames.set(id, cb);
      return id;
    });
    vi.stubGlobal("cancelAnimationFrame", (id: number) => { frames.delete(id); });
    mockIsMobile.value = false;
    // jsdom's PointerEvent may not carry clientX/pointerId/button: use a MouseEvent-based one.
    class TestPointerEvent extends MouseEvent {
      pointerId: number;
      pointerType: string;
      constructor(type: string, init: PointerEventInit = {}) {
        super(type, init);
        this.pointerId = init.pointerId ?? 0;
        this.pointerType = init.pointerType ?? "mouse";
      }
    }
    Object.defineProperty(window, "PointerEvent", { configurable: true, writable: true, value: TestPointerEvent });
    Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: 1000 });
  });

  afterEach(() => {
    mockIsMobile.value = false;
    if (OriginalPointerEvent === undefined) {
      Reflect.deleteProperty(window, "PointerEvent");
    } else {
      Object.defineProperty(window, "PointerEvent", { configurable: true, writable: true, value: OriginalPointerEvent });
    }
    Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: originalInnerWidth });
    vi.unstubAllGlobals();
  });

  const renderManager = () =>
    render(
      <MemoryRouter><AgentManager sessions={[makeSession("s1", "a")]} sessionsLoaded={true} selectedProject={null} /></MemoryRouter>,
    );

  const sidebarOf = (r: ReturnType<typeof renderManager>) =>
    r.getByTestId("session-list").firstElementChild as HTMLElement;

  /** A pointer move, then the animation frame that applies it. */
  const move = (handle: HTMLElement, init: { clientX: number; pointerId: number; button: number }) => {
    fireEvent.pointerMove(handle, init);
    flushFrames();
  };

  const drag = (handle: HTMLElement, fromX: number, toX: number) => {
    fireEvent.pointerDown(handle, { clientX: fromX, pointerId: 1, button: 0 });
    move(handle, { clientX: toX, pointerId: 1, button: 0 });
  };

  it("renders at the default 220px width with an accessible separator", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    expect(sidebarOf(r).style.width).toBe("220px");
    expect(handle.getAttribute("role")).toBe("separator");
    expect(handle.getAttribute("aria-valuenow")).toBe("220");
    expect(handle.getAttribute("aria-valuemin")).toBe("180");
    expect(handle.getAttribute("aria-valuemax")).toBe("500");
  });

  it("dragging the handle resizes the sidebar and updates aria-valuenow", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    drag(handle, 220, 320);
    expect(sidebarOf(r).style.width).toBe("320px");
    expect(handle.getAttribute("aria-valuenow")).toBe("320");
    move(handle, { clientX: 270, pointerId: 1, button: 0 });
    expect(sidebarOf(r).style.width).toBe("270px");
    fireEvent.pointerUp(handle, { clientX: 270, pointerId: 1, button: 0 });
    expect(sidebarOf(r).style.width).toBe("270px");
  });

  it("clamps at the minimum when dragged far left", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    drag(handle, 220, -900);
    expect(sidebarOf(r).style.width).toBe("180px");
    expect(handle.getAttribute("aria-valuenow")).toBe("180");
  });

  it("clamps at half the viewport when dragged far right", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    drag(handle, 220, 5000);
    expect(sidebarOf(r).style.width).toBe("500px");
    expect(handle.getAttribute("aria-valuenow")).toBe("500");
  });

  it("ignores pointer moves without a drag, from other pointers, and non-primary buttons", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    move(handle, { clientX: 400, pointerId: 1, button: 0 });
    expect(sidebarOf(r).style.width).toBe("220px");
    fireEvent.pointerDown(handle, { clientX: 220, pointerId: 1, button: 0 });
    move(handle, { clientX: 400, pointerId: 2, button: 0 });
    expect(sidebarOf(r).style.width).toBe("220px");
    fireEvent.pointerUp(handle, { clientX: 220, pointerId: 1, button: 0 });
    fireEvent.pointerDown(handle, { clientX: 220, pointerId: 3, button: 2 });
    move(handle, { clientX: 400, pointerId: 3, button: 2 });
    expect(sidebarOf(r).style.width).toBe("220px");
  });

  it("has the resizing class during the drag and removes it after pointerUp", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    expect(sidebarOf(r).className).not.toContain("resizing");
    fireEvent.pointerDown(handle, { clientX: 220, pointerId: 1, button: 0 });
    expect(sidebarOf(r).className).toContain("resizing");
    move(handle, { clientX: 260, pointerId: 1, button: 0 });
    expect(sidebarOf(r).className).toContain("resizing");
    fireEvent.pointerUp(handle, { clientX: 260, pointerId: 1, button: 0 });
    expect(sidebarOf(r).className).not.toContain("resizing");
    // moves after release no longer resize
    move(handle, { clientX: 400, pointerId: 1, button: 0 });
    expect(sidebarOf(r).style.width).toBe("260px");
  });

  it("removes the resizing class on pointerCancel", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 220, pointerId: 1, button: 0 });
    expect(sidebarOf(r).className).toContain("resizing");
    fireEvent.pointerCancel(handle, { pointerId: 1 });
    expect(sidebarOf(r).className).not.toContain("resizing");
  });

  it("saves the width to localStorage and restores it after a remount", () => {
    const first = renderManager();
    drag(first.getByTestId("sidebar-resize-handle"), 220, 300);
    fireEvent.pointerUp(first.getByTestId("sidebar-resize-handle"), { clientX: 300, pointerId: 1, button: 0 });
    expect(localStorage.getItem("cadence_sidebar_width")).toBe("300");
    first.unmount();
    const second = renderManager();
    expect(sidebarOf(second).style.width).toBe("300px");
    expect(second.getByTestId("sidebar-resize-handle").getAttribute("aria-valuenow")).toBe("300");
  });

  it.each(["abc", "-5", "0", ""])("falls back to 220 for invalid stored value %j", (stored) => {
    localStorage.setItem("cadence_sidebar_width", stored);
    const r = renderManager();
    expect(sidebarOf(r).style.width).toBe("220px");
  });

  it("clamps an out-of-range stored width to the allowed range", () => {
    localStorage.setItem("cadence_sidebar_width", "5000");
    const big = renderManager();
    expect(sidebarOf(big).style.width).toBe("500px");
    big.unmount();
    localStorage.setItem("cadence_sidebar_width", "50");
    const small = renderManager();
    expect(sidebarOf(small).style.width).toBe("180px");
  });

  it("keyboard: arrows move by 10px, Shift by 50px, Home and End go to the limits", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    fireEvent.keyDown(handle, { key: "ArrowRight" });
    expect(sidebarOf(r).style.width).toBe("230px");
    fireEvent.keyDown(handle, { key: "ArrowLeft" });
    fireEvent.keyDown(handle, { key: "ArrowLeft" });
    expect(sidebarOf(r).style.width).toBe("210px");
    fireEvent.keyDown(handle, { key: "ArrowRight", shiftKey: true });
    expect(sidebarOf(r).style.width).toBe("260px");
    fireEvent.keyDown(handle, { key: "ArrowLeft", shiftKey: true });
    expect(sidebarOf(r).style.width).toBe("210px");
    fireEvent.keyDown(handle, { key: "End" });
    expect(sidebarOf(r).style.width).toBe("500px");
    expect(handle.getAttribute("aria-valuenow")).toBe("500");
    fireEvent.keyDown(handle, { key: "ArrowRight" });
    expect(sidebarOf(r).style.width).toBe("500px");
    fireEvent.keyDown(handle, { key: "Home" });
    expect(sidebarOf(r).style.width).toBe("180px");
    fireEvent.keyDown(handle, { key: "ArrowLeft", shiftKey: true });
    expect(sidebarOf(r).style.width).toBe("180px");
    expect(localStorage.getItem("cadence_sidebar_width")).toBe("180");
  });

  it("keyboard: other keys do not resize", () => {
    const r = renderManager();
    fireEvent.keyDown(r.getByTestId("sidebar-resize-handle"), { key: "a" });
    expect(sidebarOf(r).style.width).toBe("220px");
    expect(localStorage.getItem("cadence_sidebar_width")).toBeNull();
  });

  it("double-click resets to 220 and clears the stored width", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    fireEvent.keyDown(handle, { key: "End" });
    expect(sidebarOf(r).style.width).toBe("500px");
    expect(localStorage.getItem("cadence_sidebar_width")).toBe("500");
    fireEvent.doubleClick(handle);
    expect(sidebarOf(r).style.width).toBe("220px");
    expect(handle.getAttribute("aria-valuenow")).toBe("220");
    expect(localStorage.getItem("cadence_sidebar_width")).toBeNull();
    r.unmount();
    expect(sidebarOf(renderManager()).style.width).toBe("220px");
  });

  it("collapse removes the handle and inline width; expand restores the custom width", () => {
    const r = renderManager();
    fireEvent.keyDown(r.getByTestId("sidebar-resize-handle"), { key: "ArrowRight", shiftKey: true });
    expect(sidebarOf(r).style.width).toBe("270px");
    fireEvent.click(r.getByTestId("sidebar-toggle"));
    expect(r.queryByTestId("sidebar-resize-handle")).toBeNull();
    expect(sidebarOf(r).style.width).toBe("");
    fireEvent.click(r.getByTestId("sidebar-toggle"));
    expect(r.getByTestId("sidebar-resize-handle")).toBeTruthy();
    expect(sidebarOf(r).style.width).toBe("270px");
  });

  it("shrinks the displayed width when the window narrows, without overwriting the saved one", () => {
    const r = renderManager();
    fireEvent.keyDown(r.getByTestId("sidebar-resize-handle"), { key: "End" });
    expect(sidebarOf(r).style.width).toBe("500px");
    act(() => {
      (window as unknown as { innerWidth: number }).innerWidth = 600;
      window.dispatchEvent(new Event("resize"));
    });
    expect(sidebarOf(r).style.width).toBe("300px");
    expect(localStorage.getItem("cadence_sidebar_width")).toBe("500");
  });

  it("handle is labelled and focusable", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    expect(handle.getAttribute("aria-label")).toBe("Resize agent list");
    expect(handle.tabIndex).toBe(0);
    handle.focus();
    expect(document.activeElement).toBe(handle);
  });

  it("resizes with a touch pointer", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 220, pointerId: 7, button: 0, pointerType: "touch" });
    fireEvent.pointerMove(handle, { clientX: 300, pointerId: 7, button: 0, pointerType: "touch" });
    flushFrames();
    expect(sidebarOf(r).style.width).toBe("300px");
  });

  it("does not write localStorage mid-drag, only at pointerUp", () => {
    localStorage.setItem("cadence_sidebar_width", "250");
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 250, pointerId: 1, button: 0 });
    move(handle, { clientX: 290, pointerId: 1, button: 0 });
    move(handle, { clientX: 330, pointerId: 1, button: 0 });
    expect(sidebarOf(r).style.width).toBe("330px");
    expect(localStorage.getItem("cadence_sidebar_width")).toBe("250");
    fireEvent.pointerUp(handle, { clientX: 330, pointerId: 1, button: 0 });
    expect(localStorage.getItem("cadence_sidebar_width")).toBe("330");
  });

  it("does not write localStorage for a click without a move", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 220, pointerId: 1, button: 0 });
    fireEvent.pointerUp(handle, { clientX: 220, pointerId: 1, button: 0 });
    expect(localStorage.getItem("cadence_sidebar_width")).toBeNull();
  });

  it("applies and saves the last width when pointerUp comes before the frame", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 220, pointerId: 1, button: 0 });
    fireEvent.pointerMove(handle, { clientX: 320, pointerId: 1, button: 0 });
    fireEvent.pointerUp(handle, { clientX: 320, pointerId: 1, button: 0 });
    expect(sidebarOf(r).style.width).toBe("320px");
    expect(localStorage.getItem("cadence_sidebar_width")).toBe("320");
  });

  it("coalesces several moves in one frame to the last width", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 220, pointerId: 1, button: 0 });
    fireEvent.pointerMove(handle, { clientX: 240, pointerId: 1, button: 0 });
    fireEvent.pointerMove(handle, { clientX: 280, pointerId: 1, button: 0 });
    expect(sidebarOf(r).style.width).toBe("220px");
    flushFrames();
    expect(sidebarOf(r).style.width).toBe("280px");
  });

  it.each(["altKey", "ctrlKey", "metaKey"])("%s+ArrowRight does not resize and is not prevented", (mod) => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    const notPrevented = fireEvent.keyDown(handle, { key: "ArrowRight", [mod]: true });
    expect(notPrevented).toBe(true);
    expect(sidebarOf(r).style.width).toBe("220px");
    expect(localStorage.getItem("cadence_sidebar_width")).toBeNull();
  });

  it("collapsing mid-drag clears resizing and saves the width reached", () => {
    const r = renderManager();
    const handle = r.getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 220, pointerId: 1, button: 0 });
    move(handle, { clientX: 300, pointerId: 1, button: 0 });
    expect(sidebarOf(r).className).toContain("resizing");
    fireEvent.click(r.getByTestId("sidebar-toggle"));
    expect(localStorage.getItem("cadence_sidebar_width")).toBe("300");
    fireEvent.click(r.getByTestId("sidebar-toggle"));
    expect(sidebarOf(r).className).not.toContain("resizing");
    expect(sidebarOf(r).style.width).toBe("300px");
  });

  it("on mobile there is no handle and no inline width", () => {
    mockIsMobile.value = true;
    localStorage.setItem("cadence_sidebar_width", "300");
    const r = renderManager();
    expect(r.queryByTestId("sidebar-resize-handle")).toBeNull();
    expect(sidebarOf(r).style.width).toBe("");
  });
});
