import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { GraphQLError } from "graphql";
import type { User } from "@prisma/client";

process.env.JWT_SECRET = "test-secret-for-unit-tests";

const { ticketResolvers, sanitizeBlockReason, markdownCodeSpan } = await import("./ticket.js");
const { setTicketBlockedUntil, clearTicketBlockedUntil, transitionTicket } = ticketResolvers.Mutation;

const NOW = new Date("2026-12-09T12:00:00Z");

const mockUser: User = {
  id: "user-1",
  githubId: 1001,
  login: "alice",
  displayName: "Alice",
  avatarUrl: null,
  createdAt: new Date(),
  updatedAt: new Date(),
};

function makeMockContext(currentUser: User | null = mockUser) {
  const txMock = {
    ticket: {
      findUnique: vi.fn(),
      update: vi.fn(async ({ where, data }: any) => ({ id: where.id, ...data })),
    },
    comment: {
      create: vi.fn().mockResolvedValue({}),
    },
    blockRelation: {
      count: vi.fn().mockResolvedValue(0),
    },
  };
  return {
    context: {
      prisma: {
        $transaction: vi.fn(async (fn: (tx: typeof txMock) => Promise<unknown>) => fn(txMock)),
      } as any,
      loaders: {} as any,
      currentUser,
    },
    txMock,
  };
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(NOW);
});
afterEach(() => {
  vi.useRealTimers();
});

