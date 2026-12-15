// @vitest-environment jsdom
import { describe, it, expect, vi, afterEach } from "vitest";
import { render, fireEvent, cleanup, act } from "@testing-library/react";
import { create } from "@bufbuild/protobuf";
import { AgentSchema, AgentProfileSchema, SessionSchema } from "../gen/hub/v1/hub_pb";
import { WatcherLauncher, watcherSessionName, WATCHER_PROMPTS, WATCHER_MODES } from "./WatcherLauncher";
import { createSession } from "../api/agentHubClient";
import type { Agent, AgentStatus, Session } from "../types";
import type { AgentSession } from "../hooks/useAllSessions";

vi.mock("../styles/agents.module.css", () => ({ default: {} }));

vi.mock("../api/agentHubClient", () => ({
  createSession: vi.fn(),
}));

const mockCreateSession = vi.mocked(createSession);

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const PID = "cmabcdefghijklmnopqrstuvw";
const REPO = "https://github.com/example/repo";

const profile = (repo: string, type = "claude") =>
  create(AgentProfileSchema, { description: "", repo, type });

const makeAgent = (
  name: string,
  status: AgentStatus = "online",
  profiles: Record<string, ReturnType<typeof profile>> = { "zz-claude": profile(REPO), "aa-claude": profile(`${REPO}.git`) },
): Agent =>
  create(AgentSchema, {
    name,
    profiles,
    status,
    lastSeen: "2024-01-01T00:00:00Z",
  }) as unknown as Agent;

const makeSession = (id: string, name: string, state: string, agentName = "host-b"): AgentSession => ({
  agentName,
  session: create(SessionSchema, {
    id,
    name,
    agentProfile: "default",
    state,
    createdAt: "2024-01-01T00:00:00Z",
    repoUrl: REPO,
  }),
});

function renderLauncher(overrides: Partial<React.ComponentProps<typeof WatcherLauncher>> = {}) {
  const onLaunched = vi.fn();
  const utils = render(
    <WatcherLauncher
      agents={[makeAgent("host-a"), makeAgent("host-off", "offline")]}
      sessions={[]}
      projectId={PID}
      repoUrl={REPO}
      onLaunched={onLaunched}
      {...overrides}
    />,
  );
  return { ...utils, onLaunched };
}

const buttons = (getByTestId: (id: string) => HTMLElement) => ({
  lead: getByTestId("launch-lead-watch") as HTMLButtonElement,
  refine: getByTestId("launch-refine-watch") as HTMLButtonElement,
});

describe("watcherSessionName", () => {
  it("builds per-project watcher names", () => {
    expect(watcherSessionName(PID, "lead")).toBe(`${PID}-lead-watcher`);
    expect(watcherSessionName(PID, "refine")).toBe(`${PID}-refine-watcher`);
  });
});

