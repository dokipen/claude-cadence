// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { Terminal } from "@xterm/xterm";
import { loadOsc52Clipboard } from "./osc52Clipboard";

// Real xterm.js parser (the terminal is never opened, so no canvas/DOM
// rendering is needed): these tests drive actual OSC 52 escape sequences
// through term.write, the way Claude Code's copy reaches the browser.

function b64(text: string): string {
  return btoa(String.fromCharCode(...new TextEncoder().encode(text)));
}

function write(term: Terminal, data: string): Promise<void> {
  return new Promise((resolve) => term.write(data, resolve));
}

describe("loadOsc52Clipboard", () => {
  let writeText: ReturnType<typeof vi.fn>;
  let readText: ReturnType<typeof vi.fn>;
  let term: Terminal;

  beforeEach(() => {
    writeText = vi.fn(() => Promise.resolve());
    readText = vi.fn(() => Promise.resolve("viewer secret"));
    vi.stubGlobal("navigator", { clipboard: { writeText, readText } });
    term = new Terminal({ allowProposedApi: true });
    loadOsc52Clipboard(term);
  });

  afterEach(() => {
    term.dispose();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("writes the decoded text of an OSC 52 sequence (BEL-terminated) to the clipboard", async () => {
    await write(term, `\x1b]52;c;${b64("hello from claude")}\x07`);
    expect(writeText).toHaveBeenCalledWith("hello from claude");
  });

  it("decodes UTF-8 and handles ST-terminated sequences", async () => {
    await write(term, `\x1b]52;c;${b64("Opus 5.5 · Claude — ✓")}\x1b\\`);
    expect(writeText).toHaveBeenCalledWith("Opus 5.5 · Claude — ✓");
  });

  it("ignores the PRIMARY selection target", async () => {
    await write(term, `\x1b]52;p;${b64("primary")}\x07`);
    expect(writeText).not.toHaveBeenCalled();
  });

  it("never reads or reports the viewer's clipboard on an OSC 52 query", async () => {
    const onData = vi.fn();
    term.onData(onData);
    await write(term, "\x1b]52;c;?\x07");
    expect(readText).not.toHaveBeenCalled();
    expect(onData).not.toHaveBeenCalled();
    expect(writeText).not.toHaveBeenCalled();
  });

  it("keeps the terminal working when the clipboard write is rejected", async () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    writeText.mockImplementation(() => Promise.reject(new DOMException("Document is not focused.", "NotAllowedError")));
    await write(term, `\x1b]52;c;${b64("first")}\x07`);
    await write(term, `after\x1b]52;c;${b64("second")}\x07`);
    expect(writeText).toHaveBeenCalledTimes(2);
    expect(writeText).toHaveBeenLastCalledWith("second");
    expect(term.buffer.active.getLine(0)?.translateToString(true)).toBe("after");
    expect(warn).toHaveBeenCalled();
  });

  it("keeps the terminal working when the Clipboard API is unavailable (non-secure context)", async () => {
    vi.spyOn(console, "warn").mockImplementation(() => {});
    vi.stubGlobal("navigator", {});
    await write(term, `\x1b]52;c;${b64("lost")}\x07ok`);
    expect(term.buffer.active.getLine(0)?.translateToString(true)).toBe("ok");
  });
});
