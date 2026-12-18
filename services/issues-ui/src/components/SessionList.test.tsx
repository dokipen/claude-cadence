// @vitest-environment jsdom
import React from "react";
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, fireEvent, cleanup, act } from "@testing-library/react";
import { create } from "@bufbuild/protobuf";
import { AgentSchema, SessionSchema } from "../gen/hub/v1/hub_pb";
import { SessionList } from "./SessionList";
import claudeLogo from "../assets/harness/claude.svg";
import antigravityLogo from "../assets/harness/antigravity.svg";
import type { Agent, AgentStatus } from "../types";
import type { AgentSession } from "../hooks/useAllSessions";

// Mock CSS modules
vi.mock("../styles/agents.module.css", () => ({ default: {} }));

// Mock agentHubClient so button tests don't need a real WebSocket
vi.mock("../api/agentHubClient", () => ({
  deleteSession: vi.fn().mockResolvedValue(undefined),
  sendSessionInput: vi.fn().mockResolvedValue(undefined),
}));

// Mock SessionOutputTooltip so tests don't need xterm/WebSocket setup
vi.mock("./SessionOutputTooltip", () => ({
  SessionOutputTooltip: ({ children, session }: { children: React.ReactNode; session: { sessionId: string } }) => (
    <div data-testid="session-output-tooltip-wrapper" data-session-id={session.sessionId}>{children}</div>
  ),
}));

// Ticket state lookups go through the GraphQL client (batched in useTicketStates)
const mockRequest = vi.fn();
vi.mock("../api/client", () => ({
  getClient: () => ({ request: mockRequest }),
}));
// Stable logout: a new function per render would re-run usePollingQuery's effect.
const mockAuth = { logout: () => {} };
vi.mock("../auth/AuthContext", () => ({
  useAuth: () => mockAuth,
}));
vi.mock("../hooks/usePageVisibility", () => ({
  usePageVisibility: () => false,
}));

