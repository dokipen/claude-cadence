// @vitest-environment jsdom
import { describe, it, expect, vi, afterEach, beforeEach } from "vitest";
import { render, cleanup, fireEvent, waitFor, act, within } from "@testing-library/react";
import React from "react";

// Mock CSS modules
vi.mock("../styles/layout.module.css", () => ({ default: {} }));

// Mock react-router — forward all extra props so data-testid etc. are preserved
vi.mock("react-router", () => ({
  Link: ({
    children,
    to,
    ...rest
  }: { children: React.ReactNode; to: string } & Record<string, unknown>) => (
    <a href={to} {...rest}>{children}</a>
  ),
}));

// Mock agentHubClient
vi.mock("../api/agentHubClient", () => ({
  sendSessionInput: vi.fn().mockResolvedValue(undefined),
  fetchSession: vi.fn(),
  fetchAgents: vi.fn(),
  fetchAllSessions: vi.fn(),
  createSession: vi.fn(),
  HubError: class HubError extends Error {
    constructor(public status: number, message: string) {
      super(message);
      this.name = "HubError";
    }
  },
}));

// Mock useTicketByNumber
vi.mock("../hooks/useTicketByNumber", () => ({
  useTicketByNumber: vi.fn(() => ({ ticket: null, loading: false, error: null })),
}));

import { NotificationDropdown } from "./NotificationDropdown";
import type { AgentSession } from "../hooks/useAllSessions";
import type { Session } from "../types";
import { sendSessionInput, fetchSession } from "../api/agentHubClient";
import { useTicketByNumber } from "../hooks/useTicketByNumber";

afterEach(() => {
  cleanup();
});

// The bulk list no longer carries promptContext/promptType (#685); the
// component fetches them per waiting session via fetchSession. Fixtures built
// with makeAgentSession are registered here so the mock can serve them back.
const sessionRegistry = new Map<string, Session>();

beforeEach(() => {
  vi.resetAllMocks();
  sessionRegistry.clear();
  vi.mocked(fetchSession).mockImplementation(async (agentName, sessionId) => {
    const session = sessionRegistry.get(`${agentName}:${sessionId}`);
    if (!session) throw new Error(`no fixture for ${agentName}:${sessionId}`);
    return session;
  });
});

// ---------------------------------------------------------------------------
// Helpers / factories
// ---------------------------------------------------------------------------

function makeSession(overrides: Partial<Session> = {}): Session {
  return {
    id: "sess-1",
    name: "My Session",
    agentProfile: "default",
    state: "running",
    createdAt: new Date().toISOString(),
    waitingForInput: true,
    ...overrides,
  } as Session;
}

function makeAgentSession(
  agentName = "lead",
  sessionOverrides: Partial<Session> = {},
): AgentSession {
  const session = makeSession(sessionOverrides);
  sessionRegistry.set(`${agentName}:${session.id}`, session);
  return { agentName, session };
}

/** Open the dropdown and wait for the per-session prompt fetch to settle. */
async function openAndLoad(
  utils: ReturnType<typeof render>,
): Promise<void> {
  fireEvent.click(utils.getByTestId("notification-trigger"));
  await waitFor(() => {
    expect(utils.queryByTestId("prompt-loading")).toBeNull();
  });
}

// ---------------------------------------------------------------------------
// NotificationDropdown
// ---------------------------------------------------------------------------

describe("NotificationDropdown — empty state", () => {
  it("returns null when waitingSessions is empty", () => {
    const { container } = render(
      <NotificationDropdown waitingSessions={[]} projectId={undefined} projectName={null} />,
    );
    expect(container.firstChild).toBeNull();
  });
});

