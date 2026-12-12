import { spawn } from "node:child_process";
import { writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { join, resolve } from "node:path";
import { inject, it } from "vitest";

import { buildChildEnv } from "./childEnv.js";

// Not part of the normal suite. server-lifecycle.e2e.ts runs it in a nested vitest
// (abort-fixture.config.ts) to check globalSetup's teardown backstop. It leaks a
// stand-in "server": a detached idle node process whose command line looks like a
// harness server (server entry + preload), recorded like one and never killed.
// The nested run must then fail with "still running", and the stand-in must be gone.
// Its pid also goes to $HOME/standin.pid, so the outer test can kill it if teardown
// regresses and doesn't.
const SERVER_ENTRY = join(resolve(__dirname, "../../.."), "issues", "src", "index.ts");

it("leaks a server-like process on purpose", () => {
  const child = spawn(
    process.execPath,
    ["-e", "setInterval(() => {}, 1 << 30)", SERVER_ENTRY, "exit-with-parent.mjs"],
    { env: buildChildEnv({}), stdio: "ignore", detached: true },
  );
  child.unref();
  writeFileSync(join(homedir(), "standin.pid"), String(child.pid));
  writeFileSync(join(inject("serverPidDir") as string, String(child.pid)), "");
});
