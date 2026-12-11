import type { Ticket, TicketState } from "../types";

/** Largest delay setTimeout accepts; longer delays fire immediately. */
export const MAX_TIMEOUT_MS = 2 ** 31 - 1;

/** Parses an ISO instant; null when missing or unparseable. */
export function parseBlockedUntil(blockedUntil: string | null | undefined): number | null {
  if (!blockedUntil) return null;
  const ms = Date.parse(blockedUntil);
  return Number.isNaN(ms) ? null : ms;
}

/** True while the time block is in the future (computed locally, not from the server's isTimeBlocked). */
export function isTimeBlockActive(
  ticket: Pick<Ticket, "blockedUntil">,
  now: number = Date.now(),
): boolean {
  const until = parseBlockedUntil(ticket.blockedUntil);
  return until !== null && until > now;
}

/** True when blockedUntil is set but already passed. */
export function isTimeBlockExpired(
  ticket: Pick<Ticket, "blockedUntil">,
  now: number = Date.now(),
): boolean {
  const until = parseBlockedUntil(ticket.blockedUntil);
  return until !== null && until <= now;
}

/** True when any blocker ticket is not CLOSED. */
export function hasOpenBlocker(ticket: { blockedBy: { state: TicketState }[] }): boolean {
  return ticket.blockedBy.some((b) => b.state !== "CLOSED");
}

/** Blocked = active time block or an open blocker ticket. */
export function isTicketBlocked(
  ticket: Pick<Ticket, "blockedUntil"> & { blockedBy: { state: TicketState }[] },
  now: number = Date.now(),
): boolean {
  return isTimeBlockActive(ticket, now) || hasOpenBlocker(ticket);
}

const DISPLAY_OPTIONS: Intl.DateTimeFormatOptions = {
  month: "short",
  day: "numeric",
  hour: "numeric",
  minute: "2-digit",
};

/**
 * Formats an instant in the viewer's zone (or `timeZone` when given), e.g.
 * "Dec 10, 10:00 AM EST".
 */
export function formatInstant(iso: string, timeZone?: string): string {
  return new Intl.DateTimeFormat("en-US", {
    ...DISPLAY_OPTIONS,
    timeZoneName: "short",
    ...(timeZone ? { timeZone } : {}),
  }).format(new Date(iso));
}

const OFFSET_RE = /^([+-])(\d{2}):?(\d{2})$/;

/**
 * Formats the wall time of `iso` in the zone the block was written in, followed
 * by that zone as written, e.g. "Dec 10, 10:00 AM America/New_York". Offsets
 * ("+02:00") are applied by hand when the engine's Intl does not accept them.
 */
export function formatWallTime(iso: string, zone: string): string {
  const date = new Date(iso);
  let wall: string;
  try {
    wall = new Intl.DateTimeFormat("en-US", { ...DISPLAY_OPTIONS, timeZone: zone }).format(date);
  } catch {
    const m = OFFSET_RE.exec(zone);
    if (m) {
      const sign = m[1] === "-" ? -1 : 1;
      const offsetMs = sign * (Number(m[2]) * 60 + Number(m[3])) * 60_000;
      wall = new Intl.DateTimeFormat("en-US", { ...DISPLAY_OPTIONS, timeZone: "UTC" }).format(
        new Date(date.getTime() + offsetMs),
      );
    } else {
      wall = new Intl.DateTimeFormat("en-US", { ...DISPLAY_OPTIONS, timeZone: "UTC" }).format(date);
      return `${wall} UTC`;
    }
  }
  return `${wall} ${zone}`;
}

/** The browser's IANA zone, falling back to UTC. */
export function browserTimeZone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
  } catch {
    return "UTC";
  }
}

/** Builds the `until` string the server parses: "<YYYY-MM-DDTHH:MM> <zone>". */
export function buildUntilInput(localDateTime: string, zone: string): string {
  return `${localDateTime} ${zone}`;
}
