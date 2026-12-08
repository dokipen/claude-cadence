// Registry of the cols/rows of every mounted interactive terminal, keyed by
// session. SessionOutputTooltip reads it to tell whether a session already has
// an open terminal window in this tab: such sessions get no hover preview, so
// the preview's fit-and-resize never fights a window over the PTY size (#852).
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
  return last;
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
  notify(key);
}

export function clearTerminalSize(key: string, owner: symbol): void {
  const owners = sizes.get(key);
  if (!owners || !owners.delete(owner)) return;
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
}