beforeEach(() => {
  mockRequest.mockReset();
  mockRequest.mockResolvedValue({});
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const makeAgent = (name: string, status: AgentStatus = "online"): Agent =>
  create(AgentSchema, {
    name,
    profiles: {},
    status,
    lastSeen: "2024-01-01T00:00:00Z",
  }) as unknown as Agent;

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

const defaultProps = {
  agents: [],
  sessions: [],
  openKeys: new Set<string>(),
  minimizedKeys: new Set<string>(),
  onSessionClick: vi.fn(),
  isCollapsed: false,
  onToggle: vi.fn(),
};

describe("SessionList", () => {
  it("renders toggle button with data-testid='sidebar-toggle'", () => {
    const { getByTestId } = render(<SessionList {...defaultProps} />);
    expect(getByTestId("sidebar-toggle")).toBeTruthy();
  });

  it("toggle button has aria-expanded='true' when isCollapsed=false", () => {
    const { getByTestId } = render(<SessionList {...defaultProps} isCollapsed={false} />);
    const btn = getByTestId("sidebar-toggle");
    expect(btn.getAttribute("aria-expanded")).toBe("true");
  });

  it("toggle button has aria-expanded='false' when isCollapsed=true", () => {
    const { getByTestId } = render(<SessionList {...defaultProps} isCollapsed={true} />);
    const btn = getByTestId("sidebar-toggle");
    expect(btn.getAttribute("aria-expanded")).toBe("false");
  });

  it("session list content is visible when isCollapsed=false", () => {
    const agents = [makeAgent("my-agent")];
    const { getByText } = render(
      <SessionList {...defaultProps} agents={agents} isCollapsed={false} />,
    );
    expect(getByText("Agents")).toBeTruthy();
    expect(getByText("my-agent")).toBeTruthy();
  });

  it("session list content is hidden when isCollapsed=true", () => {
    const agents = [makeAgent("my-agent")];
    const { getByText } = render(
      <SessionList {...defaultProps} agents={agents} isCollapsed={true} />,
    );
    // Content stays in DOM but is aria-hidden and inert (CSS-based visibility)
    const heading = getByText("Agents");
    const contentWrapper = heading.closest('[aria-hidden="true"]');
    expect(contentWrapper).not.toBeNull();
    expect(contentWrapper?.hasAttribute("inert")).toBe(true);
    expect(getByText("my-agent")).toBeTruthy();
  });

  it("agent name carries the full name as a tooltip", () => {
    const longAgent = "a-very-long-agent-host-name-that-gets-truncated";
    const { getByText } = render(
      <SessionList {...defaultProps} agents={[makeAgent(longAgent)]} />,
    );
    expect(getByText(longAgent).getAttribute("title")).toBe(longAgent);
  });

  it("session row tooltip holds the full session name, and the name span adds no title that would shadow it", () => {
    const agents = [makeAgent("agent-1")];
    const sessions = [makeSession("long-session-name-for-tooltip", "agent-1")];
    const { getByTestId, getByText } = render(
      <SessionList {...defaultProps} agents={agents} sessions={sessions} />,
    );
    expect(getByTestId("sidebar-session").getAttribute("title")).toBe(
      "session-long-session-name-for-tooltip (running)",
    );
    expect(getByText("session-long-session-name-for-tooltip").hasAttribute("title")).toBe(false);
  });

  it("clicking toggle button calls onToggle callback", () => {
    const onToggle = vi.fn();
    const { getByTestId } = render(<SessionList {...defaultProps} onToggle={onToggle} />);
    fireEvent.click(getByTestId("sidebar-toggle"));
    expect(onToggle).toHaveBeenCalledTimes(1);
  });

  it("renders agents in alphabetical order regardless of input order", () => {
    const agents = [
      makeAgent("zebra-agent"),
      makeAgent("mango-agent"),
      makeAgent("alpha-agent"),
    ];
    const { getAllByTestId } = render(
      <SessionList {...defaultProps} agents={agents} isCollapsed={false} />,
    );
    const rendered = getAllByTestId("sidebar-agent").map((el) => el.textContent);
    expect(rendered[0]).toContain("alpha-agent");
    expect(rendered[1]).toContain("mango-agent");
    expect(rendered[2]).toContain("zebra-agent");
  });

  it("maintains alphabetical order when agent array is re-rendered with different input order", () => {
    const initialAgents = [
      makeAgent("zebra-agent"),
      makeAgent("mango-agent"),
      makeAgent("alpha-agent"),
    ];
    const { getAllByTestId, rerender } = render(
      <SessionList {...defaultProps} agents={initialAgents} isCollapsed={false} />,
    );

    // Simulate a poll returning agents in a different order
    const reorderedAgents = [
      makeAgent("mango-agent"),
      makeAgent("alpha-agent"),
      makeAgent("zebra-agent"),
    ];
    rerender(
      <SessionList {...defaultProps} agents={reorderedAgents} isCollapsed={false} />,
    );

    const rendered = getAllByTestId("sidebar-agent").map((el) => el.textContent);
    expect(rendered[0]).toContain("alpha-agent");
    expect(rendered[1]).toContain("mango-agent");
    expect(rendered[2]).toContain("zebra-agent");
  });

  it("renders sessions for a given agent", () => {
    const agents = [makeAgent("my-agent")];
    const sessions = [makeSession("s1", "my-agent")];
    const { getByText } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={sessions}
        isCollapsed={false}
      />,
    );
    expect(getByText("session-s1")).toBeTruthy();
  });

  it("destroying session shows ● icon (not ○)", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "destroying";
    const { getByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={[session]}
        isCollapsed={false}
      />,
    );
    const btn = getByTestId("sidebar-session");
    expect(btn.textContent).toContain("●");
    expect(btn.textContent).not.toContain("○");
  });

  it("waitingForInput=true takes precedence over state=destroying: shows ◉ not ●", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "destroying";
    session.session.waitingForInput = true;
    const { getByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={[session]}
        isCollapsed={false}
      />,
    );
    const btn = getByTestId("sidebar-session");
    expect(btn.textContent).toContain("◉");
    expect(btn.textContent).not.toContain("●");
  });

  it("stopped session shows ○ icon while destroying session shows ●", () => {
    const agents = [makeAgent("my-agent")];
    const destroyingSession = makeSession("s2", "my-agent");
    destroyingSession.session.state = "destroying";

    const stoppedSession = makeSession("s3", "my-agent");
    stoppedSession.session.state = "stopped";

    const { getAllByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={[destroyingSession, stoppedSession]}
        isCollapsed={false}
      />,
    );

    const btns = getAllByTestId("sidebar-session");
    const destroyingBtn = btns.find((b) => b.getAttribute("title")?.includes("destroying"));
    const stoppedBtn = btns.find((b) => b.getAttribute("title")?.includes("stopped"));

    expect(destroyingBtn).toBeTruthy();
    expect(stoppedBtn).toBeTruthy();
    expect(destroyingBtn?.textContent).toContain("●");
    expect(stoppedBtn?.textContent).toContain("○");
  });

  it("strips CUID project prefix from session name display", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    // 25-char CUID + "-" + session name
    session.session.name = "cmmryin270000ny01dc2msx3t-lead-42";
    const { getByText, queryByText } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={[session]}
        isCollapsed={false}
      />,
    );
    expect(getByText("lead-42")).toBeTruthy();
    expect(queryByText("cmmryin270000ny01dc2msx3t-lead-42")).toBeNull();
  });

  it("displays session name as-is when there is no CUID prefix", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.name = "lead-42";
    const { getByText } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={[session]}
        isCollapsed={false}
      />,
    );
    expect(getByText("lead-42")).toBeTruthy();
  });

  it("running session is wrapped with SessionOutputTooltip", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "running";
    const { getByTestId } = render(
      <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
    );
    expect(getByTestId("session-output-tooltip-wrapper")).toBeTruthy();
    expect(getByTestId("session-output-tooltip-wrapper").getAttribute("data-session-id")).toBe("s1");
  });

  it("creating session is wrapped with SessionOutputTooltip", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "creating";
    const { getByTestId } = render(
      <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
    );
    expect(getByTestId("session-output-tooltip-wrapper")).toBeTruthy();
  });

  it("destroying session is wrapped with SessionOutputTooltip", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "destroying";
    const { getByTestId } = render(
      <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
    );
    expect(getByTestId("session-output-tooltip-wrapper")).toBeTruthy();
  });

  it("stopped session is not wrapped with SessionOutputTooltip", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "stopped";
    const { queryByTestId } = render(
      <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
    );
    expect(queryByTestId("session-output-tooltip-wrapper")).toBeNull();
  });

  it("error session is not wrapped with SessionOutputTooltip", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "error";
    const { queryByTestId } = render(
      <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
    );
    expect(queryByTestId("session-output-tooltip-wrapper")).toBeNull();
  });

  it("displays full name when string is exactly 26 chars (no session name after prefix)", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    // Exactly 26 chars: 25-char CUID + "-" with nothing after — not long enough to strip
    session.session.name = "cmmryin270000ny01dc2msx3t-";
    const { getByText } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={[session]}
        isCollapsed={false}
      />,
    );
    expect(getByText("cmmryin270000ny01dc2msx3t-")).toBeTruthy();
  });

  it("inert is removed from content after collapse then expand (bug repro: transitionend never fires in jsdom)", () => {
    const onSessionClick = vi.fn();
    const agents = [makeAgent("my-agent")];
    const sessions = [makeSession("s1", "my-agent")];

    const { rerender, getByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={sessions}
        onSessionClick={onSessionClick}
        isCollapsed={false}
      />,
    );

    // Collapse: useEffect sets inert immediately
    rerender(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={sessions}
        onSessionClick={onSessionClick}
        isCollapsed={true}
      />,
    );

    // Expand: useEffect registers a transitionend listener with { once: true }
    // In jsdom, CSS transitions never fire, so transitionend never fires,
    // which means inert is never removed — this is the bug.
    rerender(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={sessions}
        onSessionClick={onSessionClick}
        isCollapsed={false}
      />,
    );

    // Find the content wrapper div (the one that has/had aria-hidden and inert)
    const sessionList = getByTestId("session-list");
    // The contentRef div is the direct child of sidebarRef div, which is the first
    // child of the sidebarWrapper. We query for any element with inert still set.
    const inertEl = sessionList.querySelector("[inert]");
    // After expanding, inert should be gone — but the bug leaves it set permanently
    // because transitionend never fires in jsdom.
    expect(inertEl).toBeNull();

    // Also verify that clicking the session button calls onSessionClick
    const sessionBtn = getByTestId("sidebar-session");
    fireEvent.click(sessionBtn);
    expect(onSessionClick).toHaveBeenCalledTimes(1);
  });

  describe("status display states (data-status)", () => {
    it("destroying session has data-status='closing' regardless of waitingForInput", () => {
      const agents = [makeAgent("my-agent")];
      const session = makeSession("s1", "my-agent");
      session.session.state = "destroying";
      session.session.waitingForInput = true;
      const { getByTestId } = render(
        <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
      );
      expect(getByTestId("sidebar-session").getAttribute("data-status")).toBe("closing");
    });

    it("open panel session has data-status='open' even when waitingForInput=true", () => {
      const agents = [makeAgent("my-agent")];
      const session = makeSession("s1", "my-agent");
      session.session.state = "running";
      session.session.waitingForInput = true;
      const key = "my-agent:s1";
      const { getByTestId } = render(
        <SessionList
          {...defaultProps}
          agents={agents}
          sessions={[session]}
          openKeys={new Set([key])}
          isCollapsed={false}
        />,
      );
      expect(getByTestId("sidebar-session").getAttribute("data-status")).toBe("open");
    });

    it("running session with closed panel and waitingForInput=true has data-status='waiting'", () => {
      const agents = [makeAgent("my-agent")];
      const session = makeSession("s1", "my-agent");
      session.session.state = "running";
      session.session.waitingForInput = true;
      const { getByTestId } = render(
        <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
      );
      expect(getByTestId("sidebar-session").getAttribute("data-status")).toBe("waiting");
    });

    it("running session with closed panel and waitingForInput=false has data-status='closed'", () => {
      const agents = [makeAgent("my-agent")];
      const session = makeSession("s1", "my-agent");
      session.session.state = "running";
      session.session.waitingForInput = false;
      const { getByTestId } = render(
        <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
      );
      expect(getByTestId("sidebar-session").getAttribute("data-status")).toBe("closed");
    });

    it("stopped session has data-status='stopped'", () => {
      const agents = [makeAgent("my-agent")];
      const session = makeSession("s1", "my-agent");
      session.session.state = "stopped";
      session.session.waitingForInput = false;
      const { getByTestId } = render(
        <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
      );
      expect(getByTestId("sidebar-session").getAttribute("data-status")).toBe("stopped");
    });

    it("creating session has data-status='creating'", () => {
      const agents = [makeAgent("my-agent")];
      const session = makeSession("s1", "my-agent");
      session.session.state = "creating";
      session.session.waitingForInput = false;
      const { getByTestId } = render(
        <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
      );
      expect(getByTestId("sidebar-session").getAttribute("data-status")).toBe("creating");
    });

    it("destroying session with waitingForInput=false has data-status='closing'", () => {
      const agents = [makeAgent("my-agent")];
      const session = makeSession("s1", "my-agent");
      session.session.state = "destroying";
      session.session.waitingForInput = false;
      const { getByTestId } = render(
        <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
      );
      expect(getByTestId("sidebar-session").getAttribute("data-status")).toBe("closing");
    });

    it("destroying session with open panel has data-status='closing' (closing beats open)", () => {
      const agents = [makeAgent("my-agent")];
      const session = makeSession("s1", "my-agent");
      session.session.state = "destroying";
      const key = "my-agent:s1";
      const { getByTestId } = render(
        <SessionList
          {...defaultProps}
          agents={agents}
          sessions={[session]}
          openKeys={new Set([key])}
          isCollapsed={false}
        />,
      );
      expect(getByTestId("sidebar-session").getAttribute("data-status")).toBe("closing");
    });
  });

  it("kill button is present for a running session", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "running";
    const { getByTestId } = render(
      <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
    );
    expect(getByTestId("sidebar-session-kill")).toBeTruthy();
  });

  it("kill button is absent for a stopped session", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "stopped";
    const { queryByTestId } = render(
      <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
    );
    expect(queryByTestId("sidebar-session-kill")).toBeNull();
  });

  it("clicking kill button calls deleteSession and stops event propagation", async () => {
    const { deleteSession } = await import("../api/agentHubClient");
    const onSessionClick = vi.fn();
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "running";
    const { getByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={[session]}
        onSessionClick={onSessionClick}
        isCollapsed={false}
      />,
    );
    fireEvent.click(getByTestId("sidebar-session-kill"));
    expect(deleteSession).toHaveBeenCalledWith("my-agent", "s1");
    expect(onSessionClick).not.toHaveBeenCalled();
  });

  it("pressing Esc on an open session calls onSessionClick", () => {
    const onSessionClick = vi.fn();
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    const key = `my-agent:s1`;
    const { getByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={[session]}
        openKeys={new Set([key])}
        onSessionClick={onSessionClick}
        isCollapsed={false}
      />,
    );
    fireEvent.keyDown(getByTestId("sidebar-session"), { key: "Escape" });
    expect(onSessionClick).toHaveBeenCalledTimes(1);
  });

  it("pressing Esc on a minimized session calls onSessionClick", () => {
    const onSessionClick = vi.fn();
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    const key = `my-agent:s1`;
    const { getByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={[session]}
        minimizedKeys={new Set([key])}
        onSessionClick={onSessionClick}
        isCollapsed={false}
      />,
    );
    fireEvent.keyDown(getByTestId("sidebar-session"), { key: "Escape" });
    expect(onSessionClick).toHaveBeenCalledTimes(1);
  });

  it("pressing Esc on a session that is neither open nor minimized does not call onSessionClick", () => {
    const onSessionClick = vi.fn();
    const agents = [makeAgent("my-agent")];
    const sessions = [makeSession("s1", "my-agent")];
    const { getByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={sessions}
        onSessionClick={onSessionClick}
        isCollapsed={false}
      />,
    );
    fireEvent.keyDown(getByTestId("sidebar-session"), { key: "Escape" });
    expect(onSessionClick).not.toHaveBeenCalled();
  });

  it("return button is present for a running session", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "running";
    const { getByTestId } = render(
      <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
    );
    expect(getByTestId("sidebar-session-return")).toBeTruthy();
  });

  it("esc button is present for a running session", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "running";
    const { getByTestId } = render(
      <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
    );
    expect(getByTestId("sidebar-session-esc")).toBeTruthy();
  });

  it("return button is absent for a stopped session", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "stopped";
    const { queryByTestId } = render(
      <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
    );
    expect(queryByTestId("sidebar-session-return")).toBeNull();
  });

  it("esc button is absent for a stopped session", () => {
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "stopped";
    const { queryByTestId } = render(
      <SessionList {...defaultProps} agents={agents} sessions={[session]} isCollapsed={false} />,
    );
    expect(queryByTestId("sidebar-session-esc")).toBeNull();
  });

  it("clicking return button calls sendSessionInput with carriage return and stops propagation", async () => {
    const { sendSessionInput } = await import("../api/agentHubClient");
    const onSessionClick = vi.fn();
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "running";
    const { getByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={[session]}
        onSessionClick={onSessionClick}
        isCollapsed={false}
      />,
    );
    fireEvent.click(getByTestId("sidebar-session-return"));
    expect(sendSessionInput).toHaveBeenCalledWith("my-agent", "s1", "\r");
    expect(onSessionClick).not.toHaveBeenCalled();
  });

  it("clicking esc button calls sendSessionInput with escape character and stops propagation", async () => {
    const { sendSessionInput } = await import("../api/agentHubClient");
    const onSessionClick = vi.fn();
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "running";
    const { getByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={[session]}
        onSessionClick={onSessionClick}
        isCollapsed={false}
      />,
    );
    fireEvent.click(getByTestId("sidebar-session-esc"));
    expect(sendSessionInput).toHaveBeenCalledWith("my-agent", "s1", "\x1b");
    expect(onSessionClick).not.toHaveBeenCalled();
  });

  it("clicking kill button calls onKill with session key after successful deletion", async () => {
    const { deleteSession } = await import("../api/agentHubClient");
    (deleteSession as ReturnType<typeof vi.fn>).mockResolvedValueOnce(undefined);
    const onKill = vi.fn();
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "running";
    const { getByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={[session]}
        onKill={onKill}
        isCollapsed={false}
      />,
    );
    await act(async () => {
      fireEvent.click(getByTestId("sidebar-session-kill"));
    });
    expect(onKill).toHaveBeenCalledWith("my-agent:s1");
  });

  it("does not call onKill when deleteSession fails", async () => {
    const { deleteSession } = await import("../api/agentHubClient");
    (deleteSession as ReturnType<typeof vi.fn>).mockRejectedValueOnce(new Error("network error"));
    const onKill = vi.fn();
    const agents = [makeAgent("my-agent")];
    const session = makeSession("s1", "my-agent");
    session.session.state = "running";
    const { getByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={agents}
        sessions={[session]}
        onKill={onKill}
        isCollapsed={false}
      />,
    );
    await act(async () => {
      fireEvent.click(getByTestId("sidebar-session-kill"));
    });
    expect(onKill).not.toHaveBeenCalled();
  });

  it("renders children (slot content) inside the sidebar content", () => {
    const { getByTestId } = render(
      <SessionList {...defaultProps}>
        <div data-testid="slot-content">slot</div>
      </SessionList>,
    );
    const slot = getByTestId("slot-content");
    expect(slot.closest("[aria-hidden]")?.getAttribute("aria-hidden")).toBe("false");
  });

  it("slot content sits inside the inert content when collapsed", () => {
    const { getByTestId } = render(
      <SessionList {...defaultProps} isCollapsed={true}>
        <div data-testid="slot-content">slot</div>
      </SessionList>,
    );
    const container = getByTestId("slot-content").closest("[aria-hidden]");
    expect(container?.getAttribute("aria-hidden")).toBe("true");
    expect(container?.hasAttribute("inert")).toBe(true);
  });

  // The "lost LAN" badge (#835) was removed (#853): surviving sessions keep
  // Local Network access with a signed agentd.
  it("shows no lost-LAN badge even when staleNetwork is true", () => {
    const s = makeSession("stale-1", "agent-a");
    s.session.staleNetwork = true;
    const { queryByText, getAllByTestId } = render(
      <SessionList {...defaultProps} agents={[makeAgent("agent-a")]} sessions={[s]} />,
    );
    expect(getAllByTestId("sidebar-session")).toHaveLength(1);
    expect(queryByText("lost LAN")).toBeNull();
  });
});

