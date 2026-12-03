// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach } from "vitest";
import { renderHook, waitFor } from "@testing-library/react";

// Rejecting results are kept out of vi.fn() so the spy does not register an unhandled derived rejection.
const { mockFetch, impl } = vi.hoisted(() => ({
  mockFetch: vi.fn(),
  impl: { fn: (): Promise<unknown> => Promise.resolve({ version: "dev", commitTime: "" }) },
}));

vi.mock("../api/agentHubClient", () => {
  class HubError extends Error {
    constructor(public status: number, message: string, public routeMissing = false) {
      super(message);
    }
  }
  return { fetchHubVersion: () => { mockFetch(); return impl.fn(); }, HubError };
});

import { HubError } from "../api/agentHubClient";
import { useHubVersion } from "./useHubVersion";

beforeEach(() => mockFetch.mockReset());

describe("useHubVersion", () => {
  it("starts loading, then reports the version", async () => {
    impl.fn = () => Promise.resolve({ version: "adcac39", commitTime: "2026-12-03T12:27:20Z" });
    const { result } = renderHook(() => useHubVersion());
    expect(result.current).toEqual({ status: "loading" });
    await waitFor(() =>
      expect(result.current).toEqual({ status: "ok", version: "adcac39", commitTime: "2026-12-03T12:27:20Z" }),
    );
    expect(mockFetch).toHaveBeenCalledTimes(1);
  });

  it("reports too-old when the route is missing", async () => {
    impl.fn = () => Promise.reject(new HubError(404, "Not Found", true));
    const { result } = renderHook(() => useHubVersion());
    await waitFor(() => expect(result.current).toEqual({ status: "too-old" }));
  });

  it("reports other errors", async () => {
    impl.fn = () => Promise.reject(new HubError(502, "Bad Gateway"));
    const { result } = renderHook(() => useHubVersion());
    await waitFor(() => expect(result.current).toEqual({ status: "error", message: "Bad Gateway" }));
  });
});
