// Keep in sync with stripTerminalControls, sanitizeServerText, capText and
// redactSecret in services/issues-mcp/src/client.ts (#812): the MCP server ships a
// self-contained bundle, so it has its own copy.

/** Longest server-supplied text printed in one piece. */
export const SERVER_TEXT_MAX = 200;

// Escape sequences: CSI (ESC [ ... final byte), OSC (ESC ] ... BEL or ST),
// DCS/SOS/PM/APC strings (ESC P/X/^/_ ... ST), any other escape (ESC, optional
// intermediates, final byte: ESC c, ESC 7, ESC ( B ...), and 8-bit CSI.
// An unterminated OSC or DCS string swallows the rest: dropping text is safer.
const ESCAPE_SEQUENCE_RE =
  /\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?|\x1b[PX^_][^\x1b]*(?:\x1b\\)?|\x1b[ -/]*[0-~]|\x9b[0-?]*[ -/]*[@-~]/g;
// C0 controls, DEL and C1 controls.
const CONTROL_RE = /[\x00-\x1f\x7f-\x9f]/g;
// The same, except line feed and tab.
const CONTROL_KEEP_LINES_RE = /[\x00-\x08\x0b-\x1f\x7f-\x9f]/g;
// Invisible format characters, removed outright: bidi marks, embeddings,
// overrides and isolates (which can reorder what is displayed), zero-width
// space, non-joiner and joiner, word joiner, BOM, and the tag block (which can
// hide text from a reader but not from an agent). Written as escapes: the
// characters themselves in this source would be a Trojan Source hazard.
const INVISIBLE_RE = /[\u{61c}\u{200b}-\u{200f}\u{202a}-\u{202e}\u{2060}\u{2066}-\u{2069}\u{feff}\u{e0000}-\u{e007f}]/gu;

/**
 * Strip escape sequences, control characters and invisible format characters
 * (bidi controls, zero-width characters, tags). Each control becomes a space;
 * with `keepLineBreaks`, line feeds and tabs are kept.
 */
export function stripTerminalControls(text: string, keepLineBreaks = false): string {
  return text
    .replace(ESCAPE_SEQUENCE_RE, "")
    .replace(keepLineBreaks ? CONTROL_KEEP_LINES_RE : CONTROL_RE, " ")
    .replace(INVISIBLE_RE, "");
}

/**
 * Make text that came from the server (or anything else outside the CLI's
 * control) safe to print to a terminal, a log or an agent as one line: strips
 * escape sequences, control characters and invisible format characters,
 * collapses whitespace (line breaks included), and caps the length.
 */
export function sanitizeServerText(text: string, max: number = SERVER_TEXT_MAX): string {
  return capText(stripTerminalControls(text).replace(/\s+/g, " ").trim(), max);
}

/** Cap `text` at `max` code points, ending in an ellipsis when cut. */
export function capText(text: string, max: number): string {
  const chars = Array.from(text); // By code point, so the cut never splits a surrogate pair.
  return chars.length > max ? `${chars.slice(0, max - 1).join("")}…` : text;
}

/**
 * Replace `secret` in a request error, in place, with "[redacted]".
 *
 * A graphql-request ClientError embeds the request variables in its message
 * (and so its stack) and keeps them in `request.variables`. When such an error
 * is kept as a `cause`, Node prints all of that if the error is ever logged
 * or goes uncaught.
 */
export function redactSecret(error: unknown, secret: string): void {
  if (typeof error !== "object" || error === null || !secret) return;
  const scrub = (holder: unknown, key: string): void => {
    if (typeof holder !== "object" || holder === null) return;
    const value = (holder as Record<string, unknown>)[key];
    if (typeof value === "string" && value.includes(secret)) {
      (holder as Record<string, unknown>)[key] = value.split(secret).join("[redacted]");
    }
  };
  const e = error as { request?: { variables?: unknown }; response?: { errors?: unknown } };
  try {
    scrub(e, "message");
    scrub(e, "stack");
    const variables = e.request?.variables;
    if (typeof variables === "object" && variables !== null) {
      for (const key of Object.keys(variables)) scrub(variables, key);
    }
    const errors = e.response?.errors;
    if (Array.isArray(errors)) {
      for (const entry of errors) scrub(entry, "message");
    }
  } catch {
    // A frozen or exotic error object: nothing more we can do.
  }
}
