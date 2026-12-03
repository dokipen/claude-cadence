import { describe, it, expect } from "vitest";
import { existsSync, readdirSync, readFileSync } from "node:fs";
import { join, relative } from "node:path";
import { fileURLToPath } from "node:url";

// Trojan Source guard (#812, PR #896 round 2): bidi controls, zero-width
// characters, BOM and tag characters in source change what a reader sees
// without changing what runs. Write them as \u{...} escapes instead; some
// editing tools turn a four-digit escape into the character itself, so check
// the bytes after editing one. Keep in sync with
// services/issues-cli/src/source-text.test.ts.
const INVISIBLE =
  /[\u{61c}\u{200b}-\u{200f}\u{202a}-\u{202e}\u{2060}-\u{2064}\u{2066}-\u{2069}\u{feff}\u{e0000}-\u{e007f}]/gu;

const packageDir = fileURLToPath(new URL("..", import.meta.url));

function* sourceFiles(dir: string): Generator<string> {
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const path = join(dir, entry.name);
    if (entry.isDirectory()) yield* sourceFiles(path);
    else if (/\.[cm]?[jt]s$/.test(entry.name)) yield path;
  }
}

/** "file:line: U+XXXX" for every invisible character in `files`. */
function invisibleCharacters(files: Iterable<string>): string[] {
  const found: string[] = [];
  for (const file of files) {
    readFileSync(file, "utf8").split("\n").forEach((line, i) => {
      for (const [ch] of line.matchAll(INVISIBLE)) {
        const hex = ch.codePointAt(0)!.toString(16).toUpperCase().padStart(4, "0");
        found.push(`${relative(packageDir, file)}:${i + 1}: U+${hex}`);
      }
    });
  }
  return found;
}

describe("source text (#812)", () => {
  it("has no bidi, zero-width, BOM or tag characters in src/", () => {
    expect(invisibleCharacters(sourceFiles(join(packageDir, "src")))).toEqual([]);
  });

  // The committed bundle is what runs: a character esbuild wrote out literally would hide there.
  it("has none in the committed bundle either", () => {
    const bundle = join(packageDir, "dist", "index.js");
    expect(existsSync(bundle)).toBe(true);

    expect(invisibleCharacters([bundle])).toEqual([]);
  });

  it("would catch each kind of character it looks for", () => {
    for (const cp of [0x61c, 0x200b, 0x200d, 0x200e, 0x202a, 0x202e, 0x2060, 0x2066, 0x2069, 0xfeff, 0xe0001, 0xe0041, 0xe007f]) {
      expect(`a${String.fromCodePoint(cp)}b`.match(INVISIBLE), `U+${cp.toString(16)}`).not.toBeNull();
    }
    expect("plain ASCII, Café, 日本, 😀, … and ✓".match(INVISIBLE)).toBeNull();
  });
});
