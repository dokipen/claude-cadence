/**
 * Time-based blockers (ticket 854): a ticket can be blocked until an instant
 * (`blockedUntil`, UTC) that the setter wrote in some zone (`blockedUntilZone`).
 * The server computes `isTimeBlocked`, but output re-checks `blockedUntil`
 * against the clock so a block that has just passed never shows as active.
 */

import { stripTerminalControls } from "./sanitize.js";

/**
 * Make server text (reason, zone) safe to print on one terminal line: escape
 * sequences, C0/DEL/C1 controls and invisible format characters go, and runs
 * of whitespace (CR, LF, tab included) collapse to one space. Not capped: the
 * server bounds the reason's length.
 */
export function terminalSafe(text: string): string {
  return stripTerminalControls(text).replace(/\s+/g, " ").trim();
}

export interface TimeBlockFields {
  blockedUntil?: string | null;
  blockedUntilZone?: string | null;
  blockedUntilReason?: string | null;
  isTimeBlocked?: boolean | null;
}

/** True when `blockedUntil` is set, parses, and is still in the future. */
export function isTimeBlockActive(blockedUntil: string | null | undefined, now: Date = new Date()): boolean {
  if (!blockedUntil) return false;
  const until = Date.parse(blockedUntil);
  return Number.isFinite(until) && now.getTime() < until;
}

/**
 * Whether a ticket counts as blocked: a live time block, or an open blocker.
 * Falls back to the server's flags when the relevant fields were not selected.
 */
export function isTicketBlocked(
  t: TimeBlockFields & { isBlocked?: boolean | null; blockedBy?: { state: string }[] | null },
  now: Date = new Date(),
): boolean {
  const timeBlocked =
    t.blockedUntil !== undefined ? isTimeBlockActive(t.blockedUntil, now) : t.isTimeBlocked === true;
  const dependencyBlocked = t.blockedBy
    ? t.blockedBy.some((b) => b.state !== "CLOSED")
    : t.isBlocked === true && t.isTimeBlocked !== true;
  return timeBlocked || dependencyBlocked;
}

const OFFSET_RE = /^([+-])(\d{2}):?(\d{2})$/;

function pad2(n: number): string {
  return String(n).padStart(2, "0");
}

interface WallParts {
  date: string; // YYYY-MM-DD
  time: string; // HH:MM
}

function wallParts(date: Date, zone: string): WallParts {
  const offset = OFFSET_RE.exec(zone);
  if (offset) {
    const sign = offset[1] === "-" ? -1 : 1;
    const minutes = sign * (Number(offset[2]) * 60 + Number(offset[3]));
    const shifted = new Date(date.getTime() + minutes * 60_000);
    return {
      date: `${shifted.getUTCFullYear()}-${pad2(shifted.getUTCMonth() + 1)}-${pad2(shifted.getUTCDate())}`,
      time: `${pad2(shifted.getUTCHours())}:${pad2(shifted.getUTCMinutes())}`,
    };
  }
  const timeZone = zone.toUpperCase() === "Z" || zone.toUpperCase() === "GMT" ? "UTC" : zone;
  const parts = new Intl.DateTimeFormat("en-CA", {
    timeZone,
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hourCycle: "h23",
  }).formatToParts(date);
  const get = (type: string) => parts.find((p) => p.type === type)?.value ?? "";
  return { date: `${get("year")}-${get("month")}-${get("day")}`, time: `${get("hour")}:${get("minute")}` };
}

/**
 * The instant in the viewer's zone (or `viewerZone`), e.g. "Thu Dec 10 2026 10:00 EST".
 */
export function formatLocalTime(iso: string, viewerZone?: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return iso;
  const parts = new Intl.DateTimeFormat("en-US", {
    timeZone: viewerZone,
    weekday: "short",
    month: "short",
    day: "numeric",
    year: "numeric",
    hour: "2-digit",
    minute: "2-digit",
    hourCycle: "h23",
    timeZoneName: "short",
  }).formatToParts(date);
  const get = (type: string) => parts.find((p) => p.type === type)?.value ?? "";
  return `${get("weekday")} ${get("month")} ${get("day")} ${get("year")} ${get("hour")}:${get("minute")} ${get("timeZoneName")}`;
}

/**
 * The instant as the setter wrote it, e.g. "10:00 America/New_York", with the
 * date added when it differs from the viewer's local date.
 */
export function formatSetAs(iso: string, zone: string, viewerZone?: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return `${iso} ${zone}`;
  let set: WallParts;
  try {
    set = wallParts(date, zone);
  } catch {
    // Unknown zone name for this runtime's ICU: show the UTC instant instead.
    return `${date.toISOString()} (${zone})`;
  }
  const local = viewerZone ? wallParts(date, viewerZone) : wallParts(date, Intl.DateTimeFormat().resolvedOptions().timeZone);
  return set.date === local.date ? `${set.time} ${zone}` : `${set.date} ${set.time} ${zone}`;
}

/**
 * One line describing the ticket's time block, or null when none is set:
 *   "Blocked until: Thu Dec 10 2026 10:00 EST (set as 10:00 America/New_York) — waiting on Google review"
 *   "Time block expired Thu Dec 10 2026 10:00 EST (set as 10:00 America/New_York)"
 */
export function describeTimeBlock(t: TimeBlockFields, now: Date = new Date(), viewerZone?: string): string | null {
  if (!t.blockedUntil) return null;
  // Every server-supplied field is cleaned before it reaches the terminal: an
  // unparseable `blockedUntil` is echoed as-is, and the zone and reason are free text.
  const until = terminalSafe(t.blockedUntil);
  const zone = t.blockedUntilZone ? terminalSafe(t.blockedUntilZone) : "";
  const reasonText = t.blockedUntilReason ? terminalSafe(t.blockedUntilReason) : "";
  const local = formatLocalTime(until, viewerZone);
  const setAs = zone ? ` (set as ${formatSetAs(until, zone, viewerZone)})` : "";
  const reason = reasonText ? ` — ${reasonText}` : "";
  if (isTimeBlockActive(until, now)) {
    return `Blocked until: ${local}${setAs}${reason}`;
  }
  return `Time block expired ${local}${setAs}${reason}`;
}

export interface BlockCommandOptions {
  until?: string;
  clear?: boolean;
  reason?: string;
}

/** Validates `issues ticket block` options; returns an error message or null. */
export function validateBlockOptions(opts: BlockCommandOptions): string | null {
  const hasUntil = opts.until !== undefined;
  if (hasUntil && opts.clear) return "Use either --until or --clear, not both.";
  if (!hasUntil && !opts.clear) return "One of --until <time> or --clear is required.";
  if (hasUntil && opts.until!.trim() === "") {
    return '--until needs a time with a zone, e.g. "2026-12-10 10:00 America/New_York".';
  }
  if (opts.clear && opts.reason !== undefined) return "--reason applies only with --until.";
  return null;
}
