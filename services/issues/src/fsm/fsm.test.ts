import { describe, it, expect, vi } from "vitest";
import { validateTransition, checkBlockerGuard } from "./ticket-machine.js";

describe("validateTransition", () => {
  const validTransitions: [string, string][] = [
    ["BACKLOG", "REFINED"],
    ["BACKLOG", "CLOSED"],
    ["REFINED", "IN_PROGRESS"],
    ["REFINED", "BACKLOG"],
    ["REFINED", "CLOSED"],
    ["IN_PROGRESS", "CLOSED"],
    ["IN_PROGRESS", "REFINED"],
    ["CLOSED", "BACKLOG"],
  ];

  it.each(validTransitions)(
    "allows %s -> %s",
    (from, to) => {
      expect(validateTransition(from, to)).toEqual({ valid: true });
    },
  );

  const invalidTransitions: [string, string][] = [
    ["BACKLOG", "IN_PROGRESS"],
    ["IN_PROGRESS", "BACKLOG"],
    ["CLOSED", "IN_PROGRESS"],
    ["CLOSED", "REFINED"],
  ];

  it.each(invalidTransitions)(
    "rejects %s -> %s",
    (from, to) => {
      const result = validateTransition(from, to);
      expect(result.valid).toBe(false);
      expect(result.error).toBeDefined();
    },
  );

  it("rejects same-state transitions", () => {
    for (const state of ["BACKLOG", "REFINED", "IN_PROGRESS", "CLOSED"]) {
      const result = validateTransition(state, state);
      expect(result.valid).toBe(false);
      expect(result.error).toBe(`Already in state ${state}`);
    }
  });

  it("lists allowed transitions in error message", () => {
    const result = validateTransition("BACKLOG", "IN_PROGRESS");
    expect(result.error).toContain("REFINED");
    expect(result.error).toContain("Allowed transitions:");
  });
});

describe("checkBlockerGuard", () => {
  function mockPrisma(unresolvedCount: number) {
    return {
      blockRelation: {
        count: vi.fn().mockResolvedValue(unresolvedCount),
      },
    } as any;
  }

  it("allows when no blockers exist", async () => {
    const prisma = mockPrisma(0);
    const result = await checkBlockerGuard("ticket-1", prisma);
    expect(result).toEqual({ allowed: true });
  });

  it("queries only for unresolved (non-CLOSED) blockers", async () => {
    const prisma = mockPrisma(0);
    await checkBlockerGuard("ticket-1", prisma);
    expect(prisma.blockRelation.count).toHaveBeenCalledWith({
      where: {
        blockedId: "ticket-1",
        blocker: { state: { not: "CLOSED" } },
      },
    });
  });

  it("rejects when some blockers are not closed", async () => {
    const prisma = mockPrisma(2);
    const result = await checkBlockerGuard("ticket-1", prisma);
    expect(result.allowed).toBe(false);
    expect(result.error).toContain("2 unresolved blocker(s)");
  });
});

describe("checkBlockerGuard with a time block", () => {
  const until = new Date("2026-12-10T15:00:00Z");
  function mockPrisma(unresolvedCount: number) {
    return { blockRelation: { count: vi.fn().mockResolvedValue(unresolvedCount) } } as any;
  }

  it("rejects while now < blockedUntil", async () => {
    const result = await checkBlockerGuard("ticket-1", mockPrisma(0), { blockedUntil: until }, new Date(until.getTime() - 1));
    expect(result).toEqual({ allowed: false, error: "Ticket is blocked until 2026-12-10 15:00 UTC" });
  });

  it("allows exactly at and after expiry", async () => {
    expect(await checkBlockerGuard("ticket-1", mockPrisma(0), { blockedUntil: until }, until)).toEqual({ allowed: true });
    expect(
      await checkBlockerGuard("ticket-1", mockPrisma(0), { blockedUntil: until }, new Date(until.getTime() + 1))
    ).toEqual({ allowed: true });
  });

  it("still rejects for open ticket blockers after the time block expires", async () => {
    const result = await checkBlockerGuard("ticket-1", mockPrisma(1), { blockedUntil: until }, new Date(until.getTime() + 1));
    expect(result.allowed).toBe(false);
    expect(result.error).toContain("1 unresolved blocker(s)");
  });

  it("allows when blockedUntil is null", async () => {
    expect(await checkBlockerGuard("ticket-1", mockPrisma(0), { blockedUntil: null })).toEqual({ allowed: true });
  });
});
