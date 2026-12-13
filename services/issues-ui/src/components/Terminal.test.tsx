// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, cleanup, fireEvent, act } from "@testing-library/react";

// Mock @xterm/xterm — canvas APIs are not available in jsdom
// Use vi.hoisted so the array is available inside the hoisted vi.mock factory
const xtermInstances = vi.hoisted(() => [] as Array<{ focus: ReturnType<typeof vi.fn>; options: Record<string, unknown>; attachCustomKeyEventHandler: ReturnType<typeof vi.fn>; getSelection: ReturnType<typeof vi.fn> }>);
const fitAddonInstances = vi.hoisted(() => [] as Array<{ fit: ReturnType<typeof vi.fn> }>);

vi.mock("@xterm/xterm", () => ({
  Terminal: class MockXTerm {
    loadAddon = vi.fn();
    open = vi.fn();
    dispose = vi.fn();
    onData = vi.fn();
    onResize = vi.fn();
    onScroll = vi.fn();
    write = vi.fn();
    focus = vi.fn();
    scrollLines = vi.fn();
    scrollToLine = vi.fn();
    attachCustomKeyEventHandler = vi.fn();
    getSelection = vi.fn(() => "");
    cols = 80;
    rows = 24;
    modes: { mouseTrackingMode: string } = { mouseTrackingMode: "none" };
    // Captures parser hooks so tests can feed mode sequences (sgrMouse.ts).
    csiHandlers: Array<{ id: { prefix?: string; final: string }; cb: (params: (number | number[])[]) => boolean }> = [];
    parser = {
      registerCsiHandler: vi.fn((id: { prefix?: string; final: string }, cb: (params: (number | number[])[]) => boolean) => {
        this.csiHandlers.push({ id, cb });
        return { dispose: vi.fn() };
      }),
      registerEscHandler: vi.fn(() => ({ dispose: vi.fn() })),
    };
    options: Record<string, unknown> = {};
    buffer: { active: { viewportY: number; length: number } } = { active: { viewportY: 0, length: 24 } };
    constructor(opts?: Record<string, unknown>) {
      this.options = opts ?? {};
      xtermInstances.push(this as unknown as { focus: ReturnType<typeof vi.fn>; options: Record<string, unknown>; attachCustomKeyEventHandler: ReturnType<typeof vi.fn>; getSelection: ReturnType<typeof vi.fn> });
    }
  },
}));

// Mock @xterm/addon-fit
vi.mock("@xterm/addon-fit", () => ({
  FitAddon: class MockFitAddon {
    fit = vi.fn();
    constructor() {
      fitAddonInstances.push(this as unknown as { fit: ReturnType<typeof vi.fn> });
    }
  },
}));

// Mock CSS modules
vi.mock("../styles/agents.module.css", () => ({ default: {} }));

// Mock xterm CSS import
vi.mock("@xterm/xterm/css/xterm.css", () => ({}));

// The OSC 52 wiring is tested against a real xterm parser in
// utils/osc52Clipboard.test.ts; here we only check Terminal loads it.
const loadOsc52Clipboard = vi.hoisted(() => vi.fn());
vi.mock("../utils/osc52Clipboard", () => ({ loadOsc52Clipboard }));

import { Terminal } from "./Terminal";
import { getTerminalSize, terminalSizeKey } from "../utils/terminalSizes";

// ---------------------------------------------------------------------------
// MockWebSocket helper
// ---------------------------------------------------------------------------

class MockWebSocket {
  static OPEN = 1;
  static instances: MockWebSocket[] = [];

  readyState = 0; // CONNECTING
  binaryType: string = "blob";
  onopen: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;

  protocol: string = "tty";
  send = vi.fn();
  close = vi.fn();

  constructor(public url: string, public protocols?: string | string[]) {
    MockWebSocket.instances.push(this);
  }

  simulateOpen() {
    this.readyState = MockWebSocket.OPEN;
    this.onopen?.(new Event("open"));
  }

  simulateClose() {
    this.readyState = 3; // CLOSED
    this.onclose?.(new CloseEvent("close"));
  }

}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

