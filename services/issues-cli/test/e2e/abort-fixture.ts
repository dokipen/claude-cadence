import { writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { it } from "vitest";

import { createTestServer } from "./helpers.js";

// Not part of the normal suite (the include glob is *.e2e.ts). server-lifecycle.e2e.ts
// runs it in a nested vitest (abort-fixture.config.ts) with a temp HOME, then
// interrupts that run. It starts a server, reports its pid in HOME, and hangs.
it("starts a server and hangs until the run is interrupted", { timeout: 120_000 }, async () => {
  const server = await createTestServer();
  writeFileSync(join(homedir(), "server.pid"), String(server.pid));
  await new Promise(() => {});
});
