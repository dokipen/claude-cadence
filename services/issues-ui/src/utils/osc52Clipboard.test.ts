// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { fireEvent } from "@testing-library/react";
import { Terminal } from "@xterm/xterm";
import { loadOsc52Clipboard, INTERACTION_WINDOW_MS, MAX_COPY_CHARS } from "./osc52Clipboard";

// Real xterm.js parser (the terminal is never opened, so no canvas/DOM
// rendering is needed): these tests drive actual OSC 52 escape sequences
// through term.write, the way Claude Code's copy reaches the browser.

function b64(text: string): string {
  return Buffer.from(text, "utf8").toString("base64");
}

function osc52(payload: string, sel = "c"): string {
  return `\x1b]52;${sel};${payload}\x07`;
}

function write(term: Terminal, data: string): Promise<void> {
  return new Promise((resolve) => term.write(data, resolve));
}

// Lets the provider's un-awaited clipboard promise settle.
const settle = () => new Promise((resolve) => setTimeout(resolve, 0));

describe("loadOsc52Clipboard", () => {
  let writeText: ReturnType<typeof vi.fn>;
  let readText: ReturnType<typeof vi.fn>;
  let warn: ReturnType<typeof vi.spyOn>;
  let target: HTMLDivElement;
  let term: Terminal;

  beforeEach(() => {
    // Only the gate's clock is faked; xterm's write queue keeps real timers.
    vi.useFakeTimers({ toFake: ["performance"] });
    writeText = vi.fn(() => Promise.resolve());
    readText = vi.fn(() => Promise.resolve("viewer secret"));
    vi.stubGlobal("navigator", { clipboard: { writeText, readText } });
    warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    target = document.createElement("div");
    document.body.appendChild(target);
    term = new Terminal({ allowProposedApi: true });
    loadOsc52Clipboard(term, target);
  });

  afterEach(async () => {
    // Flush xterm's write queue before tearing down stubs and the terminal.
    await write(term, "");
    await settle();
    term.dispose();
    target.remove();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  describe("after the viewer interacts with the terminal", () => {
    beforeEach(() => {
      fireEvent.pointerUp(target);
    });

    it("writes the decoded text of an OSC 52 sequence (BEL-terminated) to the clipboard", async () => {
      await write(term, osc52(b64("hello from claude")));
      expect(writeText).toHaveBeenCalledWith("hello from claude");
    });

    it("decodes UTF-8 and handles ST-terminated sequences", async () => {
      await write(term, `\x1b]52;c;${b64("Opus 5.5 · Claude — ✓")}\x1b\\`);
      expect(writeText).toHaveBeenCalledWith("Opus 5.5 · Claude — ✓");
    });

    it("treats an empty selection parameter as the system clipboard", async () => {
      await write(term, osc52(b64("default target"), ""));
      expect(writeText).toHaveBeenCalledWith("default target");
    });

    it("honours multi-target selections that include the clipboard", async () => {
      await write(term, osc52(b64("both"), "pc"));
      expect(writeText).toHaveBeenCalledWith("both");
    });

    it("ignores the PRIMARY and other selection targets", async () => {
      await write(term, osc52(b64("primary"), "p"));
      await write(term, osc52(b64("cut buffer"), "s0"));
      expect(writeText).not.toHaveBeenCalled();
    });

    it("does not clear the clipboard on an empty or invalid payload", async () => {
      await write(term, osc52(""));
      await write(term, osc52("not base64!"));
      await write(term, osc52(" ?"));
      expect(writeText).not.toHaveBeenCalled();
    });

    it("drops copies larger than the size cap", async () => {
      await write(term, osc52(b64("x".repeat(MAX_COPY_CHARS + 1))));
      expect(writeText).not.toHaveBeenCalled();
      expect(warn).toHaveBeenCalled();
    });

    it("keeps the terminal working when the clipboard write is rejected", async () => {
      writeText.mockImplementation(() => Promise.reject(new DOMException("Document is not focused.", "NotAllowedError")));
      await write(term, osc52(b64("first")));
      await write(term, `after${osc52(b64("second"))}`);
      await settle();
      expect(writeText).toHaveBeenCalledTimes(2);
      expect(writeText).toHaveBeenLastCalledWith("second");
      expect(term.buffer.active.getLine(0)?.translateToString(true)).toBe("after");
      expect(warn).toHaveBeenCalledTimes(2);
    });

    it("keeps the terminal working when the clipboard write never settles", async () => {
      writeText.mockImplementation(() => new Promise(() => {}));
      await write(term, `${osc52(b64("pending"))}still parsing`);
      expect(term.buffer.active.getLine(0)?.translateToString(true)).toBe("still parsing");
    });

    it("keeps the terminal working when the Clipboard API is unavailable (non-secure context)", async () => {
      vi.stubGlobal("navigator", {});
      await write(term, `${osc52(b64("lost"))}ok`);
      expect(term.buffer.active.getLine(0)?.translateToString(true)).toBe("ok");
      expect(warn).toHaveBeenCalled();
    });

    it.each(["c;?", ";?", "s0;?", "p;?", "c;?;extra"])(
      "never reads or reports the viewer's clipboard on the query %s",
      async (query) => {
        const onData = vi.fn();
        term.onData(onData);
        await write(term, `\x1b]52;${query}\x07`);
        expect(readText).not.toHaveBeenCalled();
        expect(onData).not.toHaveBeenCalled();
        expect(writeText).not.toHaveBeenCalled();
      },
    );
  });

  describe("interaction gate", () => {
    it("drops a copy when the viewer has not interacted with the terminal", async () => {
      await write(term, osc52(b64("planted by output")));
      expect(writeText).not.toHaveBeenCalled();
      expect(warn).toHaveBeenCalled();
    });

    it.each([
      ["pointerdown", () => fireEvent.pointerDown(target)],
      ["pointerup", () => fireEvent.pointerUp(target)],
      ["keydown", () => fireEvent.keyDown(target, { key: "Enter" })],
    ])("honours a copy right after a %s in the terminal", async (_name, interact) => {
      interact();
      await write(term, osc52(b64("copied")));
      expect(writeText).toHaveBeenCalledWith("copied");
    });

    it("counts interactions on elements inside the terminal (capture phase)", async () => {
      const inner = document.createElement("textarea");
      target.appendChild(inner);
      inner.addEventListener("keydown", (e) => e.stopPropagation());
      fireEvent.keyDown(inner, { key: "c" });
      await write(term, osc52(b64("from inner")));
      expect(writeText).toHaveBeenCalledWith("from inner");
    });

    it("drops a copy once the interaction window has passed", async () => {
      fireEvent.pointerUp(target);
      vi.advanceTimersByTime(INTERACTION_WINDOW_MS - 1);
      await write(term, osc52(b64("in time")));
      expect(writeText).toHaveBeenCalledWith("in time");

      vi.advanceTimersByTime(2);
      await write(term, osc52(b64("too late")));
      expect(writeText).toHaveBeenCalledTimes(1);
    });

    it("ignores interactions outside the terminal", async () => {
      fireEvent.pointerUp(document.body);
      await write(term, osc52(b64("elsewhere")));
      expect(writeText).not.toHaveBeenCalled();
    });

    it("stops tracking interactions once the terminal is disposed", () => {
      const remove = vi.spyOn(target, "removeEventListener");
      term.dispose();
      expect(remove.mock.calls.map(([type]) => type).sort()).toEqual(["keydown", "pointerdown", "pointerup"]);
      term = new Terminal({ allowProposedApi: true }); // fresh one for afterEach
    });
  });
});
