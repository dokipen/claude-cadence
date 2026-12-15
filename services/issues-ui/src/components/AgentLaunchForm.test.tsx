// @vitest-environment jsdom
import { describe, it, expect, vi, afterEach } from "vitest";
import { render, fireEvent, act, cleanup } from "@testing-library/react";
import { create } from "@bufbuild/protobuf";
import { AgentSchema, AgentProfileSchema } from "../gen/hub/v1/hub_pb";
import type { Agent, AgentStatus, Session } from "../types";

vi.mock("../api/agentHubClient", () => ({
  createSession: vi.fn(),
}));

import { createSession } from "../api/agentHubClient";

vi.mock("../styles/agents.module.css", () => ({
  default: {
    launchForm: "launch-form",
    launchFormFields: "launch-form-fields",
    profileSelect: "profile-select",
    profileLabel: "profile-label",
    select: "select",
    nameInput: "name-input",
    launcherError: "launcher-error",
    launchButton: "launch-button",
  },
}));

import { AgentLaunchForm } from "./AgentLaunchForm";

const makeAgent = (
  name: string,
  status: AgentStatus,
  profiles: Record<string, string>,
): Agent =>
  create(AgentSchema, {
    name,
    status,
    lastSeen: "2024-01-01T00:00:00Z",
    profiles: Object.fromEntries(
      Object.entries(profiles).map(([profileName, repo]) => [
        profileName,
        create(AgentProfileSchema, { repo }),
      ]),
    ),
  }) as unknown as Agent;

const makeAgentWithNamedProfiles = (
  agentName: string,
  status: AgentStatus,
  profiles: Record<string, { repo: string; name?: string }>,
): Agent =>
  create(AgentSchema, {
    name: agentName,
    status,
    lastSeen: "2024-01-01T00:00:00Z",
    profiles: Object.fromEntries(
      Object.entries(profiles).map(([profileKey, { repo, name }]) => [
        profileKey,
        create(AgentProfileSchema, { repo, ...(name !== undefined ? { name } : {}) }),
      ]),
    ),
  }) as unknown as Agent;

afterEach(() => cleanup());

