// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, fireEvent, screen, waitFor, cleanup } from "@testing-library/react";
import type { AgentSession } from "../hooks/useAllSessions";

const { mockFetchConfig, mockFetchHubVersion, mockAgents } = vi.hoisted(() => ({
  mockFetchConfig: vi.fn(),
  mockFetchHubVersion: vi.fn(),
  mockAgents: { value: [] as unknown[] },
}));

const UI_SHA = "adcac394a2b651d3cae21ce97b1e0d1fbc1609f1";

vi.mock("../styles/agentd-instances.module.css", () => ({ default: {} }));
vi.mock("../styles/component-versions.module.css", () => ({ default: {} }));

vi.mock("../api/agentHubClient", () => {
  class HubError extends Error {
    constructor(public status: number, message: string, public routeMissing = false) {
      super(message);
    }
  }
  return { fetchAgentConfig: mockFetchConfig, fetchHubVersion: mockFetchHubVersion, HubError };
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
  vi.stubGlobal("__BUILD_SHA__", UI_SHA);
  vi.stubGlobal("__BUILD_COMMIT_TIME__", "2026-12-02T21:34:00Z");
  mockFetchHubVersion.mockReset();
  mockFetchHubVersion.mockResolvedValue({ version: "adcac39", commitTime: "2026-12-02T21:34:00Z" });
  mockFetchConfig.mockReset();
  mockAgents.value = [agent({}), agent({ name: "a2", status: "offline", version: "" })];
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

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

  it("renders config_yaml verbatim, including comments, and highlights every redaction", async () => {
    const yaml = [
      "# agentd config — edited by hand",
      "hub:",
      "  url: wss://hub",
      "  token: '[REDACTED]'",
      "repos:",
      "  - https://[REDACTED]@github.com/o/r.git",
      "",
    ].join("\n");
    mockFetchConfig.mockResolvedValue(report({ configYaml: yaml, configSource: "file" }));
    render(<AgentdInstances sessions={sessions} />);
    fireEvent.click(screen.getByRole("button", { name: "a1" }));
    const pre = await screen.findByTestId("agentd-config-yaml");
    expect(pre.textContent).toBe(yaml);
    expect(pre.textContent).toContain("# agentd config — edited by hand");
    const marks = pre.querySelectorAll("span > span");
    expect(marks).toHaveLength(2);
    marks.forEach((m) => expect(m.textContent).toBe("[REDACTED]"));
    expect(screen.queryByTestId("agentd-config-json")).toBeNull();
    expect(screen.queryByTestId("agentd-config-parsed-notice")).toBeNull();
  });

  it("shows a notice when the YAML was rendered from the parsed config", async () => {
    mockFetchConfig.mockResolvedValue(report({ configYaml: "hub:\n  url: wss://hub\n", configSource: "parsed" }));
    render(<AgentdInstances sessions={sessions} />);
    fireEvent.click(screen.getByRole("button", { name: "a1" }));
    expect((await screen.findByTestId("agentd-config-parsed-notice")).textContent).toBe(
      "agentd did not report its config file (an older agentd, or the file is unreadable, too large or invalid) — showing the parsed config, which includes defaults and has no comments.",
    );
    expect(screen.getByTestId("agentd-config-yaml").textContent).toBe("hub:\n  url: wss://hub\n");
  });

  it("falls back to JSON when the hub sends no config_yaml", async () => {
    mockFetchConfig.mockResolvedValue(report({ configYaml: null, configSource: null }));
    render(<AgentdInstances sessions={sessions} />);
    fireEvent.click(screen.getByRole("button", { name: "a1" }));
    const json = await screen.findByTestId("agentd-config-json");
    expect(json.textContent).toContain('"url": "wss://hub"');
    expect(json.querySelectorAll("span > span")).toHaveLength(1);
    expect(screen.queryByTestId("agentd-config-yaml")).toBeNull();
    expect(screen.queryByTestId("agentd-config-parsed-notice")).toBeNull();
  });

  it("explains a null config", async () => {
    mockFetchConfig.mockResolvedValue(report({ config: null }));
    render(<AgentdInstances sessions={sessions} />);
    fireEvent.click(screen.getByRole("button", { name: "a1" }));
    expect((await screen.findByTestId("agentd-config-missing")).textContent).toBe(
      "agentd 1.2.3 is too old to report its config — redeploy agentd.",
    );
  });

  it("says agent-hub is too old when the config route is missing", async () => {
    mockFetchConfig.mockRejectedValue(new HubError(404, "Not Found", true));
    render(<AgentdInstances sessions={sessions} />);
    fireEvent.click(screen.getByRole("button", { name: "a1" }));
    expect((await screen.findByTestId("agentd-config-hub-too-old")).textContent).toBe(
      "agent-hub is too old for the config viewer — redeploy agent-hub.",
    );
    expect(screen.queryByTestId("agentd-config-offline")).toBeNull();
    expect(screen.queryByTestId("agentd-config-error")).toBeNull();
  });

  it("shows UI and agent-hub versions with no warning when they match", async () => {
    mockAgents.value = [agent({ version: "adcac39" })];
    render(<AgentdInstances sessions={sessions} />);
    await waitFor(() => expect(screen.getByTestId("version-hub").textContent).toBe("adcac39"));
    expect(screen.getByTestId("version-ui").textContent).toBe("adcac39");
    expect(screen.queryByTestId("version-warnings")).toBeNull();
    expect(screen.getByTestId("agentd-version-a1").textContent).toBe("adcac39");
  });

  it("flags an agent-hub and agentd older than the UI build", async () => {
    mockFetchHubVersion.mockResolvedValue({ version: "f476151", commitTime: "2026-12-01T00:00:00Z" });
    mockAgents.value = [agent({ version: "1111111" }), agent({ name: "a2", version: "adcac39-dirty" })];
    render(<AgentdInstances sessions={sessions} />);
    const warnings = await screen.findByTestId("version-warnings");
    expect(warnings.textContent).toContain("agent-hub f476151 is older than the UI build adcac39");
    expect(warnings.textContent).toContain("a1 (1111111)");
    expect(warnings.textContent).not.toContain("a2");
    expect(screen.getByTestId("agentd-version-a1").textContent).toContain("⚠");
    expect(screen.getByTestId("agentd-version-a1").querySelector("span")?.title).toMatch(/^Older than the UI build/);
    expect(screen.getByTestId("agentd-version-a2").textContent).toBe("adcac39-dirty");
  });

  it("does not flag an agentd newer than the UI build (#809)", async () => {
    mockAgents.value = [agent({ version: "9c6a968", commitTime: "2026-12-03T12:27:20Z" })];
    render(<AgentdInstances sessions={sessions} />);
    await waitFor(() => expect(screen.getByTestId("version-hub").textContent).toBe("adcac39"));
    expect(screen.queryByTestId("version-warnings")).toBeNull();
    expect(screen.getByTestId("agentd-version-a1").textContent).toBe("9c6a968");
  });

  it("does not flag non-sha versions such as dev", async () => {
    mockFetchHubVersion.mockResolvedValue({ version: "dev", commitTime: "" });
    render(<AgentdInstances sessions={sessions} />);
    await waitFor(() => expect(screen.getByTestId("version-hub").textContent).toBe("dev"));
    expect(screen.queryByTestId("version-warnings")).toBeNull();
    expect(screen.getByTestId("agentd-version-a1").textContent).toBe("1.2.3");
  });

  it("warns when agent-hub is too old to report its version", async () => {
    mockFetchHubVersion.mockRejectedValue(new HubError(404, "Not Found", true));
    render(<AgentdInstances sessions={sessions} />);
    expect((await screen.findByTestId("version-warnings")).textContent).toContain(
      "agent-hub is too old to report its version — redeploy agent-hub.",
    );
    expect(screen.getByTestId("version-hub").textContent).toBe("too old");
  });

  it("shows other errors", async () => {
    mockFetchConfig.mockRejectedValue(new HubError(500, "boom"));
    render(<AgentdInstances sessions={sessions} />);
    fireEvent.click(screen.getByRole("button", { name: "a1" }));
    expect((await screen.findByTestId("agentd-config-error")).textContent).toBe("boom");
  });
});