describe("SessionList ticket state icon", () => {
  const PROJECT = "cmmryin270000ny01dc2msx3t";
  const named = (id: string, name: string): AgentSession => {
    const s = makeSession(id, "agent-a");
    s.session.name = name;
    return s;
  };

  afterEach(() => {
    vi.useRealTimers();
  });

  it("shows the ticket's state on a row with a ticket and none on a row without", async () => {
    mockRequest.mockResolvedValue({ t0: { state: "IN_PROGRESS" } });
    const { getAllByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={[makeAgent("agent-a")]}
        sessions={[named("s1", `${PROJECT}-lead-865`), named("s2", "refine-all-abc")]}
      />,
    );
    await act(async () => {});

    const rows = getAllByTestId("sidebar-session");
    const icon = rows[0].querySelector('[data-testid="ticket-state-icon"]');
    expect(icon?.getAttribute("data-state")).toBe("IN_PROGRESS");
    expect(icon?.getAttribute("aria-label")).toBe("Ticket state: In Progress");
    expect(rows[1].querySelector('[data-testid="ticket-state-icon"]')).toBeNull();
    // One lookup for the row with a ticket, by the prefixed project id.
    expect(mockRequest).toHaveBeenCalledTimes(1);
    expect(mockRequest.mock.calls[0][1]).toEqual({ p0: PROJECT, n0: 865 });
  });

  it("puts the icon before the name, outside the truncated name span", async () => {
    mockRequest.mockResolvedValue({ t0: { state: "REFINED" } });
    const { getByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={[makeAgent("agent-a")]}
        sessions={[named("s1", `${PROJECT}-lead-865`)]}
      />,
    );
    await act(async () => {});
    const icon = getByTestId("ticket-state-icon");
    const name = getByTestId("sidebar-session-name");
    expect(name.contains(icon)).toBe(false);
    expect(icon.compareDocumentPosition(name) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("uses the selected project for a session name without a project prefix", async () => {
    mockRequest.mockResolvedValue({ t0: { state: "BACKLOG" } });
    render(
      <SessionList
        {...defaultProps}
        projectId={PROJECT}
        agents={[makeAgent("agent-a")]}
        sessions={[named("s1", "refine-42")]}
      />,
    );
    await act(async () => {});
    expect(mockRequest.mock.calls[0][1]).toEqual({ p0: PROJECT, n0: 42 });
  });

  it("batches every row's ticket into one request", async () => {
    mockRequest.mockResolvedValue({ t0: { state: "CLOSED" }, t1: { state: "IN_PROGRESS" } });
    const { getAllByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={[makeAgent("agent-a")]}
        sessions={[named("s1", `${PROJECT}-lead-2`), named("s2", `${PROJECT}-refine-10`)]}
      />,
    );
    await act(async () => {});
    expect(mockRequest).toHaveBeenCalledTimes(1);
    const states = getAllByTestId("ticket-state-icon").map((el) => el.getAttribute("data-state"));
    // Keys sort as strings: ":10" before ":2"
    expect(states).toEqual(["IN_PROGRESS", "CLOSED"]);
  });

  it("updates the icon when the ticket's state changes", async () => {
    vi.useFakeTimers();
    mockRequest.mockResolvedValue({ t0: { state: "IN_PROGRESS" } });
    const { getByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={[makeAgent("agent-a")]}
        sessions={[named("s1", `${PROJECT}-lead-865`)]}
      />,
    );
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(getByTestId("ticket-state-icon").getAttribute("data-state")).toBe("IN_PROGRESS");

    mockRequest.mockResolvedValue({ t0: { state: "CLOSED" } });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
    });
    expect(getByTestId("ticket-state-icon").getAttribute("data-state")).toBe("CLOSED");
  });

  it("removes the icon when the ticket is no longer found", async () => {
    vi.useFakeTimers();
    mockRequest.mockResolvedValue({ t0: { state: "REFINED" } });
    const { queryByTestId } = render(
      <SessionList
        {...defaultProps}
        agents={[makeAgent("agent-a")]}
        sessions={[named("s1", `${PROJECT}-lead-865`)]}
      />,
    );
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(queryByTestId("ticket-state-icon")).not.toBeNull();

    mockRequest.mockResolvedValue({ t0: null });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
    });
    expect(queryByTestId("ticket-state-icon")).toBeNull();
  });

  it("shows the icon for a session that appears after the first render", async () => {
    mockRequest.mockResolvedValue({ t0: { state: "IN_PROGRESS" } });
    const props = { ...defaultProps, agents: [makeAgent("agent-a")] };
    const { rerender, getAllByTestId } = render(
      <SessionList {...props} sessions={[named("s1", `${PROJECT}-lead-865`)]} />,
    );
    await act(async () => {});
    expect(getAllByTestId("ticket-state-icon")).toHaveLength(1);

    mockRequest.mockResolvedValue({ t0: { state: "IN_PROGRESS" }, t1: { state: "CLOSED" } });
    rerender(
      <SessionList
        {...props}
        sessions={[named("s1", `${PROJECT}-lead-865`), named("s2", `${PROJECT}-refine-866`)]}
      />,
    );
    await act(async () => {});
    expect(mockRequest).toHaveBeenCalledTimes(2);
    expect(getAllByTestId("ticket-state-icon").map((el) => el.getAttribute("data-state"))).toEqual(["IN_PROGRESS", "CLOSED"]);
  });
});

