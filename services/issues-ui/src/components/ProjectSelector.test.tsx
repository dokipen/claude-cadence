// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, fireEvent, cleanup, act } from "@testing-library/react";
import "@testing-library/jest-dom/vitest";
import { ProjectSelector } from "./ProjectSelector";
import type { Project } from "../types";

// Mock the useProjects hook
vi.mock("../hooks/useProjects", () => ({
  useProjects: vi.fn(),
}));

// Mock CSS modules
vi.mock("../styles/layout.module.css", () => ({ default: {} }));

import { useProjects } from "../hooks/useProjects";

const mockUseProjects = useProjects as ReturnType<typeof vi.fn>;

const PROJECTS: Project[] = [
  { id: "proj-a", name: "Alpha" },
  { id: "proj-b", name: "Bravo" },
  { id: "proj-c", name: "Beta" },
  { id: "proj-d", name: "Charlie" },
];

const originalInnerHeight = window.innerHeight;

beforeEach(() => {
  mockUseProjects.mockReturnValue({
    projects: PROJECTS,
    loading: false,
    error: null,
  });
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  Object.defineProperty(window, "innerHeight", { value: originalInnerHeight, configurable: true });
});

function withProjects(projects: Project[]) {
  mockUseProjects.mockReturnValue({ projects, loading: false, error: null });
}

function mockTriggerBottom(trigger: HTMLElement, bottom: number) {
  vi.spyOn(trigger, "getBoundingClientRect").mockReturnValue({
    top: bottom - 30, bottom, left: 0, right: 100, width: 100, height: 30, x: 0, y: bottom - 30,
    toJSON: () => ({}),
  } as DOMRect);
}

function setInnerHeight(value: number) {
  Object.defineProperty(window, "innerHeight", { value, configurable: true });
}

function setup(selectedProjectId: string | null = "proj-a") {
  const onProjectChange = vi.fn();
  const utils = render(
    <ProjectSelector selectedProjectId={selectedProjectId} onProjectChange={onProjectChange} />,
  );
  // Clear any calls from the auto-select useEffect
  onProjectChange.mockClear();
  const trigger = utils.getByTestId("project-selector");
  return { ...utils, trigger, onProjectChange };
}

function activeOptionText(utils: ReturnType<typeof setup>): string | null {
  const id = utils.trigger.getAttribute("aria-activedescendant");
  if (!id) return null;
  return document.getElementById(id)?.textContent ?? null;
}

