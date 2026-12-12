import { defineConfig } from "vitest/config";

// Config for the nested runs in server-lifecycle.e2e.ts: abort-fixture.ts and
// leak-fixture.ts (one per run, picked by a file filter), with the same globalSetup
// and pool as the main suite.
export default defineConfig({
  test: {
    globalSetup: ["./test/e2e/globalSetup.ts"],
    include: ["test/e2e/abort-fixture.ts", "test/e2e/leak-fixture.ts"],
    pool: "forks",
  },
});
