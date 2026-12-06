import type { Page } from "@playwright/test";
import { test, expect } from "./fixtures/auth";

/** Pick a project from the header's custom dropdown (it is not a native select). */
async function selectProject(page: Page, name: string) {
  await page.getByTestId("project-selector").click();
  await page
    .getByTestId("project-selector-list")
    .getByRole("option", { name, exact: true })
    .click();
}

test.describe("kanban board", () => {
  test.beforeEach(async ({ page }) => {
    await page.goto("/projects/e2e-test-project");
    await expect(page.getByTestId("kanban-board")).toBeVisible();
  });

  test("renders four columns", async ({ page }) => {
    await expect(page.getByTestId("column-BACKLOG")).toBeVisible();
    await expect(page.getByTestId("column-REFINED")).toBeVisible();
    await expect(page.getByTestId("column-IN_PROGRESS")).toBeVisible();
    await expect(page.getByTestId("column-CLOSED")).toBeVisible();
  });

  test("tickets appear in correct columns", async ({ page }) => {
    await expect(
      page.getByTestId("column-BACKLOG").getByText("Backlog ticket"),
    ).toBeVisible();
    await expect(
      page.getByTestId("column-REFINED").getByText("Refined ticket"),
    ).toBeVisible();
    await expect(
      page.getByTestId("column-IN_PROGRESS").getByText("In-progress ticket"),
    ).toBeVisible();
    await expect(
      page.getByTestId("column-CLOSED").getByText("Closed ticket"),
    ).toBeVisible();
  });

  test("card shows title", async ({ page }) => {
    const card = page.getByTestId("ticket-card").first();
    await expect(card).toBeVisible();
    await expect(card.getByTestId("card-title")).not.toBeEmpty();
  });

  test("card shows priority badge with correct value", async ({ page }) => {
    const backlogColumn = page.getByTestId("column-BACKLOG");
    const badge = backlogColumn.getByTestId("priority-badge").first();
    await expect(badge).toBeVisible();
    await expect(badge).toHaveText("Low");
    await expect(badge).toHaveAttribute("data-priority", "LOW");
  });

  test("card shows labels", async ({ page }) => {
    const backlogColumn = page.getByTestId("column-BACKLOG");
    await expect(backlogColumn.getByTestId("label-badge")).toHaveText("bug");
  });

  test("card shows assignee", async ({ page }) => {
    const refinedColumn = page.getByTestId("column-REFINED");
    await expect(refinedColumn.getByTestId("assignee")).toBeVisible();
    await expect(refinedColumn.getByTestId("assignee")).toContainText(
      "e2e-tester",
    );
  });

  test("card shows story points", async ({ page }) => {
    const refinedColumn = page.getByTestId("column-REFINED");
    await expect(refinedColumn.getByTestId("story-points")).toHaveText("3");
  });

  test("story points are right-aligned regardless of assignee", async ({ page }) => {
    // Ticket with assignee (REFINED column, ticket #2)
    const withAssignee = page.getByTestId("column-REFINED").getByTestId("ticket-card").first();
    await expect(withAssignee.getByTestId("assignee")).toBeVisible();
    const actionsWithAssignee = withAssignee.locator('[class*="cardActions"]');
    const footerWithAssignee = withAssignee.locator('[class*="cardFooter"]');
    const actionsBoxWith = await actionsWithAssignee.boundingBox();
    const footerBoxWith = await footerWithAssignee.boundingBox();
    expect(actionsBoxWith).toBeTruthy();
    expect(footerBoxWith).toBeTruthy();
    // cardActions right edge should align with cardFooter right edge
    const rightEdgeWith = actionsBoxWith!.x + actionsBoxWith!.width;
    const footerRightWith = footerBoxWith!.x + footerBoxWith!.width;
    expect(rightEdgeWith).toBeCloseTo(footerRightWith, 0);

    // Ticket without assignee (CLOSED column, ticket #4 has story points but no assignee)
    const withoutAssignee = page.getByTestId("column-CLOSED").getByTestId("ticket-card").first();
    await expect(withoutAssignee.getByTestId("assignee")).not.toBeVisible();
    const actionsWithout = withoutAssignee.locator('[class*="cardActions"]');
    const footerWithout = withoutAssignee.locator('[class*="cardFooter"]');
    const actionsBoxWithout = await actionsWithout.boundingBox();
    const footerBoxWithout = await footerWithout.boundingBox();
    expect(actionsBoxWithout).toBeTruthy();
    expect(footerBoxWithout).toBeTruthy();
    // cardActions right edge should align with cardFooter right edge (right-justified)
    const rightEdgeWithout = actionsBoxWithout!.x + actionsBoxWithout!.width;
    const footerRightWithout = footerBoxWithout!.x + footerBoxWithout!.width;
    expect(rightEdgeWithout).toBeCloseTo(footerRightWithout, 0);
  });

  test("card shows blocked badge when blocker is open", async ({ page }) => {
    const refinedColumn = page.getByTestId("column-REFINED");
    const refinedCard = refinedColumn.getByTestId("ticket-card").filter({ hasText: "Refined ticket" });
    await expect(refinedCard.getByTestId("blocked-badge")).toBeVisible();
    await expect(refinedCard.getByTestId("blocked-badge")).toHaveText("Blocked");
  });

  test("card hides blocked badge when all blockers are closed", async ({ page }) => {
    const backlogColumn = page.getByTestId("column-BACKLOG");
    // Backlog ticket is blocked only by a closed ticket — no badge should appear
    const backlogCard = backlogColumn.getByTestId("ticket-card").filter({ hasText: "Backlog ticket" });
    await expect(backlogCard.getByTestId("blocked-badge")).not.toBeAttached();
  });

  test("column header shows ticket count", async ({ page }) => {
    await expect(page.getByTestId("count-BACKLOG")).toHaveText("2");
    await expect(page.getByTestId("count-REFINED")).toHaveText("1");
    await expect(page.getByTestId("count-IN_PROGRESS")).toHaveText("1");
    await expect(page.getByTestId("count-CLOSED")).toHaveText("1");
  });

  test("ticket with only closed blockers does not show blocked badge", async ({ page }) => {
    // The backlog ticket is blocked only by the closed ticket — badge should not appear
    const backlogCard = page.getByTestId("column-BACKLOG").getByTestId("ticket-card").first();
    await expect(backlogCard.getByTestId("blocked-badge")).not.toBeAttached();
  });

  test("empty column shows empty state message", async ({ page }) => {
    // Switch to the second project which has only a BACKLOG ticket
    await selectProject(page, "E2E Empty Project");

    await expect(page.getByTestId("count-BACKLOG")).toHaveText("1");
    await expect(page.getByTestId("empty-REFINED")).toBeVisible();
    await expect(page.getByTestId("empty-REFINED")).toHaveText("No tickets");
    await expect(page.getByTestId("empty-IN_PROGRESS")).toBeVisible();
    await expect(page.getByTestId("empty-CLOSED")).toBeVisible();
  });
});