describe("SessionList — resize handle (#866)", () => {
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
    frames = new Map();
    nextFrameId = 1;
    vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback) => {
      const id = nextFrameId++;
      frames.set(id, cb);
      return id;
    });
    vi.stubGlobal("cancelAnimationFrame", (id: number) => { frames.delete(id); });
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
    if (OriginalPointerEvent === undefined) {
      Reflect.deleteProperty(window, "PointerEvent");
    } else {
      Object.defineProperty(window, "PointerEvent", { configurable: true, writable: true, value: OriginalPointerEvent });
    }
    Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: originalInnerWidth });
    vi.unstubAllGlobals();
  });

  it("renders no handle without onResize", () => {
    const { queryByTestId } = render(<SessionList {...defaultProps} width={300} />);
    expect(queryByTestId("sidebar-resize-handle")).toBeNull();
  });

  it("renders no handle when collapsed and no inline width", () => {
    const { queryByTestId, getByTestId } = render(
      <SessionList {...defaultProps} isCollapsed={true} width={300} onResize={vi.fn()} />,
    );
    expect(queryByTestId("sidebar-resize-handle")).toBeNull();
    expect((getByTestId("session-list").firstElementChild as HTMLElement).style.width).toBe("");
  });

  it("applies the inline width and calls onResize with the clamped width while dragging", () => {
    const onResize = vi.fn();
    const { getByTestId } = render(<SessionList {...defaultProps} width={300} onResize={onResize} />);
    expect((getByTestId("session-list").firstElementChild as HTMLElement).style.width).toBe("300px");
    const handle = getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 300, pointerId: 1, button: 0 });
    fireEvent.pointerMove(handle, { clientX: 340, pointerId: 1, button: 0 });
    flushFrames();
    expect(onResize).toHaveBeenLastCalledWith(340);
    fireEvent.pointerMove(handle, { clientX: -1000, pointerId: 1, button: 0 });
    flushFrames();
    expect(onResize).toHaveBeenLastCalledWith(180);
    fireEvent.pointerMove(handle, { clientX: 9000, pointerId: 1, button: 0 });
    flushFrames();
    expect(onResize).toHaveBeenLastCalledWith(500);
  });

  it("does not start a drag on a non-primary button", () => {
    const onResize = vi.fn();
    const { getByTestId } = render(<SessionList {...defaultProps} width={300} onResize={onResize} />);
    const handle = getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 300, pointerId: 1, button: 2 });
    fireEvent.pointerMove(handle, { clientX: 340, pointerId: 1, button: 2 });
    flushFrames();
    expect(onResize).not.toHaveBeenCalled();
  });

  it("calls onResetWidth on double-click and handles keys", () => {
    const onResize = vi.fn();
    const onResetWidth = vi.fn();
    const { getByTestId } = render(
      <SessionList {...defaultProps} width={300} onResize={onResize} onResetWidth={onResetWidth} />,
    );
    const handle = getByTestId("sidebar-resize-handle");
    fireEvent.doubleClick(handle);
    expect(onResetWidth).toHaveBeenCalledTimes(1);
    fireEvent.keyDown(handle, { key: "ArrowRight" });
    expect(onResize).toHaveBeenLastCalledWith(310);
    fireEvent.keyDown(handle, { key: "ArrowLeft", shiftKey: true });
    expect(onResize).toHaveBeenLastCalledWith(250);
    fireEvent.keyDown(handle, { key: "Home" });
    expect(onResize).toHaveBeenLastCalledWith(180);
    fireEvent.keyDown(handle, { key: "End" });
    expect(onResize).toHaveBeenLastCalledWith(500);
  });

  it("has an accessible label and is keyboard focusable", () => {
    const { getByTestId } = render(<SessionList {...defaultProps} width={300} onResize={vi.fn()} />);
    const handle = getByTestId("sidebar-resize-handle");
    expect(handle.getAttribute("aria-label")).toBe("Resize agent list");
    expect(handle.tabIndex).toBe(0);
    handle.focus();
    expect(document.activeElement).toBe(handle);
  });

  it("resizes with a touch pointer", () => {
    const onResize = vi.fn();
    const { getByTestId } = render(<SessionList {...defaultProps} width={300} onResize={onResize} />);
    const handle = getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 300, pointerId: 5, button: 0, pointerType: "touch" });
    fireEvent.pointerMove(handle, { clientX: 350, pointerId: 5, button: 0, pointerType: "touch" });
    flushFrames();
    expect(onResize).toHaveBeenLastCalledWith(350);
  });

  it("calls onResizeEnd once with the final width at pointerUp, not during the drag", () => {
    const onResize = vi.fn();
    const onResizeEnd = vi.fn();
    const { getByTestId } = render(
      <SessionList {...defaultProps} width={300} onResize={onResize} onResizeEnd={onResizeEnd} />,
    );
    const handle = getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 300, pointerId: 1, button: 0 });
    fireEvent.pointerMove(handle, { clientX: 320, pointerId: 1, button: 0 });
    flushFrames();
    fireEvent.pointerMove(handle, { clientX: 360, pointerId: 1, button: 0 });
    flushFrames();
    expect(onResize).toHaveBeenCalledTimes(2);
    expect(onResizeEnd).not.toHaveBeenCalled();
    fireEvent.pointerUp(handle, { clientX: 360, pointerId: 1, button: 0 });
    expect(onResizeEnd).toHaveBeenCalledTimes(1);
    expect(onResizeEnd).toHaveBeenCalledWith(360);
  });

  it("does not call onResizeEnd for a pointerDown/pointerUp without a move", () => {
    const onResize = vi.fn();
    const onResizeEnd = vi.fn();
    const { getByTestId } = render(
      <SessionList {...defaultProps} width={300} onResize={onResize} onResizeEnd={onResizeEnd} />,
    );
    const handle = getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 300, pointerId: 1, button: 0 });
    fireEvent.pointerUp(handle, { clientX: 300, pointerId: 1, button: 0 });
    flushFrames();
    expect(onResizeEnd).not.toHaveBeenCalled();
    expect(onResize).not.toHaveBeenCalled();
  });

  it("coalesces several moves before a frame into one onResize with the last width", () => {
    const onResize = vi.fn();
    const { getByTestId } = render(<SessionList {...defaultProps} width={300} onResize={onResize} />);
    const handle = getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 300, pointerId: 1, button: 0 });
    fireEvent.pointerMove(handle, { clientX: 310, pointerId: 1, button: 0 });
    fireEvent.pointerMove(handle, { clientX: 330, pointerId: 1, button: 0 });
    fireEvent.pointerMove(handle, { clientX: 345, pointerId: 1, button: 0 });
    expect(onResize).not.toHaveBeenCalled();
    flushFrames();
    expect(onResize).toHaveBeenCalledTimes(1);
    expect(onResize).toHaveBeenCalledWith(345);
  });

  it("applies the last width when pointerUp comes before the frame runs", () => {
    const onResize = vi.fn();
    const onResizeEnd = vi.fn();
    const { getByTestId } = render(
      <SessionList {...defaultProps} width={300} onResize={onResize} onResizeEnd={onResizeEnd} />,
    );
    const handle = getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 300, pointerId: 1, button: 0 });
    fireEvent.pointerMove(handle, { clientX: 380, pointerId: 1, button: 0 });
    expect(onResize).not.toHaveBeenCalled();
    fireEvent.pointerUp(handle, { clientX: 380, pointerId: 1, button: 0 });
    expect(onResize).toHaveBeenCalledTimes(1);
    expect(onResize).toHaveBeenCalledWith(380);
    expect(onResizeEnd).toHaveBeenCalledWith(380);
    // the cancelled frame must not apply it again
    flushFrames();
    expect(onResize).toHaveBeenCalledTimes(1);
  });

  it("keys call only onResizeEnd when it is provided", () => {
    const onResize = vi.fn();
    const onResizeEnd = vi.fn();
    const { getByTestId } = render(
      <SessionList {...defaultProps} width={300} onResize={onResize} onResizeEnd={onResizeEnd} />,
    );
    fireEvent.keyDown(getByTestId("sidebar-resize-handle"), { key: "ArrowRight" });
    expect(onResizeEnd).toHaveBeenCalledTimes(1);
    expect(onResizeEnd).toHaveBeenCalledWith(310);
    expect(onResize).not.toHaveBeenCalled();
  });

  it("keys fall back to onResize when onResizeEnd is absent", () => {
    const onResize = vi.fn();
    const { getByTestId } = render(<SessionList {...defaultProps} width={300} onResize={onResize} />);
    fireEvent.keyDown(getByTestId("sidebar-resize-handle"), { key: "ArrowLeft" });
    expect(onResize).toHaveBeenCalledTimes(1);
    expect(onResize).toHaveBeenCalledWith(290);
  });

  it("unmounting mid-drag after a move saves the width reached, once", () => {
    const onResize = vi.fn();
    const onResizeEnd = vi.fn();
    const { getByTestId, unmount } = render(
      <SessionList {...defaultProps} width={300} onResize={onResize} onResizeEnd={onResizeEnd} />,
    );
    const handle = getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 300, pointerId: 1, button: 0 });
    fireEvent.pointerMove(handle, { clientX: 370, pointerId: 1, button: 0 });
    unmount();
    expect(onResizeEnd).toHaveBeenCalledTimes(1);
    expect(onResizeEnd).toHaveBeenCalledWith(370);
    // the cancelled frame does not fire after unmount
    flushFrames();
    expect(onResize).not.toHaveBeenCalled();
  });

  it("unmounting mid-drag without a move saves nothing", () => {
    const onResizeEnd = vi.fn();
    const { getByTestId, unmount } = render(
      <SessionList {...defaultProps} width={300} onResize={vi.fn()} onResizeEnd={onResizeEnd} />,
    );
    fireEvent.pointerDown(getByTestId("sidebar-resize-handle"), { clientX: 300, pointerId: 1, button: 0 });
    unmount();
    expect(onResizeEnd).not.toHaveBeenCalled();
  });

  it("unmounting after a finished drag does not save again", () => {
    const onResizeEnd = vi.fn();
    const { getByTestId, unmount } = render(
      <SessionList {...defaultProps} width={300} onResize={vi.fn()} onResizeEnd={onResizeEnd} />,
    );
    const handle = getByTestId("sidebar-resize-handle");
    // a finished drag must not be saved again at unmount
    fireEvent.pointerDown(handle, { clientX: 300, pointerId: 1, button: 0 });
    fireEvent.pointerMove(handle, { clientX: 340, pointerId: 1, button: 0 });
    fireEvent.pointerUp(handle, { clientX: 340, pointerId: 1, button: 0 });
    expect(onResizeEnd).toHaveBeenCalledTimes(1);
    unmount();
    expect(onResizeEnd).toHaveBeenCalledTimes(1);
  });

  it("StrictMode mount/unmount/remount then unmount saves nothing", () => {
    const onResize = vi.fn();
    const onResizeEnd = vi.fn();
    const { unmount } = render(
      <React.StrictMode>
        <SessionList {...defaultProps} width={300} onResize={onResize} onResizeEnd={onResizeEnd} />
      </React.StrictMode>,
    );
    unmount();
    flushFrames();
    expect(onResizeEnd).not.toHaveBeenCalled();
    expect(onResize).not.toHaveBeenCalled();
  });

  it("StrictMode: a full drag calls onResizeEnd exactly once with the final width", () => {
    const onResize = vi.fn();
    const onResizeEnd = vi.fn();
    const { getByTestId } = render(
      <React.StrictMode>
        <SessionList {...defaultProps} width={300} onResize={onResize} onResizeEnd={onResizeEnd} />
      </React.StrictMode>,
    );
    const handle = getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 300, pointerId: 1, button: 0 });
    fireEvent.pointerMove(handle, { clientX: 350, pointerId: 1, button: 0 });
    flushFrames();
    fireEvent.pointerUp(handle, { clientX: 350, pointerId: 1, button: 0 });
    expect(onResizeEnd).toHaveBeenCalledTimes(1);
    expect(onResizeEnd).toHaveBeenCalledWith(350);
  });

  it.each(["altKey", "ctrlKey", "metaKey"])("%s+ArrowRight is left to the browser", (mod) => {
    const onResize = vi.fn();
    const onResizeEnd = vi.fn();
    const { getByTestId } = render(
      <SessionList {...defaultProps} width={300} onResize={onResize} onResizeEnd={onResizeEnd} />,
    );
    const handle = getByTestId("sidebar-resize-handle");
    const notPrevented = fireEvent.keyDown(handle, { key: "ArrowRight", [mod]: true });
    expect(notPrevented).toBe(true); // fireEvent returns false when defaultPrevented
    expect(onResize).not.toHaveBeenCalled();
    expect(onResizeEnd).not.toHaveBeenCalled();
  });

  it("collapsing mid-drag clears the drag, flushes the pending width and saves it", () => {
    const onResize = vi.fn();
    const onResizeEnd = vi.fn();
    const props = { ...defaultProps, width: 300, onResize, onResizeEnd };
    const { getByTestId, queryByTestId, rerender } = render(<SessionList {...props} />);
    const handle = getByTestId("sidebar-resize-handle");
    fireEvent.pointerDown(handle, { clientX: 300, pointerId: 1, button: 0 });
    fireEvent.pointerMove(handle, { clientX: 340, pointerId: 1, button: 0 });
    expect(onResizeEnd).not.toHaveBeenCalled();
    rerender(<SessionList {...props} isCollapsed={true} />);
    expect(queryByTestId("sidebar-resize-handle")).toBeNull();
    expect(onResize).toHaveBeenLastCalledWith(340);
    expect(onResizeEnd).toHaveBeenCalledTimes(1);
    expect(onResizeEnd).toHaveBeenCalledWith(340);
    expect((getByTestId("session-list").firstElementChild as HTMLElement).className).not.toContain("resizing");
    // the cancelled frame does not fire again
    flushFrames();
    expect(onResize).toHaveBeenCalledTimes(1);
  });
});

