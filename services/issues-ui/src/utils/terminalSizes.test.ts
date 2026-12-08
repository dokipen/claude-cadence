// @vitest-environment jsdom
import { describe, it, expect, vi, afterEach } from "vitest";
import {
  getTerminalSize,
  setTerminalSize,
  clearTerminalSize,
  subscribeTerminalSize,
  terminalSizeKey,
  resetTerminalSizes,
} from "./terminalSizes";

describe("terminalSizes", () => {
  const key = terminalSizeKey("agent", "sess");

  afterEach(() => resetTerminalSizes());

  it("builds keys in SessionList's agentName:sessionId format", () => {
    expect(key).toBe("agent:sess");
  });

  it("returns undefined when no terminal is open for the session", () => {
    expect(getTerminalSize(key)).toBeUndefined();
  });

  it("stores, updates and clears an owner's size", () => {
    const owner = Symbol("a");
    setTerminalSize(key, owner, { cols: 100, rows: 30 });
    expect(getTerminalSize(key)).toEqual({ cols: 100, rows: 30 });
    setTerminalSize(key, owner, { cols: 90, rows: 20 });
    expect(getTerminalSize(key)).toEqual({ cols: 90, rows: 20 });
    clearTerminalSize(key, owner);
    expect(getTerminalSize(key)).toBeUndefined();
  });

  it("ignores zero or negative sizes", () => {
    setTerminalSize(key, Symbol("a"), { cols: 0, rows: 24 });
    expect(getTerminalSize(key)).toBeUndefined();
  });

  it("keeps another owner's size when one owner clears, most recent writer wins", () => {
    const a = Symbol("a");
    const b = Symbol("b");
    setTerminalSize(key, a, { cols: 100, rows: 30 });
    setTerminalSize(key, b, { cols: 80, rows: 24 });
    expect(getTerminalSize(key)).toEqual({ cols: 80, rows: 24 });
    setTerminalSize(key, a, { cols: 110, rows: 31 });
    expect(getTerminalSize(key)).toEqual({ cols: 110, rows: 31 });
    clearTerminalSize(key, a);
    expect(getTerminalSize(key)).toEqual({ cols: 80, rows: 24 });
  });

  it("notifies subscribers on change and stops after unsubscribe", () => {
    const cb = vi.fn();
    const owner = Symbol("a");
    const unsub = subscribeTerminalSize(key, cb);
    setTerminalSize(key, owner, { cols: 100, rows: 30 });
    setTerminalSize(key, owner, { cols: 100, rows: 30 }); // no-op: unchanged
    clearTerminalSize(key, owner);
    expect(cb.mock.calls).toEqual([[{ cols: 100, rows: 30 }], [undefined]]);
    unsub();
    setTerminalSize(key, owner, { cols: 1, rows: 1 });
    expect(cb).toHaveBeenCalledTimes(2);
  });
});