describe("Terminal", () => {
  beforeEach(() => {
    MockWebSocket.instances = [];
    xtermInstances.length = 0;
    fitAddonInstances.length = 0;
    vi.stubGlobal("WebSocket", MockWebSocket);
    vi.stubGlobal("ResizeObserver", class {
      observe = vi.fn();
      unobserve = vi.fn();
      disconnect = vi.fn();
    });
    // Default: dark mode — matches the previous hardcoded dark theme behavior
    vi.stubGlobal("matchMedia", (query: string) => ({
      matches: query === "(prefers-color-scheme: dark)",
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    }));
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    cleanup();
  });

  // 1. Connecting overlay shows spinner and "Starting session…" text on initial render
  it("shows connecting overlay with 'Starting session…' on initial render", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    expect(screen.getByTestId("terminal-connecting")).toBeDefined();
    expect(screen.getByText("Starting session…")).toBeDefined();
    expect(screen.queryByTestId("terminal-error")).toBeNull();
    expect(screen.queryByTestId("terminal-disconnected")).toBeNull();
  });

  // 2. Auto-retry on connection failure — connecting overlay stays visible during retry window
  it("keeps connecting overlay visible when connection fails and retry is scheduled", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    act(() => {
      MockWebSocket.instances[0].simulateClose();
    });

    // retryCount was 0 → a retry is scheduled, state stays "connecting"
    expect(screen.getByTestId("terminal-connecting")).toBeDefined();
    expect(screen.queryByTestId("terminal-error")).toBeNull();
    expect(screen.queryByTestId("terminal-disconnected")).toBeNull();
  });

  it("creates a new WebSocket after the first retry delay fires", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    act(() => {
      MockWebSocket.instances[0].simulateClose();
    });
    expect(MockWebSocket.instances).toHaveLength(1);

    // Advance past the first retry delay (2000 ms)
    act(() => {
      vi.advanceTimersByTime(2000);
    });

    expect(MockWebSocket.instances).toHaveLength(2);
    expect(screen.getByTestId("terminal-connecting")).toBeDefined();
  });

  // 3. Error state after all retries exhausted (RETRY_DELAYS_MS = [2000, 4000, 8000, 16000])
  it("shows error overlay after all 4 retries are exhausted", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    // Attempt 0 fails → schedules retry after 2000 ms
    act(() => { MockWebSocket.instances[0].simulateClose(); });
    act(() => { vi.advanceTimersByTime(2000); });

    // Attempt 1 fails → schedules retry after 4000 ms
    act(() => { MockWebSocket.instances[1].simulateClose(); });
    act(() => { vi.advanceTimersByTime(4000); });

    // Attempt 2 fails → schedules retry after 8000 ms
    act(() => { MockWebSocket.instances[2].simulateClose(); });
    act(() => { vi.advanceTimersByTime(8000); });

    // Attempt 3 fails → schedules retry after 16000 ms
    act(() => { MockWebSocket.instances[3].simulateClose(); });
    act(() => { vi.advanceTimersByTime(16000); });

    // Attempt 4 fails → retries exhausted, show error
    act(() => { MockWebSocket.instances[4].simulateClose(); });

    expect(screen.getByTestId("terminal-error")).toBeDefined();
    expect(screen.getByText("Failed to connect.")).toBeDefined();
    expect(screen.getByText("Retry")).toBeDefined();
    expect(screen.queryByTestId("terminal-connecting")).toBeNull();
  });

  // 4. Manual Retry resets the retry counter so auto-retries start fresh
  it("resets retry counter when the Retry button is clicked", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    // Exhaust all retries
    act(() => { MockWebSocket.instances[0].simulateClose(); });
    act(() => { vi.advanceTimersByTime(2000); });
    act(() => { MockWebSocket.instances[1].simulateClose(); });
    act(() => { vi.advanceTimersByTime(4000); });
    act(() => { MockWebSocket.instances[2].simulateClose(); });
    act(() => { vi.advanceTimersByTime(8000); });
    act(() => { MockWebSocket.instances[3].simulateClose(); });
    act(() => { vi.advanceTimersByTime(16000); });
    act(() => { MockWebSocket.instances[4].simulateClose(); });

    expect(screen.getByTestId("terminal-error")).toBeDefined();

    // Click Retry — should reset counter and return to "connecting"
    act(() => {
      fireEvent.click(screen.getByText("Retry"));
    });

    expect(screen.getByTestId("terminal-connecting")).toBeDefined();
    expect(screen.queryByTestId("terminal-error")).toBeNull();

    // Fail the fresh connection — auto-retry should begin again, not immediately hit error
    const latestWs = MockWebSocket.instances[MockWebSocket.instances.length - 1];
    act(() => { latestWs.simulateClose(); });

    // First auto-retry is scheduled; still "connecting", not "error"
    expect(screen.getByTestId("terminal-connecting")).toBeDefined();
    expect(screen.queryByTestId("terminal-error")).toBeNull();
  });

  // 5. After open→close the component enters "reconnecting" state (auto-retry), NOT "disconnected"
  it("shows reconnecting overlay with 'Reconnecting…' after open then close", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    const ws = MockWebSocket.instances[0];

    act(() => { ws.simulateOpen(); });
    // After a successful open the connecting overlay should disappear
    expect(screen.queryByTestId("terminal-connecting")).toBeNull();

    act(() => { ws.simulateClose(); });

    expect(screen.getByTestId("terminal-reconnecting")).toBeDefined();
    expect(screen.getByText("Reconnecting…")).toBeDefined();
    expect(screen.queryByTestId("terminal-disconnected")).toBeNull();
    expect(screen.queryByTestId("terminal-error")).toBeNull();
    expect(screen.queryByTestId("terminal-connecting")).toBeNull();
  });

  // 6. Clicking the terminal container focuses the xterm instance (issue #199)
  it("focuses the xterm instance when the terminal container is clicked", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    const ws = MockWebSocket.instances[0];
    act(() => { ws.simulateOpen(); });

    const container = screen.getByTestId("terminal-container");
    fireEvent.click(container);

    expect(xtermInstances).toHaveLength(1);
    expect(xtermInstances[0].focus).toHaveBeenCalledTimes(1);
  });

  // 7. xterm.js Terminal must be constructed with scroll-related options (issue #248)
  it("constructs xterm.js Terminal with scrollback >= 5000 and scrollSensitivity >= 1", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    const ws = MockWebSocket.instances[0];
    act(() => { ws.simulateOpen(); });

    expect(xtermInstances).toHaveLength(1);
    const opts = xtermInstances[0].options;
    expect(typeof opts.scrollback).toBe("number");
    expect(opts.scrollback as number).toBeGreaterThanOrEqual(5000);
    expect(typeof opts.scrollSensitivity).toBe("number");
    expect(opts.scrollSensitivity as number).toBeGreaterThanOrEqual(1);
  });

  // 7b. xterm.js Terminal must be constructed with rightClickSelectsWord and macOptionIsMeta (issue #306)
  it("constructs xterm.js Terminal with rightClickSelectsWord: true and macOptionIsMeta: true", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    expect(xtermInstances).toHaveLength(1);
    const opts = xtermInstances[0].options;
    expect(opts.rightClickSelectsWord).toBe(true);
    expect(opts.macOptionIsMeta).toBe(true);
  });

  // 7c. Option+drag must force a browser-side selection on macOS while the
  // session captures the mouse, so Cmd+C works as a copy fallback (issue #804)
  it("constructs xterm.js Terminal with macOptionClickForcesSelection: true", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    expect(xtermInstances[0].options.macOptionClickForcesSelection).toBe(true);
  });

  // 7d. OSC 52 copies from the session reach the viewer's clipboard (issue #804)
  it("loads OSC 52 clipboard support on each terminal it creates, including after reconnect", () => {
    loadOsc52Clipboard.mockClear();
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);
    expect(loadOsc52Clipboard).toHaveBeenCalledTimes(1);
    expect(loadOsc52Clipboard).toHaveBeenLastCalledWith(xtermInstances[0], screen.getByTestId("terminal-container"));

    act(() => {
      MockWebSocket.instances[0].simulateOpen();
      MockWebSocket.instances[0].simulateClose();
    });
    act(() => {
      vi.advanceTimersByTime(2000);
    });
    expect(xtermInstances).toHaveLength(2);
    expect(loadOsc52Clipboard).toHaveBeenLastCalledWith(xtermInstances[1], screen.getByTestId("terminal-container"));
  });

  // 10. Mismatched subprotocol triggers error overlay without retrying
  it("shows error overlay when server does not confirm tty subprotocol", async () => {
    render(<Terminal agentName="test-agent" sessionId="test-session" />);
    const ws = MockWebSocket.instances[0];
    ws.protocol = "";
    await act(async () => {
      ws.simulateOpen();
      // simulateOpen() calls onopen which calls ws.close(); trigger onclose to
      // exercise the permanent-error path (retry budget should be exhausted).
      ws.simulateClose();
    });
    expect(screen.getByTestId("terminal-error")).toBeDefined();
    expect(ws.close).toHaveBeenCalled();
    // No retry: a second WebSocket should not have been constructed.
    expect(MockWebSocket.instances).toHaveLength(1);
    expect(screen.queryByTestId("terminal-connecting")).toBeNull();
  });

  // ---------------------------------------------------------------------------
  // Resize behavior: a window resize should only call fit(), not reconnect
  // ---------------------------------------------------------------------------
  describe("resize behavior", () => {
    it("calls fit() on resize without creating a new WebSocket or XTerm instance", () => {
      // Capture the ResizeObserver callback when the component registers it
      let capturedResizeCallback: (() => void) | null = null;
      vi.stubGlobal("ResizeObserver", class {
        constructor(callback: () => void) {
          capturedResizeCallback = callback;
        }
        observe = vi.fn();
        unobserve = vi.fn();
        disconnect = vi.fn();
      });

      render(<Terminal agentName="test-agent" sessionId="test-session" />);

      // Simulate a successful WebSocket open so we are in "connected" state
      act(() => {
        MockWebSocket.instances[0].simulateOpen();
      });

      // Sanity: exactly 1 WebSocket and 1 XTerm created so far
      expect(MockWebSocket.instances).toHaveLength(1);
      expect(xtermInstances).toHaveLength(1);

      // The ResizeObserver callback must have been captured
      expect(capturedResizeCallback).not.toBeNull();

      // Fire the resize callback (simulates a browser window resize)
      act(() => {
        capturedResizeCallback!();
        vi.runAllTimers();
      });

      // Bug: if a reconnect happened, a 2nd WebSocket and 2nd XTerm would exist.
      // The correct behavior is that ONLY fit() is called — no new connections.
      expect(MockWebSocket.instances).toHaveLength(1);
      expect(xtermInstances).toHaveLength(1);

      // fit() should have been called (resize was handled)
      expect(fitAddonInstances).toHaveLength(1);
      expect(fitAddonInstances[0].fit).toHaveBeenCalled();
    });
  });

  // 8. On WebSocket open, a correctly-prefixed CMD_RESIZE frame is sent so the PTY gets initial dimensions (#317)
  it("sends a CMD_RESIZE frame ('1' prefix) with terminal dimensions immediately on connection open", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    const ws = MockWebSocket.instances[0];
    act(() => { ws.simulateOpen(); });

    // The first send() call must be a resize frame (prefix "1") with cols/rows from xterm
    expect(ws.send).toHaveBeenCalled();
    const firstCall = ws.send.mock.calls[0][0] as string;
    expect(firstCall[0]).toBe("1");
    const payload = JSON.parse(firstCall.slice(1)) as { columns: number; rows: number };
    expect(typeof payload.columns).toBe("number");
    expect(typeof payload.rows).toBe("number");
    expect(payload.columns).toBeGreaterThan(0);
    expect(payload.rows).toBeGreaterThan(0);
  });

  it("publishes its cols/rows to the terminal size registry for hover previews (#821)", () => {
    const { unmount } = render(<Terminal agentName="agent-1" sessionId="sess-1" />);
    const key = terminalSizeKey("agent-1", "sess-1");
    expect(getTerminalSize(key)).toEqual({ cols: 80, rows: 24 });

    // Later resizes (fit on window drag) update the registry.
    const term = xtermInstances[0] as unknown as { onResize: ReturnType<typeof vi.fn> };
    const onResizeCb = term.onResize.mock.calls[0][0] as (d: { cols: number; rows: number }) => void;
    act(() => { onResizeCb({ cols: 120, rows: 30 }); });
    expect(getTerminalSize(key)).toEqual({ cols: 120, rows: 30 });

    // Closing or minimizing the window unmounts it and clears the entry.
    unmount();
    expect(getTerminalSize(key)).toBeUndefined();
  });

  it("re-publishes its size after an auto-reconnect (#821)", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);
    const key = terminalSizeKey("agent-1", "sess-1");
    act(() => { MockWebSocket.instances[0].simulateOpen(); });
    act(() => { MockWebSocket.instances[0].simulateClose(); });
    act(() => { vi.advanceTimersByTime(2000); });
    expect(xtermInstances).toHaveLength(2);
    expect(getTerminalSize(key)).toEqual({ cols: 80, rows: 24 });
  });

  it("moves its registry entry when the session changes (#821)", () => {
    const { rerender } = render(<Terminal agentName="agent-1" sessionId="sess-1" />);
    rerender(<Terminal agentName="agent-1" sessionId="sess-2" />);
    expect(getTerminalSize(terminalSizeKey("agent-1", "sess-1"))).toBeUndefined();
    expect(getTerminalSize(terminalSizeKey("agent-1", "sess-2"))).toEqual({ cols: 80, rows: 24 });
  });

  // 9. Right-click on terminal container must NOT suppress the browser native context menu.
  it("does not suppress the browser native context menu (contextmenu event default NOT prevented)", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    const container = screen.getByTestId("terminal-container");

    // A second listener on the same element reads e.defaultPrevented after
    // any component handler fires — per the DOM spec, defaultPrevented is
    // visible to all listeners within the same dispatch, so this is reliable.
    let defaultPrevented = false;
    container.addEventListener("contextmenu", (e) => {
      defaultPrevented = e.defaultPrevented;
    });

    fireEvent.contextMenu(container);

    expect(defaultPrevented).toBe(false);
  });

  // ---------------------------------------------------------------------------
  // Auto-reconnect after a dropped connection
  // ---------------------------------------------------------------------------
  describe("auto-reconnect after drop", () => {
    // a. After open→close, shows "reconnecting" overlay
    it("shows terminal-reconnecting overlay with 'Reconnecting…' text after open then close", () => {
      render(<Terminal agentName="agent-1" sessionId="sess-1" />);

      act(() => { MockWebSocket.instances[0].simulateOpen(); });
      expect(screen.queryByTestId("terminal-connecting")).toBeNull();

      act(() => { MockWebSocket.instances[0].simulateClose(); });

      expect(screen.getByTestId("terminal-reconnecting")).toBeDefined();
      expect(screen.getByText("Reconnecting…")).toBeDefined();
      expect(screen.queryByTestId("terminal-disconnected")).toBeNull();
      expect(screen.queryByTestId("terminal-error")).toBeNull();
    });

    // b. Auto-retry creates a new WebSocket after first backoff delay (2000 ms)
    it("creates a new WebSocket after the first reconnect backoff delay", () => {
      render(<Terminal agentName="agent-1" sessionId="sess-1" />);

      act(() => { MockWebSocket.instances[0].simulateOpen(); });
      act(() => { MockWebSocket.instances[0].simulateClose(); });

      // Only 1 WS so far — the timer is pending
      expect(MockWebSocket.instances).toHaveLength(1);

      // Advance past the first reconnect delay (2000 ms)
      act(() => { vi.advanceTimersByTime(2000); });

      expect(MockWebSocket.instances).toHaveLength(2);
    });

    // c. After all 4 reconnect retries exhausted, shows "disconnected"
    it("shows terminal-disconnected with 'Connection lost.' after all 4 reconnect retries are exhausted", () => {
      render(<Terminal agentName="agent-1" sessionId="sess-1" />);

      // Initial connection succeeds
      act(() => { MockWebSocket.instances[0].simulateOpen(); });

      // Drop 1 → schedule reconnect after 2000 ms
      act(() => { MockWebSocket.instances[0].simulateClose(); });
      act(() => { vi.advanceTimersByTime(2000); });

      // Reconnect attempt 1 fails → schedule after 4000 ms
      act(() => { MockWebSocket.instances[1].simulateClose(); });
      act(() => { vi.advanceTimersByTime(4000); });

      // Reconnect attempt 2 fails → schedule after 8000 ms
      act(() => { MockWebSocket.instances[2].simulateClose(); });
      act(() => { vi.advanceTimersByTime(8000); });

      // Reconnect attempt 3 fails → schedule after 16000 ms
      act(() => { MockWebSocket.instances[3].simulateClose(); });
      act(() => { vi.advanceTimersByTime(16000); });

      // Reconnect attempt 4 fails → retries exhausted → disconnected
      act(() => { MockWebSocket.instances[4].simulateClose(); });

      expect(screen.getByTestId("terminal-disconnected")).toBeDefined();
      expect(screen.getByText("Connection lost.")).toBeDefined();
      expect(screen.getByText("Reconnect")).toBeDefined();
      expect(screen.queryByTestId("terminal-reconnecting")).toBeNull();
      expect(screen.queryByTestId("terminal-error")).toBeNull();
    });

    // d. "Connect now" button during reconnect resets and reconnects
    it("'Connect now' button resets to connecting state and starts a fresh connection", () => {
      render(<Terminal agentName="agent-1" sessionId="sess-1" />);

      // Establish then drop to enter reconnecting state
      act(() => { MockWebSocket.instances[0].simulateOpen(); });
      act(() => { MockWebSocket.instances[0].simulateClose(); });

      expect(screen.getByTestId("terminal-reconnecting")).toBeDefined();
      expect(MockWebSocket.instances).toHaveLength(1);

      // Click "Connect now" — triggers an immediate manual connect
      act(() => {
        fireEvent.click(screen.getByText("Connect now"));
      });

      // Should be back in "connecting" (not "reconnecting") with a new WS
      expect(screen.getByTestId("terminal-connecting")).toBeDefined();
      expect(screen.queryByTestId("terminal-reconnecting")).toBeNull();
      expect(MockWebSocket.instances).toHaveLength(2);

      // If the new WS also closes without connecting, retry counter was reset
      // so there are still retries remaining — stays "connecting", not "disconnected"
      act(() => { MockWebSocket.instances[1].simulateClose(); });

      expect(screen.getByTestId("terminal-connecting")).toBeDefined();
      expect(screen.queryByTestId("terminal-disconnected")).toBeNull();
      expect(screen.queryByTestId("terminal-error")).toBeNull();
    });

    // e. Unmount during pending reconnect cancels the timer
    it("cancels the pending reconnect timer on unmount so no new WebSocket is created", () => {
      const { unmount } = render(<Terminal agentName="agent-1" sessionId="sess-1" />);

      // Establish then drop — reconnect timer is now pending
      act(() => { MockWebSocket.instances[0].simulateOpen(); });
      act(() => { MockWebSocket.instances[0].simulateClose(); });

      expect(MockWebSocket.instances).toHaveLength(1);

      // Unmount before the timer fires
      act(() => { unmount(); });

      // Advance past the reconnect delay — the cleared timer must NOT fire
      act(() => { vi.advanceTimersByTime(2000); });

      expect(MockWebSocket.instances).toHaveLength(1);
    });
  });

  // ---------------------------------------------------------------------------
  // DA1 Device Attributes query filtering (issue #520)
  // ---------------------------------------------------------------------------
  describe("DA1 Device Attributes query filtering", () => {
    function getOnDataCallback() {
      // term.onData is called once during ws.onopen; extract the registered callback
      const term = xtermInstances[0] as unknown as { onData: ReturnType<typeof vi.fn> };
      return term.onData.mock.calls[0][0] as (data: string) => void;
    }

    it("does not forward ESC[c (DA1 query) to the WebSocket", () => {
      render(<Terminal agentName="agent-1" sessionId="sess-1" />);
      const ws = MockWebSocket.instances[0];
      act(() => { ws.simulateOpen(); });

      ws.send.mockClear();
      const onData = getOnDataCallback();
      act(() => { onData("\x1b[c"); });

      expect(ws.send).not.toHaveBeenCalled();
    });

    it("does not forward ESC[0c (DA1 query variant) to the WebSocket", () => {
      render(<Terminal agentName="agent-1" sessionId="sess-1" />);
      const ws = MockWebSocket.instances[0];
      act(() => { ws.simulateOpen(); });

      ws.send.mockClear();
      const onData = getOnDataCallback();
      act(() => { onData("\x1b[0c"); });

      expect(ws.send).not.toHaveBeenCalled();
    });

    it("still forwards normal keystrokes after DA1 filtering is in place", () => {
      render(<Terminal agentName="agent-1" sessionId="sess-1" />);
      const ws = MockWebSocket.instances[0];
      act(() => { ws.simulateOpen(); });

      ws.send.mockClear();
      const onData = getOnDataCallback();
      act(() => { onData("a"); });

      expect(ws.send).toHaveBeenCalledWith("0a");
    });
  });

  // ---------------------------------------------------------------------------
  // DA2 Device Attributes query filtering (issue #567)
  // ---------------------------------------------------------------------------
  describe("DA2 Device Attributes query filtering", () => {
    function getOnDataCallback() {
      const term = xtermInstances[0] as unknown as { onData: ReturnType<typeof vi.fn> };
      return term.onData.mock.calls[0][0] as (data: string) => void;
    }

    it("does not forward ESC[2c (DA2 observed on click) to the WebSocket", () => {
      render(<Terminal agentName="agent-1" sessionId="sess-1" />);
      const ws = MockWebSocket.instances[0];
      act(() => { ws.simulateOpen(); });

      ws.send.mockClear();
      const onData = getOnDataCallback();
      act(() => { onData("\x1b[2c"); });

      expect(ws.send).not.toHaveBeenCalled();
    });

    it("does not forward ESC[>c (DA2 query) to the WebSocket", () => {
      render(<Terminal agentName="agent-1" sessionId="sess-1" />);
      const ws = MockWebSocket.instances[0];
      act(() => { ws.simulateOpen(); });

      ws.send.mockClear();
      const onData = getOnDataCallback();
      act(() => { onData("\x1b[>c"); });

      expect(ws.send).not.toHaveBeenCalled();
    });

    it("does not forward ESC[>0c (DA2 query variant) to the WebSocket", () => {
      render(<Terminal agentName="agent-1" sessionId="sess-1" />);
      const ws = MockWebSocket.instances[0];
      act(() => { ws.simulateOpen(); });

      ws.send.mockClear();
      const onData = getOnDataCallback();
      act(() => { onData("\x1b[>0c"); });

      expect(ws.send).not.toHaveBeenCalled();
    });

    it("still forwards normal keystrokes after DA2 filtering is in place", () => {
      render(<Terminal agentName="agent-1" sessionId="sess-1" />);
      const ws = MockWebSocket.instances[0];
      act(() => { ws.simulateOpen(); });

      ws.send.mockClear();
      const onData = getOnDataCallback();
      act(() => { onData("a"); });

      expect(ws.send).toHaveBeenCalledWith("0a");
    });
  });

  // ---------------------------------------------------------------------------
  // Mobile scroll: touch swipe and auto-scroll position preservation (issue #561)
  // ---------------------------------------------------------------------------
  describe("mobile scroll", () => {
    type MockTermExtended = {
      onScroll: ReturnType<typeof vi.fn>;
      scrollLines: ReturnType<typeof vi.fn>;
      scrollToLine: ReturnType<typeof vi.fn>;
      write: ReturnType<typeof vi.fn>;
      buffer: { active: { viewportY: number; length: number } };
    };

    function renderConnected() {
      render(<Terminal agentName="agent-1" sessionId="sess-1" />);
      act(() => { MockWebSocket.instances[0].simulateOpen(); });
    }

    it("calls scrollLines with a positive value when the user swipes upward", () => {
      renderConnected();
      const container = screen.getByTestId("terminal-container");
      const term = xtermInstances[0] as unknown as MockTermExtended;

      act(() => {
        const touchStart = new Event("touchstart", { bubbles: true });
        Object.defineProperty(touchStart, "touches", { value: [{ clientY: 300, clientX: 0 }] });
        container.dispatchEvent(touchStart);

        const touchMove = new Event("touchmove", { bubbles: true, cancelable: true });
        Object.defineProperty(touchMove, "touches", { value: [{ clientY: 200, clientX: 0 }] });
        container.dispatchEvent(touchMove);
      });

      // Swiping up (finger moves from y=300 to y=200) should scroll toward newer content (positive lines)
      expect(term.scrollLines).toHaveBeenCalledWith(expect.any(Number));
      const [lines] = term.scrollLines.mock.calls[0] as [number];
      expect(lines).toBeGreaterThan(0);
    });

    it("calls scrollLines with a negative value when the user swipes downward", () => {
      renderConnected();
      const container = screen.getByTestId("terminal-container");
      const term = xtermInstances[0] as unknown as MockTermExtended;

      act(() => {
        const touchStart = new Event("touchstart", { bubbles: true });
        Object.defineProperty(touchStart, "touches", { value: [{ clientY: 100, clientX: 0 }] });
        container.dispatchEvent(touchStart);

        const touchMove = new Event("touchmove", { bubbles: true, cancelable: true });
        Object.defineProperty(touchMove, "touches", { value: [{ clientY: 250, clientX: 0 }] });
        container.dispatchEvent(touchMove);
      });

      // Swiping down (finger moves from y=100 to y=250) should scroll toward older content (negative lines)
      expect(term.scrollLines).toHaveBeenCalledWith(expect.any(Number));
      const [lines] = term.scrollLines.mock.calls[0] as [number];
      expect(lines).toBeLessThan(0);
    });

    // Touch swipe → mouse-wheel input when the app tracks the mouse (ticket 860)
    type WheelTerm = MockTermExtended & {
      modes: { mouseTrackingMode: string };
      csiHandlers: Array<{ id: { prefix?: string; final: string }; cb: (params: (number | number[])[]) => boolean }>;
    };

    function setPrivateModes(term: WheelTerm, final: "h" | "l", params: number[]) {
      for (const h of term.csiHandlers) {
        if (h.id.prefix === "?" && h.id.final === final) h.cb(params);
      }
    }

    // 800x480 px screen for 80x24 cells → 10px wide, 20px tall cells, at (0,0).
    function stubScreenRect(container: HTMLElement) {
      container.getBoundingClientRect = () =>
        ({ left: 0, top: 0, width: 800, height: 480, right: 800, bottom: 480, x: 0, y: 0, toJSON: () => ({}) }) as DOMRect;
    }

    function swipe(container: HTMLElement, x: number, ys: number[]) {
      act(() => {
        const touchStart = new Event("touchstart", { bubbles: true });
        Object.defineProperty(touchStart, "touches", { value: [{ clientY: ys[0], clientX: x }] });
        container.dispatchEvent(touchStart);
        for (const y of ys.slice(1)) {
          const touchMove = new Event("touchmove", { bubbles: true, cancelable: true });
          Object.defineProperty(touchMove, "touches", { value: [{ clientY: y, clientX: x }] });
          container.dispatchEvent(touchMove);
        }
      });
    }

    function sentInput(ws: MockWebSocket): string {
      return ws.send.mock.calls.map(([d]) => d as string).filter((d) => d.startsWith("0")).map((d) => d.slice(1)).join("");
    }

    function renderWithSgrMouse() {
      renderConnected();
      const ws = MockWebSocket.instances[0];
      const term = xtermInstances[0] as unknown as WheelTerm;
      const container = screen.getByTestId("terminal-container");
      stubScreenRect(container);
      term.modes.mouseTrackingMode = "drag";
      setPrivateModes(term, "h", [1000]);
      setPrivateModes(term, "h", [1002]);
      setPrivateModes(term, "h", [1006]);
      ws.send.mockClear();
      return { ws, term, container };
    }

    it("sends SGR wheel-up sequences, one per line, when the finger moves down with mouse tracking on", () => {
      const { ws, term, container } = renderWithSgrMouse();
      // fontSize 12 → 18px per line; 54px down = 3 lines. Finger ends at x=255,y=164 → cell col 26, row 9.
      swipe(container, 255, [110, 164]);

      expect(term.scrollLines).not.toHaveBeenCalled();
      expect(sentInput(ws)).toBe("\x1b[<64;26;9M".repeat(3));
    });

    it("sends SGR wheel-down sequences when the finger moves up with mouse tracking on", () => {
      const { ws, term, container } = renderWithSgrMouse();
      // 36px up = 2 lines, ending at y=74 → row 4; x=5 → col 1.
      swipe(container, 5, [110, 74]);

      expect(term.scrollLines).not.toHaveBeenCalled();
      expect(sentInput(ws)).toBe("\x1b[<65;1;4M".repeat(2));
    });

    it("clamps the wheel coordinates to the terminal size", () => {
      const { ws, container } = renderWithSgrMouse();
      // Touch beyond the bottom-right edge of the screen.
      swipe(container, 2000, [900, 918]);

      expect(sentInput(ws)).toBe("\x1b[<64;80;24M");
    });

    it("falls back to scrollLines when mouse tracking is on without SGR encoding", () => {
      renderConnected();
      const ws = MockWebSocket.instances[0];
      const term = xtermInstances[0] as unknown as WheelTerm;
      const container = screen.getByTestId("terminal-container");
      stubScreenRect(container);
      term.modes.mouseTrackingMode = "vt200";
      setPrivateModes(term, "h", [1000]);
      ws.send.mockClear();

      swipe(container, 100, [100, 154]);

      expect(term.scrollLines).toHaveBeenCalledWith(-3);
      expect(sentInput(ws)).toBe("");
    });

    it("goes back to scrollLines once the app turns mouse tracking off", () => {
      const { ws, term, container } = renderWithSgrMouse();
      term.modes.mouseTrackingMode = "none";
      setPrivateModes(term, "l", [1000, 1002, 1006]);

      swipe(container, 100, [154, 100]);

      expect(term.scrollLines).toHaveBeenCalledWith(3);
      expect(sentInput(ws)).toBe("");
    });

    it("computes the wheel cell from the .xterm-screen rect, not the container", () => {
      const { ws, term, container } = renderWithSgrMouse();
      // Screen offset by (40,30) inside the container: 10x20 px cells from there.
      const screenEl = {
        getBoundingClientRect: () =>
          ({ left: 40, top: 30, width: 800, height: 480, right: 840, bottom: 510, x: 40, y: 30, toJSON: () => ({}) }) as DOMRect,
      };
      (term as unknown as { element: unknown }).element = {
        querySelector: (sel: string) => (sel === ".xterm-screen" ? screenEl : null),
      };
      // 18px down = 1 line, ending at x=95,y=128 → col floor(55/10)+1 = 6, row floor(98/20)+1 = 5.
      // (From the container rect it would be col 10, row 7.)
      swipe(container, 95, [110, 128]);

      expect(sentInput(ws)).toBe("\x1b[<64;6;5M");
    });

    it("falls back to scrollLines when SGR is on but mouse tracking is off", () => {
      renderConnected();
      const ws = MockWebSocket.instances[0];
      const term = xtermInstances[0] as unknown as WheelTerm;
      const container = screen.getByTestId("terminal-container");
      stubScreenRect(container);
      term.modes.mouseTrackingMode = "none";
      setPrivateModes(term, "h", [1006]);
      ws.send.mockClear();

      swipe(container, 100, [100, 154]);

      expect(term.scrollLines).toHaveBeenCalledWith(-3);
      expect(sentInput(ws)).toBe("");
    });

    it("falls back to scrollLines in X10 mouse mode, which never reports the wheel", () => {
      renderConnected();
      const ws = MockWebSocket.instances[0];
      const term = xtermInstances[0] as unknown as WheelTerm;
      const container = screen.getByTestId("terminal-container");
      stubScreenRect(container);
      term.modes.mouseTrackingMode = "x10";
      setPrivateModes(term, "h", [9, 1006]);
      ws.send.mockClear();

      swipe(container, 100, [100, 154]);

      expect(term.scrollLines).toHaveBeenCalledWith(-3);
      expect(sentInput(ws)).toBe("");
    });

    it("sends nothing and does not scroll when the WebSocket is not open", () => {
      const { ws, term, container } = renderWithSgrMouse();
      ws.readyState = 3; // CLOSED

      swipe(container, 100, [100, 154]);

      expect(ws.send).not.toHaveBeenCalled();
      expect(term.scrollLines).not.toHaveBeenCalled();
    });

    it("caps the wheel sequences of one touchmove at 20", () => {
      const { ws, container } = renderWithSgrMouse();
      // 1000px down ≈ 55 lines in a single event.
      swipe(container, 5, [0, 1000]);

      expect(sentInput(ws)).toBe("\x1b[<64;1;24M".repeat(20));
    });

    it("adds up slow sub-line swipes across touchmove events (mouse tracking off)", () => {
      renderConnected();
      const term = xtermInstances[0] as unknown as WheelTerm;
      const container = screen.getByTestId("terminal-container");
      // Eight 5px moves = 40px = 2 lines at 18px per line; each move alone is under a line.
      swipe(container, 0, [300, 295, 290, 285, 280, 275, 270, 265, 260]);

      const total = term.scrollLines.mock.calls.reduce((sum, [n]) => sum + (n as number), 0);
      expect(total).toBe(2);
    });

    it("adds up slow sub-line swipes across touchmove events (mouse tracking on)", () => {
      const { ws, container } = renderWithSgrMouse();
      swipe(container, 5, [100, 105, 110, 115, 120, 125, 130, 135, 140]);

      expect(sentInput(ws)).toMatch(/^(\x1b\[<64;1;\d+M){2}$/);
    });

    it("drops the leftover fraction when a new swipe starts", () => {
      renderConnected();
      const term = xtermInstances[0] as unknown as WheelTerm;
      const container = screen.getByTestId("terminal-container");
      swipe(container, 0, [300, 290]); // 10px: no line yet
      swipe(container, 0, [300, 290]); // another 10px, but a new gesture

      expect(term.scrollLines).not.toHaveBeenCalled();
    });

    it("passes a scroll-restore callback to write() when new output arrives while user is scrolled up", () => {
      renderConnected();
      const ws = MockWebSocket.instances[0];
      const term = xtermInstances[0] as unknown as MockTermExtended;

      // Simulate user scrolled up via onScroll: viewportY=10, length=100, rows=24 → 10+24 < 100
      term.buffer.active.viewportY = 10;
      term.buffer.active.length = 100;
      const onScrollCb = term.onScroll.mock.calls[0][0] as () => void;
      act(() => { onScrollCb(); }); // sets userScrolledUpRef=true AND scrollRestoreTargetRef=10

      term.write.mockClear();

      // Simulate receiving terminal output (binary frame: prefix "0" + data)
      const outputFrame = new Uint8Array([0x30, 0x48, 0x65, 0x6c, 0x6c, 0x6f]); // "0Hello"
      act(() => { ws.onmessage!({ data: outputFrame.buffer } as MessageEvent); });

      expect(term.write).toHaveBeenCalledTimes(1);
      const [, writeCallback] = term.write.mock.calls[0] as [unknown, unknown];
      expect(typeof writeCallback).toBe("function");
    });

    it("does not pass a scroll-restore callback to write() when user is at the bottom", () => {
      renderConnected();
      const ws = MockWebSocket.instances[0];
      const term = xtermInstances[0] as unknown as MockTermExtended;

      // User is at bottom (default): userScrolledUpRef is false, scrollRestoreTargetRef is null
      term.write.mockClear();

      const outputFrame = new Uint8Array([0x30, 0x48, 0x65, 0x6c, 0x6c, 0x6f]);
      act(() => { ws.onmessage!({ data: outputFrame.buffer } as MessageEvent); });

      expect(term.write).toHaveBeenCalledTimes(1);
      const [, writeCallback] = term.write.mock.calls[0] as [unknown, unknown];
      expect(writeCallback).toBeUndefined();
    });

    it("resets scroll-preserve state when user scrolls back to the bottom", () => {
      renderConnected();
      const ws = MockWebSocket.instances[0];
      const term = xtermInstances[0] as unknown as MockTermExtended;

      // Step 1: simulate user scrolling up
      term.buffer.active.viewportY = 10;
      term.buffer.active.length = 100;
      const onScrollCb = term.onScroll.mock.calls[0][0] as () => void;
      act(() => { onScrollCb(); }); // userScrolledUpRef=true

      // Step 2: simulate user scrolling back to the bottom
      term.buffer.active.viewportY = 76; // 76 + 24 = 100 = length → at bottom
      act(() => { onScrollCb(); }); // userScrolledUpRef=false

      term.write.mockClear();

      // Step 3: new output should NOT get a restore callback
      const outputFrame = new Uint8Array([0x30, 0x48, 0x65, 0x6c, 0x6c, 0x6f]);
      act(() => { ws.onmessage!({ data: outputFrame.buffer } as MessageEvent); });

      expect(term.write).toHaveBeenCalledTimes(1);
      const [, writeCallback] = term.write.mock.calls[0] as [unknown, unknown];
      expect(writeCallback).toBeUndefined();
    });

    it("calls e.preventDefault() on touchmove to prevent the browser from intercepting the gesture", () => {
      renderConnected();
      const container = screen.getByTestId("terminal-container");

      act(() => {
        const touchStart = new Event("touchstart", { bubbles: true });
        Object.defineProperty(touchStart, "touches", { value: [{ clientY: 300, clientX: 0 }] });
        container.dispatchEvent(touchStart);
      });

      let defaultPrevented = false;
      // Attach a second listener that reads e.defaultPrevented after the component's handler fires
      container.addEventListener("touchmove", (e) => { defaultPrevented = e.defaultPrevented; });

      act(() => {
        const touchMove = new Event("touchmove", { bubbles: true, cancelable: true });
        Object.defineProperty(touchMove, "touches", { value: [{ clientY: 200, clientX: 0 }] });
        container.dispatchEvent(touchMove);
      });

      expect(defaultPrevented).toBe(true);
    });
  });

  describe("validation guard", () => {
    it("refuses to connect and emits console.warn when agentName is invalid", () => {
      const warnSpy = vi.spyOn(console, "warn").mockImplementation(() => {});
      render(<Terminal agentName="invalid agent name" sessionId="sess-1" />);

      expect(MockWebSocket.instances).toHaveLength(0);
      expect(screen.queryByTestId("terminal-error")).toBeNull();
      expect(warnSpy).toHaveBeenCalledWith("[Terminal] Refusing to connect: invalid agentName or sessionId");

      warnSpy.mockRestore();
    });

    it("refuses to connect and emits console.warn when sessionId is invalid", () => {
      const warnSpy = vi.spyOn(console, "warn").mockImplementation(() => {});
      render(<Terminal agentName="agent-1" sessionId="../evil" />);

      expect(MockWebSocket.instances).toHaveLength(0);
      expect(screen.queryByTestId("terminal-error")).toBeNull();
      expect(warnSpy).toHaveBeenCalledWith("[Terminal] Refusing to connect: invalid agentName or sessionId");

      warnSpy.mockRestore();
    });
  });

});

