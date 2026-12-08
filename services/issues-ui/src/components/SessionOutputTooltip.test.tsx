// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, cleanup, fireEvent, act } from "@testing-library/react";
import React from "react";
import type { ActiveSessionInfo } from "../types";

// Mock @xterm/xterm — canvas APIs are not available in jsdom
const xtermInstances = vi.hoisted(() => [] as Array<{
  loadAddon: ReturnType<typeof vi.fn>;
  open: ReturnType<typeof vi.fn>;
  dispose: ReturnType<typeof vi.fn>;
  write: ReturnType<typeof vi.fn>;
  onData: ReturnType<typeof vi.fn>;
  resize: ReturnType<typeof vi.fn>;
  cols: number;
  rows: number;
}>);
const fitAddonInstances = vi.hoisted(() => [] as Array<{ fit: ReturnType<typeof vi.fn> }>);

vi.mock("@xterm/xterm", () => ({
  Terminal: class MockXTerm {
    loadAddon = vi.fn();
    // Mimic the DOM xterm.js v6 creates so scaleToFit has elements to measure.
    open = vi.fn((el: HTMLElement) => {
      el.innerHTML = '<div class="xterm"><div class="xterm-screen"></div></div>';
    });
    dispose = vi.fn();
    write = vi.fn();
    onData = vi.fn();
    cols = 80;
    rows = 24;
    resize = vi.fn((c: number, r: number) => {
      this.cols = c;
      this.rows = r;
    });
    constructor() {
      xtermInstances.push(this as unknown as typeof xtermInstances[number]);
    }
  },
}));

vi.mock("@xterm/addon-fit", () => ({
  FitAddon: class MockFitAddon {
    fit = vi.fn();
    constructor() {
      fitAddonInstances.push(this as unknown as { fit: ReturnType<typeof vi.fn> });
    }
  },
}));

// Mock CSS modules
vi.mock("../styles/session-output-tooltip.module.css", () => ({ default: {} }));
vi.mock("@xterm/xterm/css/xterm.css", () => ({}));

import { SessionOutputTooltip } from "./SessionOutputTooltip";
import {
  setTerminalSize,
  clearTerminalSize,
  terminalSizeKey,
  resetTerminalSizes,
  getTerminalSize,
} from "../utils/terminalSizes";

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

  send = vi.fn();
  close = vi.fn();

  constructor(public url: string, public protocols?: string | string[]) {
    MockWebSocket.instances.push(this);
  }

  simulateOpen() {
    this.readyState = MockWebSocket.OPEN;
    this.onopen?.(new Event("open"));
  }

  simulateMessage(data: string | ArrayBuffer) {
    this.onmessage?.(new MessageEvent("message", { data }));
  }
}

// ---------------------------------------------------------------------------

const makeSession = (overrides: Partial<ActiveSessionInfo> = {}): ActiveSessionInfo => ({
  name: "lead-5",
  state: "running",
  sessionId: "session-abc",
  agentName: "my-agent",
  ...overrides,
});

