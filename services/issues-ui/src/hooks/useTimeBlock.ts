import { useEffect, useState } from "react";
import { MAX_TIMEOUT_MS, parseBlockedUntil } from "../utils/timeBlock";

export interface TimeBlockState {
  /** blockedUntil as epoch ms, or null when unset/unparseable. */
  untilMs: number | null;
  /** The block is still in the future. */
  active: boolean;
  /** The block is set but has passed (kept for history until cleared). */
  expired: boolean;
}

/**
 * Computes whether a time block is active against the current clock and
 * re-renders the caller when it expires, so badges drop without a refetch.
 * Delays longer than setTimeout's limit (2^31-1 ms) are chained.
 */
export function useTimeBlock(blockedUntil: string | null | undefined): TimeBlockState {
  const untilMs = parseBlockedUntil(blockedUntil);
  const [tick, setTick] = useState(0);

  useEffect(() => {
    if (untilMs === null) return;
    const remaining = untilMs - Date.now();
    if (remaining <= 0) return;
    const id = setTimeout(() => setTick((t) => t + 1), Math.min(remaining, MAX_TIMEOUT_MS));
    return () => clearTimeout(id);
  }, [untilMs, tick]);

  const active = untilMs !== null && untilMs > Date.now();
  return { untilMs, active, expired: untilMs !== null && !active };
}
