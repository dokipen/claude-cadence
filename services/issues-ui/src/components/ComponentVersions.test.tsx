// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor, cleanup } from "@testing-library/react";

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
    await waitFor(() => expect(mockFetchHubVersion).toHaveBeenCalled());
    await Promise.resolve();
    expect(container.textContent).toBe("");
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