describe("setTicketBlockedUntil", () => {
  it("rejects unauthenticated users", async () => {
    const { context } = makeMockContext(null);
    await expect(
      setTicketBlockedUntil(undefined, { id: "t1", until: "2026-12-10T15:00:00Z" }, context)
    ).rejects.toThrow("Authentication required");
  });

  it("stores instant, normalized zone and reason, and adds a comment by the caller", async () => {
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue({ id: "t1", blockedUntil: null });

    const result: any = await setTicketBlockedUntil(
      undefined,
      { id: "t1", until: "2026-12-10 10:00 ET", reason: "  waiting on Google review  " },
      context
    );

    expect(txMock.ticket.update).toHaveBeenCalledWith({
      where: { id: "t1" },
      data: {
        blockedUntil: new Date("2026-12-10T15:00:00Z"),
        blockedUntilZone: "America/New_York",
        blockedUntilReason: "waiting on Google review",
      },
    });
    expect(result.blockedUntil).toEqual(new Date("2026-12-10T15:00:00Z"));
    expect(txMock.comment.create).toHaveBeenCalledWith({
      data: {
        ticketId: "t1",
        authorId: "user-1",
        body:
          "Time block set: blocked until 2026-12-10 15:00 UTC (2026-12-10 10:00 America/New_York). " +
          "Reason: `waiting on Google review`",
      },
    });
  });

  it("omits the local time for UTC and stores a null reason when blank", async () => {
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue({ id: "t1", blockedUntil: null });

    await setTicketBlockedUntil(undefined, { id: "t1", until: "2026-12-10T15:00:00Z", reason: "   " }, context);

    expect(txMock.ticket.update.mock.calls[0][0].data).toEqual({
      blockedUntil: new Date("2026-12-10T15:00:00Z"),
      blockedUntilZone: "UTC",
      blockedUntilReason: null,
    });
    expect(txMock.comment.create.mock.calls[0][0].data.body).toBe(
      "Time block set: blocked until 2026-12-10 15:00 UTC."
    );
  });

  it("mentions an active block it replaces", async () => {
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue({ id: "t1", blockedUntil: new Date("2026-12-09T18:00:00Z") });

    await setTicketBlockedUntil(undefined, { id: "t1", until: "2026-12-10T15:00:00Z" }, context);

    expect(txMock.comment.create.mock.calls[0][0].data.body).toBe(
      "Time block set: blocked until 2026-12-10 15:00 UTC. Replaces the block until 2026-12-09 18:00 UTC."
    );
  });

  it("mentions an expired block it replaces", async () => {
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue({ id: "t1", blockedUntil: new Date("2026-12-08T18:00:00Z") });

    await setTicketBlockedUntil(undefined, { id: "t1", until: "2026-12-10 16:00 +01:00" }, context);

    expect(txMock.comment.create.mock.calls[0][0].data.body).toBe(
      "Time block set: blocked until 2026-12-10 15:00 UTC (2026-12-10 16:00 +01:00). " +
        "Replaces the block which expired at 2026-12-08 18:00 UTC."
    );
  });

  it("shows the wall time in the zone for a block on the DST fall-back day (earlier instant)", async () => {
    vi.setSystemTime(new Date("2026-10-01T00:00:00Z"));
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue({ id: "t1", blockedUntil: null });

    await setTicketBlockedUntil(undefined, { id: "t1", until: "2026-11-01 01:30 America/New_York" }, context);

    expect(txMock.ticket.update.mock.calls[0][0].data.blockedUntil).toEqual(new Date("2026-11-01T05:30:00Z"));
    expect(txMock.comment.create.mock.calls[0][0].data.body).toBe(
      "Time block set: blocked until 2026-11-01 05:30 UTC (2026-11-01 01:30 America/New_York)."
    );
  });

  it("treats EST in summer as New York wall time", async () => {
    vi.setSystemTime(new Date("2026-06-01T00:00:00Z"));
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue({ id: "t1", blockedUntil: null });

    await setTicketBlockedUntil(undefined, { id: "t1", until: "2026-07-15 10:00 EST" }, context);

    expect(txMock.ticket.update.mock.calls[0][0].data).toMatchObject({
      blockedUntil: new Date("2026-07-15T14:00:00Z"),
      blockedUntilZone: "America/New_York",
    });
    expect(txMock.comment.create.mock.calls[0][0].data.body).toBe(
      "Time block set: blocked until 2026-07-15 14:00 UTC (2026-07-15 10:00 America/New_York)."
    );
  });

  it("stores the sanitized reason and renders it as a code span in the comment", async () => {
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue({ id: "t1", blockedUntil: null });

    await setTicketBlockedUntil(
      undefined,
      { id: "t1", until: "2026-12-10T15:00:00Z", reason: "line one\r\n\u001b[31mred [x](http://evil) `a`\u0085" },
      context
    );

    expect(txMock.ticket.update.mock.calls[0][0].data.blockedUntilReason).toBe("line one [31mred [x](http://evil) `a`");
    expect(txMock.comment.create.mock.calls[0][0].data.body).toBe(
      "Time block set: blocked until 2026-12-10 15:00 UTC. Reason: `` line one [31mred [x](http://evil) `a` ``"
    );
  });

  it("stores a null reason and no Reason text when the reason is only control characters", async () => {
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue({ id: "t1", blockedUntil: null });

    await setTicketBlockedUntil(
      undefined,
      { id: "t1", until: "2026-12-10T15:00:00Z", reason: "\u0000\u001b\u007f\u009b\r\n\t" },
      context
    );

    expect(txMock.ticket.update.mock.calls[0][0].data.blockedUntilReason).toBeNull();
    expect(txMock.comment.create.mock.calls[0][0].data.body).toBe("Time block set: blocked until 2026-12-10 15:00 UTC.");
  });

  it("applies the 500-character cap after sanitizing", async () => {
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue({ id: "t1", blockedUntil: null });

    await setTicketBlockedUntil(
      undefined,
      { id: "t1", until: "2026-12-10T15:00:00Z", reason: "x".repeat(500) + "\u0001".repeat(50) },
      context
    );

    expect(txMock.ticket.update.mock.calls[0][0].data.blockedUntilReason).toBe("x".repeat(500));
  });

  it("rejects a past time without touching the database", async () => {
    const { context } = makeMockContext();
    const err = await setTicketBlockedUntil(undefined, { id: "t1", until: "2026-12-09T11:59:00Z" }, context).catch(
      (e) => e
    );
    expect(err).toBeInstanceOf(GraphQLError);
    expect(err.extensions.code).toBe("BAD_USER_INPUT");
    expect(err.message).toBe(
      "Blocked-until time must be in the future (got 2026-12-09 11:59 UTC, now 2026-12-09 12:00 UTC)"
    );
    expect(context.prisma.$transaction).not.toHaveBeenCalled();
  });

  it("rejects a time without a zone", async () => {
    const { context } = makeMockContext();
    await expect(
      setTicketBlockedUntil(undefined, { id: "t1", until: "2026-12-10 10:00" }, context)
    ).rejects.toThrow(/has no time zone/);
  });

  it("rejects a reason over 500 characters", async () => {
    const { context } = makeMockContext();
    await expect(
      setTicketBlockedUntil(undefined, { id: "t1", until: "2026-12-10T15:00:00Z", reason: "x".repeat(501) }, context)
    ).rejects.toThrow("Reason must be at most 500 characters");
  });

  it("throws NOT_FOUND for a missing ticket and writes nothing", async () => {
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue(null);
    await expect(
      setTicketBlockedUntil(undefined, { id: "nope", until: "2026-12-10T15:00:00Z" }, context)
    ).rejects.toThrow("Ticket not found");
    expect(txMock.ticket.update).not.toHaveBeenCalled();
    expect(txMock.comment.create).not.toHaveBeenCalled();
  });

  it("wraps unexpected errors", async () => {
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockRejectedValue(new Error("db down"));
    vi.spyOn(console, "error").mockImplementation(() => {});
    await expect(
      setTicketBlockedUntil(undefined, { id: "t1", until: "2026-12-10T15:00:00Z" }, context)
    ).rejects.toThrow("Failed to set time block");
  });
});

