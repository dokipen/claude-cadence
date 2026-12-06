import { useCallback, useEffect, useId, useLayoutEffect, useRef, useState } from "react";
import { Check, ChevronDown } from "lucide-react";
import { useProjects } from "../hooks/useProjects";
import styles from "../styles/layout.module.css";

interface ProjectSelectorProps {
  selectedProjectId: string | null;
  onProjectChange: (projectId: string) => void;
}

/** Gap between the control and the list, in px (matches `.projectSelectorList` top offset). */
const LIST_GAP = 4;
/** Space kept free between the list and the bottom of the viewport, in px. */
const VIEWPORT_MARGIN = 8;
/** Type-ahead keystrokes closer together than this extend the search string. */
const TYPEAHEAD_RESET_MS = 500;

/**
 * Project picker in the header.
 *
 * A select-only combobox (WAI-ARIA APG pattern) instead of a native `<select>`:
 * the macOS native popup places the selected option over the control, so with
 * the control in the header most of the list opened above the viewport (ticket 849).
 * This list always opens below the control and only scrolls when it doesn't fit.
 */
export function ProjectSelector({
  selectedProjectId,
  onProjectChange,
}: ProjectSelectorProps) {
  const { projects, loading } = useProjects();
  const [open, setOpen] = useState(false);
  const [activeIndex, setActiveIndex] = useState(-1);
  const [maxHeight, setMaxHeight] = useState<number | null>(null);
  const rootRef = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const typeahead = useRef({ text: "", time: 0 });
  const baseId = useId();
  const listId = `${baseId}-list`;
  const optionId = (index: number) => `${baseId}-opt-${index}`;

  // If the URL has an invalid project ID, redirect to first valid project
  useEffect(() => {
    if (projects.length === 0) return;
    if (!selectedProjectId || !projects.some((p) => p.id === selectedProjectId)) {
      onProjectChange(projects[0].id);
    }
  }, [projects, selectedProjectId, onProjectChange]);

  const selectedIndex = projects.findIndex((p) => p.id === selectedProjectId);
  const selectedProject = selectedIndex >= 0 ? projects[selectedIndex] : null;

  const openList = (index: number) => {
    const trigger = triggerRef.current;
    if (trigger) {
      const below = window.innerHeight - trigger.getBoundingClientRect().bottom;
      setMaxHeight(Math.max(0, Math.floor(below - LIST_GAP - VIEWPORT_MARGIN)));
    }
    setActiveIndex(index);
    setOpen(true);
  };

  const close = useCallback(() => {
    setOpen(false);
    typeahead.current = { text: "", time: 0 };
  }, []);

  const choose = (index: number) => {
    const project = projects[index];
    close();
    triggerRef.current?.focus();
    // Defense in depth: only ids from the loaded projects list reach the router.
    if (!project || !projects.some((p) => p.id === project.id)) return;
    if (project.id === selectedProjectId) return;
    onProjectChange(project.id);
  };

  // Close on a pointer press outside the control and its list.
  useEffect(() => {
    if (!open) return;
    const onPointerDown = (e: MouseEvent) => {
      if (rootRef.current && !rootRef.current.contains(e.target as Node)) close();
    };
    document.addEventListener("mousedown", onPointerDown);
    return () => document.removeEventListener("mousedown", onPointerDown);
  }, [open, close]);

  // Keep the highlighted option visible when the list scrolls.
  useLayoutEffect(() => {
    if (!open || activeIndex < 0) return;
    const el = document.getElementById(`${baseId}-opt-${activeIndex}`);
    el?.scrollIntoView?.({ block: "nearest" });
  }, [open, activeIndex, baseId]);

  /** Index of the next project whose name starts with the typed text, or -1. */
  const findTypeahead = (key: string, from: number): number => {
    const now = Date.now();
    const state = typeahead.current;
    const text = now - state.time > TYPEAHEAD_RESET_MS ? key : state.text + key;
    typeahead.current = { text, time: now };
    const needle = text.toLowerCase();
    // Repeating one letter cycles through the names starting with it.
    const cycling = needle.length > 1 && [...needle].every((c) => c === needle[0]);
    const search = cycling ? needle[0] : needle;
    const start = cycling || needle.length === 1 ? from + 1 : Math.max(from, 0);
    for (let i = 0; i < projects.length; i++) {
      const index = (start + i) % projects.length;
      if (projects[index].name.toLowerCase().startsWith(search)) return index;
    }
    return -1;
  };

  const onKeyDown = (e: React.KeyboardEvent<HTMLButtonElement>) => {
    if (projects.length === 0) return;
    const last = projects.length - 1;
    const isPrintable = e.key.length === 1 && !e.ctrlKey && !e.metaKey && !e.altKey;
    const typing = Date.now() - typeahead.current.time <= TYPEAHEAD_RESET_MS;

    if (!open) {
      if (["ArrowDown", "ArrowUp", "Enter", " "].includes(e.key)) {
        e.preventDefault();
        openList(Math.max(selectedIndex, 0));
      } else if (e.key === "Home" || e.key === "End") {
        e.preventDefault();
        openList(e.key === "Home" ? 0 : last);
      } else if (isPrintable) {
        e.preventDefault();
        const match = findTypeahead(e.key, Math.max(selectedIndex, 0) - 1);
        openList(match >= 0 ? match : Math.max(selectedIndex, 0));
      }
      return;
    }

    switch (e.key) {
      case "ArrowDown":
        e.preventDefault();
        setActiveIndex((i) => Math.min(i + 1, last));
        return;
      case "ArrowUp":
        e.preventDefault();
        setActiveIndex((i) => Math.max(i - 1, 0));
        return;
      case "Home":
      case "PageUp":
        e.preventDefault();
        setActiveIndex(0);
        return;
      case "End":
      case "PageDown":
        e.preventDefault();
        setActiveIndex(last);
        return;
      case "Enter":
        e.preventDefault();
        choose(activeIndex);
        return;
      case " ":
        e.preventDefault();
        // A space inside a type-ahead string is part of the name being typed.
        if (typing) {
          const match = findTypeahead(" ", activeIndex);
          if (match >= 0) setActiveIndex(match);
        } else {
          choose(activeIndex);
        }
        return;
      case "Escape":
        e.preventDefault();
        close();
        return;
      case "Tab":
        close();
        return;
    }

    if (isPrintable) {
      e.preventDefault();
      const match = findTypeahead(e.key, activeIndex);
      if (match >= 0) setActiveIndex(match);
    }
  };

  if (loading) {
    return <span className={styles.projectLoading}>Loading projects…</span>;
  }

  return (
    <div className={styles.projectSelectorRoot} ref={rootRef}>
      <button
        ref={triggerRef}
        type="button"
        role="combobox"
        className={styles.projectSelector}
        aria-label="Project"
        aria-haspopup="listbox"
        aria-expanded={open}
        aria-controls={listId}
        aria-activedescendant={open && activeIndex >= 0 ? optionId(activeIndex) : undefined}
        data-value={selectedProjectId ?? ""}
        data-testid="project-selector"
        onClick={() => (open ? close() : openList(Math.max(selectedIndex, 0)))}
        onKeyDown={onKeyDown}
      >
        <span className={styles.projectSelectorLabel}>{selectedProject?.name ?? ""}</span>
        <ChevronDown size={14} aria-hidden="true" className={styles.projectSelectorChevron} />
      </button>
      {open && (
        <ul
          id={listId}
          role="listbox"
          aria-label="Projects"
          tabIndex={-1}
          className={styles.projectSelectorList}
          style={maxHeight !== null ? { maxHeight: `${maxHeight}px` } : undefined}
          data-testid="project-selector-list"
        >
          {projects.map((project, index) => {
            const selected = project.id === selectedProjectId;
            return (
              <li
                key={project.id}
                id={optionId(index)}
                role="option"
                aria-selected={selected}
                data-value={project.id}
                data-active={index === activeIndex || undefined}
                className={styles.projectSelectorOption}
                // Keep focus on the combobox so keyboard handling keeps working.
                onMouseDown={(e) => e.preventDefault()}
                onMouseMove={() => index !== activeIndex && setActiveIndex(index)}
                onClick={() => choose(index)}
              >
                <span className={styles.projectSelectorCheck} aria-hidden="true">
                  {selected && <Check size={14} />}
                </span>
                {project.name}
              </li>
            );
          })}
        </ul>
      )}
    </div>
  );
}
