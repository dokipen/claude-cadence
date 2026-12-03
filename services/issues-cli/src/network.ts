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

function hasLocation(f: NetFields): boolean {
  return str(f.address) !== undefined || str(f.hostname) !== undefined;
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
    entries.find((e) => str(e.code) !== undefined) ?? entries.find(hasLocation);

  const code = str(cause.code) ?? str(entry?.code);
  if (!code) return null;

  const loc = hasLocation(cause) ? cause : entry;
  const address = str(loc?.address);
  if (address) {
    const port = loc?.port;
    return typeof port === "number" || str(port) !== undefined
      ? `${code} ${address}:${String(port)}`
      : `${code} ${address}`;
  }
  const hostname = str(loc?.hostname);
  return hostname ? `${code} ${hostname}` : code;
}