test.describe("project selector", () => {
  test("project selector is visible", async ({ page }) => {
    await page.goto("/projects/e2e-test-project");
    await expect(page.getByTestId("project-selector")).toBeVisible();
  });

  test("default project is auto-selected on first visit", async ({ page }) => {
    // Navigating to / should redirect to /projects/:firstProjectId
    await page.goto("/");
    await page.waitForURL(/\/projects\//);
    const selector = page.getByTestId("project-selector");
    await expect(selector).toBeVisible();
    // "E2E Empty Project" sorts first alphabetically
    await expect(selector).toContainText("E2E Empty Project");
    await expect(page).toHaveURL(/\/projects\/e2e-test-project-2/);
  });

  test("switching projects updates board", async ({ page }) => {
    await page.goto("/projects/e2e-test-project");
    await expect(page.getByTestId("kanban-board")).toBeVisible();

    // Verify first project tickets are visible
    await expect(
      page.getByTestId("column-BACKLOG").getByText("Backlog ticket"),
    ).toBeVisible();

    // Switch to second project
    await selectProject(page, "E2E Empty Project");

    // Second project ticket visible, first project ticket gone
    await expect(
      page.getByTestId("column-BACKLOG").getByText("Other project ticket"),
    ).toBeVisible();
    await expect(
      page.getByTestId("column-BACKLOG").getByText("Backlog ticket"),
    ).not.toBeVisible();
  });

  test("dropdown opens below the control and fits in the viewport", async ({ page }) => {
    // Open with "E2E Test Project" selected, the last of the two seeded projects
    // alphabetically: the case where the native macOS popup opened upward (ticket 849).
    await page.goto("/projects/e2e-test-project");
    const selector = page.getByTestId("project-selector");
    await expect(selector).toBeVisible();
    await selector.click();

    const list = page.getByTestId("project-selector-list");
    await expect(list).toBeVisible();
    const trigger = (await selector.boundingBox())!;
    const box = (await list.boundingBox())!;
    expect(box.y).toBeGreaterThanOrEqual(trigger.y + trigger.height);
    expect(box.y + box.height).toBeLessThanOrEqual(page.viewportSize()!.height);
    // No scrolling needed for a normal number of projects.
    const scrolls = await list.evaluate((el) => el.scrollHeight > el.clientHeight);
    expect(scrolls).toBe(false);
    await expect(list.getByRole("option", { selected: true })).toHaveCount(1);

    // Keyboard: Escape closes without switching.
    await page.keyboard.press("Escape");
    await expect(list).not.toBeVisible();
    await expect(page).toHaveURL(/\/projects\/e2e-test-project$/);

    // Keyboard: ArrowDown opens on the selected (last) project, ArrowUp moves to
    // "E2E Empty Project", Enter switches to it.
    await selector.focus();
    await page.keyboard.press("ArrowDown");
    await expect(list).toBeVisible();
    await page.keyboard.press("ArrowUp");
    await page.keyboard.press("Enter");
    await expect(list).not.toBeVisible();
    await expect(page).toHaveURL(/\/projects\/e2e-test-project-2/);
  });

  test("dropdown on a short viewport opens below the control and scrolls inside", async ({ page }) => {
    await page.goto("/projects/e2e-test-project");
    const selector = page.getByTestId("project-selector");
    await expect(selector).toBeVisible();
    const before = (await selector.boundingBox())!;
    // Leave about 50px below the control (after the 4px gap and 8px margin):
    // less than the two seeded options need.
    const width = page.viewportSize()!.width;
    const height = Math.ceil(before.y + before.height) + 4 + 8 + 50;
    await page.setViewportSize({ width, height });

    await selector.click();
    const list = page.getByTestId("project-selector-list");
    await expect(list).toBeVisible();
    const trigger = (await selector.boundingBox())!;
    const box = (await list.boundingBox())!;
    expect(box.y).toBeGreaterThanOrEqual(trigger.y + trigger.height);
    expect(box.y + box.height).toBeLessThanOrEqual(height);
    // Two seeded options (about 30px each plus list padding) don't fit in the
    // ~50px left, so the list must scroll.
    const scrolls = await list.evaluate((el) => el.scrollHeight > el.clientHeight);
    expect(scrolls).toBe(true);

    // The list's visible area: its box minus the borders.
    const visible = await list.evaluate((el) => {
      const r = el.getBoundingClientRect();
      return { top: r.top + el.clientTop, bottom: r.top + el.clientTop + el.clientHeight };
    });
    const inside = async (name: string) => {
      const opt = (await list.getByRole("option", { name, exact: true }).boundingBox())!;
      return opt.y >= visible.top - 0.5 && opt.y + opt.height <= visible.bottom + 0.5;
    };

    // On open, the selected (last) option is scrolled into the visible area.
    expect(await inside("E2E Test Project")).toBe(true);
    expect(await inside("E2E Empty Project")).toBe(false);
    const openScrollTop = await list.evaluate((el) => el.scrollTop);
    expect(openScrollTop).toBeGreaterThan(0);

    // The first option is reachable by scrolling the list itself.
    await list.getByRole("option", { name: "E2E Empty Project", exact: true }).scrollIntoViewIfNeeded();
    expect(await inside("E2E Empty Project")).toBe(true);
    // (scrollIntoView may leave the list's top padding above it, so not exactly 0.)
    expect(await list.evaluate((el) => el.scrollTop)).toBeLessThan(openScrollTop);
  });

  test("invalid project ID in URL redirects to valid project", async ({
    page,
  }) => {
    await page.goto("/projects/nonexistent-id");
    await expect(page.getByTestId("kanban-board")).toBeVisible();

    // Should fall back to first valid project alphabetically ("E2E Empty Project" = e2e-test-project-2)
    const selector = page.getByTestId("project-selector");
    await expect(selector).toHaveAttribute("data-value", "e2e-test-project-2");
    await expect(page).toHaveURL(/\/projects\/e2e-test-project-2/);
  });

  test("project selection persists across reload", async ({ page }) => {
    await page.goto("/projects/e2e-test-project");
    await expect(page.getByTestId("kanban-board")).toBeVisible();

    // Switch to second project
    await selectProject(page, "E2E Empty Project");
    await expect(
      page.getByTestId("column-BACKLOG").getByText("Other project ticket"),
    ).toBeVisible();

    // URL should now point to the second project
    await expect(page).toHaveURL(/\/projects\/e2e-test-project-2/);

    // Reload and verify second project is still selected via URL
    await page.reload();
    await expect(page.getByTestId("kanban-board")).toBeVisible();
    await expect(page).toHaveURL(/\/projects\/e2e-test-project-2/);
    await expect(
      page.getByTestId("column-BACKLOG").getByText("Other project ticket"),
    ).toBeVisible();
  });
});
