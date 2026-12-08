import { useState, useRef, useEffect, useCallback } from "react";
import { createPortal } from "react-dom";
import { Terminal as XTerm } from "@xterm/xterm";
import "@xterm/xterm/css/xterm.css";
import type { ActiveSessionInfo } from "../types";
import styles from "../styles/session-output-tooltip.module.css";
import {
  getLastTerminalSize,
  getTerminalSize,
  subscribeTerminalSize,
  terminalSizeKey,
  type TerminalSize,
} from "../utils/terminalSizes";

interface SessionOutputTooltipProps {
  session: ActiveSessionInfo;
  children: React.ReactNode;
}

// Server -> client frame types on the terminal WebSocket.
const MSG_OUTPUT = "0";
// '3' + JSON {"columns":C,"rows":R}: the PTY's current size, sent on connect
// and whenever any client resizes the PTY (#834). Older servers never send it.
const MSG_PTY_SIZE = "3";
// Matches agentd's maxResizeDimension: the PTY can never be larger.
const MAX_DIMENSION = 500;

/**
 * Parse the JSON payload of a '3' size frame. Returns null for anything
 * malformed; clamps absurdly large values to MAX_DIMENSION.
 */
function parsePtySize(payload: string): TerminalSize | null {
  let parsed: unknown;
  try {
    parsed = JSON.parse(payload);
  } catch {
    return null;
  }
  if (typeof parsed !== "object" || parsed === null) return null;
  const { columns, rows } = parsed as { columns?: unknown; rows?: unknown };
  const valid = (n: unknown): n is number =>
    typeof n === "number" && Number.isInteger(n) && n >= 1;
  if (!valid(columns) || !valid(rows)) return null;
  return { cols: Math.min(columns, MAX_DIMENSION), rows: Math.min(rows, MAX_DIMENSION) };
}

function setStyle(el: HTMLElement, prop: "width" | "height" | "transform" | "transformOrigin", value: string): void {
  // Only write on change, so re-running scaleToFit from a ResizeObserver
  // callback never mutates the DOM it just measured (no observer loop).
  if (el.style[prop] !== value) el.style[prop] = value;
}

/**
 * Shrink the xterm to fit its container with a CSS transform, so the whole
 * cols x rows screen is visible without re-wrapping, clipping or offset.
 * Never scales up. Must run after xterm has rendered at its current size:
 * .xterm-screen gets its pixel size from the renderer, not from CSS.
 */
function scaleToFit(container: HTMLElement): void {
  const xtermEl = container.querySelector<HTMLElement>(".xterm");
  const screen = container.querySelector<HTMLElement>(".xterm-screen");
  if (!xtermEl || !screen) return;
  // offsetWidth/Height are layout sizes, unaffected by our own transform.
  const sw = screen.offsetWidth;
  const sh = screen.offsetHeight;
  const cw = container.clientWidth;
  const ch = container.clientHeight;
  // Not rendered yet (renderer hasn't measured the font): the screen
  // observer reschedules once it has a size.
  if (!(sw > 0 && sh > 0 && cw > 0 && ch > 0)) return;
  const scale = Math.min(cw / sw, ch / sh, 1);
  // Size .xterm (and with it the absolutely positioned viewport and its
  // background) to the rendered screen, so the scaled box covers exactly the
  // text instead of keeping the container's unscaled size.
  setStyle(xtermEl, "width", `${sw}px`);
  setStyle(xtermEl, "height", `${sh}px`);
  setStyle(xtermEl, "transformOrigin", "top left");
  setStyle(xtermEl, "transform", scale < 1 ? `scale(${scale})` : "");
}

function buildWsUrl(agentName: string, sessionId: string): string {
  const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
  return `${proto}//${window.location.host}/ws/terminal/${encodeURIComponent(agentName)}/${encodeURIComponent(sessionId)}`;
}

