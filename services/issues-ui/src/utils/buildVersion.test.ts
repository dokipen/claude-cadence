import { describe, it, expect } from "vitest";
import { extractSha, compareToUi, shortVersion } from "./buildVersion";

const FULL = "adcac394a2b651d3cae21ce97b1e0d1fbc1609f1";

describe("extractSha", () => {
  it.each([
    ["adcac39", "adcac39"],
    [FULL, FULL],
    ["adcac39-dirty", "adcac39"],
    ["v1.2-3-gadcac39", "adcac39"],
    ["v1.2-3-gadcac39-dirty", "adcac39"],
    ["ADCAC39", "adcac39"],
  ])("%s -> %s", (input, want) => {
    expect(extractSha(input)).toBe(want);
  });

  it.each(["", "dev", "1.2.3", "v1.2", null, undefined, "abc"])("%s has no sha", (input) => {
    expect(extractSha(input)).toBeNull();
  });
});

describe("compareToUi", () => {
  it("matches an abbreviated component sha against the full UI sha", () => {
    expect(compareToUi("adcac39", FULL)).toBe("match");
    expect(compareToUi("adcac39-dirty", FULL)).toBe("match");
    expect(compareToUi("v0-1-gadcac39", FULL)).toBe("match");
  });

  it("flags a different sha", () => {
    expect(compareToUi("f476151", FULL)).toBe("differs");
  });

  it("is unknown when either side has no sha", () => {
    expect(compareToUi("dev", FULL)).toBe("unknown");
    expect(compareToUi("", FULL)).toBe("unknown");
    expect(compareToUi("adcac39", "dev")).toBe("unknown");
  });
});

describe("shortVersion", () => {
  it("shortens shas and keeps -dirty", () => {
    expect(shortVersion(FULL)).toBe("adcac39");
    expect(shortVersion("v1-2-gadcac394a2-dirty")).toBe("adcac39-dirty");
  });
  it("truncates long non-sha versions", () => {
    expect(shortVersion("x".repeat(100))).toBe(`${"x".repeat(32)}…`);
  });
  it("passes through non-sha versions and dashes empty", () => {
    expect(shortVersion("dev")).toBe("dev");
    expect(shortVersion("")).toBe("—");
  });
});