describe("clearTicketBlockedUntil", () => {
  it("rejects unauthenticated users", async () => {
    const { context } = makeMockContext(null);
    await expect(clearTicketBlockedUntil(undefined, { id: "t1" }, context)).rejects.toThrow(
      "Authentication required"
    );
  });

  it("clears an active block and comments", async () => {
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue({ id: "t1", blockedUntil: new Date("2026-12-10T15:00:00Z") });

    await clearTicketBlockedUntil(undefined, { id: "t1" }, context);

    expect(txMock.ticket.update).toHaveBeenCalledWith({
      where: { id: "t1" },
      data: { blockedUntil: null, blockedUntilZone: null, blockedUntilReason: null },
    });
    expect(txMock.comment.create).toHaveBeenCalledWith({
      data: { ticketId: "t1", authorId: "user-1", body: "Time block cleared (was until 2026-12-10 15:00 UTC)" },
    });
  });

  it("clears an expired block with the expired wording", async () => {
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue({ id: "t1", blockedUntil: new Date("2026-12-08T15:00:00Z") });

    await clearTicketBlockedUntil(undefined, { id: "t1" }, context);

    expect(txMock.comment.create.mock.calls[0][0].data.body).toBe(
      "Time block cleared (it had expired at 2026-12-08 15:00 UTC)"
    );
  });

  it("is a no-op returning the ticket when no block is set", async () => {
    const { context, txMock } = makeMockContext();
    const ticket = { id: "t1", blockedUntil: null };
    txMock.ticket.findUnique.mockResolvedValue(ticket);

    const result = await clearTicketBlockedUntil(undefined, { id: "t1" }, context);

    expect(result).toBe(ticket);
    expect(txMock.ticket.update).not.toHaveBeenCalled();
    expect(txMock.comment.create).not.toHaveBeenCalled();
  });

  it("throws NOT_FOUND for a missing ticket", async () => {
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue(null);
    await expect(clearTicketBlockedUntil(undefined, { id: "nope" }, context)).rejects.toThrow("Ticket not found");
  });
});

