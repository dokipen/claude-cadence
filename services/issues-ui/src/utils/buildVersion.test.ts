import { describe, it, expect, vi } from "vitest";
import { extractSha, compareToUi, isBehindUi, shortVersion } from "./buildVersion";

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
  const UI_TIME = "2026-12-02T21:34:00Z";
  const ui = { sha: FULL, commitTime: UI_TIME };
  const unstampedUi = { sha: FULL, commitTime: "" };

  it("matches an abbreviated component sha against the full UI sha", () => {
    expect(compareToUi("adcac39", null, ui)).toBe("match");
    expect(compareToUi("adcac39-dirty", null, ui)).toBe("match");
    expect(compareToUi("v0-1-gadcac39", "2020-01-01T00:00:00Z", ui)).toBe("match");
  });

  it("orders a different sha by commit time", () => {
    expect(compareToUi("f476151", "2026-12-02T20:00:00Z", ui)).toBe("older");
    expect(compareToUi("f476151", "2026-12-03T12:27:20Z", ui)).toBe("newer");
    // Offsets are honoured: 16:35-05:00 is 21:35Z, one minute after the UI.
    expect(compareToUi("f476151", "2026-12-02T16:35:00-05:00", ui)).toBe("newer");
    expect(compareToUi("f476151", UI_TIME, ui)).toBe("differs");
  });

  it("treats a different sha with no or bad commit time as older than a stamped UI", () => {
    expect(compareToUi("f476151", "", ui)).toBe("older");
    expect(compareToUi("f476151", undefined, ui)).toBe("older");
    expect(compareToUi("f476151", "yesterday", ui)).toBe("older");
  });

  it("falls back to differs when the UI build has no commit time", () => {
    expect(compareToUi("f476151", "2026-12-03T12:27:20Z", unstampedUi)).toBe("differs");
    expect(compareToUi("f476151", "", unstampedUi)).toBe("differs");
  });

  it("is unknown when either side has no sha", () => {
    expect(compareToUi("dev", UI_TIME, ui)).toBe("unknown");
    expect(compareToUi("", UI_TIME, ui)).toBe("unknown");
    expect(compareToUi("adcac39", UI_TIME, { sha: "dev", commitTime: UI_TIME })).toBe("unknown");
  });

  it("defaults to the injected UI build", () => {
    vi.stubGlobal("__BUILD_SHA__", FULL);
    vi.stubGlobal("__BUILD_COMMIT_TIME__", UI_TIME);
    try {
      expect(compareToUi("f476151", "2026-12-03T12:27:20Z")).toBe("newer");
      expect(compareToUi("f476151", "2026-12-01T00:00:00Z")).toBe("older");
    } finally {
      vi.unstubAllGlobals();
    }
  });
});

describe("isBehindUi", () => {
  it("warns only for older or undecidable builds", () => {
    expect(isBehindUi("older")).toBe(true);
    expect(isBehindUi("differs")).toBe(true);
    expect(isBehindUi("newer")).toBe(false);
    expect(isBehindUi("match")).toBe(false);
    expect(isBehindUi("unknown")).toBe(false);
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
