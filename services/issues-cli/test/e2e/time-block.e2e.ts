import { describe, it, expect, beforeAll, afterAll } from "vitest";
import { setupTestSuite, type TestSuite, TEST_PROJECT_ID } from "./helpers.js";

describe("Time-based blocks", () => {
  let suite: TestSuite;
  let blockedId: string;
  let freeId: string;

  beforeAll(async () => {
    suite = await setupTestSuite();
  });

  afterAll(() => {
    suite?.cleanup();
  });

  async function createTicket(title: string): Promise<string> {
    const result = await suite.cli("ticket", "create", "--project", TEST_PROJECT_ID, "--title", title);
    expect(result.exitCode).toBe(0);
    const match = result.stdout.match(new RegExp(`#(\\S+)\\s+${title}`));
    expect(match).toBeTruthy();
    return match![1];
  }

  async function getJson(id: string) {
    const result = await suite.cli("ticket", "get", id, "--json");
    expect(result.exitCode).toBe(0);
    return JSON.parse(result.stdout);
  }

  it("should create tickets", async () => {
    blockedId = await createTicket("Time blocked ticket");
    freeId = await createTicket("Free ticket");
  });

  it("should set a winter time block (EST, UTC-5)", async () => {
    const result = await suite.cli(
      "ticket", "block", blockedId,
      "--until", "2030-01-15 10:00 ET",
      "--reason", "waiting on review",
      "--json",
    );
    expect(result.exitCode).toBe(0);
    expect(result.stderr).toBe("");
    const parsed = JSON.parse(result.stdout);
    expect(new Date(parsed.blockedUntil).toISOString()).toBe("2030-01-15T15:00:00.000Z");
  });

  it("should expose the time block fields on ticket get --json", async () => {
    const t = await getJson(blockedId);
    expect(new Date(t.blockedUntil).toISOString()).toBe("2030-01-15T15:00:00.000Z");
    expect(t.blockedUntilZone).toBe("America/New_York");
    expect(t.blockedUntilReason).toBe("waiting on review");
    expect(t.isTimeBlocked).toBe(true);
    expect(t.isBlocked).toBe(true);
  });

  it("should apply the summer offset (EDT, UTC-4) when replacing the block", async () => {
    const result = await suite.cli(
      "ticket", "block", blockedId,
      "--until", "2030-07-15 10:00 ET",
      "--reason", "waiting on review",
      "--json",
    );
    expect(result.exitCode).toBe(0);
    const t = await getJson(blockedId);
    expect(new Date(t.blockedUntil).toISOString()).toBe("2030-07-15T14:00:00.000Z");
    expect(t.blockedUntilZone).toBe("America/New_York");
    expect(t.isTimeBlocked).toBe(true);
  });

  it("should include time block fields in ticket list --json", async () => {
    const result = await suite.cli("ticket", "list", "--project", TEST_PROJECT_ID, "--json");
    expect(result.exitCode).toBe(0);
    const parsed = JSON.parse(result.stdout);
    const tickets: Array<Record<string, unknown>> = parsed.edges.map((e: { node: Record<string, unknown> }) => e.node);
    const blocked = tickets.find((t) => t.id === blockedId);
    expect(blocked).toBeTruthy();
    expect(new Date(blocked!.blockedUntil as string).toISOString()).toBe("2030-07-15T14:00:00.000Z");
    expect(blocked!.blockedUntilZone).toBe("America/New_York");
    expect(blocked!.blockedUntilReason).toBe("waiting on review");
    expect(blocked!.isTimeBlocked).toBe(true);
    expect(blocked!.isBlocked).toBe(true);
    const free = tickets.find((t) => t.id === freeId);
    expect(free).toBeTruthy();
    expect(free!.blockedUntil).toBeNull();
    expect(free!.isBlocked).toBe(false);
  });

  it("should list only the time-blocked ticket with --blocked", async () => {
    const result = await suite.cli("ticket", "list", "--project", TEST_PROJECT_ID, "--blocked");
    expect(result.exitCode).toBe(0);
    expect(result.stdout).toContain("Time blocked ticket");
    expect(result.stdout).not.toContain("Free ticket");
  });

  it("should show 'Blocked until' in ticket view", async () => {
    const result = await suite.cli("ticket", "view", blockedId);
    expect(result.exitCode).toBe(0);
    expect(result.stdout).toContain("Blocked until");
    expect(result.stdout).toContain("waiting on review");
  });

  it("should refuse transition to IN_PROGRESS while time-blocked", async () => {
    const refined = await suite.cli("ticket", "transition", blockedId, "--to", "REFINED");
    expect(refined.exitCode).toBe(0);
    const result = await suite.cli("ticket", "transition", blockedId, "--to", "IN_PROGRESS");
    expect(result.exitCode).toBe(1);
    expect(result.stdout + result.stderr).toContain("blocked until");
  });

  it("should reject a time with no zone", async () => {
    const result = await suite.cli("ticket", "block", blockedId, "--until", "2030-01-15 10:00");
    expect(result.exitCode).not.toBe(0);
    expect(result.stdout + result.stderr).toMatch(/zone/i);
  });

  it("should reject a nonexistent DST-gap time", async () => {
    const result = await suite.cli("ticket", "block", blockedId, "--until", "2030-03-10 02:30 America/New_York");
    expect(result.exitCode).not.toBe(0);
    expect(result.stdout + result.stderr).toMatch(/exist|gap|DST|daylight/i);
  });

  it("should reject a time in the past", async () => {
    const result = await suite.cli("ticket", "block", blockedId, "--until", "2020-01-15 10:00 ET");
    expect(result.exitCode).not.toBe(0);
    expect(result.stdout + result.stderr).toMatch(/future|past/i);
  });

  it("should keep the existing block after rejected input", async () => {
    const t = await getJson(blockedId);
    expect(new Date(t.blockedUntil).toISOString()).toBe("2030-07-15T14:00:00.000Z");
  });

  it("should clear the time block with --clear", async () => {
    const result = await suite.cli("ticket", "block", blockedId, "--clear");
    expect(result.exitCode).toBe(0);
    const t = await getJson(blockedId);
    expect(t.blockedUntil).toBeNull();
    expect(t.blockedUntilZone).toBeNull();
    expect(t.blockedUntilReason).toBeNull();
    expect(t.isTimeBlocked).toBe(false);
    expect(t.isBlocked).toBe(false);
  });

  it("should record set and clear comments", async () => {
    const t = await getJson(blockedId);
    const bodies: string[] = t.comments.map((c: { body: string }) => c.body);
    expect(bodies.some((b) => b.includes("Time block set:"))).toBe(true);
    expect(bodies.some((b) => b.includes("Time block cleared"))).toBe(true);
  });
});
