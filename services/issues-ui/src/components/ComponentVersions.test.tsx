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
const UI_TIME = "2026-12-02T21:34:00Z";
const OLDER = "2026-12-01T00:00:00Z";
const NEWER = "2026-12-03T12:27:20Z";
const agent = (name: string, version: string, commitTime = "") => ({ name, version, commitTime }) as unknown as Agent;
const hubVersion = (version: string, commitTime = "") => ({ version, commitTime });

beforeEach(() => {
  vi.stubGlobal("__BUILD_SHA__", UI_SHA);
  vi.stubGlobal("__BUILD_COMMIT_TIME__", UI_TIME);
  mockFetchHubVersion.mockReset();
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

/** Flush the resolved hub-version fetch and its state update. */
async function flushFetch() {
  await act(async () => {
    await mockFetchHubVersion.mock.results[0].value;
  });
}

describe("ComponentVersions", () => {
  it("renders nothing in warnings mode when everything matches", async () => {
    mockFetchHubVersion.mockResolvedValue(hubVersion("adcac39", UI_TIME));
    const { container } = render(<ComponentVersions agents={[agent("a1", "adcac39", UI_TIME)]} mode="warnings" />);
    await flushFetch();
    expect(container.textContent).toBe("");
  });

  it("does not warn about an agent-hub or agentd newer than the UI build (#809)", async () => {
    mockFetchHubVersion.mockResolvedValue(hubVersion("9c6a968", NEWER));
    const { container } = render(<ComponentVersions agents={[agent("mac", "9c6a968", NEWER)]} mode="warnings" />);
    await flushFetch();
    expect(container.textContent).toBe("");
  });

  it("shows a newer hub unmarked in full mode", async () => {
    mockFetchHubVersion.mockResolvedValue(hubVersion("9c6a968", NEWER));
    render(<ComponentVersions agents={[]} />);
    await waitFor(() => expect(screen.getByTestId("version-hub").textContent).toBe("9c6a968"));
    expect(screen.getByTestId("version-hub").className).toBe("");
    expect(screen.queryByTestId("version-warnings")).toBeNull();
  });

  it("warns about an older hub in warnings mode after the fetch resolves", async () => {
    mockFetchHubVersion.mockResolvedValue(hubVersion("f476151", OLDER));
    render(<ComponentVersions agents={[agent("a1", "adcac39", UI_TIME)]} mode="warnings" />);
    const warnings = await screen.findByTestId("version-warnings");
    expect(warnings.textContent).toContain("agent-hub f476151 is older than the UI build adcac39");
    expect(warnings.textContent).not.toContain("agentd");
  });

  it("treats a hub without a commit time as older than a stamped UI", async () => {
    mockFetchHubVersion.mockResolvedValue(hubVersion("c10bc82"));
    render(<ComponentVersions agents={[]} mode="warnings" />);
    expect((await screen.findByTestId("version-warnings")).textContent).toContain(
      "agent-hub c10bc82 is older than the UI build adcac39",
    );
  });

  it("says 'differs' when the UI build has no commit time", async () => {
    vi.stubGlobal("__BUILD_COMMIT_TIME__", "");
    mockFetchHubVersion.mockResolvedValue(hubVersion("9c6a968", NEWER));
    render(<ComponentVersions agents={[agent("mac", "9c6a968", NEWER)]} mode="warnings" />);
    const text = (await screen.findByTestId("version-warnings")).textContent ?? "";
    expect(text).toContain("agent-hub 9c6a968 differs from the UI build adcac39");
    expect(text).toContain("agentd build differs from the UI build adcac39: mac (9c6a968)");
  });

  it("lists only agents behind the UI and ignores newer and unknown versions", async () => {
    mockFetchHubVersion.mockResolvedValue(hubVersion("adcac39", UI_TIME));
    render(
      <ComponentVersions
        agents={[
          agent("ok", "adcac39", UI_TIME),
          agent("old", "1111111", OLDER),
          agent("devbox", "dev"),
          agent("blank", ""),
          agent("old2", "v1-2-g2222222"),
          agent("ahead", "3333333", NEWER),
        ]}
        mode="warnings"
      />,
    );
    const text = (await screen.findByTestId("version-warnings")).textContent ?? "";
    expect(text).toContain("agentd build is older than the UI build adcac39: old (1111111), old2 (2222222)");
    expect(text).not.toMatch(/\bok\b|devbox|blank|ahead/);
  });

  it("labels a too-old hub as stale in full mode", async () => {
    mockFetchHubVersion.mockRejectedValue(new HubError(404, "Not Found", true));
    render(<ComponentVersions agents={[]} />);
    await waitFor(() => expect(screen.getByTestId("version-hub").textContent).toBe("too old"));
    expect(screen.getByTestId("version-hub").className).toBe("stale");
  });

  it("shows only warnings in warnings mode when an agentd is older", async () => {
    mockFetchHubVersion.mockResolvedValue(hubVersion("adcac39", UI_TIME));
    render(<ComponentVersions agents={[agent("mac", "f476151", OLDER)]} mode="warnings" />);
    expect((await screen.findByTestId("version-warnings")).textContent).toContain("mac (f476151)");
    expect(screen.queryByTestId("version-hub")).toBeNull();
  });

  it("marks an older hub version stale in full mode", async () => {
    mockFetchHubVersion.mockResolvedValue(hubVersion("f476151", OLDER));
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