describe("AgentLaunchForm", () => {
  it("resets host and profile to the defaults when repoUrl changes", async () => {
    const agents = [
      makeAgent("host-a", "online", {
        "profile-a": "https://github.com/org/repo-a",
      }),
      makeAgent("host-b", "online", {
        "profile-b": "https://github.com/org/repo-b",
      }),
    ];

    const onLaunched = vi.fn();
    const { getByTestId, rerender } = render(
      <AgentLaunchForm
        agents={agents}
        onLaunched={onLaunched}
        repoUrl="https://github.com/org/repo-a"
      />,
    );

    // Select host-b
    await act(async () => {
      fireEvent.change(getByTestId("host-select"), {
        target: { value: "host-b" },
      });
    });
    expect((getByTestId("host-select") as HTMLSelectElement).value).toBe(
      "host-b",
    );

    // Switch to repo-b — host and profile go back to the defaults
    await act(async () => {
      rerender(
        <AgentLaunchForm
          agents={agents}
          onLaunched={onLaunched}
          repoUrl="https://github.com/org/repo-b"
        />,
      );
    });

    // host-a has no profile for repo-b, so the default is host-b, the first
    // online host with a usable profile.
    expect((getByTestId("host-select") as HTMLSelectElement).value).toBe("host-b");
    expect((getByTestId("profile-select") as HTMLSelectElement).value).toBe("profile-b");
    expect((getByTestId("launch-submit") as HTMLButtonElement).disabled).toBe(false);

    // Picking host-a (no profile for repo-b) shows the empty-profile state.
    await act(async () => {
      fireEvent.change(getByTestId("host-select"), { target: { value: "host-a" } });
    });
    const profileSelect = getByTestId("profile-select") as HTMLSelectElement;
    expect(profileSelect.value).toBe("");
    expect(profileSelect.disabled).toBe(true);
    expect(profileSelect.options[0].textContent).toBe("no profiles");
    expect((getByTestId("launch-submit") as HTMLButtonElement).disabled).toBe(true);
  });

  it("shows profiles from pre-filtered agents (filtering is server-side)", async () => {
    // The agents prop is already filtered server-side: only profile-match is present.
    const agents = [
      makeAgent("host-a", "online", {
        "profile-match": "https://github.com/org/repo-a",
      }),
    ];

    const { getByTestId, queryByRole } = render(
      <AgentLaunchForm
        agents={agents}
        onLaunched={vi.fn()}
        repoUrl="https://github.com/org/repo-a"
      />,
    );

    await act(async () => {
      fireEvent.change(getByTestId("host-select"), {
        target: { value: "host-a" },
      });
    });

    const profileSelect = getByTestId("profile-select");
    const options = Array.from(profileSelect.querySelectorAll("option")).map(
      (o) => o.value,
    );
    expect(options).toContain("profile-match");
    expect(options).not.toContain("profile-other");
    void queryByRole; // suppress unused warning
  });

  it("shows all profiles when no repoUrl is provided", async () => {
    const agents = [
      makeAgent("host-a", "online", {
        "profile-x": "https://github.com/org/repo-a",
        "profile-y": "https://github.com/org/repo-b",
      }),
    ];

    const { getByTestId } = render(
      <AgentLaunchForm agents={agents} onLaunched={vi.fn()} />,
    );

    await act(async () => {
      fireEvent.change(getByTestId("host-select"), {
        target: { value: "host-a" },
      });
    });

    const profileSelect = getByTestId("profile-select");
    const options = Array.from(profileSelect.querySelectorAll("option")).map(
      (o) => o.value,
    );
    expect(options).toContain("profile-x");
    expect(options).toContain("profile-y");
  });

  it("shows profiles from the online agent, not the offline agent with the same name", async () => {
    // The offline agent appears FIRST in the array and has "offline-profile".
    // The online agent appears SECOND and has "online-profile".
    // With the bug (agents.find instead of onlineAgents.find), the offline
    // agent's profiles are returned because it is earlier in the array.
    const agents = [
      makeAgent("agent-1", "offline", { "offline-profile": "https://github.com/org/repo" }),
      makeAgent("agent-1", "online",  { "online-profile":  "https://github.com/org/repo" }),
    ];

    const { getByTestId } = render(
      <AgentLaunchForm agents={agents} onLaunched={vi.fn()} />,
    );

    await act(async () => {
      fireEvent.change(getByTestId("host-select"), {
        target: { value: "agent-1" },
      });
    });

    const profileSelect = getByTestId("profile-select");
    const options = Array.from(profileSelect.querySelectorAll("option")).map(
      (o) => o.value,
    );
    expect(options).toContain("online-profile");
    expect(options).not.toContain("offline-profile");
  });

  it("prefixes the session name with projectId when provided", async () => {
    vi.mocked(createSession).mockResolvedValue({} as never);
    const agents = [makeAgent("host-a", "online", { "profile-a": "https://github.com/org/repo-a" })];
    const { getByTestId } = render(
      <AgentLaunchForm agents={agents} onLaunched={vi.fn()} projectId="cmproj0000000000000000000" />,
    );
    await act(async () => {
      fireEvent.change(getByTestId("host-select"), { target: { value: "host-a" } });
    });
    await act(async () => {
      fireEvent.change(getByTestId("profile-select"), { target: { value: "profile-a" } });
      fireEvent.change(getByTestId("name-input"), { target: { value: "My Task" } });
    });
    await act(async () => {
      fireEvent.submit(getByTestId("agent-launch-form"));
    });
    expect(createSession).toHaveBeenCalledWith("host-a", "profile-a", "cmproj0000000000000000000-my-task");
  });

  it("name input has autocomplete=off", () => {
    const agents = [
      makeAgent("host-a", "online", {
        "profile-a": "https://github.com/org/repo-a",
      }),
    ];

    const { getByTestId } = render(
      <AgentLaunchForm
        agents={agents}
        onLaunched={vi.fn()}
        repoUrl="https://github.com/org/repo-a"
      />,
    );

    const nameInput = getByTestId("name-input");
    expect(nameInput).toHaveAttribute("autocomplete", "off");
  });

  it("host-select has autocomplete=off", () => {
    const agents = [
      makeAgent("host-a", "online", {
        "profile-a": "https://github.com/org/repo-a",
      }),
    ];

    const { getByTestId } = render(
      <AgentLaunchForm
        agents={agents}
        onLaunched={vi.fn()}
        repoUrl="https://github.com/org/repo-a"
      />,
    );

    const hostSelect = getByTestId("host-select");
    expect(hostSelect).toHaveAttribute("autocomplete", "off");
  });

  it("profile-select has autocomplete=off", () => {
    const agents = [
      makeAgent("host-a", "online", {
        "profile-a": "https://github.com/org/repo-a",
      }),
    ];

    const { getByTestId } = render(
      <AgentLaunchForm
        agents={agents}
        onLaunched={vi.fn()}
        repoUrl="https://github.com/org/repo-a"
      />,
    );

    const profileSelect = getByTestId("profile-select");
    expect(profileSelect).toHaveAttribute("autocomplete", "off");
  });

  it("displays profile name as option text when profile has a name field", async () => {
    const agents = [
      makeAgentWithNamedProfiles("host-a", "online", {
        "my-profile-key": { repo: "", name: "My Display Name" },
      }),
    ];

    const { getByTestId } = render(
      <AgentLaunchForm agents={agents} onLaunched={vi.fn()} />,
    );

    await act(async () => {
      fireEvent.change(getByTestId("host-select"), {
        target: { value: "host-a" },
      });
    });

    const profileSelect = getByTestId("profile-select");
    const option = Array.from(profileSelect.querySelectorAll("option")).find(
      (o) => o.value === "my-profile-key",
    );
    expect(option).toBeTruthy();
    expect(option!.textContent).toBe("My Display Name");
  });

  it("falls back to map key as option text when profile has no name field", async () => {
    const agents = [
      makeAgentWithNamedProfiles("host-a", "online", {
        "my-profile-key": { repo: "" },
      }),
    ];

    const { getByTestId } = render(
      <AgentLaunchForm agents={agents} onLaunched={vi.fn()} />,
    );

    await act(async () => {
      fireEvent.change(getByTestId("host-select"), {
        target: { value: "host-a" },
      });
    });

    const profileSelect = getByTestId("profile-select");
    const option = Array.from(profileSelect.querySelectorAll("option")).find(
      (o) => o.value === "my-profile-key",
    );
    expect(option).toBeTruthy();
    expect(option!.textContent).toBe("my-profile-key");
  });
});

