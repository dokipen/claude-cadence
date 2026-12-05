// @vitest-environment node
//
// Regression test for ticket 848: the production build must not break
// xterm.js's DECRQM handler.
//
// agy sends DECRQM queries (ESC [ ? 2026 $ p) on startup. With Vite's default
// es2020 target, esbuild 0.25 lowered `r ||= {}` in xterm's
// InputHandler.requestMode and dropped `let r`, so the minified bundle threw
// a ReferenceError (`n is not defined`; the minified name varies) inside
// WriteBuffer._innerWrite. The write queue then never drained and the
// terminal stayed blank.
//
// The dev server and vitest do not minify, so this test bundles xterm with
// `vite build` and this project's own vite.config.ts (target, minifier and
// all), then drives the bundled Terminal. A bundler or minifier upgrade that
// brings the bug back fails here.
//
// node, not jsdom: esbuild (run by `vite build`) refuses to start under jsdom
// because jsdom's TextEncoder returns a non-native Uint8Array. The Terminal is
// never opened, so its parser runs without a DOM.
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { build, resolveConfig, type Rollup } from "vite";

const here = path.dirname(fileURLToPath(import.meta.url));
const root = path.resolve(here, "..");
const ENTRY_ID = "\0xterm-prod-bundle-entry";

type Term = import("@xterm/xterm").Terminal;
type TerminalCtor = typeof import("@xterm/xterm").Terminal;

let outDir = "";
let code = "";
let Terminal: TerminalCtor;

beforeAll(async () => {
  const result = await build({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    mode: "production",
    plugins: [
      {
        name: "xterm-prod-bundle-entry",
        resolveId: (id) => (id === ENTRY_ID ? id : null),
        load: (id) =>
          id === ENTRY_ID ? 'export { Terminal } from "@xterm/xterm";' : null,
      },
    ],
    build: {
      write: false,
      copyPublicDir: false,
      reportCompressedSize: false,
      rollupOptions: {
        input: ENTRY_ID,
        preserveEntrySignatures: "strict",
        output: { format: "es", inlineDynamicImports: true },
      },
    },
  });
  const outputs = (Array.isArray(result) ? result : [result]) as Rollup.RollupOutput[];
  const chunk = outputs
    .flatMap((o) => o.output)
    .find((o): o is Rollup.OutputChunk => o.type === "chunk" && o.isEntry);
  if (!chunk) throw new Error("vite build produced no entry chunk");
  code = chunk.code;

  outDir = await mkdtemp(path.join(tmpdir(), "xterm-prod-bundle-"));
  const file = path.join(outDir, "xterm.mjs");
  await writeFile(file, code);
  ({ Terminal } = (await import(/* @vite-ignore */ pathToFileURL(file).href)) as {
    Terminal: TerminalCtor;
  });
}, 120_000);

afterAll(async () => {
  if (outDir) await rm(outDir, { recursive: true, force: true });
});

// write resolves once xterm has parsed data, or rejects if the parser throws
// or the write queue stalls (the symptom of the bug).
function write(term: Term, data: string): Promise<void> {
  return new Promise((resolve, reject) => {
    const timer = setTimeout(
      () => reject(new Error(`xterm never finished parsing ${JSON.stringify(data)}`)),
      5_000,
    );
    try {
      term.write(data, () => {
        clearTimeout(timer);
        resolve();
      });
    } catch (err) {
      clearTimeout(timer);
      reject(err);
    }
  });
}

function line(term: Term, y: number): string {
  return term.buffer.active.getLine(y)?.translateToString(true) ?? "";
}

describe("production bundle of @xterm/xterm (ticket 848)", () => {
  it("is minified, so it exercises the production code path", async () => {
    // The bug only shows in minified output, so a config that turns
    // minification off would make the DECRQM tests pass vacuously.
    const config = await resolveConfig(
      { root, configFile: path.join(root, "vite.config.ts"), logLevel: "silent" },
      "build",
      "production",
    );
    expect(config.build.minify).not.toBe(false);
    expect(code.length).toBeGreaterThan(0);
  });

  it("answers DECRQM queries and keeps rendering output after them", async () => {
    const term = new Terminal({ cols: 80, rows: 24, allowProposedApi: true });
    const replies: string[] = [];
    term.onData((d) => replies.push(d));

    // The exact startup probe agy sends.
    await write(term, "\x1b[?2026$p\x1b[?2027$p");
    // Output after the probe must still be parsed, not stuck in the queue.
    await write(term, "agy ready");

    expect(line(term, 0)).toBe("agy ready");
    expect(replies.join("")).toMatch(/\x1b\[\?2026;\d\$y/);
    expect(replies.join("")).toMatch(/\x1b\[\?2027;\d\$y/);
    term.dispose();
  });

  it("answers ANSI-mode DECRQM queries too", async () => {
    const term = new Terminal({ cols: 80, rows: 24 });
    const replies: string[] = [];
    term.onData((d) => replies.push(d));

    await write(term, "\x1b[4$p");
    await write(term, "ok");

    expect(line(term, 0)).toBe("ok");
    expect(replies.join("")).toMatch(/\x1b\[4;\d\$y/);
    term.dispose();
  });
});