export function SessionOutputTooltip({ session, children }: SessionOutputTooltipProps) {
  const [hasPointer] = useState(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") {
      return true;
    }
    return window.matchMedia("(hover: hover) and (pointer: fine)").matches;
  });

  const [visible, setVisible] = useState(false);
  const [coords, setCoords] = useState({ top: 0, left: 0, width: 0, height: 0 });
  const wrapperRef = useRef<HTMLDivElement>(null);
  const containerRef = useRef<HTMLDivElement>(null);

  const updateCoords = useCallback(() => {
    if (wrapperRef.current) {
      const rect = wrapperRef.current.getBoundingClientRect();
      const margin = 8;
      // Compute max achievable width in each direction, then pick the roomier side
      const maxWidthRight = Math.min(600, window.innerWidth - rect.left - margin);
      const maxWidthLeft = Math.min(600, rect.right - margin);
      let left: number, width: number;
      if (maxWidthRight >= maxWidthLeft) {
        // Enough space to the right — center below icon, clamp to viewport
        width = maxWidthRight;
        const tooltipLeft = rect.left + rect.width / 2 - width / 2;
        left = Math.max(margin, Math.min(tooltipLeft, window.innerWidth - width - margin));
      } else {
        // Near the right edge (e.g. "close" lane) — anchor to bottom-left of icon
        width = maxWidthLeft;
        left = Math.max(margin, rect.right - width);
      }
      const centerY = rect.top + rect.height / 2;
      let top: number, height: number;

      if (centerY > window.innerHeight / 2) {
        // Lower half — position ABOVE
        const bottom = rect.top - 4;
        top = margin;
        height = bottom - top;
      } else {
        // Upper half — position BELOW
        top = rect.bottom + 4;
        height = window.innerHeight - top - margin;
      }

      setCoords({ top, left, width, height });
    }
  }, []);

  const handleMouseEnter = useCallback(() => {
    updateCoords();
    setVisible(true);
  }, [updateCoords]);

  const handleMouseLeave = useCallback(() => {
    setVisible(false);
  }, []);

  useEffect(() => {
    if (!visible) return;
    window.addEventListener("resize", updateCoords);
    return () => {
      window.removeEventListener("resize", updateCoords);
    };
  }, [visible, updateCoords]);

  // Mount xterm and connect WebSocket when tooltip becomes visible
  useEffect(() => {
    if (!visible || !session.agentName || !session.sessionId) return;

    const container = containerRef.current;
    if (!container) return;

    const term = new XTerm({
      disableStdin: true,
      cursorBlink: false,
      scrollback: 500,
      fontSize: 11,
      fontFamily: "monospace",
    });

    term.open(container);

    // The preview is read-only: it never sends CMD_RESIZE and never fits,
    // because the PTY is shared and resizing it would reflow every other
    // viewer (#834). It renders at the PTY's size and scales down to fit.
    //
    // Size sources, in priority order:
    //   1. A '3' size frame from the server: authoritative. Once one has
    //      arrived, registry updates are ignored for the rest of the hover.
    //   2. This tab's open-window registry (#821): a fast path before the
    //      first size frame (and the only source on older servers).
    //   3. The last size a window of this tab set for the session, after
    //      that window closed: closing a window leaves the PTY at its size.
    //      Matters when agentd predates #834 and sends no size frame (#850).
    //   4. None of these: xterm's default cols/rows. A session no window has
    //      ever resized has an 80x24 PTY, so this is its real size.
    const sizeKey = terminalSizeKey(session.agentName, session.sessionId);
    let haveServerSize = false;
    let rafId: number | null = null;
    const scheduleScale = () => {
      if (typeof requestAnimationFrame !== "function") return;
      if (rafId !== null) cancelAnimationFrame(rafId);
      // Measure after xterm has re-rendered at the new size.
      rafId = requestAnimationFrame(() => {
        rafId = null;
        scaleToFit(container);
      });
    };
    // Re-scale when the tooltip box changes (viewport resize) or when the
    // xterm screen gets its final size after a render. scaleToFit only sets
    // .xterm's size/transform, which changes neither observed box, so this
    // cannot loop.
    const observer = typeof ResizeObserver === "function" ? new ResizeObserver(scheduleScale) : null;
    if (observer) {
      observer.observe(container);
      // xterm keeps the same .xterm-screen element for the terminal's
      // lifetime, so observing it once here is enough.
      const screen = container.querySelector(".xterm-screen");
      if (screen) observer.observe(screen);
    }
    const applySize = (size: TerminalSize) => {
      if (term.cols !== size.cols || term.rows !== size.rows) {
        term.resize(size.cols, size.rows);
      }
      scheduleScale();
    };
    const initialSize = getTerminalSize(sizeKey) ?? getLastTerminalSize(sizeKey);
    if (initialSize) applySize(initialSize);
    else scheduleScale();
    const unsubscribe = subscribeTerminalSize(sizeKey, (size) => {
      if (size && !haveServerSize) applySize(size);
    });
    const handleSizeFrame = (payload: string) => {
      const size = parsePtySize(payload);
      if (!size) return;
      haveServerSize = true;
      applySize(size);
    };

    const url = buildWsUrl(session.agentName, session.sessionId);
    const ws = new WebSocket(url, ["tty"]);
    ws.binaryType = "arraybuffer";

    const decoder = new TextDecoder();
    ws.onmessage = (ev) => {
      if (ev.data instanceof ArrayBuffer) {
        const view = new Uint8Array(ev.data);
        if (view.length < 1) return;
        if (view[0] === 0x30) {
          term.write(view.subarray(1));
        } else if (view[0] === 0x33) {
          handleSizeFrame(decoder.decode(view.subarray(1)));
        }
      } else if (typeof ev.data === "string") {
        if (ev.data.length < 1) return;
        if (ev.data[0] === MSG_OUTPUT) {
          term.write(ev.data.slice(1));
        } else if (ev.data[0] === MSG_PTY_SIZE) {
          handleSizeFrame(ev.data.slice(1));
        }
      }
    };

    return () => {
      unsubscribe();
      observer?.disconnect();
      if (rafId !== null) cancelAnimationFrame(rafId);
      // Null handlers before close so stale callbacks don't fire if the socket
      // is still in CONNECTING state when the tooltip hides.
      ws.onopen = null;
      ws.onmessage = null;
      ws.onclose = null;
      ws.onerror = null;
      ws.close();
      term.dispose();
    };
  }, [visible, session.agentName, session.sessionId]);

  if (!hasPointer) {
    return <>{children}</>;
  }

  return (
    <div
      ref={wrapperRef}
      className={styles.wrapper}
      onMouseEnter={handleMouseEnter}
      onMouseLeave={handleMouseLeave}
    >
      {children}
      {visible && createPortal(
        <div
          className={styles.tooltip}
          data-testid="session-output-tooltip"
          style={{
            top: coords.top,
            left: coords.left,
            width: coords.width,
            height: coords.height,
          }}
        >
          <div
            ref={containerRef}
            className={styles.terminal}
            data-testid="session-output-content"
          />
        </div>,
        document.body
      )}
    </div>
  );
}
