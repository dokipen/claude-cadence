import { describe, it, expect } from "vitest";
import { GraphQLError } from "graphql";
import { parseBlockedUntil, formatInZone, formatUtc } from "./parseBlockedUntil.js";

// Well before every input below, so only the past-time test trips the future check.
const NOW = new Date("2026-06-01T00:00:00Z");

function parse(input: string, now = NOW) {
  const r = parseBlockedUntil(input, now);
  return { iso: r.instant.toISOString(), zone: r.zone };
}

function errorOf(input: string, now = NOW): GraphQLError {
  try {
    parseBlockedUntil(input, now);
  } catch (e) {
    expect(e).toBeInstanceOf(GraphQLError);
    expect((e as GraphQLError).extensions.code).toBe("BAD_USER_INPUT");
    return e as GraphQLError;
  }
  throw new Error(`expected "${input}" to be rejected`);
}

describe("parseBlockedUntil: ISO 8601", () => {
  it.each([
    ["2026-12-10T15:00:00Z", "2026-12-10T15:00:00.000Z", "UTC"],
    ["2026-12-10T15:00Z", "2026-12-10T15:00:00.000Z", "UTC"],
    ["2026-12-10 15:00:00z", "2026-12-10T15:00:00.000Z", "UTC"],
    ["2026-12-10T15:00:00.250Z", "2026-12-10T15:00:00.250Z", "UTC"],
    ["2026-12-10T10:00-05:00", "2026-12-10T15:00:00.000Z", "-05:00"],
    ["2026-12-10T17:00:00+02:00", "2026-12-10T15:00:00.000Z", "+02:00"],
    ["2026-12-10 20:30 +0530", "2026-12-10T15:00:00.000Z", "+05:30"],
    ["2026-12-10 17:00 +02", "2026-12-10T15:00:00.000Z", "+02:00"],
  ])("%s -> %s (%s)", (input, iso, zone) => {
    expect(parse(input)).toEqual({ iso, zone });
  });
});

describe("parseBlockedUntil: named zones", () => {
  it.each([
    ["2026-12-10 15:00 UTC", "2026-12-10T15:00:00.000Z", "UTC"],
    ["2026-12-10 15:00 gmt", "2026-12-10T15:00:00.000Z", "UTC"],
    ["2026-12-10 10:00 America/New_York", "2026-12-10T15:00:00.000Z", "America/New_York"],
    ["2026-12-10T10:00 america/new_york", "2026-12-10T15:00:00.000Z", "America/New_York"],
    ["2026-12-10 16:00 Europe/Berlin", "2026-12-10T15:00:00.000Z", "Europe/Berlin"],
    ["2026-12-11 00:00 Asia/Tokyo", "2026-12-10T15:00:00.000Z", "Asia/Tokyo"],
    ["2026-12-10 10:00 ET", "2026-12-10T15:00:00.000Z", "America/New_York"],
    ["2026-12-10 10:00 edt", "2026-12-10T15:00:00.000Z", "America/New_York"],
    ["2026-12-10 09:00 CT", "2026-12-10T15:00:00.000Z", "America/Chicago"],
    ["2026-12-10 08:00 MST", "2026-12-10T15:00:00.000Z", "America/Denver"],
    ["2026-12-10 07:00 PT", "2026-12-10T15:00:00.000Z", "America/Los_Angeles"],
    ["2026-12-10 07:00 pst", "2026-12-10T15:00:00.000Z", "America/Los_Angeles"],
  ])("%s -> %s (%s)", (input, iso, zone) => {
    expect(parse(input)).toEqual({ iso, zone });
  });

  it("uses the summer offset in summer and the winter offset in winter", () => {
    expect(parse("2026-07-15 10:00 America/New_York").iso).toBe("2026-07-15T14:00:00.000Z");
    expect(parse("2026-12-15 10:00 America/New_York").iso).toBe("2026-12-15T15:00:00.000Z");
    expect(parse("2026-07-15 10:00 PT").iso).toBe("2026-07-15T17:00:00.000Z");
    expect(parse("2026-12-15 10:00 PT").iso).toBe("2026-12-15T18:00:00.000Z");
    // "EST" in July still means New York wall time (EDT), by design
    expect(parse("2026-07-15 10:00 EST").iso).toBe("2026-07-15T14:00:00.000Z");
  });
});

