import { describe, it, expect } from "vitest";
import {
  describeTimeBlock,
  formatLocalTime,
  formatSetAs,
  isTicketBlocked,
  isTimeBlockActive,
  validateBlockOptions,
} from "./time-block.js";

const NOW = new Date("2026-12-09T12:00:00Z");
const UNTIL = "2026-12-10T15:00:00.000Z";

describe("isTimeBlockActive", () => {
  it("is true for a future instant", () => {
    expect(isTimeBlockActive(UNTIL, NOW)).toBe(true);
  });
  it("is false for a past or exact instant", () => {
    expect(isTimeBlockActive("2026-12-09T11:59:59Z", NOW)).toBe(false);
    expect(isTimeBlockActive("2026-12-09T12:00:00Z", NOW)).toBe(false);
  });
  it("is false when unset or unparseable", () => {
    expect(isTimeBlockActive(null, NOW)).toBe(false);
    expect(isTimeBlockActive(undefined, NOW)).toBe(false);
    expect(isTimeBlockActive("garbage", NOW)).toBe(false);
  });
});

describe("isTicketBlocked", () => {
  it("prefers the local clock over a stale server isTimeBlocked", () => {
    expect(isTicketBlocked({ blockedUntil: "2026-12-09T00:00:00Z", isTimeBlocked: true, isBlocked: true }, NOW)).toBe(false);
  });
  it("falls back to the server flags when no fields were selected", () => {
    expect(isTicketBlocked({ isBlocked: true }, NOW)).toBe(true);
    expect(isTicketBlocked({ isBlocked: false }, NOW)).toBe(false);
    expect(isTicketBlocked({}, NOW)).toBe(false);
  });
});

describe("formatting", () => {
  it("formats the instant in the viewer's zone with its abbreviation", () => {
    expect(formatLocalTime(UNTIL, "America/New_York")).toBe("Thu Dec 10 2026 10:00 EST");
    expect(formatLocalTime(UNTIL, "UTC")).toBe("Thu Dec 10 2026 15:00 UTC");
  });

  it("shows the wall time in the zone it was set in", () => {
    expect(formatSetAs(UNTIL, "America/New_York", "America/New_York")).toBe("10:00 America/New_York");
    expect(formatSetAs(UNTIL, "+02:00", "UTC")).toBe("17:00 +02:00");
    expect(formatSetAs(UNTIL, "UTC", "UTC")).toBe("15:00 UTC");
  });

  it("adds the date when the set zone's date differs from the viewer's", () => {
    expect(formatSetAs("2026-12-10T23:30:00Z", "Asia/Tokyo", "UTC")).toBe("2026-12-11 08:30 Asia/Tokyo");
  });

  it("describes an active block with reason", () => {
    expect(
      describeTimeBlock(
        { blockedUntil: UNTIL, blockedUntilZone: "America/New_York", blockedUntilReason: "waiting on Google review" },
        NOW,
        "America/New_York",
      ),
    ).toBe("Blocked until: Thu Dec 10 2026 10:00 EST (set as 10:00 America/New_York) — waiting on Google review");
  });

  it("describes an expired block", () => {
    expect(
      describeTimeBlock({ blockedUntil: UNTIL, blockedUntilZone: "UTC" }, new Date("2026-12-11T00:00:00Z"), "UTC"),
    ).toBe("Time block expired Thu Dec 10 2026 15:00 UTC (set as 15:00 UTC)");
  });

  it("strips terminal controls from the reason and zone", () => {
    const line = describeTimeBlock(
      {
        blockedUntil: UNTIL,
        blockedUntilZone: "UTC\u001b[2J",
        blockedUntilReason: "\u001b[31mred\u001b[0m and \u001b]8;;http://x\u0007link\u001b]8;;\u0007\r\nnext\tline\u0007\u009b\u007f",
      },
      NOW,
      "UTC",
    )!;
    expect(line).toBe("Blocked until: Thu Dec 10 2026 15:00 UTC (set as 15:00 UTC) — red and link next line");
    expect(line).not.toMatch(/[\x00-\x1f\x7f-\x9f]/);
  });

  it("strips terminal controls from an unparseable blockedUntil", () => {
    const line = describeTimeBlock({ blockedUntil: "bad\u001b]0;title\u0007\nvalue" }, NOW, "UTC")!;
    expect(line).not.toMatch(/[\x00-\x1f\x7f-\x9f]/);
    expect(line).toContain("bad value");
  });

  it("returns null when no block is set", () => {
    expect(describeTimeBlock({ blockedUntil: null }, NOW)).toBeNull();
  });
});

describe("validateBlockOptions", () => {
  it("accepts --until alone or with --reason", () => {
    expect(validateBlockOptions({ until: "2026-12-10 10:00 ET" })).toBeNull();
    expect(validateBlockOptions({ until: "2026-12-10 10:00 ET", reason: "x" })).toBeNull();
  });
  it("accepts --clear alone", () => {
    expect(validateBlockOptions({ clear: true })).toBeNull();
  });
  it("rejects neither, both, empty --until, and --reason with --clear", () => {
    expect(validateBlockOptions({})).toMatch(/required/);
    expect(validateBlockOptions({ until: "x", clear: true })).toMatch(/not both/);
    expect(validateBlockOptions({ until: "  " })).toMatch(/zone/);
    expect(validateBlockOptions({ clear: true, reason: "x" })).toMatch(/only with --until/);
  });
});
