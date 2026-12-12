import { defineConfig } from "vitest/config";

// Config for the nested run in server-lifecycle.e2e.ts: just abort-fixture.ts,
// with the same globalSetup and pool as the main suite.
export default defineConfig({
  test: {
    globalSetup: ["./test/e2e/globalSetup.ts"],
    include: ["test/e2e/abort-fixture.ts"],
    pool: "forks",
  },
});