describe("clipboard copy trimming", () => {
  beforeEach(() => {
    MockWebSocket.instances = [];
    xtermInstances.length = 0;
    fitAddonInstances.length = 0;
    vi.stubGlobal("WebSocket", MockWebSocket);
    vi.stubGlobal("ResizeObserver", class {
      observe = vi.fn();
      unobserve = vi.fn();
      disconnect = vi.fn();
    });
    vi.stubGlobal("navigator", { clipboard: { writeText: vi.fn().mockResolvedValue(undefined) } });
    vi.stubGlobal("matchMedia", (query: string) => ({
      matches: query === "(prefers-color-scheme: dark)",
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    }));
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    cleanup();
  });

  // Helper: render Terminal and advance to connected state
  function renderConnected() {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);
    act(() => { MockWebSocket.instances[0].simulateOpen(); });
  }

  // 1. attachCustomKeyEventHandler is called on the xterm Terminal instance
  it("calls attachCustomKeyEventHandler on the xterm Terminal instance", () => {
    renderConnected();
    expect(xtermInstances).toHaveLength(1);
    expect(xtermInstances[0].attachCustomKeyEventHandler).toHaveBeenCalled();
  });

  // 2. Ctrl+C with active selection: trims trailing whitespace and writes to clipboard
  it("Ctrl+C with active selection trims trailing whitespace and writes to clipboard", async () => {
    renderConnected();
    const term = xtermInstances[0];
    term.getSelection.mockReturnValue("hello   \nworld  \n  ");

    // Retrieve and call the registered key event handler
    const handler = term.attachCustomKeyEventHandler.mock.calls[0][0] as (e: { key: string; ctrlKey: boolean; metaKey: boolean; type: string }) => boolean;
    const result = handler({ key: "c", ctrlKey: true, metaKey: false, type: "keydown" });

    // Handler should return false (prevents default xterm behavior)
    expect(result).toBe(false);

    // Clipboard should receive the trimmed text (trailing whitespace removed, blank trailing lines dropped)
    expect((navigator.clipboard as unknown as { writeText: ReturnType<typeof vi.fn> }).writeText).toHaveBeenCalledWith("hello\nworld");
  });

  // 3. Cmd+C (metaKey) with active selection: same trimming behavior
  it("Cmd+C with active selection trims trailing whitespace and writes to clipboard", async () => {
    renderConnected();
    const term = xtermInstances[0];
    term.getSelection.mockReturnValue("foo   \nbar  ");

    const handler = term.attachCustomKeyEventHandler.mock.calls[0][0] as (e: { key: string; ctrlKey: boolean; metaKey: boolean; type: string }) => boolean;
    const result = handler({ key: "c", ctrlKey: false, metaKey: true, type: "keydown" });

    expect(result).toBe(false);
    expect((navigator.clipboard as unknown as { writeText: ReturnType<typeof vi.fn> }).writeText).toHaveBeenCalledWith("foo\nbar");
  });

  // 4. Ctrl+C with NO selection: handler returns true, clipboard NOT written
  it("Ctrl+C with no selection returns true and does not write to clipboard", () => {
    renderConnected();
    const term = xtermInstances[0];
    term.getSelection.mockReturnValue("");

    const handler = term.attachCustomKeyEventHandler.mock.calls[0][0] as (e: { key: string; ctrlKey: boolean; metaKey: boolean; type: string }) => boolean;
    const result = handler({ key: "c", ctrlKey: true, metaKey: false, type: "keydown" });

    // Handler returns true so xterm processes the key normally (SIGINT)
    expect(result).toBe(true);
    expect((navigator.clipboard as unknown as { writeText: ReturnType<typeof vi.fn> }).writeText).not.toHaveBeenCalled();
  });

  // 5. copy DOM event with active xterm selection: trims and sets clipboardData
  it("copy DOM event with active xterm selection trims trailing whitespace and sets clipboardData", () => {
    renderConnected();
    const term = xtermInstances[0];
    term.getSelection.mockReturnValue("line one   \nline two  ");

    const container = screen.getByTestId("terminal-container");

    // Build a synthetic copy Event with a clipboardData mock (ClipboardEvent not available in jsdom)
    const setData = vi.fn();
    const copyEvent = new Event("copy", { bubbles: true, cancelable: true });
    Object.defineProperty(copyEvent, "clipboardData", { value: { setData }, writable: false });

    act(() => { container.dispatchEvent(copyEvent); });

    expect(setData).toHaveBeenCalledWith("text/plain", "line one\nline two");
  });

  // 6a. Double-write guard: copy DOM event is skipped when keyboard copy already handled it
  it("copy DOM event is skipped when keyboard handler already handled the copy", () => {
    renderConnected();
    const term = xtermInstances[0];
    term.getSelection.mockReturnValue("text   ");

    const container = screen.getByTestId("terminal-container");

    // Trigger keyboard copy (sets the guard flag)
    const handler = term.attachCustomKeyEventHandler.mock.calls[0][0] as (e: { key: string; ctrlKey: boolean; metaKey: boolean; type: string }) => boolean;
    handler({ key: "c", ctrlKey: true, metaKey: false, type: "keydown" });

    // Immediately fire the DOM copy event (simulates browser emitting copy after keydown)
    const setData = vi.fn();
    const copyEvent = new Event("copy", { bubbles: true, cancelable: true });
    Object.defineProperty(copyEvent, "clipboardData", { value: { setData }, writable: false });
    act(() => { container.dispatchEvent(copyEvent); });

    // clipboardData.setData must NOT be called — keyboard handler already wrote to clipboard
    expect(setData).not.toHaveBeenCalled();
    // writeText must have been called exactly once (from the keyboard handler)
    expect((navigator.clipboard as unknown as { writeText: ReturnType<typeof vi.fn> }).writeText).toHaveBeenCalledTimes(1);
  });

  // 6. copy DOM event with NO active xterm selection: clipboard is not modified
  it("copy DOM event with no active xterm selection does not modify clipboardData", () => {
    renderConnected();
    const term = xtermInstances[0];
    term.getSelection.mockReturnValue("");

    const container = screen.getByTestId("terminal-container");

    const setData = vi.fn();
    const copyEvent = new Event("copy", { bubbles: true, cancelable: true });
    Object.defineProperty(copyEvent, "clipboardData", { value: { setData }, writable: false });

    act(() => { container.dispatchEvent(copyEvent); });

    expect(setData).not.toHaveBeenCalled();
  });
});

