// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { makeSessionStorageMock } from "../test-utils/makeSessionStorageMock";
import {
  SIDEBAR_DEFAULT_WIDTH,
  SIDEBAR_MIN_WIDTH,
  SIDEBAR_WIDTH_STORAGE_KEY,
  sidebarMaxWidth,
  clampSidebarWidth,
  readSidebarWidth,
} from "./sidebarWidth";

const originalInnerWidth = window.innerWidth;
const setViewport = (w: number) =>
  Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: w });

beforeEach(() => {
  vi.stubGlobal("localStorage", makeSessionStorageMock());
  setViewport(1000);
});
afterEach(() => {
  setViewport(originalInnerWidth);
  vi.unstubAllGlobals();
});

describe("sidebarWidth", () => {
  it("max is half the viewport but never below the minimum", () => {
    expect(sidebarMaxWidth()).toBe(500);
    setViewport(801);
    expect(sidebarMaxWidth()).toBe(400);
    setViewport(200);
    expect(sidebarMaxWidth()).toBe(SIDEBAR_MIN_WIDTH);
  });

  it("clamps, rounds and handles non-finite input", () => {
    expect(clampSidebarWidth(10)).toBe(180);
    expect(clampSidebarWidth(9999)).toBe(500);
    expect(clampSidebarWidth(300.6)).toBe(301);
    expect(clampSidebarWidth(NaN)).toBe(SIDEBAR_DEFAULT_WIDTH);
  });

  it("reads the stored width, falling back to the default when invalid", () => {
    expect(readSidebarWidth()).toBe(220);
    localStorage.setItem(SIDEBAR_WIDTH_STORAGE_KEY, "320");
    expect(readSidebarWidth()).toBe(320);
    localStorage.setItem(SIDEBAR_WIDTH_STORAGE_KEY, "junk");
    expect(readSidebarWidth()).toBe(220);
    localStorage.setItem(SIDEBAR_WIDTH_STORAGE_KEY, "-3");
    expect(readSidebarWidth()).toBe(220);
  });

  it("accepts only digits, after trimming", () => {
    localStorage.setItem(SIDEBAR_WIDTH_STORAGE_KEY, "300abc");
    expect(readSidebarWidth()).toBe(220);
    localStorage.setItem(SIDEBAR_WIDTH_STORAGE_KEY, " 300 ");
    expect(readSidebarWidth()).toBe(300);
    localStorage.setItem(SIDEBAR_WIDTH_STORAGE_KEY, "3e2");
    expect(readSidebarWidth()).toBe(220);
  });

  it("falls back to the default when storage throws", () => {
    vi.stubGlobal("localStorage", { getItem: () => { throw new Error("denied"); } });
    expect(readSidebarWidth()).toBe(220);
  });
});