describe("AgentLaunchForm profile filtering by repoUrl", () => {
  it("excludes a non-matching repo-scoped profile when repoUrl is provided", async () => {
    // host-a has one generic profile and one profile scoped to a different repo.
    // When repoUrl is org/repo-a, the non-matching repo-scoped profile must NOT appear.
    const agents = [
      makeAgent("host-a", "online", {
        "generic-profile": "",
        "other-repo-profile": "https://github.com/org/repo-b",
      }),
    ];

    const { getByTestId } = render(
      <AgentLaunchForm
        agents={agents}
        onLaunched={vi.fn()}
        repoUrl="https://github.com/org/repo-a"
      />,
    );

    await act(async () => {
      fireEvent.change(getByTestId("host-select"), {
        target: { value: "host-a" },
      });
    });

    const profileSelect = getByTestId("profile-select");
    const options = Array.from(profileSelect.querySelectorAll("option")).map(
      (o) => o.value,
    );
    expect(options).toContain("generic-profile");
    expect(options).not.toContain("other-repo-profile");
  });

  it("includes a generic (empty-repo) profile when repoUrl is provided", async () => {
    const agents = [
      makeAgent("host-a", "online", {
        "generic-profile": "",
      }),
    ];

    const { getByTestId } = render(
      <AgentLaunchForm
        agents={agents}
        onLaunched={vi.fn()}
        repoUrl="https://github.com/org/repo-a"
      />,
    );

    await act(async () => {
      fireEvent.change(getByTestId("host-select"), {
        target: { value: "host-a" },
      });
    });

    const profileSelect = getByTestId("profile-select");
    const options = Array.from(profileSelect.querySelectorAll("option")).map(
      (o) => o.value,
    );
    expect(options).toContain("generic-profile");
  });

  it("includes a matching repo-scoped profile when repoUrl is provided", async () => {
    const agents = [
      makeAgent("host-a", "online", {
        "matching-profile": "https://github.com/org/repo-a",
        "unrelated-profile": "https://github.com/org/repo-z",
      }),
    ];

    const { getByTestId } = render(
      <AgentLaunchForm
        agents={agents}
        onLaunched={vi.fn()}
        repoUrl="https://github.com/org/repo-a"
      />,
    );

    await act(async () => {
      fireEvent.change(getByTestId("host-select"), {
        target: { value: "host-a" },
      });
    });

    const profileSelect = getByTestId("profile-select");
    const options = Array.from(profileSelect.querySelectorAll("option")).map(
      (o) => o.value,
    );
    expect(options).toContain("matching-profile");
    expect(options).not.toContain("unrelated-profile");
  });

  it("shows only generic profiles when agent has a mix and repoUrl does not match any repo-scoped profile", async () => {
    // host-a has two repo-scoped profiles (neither matches) and one generic profile.
    const agents = [
      makeAgent("host-a", "online", {
        "generic-profile": "",
        "repo-b-profile": "https://github.com/org/repo-b",
        "repo-c-profile": "https://github.com/org/repo-c",
      }),
    ];

    const { getByTestId } = render(
      <AgentLaunchForm
        agents={agents}
        onLaunched={vi.fn()}
        repoUrl="https://github.com/org/repo-a"
      />,
    );

    await act(async () => {
      fireEvent.change(getByTestId("host-select"), {
        target: { value: "host-a" },
      });
    });

    const profileSelect = getByTestId("profile-select");
    const options = Array.from(profileSelect.querySelectorAll("option")).map(
      (o) => o.value,
    );
    expect(options).toContain("generic-profile");
    expect(options).not.toContain("repo-b-profile");
    expect(options).not.toContain("repo-c-profile");
  });
});

