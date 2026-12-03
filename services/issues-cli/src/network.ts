// Keep in sync with describeNetworkError in services/issues-mcp/src/client.ts
// (#808): the MCP server ships a self-contained bundle, so it has its own copy.
interface NetFields {
  code?: unknown;
  address?: unknown;
  hostname?: unknown;
  port?: unknown;
  errors?: unknown;
  cause?: unknown;
}

function asFields(value: unknown): NetFields | null {
  return typeof value === "object" && value !== null ? (value as NetFields) : null;
}

function str(value: unknown): string | undefined {
  return typeof value === "string" && value !== "" ? value : undefined;
}

// Socket errno codes (ECONNREFUSED, EAI_AGAIN...) and undici UND_ERR_* codes.
// Rejects Node ERR_* codes such as ERR_INVALID_URL: those are not network failures.
const CODE_RE = /^(?:E(?!RR)[A-Z][A-Z0-9_]*|UND_ERR_[A-Z0-9_]+)$/;

function errorCode(f: NetFields | null | undefined): string | undefined {
  const code = str(f?.code);
  return code !== undefined && CODE_RE.test(code) ? code : undefined;
}

function hasLocation(f: NetFields): boolean {
  return str(f.address) !== undefined || str(f.hostname) !== undefined;
}

/** "addr:port", bracketing IPv6 addresses as Node does ("[::1]:4000"). */
function formatAddress(address: string, port: unknown): string {
  if (typeof port !== "number" && str(port) === undefined) return address;
  return address.includes(":") ? `[${address}]:${String(port)}` : `${address}:${String(port)}`;
}

/**
 * Describe the socket-level cause of a failed fetch (undici's
 * `TypeError("fetch failed")`), e.g. "EHOSTUNREACH 192.168.86.28:443".
 * Returns null when the cause carries no error code.
 */
export function describeNetworkError(err: unknown): string | null {
  const cause = asFields(asFields(err)?.cause);
  if (!cause) return null;

  // undici wraps multi-address connect failures in an AggregateError whose
  // entries carry the code/address; prefer the first coded entry.
  const entries = Array.isArray(cause.errors)
    ? cause.errors.map(asFields).filter((e): e is NetFields => e !== null)
    : [];
  const entry =
    entries.find((e) => errorCode(e) !== undefined) ?? entries.find(hasLocation);

  const code = errorCode(cause) ?? errorCode(entry);
  if (!code) return null;

  const loc = hasLocation(cause) ? cause : entry;
  const address = str(loc?.address);
  if (address) return `${code} ${formatAddress(address, loc?.port)}`;
  const hostname = str(loc?.hostname);
  return hostname ? `${code} ${hostname}` : code;
}

/**
 * The error's message plus its network cause, e.g.
 * "fetch failed (ECONNRESET 10.0.0.1:443)". The cause is left out when the
 * message already names its code (e.g. "connect ECONNREFUSED 1.2.3.4:443").
 */
export function messageWithNetworkDetail(error: Error): string {
  const detail = describeNetworkError(error);
  const code = detail?.split(" ")[0];
  return detail && code && !error.message.includes(code) ? `${error.message} (${detail})` : error.message;
}
