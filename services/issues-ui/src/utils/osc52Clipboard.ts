import type { ITerminalAddon, Terminal } from "@xterm/xterm";
import { ClipboardAddon, type IClipboardProvider, type ClipboardSelectionType } from "@xterm/addon-clipboard";

// OSC 52 lets a program in the session put text on the viewer's clipboard.
// Claude Code's fullscreen renderer emits it on every mouse copy (alongside
// its native pbcopy/xclip on the agentd host), so this is what gets a copy
// made inside a session onto the clipboard of the machine running the browser.
//
// Session output is untrusted (an agent can be prompt-injected, or `cat` a
// hostile file), so:
// - Only the system clipboard is written: a selection containing "c", or ""
//   (the default).
// - A write is honoured only shortly after the viewer pressed a key or a
//   pointer button in this terminal. A copy in Claude Code is a mouse drag (or
//   a typed command), so real copies pass; output alone can't plant text on
//   the clipboard for a later paste.
// - Empty writes (an explicit clear, or an invalid payload, which the addon
//   decodes to "") and oversized writes are dropped.
// - The browser write is not awaited, so a pending or failed write (page not
//   focused, non-secure context, permission prompt) never pauses the parser;
//   failures are logged.
// - The query form (OSC 52 ; c ; ?) is swallowed: answering it would read the
//   viewer's clipboard and type it into the session, letting anything running
//   there exfiltrate whatever the viewer last copied.

// 5s: Claude Code sends OSC 52 the moment the mouse is released, and browsers
// that require user activation for clipboard writes (Firefox ~5s, Safari) would
// reject a later write anyway.
export const INTERACTION_WINDOW_MS = 5_000;
export const MAX_COPY_CHARS = 1_000_000;

const INTERACTION_EVENTS = ["pointerdown", "pointerup", "keydown"] as const;

function warnDropped(reason: unknown): void {
  console.warn("[Terminal] OSC 52 copy not written to the clipboard:", reason);
}

export function loadOsc52Clipboard(term: Terminal, interactionTarget: HTMLElement): void {
  let lastInteraction = Number.NEGATIVE_INFINITY;
  const markInteraction = () => {
    lastInteraction = performance.now(); // monotonic: wall-clock changes can't reopen the gate
  };

  // Loaded as an addon so term.dispose() (reconnect, unmount) removes the
  // listeners from the long-lived container element.
  const interactionTracker: ITerminalAddon = {
    activate() {
      for (const type of INTERACTION_EVENTS) {
        interactionTarget.addEventListener(type, markInteraction, true);
      }
    },
    dispose() {
      for (const type of INTERACTION_EVENTS) {
        interactionTarget.removeEventListener(type, markInteraction, true);
      }
    },
  };

  const provider: IClipboardProvider = {
    // Never reached (queries are swallowed below); a second guard.
    readText: () => "",
    writeText(selection: ClipboardSelectionType, text: string): void {
      // The typed enum only lists c/p, but the addon passes the raw parameter.
      const target: string = selection;
      // "" is the default target; multi-target forms like "pc" include it.
      if ((target !== "" && !target.includes("c")) || !text) return;
      if (text.length > MAX_COPY_CHARS) {
        warnDropped(`${text.length} chars exceeds the ${MAX_COPY_CHARS} limit`);
        return;
      }
      if (performance.now() - lastInteraction > INTERACTION_WINDOW_MS) {
        warnDropped("no recent keyboard or pointer input in the terminal");
        return;
      }
      try {
        navigator.clipboard.writeText(text).catch(warnDropped);
      } catch (err) {
        warnDropped(err); // no Clipboard API (non-secure context)
      }
    },
  };

  term.loadAddon(interactionTracker);
  term.loadAddon(new ClipboardAddon(undefined, provider));
  // Registered after the addon so it runs first (xterm.js tries OSC handlers
  // newest-first, stopping at the first that returns true).
  term.parser.registerOscHandler(52, (data) => data.split(";")[1] === "?");
}
