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

export type VersionComparison = "match" | "differs" | "unknown";

/**
 * Compare a component's build version against the UI's build SHA. Abbreviated
 * SHAs match by prefix. "unknown" when either side carries no SHA, so local
 * "dev" builds are never flagged.
 */
export function compareToUi(componentVersion: string | null | undefined, uiSha: string = uiBuildSha()): VersionComparison {
  const a = extractSha(componentVersion);
  const b = extractSha(uiSha);
  if (!a || !b) return "unknown";
  return a.startsWith(b) || b.startsWith(a) ? "match" : "differs";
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
