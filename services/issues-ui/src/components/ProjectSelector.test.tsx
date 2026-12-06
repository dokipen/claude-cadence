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

beforeEach(() => {
  vi.restoreAllMocks();
  mockUseProjects.mockReturnValue({
    projects: PROJECTS,
    loading: false,
    error: null,
  });
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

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
    vi.spyOn(utils.trigger, "getBoundingClientRect").mockReturnValue({
      top: 10, bottom: 40, left: 0, right: 100, width: 100, height: 30, x: 0, y: 10, toJSON: () => ({}),
    } as DOMRect);
    Object.defineProperty(window, "innerHeight", { value: 500, configurable: true });
    fireEvent.click(utils.trigger);
    const listbox = utils.getByRole("listbox");
    // 500 - 40 (control bottom) - 4 (gap) - 8 (margin)
    expect(listbox.style.maxHeight).toBe("448px");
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

  it("supports type-ahead, cycling through matches and multi-letter prefixes", () => {
    vi.useFakeTimers();
    const utils = setup("proj-a");
    fireEvent.keyDown(utils.trigger, { key: "Enter" });

    fireEvent.keyDown(utils.trigger, { key: "b" });
    expect(activeOptionText(utils)).toBe("Bravo");
    fireEvent.keyDown(utils.trigger, { key: "b" }); // same letter again: next match
    expect(activeOptionText(utils)).toBe("Beta");

    act(() => { vi.advanceTimersByTime(1000); });
    fireEvent.keyDown(utils.trigger, { key: "c" });
    expect(activeOptionText(utils)).toBe("Charlie");

    act(() => { vi.advanceTimersByTime(1000); });
    fireEvent.keyDown(utils.trigger, { key: "b" });
    fireEvent.keyDown(utils.trigger, { key: "e" });
    expect(activeOptionText(utils)).toBe("Beta");

    fireEvent.keyDown(utils.trigger, { key: "Enter" });
    expect(utils.onProjectChange).toHaveBeenCalledWith("proj-c");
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

  it("only offers ids from the projects list", () => {
    const utils = setup("proj-a");
    fireEvent.click(utils.trigger);
    for (const option of utils.getAllByRole("option")) {
      expect(PROJECTS.some((p) => option.getAttribute("data-value") === p.id)).toBe(true);
    }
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
