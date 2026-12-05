import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

const apiHost = process.env.VITE_API_HOST || "localhost";
const apiPort = process.env.VITE_API_PORT || "4000";
const agentHubHost = process.env.VITE_AGENT_HUB_HOST || "localhost";
const agentHubPort = Number(process.env.VITE_AGENT_HUB_PORT ?? "4200");
if (!Number.isInteger(agentHubPort) || agentHubPort < 1 || agentHubPort > 65535) {
  throw new Error("VITE_AGENT_HUB_PORT must be a valid port number");
}
const versionPollIntervalMs = parseInt(process.env.VITE_VERSION_POLL_INTERVAL_MS ?? '300000', 10);
if (isNaN(versionPollIntervalMs) || versionPollIntervalMs < 5000) {
  throw new Error("VITE_VERSION_POLL_INTERVAL_MS must be a number >= 5000");
}
const agentHubToken = process.env.HUB_API_TOKEN || process.env.AGENT_HUB_TOKEN || "";

export default defineConfig({
  plugins: [react()],
  build: {
    // es2022 so esbuild does not lower `||=`. With Vite's default es2020,
    // esbuild 0.25 lowered `r ||= {}` in xterm's requestMode and dropped
    // `let r`, so every DECRQM query (agy sends them on startup) threw a
    // ReferenceError and left the terminal blank (ticket 848). Matches the
    // tsconfig target. Guarded by src/xtermProdBundle.test.ts.
    target: "es2022",
  },
  define: {
    __BUILD_SHA__: JSON.stringify(process.env.BUILD_SHA ?? 'dev'),
    // RFC 3339 commit time of BUILD_SHA, so the UI can tell an older
    // agent-hub/agentd build from a newer one (#809).
    __BUILD_COMMIT_TIME__: JSON.stringify(process.env.BUILD_COMMIT_TIME ?? ''),
    __VERSION_POLL_INTERVAL_MS__: JSON.stringify(versionPollIntervalMs),
  },
  test: {
    exclude: ["e2e/**", "node_modules/**"],
    setupFiles: ['./src/test-setup.ts'],
  },
  server: {
    allowedHosts: 'all',
    proxy: {
      "/graphql": `http://${apiHost}:${apiPort}`,
      "/api/v1": {
        target: `http://${agentHubHost}:${agentHubPort}`,
        configure: (proxy) => {
          if (agentHubToken) {
            proxy.on("proxyReq", (proxyReq) => {
              proxyReq.setHeader("Authorization", `Bearer ${agentHubToken}`);
            });
          }
        },
      },
      "/ws/terminal": {
        target: `http://${agentHubHost}:${agentHubPort}`,
        ws: true,
        configure: (proxy) => {
          if (agentHubToken) {
            proxy.on("proxyReq", (proxyReq) => {
              proxyReq.setHeader("Authorization", `Bearer ${agentHubToken}`);
            });
            proxy.on("proxyReqWs", (proxyReq) => {
              proxyReq.setHeader("Authorization", `Bearer ${agentHubToken}`);
            });
          }
        },
      },
    },
  },
});
