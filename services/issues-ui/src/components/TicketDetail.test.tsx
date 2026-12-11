// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, cleanup, fireEvent, act } from "@testing-library/react";
import type { TicketDetail as TicketDetailType, Project, ActiveSessionInfo } from "../types";

const mockDetailNavigate = vi.fn();

// --- Mock hooks before any imports that use them ---
vi.mock("../hooks/useProjects", () => ({
  useProjects: vi.fn(),
}));

vi.mock("../hooks/useTicket", () => ({
  useTicket: vi.fn(),
}));

// Mock react-router hooks and components
const mockNavigateFn = vi.fn();
vi.mock("react-router", () => ({
  useParams: vi.fn(),
  useNavigate: () => mockDetailNavigate,
  Link: ({ children, to }: { children: React.ReactNode; to: string }) => (
    <a href={to}>{children}</a>
  ),
  Navigate: ({ to }: { to: string }) => {
    mockNavigateFn(to);
    return <div data-testid="navigate" data-to={to} />;
  },
}));

vi.mock("./ConfirmDialog", () => ({
  ConfirmDialog: () => null,
}));

vi.mock("../hooks/useTransitionTicket", () => ({
  useTransitionTicket: () => ({
    transition: vi.fn().mockResolvedValue(undefined),
    loading: false,
    error: null,
  }),
}));

const timeBlockMock = vi.hoisted(() => ({
  setBlockedUntil: vi.fn(),
  clearBlockedUntil: vi.fn(),
  error: null as string | null,
}));

vi.mock("../hooks/useTicketTimeBlock", () => ({
  useTicketTimeBlock: () => ({
    setBlockedUntil: timeBlockMock.setBlockedUntil,
    clearBlockedUntil: timeBlockMock.clearBlockedUntil,
    loading: false,
    error: timeBlockMock.error,
  }),
}));

// Mock child components that have complex dependencies
vi.mock("./PriorityBadge", () => ({
  PriorityBadge: () => <span data-testid="priority-badge" />,
}));

vi.mock("./LabelBadge", () => ({
  LabelBadge: () => <span data-testid="label-badge" />,
}));

vi.mock("./Markdown", () => ({
  Markdown: ({ children }: { children: string }) => <div>{children}</div>,
}));

vi.mock("./SessionOutputTooltip", () => ({
  SessionOutputTooltip: ({ children }: { children: React.ReactNode }) => <>{children}</>,
}));

vi.mock("./AnimatedCadenceIcon", () => ({
  AnimatedCadenceIcon: () => <svg data-testid="animated-icon" />,
}));

// Mock CSS modules
vi.mock("../styles/detail.module.css", () => ({ default: {} }));

import { TicketDetail } from "./TicketDetail";
import { formatInstant } from "../utils/timeBlock";
import { useProjects } from "../hooks/useProjects";
import { useTicket } from "../hooks/useTicket";
import { useParams } from "react-router";

const mockUseProjects = useProjects as ReturnType<typeof vi.fn>;
const mockUseTicket = useTicket as ReturnType<typeof vi.fn>;
const mockUseParams = useParams as ReturnType<typeof vi.fn>;

const KNOWN_PROJECT: Project = { id: "cmprojknown00000000000000", name: "Known Project" };
const UNKNOWN_PROJECT_ID = "proj-unknown-xyz";
const KNOWN_PROJECT_TICKET_ID = "ticket-1";
const KNOWN_PROJECT_TICKET_NUMBER = 42;

function makeTicket(projectId: string): TicketDetailType {
  return {
    id: "ticket-1",
    number: 42,
    title: "Test Ticket",
    state: "BACKLOG",
    priority: "MEDIUM",
    labels: [],
    blockedBy: [],
    blocks: [],
    comments: [],
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
    project: {
      id: projectId,
      name: "Some Project",
      repository: "https://github.com/example/repo",
    },
  };
}

beforeEach(() => {
  vi.restoreAllMocks();
  mockNavigateFn.mockClear();
  mockDetailNavigate.mockClear();

  // Default router setup
  mockUseParams.mockReturnValue({ id: "ticket-1" });
});

