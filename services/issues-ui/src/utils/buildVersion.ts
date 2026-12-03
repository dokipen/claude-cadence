/** The issues-ui build SHA injected at build time ("dev" for local builds). */
export function uiBuildSha(): string {
  return typeof __BUILD_SHA__ !== "undefined" ? __BUILD_SHA__ : "dev";
}

const HEX_SHA = /^[0-9a-f]{7,40}$/i;
const DESCRIBE_SHA = /-g([0-9a-f]{7,40})$/i;

/**
 * Extract a commit SHA from a build version string. Accepts a bare SHA
 * (full or abbreviated) or `git describe --tags --always --dirty` output
 * such as `v1.2-3-gabc1234-dirty`. Returns null when the version carries no
 * SHA (e.g. "dev", "", a plain semver, or an exact-tag describe like "v1.2"),
 * so such versions are reported as unknown rather than flagged.
 */
export function extractSha(version: string | null | undefined): string | null {
  if (!version) return null;
  const v = version.trim().replace(/-dirty$/, "");
  const described = DESCRIBE_SHA.exec(v);
  if (described) return described[1].toLowerCase();
  return HEX_SHA.test(v) ? v.toLowerCase() : null;
}

/**
 * The issues-ui build's commit time (RFC 3339) injected at build time, or ""
 * for builds that were not stamped.
 */
export function uiBuildCommitTime(): string {
  return typeof __BUILD_COMMIT_TIME__ !== "undefined" ? __BUILD_COMMIT_TIME__ : "";
}

/** A build to compare against: its SHA-bearing version and commit time. */
export interface BuildStamp {
  sha: string;
  commitTime?: string | null;
}

export function uiBuild(): BuildStamp {
  return { sha: uiBuildSha(), commitTime: uiBuildCommitTime() };
}

/**
 * - match: same commit as the UI build.
 * - older: a different commit, committed before the UI build's commit, or one
 *   that reports no commit time while the UI build has one (it predates
 *   commit-time stamping, #809). Trade-off: a newer build stamped with a sha
 *   but no commit time (e.g. a hand-run `go build -ldflags -X ...Version=`)
 *   is also called older. Such a warning is a false alarm that a stamped
 *   rebuild clears; the alternative would hide every pre-#809 component.
 * - newer: a different commit, committed after the UI build's. Normal when
 *   components deploy independently: the UI only redeploys when its own files
 *   change.
 * - differs: a different commit whose age cannot be told apart (the UI build
 *   has no commit time, or both times are equal).
 * - unknown: either side carries no SHA (e.g. local "dev" builds).
 */
export type VersionComparison = "match" | "older" | "newer" | "differs" | "unknown";

function parseTime(t: string | null | undefined): number | null {
  if (!t) return null;
  const ms = Date.parse(t);
  return Number.isNaN(ms) ? null : ms;
}

/**
 * Compare a component's build against the UI's build. Abbreviated SHAs match
 * by prefix; differing SHAs are ordered by commit time.
 */
export function compareToUi(
  componentVersion: string | null | undefined,
  componentCommitTime?: string | null,
  ui: BuildStamp = uiBuild(),
): VersionComparison {
  const a = extractSha(componentVersion);
  const b = extractSha(ui.sha);
  if (!a || !b) return "unknown";
  if (a.startsWith(b) || b.startsWith(a)) return "match";
  const uiTime = parseTime(ui.commitTime);
  if (uiTime === null) return "differs";
  const componentTime = parseTime(componentCommitTime);
  if (componentTime === null || componentTime < uiTime) return "older";
  return componentTime > uiTime ? "newer" : "differs";
}

/**
 * Whether a comparison is worth a redeploy warning: the component is behind
 * the UI build, or may be. A newer component is not.
 */
export function isBehindUi(c: VersionComparison): boolean {
  return c === "older" || c === "differs";
}

const MAX_DISPLAY_LEN = 32;

/**
 * Shorten a SHA-bearing version for display; other versions pass through,
 * truncated (they come from agentd registration and are not length-capped).
 */
export function shortVersion(version: string | null | undefined): string {
  if (!version) return "—";
  const sha = extractSha(version);
  if (!sha) return version.length > MAX_DISPLAY_LEN ? `${version.slice(0, MAX_DISPLAY_LEN)}…` : version;
  const short = sha.slice(0, 7);
  return /-dirty$/.test(version.trim()) ? `${short}-dirty` : short;
}
