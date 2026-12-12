// @vitest-environment jsdom
import { describe, it, expect, beforeEach, afterEach } from "vitest";
import { Terminal } from "@xterm/xterm";
import { trackSgrMouse, sgrWheelSequence, type SgrMouseTracker } from "./sgrMouse";

// Real xterm.js parser (the terminal is never opened): drives the same mode
// sequences Claude Code sends when it turns mouse reporting on and off.

function write(term: Terminal, data: string): Promise<void> {
  return new Promise((resolve) => term.write(data, resolve));
}

describe("trackSgrMouse", () => {
  let term: Terminal;
  let tracker: SgrMouseTracker;

  beforeEach(() => {
    term = new Terminal({ allowProposedApi: true });
    tracker = trackSgrMouse(term);
  });

  afterEach(() => {
    tracker.dispose();
    term.dispose();
  });

  it("starts off", () => {
    expect(tracker.enabled).toBe(false);
  });

  it("turns on with CSI ? 1006 h, alongside mouse tracking, and xterm still applies the modes", async () => {
    await write(term, "\x1b[?1000h\x1b[?1002h\x1b[?1006h");
    expect(tracker.enabled).toBe(true);
    expect(term.modes.mouseTrackingMode).toBe("drag");
  });

  it("sees 1006 inside a combined parameter list", async () => {
    await write(term, "\x1b[?1000;1006h");
    expect(tracker.enabled).toBe(true);
    expect(term.modes.mouseTrackingMode).toBe("vt200");
  });

  it("stays off when only mouse tracking is turned on", async () => {
    await write(term, "\x1b[?1000h");
    expect(tracker.enabled).toBe(false);
    expect(term.modes.mouseTrackingMode).toBe("vt200");
  });

  it("turns off with CSI ? 1006 l", async () => {
    await write(term, "\x1b[?1000;1006h\x1b[?1006l");
    expect(tracker.enabled).toBe(false);
  });

  it("turns off on a full reset (RIS)", async () => {
    await write(term, "\x1b[?1000;1006h\x1bc");
    expect(tracker.enabled).toBe(false);
    expect(term.modes.mouseTrackingMode).toBe("none");
  });

  it("stays on after a soft reset (DECSTR), as xterm keeps mouse modes then", async () => {
    await write(term, "\x1b[?1000;1006h\x1b[!p");
    expect(tracker.enabled).toBe(true);
    expect(term.modes.mouseTrackingMode).toBe("vt200");
  });

  it("stops tracking once disposed", async () => {
    tracker.dispose();
    await write(term, "\x1b[?1006h");
    expect(tracker.enabled).toBe(false);
  });
});

describe("sgrWheelSequence", () => {
  it("encodes wheel up as button 64 and wheel down as 65 at the given cell", () => {
    expect(sgrWheelSequence("up", 3, 7)).toBe("\x1b[<64;3;7M");
    expect(sgrWheelSequence("down", 80, 24)).toBe("\x1b[<65;80;24M");
  });
});
