// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach } from "vitest";
import { renderHook, waitFor, act } from "@testing-library/react";

// Rejecting results are kept out of vi.fn() so the spy does not register an unhandled derived rejection.
const { mockFetch, impl } = vi.hoisted(() => ({
  mockFetch: vi.fn(),
  impl: { fn: (_name: string): Promise<unknown> => Promise.resolve(null) },
}));

vi.mock("../api/agentHubClient", () => {
  class HubError extends Error {
    constructor(public status: number, message: string, public routeMissing = false) {
      super(message);
    }
  }
  return { fetchAgentConfig: (n: string) => { mockFetch(n); return impl.fn(n); }, HubError };
});

import { HubError } from "../api/agentHubClient";
import { useAgentConfig } from "./useAgentConfig";

const report = { name: "a1", status: "online", lastSeen: "", version: "", hostname: "", os: "", arch: "", path: "/p", config: { x: 1 } };

beforeEach(() => mockFetch.mockReset());
const resolveWith = (v: unknown) => { impl.fn = () => Promise.resolve(v); };
const rejectWith = (e: unknown) => { impl.fn = () => Promise.reject(e); };

describe("useAgentConfig", () => {
  it("does not fetch without a name", () => {
    const { result } = renderHook(() => useAgentConfig(null));
    expect(result.current.loading).toBe(false);
    expect(mockFetch).not.toHaveBeenCalled();
  });

  it("loads the report", async () => {
    resolveWith(report);
    const { result } = renderHook(() => useAgentConfig("a1"));
    expect(result.current.loading).toBe(true);
    await waitFor(() => expect(result.current.report).toEqual(report));
    expect(mockFetch).toHaveBeenCalledWith("a1");
  });

  it("flags 404 as notFound", async () => {
    rejectWith(new HubError(404, "nope"));
    const { result } = renderHook(() => useAgentConfig("a1"));
    await waitFor(() => expect(result.current.notFound).toBe(true));
    expect(result.current.error).toBeNull();
  });

  it("flags a route-missing 404 as hubTooOld, not notFound", async () => {
    rejectWith(new HubError(404, "Not Found", true));
    const { result } = renderHook(() => useAgentConfig("a1"));
    await waitFor(() => expect(result.current.hubTooOld).toBe(true));
    expect(result.current.notFound).toBe(false);
    expect(result.current.error).toBeNull();
  });

  it("reports other errors", async () => {
    rejectWith(new HubError(500, "boom"));
    const { result } = renderHook(() => useAgentConfig("a1"));
    await waitFor(() => expect(result.current.error).toBe("boom"));
    expect(result.current.notFound).toBe(false);
  });

  it("refetches on refresh()", async () => {
    resolveWith(report);
    const { result } = renderHook(() => useAgentConfig("a1"));
    await waitFor(() => expect(result.current.report).toEqual(report));
    act(() => result.current.refresh());
    await waitFor(() => expect(mockFetch).toHaveBeenCalledTimes(2));
  });
});
