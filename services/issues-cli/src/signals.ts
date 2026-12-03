import { constants } from "node:os";

/**
 * How long a deferred signal waits for the deferred work to finish. After
 * that the process exits anyway, so a hung refresh cannot make it unkillable.
 */
export const SIGNAL_GRACE_MS = 10_000;

const DEFERRED_SIGNALS: readonly NodeJS.Signals[] = ["SIGTERM", "SIGINT", "SIGHUP"];

/** Shell convention for a process ended by a signal: 128 + signal number (143 for SIGTERM). */
export function signalExitCode(signal: NodeJS.Signals): number {
  return 128 + (constants.signals[signal] ?? constants.signals.SIGTERM);
}

/**
 * Run `fn` with SIGTERM, SIGINT and SIGHUP deferred until it settles.
 *
 * Used around a token refresh (#812): refresh tokens are single-use, so once
 * the server has rotated the pair, dying before it is saved strands auth.json
 * with a revoked refresh token until someone logs in again.
 *
 * On the first signal the process keeps going and a grace timer starts. A
 * second signal, or SIGNAL_GRACE_MS passing, exits at once with 128+signo.
 * When `fn` settles (resolved or thrown) the handlers are removed; if a signal
 * arrived, one stderr line names it and `outcome()`, then the process exits
 * with 128+signo. Outside `fn` no handlers are installed, so signals keep
 * their default behaviour.
 *
 * Every line has the shape `issues: <what happened> (<outcome>); exiting[ now]`:
 *   issues: received SIGTERM during token refresh (the new tokens were saved); exiting
 *   issues: received SIGINT after SIGTERM during token refresh (<outcome>); exiting now
 *   issues: token refresh still running 10s after SIGTERM (<outcome>); exiting now
 */
export async function deferSignals<T>(
  fn: () => Promise<T>,
  label: string,
  outcome: () => string = () => "",
): Promise<T> {
  let received: NodeJS.Signals | undefined;
  let grace: NodeJS.Timeout | undefined;

  const report = (what: string, exiting: string): void => {
    const detail = outcome();
    process.stderr.write(`issues: ${what}${detail ? ` (${detail})` : ""}; ${exiting}\n`);
  };

  const onSignal = (signal: NodeJS.Signals): void => {
    if (received) {
      report(`received ${signal} after ${received} during ${label}`, "exiting now");
      process.exit(signalExitCode(signal));
      return;
    }
    const first = signal;
    received = first;
    // Not unref'd: if `fn` hangs with nothing else keeping the event loop
    // alive, the process must still exit with 128+signo, not 0.
    grace = setTimeout(() => {
      report(`${label} still running ${SIGNAL_GRACE_MS / 1000}s after ${first}`, "exiting now");
      process.exit(signalExitCode(first));
    }, SIGNAL_GRACE_MS);
  };

  // Bind the name: ora's stdin discarder turns Ctrl-C into process.emit("SIGINT"),
  // which passes no signal name to the listener.
  const handlers = DEFERRED_SIGNALS.map((signal) => [signal, () => onSignal(signal)] as const);
  for (const [signal, handler] of handlers) process.on(signal, handler);
  try {
    return await fn();
  } finally {
    for (const [signal, handler] of handlers) process.off(signal, handler);
    if (grace) clearTimeout(grace);
    if (received) {
      report(`received ${received} during ${label}`, "exiting");
      process.exit(signalExitCode(received));
    }
  }
}
