import type { Terminal } from "@xterm/xterm";
import { ClipboardAddon, type IClipboardProvider, type ClipboardSelectionType } from "@xterm/addon-clipboard";

// OSC 52 lets a program in the session put text on the viewer's clipboard.
// Claude Code's fullscreen renderer emits it on every mouse copy (alongside
// its native pbcopy/xclip on the agentd host), so this is what gets a copy
// made inside a session onto the clipboard of the machine running the browser.
//
// Only writes to the system clipboard ("c") are honoured. Writes that fail
// (page not focused, non-secure context, permission denied) are logged and
// dropped so they never stall or break the terminal.
//
// The query form (OSC 52 ; c ; ?) is swallowed: answering it would read the
// viewer's clipboard and type it into the session, letting anything running
// there exfiltrate whatever the viewer last copied.
const writeOnlyProvider: IClipboardProvider = {
  readText: () => "",
  async writeText(selection: ClipboardSelectionType, text: string): Promise<void> {
    if (selection !== "c") return;
    try {
      await navigator.clipboard.writeText(text);
    } catch (err) {
      console.warn("[Terminal] OSC 52 clipboard write failed:", err);
    }
  },
};

export function loadOsc52Clipboard(term: Terminal): void {
  term.loadAddon(new ClipboardAddon(undefined, writeOnlyProvider));
  // Registered after the addon so it runs first (xterm.js tries OSC handlers
  // newest-first, stopping at the first that returns true).
  term.parser.registerOscHandler(52, (data) => data.split(";")[1] === "?");
}