describe("Resume Session button", () => {
  beforeEach(() => {
    MockWebSocket.instances = [];
    xtermInstances.length = 0;
    fitAddonInstances.length = 0;
    vi.stubGlobal("WebSocket", MockWebSocket);
    vi.stubGlobal("ResizeObserver", class {
      observe = vi.fn();
      unobserve = vi.fn();
      disconnect = vi.fn();
    });
    vi.stubGlobal("matchMedia", (query: string) => ({
      matches: query === "(prefers-color-scheme: dark)",
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    }));
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    cleanup();
  });

  // Helper: exhaust all reconnect retries after an initial successful connection
  // (open→close×5), landing on the "disconnected" state.
  function exhaustReconnectRetries() {
    act(() => { MockWebSocket.instances[0].simulateOpen(); });
    act(() => { MockWebSocket.instances[0].simulateClose(); });
    act(() => { vi.advanceTimersByTime(2000); });
    act(() => { MockWebSocket.instances[1].simulateClose(); });
    act(() => { vi.advanceTimersByTime(4000); });
    act(() => { MockWebSocket.instances[2].simulateClose(); });
    act(() => { vi.advanceTimersByTime(8000); });
    act(() => { MockWebSocket.instances[3].simulateClose(); });
    act(() => { vi.advanceTimersByTime(16000); });
    act(() => { MockWebSocket.instances[4].simulateClose(); });
  }

  // Helper: exhaust all initial connection retries (never-connected path),
  // landing on the "error" state.
  function exhaustInitialRetries() {
    act(() => { MockWebSocket.instances[0].simulateClose(); });
    act(() => { vi.advanceTimersByTime(2000); });
    act(() => { MockWebSocket.instances[1].simulateClose(); });
    act(() => { vi.advanceTimersByTime(4000); });
    act(() => { MockWebSocket.instances[2].simulateClose(); });
    act(() => { vi.advanceTimersByTime(8000); });
    act(() => { MockWebSocket.instances[3].simulateClose(); });
    act(() => { vi.advanceTimersByTime(16000); });
    act(() => { MockWebSocket.instances[4].simulateClose(); });
  }

  // 1. disconnected state + onResumeSession provided → button visible, click calls prop
  it("shows 'Resume Session' button in disconnected state when onResumeSession is provided and clicking calls it", () => {
    const onResumeSession = vi.fn();
    render(<Terminal agentName="agent-1" sessionId="sess-1" onResumeSession={onResumeSession} />);

    exhaustReconnectRetries();

    expect(screen.getByTestId("terminal-disconnected")).toBeDefined();
    const btn = screen.getByTestId("terminal-resume-session");
    expect(btn).toBeDefined();
    expect(btn.textContent).toBe("Resume Session");

    fireEvent.click(btn);
    expect(onResumeSession).toHaveBeenCalledTimes(1);
  });

  // 2. disconnected state without onResumeSession → button NOT present
  it("does not show 'Resume Session' button in disconnected state when onResumeSession is not provided", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    exhaustReconnectRetries();

    expect(screen.getByTestId("terminal-disconnected")).toBeDefined();
    expect(screen.queryByTestId("terminal-resume-session")).toBeNull();
  });

  // 3. error state + onResumeSession provided → button visible, click calls prop
  it("shows 'Resume Session' button in error state when onResumeSession is provided and clicking calls it", () => {
    const onResumeSession = vi.fn();
    render(<Terminal agentName="agent-1" sessionId="sess-1" onResumeSession={onResumeSession} />);

    exhaustInitialRetries();

    expect(screen.getByTestId("terminal-error")).toBeDefined();
    const btn = screen.getByTestId("terminal-resume-session");
    expect(btn).toBeDefined();
    expect(btn.textContent).toBe("Resume Session");

    fireEvent.click(btn);
    expect(onResumeSession).toHaveBeenCalledTimes(1);
  });

  // 4. error state without onResumeSession → button NOT present
  it("does not show 'Resume Session' button in error state when onResumeSession is not provided", () => {
    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    exhaustInitialRetries();

    expect(screen.getByTestId("terminal-error")).toBeDefined();
    expect(screen.queryByTestId("terminal-resume-session")).toBeNull();
  });

  // 5. reconnecting state → button NOT present (auto-reconnect pending, not yet disconnected)
  it("does not show 'Resume Session' button during reconnecting state", () => {
    const onResumeSession = vi.fn();
    render(<Terminal agentName="agent-1" sessionId="sess-1" onResumeSession={onResumeSession} />);

    act(() => { MockWebSocket.instances[0].simulateOpen(); });
    act(() => { MockWebSocket.instances[0].simulateClose(); });

    // After open→close the component is in "reconnecting" (auto-reconnect timer pending)
    expect(screen.getByTestId("terminal-reconnecting")).toBeDefined();
    expect(screen.queryByTestId("terminal-resume-session")).toBeNull();
  });
});

