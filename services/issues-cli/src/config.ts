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
} from "node:fs";
import { join } from "node:path";
import { homedir } from "node:os";
import { randomBytes } from "node:crypto";

const CONFIG_DIR = join(homedir(), ".issues-cli");
const CONFIG_FILE = join(CONFIG_DIR, "config.json");
const AUTH_FILE = join(CONFIG_DIR, "auth.json");

function ensureConfigDir(): void {
  mkdirSync(CONFIG_DIR, { recursive: true, mode: 0o700 });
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

export function getRefreshToken(): string | undefined {
  if (process.env.ISSUES_REFRESH_TOKEN) {
    return process.env.ISSUES_REFRESH_TOKEN;
  }

  const auth = readJsonFile<AuthFile>(AUTH_FILE);
  return auth?.refreshToken ?? undefined;
}

export function setAuthTokens(token: string, refreshToken: string): void {
  ensureConfigDir();
  const auth: AuthFile = { token, refreshToken };
  // Write to a temp file and rename it into place, so another `issues` process
  // reading auth.json never sees a half-written file (which reads as "no token").
  const tmp = `${AUTH_FILE}.${process.pid}.${randomBytes(4).toString("hex")}.tmp`;
  try {
    writeFileSync(tmp, JSON.stringify(auth, null, 2) + "\n", { encoding: "utf-8", mode: 0o600 });
    renameSync(tmp, AUTH_FILE);
  } catch (err) {
    rmSync(tmp, { force: true });
    throw err;
  }
}

const LOCK_FILE = join(CONFIG_DIR, "auth.lock");
/** A lock older than this is from a crashed process and is taken over. */
export const AUTH_LOCK_STALE_MS = 30_000;
/** How long to wait for another process's refresh before going ahead without the lock. */
export const AUTH_LOCK_WAIT_MS = 15_000;
const AUTH_LOCK_POLL_MS = 50;

function tryAcquireLock(): boolean {
  try {
    const fd = openSync(LOCK_FILE, "wx", 0o600);
    writeFileSync(fd, `${process.pid}\n`);
    closeSync(fd);
    return true;
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code !== "EEXIST") throw err;
    try {
      if (Date.now() - statSync(LOCK_FILE).mtimeMs > AUTH_LOCK_STALE_MS) {
        rmSync(LOCK_FILE, { force: true });
      }
    } catch {
      // Lock vanished between open and stat: retry on the next poll.
    }
    return false;
  }
}

/**
 * Run `fn` while holding an exclusive lock shared by every `issues` process
 * that uses this config dir. Refresh tokens are single-use, so two processes
 * refreshing at once would revoke each other's tokens (#766). If the lock
 * cannot be taken within AUTH_LOCK_WAIT_MS, `fn` runs anyway: a slow refresh
 * is better than a hung CLI, and the caller still re-reads auth.json on failure.
 */
export async function withAuthLock<T>(fn: () => Promise<T>): Promise<T> {
  let held = false;
  try {
    ensureConfigDir();
    const deadline = Date.now() + AUTH_LOCK_WAIT_MS;
    while (!(held = tryAcquireLock()) && Date.now() < deadline) {
      await new Promise((resolve) => setTimeout(resolve, AUTH_LOCK_POLL_MS));
    }
  } catch {
    held = false; // Unwritable config dir: proceed unlocked.
  }
  try {
    return await fn();
  } finally {
    if (held) rmSync(LOCK_FILE, { force: true });
  }
}

export function clearAuthToken(): void {
  if (existsSync(AUTH_FILE)) {
    unlinkSync(AUTH_FILE);
  }
}
