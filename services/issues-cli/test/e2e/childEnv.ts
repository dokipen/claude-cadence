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
 * site. Add it here only if npx/tsx/node/prisma themselves need it to run, and
 * never add anything that carries a credential.
 */

/** Variables passed through by exact name (matched case-insensitively for Windows, e.g. `Path`). */
export const CHILD_ENV_ALLOWLIST: readonly string[] = [
  // Process basics for npx/node/prisma.
  "PATH",
  "TMPDIR",
  "TMP",
  "TEMP",
  "LANG",
  "CI",
  // Windows: node and npx.cmd do not start without these.
  "SystemRoot",
  "ComSpec",
  "PATHEXT",
];

/** Variables passed through by prefix, unless the name looks like a secret (CHILD_ENV_SECRET_NAME). */
export const CHILD_ENV_ALLOWED_PREFIXES: readonly string[] = [
  "LC_", // locale
  "NODE_", // NODE_OPTIONS, NODE_EXTRA_CA_CERTS, NODE_ENV, ...
  "npm_config_", // npx cache/registry/offline settings (npm_config_cache keeps npx off a cold cache)
  "PRISMA_", // prisma engine overrides
];

/** Prefix matches with a secret-looking name are dropped, e.g. NODE_AUTH_TOKEN, npm_config__authToken. */
export const CHILD_ENV_SECRET_NAME = /AUTH|TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL|KEY/i;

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
 */
export function buildChildEnv(
  extra: Record<string, string> = {},
  parent: NodeJS.ProcessEnv = process.env,
): Record<string, string> {
  const env: Record<string, string> = {};
  for (const [name, value] of Object.entries(parent)) {
    if (value !== undefined && allowed(name)) env[name] = value;
  }
  return { ...env, ...extra };
}
