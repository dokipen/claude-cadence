import {
  readFileSync,
  writeFileSync,
  mkdirSync,
  unlinkSync,
  existsSync,
  renameSync,
  rmSync,
  openSync,
  closeSync,
  statSync,
  linkSync,
  utimesSync,
  chmodSync,
  readdirSync,
  lstatSync,
} from "node:fs";
import { join } from "node:path";
import { homedir } from "node:os";
import { randomBytes } from "node:crypto";

const CONFIG_DIR = join(homedir(), ".issues-cli");
const CONFIG_FILE = join(CONFIG_DIR, "config.json");
const AUTH_FILE = join(CONFIG_DIR, "auth.json");

function ensureConfigDir(): void {
  mkdirSync(CONFIG_DIR, { recursive: true, mode: 0o700 });
  // mkdir's mode only applies on creation. Tighten a pre-existing looser dir, so
  // other local users cannot plant auth.json or auth.lock in it.
  try {
    chmodSync(CONFIG_DIR, 0o700);
  } catch {
    // Not ours to chmod (e.g. a shared mount); the files themselves stay 0600.
  }
}

interface ConfigFile {
  apiUrl?: string;
}

interface AuthFile {
  token?: string;
  refreshToken?: string;
}

function readJsonFile<T>(path: string): T | null {
  try {
    const content = readFileSync(path, "utf-8");
    return JSON.parse(content) as T;
  } catch {
    return null;
  }
}

export function getApiUrl(): string {
  if (process.env.ISSUES_API_URL) {
    return process.env.ISSUES_API_URL;
  }

  const config = readJsonFile<ConfigFile>(CONFIG_FILE);
  if (config?.apiUrl) {
    return config.apiUrl;
  }

  return "http://localhost:4000";
}

export function getAuthToken(): string | undefined {
  if (process.env.ISSUES_AUTH_TOKEN) {
    return process.env.ISSUES_AUTH_TOKEN;
  }

  const auth = readJsonFile<AuthFile>(AUTH_FILE);
  return auth?.token ?? undefined;
}

/**
 * The access token other `issues` processes share through auth.json, used to
 * spot a rotation by another process. Undefined when ISSUES_AUTH_TOKEN pins
 * the token: then the file is not this process's credential, and adopting it
 * would silently override the pinned token.
 */
export function getStoredAuthToken(): string | undefined {
  if (process.env.ISSUES_AUTH_TOKEN) {
    return undefined;
  }
  const auth = readJsonFile<AuthFile>(AUTH_FILE);
  return auth?.token ?? undefined;
}

export function getRefreshToken(): string | undefined {
  if (process.env.ISSUES_REFRESH_TOKEN) {
    return process.env.ISSUES_REFRESH_TOKEN;
  }

  const auth = readJsonFile<AuthFile>(AUTH_FILE);
  return auth?.refreshToken ?? undefined;
}

/** A temp auth file this old was left by a writer that died before its rename. */
export const STALE_AUTH_TMP_MS = 60_000;
// The names setAuthTokens gives its temp files: auth.json.<pid>.<8 hex>.tmp.
const AUTH_TMP_NAME = /^auth\.json\.\d+\.[0-9a-f]{8}\.tmp$/;

/**
 * Best effort: remove temp files that a killed writer (SIGKILL between write
 * and rename) left behind (#812). Only old ones, so another process's write in
 * progress is never touched.
 */
function sweepStaleAuthTmpFiles(): void {
  let names: string[];
  try {
    names = readdirSync(CONFIG_DIR);
  } catch {
    return;
  }
  const now = Date.now();
  for (const name of names) {
    if (!AUTH_TMP_NAME.test(name)) continue;
    const path = join(CONFIG_DIR, name);
    try {
      if (now - lstatSync(path).mtimeMs > STALE_AUTH_TMP_MS) rmSync(path, { force: true });
    } catch {
      // Gone already, or not ours to remove.
    }
  }
}

export function setAuthTokens(token: string, refreshToken: string): void {
  ensureConfigDir();
  const auth: AuthFile = { token, refreshToken };
  // Write to a temp file and rename it into place, so another `issues` process
  // reading auth.json never sees a half-written file (which reads as "no token").
  const tmp = `${AUTH_FILE}.${process.pid}.${randomBytes(4).toString("hex")}.tmp`;
  try {
    // "wx": never follow a pre-planted file or symlink at the temp path.
    writeFileSync(tmp, JSON.stringify(auth, null, 2) + "\n", { encoding: "utf-8", mode: 0o600, flag: "wx" });
    renameSync(tmp, AUTH_FILE);
  } catch (err) {
    rmSync(tmp, { force: true });
    throw err;
  }
  sweepStaleAuthTmpFiles();
}