describe("ProjectSelector dropdown (ticket 849)", () => {
  it("shows the full selected project name as a tooltip on the truncated label", () => {
    const utils = setup("proj-d");
    const label = utils.trigger.querySelector("span[title]");
    expect(label).not.toBeNull();
    expect(label?.getAttribute("title")).toBe(label?.textContent);
    expect(label?.getAttribute("title")).not.toBe("");
  });

  it("is a combobox that opens a listbox in the page, not a native select popup", () => {
    const utils = setup("proj-d");
    expect(utils.trigger.tagName).not.toBe("SELECT");
    expect(utils.trigger).toHaveAttribute("role", "combobox");
    expect(utils.trigger).toHaveAttribute("aria-expanded", "false");
    expect(utils.queryByRole("listbox")).toBeNull();

    fireEvent.click(utils.trigger);

    expect(utils.trigger).toHaveAttribute("aria-expanded", "true");
    const listbox = utils.getByRole("listbox");
    expect(utils.trigger).toHaveAttribute("aria-controls", listbox.id);
    // Every project is listed, in order, regardless of which one is selected.
    const options = utils.getAllByRole("option");
    expect(options.map((o) => o.textContent)).toEqual(["Alpha", "Bravo", "Beta", "Charlie"]);
  });

  it("anchors the list below the control (rendered after it inside a shared wrapper)", () => {
    const utils = setup("proj-d");
    fireEvent.click(utils.trigger);
    const listbox = utils.getByRole("listbox");
    // Same positioned wrapper, listbox follows the trigger: CSS places it at top: 100%.
    expect(listbox.parentElement).toBe(utils.trigger.parentElement);
    expect(utils.trigger.compareDocumentPosition(listbox) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("caps the list height to the space below the control", () => {
    const utils = setup("proj-a");
    mockTriggerBottom(utils.trigger, 40);
    setInnerHeight(500);
    fireEvent.click(utils.trigger);
    const listbox = utils.getByRole("listbox");
    // 500 - 40 (control bottom) - 4 (gap) - 8 (margin)
    expect(listbox.style.maxHeight).toBe("448px");
  });

  it("keeps a minimum list height on a very short viewport", () => {
    const utils = setup("proj-a");
    mockTriggerBottom(utils.trigger, 40);
    setInnerHeight(50);
    fireEvent.click(utils.trigger);
    expect(utils.getByRole("listbox").style.maxHeight).toBe("48px");
  });

  it("re-measures the list height when the window is resized while open", () => {
    const utils = setup("proj-a");
    mockTriggerBottom(utils.trigger, 40);
    setInnerHeight(500);
    fireEvent.click(utils.trigger);
    const listbox = utils.getByRole("listbox");
    expect(listbox.style.maxHeight).toBe("448px");

    setInnerHeight(300);
    act(() => { window.dispatchEvent(new Event("resize")); });
    expect(listbox.style.maxHeight).toBe("248px");
  });

  it("stops listening for resize once closed", () => {
    const remove = vi.spyOn(window, "removeEventListener");
    const utils = setup("proj-a");
    mockTriggerBottom(utils.trigger, 40);
    const rect = vi.mocked(utils.trigger.getBoundingClientRect);
    setInnerHeight(500);
    fireEvent.click(utils.trigger);
    fireEvent.keyDown(utils.trigger, { key: "Escape" });
    expect(remove).toHaveBeenCalledWith("resize", expect.any(Function));

    // A resize while closed measures nothing.
    const measured = rect.mock.calls.length;
    setInnerHeight(300);
    act(() => { window.dispatchEvent(new Event("resize")); });
    expect(rect.mock.calls.length).toBe(measured);
    expect(utils.queryByRole("listbox")).toBeNull();

    // Reopening measures afresh.
    fireEvent.click(utils.trigger);
    expect(utils.getByRole("listbox").style.maxHeight).toBe("248px");
  });

  it("marks the selected project with aria-selected", () => {
    const utils = setup("proj-b");
    fireEvent.click(utils.trigger);
    const selected = utils.getAllByRole("option").filter((o) => o.getAttribute("aria-selected") === "true");
    expect(selected.map((o) => o.textContent)).toEqual(["Bravo"]);
    expect(utils.trigger).toHaveAttribute("data-value", "proj-b");
    expect(utils.trigger).toHaveTextContent("Bravo");
  });

  it("selects a project with the mouse and closes", () => {
    const utils = setup("proj-a");
    fireEvent.click(utils.trigger);
    fireEvent.click(utils.getByRole("option", { name: "Charlie" }));
    expect(utils.onProjectChange).toHaveBeenCalledWith("proj-d");
    expect(utils.onProjectChange).toHaveBeenCalledTimes(1);
    expect(utils.queryByRole("listbox")).toBeNull();
  });

  it("does not call onProjectChange when re-choosing the current project", () => {
    const utils = setup("proj-a");
    fireEvent.click(utils.trigger);
    fireEvent.click(utils.getByRole("option", { name: "Alpha" }));
    expect(utils.onProjectChange).not.toHaveBeenCalled();
    expect(utils.queryByRole("listbox")).toBeNull();
  });

  it("opens with ArrowDown on the selected project, moves with arrows, selects with Enter", () => {
    const utils = setup("proj-b");
    fireEvent.keyDown(utils.trigger, { key: "ArrowDown" });
    expect(utils.getByRole("listbox")).toBeInTheDocument();
    expect(activeOptionText(utils)).toBe("Bravo");

    fireEvent.keyDown(utils.trigger, { key: "ArrowDown" });
    expect(activeOptionText(utils)).toBe("Beta");
    fireEvent.keyDown(utils.trigger, { key: "ArrowDown" });
    fireEvent.keyDown(utils.trigger, { key: "ArrowDown" }); // clamps at the end
    expect(activeOptionText(utils)).toBe("Charlie");
    fireEvent.keyDown(utils.trigger, { key: "ArrowUp" });
    expect(activeOptionText(utils)).toBe("Beta");
    fireEvent.keyDown(utils.trigger, { key: "Home" });
    expect(activeOptionText(utils)).toBe("Alpha");
    fireEvent.keyDown(utils.trigger, { key: "End" });
    expect(activeOptionText(utils)).toBe("Charlie");

    fireEvent.keyDown(utils.trigger, { key: "Enter" });
    expect(utils.onProjectChange).toHaveBeenCalledWith("proj-d");
    expect(utils.queryByRole("listbox")).toBeNull();
  });

  it("closes with Escape without changing the project", () => {
    const utils = setup("proj-a");
    fireEvent.keyDown(utils.trigger, { key: "Enter" });
    expect(utils.getByRole("listbox")).toBeInTheDocument();
    fireEvent.keyDown(utils.trigger, { key: "ArrowDown" });
    fireEvent.keyDown(utils.trigger, { key: "Escape" });
    expect(utils.queryByRole("listbox")).toBeNull();
    expect(utils.onProjectChange).not.toHaveBeenCalled();
    expect(utils.trigger).toHaveAttribute("aria-expanded", "false");
  });

  it("type-ahead cycles through matches when one letter is repeated", () => {
    vi.useFakeTimers();
    const utils = setup("proj-a");
    fireEvent.keyDown(utils.trigger, { key: "Enter" });

    fireEvent.keyDown(utils.trigger, { key: "b" });
    expect(activeOptionText(utils)).toBe("Bravo");
    fireEvent.keyDown(utils.trigger, { key: "b" }); // no name starts with "bb": next "b"
    expect(activeOptionText(utils)).toBe("Beta");

    act(() => { vi.advanceTimersByTime(1000); });
    fireEvent.keyDown(utils.trigger, { key: "c" });
    expect(activeOptionText(utils)).toBe("Charlie");

    fireEvent.keyDown(utils.trigger, { key: "Enter" });
    expect(utils.onProjectChange).toHaveBeenCalledWith("proj-d");
  });

  it("multi-letter type-ahead searches from the active option, not the top", () => {
    withProjects([
      { id: "p-bear", name: "Bear" },
      { id: "p-charlie", name: "Charlie" },
      { id: "p-bean", name: "Bean" },
    ]);
    vi.useFakeTimers();
    const utils = setup("p-charlie");
    fireEvent.keyDown(utils.trigger, { key: "Enter" });

    fireEvent.keyDown(utils.trigger, { key: "b" }); // next "b" after Charlie
    expect(activeOptionText(utils)).toBe("Bean");
    // "be" matches Bear and Bean; a search from the top would land on Bear.
    fireEvent.keyDown(utils.trigger, { key: "e" });
    expect(activeOptionText(utils)).toBe("Bean");
    fireEvent.keyDown(utils.trigger, { key: "a" });
    fireEvent.keyDown(utils.trigger, { key: "r" }); // "bear": wraps to Bear
    expect(activeOptionText(utils)).toBe("Bear");
  });

  it("a repeated letter reaches a name that starts with it (\"aa\" finds Aaron)", () => {
    withProjects([
      { id: "p-alpha", name: "Alpha" },
      { id: "p-ant", name: "Ant" },
      { id: "p-apple", name: "Apple" },
      { id: "p-aaron", name: "Aaron" },
    ]);
    vi.useFakeTimers();
    const utils = setup("p-alpha");
    fireEvent.keyDown(utils.trigger, { key: "Enter" });

    fireEvent.keyDown(utils.trigger, { key: "a" });
    expect(activeOptionText(utils)).toBe("Ant");
    fireEvent.keyDown(utils.trigger, { key: "a" }); // cycling on "a" would give Apple
    expect(activeOptionText(utils)).toBe("Aaron");
  });

  it("Space selects the active option when not typing", () => {
    vi.useFakeTimers();
    const utils = setup("proj-a");
    fireEvent.keyDown(utils.trigger, { key: "Enter" });
    fireEvent.keyDown(utils.trigger, { key: "ArrowDown" });
    fireEvent.keyDown(utils.trigger, { key: " " });
    expect(utils.onProjectChange).toHaveBeenCalledWith("proj-b");
    expect(utils.queryByRole("listbox")).toBeNull();
  });

  it("Space inside a type-ahead string is part of the name", () => {
    withProjects([
      { id: "p-e2e-e", name: "E2E Empty" },
      { id: "p-e2e-t", name: "E2E Test" },
      { id: "p-zulu", name: "Zulu" },
    ]);
    vi.useFakeTimers();
    const utils = setup("p-zulu");
    fireEvent.keyDown(utils.trigger, { key: "Enter" });
    for (const key of ["e", "2", "e", " ", "t"]) {
      fireEvent.keyDown(utils.trigger, { key });
    }
    expect(utils.getByRole("listbox")).toBeInTheDocument();
    expect(activeOptionText(utils)).toBe("E2E Test");
    expect(utils.onProjectChange).not.toHaveBeenCalled();
  });

  it("type-ahead on the closed control moves past the selected project, like the open list", () => {
    const utils = setup("proj-b");
    fireEvent.keyDown(utils.trigger, { key: "b" });
    expect(utils.getByRole("listbox")).toBeInTheDocument();
    expect(activeOptionText(utils)).toBe("Beta");
  });

  it("prevents the default of a Space keyup so Firefox doesn't click the trigger", () => {
    const utils = setup("proj-a");
    fireEvent.keyDown(utils.trigger, { key: " " });
    expect(utils.getByRole("listbox")).toBeInTheDocument();
    expect(fireEvent.keyUp(utils.trigger, { key: " " })).toBe(false);
    expect(fireEvent.keyUp(utils.trigger, { key: "a" })).toBe(true);
  });

  it("type-ahead with no match keeps the active option", () => {
    const utils = setup("proj-b");
    fireEvent.keyDown(utils.trigger, { key: "Enter" });
    fireEvent.keyDown(utils.trigger, { key: "z" });
    expect(utils.getByRole("listbox")).toBeInTheDocument();
    expect(activeOptionText(utils)).toBe("Bravo");
  });

  it("type-ahead with no match on the closed control opens on the selected project", () => {
    const utils = setup("proj-c");
    fireEvent.keyDown(utils.trigger, { key: "z" });
    expect(utils.getByRole("listbox")).toBeInTheDocument();
    expect(activeOptionText(utils)).toBe("Beta");
  });

  it("PageUp and PageDown jump to the first and last option", () => {
    const utils = setup("proj-b");
    fireEvent.keyDown(utils.trigger, { key: "Enter" });
    fireEvent.keyDown(utils.trigger, { key: "PageDown" });
    expect(activeOptionText(utils)).toBe("Charlie");
    fireEvent.keyDown(utils.trigger, { key: "PageUp" });
    expect(activeOptionText(utils)).toBe("Alpha");
  });

  it("ArrowUp opens the closed control on the selected project", () => {
    const utils = setup("proj-c");
    fireEvent.keyDown(utils.trigger, { key: "ArrowUp" });
    expect(utils.getByRole("listbox")).toBeInTheDocument();
    expect(activeOptionText(utils)).toBe("Beta");
  });

  it("Home and End open the closed control on the first and last option", () => {
    const utils = setup("proj-b");
    fireEvent.keyDown(utils.trigger, { key: "Home" });
    expect(activeOptionText(utils)).toBe("Alpha");
    fireEvent.keyDown(utils.trigger, { key: "Escape" });
    fireEvent.keyDown(utils.trigger, { key: "End" });
    expect(activeOptionText(utils)).toBe("Charlie");
  });

  it("Tab closes the list without changing the project", () => {
    const utils = setup("proj-a");
    fireEvent.keyDown(utils.trigger, { key: "Enter" });
    fireEvent.keyDown(utils.trigger, { key: "ArrowDown" });
    fireEvent.keyDown(utils.trigger, { key: "Tab" });
    expect(utils.queryByRole("listbox")).toBeNull();
    expect(utils.onProjectChange).not.toHaveBeenCalled();
  });

  it("moving the mouse over an option makes it active", () => {
    const utils = setup("proj-a");
    fireEvent.click(utils.trigger);
    fireEvent.mouseMove(utils.getByRole("option", { name: "Beta" }));
    expect(activeOptionText(utils)).toBe("Beta");
    fireEvent.keyDown(utils.trigger, { key: "Enter" });
    expect(utils.onProjectChange).toHaveBeenCalledWith("proj-c");
  });

  it("focuses the trigger when the list opens and after choosing", () => {
    const utils = setup("proj-a");
    expect(document.activeElement).not.toBe(utils.trigger);
    fireEvent.click(utils.trigger);
    expect(document.activeElement).toBe(utils.trigger);

    const focus = vi.spyOn(utils.trigger, "focus");
    fireEvent.click(utils.getByRole("option", { name: "Bravo" }));
    expect(focus).toHaveBeenCalled();
    expect(document.activeElement).toBe(utils.trigger);
  });

  it("prevents the default of a mousedown on the list so focus stays on the trigger", () => {
    const utils = setup("proj-a");
    fireEvent.click(utils.trigger);
    const listbox = utils.getByRole("listbox");
    expect(fireEvent.mouseDown(listbox)).toBe(false);
    expect(fireEvent.mouseDown(utils.getByRole("option", { name: "Bravo" }))).toBe(false);
  });

  it("a mousedown inside the list does not close it", () => {
    const utils = setup("proj-a");
    fireEvent.click(utils.trigger);
    fireEvent.mouseDown(utils.getByRole("listbox"));
    fireEvent.mouseDown(utils.getByRole("option", { name: "Beta" }));
    expect(utils.getByRole("listbox")).toBeInTheDocument();
  });

  it("closes when focus leaves the component", () => {
    const outside = document.createElement("button");
    document.body.appendChild(outside);
    try {
      const utils = setup("proj-a");
      fireEvent.click(utils.trigger);
      fireEvent.blur(utils.trigger, { relatedTarget: utils.getByRole("listbox") });
      expect(utils.getByRole("listbox")).toBeInTheDocument();
      fireEvent.blur(utils.trigger, { relatedTarget: outside });
      expect(utils.queryByRole("listbox")).toBeNull();
      expect(utils.onProjectChange).not.toHaveBeenCalled();
    } finally {
      outside.remove();
    }
  });

  it("sets aria-controls only while the list is open", () => {
    const utils = setup("proj-a");
    expect(utils.trigger).not.toHaveAttribute("aria-controls");
    fireEvent.click(utils.trigger);
    expect(utils.trigger).toHaveAttribute("aria-controls", utils.getByRole("listbox").id);
    fireEvent.keyDown(utils.trigger, { key: "Escape" });
    expect(utils.trigger).not.toHaveAttribute("aria-controls");
  });

  it("type-ahead on the closed control opens the list on the match", () => {
    const utils = setup("proj-a");
    fireEvent.keyDown(utils.trigger, { key: "c" });
    expect(utils.getByRole("listbox")).toBeInTheDocument();
    expect(activeOptionText(utils)).toBe("Charlie");
    expect(utils.onProjectChange).not.toHaveBeenCalled();
  });

  it("closes when clicking outside", () => {
    const utils = setup("proj-a");
    fireEvent.click(utils.trigger);
    expect(utils.getByRole("listbox")).toBeInTheDocument();
    fireEvent.mouseDown(document.body);
    expect(utils.queryByRole("listbox")).toBeNull();
    expect(utils.onProjectChange).not.toHaveBeenCalled();
  });

  it("toggles closed when the control is clicked again", () => {
    const utils = setup("proj-a");
    fireEvent.click(utils.trigger);
    fireEvent.click(utils.trigger);
    expect(utils.queryByRole("listbox")).toBeNull();
  });
});

describe("ProjectSelector project id validation", () => {
  it("auto-redirects to first project when selectedProjectId is invalid", () => {
    const onProjectChange = vi.fn();
    render(
      <ProjectSelector selectedProjectId="nonexistent" onProjectChange={onProjectChange} />,
    );

    expect(onProjectChange).toHaveBeenCalledWith("proj-a");
  });

  it("disables the control when there are no projects, so no empty list opens", () => {
    withProjects([]);
    const utils = setup(null);
    expect(utils.trigger).toBeDisabled();
    fireEvent.click(utils.trigger);
    fireEvent.keyDown(utils.trigger, { key: "ArrowDown" });
    expect(utils.queryByRole("listbox")).toBeNull();
    expect(utils.onProjectChange).not.toHaveBeenCalled();
  });

  it("shows a loading placeholder while projects load", () => {
    mockUseProjects.mockReturnValue({ projects: [], loading: true, error: null });
    const { getByText, queryByTestId } = render(
      <ProjectSelector selectedProjectId={null} onProjectChange={vi.fn()} />,
    );
    expect(getByText("Loading projects…")).toBeInTheDocument();
    expect(queryByTestId("project-selector")).toBeNull();
  });
});
