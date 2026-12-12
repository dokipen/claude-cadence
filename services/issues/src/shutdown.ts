/** How long a graceful shutdown may take before the process exits with code 1. */
export const SHUTDOWN_TIMEOUT_MS = 5_000;

export interface ShutdownDeps {
  /** Shutdown steps, run in order (e.g. stop timers, stop the HTTP server, disconnect the DB). */
  steps: Array<() => void | Promise<void>>;
  exit?: (code: number) => void;
  log?: (message: string) => void;
  timeoutMs?: number;
}

/**
 * Exit gracefully on SIGTERM and SIGINT. Registering a listener replaces Node's
 * default exit-on-signal, so the handler has to end the process itself; a server
 * that only cleaned up here would keep running under systemd, Docker or pkill (#858).
 * The steps run once; a repeat signal does not restart them. If they fail or take
 * longer than `timeoutMs`, the process exits with code 1.
 */
export function installShutdownHandlers(deps: ShutdownDeps): (signal: NodeJS.Signals) => Promise<void> {
  const exit = deps.exit ?? ((code: number) => process.exit(code));
  const log = deps.log ?? ((message: string) => console.log(message));
  const timeoutMs = deps.timeoutMs ?? SHUTDOWN_TIMEOUT_MS;
  let running: Promise<void> | undefined;

  const shutdown = (signal: NodeJS.Signals): Promise<void> => {
    if (running) return running;
    running = (async () => {
      log(`Received ${signal}, shutting down`);
      const hardStop = setTimeout(() => {
        log(`Shutdown did not finish within ${timeoutMs} ms, exiting`);
        exit(1);
      }, timeoutMs);
      hardStop.unref();
      try {
        for (const step of deps.steps) await step();
        clearTimeout(hardStop);
        exit(0);
      } catch (err) {
        clearTimeout(hardStop);
        console.error("Shutdown failed:", err);
        exit(1);
      }
    })();
    return running;
  };

  for (const signal of ["SIGTERM", "SIGINT"] as const) {
    process.on(signal, () => void shutdown(signal));
  }
  return shutdown;
}
