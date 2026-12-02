// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor, cleanup, act } from "@testing-library/react";

const { mockFetchHubVersion } = vi.hoisted(() => ({ mockFetchHubVersion: vi.fn() }));

vi.mock("../styles/component-versions.module.css", () => ({ default: { stale: "stale" } }));
vi.mock("../api/agentHubClient", () => {
  class HubError extends Error {
    constructor(public status: number, message: string, public routeMissing = false) {
      super(message);
    }
  }
  return { fetchHubVersion: mockFetchHubVersion, HubError };
});

import { HubError } from "../api/agentHubClient";
import { ComponentVersions } from "./ComponentVersions";
import type { Agent } from "../types";

const UI_SHA = "adcac394a2b651d3cae21ce97b1e0d1fbc1609f1";
const agent = (name: string, version: string) => ({ name, version }) as unknown as Agent;

beforeEach(() => {
  vi.stubGlobal("__BUILD_SHA__", UI_SHA);
  mockFetchHubVersion.mockReset();
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("ComponentVersions", () => {
  it("renders nothing in warnings mode when everything matches", async () => {
    mockFetchHubVersion.mockResolvedValue("adcac39");
    const { container } = render(<ComponentVersions agents={[agent("a1", "adcac39")]} mode="warnings" />);
    // Flush the resolved fetch and its state update before asserting.
    await act(async () => {
      await mockFetchHubVersion.mock.results[0].value;
    });
    expect(container.textContent).toBe("");
  });

  it("shows the hub-differs warning in warnings mode after the fetch resolves", async () => {
    mockFetchHubVersion.mockResolvedValue("f476151");
    render(<ComponentVersions agents={[agent("a1", "adcac39")]} mode="warnings" />);
    const warnings = await screen.findByTestId("version-warnings");
    expect(warnings.textContent).toContain("agent-hub f476151 differs from the UI build adcac39");
    expect(warnings.textContent).not.toContain("agentd");
  });

  it("lists only differing agents and ignores unknown versions", async () => {
    mockFetchHubVersion.mockResolvedValue("adcac39");
    render(
      <ComponentVersions
        agents={[agent("ok", "adcac39"), agent("old", "1111111"), agent("devbox", "dev"), agent("blank", ""), agent("old2", "v1-2-g2222222")]}
        mode="warnings"
      />,
    );
    const text = (await screen.findByTestId("version-warnings")).textContent ?? "";
    expect(text).toContain("old (1111111), old2 (2222222)");
    expect(text).not.toMatch(/\bok\b|devbox|blank/);
  });

  it("labels a too-old hub as stale in full mode", async () => {
    mockFetchHubVersion.mockRejectedValue(new HubError(404, "Not Found", true));
    render(<ComponentVersions agents={[]} />);
    await waitFor(() => expect(screen.getByTestId("version-hub").textContent).toBe("too old"));
    expect(screen.getByTestId("version-hub").className).toBe("stale");
  });

  it("shows only warnings in warnings mode when an agentd differs", async () => {
    mockFetchHubVersion.mockResolvedValue("adcac39");
    render(<ComponentVersions agents={[agent("mac", "f476151")]} mode="warnings" />);
    expect((await screen.findByTestId("version-warnings")).textContent).toContain("mac (f476151)");
    expect(screen.queryByTestId("version-hub")).toBeNull();
  });

  it("marks the hub version stale in full mode", async () => {
    mockFetchHubVersion.mockResolvedValue("f476151");
    render(<ComponentVersions agents={[]} />);
    await waitFor(() => expect(screen.getByTestId("version-hub").textContent).toBe("f476151"));
    expect(screen.getByTestId("version-hub").className).toBe("stale");
  });

  it("shows 'unavailable' without a warning on a non-404 failure", async () => {
    mockFetchHubVersion.mockRejectedValue(new HubError(502, "Bad Gateway"));
    render(<ComponentVersions agents={[]} />);
    await waitFor(() => expect(screen.getByTestId("version-hub").textContent).toBe("unavailable"));
    expect(screen.queryByTestId("version-warnings")).toBeNull();
  });

  it("warns when the hub predates the version endpoint", async () => {
    mockFetchHubVersion.mockRejectedValue(new HubError(404, "Not Found", true));
    render(<ComponentVersions agents={[]} mode="warnings" />);
    expect((await screen.findByTestId("version-warnings")).textContent).toContain("redeploy agent-hub");
  });
});