describe("transitionTicket with a time block", () => {
  const until = new Date("2026-12-10T15:00:00Z");

  it("refuses IN_PROGRESS while time-blocked", async () => {
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue({ id: "t1", state: "REFINED", blockedUntil: until });

    const err = await transitionTicket(undefined, { id: "t1", to: "IN_PROGRESS" }, context).catch((e) => e);
    expect(err).toBeInstanceOf(GraphQLError);
    expect(err.message).toBe("Ticket is blocked until 2026-12-10 15:00 UTC");
    expect(err.extensions.code).toBe("BAD_USER_INPUT");
    expect(txMock.ticket.update).not.toHaveBeenCalled();
  });

  it("allows IN_PROGRESS once the block has expired", async () => {
    vi.setSystemTime(until);
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue({ id: "t1", state: "REFINED", blockedUntil: until });

    await transitionTicket(undefined, { id: "t1", to: "IN_PROGRESS" }, context);
    expect(txMock.ticket.update).toHaveBeenCalledWith({ where: { id: "t1" }, data: { state: "IN_PROGRESS" } });
  });

  it("does not block other transitions (e.g. CLOSED) while time-blocked", async () => {
    const { context, txMock } = makeMockContext();
    txMock.ticket.findUnique.mockResolvedValue({ id: "t1", state: "REFINED", blockedUntil: until });

    await transitionTicket(undefined, { id: "t1", to: "CLOSED" }, context);
    expect(txMock.ticket.update).toHaveBeenCalled();
  });
});

describe("sanitizeBlockReason", () => {
  it("returns null for null, undefined and blank input", () => {
    expect(sanitizeBlockReason(null)).toBeNull();
    expect(sanitizeBlockReason(undefined)).toBeNull();
    expect(sanitizeBlockReason("   ")).toBeNull();
  });

  it("collapses newlines, tabs and line/paragraph separators to one space", () => {
    expect(sanitizeBlockReason("a\r\n\r\nb\tc\u2028d\u2029e")).toBe("a b c d e");
    expect(sanitizeBlockReason("  waiting \n\n on review  ")).toBe("waiting on review");
  });

  it("removes an ANSI escape's ESC character", () => {
    expect(sanitizeBlockReason("\u001b[31mred\u001b[0m")).toBe("[31mred[0m");
  });

  it("removes C0, DEL and C1 control characters", () => {
    expect(sanitizeBlockReason("a\u0000b\u0007c\u007fd\u0080e\u009bf\u009fg")).toBe("abcdefg");
  });

  it("does not leave double spaces where controls sat between spaces", () => {
    expect(sanitizeBlockReason("a \u0001 b")).toBe("a b");
  });

  it("returns null when only control characters remain", () => {
    expect(sanitizeBlockReason("\u0000\u001b\u007f\u0085\u009f")).toBeNull();
  });

  it("keeps ordinary non-ASCII text", () => {
    expect(sanitizeBlockReason("Café review — 審査")).toBe("Café review — 審査");
  });

  it("removes bidi controls, zero-width characters and tag characters", () => {
    expect(sanitizeBlockReason("a‮b​c\u{E0041}")).toBe("abc");
    expect(
      sanitizeBlockReason(
        "a‎‏‪‫‬‭⁦⁧⁨⁩؜b‌‍⁠﻿c\u{E0000}\u{E007F}d",
      ),
    ).toBe("abcd");
  });

  it("does not leave double spaces where invisibles sat between spaces", () => {
    expect(sanitizeBlockReason("a ​ b")).toBe("a b");
  });

  it("returns null when only invisible characters remain", () => {
    expect(sanitizeBlockReason("‮​﻿\u{E0041} ⁦")).toBeNull();
  });
});

describe("markdownCodeSpan", () => {
  it("wraps plain text in single backticks", () => {
    expect(markdownCodeSpan("waiting on [x](http://evil)")).toBe("`waiting on [x](http://evil)`");
  });

  it("uses a fence one longer than the longest backtick run inside", () => {
    expect(markdownCodeSpan("a `b` c")).toBe("``a `b` c``");
    expect(markdownCodeSpan("a ``b`` c ` d")).toBe("```a ``b`` c ` d```");
  });

  it("pads with spaces when the text starts or ends with a backtick", () => {
    expect(markdownCodeSpan("`start")).toBe("`` `start ``");
    expect(markdownCodeSpan("end`")).toBe("`` end` ``");
    expect(markdownCodeSpan("`")).toBe("`` ` ``");
  });
});
