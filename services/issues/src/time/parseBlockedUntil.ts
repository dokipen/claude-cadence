import { GraphQLError } from "graphql";

/**
 * Parsing for the time-based ticket block (`setTicketBlockedUntil`).
 *
 * Accepted input:
 *   - ISO 8601 with Z or an offset: 2026-12-10T15:00:00Z, 2026-12-10T10:00-05:00
 *     (a space may replace the T)
 *   - "YYYY-MM-DD HH:MM[:SS] <ZONE>" (or T separator) where ZONE is an IANA name
 *     (America/New_York), UTC/GMT/Z, an offset (+02:00, -0500), or a US
 *     abbreviation (ET/EST/EDT, CT/CST/CDT, MT/MST/MDT, PT/PST/PDT), which is
 *     stored as its IANA zone.
 *
 * Dependency-free: IANA offsets come from Intl.DateTimeFormat.
 */

export interface ParsedBlockedUntil {
  /** The UTC instant the block ends. */
  instant: Date;
  /** Normalized zone: IANA name, "UTC", or an offset like "+02:00". */
  zone: string;
}

const MAX_INPUT_LENGTH = 100;

const US_ABBREVIATIONS: Record<string, string> = {
  ET: "America/New_York",
  EST: "America/New_York",
  EDT: "America/New_York",
  CT: "America/Chicago",
  CST: "America/Chicago",
  CDT: "America/Chicago",
  MT: "America/Denver",
  MST: "America/Denver",
  MDT: "America/Denver",
  PT: "America/Los_Angeles",
  PST: "America/Los_Angeles",
  PDT: "America/Los_Angeles",
};

const UTC_NAMES = new Set(["Z", "UTC", "GMT"]);

const DATE_TIME_RE =
  /^(\d{4})-(\d{2})-(\d{2})[T ](\d{2}):(\d{2})(?::(\d{2})(?:\.(\d{1,3})\d*)?)?\s*(.*)$/i;
const OFFSET_RE = /^([+-])(\d{2})(?::?(\d{2}))?$/;

const MINUTE_MS = 60_000;
const DAY_MS = 86_400_000;

function badInput(message: string): GraphQLError {
  return new GraphQLError(message, { extensions: { code: "BAD_USER_INPUT" } });
}

const formatterCache = new Map<string, Intl.DateTimeFormat>();
// Keys come from user input (zone names are case-insensitive, so variants of
// one zone are distinct keys); cap the cache so it cannot grow without bound.
const MAX_CACHED_FORMATTERS = 1000;

function formatterFor(zone: string): Intl.DateTimeFormat {
  let f = formatterCache.get(zone);
  if (!f) {
    f = new Intl.DateTimeFormat("en-US", {
      timeZone: zone,
      hourCycle: "h23",
      year: "numeric",
      month: "2-digit",
      day: "2-digit",
      hour: "2-digit",
      minute: "2-digit",
      second: "2-digit",
    });
    if (formatterCache.size >= MAX_CACHED_FORMATTERS) formatterCache.clear();
    formatterCache.set(zone, f);
  }
  return f;
}

/** Resolve an IANA zone name to its canonical form, or null if unknown. */
function resolveIanaZone(name: string): string | null {
  // Only accept things that look like zone names; Intl also accepts offsets
  // on newer runtimes, which we handle separately.
  if (!/^[A-Za-z][A-Za-z0-9_+\-/]*$/.test(name)) return null;
  try {
    return formatterFor(name).resolvedOptions().timeZone;
  } catch {
    return null;
  }
}

interface WallFields {
  year: number;
  month: number;
  day: number;
  hour: number;
  minute: number;
  second: number;
}

function wallFieldsInZone(instant: Date, zone: string): WallFields {
  const parts = formatterFor(zone).formatToParts(instant);
  const get = (type: string) => Number(parts.find((p) => p.type === type)?.value);
  return {
    year: get("year"),
    month: get("month"),
    day: get("day"),
    hour: get("hour") % 24,
    minute: get("minute"),
    second: get("second"),
  };
}

/** Offset of `zone` from UTC at `instantMs`, in ms (wall time minus UTC). */
function zoneOffsetMs(instantMs: number, zone: string): number {
  const wholeSecond = Math.floor(instantMs / 1000) * 1000;
  const w = wallFieldsInZone(new Date(wholeSecond), zone);
  const wallMs = Date.UTC(w.year, w.month - 1, w.day, w.hour, w.minute, w.second);
  return wallMs - wholeSecond;
}

/**
 * Convert a wall-clock time (expressed as ms since epoch as if it were UTC) in
 * an IANA zone to the UTC instant. Returns null for times skipped by a DST gap.
 * Ambiguous (repeated) times resolve to the earlier instant.
 */
export function wallTimeToInstant(wallMs: number, zone: string): number | null {
  const candidateOffsets = new Set([
    zoneOffsetMs(wallMs - DAY_MS, zone),
    zoneOffsetMs(wallMs, zone),
    zoneOffsetMs(wallMs + DAY_MS, zone),
  ]);
  const matches: number[] = [];
  for (const offset of candidateOffsets) {
    const instant = wallMs - offset;
    if (zoneOffsetMs(instant, zone) === offset) matches.push(instant);
  }
  if (matches.length === 0) return null;
  return Math.min(...matches);
}

function pad(n: number, width = 2): string {
  return String(n).padStart(width, "0");
}

function formatOffset(offsetMinutes: number): string {
  const sign = offsetMinutes < 0 ? "-" : "+";
  const abs = Math.abs(offsetMinutes);
  return `${sign}${pad(Math.floor(abs / 60))}:${pad(abs % 60)}`;
}

