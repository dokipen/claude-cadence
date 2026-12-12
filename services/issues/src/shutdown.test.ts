import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { installShutdownHandlers } from "./shutdown.js";

const SIGNALS = ["SIGTERM", "SIGINT"] as const;

describe("installShutdownHandlers", () => {
  let before: Record<string, Function[]>;

  beforeEach(() => {
    vi.useFakeTimers();
    before = Object.fromEntries(SIGNALS.map((s) => [s, process.listeners(s)]));
  });

  afterEach(() => {
    // Drop only the listeners this test added.
    for (const s of SIGNALS) {
      for (const l of process.listeners(s)) {
        if (!before[s].includes(l)) process.removeListener(s, l as () => void);
      }
    }
    vi.useRealTimers();
  });

  it("listens for SIGTERM and SIGINT", () => {
    installShutdownHandlers({ steps: [], exit: vi.fn(), log: () => {} });
    for (const s of SIGNALS) expect(process.listenerCount(s)).toBe(before[s].length + 1);
  });

  it("runs the steps in order, then exits 0", async () => {
    const order: string[] = [];
    const exit = vi.fn((code: number) => order.push(`exit ${code}`));
    const shutdown = installShutdownHandlers({
      steps: [
        () => void order.push("timer"),
        async () => void order.push("http"),
        async () => void order.push("prisma"),
      ],
      exit,
      log: () => {},
    });
    await shutdown("SIGTERM");
    expect(order).toEqual(["timer", "http", "prisma", "exit 0"]);
    expect(exit).toHaveBeenCalledTimes(1);
  });

  it("runs the steps once when signalled twice", async () => {
    const step = vi.fn();
    const exit = vi.fn();
    const shutdown = installShutdownHandlers({ steps: [step], exit, log: () => {} });
    await Promise.all([shutdown("SIGTERM"), shutdown("SIGINT")]);
    expect(step).toHaveBeenCalledTimes(1);
    expect(exit).toHaveBeenCalledTimes(1);
  });

  it("exits 1 when a step fails", async () => {
    vi.spyOn(console, "error").mockImplementation(() => {});
    const exit = vi.fn();
    const later = vi.fn();
    const shutdown = installShutdownHandlers({
      steps: [() => Promise.reject(new Error("db gone")), later],
      exit,
      log: () => {},
    });
    await shutdown("SIGTERM");
    expect(later).not.toHaveBeenCalled();
    expect(exit).toHaveBeenCalledExactlyOnceWith(1);
  });

  it("exits 1 when the steps hang past the timeout", async () => {
    const exit = vi.fn();
    const shutdown = installShutdownHandlers({
      steps: [() => new Promise<void>(() => {})],
      exit,
      log: () => {},
      timeoutMs: 5_000,
    });
    void shutdown("SIGTERM");
    await vi.advanceTimersByTimeAsync(4_999);
    expect(exit).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(exit).toHaveBeenCalledExactlyOnceWith(1);
  });
});