afterEach(() => {
  cleanup();
});

describe("TicketDetail project validation (defense-in-depth)", () => {
  it("redirects to / when ticket's project.id is not in the known projects list", () => {
    mockUseTicket.mockReturnValue({
      ticket: makeTicket(UNKNOWN_PROJECT_ID),
      loading: false,
      error: null,
    });
    mockUseProjects.mockReturnValue({
      projects: [KNOWN_PROJECT],
      loading: false,
      error: null,
    });

    const { getByTestId } = render(<TicketDetail />);

    expect(getByTestId("navigate")).toBeTruthy();
    expect(getByTestId("navigate").getAttribute("data-to")).toBe("/");
  });

  it("does not render ticket content when project id is invalid", () => {
    mockUseTicket.mockReturnValue({
      ticket: makeTicket(UNKNOWN_PROJECT_ID),
      loading: false,
      error: null,
    });
    mockUseProjects.mockReturnValue({
      projects: [KNOWN_PROJECT],
      loading: false,
      error: null,
    });

    const { queryByTestId } = render(<TicketDetail />);

    expect(queryByTestId("ticket-detail")).toBeNull();
  });

  it("renders normally when ticket's project.id IS in the known projects list", () => {
    mockUseTicket.mockReturnValue({
      ticket: makeTicket(KNOWN_PROJECT.id),
      loading: false,
      error: null,
    });
    mockUseProjects.mockReturnValue({
      projects: [KNOWN_PROJECT],
      loading: false,
      error: null,
    });

    const { getByTestId, queryByTestId } = render(<TicketDetail />);

    expect(getByTestId("ticket-detail")).toBeTruthy();
    expect(queryByTestId("navigate")).toBeNull();
  });

  it("does NOT redirect while projects are still loading", () => {
    mockUseTicket.mockReturnValue({
      ticket: makeTicket(UNKNOWN_PROJECT_ID),
      loading: false,
      error: null,
    });
    // Projects loading = true means we cannot yet validate; should not redirect
    mockUseProjects.mockReturnValue({
      projects: [],
      loading: true,
      error: null,
    });

    const { queryByTestId } = render(<TicketDetail />);

    expect(queryByTestId("navigate")).toBeNull();
    // Ticket detail should be rendered while we wait for projects to load
    expect(queryByTestId("ticket-detail")).toBeTruthy();
  });

  it("does NOT redirect when projects list is empty after loading", () => {
    // Edge case: projects loaded but empty list — no redirect since we cannot
    // definitively invalidate the project id
    mockUseTicket.mockReturnValue({
      ticket: makeTicket(UNKNOWN_PROJECT_ID),
      loading: false,
      error: null,
    });
    mockUseProjects.mockReturnValue({
      projects: [],
      loading: false,
      error: null,
    });

    const { queryByTestId } = render(<TicketDetail />);

    expect(queryByTestId("navigate")).toBeNull();
    expect(queryByTestId("ticket-detail")).toBeTruthy();
  });
});

