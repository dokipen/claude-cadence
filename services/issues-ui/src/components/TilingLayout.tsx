import { useState, useCallback, useRef, useEffect } from "react";
import { createPortal } from "react-dom";
import { TerminalWindow } from "./TerminalWindow";
import type { Session } from "../types";
import styles from "../styles/agents.module.css";

export interface TiledWindow {
  key: string;
  session: Session;
  agentName: string;
  projectId?: string;
}

interface TilingLayoutProps {
  windows: TiledWindow[];
  projectId?: string;
  columns?: number;
  onMinimize: (key: string) => void;
  onTerminated: (key: string) => void;
  onReorder?: (dragKey: string, dropKey: string) => void;
  onReorderAll?: (keys: string[]) => void;
}

function storageKey(base: string, projectId?: string): string {
  return projectId ? `${base}:${projectId}` : base;
}

const MIN_RATIO = 0.15;
const MAX_RATIO = 0.85;

// Recursive binary split tree
interface SplitNode {
  type: "split";
  direction: "horizontal" | "vertical";
  ratio: number; // 0-1, size of first child
  first: LayoutNode;
  second: LayoutNode;
}

interface LeafNode {
  type: "leaf";
  windowKey: string;
}

type LayoutNode = SplitNode | LeafNode;

export const MIN_COLUMNS = 2;
export const MAX_COLUMNS = 6;

// Multi-column master-stack layout. The first (columns - 1) windows each get
// their own column; all remaining windows stack vertically in the last column.
// With columns = 2 this is the classic master-stack layout (master left, stack
// right). Empty columns are never rendered: when there are fewer windows than
// columns, only as many columns as windows are produced.
export function buildLayout(keys: string[], columns: number = MIN_COLUMNS): LayoutNode | null {
  if (keys.length === 0) return null;
  const cols = Math.max(MIN_COLUMNS, Math.min(MAX_COLUMNS, Math.floor(columns) || MIN_COLUMNS));
  return buildColumns(keys, cols);
}

function buildColumns(keys: string[], cols: number): LayoutNode {
  if (keys.length === 1) return { type: "leaf", windowKey: keys[0] };
  if (cols <= 1) return buildVerticalStack(keys);
  return {
    type: "split",
    direction: "horizontal",
    ratio: 1 / cols,
    first: { type: "leaf", windowKey: keys[0] },
    second: buildColumns(keys.slice(1), cols - 1),
  };
}

function buildVerticalStack(keys: string[]): LayoutNode {
  if (keys.length === 1) return { type: "leaf", windowKey: keys[0] };
  return {
    type: "split",
    direction: "vertical",
    ratio: 1 / keys.length,
    first: { type: "leaf", windowKey: keys[0] },
    second: buildVerticalStack(keys.slice(1)),
  };
}

function getNodeRatio(root: LayoutNode | null, path: string): number {
  if (!root || root.type === "leaf") return 0.5;
  const segments = path.split(".").slice(1); // drop "root"
  let node: LayoutNode = root;
  for (const seg of segments) {
    if (node.type === "leaf") return 0.5;
    node = seg === "0" ? node.first : node.second;
  }
  return node.type === "split" ? node.ratio : 0.5;
}