describe("SessionOutputTooltip", () => {
  const makeMatchMedia = (matches: boolean) => (query: string) => ({
    matches,
    media: query,
    onchange: null,
    addListener: vi.fn(),
    removeListener: vi.fn(),
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
    dispatchEvent: vi.fn(),
  });

  beforeEach(() => {
    MockWebSocket.instances = [];
    xtermInstances.length = 0;
    fitAddonInstances.length = 0;
    vi.stubGlobal("WebSocket", MockWebSocket);
    // Default: pointer device present — existing tests unaffected
    vi.stubGlobal("matchMedia", makeMatchMedia(true));
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    cleanup();
    resetTerminalSizes();
  });

  it("renders only children on touch-only devices (no pointer)", () => {
    vi.stubGlobal("matchMedia", makeMatchMedia(false));
    const session = makeSession();
    const { getByTestId, queryByTestId, container } = render(
      <SessionOutputTooltip session={session}>
        <span data-testid="icon">icon</span>
      </SessionOutputTooltip>,
    );
    // No wrapper div — children rendered directly inside the fragment
    expect(getByTestId("icon")).toBeTruthy();
    expect((container.firstChild as Element).tagName).toBe("SPAN");
    expect(queryByTestId("session-output-tooltip")).toBeNull();
  });

  it("renders wrapper and tooltip on pointer devices", async () => {
    vi.stubGlobal("matchMedia", makeMatchMedia(true));
    const session = makeSession();
    const { getByTestId, container } = render(
      <SessionOutputTooltip session={session}>
        <span data-testid="icon">icon</span>
      </SessionOutputTooltip>,
    );
    expect(getByTestId("icon")).toBeTruthy();
    await act(async () => {
      fireEvent.mouseEnter(container.firstChild as Element);
    });
    expect(getByTestId("session-output-tooltip")).toBeTruthy();
  });

  it("does not show tooltip before hover", () => {
    const session = makeSession();
    const { queryByTestId } = render(
      <SessionOutputTooltip session={session}>
        <span data-testid="icon">icon</span>
      </SessionOutputTooltip>,
    );
    expect(queryByTestId("session-output-tooltip")).toBeNull();
  });

  it("shows tooltip on mouseenter", async () => {
    const session = makeSession();
    const { getByTestId, container } = render(
      <SessionOutputTooltip session={session}>
        <span data-testid="icon">icon</span>
      </SessionOutputTooltip>,
    );
    await act(async () => {
      fireEvent.mouseEnter(container.firstChild as Element);
    });
    expect(getByTestId("session-output-tooltip")).toBeTruthy();
  });

  it("hides tooltip on mouseleave", async () => {
    const session = makeSession();
    const { queryByTestId, container } = render(
      <SessionOutputTooltip session={session}>
        <span>icon</span>
      </SessionOutputTooltip>,
    );
    await act(async () => {
      fireEvent.mouseEnter(container.firstChild as Element);
    });
    await act(async () => {
      fireEvent.mouseLeave(container.firstChild as Element);
    });
    expect(queryByTestId("session-output-tooltip")).toBeNull();
  });

  it("opens a WebSocket to the terminal endpoint on hover", async () => {
    const session = makeSession({ agentName: "my-agent", sessionId: "sess-1" });
    const { container } = render(
      <SessionOutputTooltip session={session}>
        <span>icon</span>
      </SessionOutputTooltip>,
    );
    await act(async () => {
      fireEvent.mouseEnter(container.firstChild as Element);
    });
    expect(MockWebSocket.instances).toHaveLength(1);
    expect(MockWebSocket.instances[0].url).toContain("/ws/terminal/my-agent/sess-1");
  });

  it("does not open a WebSocket when sessionId is missing", async () => {
    const session = makeSession({ sessionId: undefined });
    const { container } = render(
      <SessionOutputTooltip session={session}>
        <span>icon</span>
      </SessionOutputTooltip>,
    );
    await act(async () => {
      fireEvent.mouseEnter(container.firstChild as Element);
    });
    expect(MockWebSocket.instances).toHaveLength(0);
  });

  it("does not open a WebSocket when agentName is missing", async () => {
    const session = makeSession({ agentName: undefined });
    const { container } = render(
      <SessionOutputTooltip session={session}>
        <span>icon</span>
      </SessionOutputTooltip>,
    );
    await act(async () => {
      fireEvent.mouseEnter(container.firstChild as Element);
    });
    expect(MockWebSocket.instances).toHaveLength(0);
  });

  it("sends nothing on WebSocket open (read-only preview, #834)", async () => {
    const session = makeSession();
    const { container } = render(
      <SessionOutputTooltip session={session}>
        <span>icon</span>
      </SessionOutputTooltip>,
    );
    await act(async () => {
      fireEvent.mouseEnter(container.firstChild as Element);
    });
    await act(async () => {
      MockWebSocket.instances[0].simulateOpen();
    });
    expect(MockWebSocket.instances[0].send).not.toHaveBeenCalled();
    expect(fitAddonInstances).toHaveLength(0);
  });

  it("writes binary output frames to xterm", async () => {
    const session = makeSession();
    const { container } = render(
      <SessionOutputTooltip session={session}>
        <span>icon</span>
      </SessionOutputTooltip>,
    );
    await act(async () => {
      fireEvent.mouseEnter(container.firstChild as Element);
    });
    await act(async () => {
      MockWebSocket.instances[0].simulateOpen();
    });

    // Binary frame: type byte 0x30 ("0") + data bytes
    const data = new Uint8Array([0x30, 0x68, 0x69]); // "0hi"
    await act(async () => {
      MockWebSocket.instances[0].simulateMessage(data.buffer);
    });

    expect(xtermInstances).toHaveLength(1);
    expect(xtermInstances[0].write).toHaveBeenCalled();
  });

  it("does not register onData (readonly — no input forwarded)", async () => {
    const session = makeSession();
    const { container } = render(
      <SessionOutputTooltip session={session}>
        <span>icon</span>
      </SessionOutputTooltip>,
    );
    await act(async () => {
      fireEvent.mouseEnter(container.firstChild as Element);
    });
    expect(xtermInstances).toHaveLength(1);
    expect(xtermInstances[0].onData).not.toHaveBeenCalled();
  });

  describe("tooltip positioning", () => {
    afterEach(() => {
      vi.unstubAllGlobals();
    });

    it("anchors tooltip to bottom-left when icon is near the right viewport edge", async () => {
      vi.stubGlobal("innerWidth", 1200);
      vi.stubGlobal("innerHeight", 800);

      const session = makeSession();
      const { getByTestId, container } = render(
        <SessionOutputTooltip session={session}>
          <span>icon</span>
        </SessionOutputTooltip>,
      );

      const wrapper = container.firstChild as Element;
      vi.spyOn(wrapper, "getBoundingClientRect").mockReturnValue({
        left: 1160, right: 1180, top: 70, bottom: 100, width: 20, height: 30,
        x: 1160, y: 70, toJSON: () => ({}),
      } as DOMRect);

      await act(async () => {
        fireEvent.mouseEnter(wrapper);
      });

      const tooltip = getByTestId("session-output-tooltip");
      // maxWidthLeft = min(600, 1180 - 8) = 600 > maxWidthRight = min(600, 1200 - 1160 - 8) = 32
      // → left-anchor: left = max(8, 1180 - 600) = 580; top = 100 + 4 = 104
      expect(tooltip.style.top).toBe("104px");
      expect(tooltip.style.left).toBe("580px");
      expect(tooltip.style.width).toBe("600px");
      expect(tooltip.style.height).toBe("688px"); // 800 - 104 - 8
    });

    it("clamps tooltip to viewport left edge when icon is near the left viewport edge", async () => {
      vi.stubGlobal("innerWidth", 1200);
      vi.stubGlobal("innerHeight", 800);

      const session = makeSession();
      const { getByTestId, container } = render(
        <SessionOutputTooltip session={session}>
          <span>icon</span>
        </SessionOutputTooltip>,
      );

      const wrapper = container.firstChild as Element;
      vi.spyOn(wrapper, "getBoundingClientRect").mockReturnValue({
        left: 20, right: 40, top: 70, bottom: 100, width: 20, height: 30,
        x: 20, y: 70, toJSON: () => ({}),
      } as DOMRect);

      await act(async () => {
        fireEvent.mouseEnter(wrapper);
      });

      const tooltip = getByTestId("session-output-tooltip");
      // maxWidthRight = min(600, 1200 - 20 - 8) = 600 >= maxWidthLeft = min(600, 40 - 8) = 32
      // → right/center: width=600; tooltipLeft = 20+10-300 = -270; left = max(8, -270) = 8
      expect(tooltip.style.top).toBe("104px");
      expect(tooltip.style.left).toBe("8px");
      expect(tooltip.style.width).toBe("600px");
      expect(tooltip.style.height).toBe("688px");
    });

    it("positions tooltip ABOVE when icon is in the lower half of the viewport", async () => {
      vi.stubGlobal("innerWidth", 1200);
      vi.stubGlobal("innerHeight", 800);

      const session = makeSession();
      const { getByTestId, container } = render(
        <SessionOutputTooltip session={session}>
          <span>icon</span>
        </SessionOutputTooltip>,
      );

      const wrapper = container.firstChild as Element;
      // Lower half: centerY = 600 + 30/2 = 615 > 800/2 = 400
      vi.spyOn(wrapper, "getBoundingClientRect").mockReturnValue({
        left: 590, right: 610, top: 600, bottom: 630, width: 20, height: 30,
        x: 590, y: 600, toJSON: () => ({}),
      } as DOMRect);

      await act(async () => {
        fireEvent.mouseEnter(wrapper);
      });

      const tooltip = getByTestId("session-output-tooltip");
      // top = margin = 8px
      // height = rect.top - 4 - margin = 600 - 4 - 8 = 588px
      expect(tooltip.style.top).toBe("8px");
      expect(tooltip.style.height).toBe("588px");
    });

    it("recomputes coordinates on window resize while visible", async () => {
      vi.stubGlobal("innerWidth", 1200);
      vi.stubGlobal("innerHeight", 800);

      const session = makeSession();
      const { getByTestId, container } = render(
        <SessionOutputTooltip session={session}>
          <span>icon</span>
        </SessionOutputTooltip>,
      );

      const wrapper = container.firstChild as Element;
      // Mock rect for lower half
      const mockRect = {
        left: 590, right: 610, top: 600, bottom: 630, width: 20, height: 30,
        x: 590, y: 600, toJSON: () => ({}),
      } as DOMRect;
      vi.spyOn(wrapper, "getBoundingClientRect").mockReturnValue(mockRect);

      await act(async () => {
        fireEvent.mouseEnter(wrapper);
      });

      const tooltip = getByTestId("session-output-tooltip");
      expect(tooltip.style.top).toBe("8px");
      expect(tooltip.style.height).toBe("588px");

      // Now change window size and trigger resize event
      vi.stubGlobal("innerHeight", 400); // Now it's not in the lower half anymore since 615 > 400
      
      // Mock new rect (say it stayed in same absolute coords, but relative to viewport it's different now)
      // Actually wrapper is lower half since centerY is 615 > 400/2=200
      // Let's just mock a completely different rect to prove it recomputes
      vi.spyOn(wrapper, "getBoundingClientRect").mockReturnValue({
        left: 20, right: 40, top: 70, bottom: 100, width: 20, height: 30,
        x: 20, y: 70, toJSON: () => ({}),
      } as DOMRect);

      await act(async () => {
        window.dispatchEvent(new Event("resize"));
      });

      // Now it should be left-clamped and positioned BELOW
      expect(tooltip.style.top).toBe("104px");
      expect(tooltip.style.left).toBe("8px");
    });
  });

  it("closes WebSocket and disposes xterm on mouseleave", async () => {
    const session = makeSession();
    const { container } = render(
      <SessionOutputTooltip session={session}>
        <span>icon</span>
      </SessionOutputTooltip>,
    );
    await act(async () => {
      fireEvent.mouseEnter(container.firstChild as Element);
    });
    await act(async () => {
      MockWebSocket.instances[0].simulateOpen();
    });

    const ws = MockWebSocket.instances[0];
    const term = xtermInstances[0];

    await act(async () => {
      fireEvent.mouseLeave(container.firstChild as Element);
    });

    expect(ws.close).toHaveBeenCalled();
    expect(term.dispose).toHaveBeenCalled();
  });

  describe("session with an open terminal window (#821)", () => {
    const owner = Symbol("window");
    const key = terminalSizeKey("my-agent", "session-abc");

    const hoverAndOpen = async () => {
      const { container } = render(
        <SessionOutputTooltip session={makeSession()}>
          <span>icon</span>
        </SessionOutputTooltip>,
      );
      await act(async () => {
        fireEvent.mouseEnter(container.firstChild as Element);
      });
      await act(async () => {
        MockWebSocket.instances[0].simulateOpen();
      });
      return { container };
    };

    it("sends no CMD_RESIZE and does not fit when a window is open", async () => {
      setTerminalSize(key, owner, { cols: 132, rows: 40 });
      await hoverAndOpen();
      expect(MockWebSocket.instances[0].send).not.toHaveBeenCalled();
      expect(fitAddonInstances).toHaveLength(0);
    });

    it("renders the preview at the open window's cols/rows", async () => {
      setTerminalSize(key, owner, { cols: 132, rows: 40 });
      await hoverAndOpen();
      expect(xtermInstances[0].resize).toHaveBeenCalledWith(132, 40);
      expect(xtermInstances[0].cols).toBe(132);
      expect(xtermInstances[0].rows).toBe(40);
    });

    it("follows the window's size while hovering, still without CMD_RESIZE", async () => {
      setTerminalSize(key, owner, { cols: 132, rows: 40 });
      await hoverAndOpen();
      await act(async () => {
        setTerminalSize(key, owner, { cols: 100, rows: 30 });
      });
      expect(xtermInstances[0].resize).toHaveBeenLastCalledWith(100, 30);
      expect(MockWebSocket.instances[0].send).not.toHaveBeenCalled();
    });

    it("does not resize the PTY when the window closes mid-hover", async () => {
      setTerminalSize(key, owner, { cols: 132, rows: 40 });
      await hoverAndOpen();
      await act(async () => {
        clearTerminalSize(key, owner);
      });
      expect(MockWebSocket.instances[0].send).not.toHaveBeenCalled();
    });

    it("adopts a window opened mid-hover without ever sending a resize", async () => {
      await hoverAndOpen();
      expect(MockWebSocket.instances[0].send).not.toHaveBeenCalled();
      await act(async () => {
        setTerminalSize(key, owner, { cols: 132, rows: 40 });
      });
      expect(xtermInstances[0].resize).toHaveBeenCalledWith(132, 40);
      expect(MockWebSocket.instances[0].send).not.toHaveBeenCalled();
    });

    describe("scaling", () => {
      const sizeEl = (el: Element, props: Record<string, number>) => {
        for (const [k, v] of Object.entries(props)) {
          Object.defineProperty(el, k, { configurable: true, value: v });
        }
      };

      beforeEach(() => {
        vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback) => {
          cb(0);
          return 1;
        });
        vi.stubGlobal("cancelAnimationFrame", vi.fn());
      });

      const hoverAndMeasure = async (screen: { w: number; h: number }) => {
        await hoverAndOpen();
        const content = document.querySelector('[data-testid="session-output-content"]')!;
        sizeEl(content, { clientWidth: 600, clientHeight: 400 });
        sizeEl(content.querySelector(".xterm-screen")!, { offsetWidth: screen.w, offsetHeight: screen.h });
        await act(async () => {
          setTerminalSize(key, owner, { cols: 132, rows: 40 });
        });
        return content.querySelector<HTMLElement>(".xterm")!;
      };

      it("scales a larger window's preview down to fit the tooltip", async () => {
        const xtermEl = await hoverAndMeasure({ w: 1200, h: 600 });
        // min(600/1200, 400/600) = 0.5
        expect(xtermEl.style.transform).toBe("scale(0.5)");
        expect(xtermEl.style.transformOrigin).toBe("top left");
        expect(xtermEl.style.width).toBe("1200px");
        expect(xtermEl.style.height).toBe("600px");
      });

      it("does not scale up a preview that already fits", async () => {
        const xtermEl = await hoverAndMeasure({ w: 300, h: 200 });
        expect(xtermEl.style.transform).toBe("");
      });
    });

    it("ignores another session's window and still neither fits nor resizes", async () => {
      setTerminalSize(terminalSizeKey("my-agent", "other-session"), owner, { cols: 132, rows: 40 });
      await hoverAndOpen();
      expect(xtermInstances[0].resize).not.toHaveBeenCalled();
      expect(xtermInstances[0].cols).toBe(80);
      expect(xtermInstances[0].rows).toBe(24);
      expect(fitAddonInstances).toHaveLength(0);
      expect(MockWebSocket.instances[0].send).not.toHaveBeenCalled();
    });
  });

  describe("never sends a resize frame (#834)", () => {
    const owner = Symbol("window");
    const key = terminalSizeKey("my-agent", "session-abc");

    const hoverAndOpen = async () => {
      const { container } = render(
        <SessionOutputTooltip session={makeSession()}>
          <span>icon</span>
        </SessionOutputTooltip>,
      );
      await act(async () => {
        fireEvent.mouseEnter(container.firstChild as Element);
      });
      await act(async () => {
        MockWebSocket.instances[0].simulateOpen();
      });
    };

    const resizeFrames = () =>
      MockWebSocket.instances[0].send.mock.calls
        .map((c) => c[0])
        .filter((m) => typeof m === "string" && m.startsWith("1"));

    it("sends no CMD_RESIZE when no registry entry exists (never opened / other tab)", async () => {
      await hoverAndOpen();
      expect(resizeFrames()).toEqual([]);
    });

    it("sends no CMD_RESIZE when the registry entry was cleared before hover (closed/reconnecting)", async () => {
      setTerminalSize(key, owner, { cols: 132, rows: 40 });
      clearTerminalSize(key, owner);
      await hoverAndOpen();
      expect(resizeFrames()).toEqual([]);
    });
  });

  // agentd builds before #834 send no size frame (#850). A window that was
  // open in this tab and then closed leaves the PTY at its size, so the
  // preview uses that size instead of xterm's default 80x24.
  describe("closed window, no size frame (#850)", () => {
    const owner = Symbol("window");
    const key = terminalSizeKey("my-agent", "session-abc");

    const hoverAndOpen = async (session = makeSession()) => {
      const { container } = render(
        <SessionOutputTooltip session={session}>
          <span>icon</span>
        </SessionOutputTooltip>,
      );
      await act(async () => {
        fireEvent.mouseEnter(container.firstChild as Element);
      });
      await act(async () => {
        MockWebSocket.instances[0].simulateOpen();
      });
    };

    const resizeFrames = () =>
      MockWebSocket.instances[0].send.mock.calls
        .map((c) => c[0])
        .filter((m) => typeof m === "string" && m.startsWith("1"));

    it("renders at the closed window's last cols/rows, without sending a resize", async () => {
      setTerminalSize(key, owner, { cols: 132, rows: 40 });
      setTerminalSize(key, owner, { cols: 200, rows: 50 });
      clearTerminalSize(key, owner);
      await hoverAndOpen();
      const term = xtermInstances[0];
      expect([term.cols, term.rows]).toEqual([200, 50]);
      expect(resizeFrames()).toEqual([]);
    });

    it("a size frame still overrides the closed window's size", async () => {
      setTerminalSize(key, owner, { cols: 200, rows: 50 });
      clearTerminalSize(key, owner);
      await hoverAndOpen();
      await act(async () => {
        MockWebSocket.instances[0].simulateMessage('3{"columns":100,"rows":30}');
      });
      const term = xtermInstances[0];
      expect([term.cols, term.rows]).toEqual([100, 30]);
    });

    it("prefers a window that is still open over a closed window's size", async () => {
      setTerminalSize(key, owner, { cols: 100, rows: 30 });
      const closed = Symbol("closed window");
      setTerminalSize(key, closed, { cols: 200, rows: 50 });
      clearTerminalSize(key, closed);
      await hoverAndOpen();
      const term = xtermInstances[0];
      expect([term.cols, term.rows]).toEqual([100, 30]);
    });

    it("switches to a window opened mid-hover, without sending a resize", async () => {
      setTerminalSize(key, owner, { cols: 200, rows: 50 });
      clearTerminalSize(key, owner);
      await hoverAndOpen();
      await act(async () => {
        setTerminalSize(key, Symbol("new window"), { cols: 120, rows: 35 });
      });
      const term = xtermInstances[0];
      expect([term.cols, term.rows]).toEqual([120, 35]);
      expect(resizeFrames()).toEqual([]);
    });

    it("keeps its size when a window closes mid-hover", async () => {
      await hoverAndOpen();
      await act(async () => {
        setTerminalSize(key, owner, { cols: 200, rows: 50 });
      });
      await act(async () => {
        clearTerminalSize(key, owner);
      });
      const term = xtermInstances[0];
      expect([term.cols, term.rows]).toEqual([200, 50]);
      expect(resizeFrames()).toEqual([]);
    });

    it("does not use another session's closed window", async () => {
      setTerminalSize(terminalSizeKey("my-agent", "other"), owner, { cols: 200, rows: 50 });
      clearTerminalSize(terminalSizeKey("my-agent", "other"), owner);
      await hoverAndOpen();
      const term = xtermInstances[0];
      expect(term.resize).not.toHaveBeenCalled();
      expect([term.cols, term.rows]).toEqual([80, 24]);
    });
  });

  describe("PTY size frames ('3', #834)", () => {
    const owner = Symbol("window");
    const key = terminalSizeKey("my-agent", "session-abc");
    // Copy into this realm's Uint8Array so the buffer passes `instanceof
    // ArrayBuffer` under jsdom (TextEncoder returns a Node-realm buffer).
    const enc = (s: string) => new Uint8Array(Array.from(new TextEncoder().encode(s))).buffer;

    let wrapper: Element;
    const hoverAndOpen = async () => {
      const { container } = render(
        <SessionOutputTooltip session={makeSession()}>
          <span>icon</span>
        </SessionOutputTooltip>,
      );
      wrapper = container.firstChild as Element;
      await act(async () => {
        fireEvent.mouseEnter(wrapper);
      });
      await act(async () => {
        MockWebSocket.instances[0].simulateOpen();
      });
    };
    const message = async (data: string | ArrayBuffer) => {
      await act(async () => {
        MockWebSocket.instances[0].simulateMessage(data);
      });
    };

    it("resizes the preview to a string size frame", async () => {
      await hoverAndOpen();
      await message('3{"columns":120,"rows":35}');
      expect(xtermInstances[0].resize).toHaveBeenLastCalledWith(120, 35);
      expect(MockWebSocket.instances[0].send).not.toHaveBeenCalled();
    });

    it("resizes the preview to a binary size frame", async () => {
      await hoverAndOpen();
      await message(enc('3{"columns":150,"rows":45}'));
      expect(xtermInstances[0].resize).toHaveBeenLastCalledWith(150, 45);
      expect(MockWebSocket.instances[0].send).not.toHaveBeenCalled();
    });

    it("follows later size frames (another client resized the PTY)", async () => {
      await hoverAndOpen();
      await message('3{"columns":120,"rows":35}');
      await message(enc('3{"columns":90,"rows":20}'));
      expect(xtermInstances[0].cols).toBe(90);
      expect(xtermInstances[0].rows).toBe(20);
    });

    it("does not call resize when the size frame matches the current size", async () => {
      await hoverAndOpen();
      await message('3{"columns":80,"rows":24}');
      expect(xtermInstances[0].resize).not.toHaveBeenCalled();
    });

    it("does not write size frames to the terminal as output", async () => {
      await hoverAndOpen();
      await message('3{"columns":120,"rows":35}');
      await message(enc('3{"columns":100,"rows":30}'));
      expect(xtermInstances[0].write).not.toHaveBeenCalled();
    });

    it("overrides the registry size, and ignores later registry updates", async () => {
      setTerminalSize(key, owner, { cols: 132, rows: 40 });
      await hoverAndOpen();
      expect(xtermInstances[0].resize).toHaveBeenLastCalledWith(132, 40);
      await message('3{"columns":100,"rows":30}');
      expect(xtermInstances[0].resize).toHaveBeenLastCalledWith(100, 30);
      await act(async () => {
        setTerminalSize(key, owner, { cols: 200, rows: 60 });
      });
      expect(xtermInstances[0].cols).toBe(100);
      expect(xtermInstances[0].rows).toBe(30);
      expect(MockWebSocket.instances[0].send).not.toHaveBeenCalled();
    });

    it.each([
      ["invalid JSON", "3{not json"],
      ["non-object", "3[1,2]"],
      ["null", "3null"],
      ["missing rows", '3{"columns":100}'],
      ["zero", '3{"columns":0,"rows":30}'],
      ["negative", '3{"columns":100,"rows":-1}'],
      ["fractional", '3{"columns":100.5,"rows":30}'],
      ["string values", '3{"columns":"100","rows":"30"}'],
      ["empty payload", "3"],
    ])("ignores a malformed size frame (%s)", async (_name, frame) => {
      await hoverAndOpen();
      await message(frame);
      await message(enc(frame));
      expect(xtermInstances[0].resize).not.toHaveBeenCalled();
      expect(xtermInstances[0].write).not.toHaveBeenCalled();
      expect(MockWebSocket.instances[0].send).not.toHaveBeenCalled();
    });

    it("a malformed size frame does not stop registry updates from applying", async () => {
      await hoverAndOpen();
      await message("3garbage");
      await act(async () => {
        setTerminalSize(key, owner, { cols: 132, rows: 40 });
      });
      expect(xtermInstances[0].resize).toHaveBeenLastCalledWith(132, 40);
    });

    it("clamps absurdly large sizes", async () => {
      await hoverAndOpen();
      await message('3{"columns":99999,"rows":5000}');
      expect(xtermInstances[0].resize).toHaveBeenLastCalledWith(500, 500);
    });

    it("still writes output frames after a size frame", async () => {
      await hoverAndOpen();
      await message('3{"columns":120,"rows":35}');
      await message("0hello");
      expect(xtermInstances[0].write).toHaveBeenCalledWith("hello");
    });

    describe("scaling after render", () => {
      let frames: FrameRequestCallback[];
      const flushFrames = async () => {
        await act(async () => {
          const pending = frames;
          frames = [];
          pending.forEach((cb) => cb(0));
        });
      };
      const sizeEl = (el: Element, props: Record<string, number>) => {
        for (const [k, v] of Object.entries(props)) {
          Object.defineProperty(el, k, { configurable: true, value: v });
        }
      };

      beforeEach(() => {
        frames = [];
        vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback) => {
          frames.push(cb);
          return frames.length;
        });
        vi.stubGlobal("cancelAnimationFrame", vi.fn());
      });

      it("scales to fit only after the frame renders, from screen vs container size", async () => {
        await hoverAndOpen();
        const content = document.querySelector('[data-testid="session-output-content"]')!;
        const xtermEl = content.querySelector<HTMLElement>(".xterm")!;
        sizeEl(content, { clientWidth: 600, clientHeight: 400 });
        await message('3{"columns":200,"rows":50}');
        // xterm renders at the new size asynchronously: nothing measured yet.
        expect(xtermEl.style.transform).toBe("");
        // The renderer gives the screen its final size, then the frame runs.
        sizeEl(content.querySelector(".xterm-screen")!, { offsetWidth: 1500, offsetHeight: 800 });
        await flushFrames();
        // min(600/1500, 400/800, 1) = 0.4
        expect(xtermEl.style.transform).toBe("scale(0.4)");
        expect(xtermEl.style.transformOrigin).toBe("top left");
        expect(xtermEl.style.width).toBe("1500px");
        expect(xtermEl.style.height).toBe("800px");
        expect(MockWebSocket.instances[0].send).not.toHaveBeenCalled();
      });

      it("scales the default-size preview too (no size frame, no registry entry)", async () => {
        await hoverAndOpen();
        const content = document.querySelector('[data-testid="session-output-content"]')!;
        const xtermEl = content.querySelector<HTMLElement>(".xterm")!;
        sizeEl(content, { clientWidth: 300, clientHeight: 400 });
        sizeEl(content.querySelector(".xterm-screen")!, { offsetWidth: 600, offsetHeight: 300 });
        await flushFrames();
        expect(xtermEl.style.transform).toBe("scale(0.5)");
      });

      it("re-scales when the size frame arrives after the first render (no open window, #843)", async () => {
        // No registry entry: nothing for this session is open in this tab.
        expect(getTerminalSize(key)).toBeUndefined();
        await hoverAndOpen();
        const content = document.querySelector('[data-testid="session-output-content"]')!;
        const xtermEl = content.querySelector<HTMLElement>(".xterm")!;
        const screen = content.querySelector(".xterm-screen")!;
        sizeEl(content, { clientWidth: 300, clientHeight: 400 });
        // First render at xterm's default 80x24, before any size frame.
        sizeEl(screen, { offsetWidth: 600, offsetHeight: 300 });
        await flushFrames();
        expect(xtermInstances[0].cols).toBe(80);
        expect(xtermEl.style.width).toBe("600px");
        expect(xtermEl.style.transform).toBe("scale(0.5)");
        // The server's size frame arrives late: the preview takes the PTY size.
        await message('3{"columns":200,"rows":50}');
        expect(xtermInstances[0].resize).toHaveBeenLastCalledWith(200, 50);
        expect(xtermInstances[0].cols).toBe(200);
        expect(xtermInstances[0].rows).toBe(50);
        // The late frame queues exactly one re-scale.
        expect(frames).toHaveLength(1);
        // The screen re-renders at 200x50 and the scale follows it, not the
        // stale 80x24 measurement.
        sizeEl(screen, { offsetWidth: 1500, offsetHeight: 800 });
        await flushFrames();
        // min(300/1500, 400/800, 1) = 0.2
        expect(xtermEl.style.width).toBe("1500px");
        expect(xtermEl.style.height).toBe("800px");
        expect(xtermEl.style.transform).toBe("scale(0.2)");
        // Still read-only: never a resize frame, never anything sent.
        expect(MockWebSocket.instances[0].send).not.toHaveBeenCalled();
      });

      it("skips scaling while the screen has no size yet", async () => {
        await hoverAndOpen();
        const content = document.querySelector('[data-testid="session-output-content"]')!;
        const xtermEl = content.querySelector<HTMLElement>(".xterm")!;
        sizeEl(content, { clientWidth: 600, clientHeight: 400 });
        await message('3{"columns":200,"rows":50}');
        await flushFrames();
        expect(xtermEl.style.width).toBe("");
        expect(xtermEl.style.transform).toBe("");
      });

      it("cancels a pending frame on mouseleave", async () => {
        await hoverAndOpen();
        await message('3{"columns":200,"rows":50}');
        expect(frames.length).toBeGreaterThan(0);
        await act(async () => {
          fireEvent.mouseLeave(wrapper);
        });
        expect(cancelAnimationFrame).toHaveBeenCalled();
      });
    });
  });
});
