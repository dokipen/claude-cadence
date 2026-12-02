/**
 * Heuristic check for a CUID: a lowercase alphanumeric string starting with 'c'.
 *
 * Real CUIDs are 25 characters, but this is lenient on length: it accepts 25
 * or more characters ('c' followed by at least 24), so longer cuid-like ids
 * still pass. A human-readable name that happens to match the pattern would be
 * treated as an id; in practice names like "claude-cadence" never do.
 */
export function isCuid(value: string): boolean {
  return /^c[a-z0-9]{24,}$/.test(value);
}
