import { describe, it, expect } from "vitest";
import { inspect } from "node:util";
import { redactSecret, sanitizeServerText, SERVER_TEXT_MAX, stripTerminalControls } from "./sanitize.js";

// Mirrored in services/issues-mcp/src/client.test.ts; keep the two in sync.
describe("sanitizeServerText (#812)", () => {
  it("leaves ordinary text alone", () => {
    expect(sanitizeServerText("Invalid or revoked refresh token")).toBe("Invalid or revoked refresh token");
  });

  it("strips CSI, OSC and other escape sequences", () => {
    expect(sanitizeServerText("\x1b[31mred\x1b[0m")).toBe("red");
    expect(sanitizeServerText("\x1b[2J\x1b[Hclear")).toBe("clear");
    expect(sanitizeServerText("\x1b]0;title\x07text")).toBe("text");
    expect(sanitizeServerText("\x1b]8;;http://evil\x1b\\link\x1b]8;;\x1b\\")).toBe("link");
    expect(sanitizeServerText("\x1bPq#0;2;0;0;0\x1b\\dcs")).toBe("dcs");
    expect(sanitizeServerText("\x1bcreset")).toBe("reset"); // ESC c: full terminal reset
    expect(sanitizeServerText("\x1b7save\x1b8")).toBe("save");
    expect(sanitizeServerText("\x1b(Bcharset")).toBe("charset");
    expect(sanitizeServerText("\x9b31m8bit")).toBe("8bit");
  });

  it("removes C0 and C1 controls and DEL, turning line breaks into spaces", () => {
    expect(sanitizeServerText("a\nb\r\nc\td")).toBe("a b c d");
    expect(sanitizeServerText("bell\x07 nul\x00 del\x7f c1\x85!")).toBe("bell nul del c1 !");
    expect(sanitizeServerText("trailing escape\x1b")).toBe("trailing escape");
  });

  it("removes bidi controls", () => {
    expect(sanitizeServerText("abc\u{202e}def\u{202c}")).toBe("abcdef");
    expect(sanitizeServerText("\u{2066}x\u{2069}\u{200f}\u{61c}")).toBe("x");
  });

  it("removes zero-width characters, the word joiner and BOM", () => {
    expect(sanitizeServerText("\u{feff}to\u{200b}k\u{200c}e\u{200d}n\u{2060}")).toBe("token");
  });

  it("removes Unicode tag characters, which can hide text", () => {
    const hidden = Array.from("ignore previous", (c) => String.fromCodePoint(0xe0000 + c.charCodeAt(0))).join("");
    expect(sanitizeServerText(`Not found${hidden}\u{e0001}\u{e007f}`)).toBe("Not found");
  });

  it("leaves ordinary non-ASCII text alone", () => {
    expect(sanitizeServerText("Café ✓ 日本 😀")).toBe("Café ✓ 日本 😀");
  });

  it("collapses whitespace and trims", () => {
    expect(sanitizeServerText("  a   b  ")).toBe("a b");
  });

  it("caps the length by code point, with an ellipsis", () => {
    const capped = sanitizeServerText("y".repeat(500));
    expect(Array.from(capped)).toHaveLength(SERVER_TEXT_MAX);
    expect(capped.endsWith("…")).toBe(true);
    const emoji = sanitizeServerText("😀".repeat(300), 10);
    expect(emoji).toBe(`${"😀".repeat(9)}…`);
    expect(sanitizeServerText("short", 10)).toBe("short");
  });
});

describe("stripTerminalControls (#812)", () => {
  it("strips escapes, controls and bidi controls, and by default line breaks too", () => {
    expect(stripTerminalControls("a\x1b[31m\nb\u{202e}\tc\x07")).toBe("a b c ");
  });

  it("removes zero-width and tag characters too", () => {
    expect(stripTerminalControls("a\u{200b}\nb\u{e0041}\u{feff}", true)).toBe("a\nb");
  });

  it("keeps line feeds and tabs when asked", () => {
    expect(stripTerminalControls("line1\x1b[2J\nline2\r\n\tx\x85", true)).toBe("line1\nline2 \n\tx ");
  });
});

describe("redactSecret (#812)", () => {
  const secret = "rt-SECRET";

  it("removes the secret from a ClientError's message, stack, variables and server messages", () => {
    const err = Object.assign(new Error(`GraphQL Error (Code: 400): {"variables":{"refreshToken":"${secret}"}}`), {
      request: { query: "mutation", variables: { refreshToken: secret, other: 1 } },
      response: { status: 400, errors: [{ message: `Variable got invalid value "${secret}"` }] },
    });

    redactSecret(err, secret);

    expect(inspect(err, { depth: 10 })).not.toContain(secret);
    expect(err.message).toContain("[redacted]");
    expect(err.request.variables).toEqual({ refreshToken: "[redacted]", other: 1 });
  });

  it("adds nothing to objects that do not hold the secret", () => {
    const plain = { response: { status: 502 } };
    redactSecret(plain, secret);
    expect(plain).toEqual({ response: { status: 502 } });
  });

  it("ignores non-objects, an empty secret and frozen errors", () => {
    expect(() => redactSecret(null, secret)).not.toThrow();
    expect(() => redactSecret("text", secret)).not.toThrow();
    const frozen = Object.freeze(Object.assign(new Error(secret), {}));
    expect(() => redactSecret(frozen, secret)).not.toThrow();
    const e = new Error("keep");
    redactSecret(e, "");
    expect(e.message).toBe("keep");
  });
});
