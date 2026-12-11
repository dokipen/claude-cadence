// @vitest-environment jsdom

vi.mock("../api/client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../api/client")>();
  return { ...actual, getClient: vi.fn() };
});

vi.mock("../auth/AuthContext", () => ({
  useAuth: vi.fn(),
}));

import { describe, it, expect, vi, beforeEach } from "vitest";
import { renderHook, act } from "@testing-library/react";
import { useTicketTimeBlock, graphQLErrorMessage } from "./useTicketTimeBlock";
import { getClient } from "../api/client";
import { useAuth } from "../auth/AuthContext";
import {
  SET_TICKET_BLOCKED_UNTIL_MUTATION,
  CLEAR_TICKET_BLOCKED_UNTIL_MUTATION,
} from "../api/queries";

const mockGetClient = getClient as ReturnType<typeof vi.fn>;
const mockUseAuth = useAuth as ReturnType<typeof vi.fn>;
let mockRequest: ReturnType<typeof vi.fn>;

beforeEach(() => {
  vi.clearAllMocks();
  mockUseAuth.mockReturnValue({ logout: vi.fn() });
  mockRequest = vi.fn().mockResolvedValue({});
  mockGetClient.mockReturnValue({ request: mockRequest });
});

describe("useTicketTimeBlock", () => {
  it("sends setTicketBlockedUntil with id, until and trimmed reason", async () => {
    const { result } = renderHook(() => useTicketTimeBlock());
    await act(async () => {
      await result.current.setBlockedUntil("t1", "2026-12-10T10:00 America/New_York", "  waiting  ");
    });
    expect(mockRequest).toHaveBeenCalledWith(SET_TICKET_BLOCKED_UNTIL_MUTATION, {
      id: "t1",
      until: "2026-12-10T10:00 America/New_York",
      reason: "waiting",
    });
    expect(result.current.error).toBeNull();
  });

  it("sends a null reason when it is blank", async () => {
    const { result } = renderHook(() => useTicketTimeBlock());
    await act(async () => {
      await result.current.setBlockedUntil("t1", "2026-12-10T10:00 UTC", "   ");
    });
    expect(mockRequest.mock.calls[0][1]).toMatchObject({ reason: null });
  });

  it("sends clearTicketBlockedUntil with the id", async () => {
    const { result } = renderHook(() => useTicketTimeBlock());
    await act(async () => {
      await result.current.clearBlockedUntil("t1");
    });
    expect(mockRequest).toHaveBeenCalledWith(CLEAR_TICKET_BLOCKED_UNTIL_MUTATION, { id: "t1" });
  });

  it("exposes the server's GraphQL error message and rethrows", async () => {
    mockRequest.mockRejectedValue({
      response: { errors: [{ message: "Time must be in the future" }] },
    });
    const { result } = renderHook(() => useTicketTimeBlock());
    await act(async () => {
      await expect(result.current.setBlockedUntil("t1", "x", "")).rejects.toBeTruthy();
    });
    expect(result.current.error).toBe("Time must be in the future");
    expect(result.current.loading).toBe(false);
  });
});

describe("graphQLErrorMessage", () => {
  it("falls back when there is no GraphQL message", () => {
    expect(graphQLErrorMessage(new Error("network"), "fallback")).toBe("fallback");
  });

  it("does not surface auth errors", () => {
    expect(
      graphQLErrorMessage(
        { response: { errors: [{ message: "nope", extensions: { code: "UNAUTHENTICATED" } }] } },
        "fallback",
      ),
    ).toBe("fallback");
  });
});