describe("TicketDetail inline session icons", () => {
  function setupKnownTicket() {
    mockUseTicket.mockReturnValue({
      ticket: makeTicket(KNOWN_PROJECT.id),
      loading: false,
      error: null,
    });
    mockUseProjects.mockReturnValue({
      projects: [KNOWN_PROJECT],
      loading: false,
      error: null,
    });
  }

  it("renders agent icon when there is an active session", () => {
    setupKnownTicket();
    const session: ActiveSessionInfo = {
      name: `${KNOWN_PROJECT.id}-lead-${KNOWN_PROJECT_TICKET_NUMBER}`,
      state: "running",
      sessionId: "sess-123",
      agentName: "lead",
    };
    const { getByTestId } = render(<TicketDetail sessions={[session]} />);
    expect(getByTestId("detail-active-session-icons")).toBeTruthy();
    expect(getByTestId("animated-icon")).toBeTruthy();
  });

  it("does not render agent icon when there are no active sessions", () => {
    setupKnownTicket();
    const { queryByTestId } = render(<TicketDetail sessions={[]} />);
    expect(queryByTestId("detail-active-session-icons")).toBeNull();
  });

  it("renders multiple icons when multiple active sessions exist", () => {
    setupKnownTicket();
    const sessions: ActiveSessionInfo[] = [
      {
        name: `${KNOWN_PROJECT.id}-lead-${KNOWN_PROJECT_TICKET_NUMBER}`,
        state: "running",
        sessionId: "sess-lead",
        agentName: "lead",
      },
      {
        name: `${KNOWN_PROJECT.id}-refine-${KNOWN_PROJECT_TICKET_NUMBER}`,
        state: "running",
        sessionId: "sess-refine",
        agentName: "refine",
      },
    ];
    const { getByTestId, getAllByTestId } = render(<TicketDetail sessions={sessions} />);
    expect(getByTestId("detail-active-session-icons")).toBeTruthy();
    expect(getAllByTestId("animated-icon")).toHaveLength(2);
  });

  it("does not render icon container for sessions with missing sessionId or agentName", () => {
    setupKnownTicket();
    const sessions: ActiveSessionInfo[] = [
      {
        name: `${KNOWN_PROJECT.id}-lead-${KNOWN_PROJECT_TICKET_NUMBER}`,
        state: "running",
      },
    ];
    const { queryByTestId } = render(<TicketDetail sessions={sessions} />);
    // Sessions without sessionId/agentName are pre-filtered, so no container rendered
    expect(queryByTestId("detail-active-session-icons")).toBeNull();
    expect(queryByTestId("animated-icon")).toBeNull();
  });
});