describe("WatcherLauncher", () => {
  it("lists online agents only, with no placeholder", () => {
    const { getByTestId, getByLabelText } = renderLauncher();
    const select = getByTestId("watcher-host-select") as HTMLSelectElement;
    expect(getByLabelText("Host")).toBe(select);
    const values = Array.from(select.options).map((o) => o.value);
    expect(values).toEqual(["host-a"]);
  });

  it("defaults to the first online host (ticket 867)", () => {
    const { getByTestId } = renderLauncher({
      agents: [makeAgent("host-off", "offline"), makeAgent("host-b"), makeAgent("host-a")],
    });
    expect((getByTestId("watcher-host-select") as HTMLSelectElement).value).toBe("host-b");
    expect(buttons(getByTestId).lead.disabled).toBe(false);
  });

  it("defaults to the first online host with a Claude profile for the repo", () => {
    const noClaude = makeAgent("host-a", "online", { shell: profile(REPO, "shell") });
    const { getByTestId } = renderLauncher({ agents: [noClaude, makeAgent("host-b")] });
    expect((getByTestId("watcher-host-select") as HTMLSelectElement).value).toBe("host-b");
    expect(buttons(getByTestId).lead.disabled).toBe(false);
  });

  it("applies the default once the agent list loads", () => {
    const { getByTestId, rerender } = renderLauncher({ agents: [] });
    const select = getByTestId("watcher-host-select") as HTMLSelectElement;
    expect(select.disabled).toBe(true);
    expect(select.options[0].textContent).toBe("no hosts online");
    expect(buttons(getByTestId).lead.disabled).toBe(true);
    rerender(
      <WatcherLauncher agents={[makeAgent("host-a")]} sessions={[]} projectId={PID} repoUrl={REPO} onLaunched={vi.fn()} />,
    );
    expect((getByTestId("watcher-host-select") as HTMLSelectElement).value).toBe("host-a");
    expect(buttons(getByTestId).lead.disabled).toBe(false);
  });

  it("renders nothing without a project or repo", () => {
    const { queryByTestId, rerender } = renderLauncher({ projectId: undefined });
    expect(queryByTestId("watcher-launcher")).toBeNull();
    rerender(<WatcherLauncher agents={[makeAgent("host-a")]} sessions={[]} projectId={PID} onLaunched={vi.fn()} />);
    expect(queryByTestId("watcher-launcher")).toBeNull();
  });

  it("enables buttons for the default host without touching the dropdown", () => {
    const { getByTestId, queryByTestId } = renderLauncher();
    const b = buttons(getByTestId);
    expect(b.lead.disabled).toBe(false);
    expect(b.refine.disabled).toBe(false);
    expect(queryByTestId("watcher-profile-hint")).toBeNull();
  });

  it("shows a hint and keeps buttons disabled when the host has no matching profile", () => {
    const agent = makeAgent("host-c", "online", {
      shell: profile(REPO, "shell"),
      other: profile("https://github.com/example/other"),
      norepo: profile(""),
    });
    const { getByTestId } = renderLauncher({ agents: [agent] });
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "host-c" } });
    expect(getByTestId("watcher-profile-hint").textContent).toContain("host-c");
    const b = buttons(getByTestId);
    expect(b.lead.disabled).toBe(true);
    expect(b.refine.disabled).toBe(true);
  });

  it("launches lead-watch with the first matching profile by key", async () => {
    const session = create(SessionSchema, { id: "s1", name: `${PID}-lead-watcher`, state: "creating" }) as Session;
    mockCreateSession.mockResolvedValueOnce(session);
    const { getByTestId, onLaunched } = renderLauncher();
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "host-a" } });
    await act(async () => {
      fireEvent.click(getByTestId("launch-lead-watch"));
    });
    expect(mockCreateSession).toHaveBeenCalledWith("host-a", "aa-claude", `${PID}-lead-watcher`, [
      "/cadence:lead-watch",
    ]);
    expect(onLaunched).toHaveBeenCalledWith(session, "host-a");
  });

  it("launches refine-watch", async () => {
    const session = create(SessionSchema, { id: "s2", name: `${PID}-refine-watcher`, state: "creating" }) as Session;
    mockCreateSession.mockResolvedValueOnce(session);
    const { getByTestId, onLaunched } = renderLauncher();
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "host-a" } });
    await act(async () => {
      fireEvent.click(getByTestId("launch-refine-watch"));
    });
    expect(mockCreateSession).toHaveBeenCalledWith("host-a", "aa-claude", `${PID}-refine-watcher`, [
      WATCHER_PROMPTS.refine,
    ]);
    expect(WATCHER_PROMPTS.refine).toBe("/cadence:refine-watch");
    expect(onLaunched).toHaveBeenCalledWith(session, "host-a");
  });

  it("shows Launching… while the request is pending", async () => {
    let resolve: (s: Session) => void = () => {};
    mockCreateSession.mockReturnValueOnce(new Promise<Session>((r) => { resolve = r; }));
    const { getByTestId } = renderLauncher();
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "host-a" } });
    act(() => {
      fireEvent.click(getByTestId("launch-lead-watch"));
    });
    const b = buttons(getByTestId);
    expect(b.lead.textContent).toBe("Launching…");
    expect(b.lead.disabled).toBe(true);
    await act(async () => {
      resolve(create(SessionSchema, { id: "s3" }) as Session);
    });
    expect(buttons(getByTestId).lead.textContent).toBe("Launch lead-watch");
  });

  it("disables a mode whose watcher is running or creating on any host", () => {
    const { getByTestId } = renderLauncher({
      sessions: [
        makeSession("w1", `${PID}-lead-watcher`, "running", "host-b"),
        makeSession("w2", `${PID}-refine-watcher`, "creating", "host-z"),
      ],
    });
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "host-a" } });
    const b = buttons(getByTestId);
    expect(b.lead.disabled).toBe(true);
    expect(b.lead.textContent).toContain("host-b");
    expect(b.refine.disabled).toBe(true);
    expect(b.refine.textContent).toContain("host-z");
  });

  it("ignores stopped/error watchers and other projects' watchers", () => {
    const { getByTestId } = renderLauncher({
      sessions: [
        makeSession("w1", `${PID}-lead-watcher`, "stopped"),
        makeSession("w2", `${PID}-refine-watcher`, "error"),
        makeSession("w3", "cmzzzzzzzzzzzzzzzzzzzzzzz-lead-watcher", "running"),
      ],
    });
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "host-a" } });
    const b = buttons(getByTestId);
    expect(b.lead.disabled).toBe(false);
    expect(b.lead.textContent).toBe("Launch lead-watch");
    expect(b.refine.disabled).toBe(false);
  });

  it("shows launch errors inline and does not call onLaunched", async () => {
    mockCreateSession.mockRejectedValueOnce(new Error("hub unreachable"));
    const { getByTestId, onLaunched } = renderLauncher();
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "host-a" } });
    await act(async () => {
      fireEvent.click(getByTestId("launch-lead-watch"));
    });
    expect(getByTestId("watcher-error").textContent).toBe("hub unreachable");
    expect(onLaunched).not.toHaveBeenCalled();
  });

  it("disables the other mode while a launch is pending", async () => {
    let resolve: (s: Session) => void = () => {};
    mockCreateSession.mockReturnValueOnce(new Promise<Session>((r) => { resolve = r; }));
    const { getByTestId } = renderLauncher();
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "host-a" } });
    act(() => {
      fireEvent.click(getByTestId("launch-lead-watch"));
    });
    const b = buttons(getByTestId);
    expect(b.refine.disabled).toBe(true);
    expect(b.refine.textContent).toBe("Launch refine-watch");
    await act(async () => {
      resolve(create(SessionSchema, { id: "s4" }) as Session);
    });
    expect(buttons(getByTestId).refine.disabled).toBe(false);
  });

  it("re-enables the button after a failure and clears the error on a later success", async () => {
    mockCreateSession.mockRejectedValueOnce(new Error("hub unreachable"));
    const { getByTestId, queryByTestId, onLaunched } = renderLauncher();
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "host-a" } });
    await act(async () => {
      fireEvent.click(getByTestId("launch-lead-watch"));
    });
    const b = buttons(getByTestId);
    expect(b.lead.textContent).toBe("Launch lead-watch");
    expect(b.lead.disabled).toBe(false);
    expect(getByTestId("watcher-error").textContent).toBe("hub unreachable");

    const session = create(SessionSchema, { id: "s5", name: `${PID}-lead-watcher` }) as Session;
    mockCreateSession.mockResolvedValueOnce(session);
    await act(async () => {
      fireEvent.click(getByTestId("launch-lead-watch"));
    });
    expect(queryByTestId("watcher-error")).toBeNull();
    expect(onLaunched).toHaveBeenCalledWith(session, "host-a");
  });

  it("shows a generic message for a non-Error rejection", async () => {
    mockCreateSession.mockRejectedValueOnce("boom");
    const { getByTestId } = renderLauncher();
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "host-a" } });
    await act(async () => {
      fireEvent.click(getByTestId("launch-lead-watch"));
    });
    expect(getByTestId("watcher-error").textContent).toBe("Failed to launch watcher");
  });

  it("starts only one launch on a double click", async () => {
    let resolve: (s: Session) => void = () => {};
    mockCreateSession.mockReturnValueOnce(new Promise<Session>((r) => { resolve = r; }));
    const { getByTestId } = renderLauncher();
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "host-a" } });
    const lead = getByTestId("launch-lead-watch");
    act(() => {
      fireEvent.click(lead);
      fireEvent.click(lead);
    });
    expect(mockCreateSession).toHaveBeenCalledTimes(1);
    await act(async () => {
      resolve(create(SessionSchema, { id: "s6" }) as Session);
    });
    expect(mockCreateSession).toHaveBeenCalledTimes(1);
  });

  it("sets a title only on the running label", () => {
    const { getByTestId } = renderLauncher({
      sessions: [makeSession("w1", `${PID}-lead-watcher`, "running", "host-b")],
    });
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "host-a" } });
    const b = buttons(getByTestId);
    expect(b.lead.getAttribute("title")).toBe("lead-watch running on host-b");
    expect(b.refine.hasAttribute("title")).toBe(false);
  });

  it("moves the selection to the first online host when the selected host goes offline", () => {
    const agents = [makeAgent("host-a"), makeAgent("host-b")];
    const { getByTestId, rerender } = renderLauncher({ agents });
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "host-b" } });
    expect((getByTestId("watcher-host-select") as HTMLSelectElement).value).toBe("host-b");
    rerender(
      <WatcherLauncher
        agents={[makeAgent("host-a"), makeAgent("host-b", "offline")]}
        sessions={[]}
        projectId={PID}
        repoUrl={REPO}
        onLaunched={vi.fn()}
      />,
    );
    expect((getByTestId("watcher-host-select") as HTMLSelectElement).value).toBe("host-a");
    expect(buttons(getByTestId).lead.disabled).toBe(false);
  });

  it("shows a disabled placeholder when the only host goes offline", () => {
    const { getByTestId, rerender } = renderLauncher();
    expect(buttons(getByTestId).lead.disabled).toBe(false);
    rerender(
      <WatcherLauncher
        agents={[makeAgent("host-a", "offline")]}
        sessions={[]}
        projectId={PID}
        repoUrl={REPO}
        onLaunched={vi.fn()}
      />,
    );
    const select = getByTestId("watcher-host-select") as HTMLSelectElement;
    expect(select.value).toBe("");
    expect(select.disabled).toBe(true);
    expect(select.options[0].textContent).toBe("no hosts online");
    expect(buttons(getByTestId).lead.disabled).toBe(true);
  });
});