describe("terminal color scheme", () => {
  beforeEach(() => {
    MockWebSocket.instances = [];
    xtermInstances.length = 0;
    fitAddonInstances.length = 0;
    vi.stubGlobal("WebSocket", MockWebSocket);
    vi.stubGlobal("ResizeObserver", class {
      observe = vi.fn();
      unobserve = vi.fn();
      disconnect = vi.fn();
    });
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    cleanup();
  });

  it("constructs terminal with dark theme when OS is in dark mode", () => {
    vi.stubGlobal("matchMedia", (query: string) => ({
      matches: query === "(prefers-color-scheme: dark)",
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    }));

    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    const theme = (xtermInstances[0].options as { theme?: { background?: string; foreground?: string } }).theme;
    expect(theme?.background).toBe("#0d1117");
    expect(theme?.foreground).toBe("#e6edf3");
  });

  it("constructs terminal with light theme when OS is in light mode", () => {
    vi.stubGlobal("matchMedia", (_query: string) => ({
      matches: false,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    }));

    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    const theme = (xtermInstances[0].options as { theme?: { background?: string; foreground?: string } }).theme;
    expect(theme?.background).toBe("#FAFBFC");
    expect(theme?.foreground).toBe("#1E2A3A");
  });

  it("updates terminal theme without reconnecting when color scheme changes to light", () => {
    let changeHandler: ((e: Partial<MediaQueryListEvent>) => void) | null = null;
    vi.stubGlobal("matchMedia", (query: string) => ({
      matches: query === "(prefers-color-scheme: dark)",
      addEventListener: vi.fn((_event: string, handler: (e: Partial<MediaQueryListEvent>) => void) => {
        changeHandler = handler;
      }),
      removeEventListener: vi.fn(),
    }));

    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    const initialWsCount = MockWebSocket.instances.length;

    // Simulate OS switching to light mode
    act(() => {
      changeHandler?.({ matches: false, type: "change" });
    });

    // No new WebSocket created — no terminal reconnect triggered
    expect(MockWebSocket.instances).toHaveLength(initialWsCount);

    // Theme updated on the existing xterm instance
    const theme = (xtermInstances[0].options as { theme?: { background?: string } }).theme;
    expect(theme?.background).toBe("#FAFBFC");
  });

  it("updates terminal theme without reconnecting when color scheme changes to dark", () => {
    let changeHandler: ((e: Partial<MediaQueryListEvent>) => void) | null = null;
    vi.stubGlobal("matchMedia", (_query: string) => ({
      matches: false, // start in light mode
      addEventListener: vi.fn((_event: string, handler: (e: Partial<MediaQueryListEvent>) => void) => {
        changeHandler = handler;
      }),
      removeEventListener: vi.fn(),
    }));

    render(<Terminal agentName="agent-1" sessionId="sess-1" />);

    const initialWsCount = MockWebSocket.instances.length;

    // Simulate OS switching to dark mode
    act(() => {
      changeHandler?.({ matches: true, type: "change" });
    });

    expect(MockWebSocket.instances).toHaveLength(initialWsCount);

    const theme = (xtermInstances[0].options as { theme?: { background?: string } }).theme;
    expect(theme?.background).toBe("#0d1117");
  });
});
