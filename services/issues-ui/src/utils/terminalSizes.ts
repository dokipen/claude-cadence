// Registry of the cols/rows of every mounted interactive terminal, keyed by
// session. Read by SessionOutputTooltip so a hover preview of a session that
// already has an open terminal window renders at that window's size instead
// of resizing the shared PTY to the tooltip's size (#821).
//
// A module-level store rather than React context: tooltips render in the
// board (TicketCard, KanbanColumn, TicketDetail) as well as the Agents
// sidebar, outside AgentManager's tree.

export interface TerminalSize {
  cols: number;
  rows: number;
}

type Listener = (size: TerminalSize | undefined) => void;

// key -> owner -> size. Several owners can view one session (e.g. a window
// that is reconnecting while a new one mounts); the most recent writer wins.
const sizes = new Map<string, Map<symbol, TerminalSize>>();
const listeners = new Map<string, Set<Listener>>();

// key -> the last size any window of this tab set for the session, kept after
// the window closes. Closing a window does not resize the PTY, so this is the
// PTY's size unless another client has resized it since. The hover preview
// falls back to it when agentd sends no size frame (builds before #834, #850).
// Oldest-updated entries are dropped past MAX_LAST_SIZES.
const lastSizes = new Map<string, TerminalSize>();
const MAX_LAST_SIZES = 256;

/** Key for a session, matching SessionList's sessionKey format. */
export function terminalSizeKey(agentName: string, sessionId: string): string {
  return `${agentName}:${sessionId}`;
}

function notify(key: string): void {
  const size = getTerminalSize(key);
  listeners.get(key)?.forEach((cb) => cb(size));
}

export function getTerminalSize(key: string): TerminalSize | undefined {
  const owners = sizes.get(key);
  if (!owners || owners.size === 0) return undefined;
  // Map preserves insertion order; setTerminalSize re-inserts, so the last
  // entry is the most recently updated owner.
  let last: TerminalSize | undefined;
  for (const s of owners.values()) last = s;
  return last ? { ...last } : undefined;
}

// Record size as the session's last size and mark it most recently used.
function rememberSize(key: string, size: TerminalSize): void {
  lastSizes.delete(key);
  lastSizes.set(key, { cols: size.cols, rows: size.rows });
  if (lastSizes.size > MAX_LAST_SIZES) {
    const oldest = lastSizes.keys().next().value;
    if (oldest !== undefined) lastSizes.delete(oldest);
  }
}

export function setTerminalSize(key: string, owner: symbol, size: TerminalSize): void {
  if (!(size.cols > 0 && size.rows > 0)) return;
  let owners = sizes.get(key);
  if (!owners) {
    owners = new Map();
    sizes.set(key, owners);
  }
  const prev = owners.get(owner);
  if (prev && prev.cols === size.cols && prev.rows === size.rows) return;
  owners.delete(owner);
  owners.set(owner, { cols: size.cols, rows: size.rows });
  rememberSize(key, size);
  notify(key);
}

/**
 * The size of the session's most recently closed window of this tab, or,
 * while windows are open, the last size one of them set. Undefined if no
 * window ever showed the session.
 */
export function getLastTerminalSize(key: string): TerminalSize | undefined {
  const size = lastSizes.get(key);
  return size ? { ...size } : undefined;
}

export function clearTerminalSize(key: string, owner: symbol): void {
  const owners = sizes.get(key);
  const removed = owners?.get(owner);
  if (!owners || !removed || !owners.delete(owner)) return;
  // The PTY keeps the closing window's size, so record it (and refresh its
  // LRU position: a window that never changed size may have aged out).
  rememberSize(key, removed);
  if (owners.size === 0) sizes.delete(key);
  notify(key);
}

export function subscribeTerminalSize(key: string, cb: Listener): () => void {
  let set = listeners.get(key);
  if (!set) {
    set = new Set();
    listeners.set(key, set);
  }
  set.add(cb);
  return () => {
    set.delete(cb);
    if (set.size === 0) listeners.delete(key);
  };
}

/** Test helper: drop all entries and listeners. */
export function resetTerminalSizes(): void {
  sizes.clear();
  listeners.clear();
  lastSizes.clear();
}