describe("parseBlockedUntil: America/New_York DST edges", () => {
  it("rejects the spring-forward gap 2027-03-14 02:30", () => {
    expect(errorOf("2027-03-14 02:30 America/New_York").message).toBe(
      "2027-03-14 02:30 does not exist in America/New_York (skipped by a daylight-saving change)"
    );
    expect(() => parse("2027-03-14 02:00 ET")).toThrow(/does not exist/);
    expect(() => parse("2027-03-14 02:59 ET")).toThrow(/does not exist/);
  });

  it("accepts the minutes either side of the gap", () => {
    expect(parse("2027-03-14 01:59 America/New_York").iso).toBe("2027-03-14T06:59:00.000Z");
    expect(parse("2027-03-14 03:00 America/New_York").iso).toBe("2027-03-14T07:00:00.000Z");
  });

  it("resolves the repeated fall-back hour to the earlier instant", () => {
    expect(parse("2026-11-01 01:30 America/New_York").iso).toBe("2026-11-01T05:30:00.000Z");
    expect(parse("2026-11-01 01:00 ET").iso).toBe("2026-11-01T05:00:00.000Z");
    expect(parse("2026-11-01 01:59 ET").iso).toBe("2026-11-01T05:59:00.000Z");
  });

  it("maps 02:00 on fall-back day to standard time", () => {
    expect(parse("2026-11-01 02:00 ET").iso).toBe("2026-11-01T07:00:00.000Z");
    expect(parse("2026-11-01 00:59 ET").iso).toBe("2026-11-01T04:59:00.000Z");
  });
});

describe("parseBlockedUntil: rejections", () => {
  it("rejects a missing zone", () => {
    expect(errorOf("2026-12-10 10:00").message).toBe(
      'Blocked-until time "2026-12-10 10:00" has no time zone. Add one, e.g. "2026-12-10 10:00 UTC", ' +
        '"2026-12-10 10:00 America/New_York" or an offset like -05:00'
    );
    expect(() => parse("2026-12-10T10:00:00")).toThrow(/has no time zone/);
  });

  it.each(["Mars/Olympus", "XYZ", "+25:00", "+02:75", "America/New York", "UTC+2"])(
    "rejects unknown zone %s",
    (zone) => {
      expect(errorOf(`2026-12-10 10:00 ${zone}`).message).toBe(
        `Unknown time zone "${zone}". Use an IANA name (America/New_York), UTC, an offset (+02:00) or ET/CT/MT/PT`
      );
    }
  );

  it.each(["tomorrow", "2026-12-10", "10:00 ET", "12/10/2026 10:00 ET", ""])("rejects unparseable %j", (input) => {
    expect(() => parse(input)).toThrow(GraphQLError);
  });

  it("gives the format hint for unparseable input", () => {
    expect(errorOf("next tuesday").message).toMatch(/^Could not parse blocked-until time "next tuesday"/);
    expect(errorOf("   ").message).toBe("Blocked-until time is required");
  });

  it.each(["2026-02-30 10:00 UTC", "2026-13-01 10:00 UTC", "2026-12-10 24:00 UTC", "2026-12-10 10:60 UTC"])(
    "rejects invalid date/time %s",
    (input) => {
      expect(errorOf(input).message).toBe(`Invalid date or time in "${input}"`);
    }
  );

  it("rejects over-long input", () => {
    expect(errorOf(`2026-12-10 10:00 ${"A".repeat(100)}`).message).toBe(
      "Blocked-until time must be at most 100 characters"
    );
  });

  it("rejects a time in the past or exactly now", () => {
    const now = new Date("2026-12-09T12:00:00Z");
    expect(errorOf("2026-12-09 06:59 ET", now).message).toBe(
      "Blocked-until time must be in the future (got 2026-12-09 11:59 UTC, now 2026-12-09 12:00 UTC)"
    );
    expect(() => parse("2026-12-09T12:00:00Z", now)).toThrow(/must be in the future/);
    expect(parse("2026-12-09T12:00:01Z", now).iso).toBe("2026-12-09T12:00:01.000Z");
  });
});

describe("formatting helpers", () => {
  const instant = new Date("2026-12-10T15:00:00Z");
  it("formats UTC and zone wall times", () => {
    expect(formatUtc(instant)).toBe("2026-12-10 15:00 UTC");
    expect(formatUtc(new Date("2026-12-10T15:00:05Z"))).toBe("2026-12-10 15:00:05 UTC");
    expect(formatInZone(instant, "UTC")).toBe("2026-12-10 15:00 UTC");
    expect(formatInZone(instant, "America/New_York")).toBe("2026-12-10 10:00 America/New_York");
    expect(formatInZone(instant, "-05:00")).toBe("2026-12-10 10:00 -05:00");
    expect(formatInZone(instant, "+05:30")).toBe("2026-12-10 20:30 +05:30");
  });
});