function formatWall(w: WallFields): string {
  const base = `${pad(w.year, 4)}-${pad(w.month)}-${pad(w.day)} ${pad(w.hour)}:${pad(w.minute)}`;
  return w.second ? `${base}:${pad(w.second)}` : base;
}

/** "2026-12-10 15:00 UTC" (seconds shown only when non-zero). */
export function formatUtc(instant: Date): string {
  return `${formatWall({
    year: instant.getUTCFullYear(),
    month: instant.getUTCMonth() + 1,
    day: instant.getUTCDate(),
    hour: instant.getUTCHours(),
    minute: instant.getUTCMinutes(),
    second: instant.getUTCSeconds(),
  })} UTC`;
}

/**
 * The instant as wall time in a normalized zone ("UTC", "+02:00" or an IANA
 * name), e.g. "2026-12-10 10:00 America/New_York".
 */
export function formatInZone(instant: Date, zone: string): string {
  if (zone === "UTC") return formatUtc(instant);
  const offset = OFFSET_RE.exec(zone);
  if (offset) {
    const minutes = (offset[1] === "-" ? -1 : 1) * (Number(offset[2]) * 60 + Number(offset[3] ?? 0));
    const shifted = new Date(instant.getTime() + minutes * MINUTE_MS);
    return `${formatWall({
      year: shifted.getUTCFullYear(),
      month: shifted.getUTCMonth() + 1,
      day: shifted.getUTCDate(),
      hour: shifted.getUTCHours(),
      minute: shifted.getUTCMinutes(),
      second: shifted.getUTCSeconds(),
    })} ${zone}`;
  }
  return `${formatWall(wallFieldsInZone(instant, zone))} ${zone}`;
}

type ZoneSpec = { kind: "offset"; minutes: number; zone: string } | { kind: "iana"; zone: string };

function parseZone(raw: string): ZoneSpec | null {
  const upper = raw.toUpperCase();
  if (UTC_NAMES.has(upper)) return { kind: "offset", minutes: 0, zone: "UTC" };
  const abbrev = US_ABBREVIATIONS[upper];
  if (abbrev) return { kind: "iana", zone: abbrev };
  const offset = OFFSET_RE.exec(raw);
  if (offset) {
    const hours = Number(offset[2]);
    const mins = Number(offset[3] ?? 0);
    if (hours > 14 || mins > 59) return null;
    const minutes = (offset[1] === "-" ? -1 : 1) * (hours * 60 + mins);
    return { kind: "offset", minutes, zone: formatOffset(minutes) };
  }
  const iana = resolveIanaZone(raw);
  if (iana) {
    return iana === "UTC" || iana === "Etc/UTC" ? { kind: "offset", minutes: 0, zone: "UTC" } : { kind: "iana", zone: iana };
  }
  return null;
}

/**
 * Parse the raw `until` string from `setTicketBlockedUntil`.
 * Throws a BAD_USER_INPUT GraphQLError for anything not accepted, including a
 * time that is not after `now`.
 */
export function parseBlockedUntil(input: string, now: Date): ParsedBlockedUntil {
  const trimmed = input.trim();
  if (!trimmed) {
    throw badInput("Blocked-until time is required");
  }
  if (trimmed.length > MAX_INPUT_LENGTH) {
    throw badInput(`Blocked-until time must be at most ${MAX_INPUT_LENGTH} characters`);
  }

  const m = DATE_TIME_RE.exec(trimmed);
  if (!m) {
    throw badInput(
      `Could not parse blocked-until time "${trimmed}". Use ISO 8601 with a zone ` +
        `(2026-12-10T15:00:00Z, 2026-12-10T10:00-05:00) or "YYYY-MM-DD HH:MM <zone>" ` +
        `(2026-12-10 10:00 America/New_York)`,
    );
  }

  const [, y, mo, d, h, mi, s, frac, zoneRaw] = m;
  const fields: WallFields = {
    year: Number(y),
    month: Number(mo),
    day: Number(d),
    hour: Number(h),
    minute: Number(mi),
    second: Number(s ?? 0),
  };
  const millis = frac ? Number(frac.padEnd(3, "0")) : 0;

  const wallMs = Date.UTC(fields.year, fields.month - 1, fields.day, fields.hour, fields.minute, fields.second, millis);
  const check = new Date(wallMs);
  if (
    fields.hour > 23 ||
    fields.minute > 59 ||
    fields.second > 59 ||
    check.getUTCFullYear() !== fields.year ||
    check.getUTCMonth() !== fields.month - 1 ||
    check.getUTCDate() !== fields.day
  ) {
    throw badInput(`Invalid date or time in "${trimmed}"`);
  }

  const zoneText = zoneRaw.trim();
  if (!zoneText) {
    throw badInput(
      `Blocked-until time "${trimmed}" has no time zone. Add one, e.g. "${trimmed} UTC", ` +
        `"${trimmed} America/New_York" or an offset like -05:00`,
    );
  }

  const zone = parseZone(zoneText);
  if (!zone) {
    throw badInput(
      `Unknown time zone "${zoneText}". Use an IANA name (America/New_York), UTC, ` +
        `an offset (+02:00) or ET/CT/MT/PT`,
    );
  }

  let instantMs: number;
  if (zone.kind === "offset") {
    instantMs = wallMs - zone.minutes * MINUTE_MS;
  } else {
    const resolved = wallTimeToInstant(wallMs, zone.zone);
    if (resolved === null) {
      throw badInput(
        `${formatWall(fields)} does not exist in ${zone.zone} (skipped by a daylight-saving change)`,
      );
    }
    instantMs = resolved;
  }

  const instant = new Date(instantMs);
  if (instantMs <= now.getTime()) {
    throw badInput(
      `Blocked-until time must be in the future (got ${formatUtc(instant)}, now ${formatUtc(now)})`,
    );
  }

  return { instant, zone: zone.zone };
}
