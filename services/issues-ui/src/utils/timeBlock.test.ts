// @vitest-environment jsdom
import { describe, it, expect } from "vitest";
import {
  parseBlockedUntil,
  isTimeBlockActive,
  isTimeBlockExpired,
  hasOpenBlocker,
  isTicketBlocked,
  formatInstant,
  formatWallTime,
  buildUntilInput,
  browserTimeZone,
} from "./timeBlock";

const NOW = Date.parse("2026-12-09T12:00:00Z");
const FUTURE = "2026-12-10T15:00:00.000Z";
const PAST = "2026-12-08T15:00:00.000Z";

describe("parseBlockedUntil", () => {
  it("returns null for null, undefined, empty and garbage", () => {
    expect(parseBlockedUntil(null)).toBeNull();
    expect(parseBlockedUntil(undefined)).toBeNull();
    expect(parseBlockedUntil("")).toBeNull();
    expect(parseBlockedUntil("not a date")).toBeNull();
  });

  it("parses an ISO instant to epoch ms", () => {
    expect(parseBlockedUntil(FUTURE)).toBe(Date.parse(FUTURE));
  });
});

describe("isTimeBlockActive / isTimeBlockExpired", () => {
  it("is active only while blockedUntil is in the future", () => {
    expect(isTimeBlockActive({ blockedUntil: FUTURE }, NOW)).toBe(true);
    expect(isTimeBlockActive({ blockedUntil: PAST }, NOW)).toBe(false);
    expect(isTimeBlockActive({ blockedUntil: null }, NOW)).toBe(false);
  });

  it("is not active at exactly the until instant", () => {
    expect(isTimeBlockActive({ blockedUntil: FUTURE }, Date.parse(FUTURE))).toBe(false);
    expect(isTimeBlockExpired({ blockedUntil: FUTURE }, Date.parse(FUTURE))).toBe(true);
  });

  it("is expired only when set and passed", () => {
    expect(isTimeBlockExpired({ blockedUntil: PAST }, NOW)).toBe(true);
    expect(isTimeBlockExpired({ blockedUntil: FUTURE }, NOW)).toBe(false);
    expect(isTimeBlockExpired({}, NOW)).toBe(false);
  });
});

describe("hasOpenBlocker / isTicketBlocked", () => {
  it("counts only non-CLOSED blockers", () => {
    expect(hasOpenBlocker({ blockedBy: [] })).toBe(false);
    expect(hasOpenBlocker({ blockedBy: [{ state: "CLOSED" }] })).toBe(false);
    expect(hasOpenBlocker({ blockedBy: [{ state: "CLOSED" }, { state: "BACKLOG" }] })).toBe(true);
  });

  it("is blocked by an active time block alone", () => {
    expect(isTicketBlocked({ blockedBy: [], blockedUntil: FUTURE }, NOW)).toBe(true);
  });

  it("is not blocked by an expired time block alone", () => {
    expect(isTicketBlocked({ blockedBy: [], blockedUntil: PAST }, NOW)).toBe(false);
  });

  it("is blocked by an open blocker even when the time block expired", () => {
    expect(
      isTicketBlocked({ blockedBy: [{ state: "IN_PROGRESS" }], blockedUntil: PAST }, NOW),
    ).toBe(true);
  });
});

describe("formatInstant", () => {
  it("formats in the given zone with a short zone name", () => {
    expect(formatInstant(FUTURE, "America/New_York")).toBe("Dec 10, 10:00 AM EST");
    expect(formatInstant(FUTURE, "UTC")).toBe("Dec 10, 3:00 PM UTC");
  });
});

describe("formatWallTime", () => {
  it("formats the wall time in an IANA zone followed by the zone as written", () => {
    expect(formatWallTime(FUTURE, "America/New_York")).toBe("Dec 10, 10:00 AM America/New_York");
  });

  it("handles a UTC offset zone", () => {
    expect(formatWallTime(FUTURE, "+02:00")).toBe("Dec 10, 5:00 PM +02:00");
    expect(formatWallTime(FUTURE, "-05:30")).toBe("Dec 10, 9:30 AM -05:30");
  });

  it("falls back to UTC for a zone Intl does not know", () => {
    expect(formatWallTime(FUTURE, "Mars/Olympus")).toBe("Dec 10, 3:00 PM UTC");
  });
});

describe("buildUntilInput / browserTimeZone", () => {
  it("joins the datetime-local value and zone with a space", () => {
    expect(buildUntilInput("2026-12-10T10:00", "America/New_York")).toBe(
      "2026-12-10T10:00 America/New_York",
    );
  });

  it("returns a non-empty zone", () => {
    expect(browserTimeZone()).toBeTruthy();
  });
});