describe("AgentLaunchForm session name normalization", () => {
  const makeSimpleAgent = (): Agent =>
    makeAgent("host-a", "online", { "profile-a": "" });

  const fakeSession = { id: "sess-1", name: "sess-1" } as unknown as Session;

  async function fillAndSubmit(
    getByTestId: (id: string) => HTMLElement,
    nameValue: string,
  ) {
    await act(async () => {
      fireEvent.change(getByTestId("host-select"), { target: { value: "host-a" } });
    });
    await act(async () => {
      fireEvent.change(getByTestId("profile-select"), { target: { value: "profile-a" } });
    });
    await act(async () => {
      fireEvent.change(getByTestId("name-input"), { target: { value: nameValue } });
    });
    await act(async () => {
      fireEvent.submit(getByTestId("agent-launch-form"));
    });
  }

  afterEach(() => {
    cleanup();
    vi.mocked(createSession).mockReset();
  });

  it("trims and lowercases mixed-case input before calling createSession", async () => {
    vi.mocked(createSession).mockResolvedValue(fakeSession);
    const { getByTestId } = render(
      <AgentLaunchForm agents={[makeSimpleAgent()]} onLaunched={vi.fn()} />,
    );
    await fillAndSubmit(getByTestId, "  My Session  ");
    expect(vi.mocked(createSession)).toHaveBeenCalledWith("host-a", "profile-a", "my-session");
  });

  it("replaces spaces with hyphens", async () => {
    vi.mocked(createSession).mockResolvedValue(fakeSession);
    const { getByTestId } = render(
      <AgentLaunchForm agents={[makeSimpleAgent()]} onLaunched={vi.fn()} />,
    );
    await fillAndSubmit(getByTestId, "fix the bug");
    expect(vi.mocked(createSession)).toHaveBeenCalledWith("host-a", "profile-a", "fix-the-bug");
  });

  it("collapses consecutive spaces and hyphens into a single hyphen", async () => {
    vi.mocked(createSession).mockResolvedValue(fakeSession);
    const { getByTestId } = render(
      <AgentLaunchForm agents={[makeSimpleAgent()]} onLaunched={vi.fn()} />,
    );
    await fillAndSubmit(getByTestId, "fix  the--bug");
    expect(vi.mocked(createSession)).toHaveBeenCalledWith("host-a", "profile-a", "fix-the-bug");
  });

  it("passes through an already-valid slug unchanged", async () => {
    vi.mocked(createSession).mockResolvedValue(fakeSession);
    const { getByTestId } = render(
      <AgentLaunchForm agents={[makeSimpleAgent()]} onLaunched={vi.fn()} />,
    );
    await fillAndSubmit(getByTestId, "lead-42");
    expect(vi.mocked(createSession)).toHaveBeenCalledWith("host-a", "profile-a", "lead-42");
  });

  it("preserves underscores", async () => {
    vi.mocked(createSession).mockResolvedValue(fakeSession);
    const { getByTestId } = render(
      <AgentLaunchForm agents={[makeSimpleAgent()]} onLaunched={vi.fn()} />,
    );
    await fillAndSubmit(getByTestId, "my_session");
    expect(vi.mocked(createSession)).toHaveBeenCalledWith("host-a", "profile-a", "my_session");
  });

  it("shows a specific error and does not call createSession when name is whitespace-only", async () => {
    const { getByTestId, getByText } = render(
      <AgentLaunchForm agents={[makeSimpleAgent()]} onLaunched={vi.fn()} />,
    );
    await fillAndSubmit(getByTestId, "   ");
    expect(getByText("Session name cannot be empty.")).toBeTruthy();
    expect(vi.mocked(createSession)).not.toHaveBeenCalled();
  });

  it("shows a specific error and does not call createSession when name normalizes to empty", async () => {
    const { getByTestId, getByText } = render(
      <AgentLaunchForm agents={[makeSimpleAgent()]} onLaunched={vi.fn()} />,
    );
    await fillAndSubmit(getByTestId, "---");
    expect(getByText("Session name cannot be empty.")).toBeTruthy();
    expect(vi.mocked(createSession)).not.toHaveBeenCalled();
  });
});

