// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { renderHook, act } from "@testing-library/react";
import { useTimeBlock } from "./useTimeBlock";
import { MAX_TIMEOUT_MS } from "../utils/timeBlock";

const NOW = Date.parse("2026-12-09T12:00:00Z");

beforeEach(() => {
  vi.useFakeTimers({ now: NOW, toFake: ["setTimeout", "clearTimeout", "Date"] });
});

afterEach(() => {
  vi.useRealTimers();
});

describe("useTimeBlock", () => {
  it("reports no block when blockedUntil is unset", () => {
    const { result } = renderHook(() => useTimeBlock(null));
    expect(result.current).toEqual({ untilMs: null, active: false, expired: false });
    expect(vi.getTimerCount()).toBe(0);
  });

  it("reports expired without scheduling a timer for a past block", () => {
    const { result } = renderHook(() => useTimeBlock("2026-12-09T11:00:00Z"));
    expect(result.current.active).toBe(false);
    expect(result.current.expired).toBe(true);
    expect(vi.getTimerCount()).toBe(0);
  });

  it("flips from active to expired at the until instant", () => {
    const { result } = renderHook(() => useTimeBlock("2026-12-09T12:01:00Z"));
    expect(result.current.active).toBe(true);

    act(() => {
      vi.advanceTimersByTime(59_999);
    });
    expect(result.current.active).toBe(true);

    act(() => {
      vi.advanceTimersByTime(1);
    });
    expect(result.current.active).toBe(false);
    expect(result.current.expired).toBe(true);
  });

  it("chains capped timeouts for blocks further away than 2^31-1 ms", () => {
    const until = new Date(NOW + MAX_TIMEOUT_MS + 10_000).toISOString();
    const { result } = renderHook(() => useTimeBlock(until));

    act(() => {
      vi.advanceTimersByTime(MAX_TIMEOUT_MS);
    });
    expect(result.current.active).toBe(true);
    expect(vi.getTimerCount()).toBe(1);

    act(() => {
      vi.advanceTimersByTime(10_000);
    });
    expect(result.current.active).toBe(false);
  });

  it("clears its timer on unmount", () => {
    const { unmount } = renderHook(() => useTimeBlock("2026-12-09T13:00:00Z"));
    expect(vi.getTimerCount()).toBe(1);
    unmount();
    expect(vi.getTimerCount()).toBe(0);
  });

  it("reschedules when blockedUntil changes", () => {
    const { result, rerender } = renderHook(({ until }) => useTimeBlock(until), {
      initialProps: { until: "2026-12-09T12:00:10Z" as string | null },
    });
    rerender({ until: "2026-12-09T12:00:20Z" });
    act(() => {
      vi.advanceTimersByTime(10_000);
    });
    expect(result.current.active).toBe(true);
    act(() => {
      vi.advanceTimersByTime(10_000);
    });
    expect(result.current.active).toBe(false);
  });
});