export function TilingLayout({ windows, projectId, columns = MIN_COLUMNS, onMinimize, onTerminated, onReorder, onReorderAll }: TilingLayoutProps) {
  // All hooks first
  const [maximizedKey, setMaximizedKey] = useState<string | null>(null);
  const currentProjectIdRef = useRef(projectId);
  const [ratios, setRatios] = useState<Map<string, number>>(() => {
    try {
      const stored = sessionStorage.getItem(storageKey("cadence_window_ratios", projectId));
      if (!stored) return new Map();
      const entries: [string, number][] = JSON.parse(stored);
      if (!Array.isArray(entries)) return new Map();
      return new Map(entries.map(([k, v]) => [k, Number.isFinite(v) ? Math.max(MIN_RATIO, Math.min(MAX_RATIO, v)) : MIN_RATIO] as [string, number]));
    } catch {
      return new Map();
    }
  });
  const [dragOverKey, setDragOverKey] = useState<string | null>(null);
  const draggingRef = useRef<{ path: string; direction: "horizontal" | "vertical"; startPos: number; startRatio: number; containerSize: number } | null>(null);
  const dragKeyRef = useRef<string | null>(null);
  const [keyboardGrabKey, setKeyboardGrabKey] = useState<string | null>(null);
  const originalIndexRef = useRef<number | null>(null);
  const originalWindowKeysRef = useRef<string[]>([]);
  const [announceText, setAnnounceText] = useState('');

  // Derived values (not hooks)
  const visibleWindows = maximizedKey !== null
    ? windows.filter((w) => w.key === maximizedKey)
    : windows;
  const windowMap = new Map(windows.map((w) => [w.key, w]));
  const keys = visibleWindows.map((w) => w.key);
  const layout = buildLayout(keys, columns);

  // Clear stale maximizedKey when its window is removed
  useEffect(() => {
    if (maximizedKey !== null && !windows.some((w) => w.key === maximizedKey)) {
      setMaximizedKey(null);
    }
  }, [windows, maximizedKey]);

  // ESC key exits maximized mode
  useEffect(() => {
    if (!maximizedKey) return;
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") setMaximizedKey(null);
    };
    document.addEventListener("keydown", handleKeyDown);
    return () => document.removeEventListener("keydown", handleKeyDown);
  }, [maximizedKey]);

  // Ratio keys are positional paths, so a path can survive a column-count
  // change while meaning something else (e.g. vertical -> horizontal split).
  // Reset ratios when the column count changes.
  const prevColumnsRef = useRef(columns);
  useEffect(() => {
    if (prevColumnsRef.current === columns) return;
    prevColumnsRef.current = columns;
    setRatios((prev) => (prev.size === 0 ? prev : new Map()));
  }, [columns]);

  // Prune stale ratio entries when layout changes
  const keysJson = JSON.stringify([keys, columns]);
  useEffect(() => {
    setRatios((prev) => {
      if (prev.size === 0) return prev;
      // Build the set of valid paths for the current layout
      const validPaths = new Set<string>();
      function collectPaths(node: LayoutNode | null, path: string) {
        if (!node || node.type === "leaf") return;
        validPaths.add(path);
        collectPaths(node.first, `${path}.0`);
        collectPaths(node.second, `${path}.1`);
      }
      collectPaths(layout, "root");
      const pruned = new Map<string, number>();
      for (const [path, ratio] of prev) {
        if (validPaths.has(path)) pruned.set(path, ratio);
      }
      return pruned.size === prev.size ? prev : pruned;
    });
  }, [keysJson]); // eslint-disable-line react-hooks/exhaustive-deps

  useEffect(() => {
    if (currentProjectIdRef.current === projectId) return;
    currentProjectIdRef.current = projectId;
    try {
      const stored = sessionStorage.getItem(storageKey("cadence_window_ratios", projectId));
      if (stored) {
        const entries: [string, number][] = JSON.parse(stored);
        if (Array.isArray(entries)) {
          setRatios(
            new Map(
              entries.map(
                ([k, v]) =>
                  [k, Number.isFinite(v) ? Math.max(MIN_RATIO, Math.min(MAX_RATIO, v)) : MIN_RATIO] as [
                    string,
                    number,
                  ]
              )
            )
          );
        }
      } else {
        setRatios(new Map());
      }
    } catch {
      setRatios(new Map());
    }
  }, [projectId]);

  useEffect(() => {
    try {
      sessionStorage.setItem(storageKey("cadence_window_ratios", currentProjectIdRef.current), JSON.stringify([...ratios]));
    } catch {
      // ignore storage errors
    }
  }, [ratios]);

  const handleMouseDown = useCallback((e: React.MouseEvent, path: string, direction: "horizontal" | "vertical") => {
    e.preventDefault();
    const container = (e.target as HTMLElement).parentElement;
    if (!container) return;
    const rect = container.getBoundingClientRect();
    const startPos = direction === "horizontal" ? e.clientX : e.clientY;
    const containerSize = direction === "horizontal" ? rect.width : rect.height;
    const currentRatio = ratios.get(path) ?? getNodeRatio(layout, path);

    draggingRef.current = { path, direction, startPos, startRatio: currentRatio, containerSize };

    const handleMouseMove = (ev: MouseEvent) => {
      if (!draggingRef.current) return;
      const { path, direction, startPos, startRatio, containerSize } = draggingRef.current;
      const currentPos = direction === "horizontal" ? ev.clientX : ev.clientY;
      const delta = (currentPos - startPos) / containerSize;
      const newRatio = Math.max(MIN_RATIO, Math.min(MAX_RATIO, startRatio + delta));
      setRatios((prev) => new Map(prev).set(path, newRatio));
    };

    const handleMouseUp = () => {
      draggingRef.current = null;
      document.removeEventListener("mousemove", handleMouseMove);
      document.removeEventListener("mouseup", handleMouseUp);
      document.body.style.cursor = "";
      document.body.style.userSelect = "";
    };

    document.addEventListener("mousemove", handleMouseMove);
    document.addEventListener("mouseup", handleMouseUp);
    document.body.style.cursor = direction === "horizontal" ? "col-resize" : "row-resize";
    document.body.style.userSelect = "none";
  }, [ratios, layout]);

  // Clear stale announcements after AT has had time to read them
  useEffect(() => {
    if (!announceText) return;
    const timer = setTimeout(() => setAnnounceText(''), 1500);
    return () => clearTimeout(timer);
  }, [announceText]);

  const handleKeyboardReorder = useCallback((key: string, e: React.KeyboardEvent) => {
    if (e.key === ' ' || e.key === 'Enter') {
      e.preventDefault();
      if (keyboardGrabKey === key) {
        // Confirm drop — clear grab state
        setKeyboardGrabKey(null);
        originalIndexRef.current = null;
        originalWindowKeysRef.current = [];
      } else {
        // Start grab — record original order for cancel/restore
        const idx = windows.findIndex((w) => w.key === key);
        setKeyboardGrabKey(key);
        originalIndexRef.current = idx;
        originalWindowKeysRef.current = windows.map((w) => w.key);
      }
    } else if (e.key === 'Escape' && keyboardGrabKey === key) {
      e.preventDefault();
      // Restore full original ordering via onReorderAll (handles multi-step moves)
      const currentIndex = windows.findIndex((w) => w.key === key);
      const origIdx = originalIndexRef.current;
      if (origIdx !== null && currentIndex !== origIdx && onReorderAll && originalWindowKeysRef.current.length > 0) {
        onReorderAll(originalWindowKeysRef.current);
      }
      setKeyboardGrabKey(null);
      originalIndexRef.current = null;
      originalWindowKeysRef.current = [];
    } else if ((e.key === 'ArrowLeft' || e.key === 'ArrowUp') && keyboardGrabKey === key) {
      e.preventDefault();
      const currentIndex = windows.findIndex((w) => w.key === key);
      if (currentIndex > 0 && onReorder) {
        onReorder(key, windows[currentIndex - 1].key);
        setAnnounceText(`Window moved to position ${currentIndex} of ${windows.length}`);
      }
    } else if ((e.key === 'ArrowRight' || e.key === 'ArrowDown') && keyboardGrabKey === key) {
      e.preventDefault();
      const currentIndex = windows.findIndex((w) => w.key === key);
      if (currentIndex < windows.length - 1 && onReorder) {
        onReorder(key, windows[currentIndex + 1].key);
        setAnnounceText(`Window moved to position ${currentIndex + 2} of ${windows.length}`);
      }
    }
  }, [keyboardGrabKey, windows, onReorder, onReorderAll]);

  if (!layout) {
    return (
      <div className={styles.tilingEmpty} data-testid="tiling-area">
        <p>Click a session in the sidebar to open a terminal.</p>
      </div>
    );
  }

  function renderNode(node: LayoutNode, path: string): React.ReactNode {
    if (node.type === "leaf") {
      const win = windowMap.get(node.windowKey);
      if (!win) return null;
      return (
        <TerminalWindow
          key={win.key}
          session={win.session}
          agentName={win.agentName}
          projectId={win.projectId}
          onMinimize={() => onMinimize(win.key)}
          onTerminated={() => onTerminated(win.key)}
          onDragStart={() => { dragKeyRef.current = win.key; }}
          onDragEnd={() => { dragKeyRef.current = null; setDragOverKey(null); }}
          onDragOver={(e) => { e.preventDefault(); if (dragKeyRef.current && dragKeyRef.current !== win.key) setDragOverKey(win.key); }}
          onDragLeave={(e) => { if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDragOverKey(null); }}
          onDrop={(e) => { e.preventDefault(); if (dragKeyRef.current && dragKeyRef.current !== win.key && onReorder) { onReorder(dragKeyRef.current, win.key); } dragKeyRef.current = null; setDragOverKey(null); }}
          isDragOver={dragOverKey === win.key}
          isKeyboardGrabbed={keyboardGrabKey === win.key}
          onHeaderKeyDown={(e) => handleKeyboardReorder(win.key, e)}
          windowIndex={windows.findIndex((w) => w.key === win.key)}
          windowCount={windows.length}
          isMaximized={maximizedKey === win.key}
          onMaximize={() => setMaximizedKey((prev) => (prev === win.key ? null : win.key))}
        />
      );
    }

    const ratio = ratios.get(path) ?? node.ratio;
    const isHorizontal = node.direction === "horizontal";

    return (
      <div
        className={isHorizontal ? styles.tileSplitH : styles.tileSplitV}
        data-testid="tile-split"
      >
        <div style={{ flex: `${ratio} 1 0%`, minWidth: 0, minHeight: 0, display: "flex" }}>
          {renderNode(node.first, `${path}.0`)}
        </div>
        <div
          className={isHorizontal ? styles.tileDividerH : styles.tileDividerV}
          data-testid="tile-divider"
          onMouseDown={(e) => handleMouseDown(e, path, node.direction)}
        />
        <div style={{ flex: `${1 - ratio} 1 0%`, minWidth: 0, minHeight: 0, display: "flex" }}>
          {renderNode(node.second, `${path}.1`)}
        </div>
      </div>
    );
  }

  return (
    <div className={styles.tilingArea} data-testid="tiling-area">
      {createPortal(
        <div aria-live="assertive" aria-atomic="true" style={{position: 'absolute', width: '1px', height: '1px', overflow: 'hidden', clipPath: 'inset(50%)', whiteSpace: 'nowrap', top: 0, left: 0}}>
          {announceText}
        </div>,
        document.body
      )}
      {/* Single-window leaf needs an explicit flex wrapper to fill tilingArea.
          Split nodes handle this themselves by wrapping each child in a flex div. */}
      {layout.type === "leaf" ? (
        <div style={{ flex: 1, minWidth: 0, minHeight: 0, display: "flex" }}>
          {renderNode(layout, "root")}
        </div>
      ) : (
        renderNode(layout, "root")
      )}
    </div>
  );
}