const LOCK_FILE = join(CONFIG_DIR, "auth.lock");
/** A lock older than this is from a crashed process and is taken over. */
export const AUTH_LOCK_STALE_MS = 30_000;
/** How long to wait for another process's refresh before going ahead without the lock. */
export const AUTH_LOCK_WAIT_MS = 15_000;
const AUTH_LOCK_POLL_MS = 50;

/** The holder touches the lock this often, so a slow refresh is never mistaken for a crash. */
const AUTH_LOCK_HEARTBEAT_MS = AUTH_LOCK_STALE_MS / 3;

function isStale(path: string): boolean {
  try {
    return Date.now() - statSync(path).mtimeMs > AUTH_LOCK_STALE_MS;
  } catch {
    return false; // Gone: nothing to take over.
  }
}

function readLockOwner(path: string): string | null {
  try {
    return readFileSync(path, "utf-8").trim();
  } catch {
    return null;
  }
}

/**
 * Remove a lock left by a crashed process. A stat-then-unlink could delete a
 * fresh lock another process created in between, letting two processes hold
 * it at once. So move the lock aside atomically and check the moved file: if
 * it turns out to be live, link it back (link fails rather than overwrite if
 * someone has created a new lock since).
 */
function reapStaleLock(): void {
  if (!isStale(LOCK_FILE)) return;
  const aside = `${LOCK_FILE}.${process.pid}.${randomBytes(4).toString("hex")}.stale`;
  try {
    renameSync(LOCK_FILE, aside);
  } catch {
    return; // Someone else already moved or released it.
  }
  if (!isStale(aside)) {
    try {
      linkSync(aside, LOCK_FILE);
    } catch {
      // A new lock already exists; the moved one's holder will not remove it (owner check).
    }
  }
  rmSync(aside, { force: true });
}

function tryAcquireLock(owner: string): boolean {
  let fd: number;
  try {
    fd = openSync(LOCK_FILE, "wx", 0o600);
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code !== "EEXIST") throw err;
    reapStaleLock();
    return false;
  }
  try {
    writeFileSync(fd, `${owner}\n`);
  } catch (err) {
    closeSync(fd);
    rmSync(LOCK_FILE, { force: true }); // Don't leave an ownerless lock for others to wait on.
    throw err;
  }
  closeSync(fd);
  return true;
}

/** Remove the lock only if this caller still owns it (it may have been taken over). */
function releaseLock(owner: string): void {
  if (readLockOwner(LOCK_FILE) === owner) {
    rmSync(LOCK_FILE, { force: true });
  }
}

/**
 * Run `fn` while holding an exclusive lock shared by every `issues` process
 * that uses this config dir. Refresh tokens are single-use, so two processes
 * refreshing at once would revoke each other's tokens (#766).
 *
 * Best effort: if the lock cannot be taken within AUTH_LOCK_WAIT_MS, or the
 * config dir is unwritable, `fn` runs unlocked. A slow refresh is better than
 * a hung CLI, and the caller still re-reads auth.json after a failed refresh.
 */
export async function withAuthLock<T>(fn: () => Promise<T>): Promise<T> {
  const owner = `${process.pid}.${randomBytes(8).toString("hex")}`;
  let held = false;
  try {
    ensureConfigDir();
    const deadline = Date.now() + AUTH_LOCK_WAIT_MS;
    while (!(held = tryAcquireLock(owner)) && Date.now() < deadline) {
      await new Promise((resolve) => setTimeout(resolve, AUTH_LOCK_POLL_MS));
    }
  } catch {
    held = false; // Unwritable config dir: proceed unlocked.
  }

  let heartbeat: NodeJS.Timeout | undefined;
  if (held) {
    heartbeat = setInterval(() => {
      if (readLockOwner(LOCK_FILE) !== owner) return;
      try {
        const now = new Date();
        utimesSync(LOCK_FILE, now, now);
      } catch {
        // Lock gone; nothing to keep fresh.
      }
    }, AUTH_LOCK_HEARTBEAT_MS);
    heartbeat.unref();
  }

  try {
    return await fn();
  } finally {
    if (heartbeat) clearInterval(heartbeat);
    if (held) releaseLock(owner);
  }
}

export function clearAuthToken(): void {
  if (existsSync(AUTH_FILE)) {
    unlinkSync(AUTH_FILE);
  }
}
