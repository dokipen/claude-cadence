// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, fireEvent, screen, waitFor, cleanup } from "@testing-library/react";
import type { AgentSession } from "../hooks/useAllSessions";

const { mockFetchConfig, mockAgents } = vi.hoisted(() => ({
  mockFetchConfig: vi.fn(),
  mockAgents: { value: [] as unknown[] },
}));

vi.mock("../styles/agentd-instances.module.css", () => ({ default: {} }));

vi.mock("../api/agentHubClient", () => {
  class HubError extends Error {
    constructor(public status: number, message: string) {
      super(message);
    }
  }
  return { fetchAgentConfig: mockFetchConfig, HubError };
});

vi.mock("../hooks/useAgents", () => ({
  useAgents: () => ({ agents: mockAgents.value, loading: false, error: null }),
}));

import { HubError } from "../api/agentHubClient";
import { AgentdInstances } from "./AgentdInstances";

const agent = (over: Record<string, unknown>) => ({
  name: "a1",
  profiles: {},
  status: "online",
  lastSeen: new Date().toISOString(),
  version: "1.2.3",
  hostname: "box1",
  os: "linux",
  arch: "amd64",
  ...over,
});

const sess = (agentName: string, state: string, id: string) =>
  ({ agentName, session: { id, state } }) as unknown as AgentSession;

const report = (over: Record<string, unknown> = {}) => ({
  name: "a1",
  status: "online",
  lastSeen: "",
  version: "1.2.3",
  hostname: "box1",
  os: "linux",
  arch: "amd64",
  path: "/etc/agentd/config.yaml",
  config: { hub: { url: "wss://hub", token: "[REDACTED]" } },
  ...over,
});

beforeEach(() => {
  mockFetchConfig.mockReset();
  mockAgents.value = [agent({}), agent({ name: "a2", status: "offline", version: "" })];
});
afterEach(cleanup);

const sessions = [
  sess("a1", "running", "1"),
  sess("a1", "creating", "2"),
  sess("a1", "stopped", "3"),
  sess("a1", "error", "4"),
  sess("a2", "stopped", "5"),
];

describe("AgentdInstances", () => {
  it("lists instances with version, host, and live session count", () => {
    render(<AgentdInstances sessions={sessions} />);
    expect(screen.getByTestId("agentd-row-a1").textContent).toContain("1.2.3");
    expect(screen.getByTestId("agentd-row-a1").textContent).toContain("box1 · linux/amd64");
    expect(screen.getByTestId("agentd-status-a2").textContent).toBe("offline");
    expect(screen.getByTestId("agentd-sessions-a1").textContent).toBe("2");
    expect(screen.getByTestId("agentd-sessions-a2").textContent).toBe("0");
    expect(mockFetchConfig).not.toHaveBeenCalled();
  });

  it("fetches and shows path and config on selection, rendering redaction", async () => {
    mockFetchConfig.mockResolvedValue(report());
    render(<AgentdInstances sessions={sessions} />);
    fireEvent.click(screen.getByRole("button", { name: "a1" }));
    await waitFor(() => expect(screen.getByTestId("agentd-config-path").textContent).toBe("/etc/agentd/config.yaml"));
    expect(mockFetchConfig).toHaveBeenCalledWith("a1");
    const json = screen.getByTestId("agentd-config-json");
    expect(json.textContent).toContain("wss://hub");
    expect(json.textContent).toContain("[REDACTED]");
  });

  it("labels the pane and refetches on Refresh", async () => {
    mockFetchConfig.mockResolvedValue(report());
    render(<AgentdInstances sessions={sessions} />);
    fireEvent.click(screen.getByRole("button", { name: "a1" }));
    expect((await screen.findByTestId("agentd-config-asof")).textContent).toContain("Config as of last registration");
    expect(mockFetchConfig).toHaveBeenCalledTimes(1);
    fireEvent.click(screen.getByTestId("agentd-config-refresh"));
    await waitFor(() => expect(mockFetchConfig).toHaveBeenCalledTimes(2));
  });

  it("links to the install instructions page when instances exist", () => {
    render(<AgentdInstances sessions={sessions} />);
    expect(screen.getByTestId("agentd-row-a1")).toBeTruthy();
    const link = screen.getByRole("link", { name: "Install agentd" });
    expect(link.getAttribute("href")).toBe("/install.html");
  });

  it("links to the install instructions page in the empty state", () => {
    mockAgents.value = [];
    render(<AgentdInstances sessions={[]} />);
    expect(screen.getByText("No agentd instances registered.")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Install agentd" }).getAttribute("href")).toBe("/install.html");
  });

  it("has no edit controls", async () => {
    mockFetchConfig.mockResolvedValue(report());
    render(<AgentdInstances sessions={sessions} />);
    fireEvent.click(screen.getByRole("button", { name: "a1" }));
    await screen.findByTestId("agentd-config-pane");
    expect(screen.queryByRole("textbox")).toBeNull();
    expect(screen.queryByRole("button", { name: /edit|save|update|apply|put/i })).toBeNull();
  });

  it("shows a message when the endpoint 404s", async () => {
    mockFetchConfig.mockRejectedValue(new HubError(404, "unknown agent"));
    render(<AgentdInstances sessions={sessions} />);
    fireEvent.click(screen.getByRole("button", { name: "a2" }));
    expect((await screen.findByTestId("agentd-config-offline")).textContent).toBe(
      "Agent is offline and no config is available.",
    );
  });

  it("shows last-known config with an offline notice", async () => {
    mockFetchConfig.mockResolvedValue(report({ name: "a2", status: "offline" }));
    render(<AgentdInstances sessions={sessions} />);
    fireEvent.click(screen.getByRole("button", { name: "a2" }));
    await screen.findByTestId("agentd-offline-notice");
    expect(screen.getByTestId("agentd-config-json")).toBeTruthy();
  });

  it("explains a null config", async () => {
    mockFetchConfig.mockResolvedValue(report({ config: null }));
    render(<AgentdInstances sessions={sessions} />);
    fireEvent.click(screen.getByRole("button", { name: "a1" }));
    expect((await screen.findByTestId("agentd-config-missing")).textContent).toBe(
      "This agentd has not reported its config (older version).",
    );
  });

  it("shows other errors", async () => {
    mockFetchConfig.mockRejectedValue(new HubError(500, "boom"));
    render(<AgentdInstances sessions={sessions} />);
    fireEvent.click(screen.getByRole("button", { name: "a1" }));
    expect((await screen.findByTestId("agentd-config-error")).textContent).toBe("boom");
  });
});
