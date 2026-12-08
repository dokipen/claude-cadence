// @vitest-environment jsdom
import { describe, it, expect, vi, afterEach } from "vitest";
import {
  getLastTerminalSize,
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

  describe("last size after the window closes (#850)", () => {
    it("is undefined when no window ever showed the session", () => {
      expect(getLastTerminalSize(key)).toBeUndefined();
    });

    it("keeps the latest size after the owner clears", () => {
      const owner = Symbol("a");
      setTerminalSize(key, owner, { cols: 100, rows: 30 });
      setTerminalSize(key, owner, { cols: 150, rows: 45 });
      clearTerminalSize(key, owner);
      expect(getTerminalSize(key)).toBeUndefined();
      expect(getLastTerminalSize(key)).toEqual({ cols: 150, rows: 45 });
    });

    it("ignores invalid sizes", () => {
      setTerminalSize(key, Symbol("a"), { cols: 0, rows: 30 });
      expect(getLastTerminalSize(key)).toBeUndefined();
    });

    it("drops the least recently updated session past 256 entries", () => {
      const owner = Symbol("a");
      for (let i = 0; i < 257; i++) {
        setTerminalSize(terminalSizeKey("agent", `s${i}`), owner, { cols: 100, rows: 30 });
      }
      expect(getLastTerminalSize(terminalSizeKey("agent", "s0"))).toBeUndefined();
      expect(getLastTerminalSize(terminalSizeKey("agent", "s1"))).toEqual({ cols: 100, rows: 30 });
      expect(getLastTerminalSize(terminalSizeKey("agent", "s256"))).toEqual({ cols: 100, rows: 30 });
    });

    it("is cleared by resetTerminalSizes", () => {
      setTerminalSize(key, Symbol("a"), { cols: 100, rows: 30 });
      resetTerminalSizes();
      expect(getLastTerminalSize(key)).toBeUndefined();
    });

    it("keeps a session updated after the others alive when evicting", () => {
      const owner = Symbol("a");
      for (let i = 0; i < 256; i++) {
        setTerminalSize(terminalSizeKey("agent", `s${i}`), owner, { cols: 100, rows: 30 });
      }
      setTerminalSize(terminalSizeKey("agent", "s0"), owner, { cols: 120, rows: 40 });
      setTerminalSize(terminalSizeKey("agent", "s256"), owner, { cols: 100, rows: 30 });
      expect(getLastTerminalSize(terminalSizeKey("agent", "s0"))).toEqual({ cols: 120, rows: 40 });
      expect(getLastTerminalSize(terminalSizeKey("agent", "s1"))).toBeUndefined();
    });

    it("records a window's size when it closes, even if it aged out while open", () => {
      const owner = Symbol("a");
      setTerminalSize(key, owner, { cols: 150, rows: 45 });
      for (let i = 0; i < 256; i++) {
        setTerminalSize(terminalSizeKey("agent", `s${i}`), owner, { cols: 100, rows: 30 });
      }
      expect(getLastTerminalSize(key)).toBeUndefined();
      clearTerminalSize(key, owner);
      expect(getLastTerminalSize(key)).toEqual({ cols: 150, rows: 45 });
    });

    it("with several windows, the last one to close wins", () => {
      const a = Symbol("a");
      const b = Symbol("b");
      setTerminalSize(key, a, { cols: 100, rows: 30 });
      setTerminalSize(key, b, { cols: 120, rows: 40 });
      clearTerminalSize(key, b);
      clearTerminalSize(key, a);
      expect(getLastTerminalSize(key)).toEqual({ cols: 100, rows: 30 });
    });

    it("clearing an unknown owner records nothing", () => {
      clearTerminalSize(key, Symbol("a"));
      expect(getLastTerminalSize(key)).toBeUndefined();
    });

    it("returns copies, so callers cannot change the stored sizes", () => {
      const owner = Symbol("a");
      setTerminalSize(key, owner, { cols: 100, rows: 30 });
      getTerminalSize(key)!.cols = 1;
      getLastTerminalSize(key)!.cols = 1;
      expect(getTerminalSize(key)).toEqual({ cols: 100, rows: 30 });
      expect(getLastTerminalSize(key)).toEqual({ cols: 100, rows: 30 });
    });
  });
});
