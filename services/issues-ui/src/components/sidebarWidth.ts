/** Width limits and storage for the resizable left agent list (desktop only). */

export const SIDEBAR_DEFAULT_WIDTH = 220;
export const SIDEBAR_MIN_WIDTH = 180;
export const SIDEBAR_WIDTH_STORAGE_KEY = "cadence_sidebar_width";

/** The widest the agent list may be: half the viewport, never below the minimum. */
export function sidebarMaxWidth(): number {
  const viewport = typeof window !== "undefined" ? window.innerWidth : 0;
  return Math.max(SIDEBAR_MIN_WIDTH, Math.floor(viewport * 0.5));
}

/** Rounds and clamps a width to [SIDEBAR_MIN_WIDTH, sidebarMaxWidth()]. Non-finite → default (clamped). */
export function clampSidebarWidth(width: number): number {
  const w = Number.isFinite(width) ? Math.round(width) : SIDEBAR_DEFAULT_WIDTH;
  return Math.min(sidebarMaxWidth(), Math.max(SIDEBAR_MIN_WIDTH, w));
}

/** The saved width, or the default when missing, invalid or storage fails. Not clamped. */
export function readSidebarWidth(): number {
  try {
    const raw = localStorage.getItem(SIDEBAR_WIDTH_STORAGE_KEY);
    if (raw == null) return SIDEBAR_DEFAULT_WIDTH;
    // Digits only: parseInt alone would read "300abc" as 300.
    const trimmed = raw.trim();
    if (!/^\d+$/.test(trimmed)) return SIDEBAR_DEFAULT_WIDTH;
    const parsed = Number.parseInt(trimmed, 10);
    if (!Number.isFinite(parsed) || parsed <= 0) return SIDEBAR_DEFAULT_WIDTH;
    return Math.max(SIDEBAR_MIN_WIDTH, parsed);
  } catch {
    return SIDEBAR_DEFAULT_WIDTH;
  }
}