describe("TicketDetail time block", () => {
  const NOW = Date.parse("2026-12-09T12:00:00Z");
  const UNTIL = "2026-12-10T15:00:00.000Z";
  const mockRefetch = vi.fn();

  function setup(overrides: Partial<TicketDetailType> = {}) {
    mockUseTicket.mockReturnValue({
      ticket: { ...makeTicket(KNOWN_PROJECT.id), ...overrides },
      loading: false,
      error: null,
      refetch: mockRefetch,
    });
    mockUseProjects.mockReturnValue({ projects: [KNOWN_PROJECT], loading: false, error: null });
  }

  beforeEach(() => {
    vi.useFakeTimers({ now: NOW, toFake: ["setTimeout", "clearTimeout", "Date"] });
    timeBlockMock.setBlockedUntil.mockReset().mockResolvedValue(undefined);
    timeBlockMock.clearBlockedUntil.mockReset().mockResolvedValue(undefined);
    timeBlockMock.error = null;
    mockRefetch.mockReset();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("shows an active block in the viewer's zone, the zone as written and the reason", () => {
    setup({
      blockedUntil: UNTIL,
      blockedUntilZone: "America/New_York",
      blockedUntilReason: "waiting on Google review",
    });
    const { getByTestId, queryByTestId } = render(<TicketDetail />);
    const active = getByTestId("time-block-active");
    expect(active.textContent).toContain(`Blocked until ${formatInstant(UNTIL)}`);
    expect(active.textContent).toContain("(set as Dec 10, 10:00 AM America/New_York)");
    expect(getByTestId("time-block-reason").textContent).toBe("waiting on Google review");
    expect(getByTestId("time-block-clear")).toBeTruthy();
    expect(queryByTestId("time-block-expired")).toBeNull();
  });

  it("shows 'Time block expired <time>' with Clear for a past block", () => {
    setup({ blockedUntil: "2026-12-08T15:00:00.000Z", blockedUntilZone: "UTC" });
    const { getByTestId, queryByTestId } = render(<TicketDetail />);
    expect(getByTestId("time-block-expired").textContent).toContain(
      `Time block expired ${formatInstant("2026-12-08T15:00:00.000Z")}`,
    );
    expect(queryByTestId("time-block-active")).toBeNull();
    expect(getByTestId("time-block-clear")).toBeTruthy();
  });

  it("switches from active to expired when the time passes", () => {
    setup({ blockedUntil: "2026-12-09T12:00:30Z", blockedUntilZone: "UTC" });
    const { getByTestId, queryByTestId } = render(<TicketDetail />);
    expect(getByTestId("time-block-active")).toBeTruthy();
    act(() => {
      vi.advanceTimersByTime(30_000);
    });
    expect(queryByTestId("time-block-active")).toBeNull();
    expect(getByTestId("time-block-expired")).toBeTruthy();
  });

  it("shows only the form when no block is set", () => {
    setup();
    const { getByTestId, queryByTestId, getByLabelText } = render(<TicketDetail />);
    expect(queryByTestId("time-block-active")).toBeNull();
    expect(queryByTestId("time-block-expired")).toBeNull();
    expect(queryByTestId("time-block-clear")).toBeNull();
    expect(getByTestId("time-block-form")).toBeTruthy();
    expect(getByLabelText("Blocked until")).toBeTruthy();
    expect(getByLabelText("Time zone")).toBeTruthy();
    expect(getByLabelText("Reason (optional)")).toBeTruthy();
  });

  it("defaults the zone to the browser zone and offers common zones", () => {
    setup();
    const { getByTestId } = render(<TicketDetail />);
    const select = getByTestId("time-block-zone") as HTMLSelectElement;
    expect(select.value).toBe(Intl.DateTimeFormat().resolvedOptions().timeZone);
    const values = Array.from(select.options).map((o) => o.value);
    expect(values).toEqual(
      expect.arrayContaining([
        "UTC",
        "America/New_York",
        "America/Chicago",
        "America/Denver",
        "America/Los_Angeles",
        "Europe/London",
      ]),
    );
  });

  it("sends the mutation with '<local time> <zone>' and the reason, then refetches", async () => {
    setup();
    const { getByTestId } = render(<TicketDetail />);
    fireEvent.change(getByTestId("time-block-until"), { target: { value: "2026-12-10T10:00" } });
    fireEvent.change(getByTestId("time-block-zone"), { target: { value: "America/New_York" } });
    fireEvent.change(getByTestId("time-block-reason-input"), {
      target: { value: "waiting on Google review" },
    });
    await act(async () => {
      fireEvent.click(getByTestId("time-block-set"));
    });
    expect(timeBlockMock.setBlockedUntil).toHaveBeenCalledWith(
      "ticket-1",
      "2026-12-10T10:00 America/New_York",
      "waiting on Google review",
    );
    expect(mockRefetch).toHaveBeenCalledTimes(1);
    expect((getByTestId("time-block-until") as HTMLInputElement).value).toBe("");
  });

  it("disables Set until a time is entered", () => {
    setup();
    const { getByTestId } = render(<TicketDetail />);
    expect((getByTestId("time-block-set") as HTMLButtonElement).disabled).toBe(true);
  });

  it("does not refetch when the mutation fails", async () => {
    timeBlockMock.setBlockedUntil.mockRejectedValue(new Error("bad"));
    setup();
    const { getByTestId } = render(<TicketDetail />);
    fireEvent.change(getByTestId("time-block-until"), { target: { value: "2026-12-10T10:00" } });
    await act(async () => {
      fireEvent.click(getByTestId("time-block-set"));
    });
    expect(mockRefetch).not.toHaveBeenCalled();
  });

  it("shows the server error inline", () => {
    timeBlockMock.error = "Unknown time zone: Mars/Olympus";
    setup();
    const { getByRole } = render(<TicketDetail />);
    expect(getByRole("alert").textContent).toBe("Unknown time zone: Mars/Olympus");
  });

  it("Clear calls clearTicketBlockedUntil and refetches", async () => {
    setup({ blockedUntil: UNTIL, blockedUntilZone: "UTC" });
    const { getByTestId } = render(<TicketDetail />);
    await act(async () => {
      fireEvent.click(getByTestId("time-block-clear"));
    });
    expect(timeBlockMock.clearBlockedUntil).toHaveBeenCalledWith("ticket-1");
    expect(mockRefetch).toHaveBeenCalledTimes(1);
  });
});