describe("SessionList — harness logo (ticket 870)", () => {
  const agentWith = (profiles: Record<string, { harness?: string; type?: string }>): Agent =>
    create(AgentSchema, {
      name: "host",
      profiles: Object.fromEntries(
        Object.entries(profiles).map(([k, p]) => [k, { description: "", repo: "", type: p.type ?? "", harness: p.harness }]),
      ),
      status: "online",
      lastSeen: "2024-01-01T00:00:00Z",
    }) as unknown as Agent;

  const sessionOn = (id: string, profile: string, state = "running"): AgentSession => {
    const s = makeSession(id, "host");
    s.session.agentProfile = profile;
    s.session.state = state;
    return s;
  };

  const renderRow = (agent: Agent, session: AgentSession) =>
    render(<SessionList {...defaultProps} agents={[agent]} sessions={[session]} />);

  it("shows the Claude logo for a Claude profile, right after the Stop button", () => {
    const { getByTestId } = renderRow(agentWith({ "repo-claude": { harness: "claude" } }), sessionOn("s1", "repo-claude"));
    const logo = getByTestId("sidebar-session-harness");
    expect(logo.tagName).toBe("IMG");
    expect(logo.getAttribute("data-harness")).toBe("claude");
    expect(logo.getAttribute("alt")).toBe("Claude Code");
    expect(logo.getAttribute("title")).toBe("Claude Code · profile repo-claude");
    expect(getByTestId("sidebar-session-kill").nextElementSibling).toBe(logo);
    expect(logo.getAttribute("src")).toBe(claudeLogo);
  });

  it("shows the Antigravity logo for an agy profile (name rule when the hub reports no harness)", () => {
    const { getByTestId, getByAltText } = renderRow(agentWith({ "gridiot-app-agy": {} }), sessionOn("s1", "gridiot-app-agy"));
    const logo = getByAltText("Antigravity");
    expect(logo).toBe(getByTestId("sidebar-session-harness"));
    expect(logo.getAttribute("data-harness")).toBe("agy");
    expect(logo.getAttribute("title")).toBe("Antigravity · profile gridiot-app-agy");
    expect(logo.getAttribute("src")).toBe(antigravityLogo);
    expect(antigravityLogo).not.toBe(claudeLogo);
    expect(getByTestId("sidebar-session-kill").nextElementSibling).toBe(logo);
  });

  it("shows no logo for a shell profile", () => {
    const { queryByTestId } = renderRow(agentWith({ shell: { type: "shell" } }), sessionOn("s1", "shell"));
    expect(queryByTestId("sidebar-session-harness")).toBeNull();
  });

  it("uses the name rule for a profile the agent does not list", () => {
    const { getByTestId } = renderRow(agentWith({}), sessionOn("s1", "gone-agy"));
    expect(getByTestId("sidebar-session-harness").getAttribute("data-harness")).toBe("agy");
  });

  it("keeps the logo while a session is being destroyed", () => {
    const { getByTestId, queryByTestId } = renderRow(agentWith({ "repo-claude": { harness: "claude" } }), sessionOn("s1", "repo-claude", "destroying"));
    expect(queryByTestId("sidebar-session-kill")).toBeNull();
    expect(getByTestId("sidebar-session-harness").getAttribute("data-harness")).toBe("claude");
  });

  it("prefers the hub-reported harness over the profile name", () => {
    const { getByTestId } = renderRow(agentWith({ "repo-agy": { harness: "claude" } }), sessionOn("s1", "repo-agy"));
    expect(getByTestId("sidebar-session-harness").getAttribute("data-harness")).toBe("claude");
  });

  it("shows no logo for a harness it does not know", () => {
    const { queryByTestId, getByTestId } = renderRow(agentWith({ "repo-codex": { harness: "codex" } }), sessionOn("s1", "repo-codex"));
    expect(queryByTestId("sidebar-session-harness")).toBeNull();
    // An empty, hidden slot after Stop keeps the Stop buttons aligned across rows.
    const slot = getByTestId("sidebar-session-kill").nextElementSibling!;
    expect(slot.getAttribute("data-testid")).toBe("sidebar-session-harness-slot");
    expect(slot.getAttribute("aria-hidden")).toBe("true");
    expect(slot.childNodes).toHaveLength(0);
  });

  it("shows the logo for an inactive session, without the action buttons", () => {
    const { getByTestId, queryByTestId } = renderRow(agentWith({ "repo-claude": { harness: "claude" } }), sessionOn("s1", "repo-claude", "stopped"));
    expect(queryByTestId("sidebar-session-kill")).toBeNull();
    expect(getByTestId("sidebar-session-harness").getAttribute("data-harness")).toBe("claude");
  });

  it("is not focusable or clickable", () => {
    const { getByTestId } = renderRow(agentWith({ "repo-claude": { harness: "claude" } }), sessionOn("s1", "repo-claude"));
    const logo = getByTestId("sidebar-session-harness");
    // Not a control, nor inside one, and out of the tab order.
    expect(logo.closest("button, a, [role=button]")).toBeNull();
    expect(logo.hasAttribute("tabindex")).toBe(false);
    expect(logo.tabIndex).toBeLessThan(0);
    expect(logo.getAttribute("role")).toBeNull();
  });

  it("renders no empty action group for an inactive row with an unknown harness", () => {
    const { getByTestId } = renderRow(agentWith({ "repo-codex": { harness: "codex" } }), sessionOn("s1", "repo-codex", "stopped"));
    const wrapper = getByTestId("sidebar-session").parentElement!;
    expect(wrapper.children).toHaveLength(1);
  });
});