describe("NotificationDropdown — badge", () => {
  it("renders the trigger button with the session count", () => {
    const sessions = [makeAgentSession("lead"), makeAgentSession("refine")];
    const { getByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    expect(getByTestId("notification-badge").textContent).toBe("2");
  });

  it("renders '99+' when session count exceeds 99", () => {
    const sessions = Array.from({ length: 100 }, (_, i) =>
      makeAgentSession("lead", { id: `sess-${i}`, name: `Session ${i}` }),
    );
    const { getByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    expect(getByTestId("notification-badge").textContent).toBe("99+");
  });

  it("renders the exact count when count is 99", () => {
    const sessions = Array.from({ length: 99 }, (_, i) =>
      makeAgentSession("lead", { id: `sess-${i}`, name: `Session ${i}` }),
    );
    const { getByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    expect(getByTestId("notification-badge").textContent).toBe("99");
  });
});

describe("NotificationDropdown — open/close", () => {
  it("does not show the dropdown initially", () => {
    const sessions = [makeAgentSession()];
    const { queryByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    expect(queryByTestId("notification-dropdown")).toBeNull();
  });

  it("clicking the trigger button opens the dropdown", () => {
    const sessions = [makeAgentSession()];
    const { getByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    fireEvent.click(getByTestId("notification-trigger"));
    expect(getByTestId("notification-dropdown")).toBeTruthy();
  });

  it("clicking the trigger button again closes the dropdown", () => {
    const sessions = [makeAgentSession()];
    const { getByTestId, queryByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    fireEvent.click(getByTestId("notification-trigger"));
    expect(getByTestId("notification-dropdown")).toBeTruthy();
    fireEvent.click(getByTestId("notification-trigger"));
    expect(queryByTestId("notification-dropdown")).toBeNull();
  });

  it("dispatching mousedown outside the wrapper closes the dropdown", () => {
    const sessions = [makeAgentSession()];
    const { getByTestId, queryByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    fireEvent.click(getByTestId("notification-trigger"));
    expect(getByTestId("notification-dropdown")).toBeTruthy();

    // Simulate a click outside by dispatching mousedown on document.body
    fireEvent.mouseDown(document.body);
    expect(queryByTestId("notification-dropdown")).toBeNull();
  });

  it("dispatching mousedown inside the wrapper does not close the dropdown", () => {
    const sessions = [makeAgentSession()];
    const { getByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    fireEvent.click(getByTestId("notification-trigger"));
    const dropdown = getByTestId("notification-dropdown");

    fireEvent.mouseDown(dropdown);
    expect(getByTestId("notification-dropdown")).toBeTruthy();
  });
});

describe("NotificationDropdown — dropdown items", () => {
  it("renders one item per waiting session", () => {
    const sessions = [
      makeAgentSession("lead", { id: "s1", name: "Work A" }),
      makeAgentSession("refine", { id: "s2", name: "Work B" }),
    ];
    const { getAllByTestId, getByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    fireEvent.click(getByTestId("notification-trigger"));
    expect(getAllByTestId("notification-item")).toHaveLength(2);
  });

  it("items link to /agents?session=<agentName>:<sessionId>", () => {
    const agentName = "lead";
    const sessionId = "abc-123";
    const sessions = [makeAgentSession(agentName, { id: sessionId })];
    const { getByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    fireEvent.click(getByTestId("notification-trigger"));

    const link = getByTestId("notification-item-link") as HTMLAnchorElement;
    const expectedHref = `/agents?session=${encodeURIComponent(agentName)}:${encodeURIComponent(sessionId)}`;
    expect(link.getAttribute("href")).toBe(expectedHref);
  });

  it("encodes special characters in agentName and sessionId", () => {
    const agentName = "my agent";
    const sessionId = "id/with:special";
    const sessions = [makeAgentSession(agentName, { id: sessionId })];
    const { getByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    fireEvent.click(getByTestId("notification-trigger"));

    const link = getByTestId("notification-item-link") as HTMLAnchorElement;
    expect(link.getAttribute("href")).toBe(
      `/agents?session=${encodeURIComponent(agentName)}:${encodeURIComponent(sessionId)}`,
    );
  });

  it("clicking the item link closes the dropdown", () => {
    const sessions = [makeAgentSession("lead", { id: "s1" })];
    const { getByTestId, queryByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    fireEvent.click(getByTestId("notification-trigger"));
    expect(getByTestId("notification-dropdown")).toBeTruthy();

    fireEvent.click(getByTestId("notification-item-link"));
    expect(queryByTestId("notification-dropdown")).toBeNull();
  });

  it("displays the session name in each item", () => {
    const sessions = [makeAgentSession("lead", { id: "s1", name: "My Feature Work" })];
    const { getByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    fireEvent.click(getByTestId("notification-trigger"));

    expect(getByTestId("notification-item").textContent).toContain("My Feature Work");
  });

  it("displays the agent name in each item", () => {
    const sessions = [makeAgentSession("refine-specialist", { id: "s1" })];
    const { getByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    fireEvent.click(getByTestId("notification-trigger"));

    expect(getByTestId("notification-item").textContent).toContain("refine-specialist");
  });
});

describe("NotificationDropdown — idle duration", () => {
  it("does not render idle span when idleSince is absent", () => {
    const sessions = [makeAgentSession("lead", { id: "s1", idleSince: undefined })];
    const { getByTestId, container } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    fireEvent.click(getByTestId("notification-trigger"));
    // The item should render without any idle text
    const item = getByTestId("notification-item");
    // Check there is no empty idle span (the component only renders the span when idleSince is set)
    expect(item).toBeTruthy();
    // Confirm idle content is absent — the component conditionally renders idle span
    expect(container.querySelector("[class*='notificationIdle']")).toBeNull();
  });

  it("renders idle duration span when idleSince is provided", () => {
    // Use a fixed past time so the idle duration is non-empty
    const idleSince = new Date(Date.now() - 65_000).toISOString(); // ~1 minute ago
    const sessions = [makeAgentSession("lead", { id: "s1", idleSince })];
    const { getByTestId } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    fireEvent.click(getByTestId("notification-trigger"));
    const item = getByTestId("notification-item");
    // Should contain some non-empty idle string (e.g. "1m")
    expect(item.textContent).toMatch(/\d+[smh]/);
  });
});

// ---------------------------------------------------------------------------
// Prompt interaction tests
// ---------------------------------------------------------------------------

describe("NotificationDropdown — yesno prompt", () => {
  it("Yes button calls sendSessionInput with 'y\\r'", async () => {
    const agentName = "lead";
    const sessionId = "sess-yesno";
    const sessions = [
      makeAgentSession(agentName, {
        id: sessionId,
        promptType: "yesno",
        promptContext: "Do you want to continue? (y/N)",
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);
    fireEvent.click(getByTestId("btn-yes"));

    // sendSessionInput is async; wait for it to be called
    await vi.waitFor(() => {
      expect(sendSessionInput).toHaveBeenCalledWith(agentName, sessionId, "y\r");
    });
  });

  it("No button calls sendSessionInput with 'n\\r'", async () => {
    const agentName = "lead";
    const sessionId = "sess-yesno";
    const sessions = [
      makeAgentSession(agentName, {
        id: sessionId,
        promptType: "yesno",
        promptContext: "Do you want to continue? (y/N)",
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);
    fireEvent.click(getByTestId("btn-no"));

    await vi.waitFor(() => {
      expect(sendSessionInput).toHaveBeenCalledWith(agentName, sessionId, "n\r");
    });
  });
});

describe("NotificationDropdown — parseSelectPrompt no ❯ marker", () => {
  it("defaults currentIndex to 0 when no ❯ marker is present", async () => {
    const agentName = "lead";
    const sessionId = "sess-select-nomarker";
    // Context has no ❯ — currentIndex should default to 0
    const contextNoMarker = "? Pick one\n  Option A\n  Option B\n  Option C";
    const sessions = [
      makeAgentSession(agentName, {
        id: sessionId,
        promptType: "select",
        promptContext: contextNoMarker,
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);

    // Click Option B (index 1) — currentIndex defaults to 0, delta = 1, one down arrow
    fireEvent.click(getByTestId("btn-option-1"));

    await vi.waitFor(() => {
      expect(sendSessionInput).toHaveBeenCalledWith(agentName, sessionId, "\x1b[B\r");
    });
  });
});

describe("NotificationDropdown — select prompt", () => {
  const selectContext = "? Pick one\n  Option A\n❯ Option B\n  Option C";

  it("renders a button for each parsed option", async () => {
    const sessions = [
      makeAgentSession("lead", {
        id: "sess-select",
        promptType: "select",
        promptContext: selectContext,
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId, getByText } = utils;
    await openAndLoad(utils);

    // Options: "Option A", "Option B", "Option C"
    expect(getByText("Option A")).toBeTruthy();
    expect(getByText("Option B")).toBeTruthy();
    expect(getByText("Option C")).toBeTruthy();
  });

  it("clicking a non-current option sends arrow-key sequence + \\r", async () => {
    const agentName = "lead";
    const sessionId = "sess-select";
    // currentIndex is 1 (Option B, index 1)
    const sessions = [
      makeAgentSession(agentName, {
        id: sessionId,
        promptType: "select",
        promptContext: selectContext,
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);

    // Click Option C (index 2) — delta = 2 - 1 = 1, down arrow once + \r
    fireEvent.click(getByTestId("btn-option-2"));

    await vi.waitFor(() => {
      expect(sendSessionInput).toHaveBeenCalledWith(agentName, sessionId, "\x1b[B\r");
    });
  });
});

describe("NotificationDropdown — text input prompt", () => {
  it("renders a text input and Send button", async () => {
    const sessions = [
      makeAgentSession("lead", {
        id: "sess-text",
        promptType: "text",
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);

    expect(getByTestId("text-input")).toBeTruthy();
    expect(getByTestId("btn-send")).toBeTruthy();
  });

  it("Send button calls sendSessionInput with typed text + \\r", async () => {
    const agentName = "lead";
    const sessionId = "sess-text";
    const sessions = [
      makeAgentSession(agentName, {
        id: sessionId,
        promptType: "text",
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);

    const input = getByTestId("text-input") as HTMLInputElement;
    fireEvent.change(input, { target: { value: "typed text" } });
    fireEvent.click(getByTestId("btn-send"));

    await vi.waitFor(() => {
      expect(sendSessionInput).toHaveBeenCalledWith(agentName, sessionId, "typed text\r");
    });
  });
});

describe("NotificationDropdown — controls do not navigate", () => {
  it("clicking Yes keeps the dropdown open (controls are siblings of the link, not children)", async () => {
    const sessions = [
      makeAgentSession("lead", {
        id: "sess-stop",
        promptType: "yesno",
        promptContext: "Continue? (y/N)",
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId, queryByTestId } = utils;
    await openAndLoad(utils);

    // Controls are siblings of <Link>, not nested inside it.
    // Clicking a control button does not trigger the link's onClick (onClose).
    fireEvent.click(getByTestId("btn-yes"));

    expect(queryByTestId("notification-dropdown")).toBeTruthy();
  });

  it("clicking a select option keeps the dropdown open", async () => {
    const sessions = [
      makeAgentSession("lead", {
        id: "sess-select-open",
        promptType: "select",
        promptContext: "? Pick one\n  Option A\n❯ Option B",
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId, queryByTestId } = utils;
    await openAndLoad(utils);
    fireEvent.click(getByTestId("btn-option-0"));
    expect(queryByTestId("notification-dropdown")).toBeTruthy();
  });

  it("clicking the Send button keeps the dropdown open", async () => {
    const sessions = [
      makeAgentSession("lead", {
        id: "sess-text-open",
        promptType: "text",
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId, queryByTestId } = utils;
    await openAndLoad(utils);
    fireEvent.click(getByTestId("btn-send"));
    expect(queryByTestId("notification-dropdown")).toBeTruthy();
  });
});

describe("NotificationDropdown — ticket title", () => {
  it("shows ticket title when useTicketByNumber returns a ticket", async () => {
    vi.mocked(useTicketByNumber).mockReturnValue({
      ticket: { id: "t1", number: 42, title: "Add sound effects" },
      loading: false,
      error: null,
    });

    const sessions = [
      makeAgentSession("lead", { id: "s1", name: "lead-42" }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId="proj-1" projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);

    expect(getByTestId("notification-item").textContent).toContain("Add sound effects");
    const titleEl = within(getByTestId("notification-item")).getByText("#42 Add sound effects");
    expect(titleEl.getAttribute("title")).toBe("#42 Add sound effects");
  });

  it.each([
    ["refine", "refine-42"],
    ["discuss", "discuss-42"],
    ["tester", "tester-42"],
    ["security-engineer", "security-engineer-42"],
  ])("shows ticket title for %s sessions", async (agentName, sessionName) => {
    vi.mocked(useTicketByNumber).mockReturnValue({
      ticket: { id: "t1", number: 42, title: "Add sound effects" },
      loading: false,
      error: null,
    });

    const sessions = [makeAgentSession(agentName, { id: "s1", name: sessionName })];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId="proj-1" projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);

    expect(vi.mocked(useTicketByNumber)).toHaveBeenCalledWith("proj-1", 42);
    expect(getByTestId("notification-item").textContent).toContain("Add sound effects");
  });

  it("shows session name as fallback when no ticket is found", async () => {
    vi.mocked(useTicketByNumber).mockReturnValue({
      ticket: null,
      loading: false,
      error: null,
    });

    const sessions = [
      makeAgentSession("lead", { id: "s1", name: "general-work" }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);

    expect(getByTestId("notification-item").textContent).toContain("general-work");
    // The ticket-title slot falls back to the session name (also shown in the meta row).
    const titleEl = within(getByTestId("notification-item")).getAllByText("general-work")[0];
    expect(titleEl.getAttribute("title")).toBe("general-work");
  });
});

describe("NotificationDropdown — error state on sendSessionInput rejection", () => {
  it("shows error message when sendSessionInput rejects", async () => {
    vi.mocked(sendSessionInput).mockRejectedValue(new Error("network error"));

    const sessions = [
      makeAgentSession("lead", {
        id: "sess-err",
        promptType: "yesno",
        promptContext: "Continue? (y/N)",
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);
    fireEvent.click(getByTestId("btn-yes"));

    await vi.waitFor(() => {
      expect(getByTestId("send-error").textContent).toBe("network error");
    });
  });

  it("clears error when user types in the text input", async () => {
    vi.mocked(sendSessionInput).mockRejectedValueOnce(new Error("network error"));

    const sessions = [
      makeAgentSession("lead", {
        id: "sess-err-clear",
        promptType: "text",
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId, queryByTestId } = utils;
    await openAndLoad(utils);

    // Trigger the error
    fireEvent.click(getByTestId("btn-send"));
    await vi.waitFor(() => {
      expect(getByTestId("send-error")).toBeTruthy();
    });

    // Typing clears the error
    fireEvent.change(getByTestId("text-input"), { target: { value: "x" } });
    expect(queryByTestId("send-error")).toBeNull();
  });
});

describe("NotificationDropdown — Sent state", () => {
  it("Yes button becomes disabled after click", async () => {
    const sessions = [
      makeAgentSession("lead", {
        id: "sess-sent",
        promptType: "yesno",
        promptContext: "Continue? (y/N)",
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId } = utils;
    // Let the prompt fetch settle on real timers before faking them.
    await openAndLoad(utils);

    vi.useFakeTimers();

    try {
      const yesBtn = getByTestId("btn-yes") as HTMLButtonElement;
      expect(yesBtn.disabled).toBe(false);

      fireEvent.click(yesBtn);

      // After async sendSessionInput resolves, setSent(true) is called
      await vi.waitFor(() => {
        expect(yesBtn.disabled).toBe(true);
      });

      // After the 1s timeout, the button reverts
      vi.runAllTimers();
      await vi.waitFor(() => {
        expect(yesBtn.disabled).toBe(false);
      });
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("NotificationDropdown — select prompt delta variants", () => {
  // currentIndex = 1 (❯ Option B)
  const selectContext = "? Pick one\n  Option A\n❯ Option B\n  Option C";

  it("clicking the already-selected option sends only \\r (zero delta)", async () => {
    const agentName = "lead";
    const sessionId = "sess-select-zero";
    const sessions = [
      makeAgentSession(agentName, {
        id: sessionId,
        promptType: "select",
        promptContext: selectContext,
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);

    // Click Option B (index 1) — delta = 0, just \r
    fireEvent.click(getByTestId("btn-option-1"));

    await vi.waitFor(() => {
      expect(sendSessionInput).toHaveBeenCalledWith(agentName, sessionId, "\r");
    });
  });

  it("clicking an earlier option sends up-arrow sequence (negative delta)", async () => {
    const agentName = "lead";
    const sessionId = "sess-select-up";
    const sessions = [
      makeAgentSession(agentName, {
        id: sessionId,
        promptType: "select",
        promptContext: selectContext,
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);

    // Click Option A (index 0) — delta = 0 - 1 = -1, one up arrow + \r
    fireEvent.click(getByTestId("btn-option-0"));

    await vi.waitFor(() => {
      expect(sendSessionInput).toHaveBeenCalledWith(agentName, sessionId, "\x1b[A\r");
    });
  });

  it("clicking an option two steps away sends two arrow keys (multi-step delta)", async () => {
    const agentName = "lead";
    const sessionId = "sess-select-multi";
    // currentIndex = 0 (❯ Option A)
    const multiStepContext = "? Pick one\n❯ Option A\n  Option B\n  Option C";
    const sessions = [
      makeAgentSession(agentName, {
        id: sessionId,
        promptType: "select",
        promptContext: multiStepContext,
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);

    // Click Option C (index 2) — delta = 2, two down arrows + \r
    fireEvent.click(getByTestId("btn-option-2"));

    await vi.waitFor(() => {
      expect(sendSessionInput).toHaveBeenCalledWith(agentName, sessionId, "\x1b[B\x1b[B\r");
    });
  });
});


describe("NotificationDropdown — text input Enter key submission", () => {
  it("pressing Enter in the text input calls sendSessionInput with typed text + \\r", async () => {
    const agentName = "lead";
    const sessionId = "sess-enter";
    const sessions = [
      makeAgentSession(agentName, {
        id: sessionId,
        promptType: "text",
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);

    const input = getByTestId("text-input") as HTMLInputElement;
    fireEvent.change(input, { target: { value: "hello" } });
    fireEvent.keyDown(input, { key: "Enter" });

    await vi.waitFor(() => {
      expect(sendSessionInput).toHaveBeenCalledWith(agentName, sessionId, "hello\r");
    });
  });
});

describe("NotificationDropdown — unknown promptType fallback", () => {
  it("renders no controls when promptType is unrecognized", async () => {
    const sessions = [
      makeAgentSession("lead", {
        id: "sess-unknown",
        promptType: "unknown-type" as never,
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId, queryByTestId } = utils;
    await openAndLoad(utils);

    expect(queryByTestId("btn-yes")).toBeNull();
    expect(queryByTestId("btn-no")).toBeNull();
    expect(queryByTestId("btn-option-0")).toBeNull();
    expect(queryByTestId("btn-send")).toBeNull();
    expect(queryByTestId("text-input")).toBeNull();
  });
});

describe("NotificationDropdown — yesno with empty promptContext", () => {
  it("renders Yes/No buttons but no promptContext pre-block when promptContext is empty", async () => {
    const sessions = [
      makeAgentSession("lead", {
        id: "sess-yesno-empty",
        promptType: "yesno",
        promptContext: "",
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId } = utils;
    await openAndLoad(utils);

    expect(getByTestId("btn-yes")).toBeTruthy();
    expect(getByTestId("btn-no")).toBeTruthy();

    // No promptContext text should appear in a <pre> element
    const item = getByTestId("notification-item");
    expect(item.querySelector("pre")).toBeNull();
  });
});

describe("NotificationDropdown — timer leak on unmount (#496)", () => {
  it("does not leave a pending setSent timer after the component unmounts", async () => {
    const sessions = [
      makeAgentSession("lead", {
        id: "sess-timer-leak",
        promptType: "yesno",
        promptContext: "Continue? (y/N)",
      }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId, unmount } = utils;
    // Let the prompt fetch settle on real timers before faking them.
    await openAndLoad(utils);

    vi.useFakeTimers();

    try {
      const yesBtn = getByTestId("btn-yes") as HTMLButtonElement;
      fireEvent.click(yesBtn);

      // Wait for sendSessionInput to resolve so that setSent(true) and the
      // bare setTimeout(() => setSent(false), 1000) are both scheduled.
      await vi.waitFor(() => {
        expect(yesBtn.disabled).toBe(true);
      });

      // Unmount before the 1-second timer fires.
      unmount();

      // With the current implementation there is no cleanup, so the timer
      // is still pending.  After the fix (clearTimeout in a useEffect return),
      // the timer must have been cancelled and the count must be 0.
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      vi.useRealTimers();
    }
  });
});

// ---------------------------------------------------------------------------
// Per-session prompt fetch (#685): the bulk list is metadata-only
// ---------------------------------------------------------------------------

describe("NotificationDropdown — per-session prompt fetch (#685)", () => {
  it("does not fetch any session while the dropdown is closed", () => {
    const sessions = [makeAgentSession("lead", { id: "s1" })];
    render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    expect(fetchSession).not.toHaveBeenCalled();
  });

  it("fetches each waiting session once when the dropdown opens", async () => {
    const sessions = [
      makeAgentSession("lead", { id: "s1", promptType: "yesno", promptContext: "A?" }),
      makeAgentSession("mac", { id: "s2", promptType: "text" }),
    ];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    await openAndLoad(utils);

    expect(fetchSession).toHaveBeenCalledTimes(2);
    expect(fetchSession).toHaveBeenCalledWith("lead", "s1");
    expect(fetchSession).toHaveBeenCalledWith("mac", "s2");
  });

  it("shows a loading line first, then the fetched prompt text and controls", async () => {
    let resolveFetch: (s: Session) => void = () => {};
    const session = makeSession({ id: "s1", promptType: "yesno", promptContext: "Proceed? (y/N)" });
    vi.mocked(fetchSession).mockImplementation(
      () => new Promise<Session>((resolve) => { resolveFetch = resolve; }),
    );
    // The list item itself carries no prompt fields.
    const sessions: AgentSession[] = [
      { agentName: "lead", session: makeSession({ id: "s1", promptType: undefined, promptContext: undefined }) },
    ];
    const { getByTestId, queryByTestId, findByText, queryByText } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    fireEvent.click(getByTestId("notification-trigger"));

    // Loading state: dimmed placeholder, no prompt text, no controls yet.
    expect(getByTestId("prompt-loading").textContent).toBe("Loading prompt…");
    expect(queryByText("Proceed? (y/N)")).toBeNull();
    expect(queryByTestId("btn-yes")).toBeNull();
    expect(queryByTestId("text-input")).toBeNull();

    await act(async () => {
      resolveFetch(session);
    });

    expect(await findByText("Proceed? (y/N)")).toBeTruthy();
    expect(queryByTestId("prompt-loading")).toBeNull();
    expect(getByTestId("btn-yes")).toBeTruthy();
    expect(getByTestId("btn-no")).toBeTruthy();
  });

  it("renders select options from the fetched promptContext", async () => {
    const sessions = [
      makeAgentSession("lead", {
        id: "s-sel",
        promptType: "select",
        promptContext: "? Pick one\n  Alpha\n❯ Beta",
      }),
    ];
    const { getByTestId, findByText } = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    fireEvent.click(getByTestId("notification-trigger"));

    expect(await findByText("Alpha")).toBeTruthy();
    expect(await findByText("Beta")).toBeTruthy();
  });

  it("degrades gracefully on fetch error: item renders without prompt text, text input fallback", async () => {
    vi.mocked(fetchSession).mockRejectedValue(new Error("hub unavailable"));
    const sessions = [makeAgentSession("lead", { id: "s-err", name: "lead-7" })];
    const utils = render(
      <NotificationDropdown waitingSessions={sessions} projectId={undefined} projectName={null} />,
    );
    const { getByTestId, queryByTestId } = utils;
    await openAndLoad(utils);

    const item = getByTestId("notification-item");
    expect(item.textContent).toContain("lead-7");
    expect(item.querySelector("pre")).toBeNull();
    expect(queryByTestId("prompt-loading")).toBeNull();
    expect(queryByTestId("btn-yes")).toBeNull();
    // No send error is shown for a prompt fetch failure.
    expect(queryByTestId("send-error")).toBeNull();
    // The generic text input remains so the user can still answer.
    expect(getByTestId("text-input")).toBeTruthy();
    expect(getByTestId("btn-send")).toBeTruthy();
  });

  it("refetches when idleSince changes for the same session (new prompt)", async () => {
    const first = makeAgentSession("lead", {
      id: "s-idle",
      idleSince: "2026-08-23T10:00:00Z",
      promptType: "yesno",
      promptContext: "First? (y/N)",
    });
    const utils = render(
      <NotificationDropdown waitingSessions={[first]} projectId={undefined} projectName={null} />,
    );
    const { findByText, rerender, queryByText } = utils;
    await openAndLoad(utils);
    expect(await findByText("First? (y/N)")).toBeTruthy();
    expect(fetchSession).toHaveBeenCalledTimes(1);

    // Same session id, new idleSince (bulk poll saw a new prompt); registry now
    // serves the new prompt payload.
    const second = makeAgentSession("lead", {
      id: "s-idle",
      idleSince: "2026-08-23T10:05:00Z",
      promptType: "select",
      promptContext: "? Next\n❯ One\n  Two",
    });
    rerender(
      <NotificationDropdown waitingSessions={[second]} projectId={undefined} projectName={null} />,
    );

    expect(await findByText("One")).toBeTruthy();
    expect(queryByText("First? (y/N)")).toBeNull();
    expect(fetchSession).toHaveBeenCalledTimes(2);
  });

  it("does not refetch on rerender when idleSince is unchanged", async () => {
    const ws = makeAgentSession("lead", {
      id: "s-same",
      idleSince: "2026-08-23T10:00:00Z",
      promptType: "yesno",
      promptContext: "Same? (y/N)",
    });
    const utils = render(
      <NotificationDropdown waitingSessions={[ws]} projectId={undefined} projectName={null} />,
    );
    const { rerender } = utils;
    await openAndLoad(utils);
    expect(fetchSession).toHaveBeenCalledTimes(1);

    // A fresh object with identical data (as a bulk poll would produce).
    rerender(
      <NotificationDropdown
        waitingSessions={[{ ...ws, session: { ...ws.session } }]}
        projectId={undefined}
        projectName={null}
      />,
    );
    await waitFor(() => expect(utils.queryByTestId("prompt-loading")).toBeNull());
    expect(fetchSession).toHaveBeenCalledTimes(1);
  });
});
