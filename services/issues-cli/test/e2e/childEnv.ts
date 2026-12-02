/**
 * Environment for the child processes the e2e suite spawns (the throwaway
 * issues server, prisma, and the CLI under test).
 *
 * Why an allowlist: children used to inherit `...process.env`, so every secret
 * in the developer's shell or the CI runner (GH_TOKEN, cloud credentials, API
 * keys, ISSUES_AUTH_TOKEN, ...) reached the server, prisma and the CLI. Now a
 * child gets only the variables below plus the ones the caller sets explicitly.
 *
 * Need another variable? If a test needs it, pass it in `extra` at the call
 * site. Add it here only if npx/tsx/node/prisma/git themselves need it to run,
 * and never add anything that carries a credential.
 *
 * Deliberately absent: HTTP(S)_PROXY/NO_PROXY, SSL_CERT_*, npm registry and
 * userconfig settings. The children need no network (tsx and prisma resolve
 * from local node_modules, the server and CLI talk over localhost), and those
 * values can embed credentials (http://user:pass@proxy, .npmrc auth tokens).
 * Variables with "AUTH" in the name are dropped too, so NODE_TLS_REJECT_UNAUTHORIZED
 * never reaches a child: nothing in it talks TLS.
 */

/** Variables passed through by exact name (matched case-insensitively for Windows, e.g. `Path`). */
export const CHILD_ENV_ALLOWLIST: readonly string[] = [
  // Process basics for npx/node/prisma.
  "PATH",
  "TMPDIR",
  "TMP",
  "TEMP",
  "LANG",
  "TZ",
  "CI",
  // npx cache location and offline mode, so a temp HOME never means a cold npx cache.
  "npm_config_cache",
  "npm_config_offline",
  "npm_config_prefer_offline",
  "npm_config_loglevel",
  // Windows: node and npx.cmd do not start without these.
  "SystemRoot",
  "ComSpec",
  "PATHEXT",
];

/** Variables passed through by prefix, unless the name looks secret (CHILD_ENV_SECRET_NAME). */
export const CHILD_ENV_ALLOWED_PREFIXES: readonly string[] = [
  "LC_", // locale
  "NODE_", // NODE_ENV (set by vitest), NODE_OPTIONS, NODE_EXTRA_CA_CERTS, ...
  "PRISMA_", // prisma engine overrides
];

/**
 * Prefix matches whose name looks like a secret or may carry one in its value
 * (a URL or proxy can embed user:pass) are dropped, e.g. NODE_AUTH_TOKEN,
 * PRISMA_ACCELERATE_API_KEY. Fails closed: a harmless match is dropped too.
 */
export const CHILD_ENV_SECRET_NAME = /AUTH|TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL|KEY|URL|PROXY/i;

function allowed(name: string): boolean {
  const upper = name.toUpperCase();
  if (CHILD_ENV_ALLOWLIST.some((allowedName) => allowedName.toUpperCase() === upper)) return true;
  return (
    CHILD_ENV_ALLOWED_PREFIXES.some((prefix) => upper.startsWith(prefix.toUpperCase())) &&
    !CHILD_ENV_SECRET_NAME.test(name)
  );
}

/**
 * The allowlisted subset of `parent`, then `extra` on top. `extra` is where
 * callers set HOME, DATABASE_URL, ISSUES_AUTH_TOKEN and other test variables.
 * An `extra` key replaces a parent key that differs only in case (Windows
 * `Path` vs `PATH`), so the child never sees both.
 */
export function buildChildEnv(
  extra: Record<string, string> = {},
  parent: NodeJS.ProcessEnv = process.env,
): Record<string, string> {
  const overridden = new Set(Object.keys(extra).map((name) => name.toUpperCase()));
  const env: Record<string, string> = {};
  for (const [name, value] of Object.entries(parent)) {
    if (value !== undefined && allowed(name) && !overridden.has(name.toUpperCase())) env[name] = value;
  }
  return { ...env, ...extra };
}