describe("AgentLaunchForm default selections (ticket 867)", () => {
  const hostValue = (g: (id: string) => HTMLElement) => (g("host-select") as HTMLSelectElement).value;
  const profileValue = (g: (id: string) => HTMLElement) => (g("profile-select") as HTMLSelectElement).value;
  const launchDisabled = (g: (id: string) => HTMLElement) => (g("launch-submit") as HTMLButtonElement).disabled;

  afterEach(() => {
    cleanup();
    vi.mocked(createSession).mockReset();
  });

  it("preselects the first online host and its first profile once the agent list loads", async () => {
    const onLaunched = vi.fn();
    const { getByTestId, rerender } = render(<AgentLaunchForm agents={[]} onLaunched={onLaunched} />);

    // Before the list loads: disabled placeholders and Launch disabled.
    const hostSelect = getByTestId("host-select") as HTMLSelectElement;
    expect(hostSelect.disabled).toBe(true);
    expect(hostSelect.options[0].textContent).toBe("no hosts online");
    expect(launchDisabled(getByTestId)).toBe(true);

    const agents = [
      makeAgent("host-off", "offline", { "p-off": "" }),
      makeAgent("host-b", "online", { "zeta": "", "alpha": "" }),
      makeAgent("host-a", "online", { "p-a": "" }),
    ];
    await act(async () => {
      rerender(<AgentLaunchForm agents={agents} onLaunched={onLaunched} />);
    });

    expect(hostValue(getByTestId)).toBe("host-b");
    // Profiles are listed sorted by label; the first is the default.
    expect(profileValue(getByTestId)).toBe("alpha");
    expect(launchDisabled(getByTestId)).toBe(false);
    const hostOptions = Array.from((getByTestId("host-select") as HTMLSelectElement).options).map((o) => o.value);
    expect(hostOptions).toEqual(["host-b", "host-a"]);
    const profileOptions = Array.from((getByTestId("profile-select") as HTMLSelectElement).options).map((o) => o.value);
    expect(profileOptions).toEqual(["alpha", "zeta"]);
  });

  it("launches with the defaults without touching either dropdown", async () => {
    vi.mocked(createSession).mockResolvedValue({ id: "s1" } as never);
    const agents = [makeAgent("host-a", "online", { "profile-a": "" })];
    const { getByTestId } = render(<AgentLaunchForm agents={agents} onLaunched={vi.fn()} />);
    await act(async () => {
      fireEvent.change(getByTestId("name-input"), { target: { value: "task" } });
    });
    await act(async () => {
      fireEvent.submit(getByTestId("agent-launch-form"));
    });
    expect(createSession).toHaveBeenCalledWith("host-a", "profile-a", "task");
  });

  it("selects the new host's first profile when the host changes", async () => {
    const agents = [
      makeAgent("host-a", "online", { "a-1": "", "a-2": "" }),
      makeAgent("host-b", "online", { "b-2": "", "b-1": "" }),
    ];
    const { getByTestId } = render(<AgentLaunchForm agents={agents} onLaunched={vi.fn()} />);
    await act(async () => {
      fireEvent.change(getByTestId("profile-select"), { target: { value: "a-2" } });
    });
    expect(profileValue(getByTestId)).toBe("a-2");
    await act(async () => {
      fireEvent.change(getByTestId("host-select"), { target: { value: "host-b" } });
    });
    expect(hostValue(getByTestId)).toBe("host-b");
    expect(profileValue(getByTestId)).toBe("b-1");
    expect(launchDisabled(getByTestId)).toBe(false);
  });

  it("selects the host's first profile on every host change, even when profile keys are shared", async () => {
    const agents = [
      makeAgent("host-a", "online", { "p-1": "", "p-2": "" }),
      makeAgent("host-b", "online", { "p-1": "", "p-2": "" }),
    ];
    const { getByTestId } = render(<AgentLaunchForm agents={agents} onLaunched={vi.fn()} />);
    await act(async () => {
      fireEvent.change(getByTestId("profile-select"), { target: { value: "p-2" } });
    });
    await act(async () => {
      fireEvent.change(getByTestId("host-select"), { target: { value: "host-b" } });
    });
    expect(profileValue(getByTestId)).toBe("p-1");
    // Back to host-a: its first profile, not the earlier p-2 pick.
    await act(async () => {
      fireEvent.change(getByTestId("host-select"), { target: { value: "host-a" } });
    });
    expect(hostValue(getByTestId)).toBe("host-a");
    expect(profileValue(getByTestId)).toBe("p-1");
  });

  it("resets the profile to the default after a launch on the default host", async () => {
    vi.mocked(createSession).mockResolvedValue({ id: "s1" } as never);
    const agents = [makeAgent("host-a", "online", { "p-1": "", "p-2": "" })];
    const { getByTestId } = render(<AgentLaunchForm agents={agents} onLaunched={vi.fn()} />);
    await act(async () => {
      fireEvent.change(getByTestId("profile-select"), { target: { value: "p-2" } });
      fireEvent.change(getByTestId("name-input"), { target: { value: "job" } });
    });
    await act(async () => {
      fireEvent.submit(getByTestId("agent-launch-form"));
    });
    expect(createSession).toHaveBeenCalledWith("host-a", "p-2", "job");
    expect(profileValue(getByTestId)).toBe("p-1");
    expect((getByTestId("name-input") as HTMLInputElement).value).toBe("");
  });

  it("returns to the defaults after a launch", async () => {
    vi.mocked(createSession).mockResolvedValue({ id: "s1" } as never);
    const agents = [
      makeAgent("host-a", "online", { "a-1": "" }),
      makeAgent("host-b", "online", { "b-1": "", "b-2": "" }),
    ];
    const onLaunched = vi.fn();
    const { getByTestId } = render(<AgentLaunchForm agents={agents} onLaunched={onLaunched} />);
    await act(async () => {
      fireEvent.change(getByTestId("host-select"), { target: { value: "host-b" } });
    });
    await act(async () => {
      fireEvent.change(getByTestId("profile-select"), { target: { value: "b-2" } });
      fireEvent.change(getByTestId("name-input"), { target: { value: "job" } });
    });
    await act(async () => {
      fireEvent.submit(getByTestId("agent-launch-form"));
    });
    expect(createSession).toHaveBeenCalledWith("host-b", "b-2", "job");
    expect(onLaunched).toHaveBeenCalledWith({ id: "s1" }, "host-b");
    expect(hostValue(getByTestId)).toBe("host-a");
    expect(profileValue(getByTestId)).toBe("a-1");
  });

  it("keeps the picked host while it stays online, and falls back when it goes offline", async () => {
    const onLaunched = vi.fn();
    const online = [
      makeAgent("host-a", "online", { "a-1": "" }),
      makeAgent("host-b", "online", { "b-1": "" }),
    ];
    const { getByTestId, rerender } = render(<AgentLaunchForm agents={online} onLaunched={onLaunched} />);
    await act(async () => {
      fireEvent.change(getByTestId("host-select"), { target: { value: "host-b" } });
    });

    // A list refresh with the host still online keeps the pick.
    await act(async () => {
      rerender(
        <AgentLaunchForm
          agents={[makeAgent("host-a", "online", { "a-1": "" }), makeAgent("host-b", "online", { "b-1": "" })]}
          onLaunched={onLaunched}
        />,
      );
    });
    expect(hostValue(getByTestId)).toBe("host-b");

    await act(async () => {
      rerender(
        <AgentLaunchForm
          agents={[makeAgent("host-a", "online", { "a-1": "" }), makeAgent("host-b", "offline", { "b-1": "" })]}
          onLaunched={onLaunched}
        />,
      );
    });
    expect(hostValue(getByTestId)).toBe("host-a");
    expect(profileValue(getByTestId)).toBe("a-1");
    expect(launchDisabled(getByTestId)).toBe(false);
  });

  it("shows disabled placeholders and disables Launch when every host goes offline", async () => {
    const onLaunched = vi.fn();
    const { getByTestId, rerender } = render(
      <AgentLaunchForm agents={[makeAgent("host-a", "online", { "a-1": "" })]} onLaunched={onLaunched} />,
    );
    expect(launchDisabled(getByTestId)).toBe(false);
    await act(async () => {
      rerender(<AgentLaunchForm agents={[makeAgent("host-a", "offline", { "a-1": "" })]} onLaunched={onLaunched} />);
    });
    const hostSelect = getByTestId("host-select") as HTMLSelectElement;
    const profileSelect = getByTestId("profile-select") as HTMLSelectElement;
    expect(hostSelect.value).toBe("");
    expect(hostSelect.disabled).toBe(true);
    expect(hostSelect.options[0].textContent).toBe("no hosts online");
    expect(profileSelect.value).toBe("");
    expect(profileSelect.disabled).toBe(true);
    expect(profileSelect.options[0].textContent).toBe("no profiles");
    expect(launchDisabled(getByTestId)).toBe(true);
  });

  it("prefers a profile scoped to the project's repo over a repo-less one", () => {
    const repo = "https://github.com/org/repo-a";
    const agents = [makeAgent("host-a", "online", { "a-generic": "", "z-project": repo })];
    const { getByTestId } = render(<AgentLaunchForm agents={agents} onLaunched={vi.fn()} repoUrl={repo} />);
    expect(profileValue(getByTestId)).toBe("z-project");
    // The list order is unchanged: still sorted by label.
    const options = Array.from((getByTestId("profile-select") as HTMLSelectElement).options).map((o) => o.value);
    expect(options).toEqual(["a-generic", "z-project"]);
  });

  it("falls back to the first profile when none is scoped to the repo", () => {
    const repo = "https://github.com/org/repo-a";
    const agents = [makeAgent("host-a", "online", { "b-generic": "", "a-generic": "" })];
    const { getByTestId } = render(<AgentLaunchForm agents={agents} onLaunched={vi.fn()} repoUrl={repo} />);
    expect(profileValue(getByTestId)).toBe("a-generic");
  });

  it("defaults to the first online host that has a usable profile", () => {
    const repo = "https://github.com/org/repo-a";
    const agents = [
      makeAgent("host-a", "online", { other: "https://github.com/org/other" }),
      makeAgent("host-b", "online", { mine: repo }),
    ];
    const { getByTestId } = render(<AgentLaunchForm agents={agents} onLaunched={vi.fn()} repoUrl={repo} />);
    expect(hostValue(getByTestId)).toBe("host-b");
    expect(profileValue(getByTestId)).toBe("mine");
    expect(launchDisabled(getByTestId)).toBe(false);
  });

  it("does not carry a profile pick over to the fallback host", async () => {
    const onLaunched = vi.fn();
    const both = (bStatus: AgentStatus) => [
      makeAgent("host-a", "online", { "p-1": "", "p-2": "" }),
      makeAgent("host-b", bStatus, { "p-1": "", "p-2": "" }),
    ];
    const { getByTestId, rerender } = render(<AgentLaunchForm agents={both("online")} onLaunched={onLaunched} />);
    await act(async () => {
      fireEvent.change(getByTestId("host-select"), { target: { value: "host-b" } });
    });
    await act(async () => {
      fireEvent.change(getByTestId("profile-select"), { target: { value: "p-2" } });
    });
    expect(profileValue(getByTestId)).toBe("p-2");
    await act(async () => {
      rerender(<AgentLaunchForm agents={both("offline")} onLaunched={onLaunched} />);
    });
    expect(hostValue(getByTestId)).toBe("host-a");
    // host-a also has p-2, but the pick was made on host-b: use host-a's default.
    expect(profileValue(getByTestId)).toBe("p-1");
  });

  it("returns to a picked host when it comes back online", async () => {
    const onLaunched = vi.fn();
    const agentsWith = (bStatus: AgentStatus) => [
      makeAgent("host-a", "online", { "a-1": "" }),
      makeAgent("host-b", bStatus, { "b-1": "" }),
    ];
    const { getByTestId, rerender } = render(<AgentLaunchForm agents={agentsWith("online")} onLaunched={onLaunched} />);
    await act(async () => {
      fireEvent.change(getByTestId("host-select"), { target: { value: "host-b" } });
    });
    await act(async () => {
      rerender(<AgentLaunchForm agents={agentsWith("offline")} onLaunched={onLaunched} />);
    });
    expect(hostValue(getByTestId)).toBe("host-a");
    // The pick survives a short outage, e.g. a blip in the agent list.
    await act(async () => {
      rerender(<AgentLaunchForm agents={agentsWith("online")} onLaunched={onLaunched} />);
    });
    expect(hostValue(getByTestId)).toBe("host-b");
    expect(profileValue(getByTestId)).toBe("b-1");
  });

  it("shows a disabled profile placeholder and disables Launch when the host has no profiles", () => {
    const { getByTestId } = render(
      <AgentLaunchForm agents={[makeAgent("host-a", "online", {})]} onLaunched={vi.fn()} />,
    );
    expect(hostValue(getByTestId)).toBe("host-a");
    const profileSelect = getByTestId("profile-select") as HTMLSelectElement;
    expect(profileSelect.disabled).toBe(true);
    expect(profileSelect.options[0].textContent).toBe("no profiles");
    expect(launchDisabled(getByTestId)).toBe(true);
  });
});
