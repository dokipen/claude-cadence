// @vitest-environment jsdom
const mockRequest = vi.fn();
vi.mock("../api/client", () => ({
  getClient: () => ({ request: mockRequest }),
}));

// Stable logout: a new function per render would re-run usePollingQuery's effect.
const mockAuth = { logout: () => {} };
vi.mock("../auth/AuthContext", () => ({
  useAuth: () => mockAuth,
}));

vi.mock("./usePageVisibility", () => ({
  usePageVisibility: () => false,
}));

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { renderHook, act } from "@testing-library/react";
import { parse } from "graphql";
import { useTicketStates, buildTicketStatesQuery, type TicketRef } from "./useTicketStates";
import { TICKET_BY_NUMBER_POLL_MS } from "./useTicketByNumber";

const P = "cmmryin270000ny01dc2msx3t";

beforeEach(() => {
  vi.useFakeTimers();
  mockRequest.mockReset();
});

afterEach(() => {
  vi.useRealTimers();
});

async function flush() {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(0);
  });
}

describe("buildTicketStatesQuery", () => {
  it("builds a valid document with one aliased field per ticket", () => {
    const doc = parse(buildTicketStatesQuery(3));
    const op = doc.definitions[0];
    expect(op.kind).toBe("OperationDefinition");
    if (op.kind !== "OperationDefinition") return;
    expect(op.variableDefinitions).toHaveLength(6);
    expect(op.selectionSet.selections.map((s) => (s.kind === "Field" ? s.alias?.value : null))).toEqual(["t0", "t1", "t2"]);
  });
});

describe("useTicketStates", () => {
  it("makes no request when no session has a ticket", async () => {
    const { result } = renderHook(() => useTicketStates([]));
    await flush();
    expect(mockRequest).not.toHaveBeenCalled();
    expect(result.current.size).toBe(0);
  });

  it("looks up every ticket in one request, deduped, and maps states by ticket", async () => {
    mockRequest.mockResolvedValue({ t0: { state: "IN_PROGRESS" }, t1: null });
    const refs: TicketRef[] = [
      { projectId: P, number: 865 },
      { projectId: P, number: 12 },
      { projectId: P, number: 865 },
    ];
    const { result } = renderHook(() => useTicketStates(refs));
    await flush();

    expect(mockRequest).toHaveBeenCalledTimes(1);
    const [, vars] = mockRequest.mock.calls[0];
    // Sorted keys: "P:12" < "P:865"
    expect(vars).toEqual({ p0: P, n0: 12, p1: P, n1: 865 });
    expect(result.current.get(`${P}:12`)).toBe("IN_PROGRESS");
    // Missing ticket (null) is absent.
    expect(result.current.has(`${P}:865`)).toBe(false);
  });

  it("doesn't refetch when the refs are re-created with the same tickets", async () => {
    mockRequest.mockResolvedValue({ t0: { state: "REFINED" } });
    const { rerender } = renderHook(({ refs }) => useTicketStates(refs), {
      initialProps: { refs: [{ projectId: P, number: 1 }] },
    });
    await flush();
    rerender({ refs: [{ projectId: P, number: 1 }] });
    await flush();
    expect(mockRequest).toHaveBeenCalledTimes(1);
  });

  it("follows a state change on the next poll", async () => {
    mockRequest.mockResolvedValue({ t0: { state: "IN_PROGRESS" } });
    const { result } = renderHook(() => useTicketStates([{ projectId: P, number: 7 }]));
    await flush();
    expect(result.current.get(`${P}:7`)).toBe("IN_PROGRESS");

    mockRequest.mockResolvedValue({ t0: { state: "CLOSED" } });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(TICKET_BY_NUMBER_POLL_MS);
    });
    expect(mockRequest).toHaveBeenCalledTimes(2);
    expect(result.current.get(`${P}:7`)).toBe("CLOSED");
  });
});
