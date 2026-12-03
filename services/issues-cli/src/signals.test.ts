import { describe, it, expect, vi, beforeEach, afterEach, type MockInstance } from "vitest";
import { deferSignals, signalExitCode, SIGNAL_GRACE_MS } from "./signals.js";

const SIGNALS = ["SIGTERM", "SIGINT", "SIGHUP"] as const;

// Call the listener deferSignals installed, instead of sending a real signal
// (or process.emit, which would also run the vitest worker's own listeners).
function addedListener(signal: NodeJS.Signals, before: Function[]): (s: NodeJS.Signals) => void {
  const added = process.listeners(signal).filter((l) => !before.includes(l));
  expect(added).toHaveLength(1);
  return added[0] as (s: NodeJS.Signals) => void;
}

function deferred<T = void>() {
  let resolve!: (v: T) => void;
  let reject!: (e: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

describe("deferSignals (#812)", () => {
  let exit: MockInstance<typeof process.exit>;
  let stderr: MockInstance<typeof process.stderr.write>;
  let before: Record<string, Function[]>;

  beforeEach(() => {
    exit = vi.spyOn(process, "exit").mockImplementation(() => undefined as never);
    stderr = vi.spyOn(process.stderr, "write").mockImplementation(() => true);
    before = Object.fromEntries(SIGNALS.map((s) => [s, process.listeners(s)]));
  });

  afterEach(() => {
    vi.useRealTimers();
    exit.mockRestore();
    stderr.mockRestore();
  });

  const counts = () => SIGNALS.map((s) => process.listenerCount(s));
  const written = () => stderr.mock.calls.map(([s]) => String(s)).join("");

  it("uses 128+signo exit codes", () => {
    expect(signalExitCode("SIGTERM")).toBe(143);
    expect(signalExitCode("SIGINT")).toBe(130);
    expect(signalExitCode("SIGHUP")).toBe(129);
  });

  it("installs handlers only while fn runs, and returns its value", async () => {
    const outside = counts();
    const gate = deferred<string>();
    const run = deferSignals(() => gate.promise, "token refresh");
    expect(counts()).toEqual(outside.map((n) => n + 1));
    gate.resolve("value");
    await expect(run).resolves.toBe("value");
    expect(counts()).toEqual(outside);
    expect(exit).not.toHaveBeenCalled();
    expect(stderr).not.toHaveBeenCalled();
  });

  it("removes the handlers and rethrows when fn throws", async () => {
    const outside = counts();
    const boom = new Error("boom");
    await expect(deferSignals(() => Promise.reject(boom), "token refresh")).rejects.toBe(boom);
    expect(counts()).toEqual(outside);
    expect(exit).not.toHaveBeenCalled();
  });

  it("lets fn finish after a signal, then reports the outcome and exits 128+signo", async () => {
    const gate = deferred();
    let state = "in flight";
    const run = deferSignals(() => gate.promise, "token refresh", () => state);
    addedListener("SIGTERM", before.SIGTERM)("SIGTERM");
    expect(exit).not.toHaveBeenCalled();

    state = "the new tokens were saved";
    gate.resolve();
    await run;

    expect(written()).toBe("issues: received SIGTERM during token refresh (the new tokens were saved); exiting\n");
    expect(exit).toHaveBeenCalledTimes(1);
    expect(exit).toHaveBeenCalledWith(143);
    expect(counts()).toEqual(SIGNALS.map((s) => before[s].length));
  });

  it("still exits after a signal when fn throws", async () => {
    const gate = deferred();
    const run = deferSignals(() => gate.promise, "token refresh");
    addedListener("SIGHUP", before.SIGHUP)("SIGHUP");
    gate.reject(new Error("refresh failed: HTTP 502"));
    await run.catch(() => undefined);
    expect(written()).toMatch(/^issues: received SIGHUP during token refresh/);
    expect(exit).toHaveBeenCalledWith(129);
  });

  it("knows the signal when the listener gets no argument (ora's Ctrl-C relay)", async () => {
    const gate = deferred();
    const run = deferSignals(() => gate.promise, "token refresh");
    (addedListener("SIGINT", before.SIGINT) as () => void)();
    gate.resolve();
    await run;
    expect(written()).toMatch(/^issues: received SIGINT during token refresh/);
    expect(exit).toHaveBeenCalledWith(130);
  });

  it("exits at once on a second signal", async () => {
    const gate = deferred();
    const run = deferSignals(() => gate.promise, "token refresh", () => "in flight");
    addedListener("SIGTERM", before.SIGTERM)("SIGTERM");
    addedListener("SIGINT", before.SIGINT)("SIGINT");
    expect(exit).toHaveBeenCalledWith(130);
    expect(written()).toBe("issues: received SIGINT after SIGTERM during token refresh (in flight); exiting now\n");
    gate.resolve();
    await run;
  });

  it("exits when fn is still running after the grace period", async () => {
    vi.useFakeTimers();
    const gate = deferred();
    const run = deferSignals(() => gate.promise, "token refresh", () => "in flight");
    addedListener("SIGTERM", before.SIGTERM)("SIGTERM");
    vi.advanceTimersByTime(SIGNAL_GRACE_MS - 1);
    expect(exit).not.toHaveBeenCalled();
    vi.advanceTimersByTime(1);
    expect(exit).toHaveBeenCalledWith(143);
    expect(written()).toBe("issues: token refresh still running 10s after SIGTERM (in flight); exiting now\n");
    gate.resolve();
    await run;
  });

  it("leaves out the parentheses when there is no outcome to report", async () => {
    const gate = deferred();
    const run = deferSignals(() => gate.promise, "token refresh");
    addedListener("SIGTERM", before.SIGTERM)("SIGTERM");
    gate.resolve();
    await run;
    expect(written()).toBe("issues: received SIGTERM during token refresh; exiting\n");
  });

  it("clears the grace timer when fn settles", async () => {
    vi.useFakeTimers();
    const gate = deferred();
    const run = deferSignals(() => gate.promise, "token refresh");
    addedListener("SIGTERM", before.SIGTERM)("SIGTERM");
    gate.resolve();
    await run;
    expect(exit).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(SIGNAL_GRACE_MS * 2);
    expect(exit).toHaveBeenCalledTimes(1);
  });
});
