import { describe, it, expect, vi, afterEach, beforeEach } from "vitest";

process.env.JWT_SECRET = "test-secret-for-unit-tests";

const { ticketResolvers } = await import("./ticket.js");

const NOW = new Date("2026-12-09T12:00:00Z");

function makeMockContext(findManyResult: unknown[] = []) {
  return {
    prisma: {
      ticket: {
        findMany: vi.fn().mockResolvedValue(findManyResult),
        count: vi.fn().mockResolvedValue(0),
      },
    } as any,
    loaders: {} as any,
    currentUser: null,
  };
}

const { tickets } = ticketResolvers.Query;

describe("tickets isBlocked filter", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(NOW);
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("matches an open blocker OR an unexpired time block when isBlocked is true", async () => {
    const ctx = makeMockContext([]);
    await tickets(undefined, { isBlocked: true }, ctx);

    const call = ctx.prisma.ticket.findMany.mock.calls[0][0];
    expect(call.where.blockedBy).toBeUndefined();
    expect(call.where.AND).toEqual([
      {
        OR: [
          { blockedBy: { some: { blocker: { state: { not: "CLOSED" } } } } },
          { blockedUntil: { gt: NOW } },
        ],
      },
    ]);
  });

  it("requires no open blocker AND no unexpired time block when isBlocked is false", async () => {
    const ctx = makeMockContext([]);
    await tickets(undefined, { isBlocked: false }, ctx);

    const call = ctx.prisma.ticket.findMany.mock.calls[0][0];
    expect(call.where.AND).toEqual([
      { blockedBy: { none: { blocker: { state: { not: "CLOSED" } } } } },
      { OR: [{ blockedUntil: null }, { blockedUntil: { lte: NOW } }] },
    ]);
  });

  it("keeps other AND clauses (excludeLabelName) alongside the blocked clause", async () => {
    const ctx = makeMockContext([]);
    await tickets(undefined, { isBlocked: true, excludeLabelName: "wontfix" }, ctx);

    const call = ctx.prisma.ticket.findMany.mock.calls[0][0];
    expect(call.where.AND).toHaveLength(2);
    expect(call.where.AND[0]).toEqual({ labels: { none: { label: { name: "wontfix" } } } });
    expect(call.where.AND[1].OR).toHaveLength(2);
    // count uses the same where
    expect(ctx.prisma.ticket.count.mock.calls[0][0].where).toBe(call.where);
  });

  it("does not add a blocked filter when isBlocked is undefined", async () => {
    const ctx = makeMockContext([]);
    await tickets(undefined, {}, ctx);

    const call = ctx.prisma.ticket.findMany.mock.calls[0][0];
    expect(call.where.blockedBy).toBeUndefined();
    expect(call.where.AND).toBeUndefined();
  });
});

describe("Ticket.isTimeBlocked / Ticket.isBlocked", () => {
  const { isTimeBlocked, isBlocked } = ticketResolvers.Ticket;
  const until = new Date("2026-12-10T15:00:00Z");

  function ctxWithBlockers(blockers: unknown[]) {
    return {
      prisma: {} as any,
      loaders: { blockedByTicketId: { load: vi.fn().mockResolvedValue(blockers) } } as any,
      currentUser: null,
    };
  }

  afterEach(() => {
    vi.useRealTimers();
  });

  it("is false when no time block is set", async () => {
    const parent = { id: "t1", blockedUntil: null } as any;
    expect(isTimeBlocked(parent)).toBe(false);
    expect(await isBlocked(parent, undefined, ctxWithBlockers([]))).toBe(false);
  });

  it("is true before expiry without touching the blocker loader", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(until.getTime() - 1));
    const parent = { id: "t1", blockedUntil: until } as any;
    const ctx = ctxWithBlockers([]);
    expect(isTimeBlocked(parent)).toBe(true);
    expect(await isBlocked(parent, undefined, ctx)).toBe(true);
    expect(ctx.loaders.blockedByTicketId.load).not.toHaveBeenCalled();
  });

  it("is false exactly at expiry", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(until);
    const parent = { id: "t1", blockedUntil: until } as any;
    expect(isTimeBlocked(parent)).toBe(false);
    expect(await isBlocked(parent, undefined, ctxWithBlockers([]))).toBe(false);
  });

  it("is false after expiry (no refetch needed: computed at read time)", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(until.getTime() + 60_000));
    const parent = { id: "t1", blockedUntil: until } as any;
    expect(isTimeBlocked(parent)).toBe(false);
    expect(await isBlocked(parent, undefined, ctxWithBlockers([]))).toBe(false);
  });

  it("isBlocked is true with an open ticket blocker and no time block", async () => {
    const parent = { id: "t1", blockedUntil: null } as any;
    const ctx = ctxWithBlockers([{ id: "t2", state: "REFINED" }]);
    expect(await isBlocked(parent, undefined, ctx)).toBe(true);
    expect(ctx.loaders.blockedByTicketId.load).toHaveBeenCalledWith("t1");
  });
});
