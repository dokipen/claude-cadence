import type { IDisposable, Terminal } from "@xterm/xterm";

// SGR mouse encoding (DEC private mode 1006). xterm.js 6 exposes the mouse
// tracking mode (term.modes.mouseTrackingMode) but not the encoding, so we
// watch the mode set/reset sequences ourselves.
const SGR_MOUSE_MODE = 1006;

export interface SgrMouseTracker extends IDisposable {
  /** True while the app has SGR mouse encoding (CSI ? 1006 h) turned on. */
  readonly enabled: boolean;
}

function hasSgrParam(params: (number | number[])[]): boolean {
  return params.some((p) => p === SGR_MOUSE_MODE);
}

/**
 * Follows whether the app in the terminal has SGR mouse encoding on.
 * The handlers return false, so xterm still handles every sequence itself.
 */
export function trackSgrMouse(term: Terminal): SgrMouseTracker {
  let enabled = false;
  const disposables: IDisposable[] = [
    term.parser.registerCsiHandler({ prefix: "?", final: "h" }, (params) => {
      if (hasSgrParam(params)) enabled = true;
      return false;
    }),
    term.parser.registerCsiHandler({ prefix: "?", final: "l" }, (params) => {
      if (hasSgrParam(params)) enabled = false;
      return false;
    }),
    // RIS (ESC c) resets every mode, mouse encoding included.
    term.parser.registerEscHandler({ final: "c" }, () => {
      enabled = false;
      return false;
    }),
  ];
  return {
    get enabled() {
      return enabled;
    },
    dispose() {
      for (const d of disposables) d.dispose();
    },
  };
}

/**
 * SGR mouse-wheel press at a 1-based cell: button 64 is wheel up (toward
 * older content), 65 is wheel down.
 */
export function sgrWheelSequence(direction: "up" | "down", col: number, row: number): string {
  const button = direction === "up" ? 64 : 65;
  return `\x1b[<${button};${col};${row}M`;
}