describe("WatcherLauncher profile choice (#832)", () => {
  const heavy = () =>
    makeAgent("heavy", "online", {
      "repo-agy": profile(REPO, "agent"),
      "repo-claude": profile(REPO, "agent"),
      "repo-codex": profile(REPO, "agent"),
      "repo-gemini": profile(REPO, "agent"),
      "repo-shell": profile(REPO, "shell"),
    });

  it.each(WATCHER_MODES)(
    "launches %s-watch with <repo>-claude when the host also has agy, codex and gemini profiles",
    async (mode) => {
      const session = create(SessionSchema, { id: "s9", name: `${PID}-${mode}-watcher`, state: "creating" }) as Session;
      mockCreateSession.mockResolvedValueOnce(session);
      const { getByTestId } = renderLauncher({ agents: [heavy()] });
      fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "heavy" } });
      expect(getByTestId("watcher-profile").textContent).toBe("Profile: repo-claude");
      await act(async () => {
        fireEvent.click(getByTestId(`launch-${mode}-watch`));
      });
      expect(mockCreateSession).toHaveBeenCalledWith("heavy", "repo-claude", `${PID}-${mode}-watcher`, [
        WATCHER_PROMPTS[mode],
      ]);
    },
  );

  it("updates the profile line when the host changes", () => {
    const other = makeAgent("plain", "online", { "repo-claude-opus": profile(REPO, "agent") });
    const { getByTestId } = renderLauncher({ agents: [heavy(), other] });
    expect(getByTestId("watcher-profile").textContent).toBe("Profile: repo-claude");
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "heavy" } });
    expect(getByTestId("watcher-profile").textContent).toBe("Profile: repo-claude");
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "plain" } });
    expect(getByTestId("watcher-profile").textContent).toBe("Profile: repo-claude-opus");
  });

  it("disables the buttons with a hint when the host has only agy/codex/gemini profiles", () => {
    const agent = makeAgent("heavy", "online", {
      "repo-agy": profile(REPO, "agent"),
      "repo-codex": profile(REPO, "agent"),
      "repo-gemini": profile(REPO, "agent"),
      "repo-shell": profile(REPO, "shell"),
      claude: profile("", "agent"),
    });
    const { getByTestId, queryByTestId } = renderLauncher({ agents: [agent] });
    fireEvent.change(getByTestId("watcher-host-select"), { target: { value: "heavy" } });
    expect(getByTestId("watcher-profile-hint").textContent).toBe("No Claude profile for this project on heavy");
    expect(queryByTestId("watcher-profile")).toBeNull();
    const b = buttons(getByTestId);
    expect(b.lead.disabled).toBe(true);
    expect(b.refine.disabled).toBe(true);
  });
});
