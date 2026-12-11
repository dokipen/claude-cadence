import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { Command } from "commander";

vi.mock("chalk", () => {
  const id = (s: string) => s;
  const c = Object.assign(id, { red: id, yellow: id, dim: id, bold: id, green: id, cyan: id, magenta: id });
  return { default: c };
});

vi.mock("ora", () => ({
  default: () => {
    const spinner = { start: () => spinner, stop: () => spinner, fail: () => spinner, succeed: () => spinner };
    return spinner;
  },
}));

const { registerTicketCommand } = await import("./ticket.js");

const CUID = "c" + "a".repeat(24);

function program(): Command {
  const p = new Command().exitOverride();
  registerTicketCommand(p);
  return p;
}

describe("ticket block", () => {
  let fetchMock: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    vi.stubEnv("ISSUES_API_URL", "https://issues.example/graphql");
    vi.stubEnv("ISSUES_AUTH_TOKEN", "test-token");
    fetchMock = vi.fn();
    vi.stubGlobal("fetch", fetchMock);
  });

  afterEach(() => {
    process.exitCode = undefined;
    vi.unstubAllEnvs();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it.each([
    [[], "One of --until <time> or --clear is required."],
    [["--until", "2026-12-10 10:00 ET", "--clear"], "Use either --until or --clear, not both."],
    [["--clear", "--reason", "x"], "--reason applies only with --until."],
  ])("rejects %j without calling the API", async (args, message) => {
    const stderr = vi.spyOn(console, "error").mockImplementation(() => {});
    await program().parseAsync(["ticket", "block", CUID, ...args], { from: "user" });
    expect(process.exitCode).toBe(1);
    expect(stderr.mock.calls.map((a) => a.join(" ")).join("\n")).toContain(message);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("sends the raw --until string and reason to setTicketBlockedUntil", async () => {
    fetchMock.mockResolvedValue(
      new Response(
        JSON.stringify({
          data: {
            setTicketBlockedUntil: {
              id: CUID,
              number: 868,
              title: "t",
              state: "REFINED",
              blockedUntil: "2099-12-10T15:00:00.000Z",
              blockedUntilZone: "America/New_York",
              blockedUntilReason: "waiting",
              isTimeBlocked: true,
              isBlocked: true,
            },
          },
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );
    const stdout = vi.spyOn(console, "log").mockImplementation(() => {});
    await program().parseAsync(
      ["ticket", "block", CUID, "--until", "2099-12-10 10:00 America/New_York", "--reason", "waiting", "--json"],
      { from: "user" },
    );
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const body = JSON.parse(String((fetchMock.mock.calls[0][1] as RequestInit).body));
    expect(body.query).toContain("setTicketBlockedUntil");
    expect(body.variables).toEqual({ id: CUID, until: "2099-12-10 10:00 America/New_York", reason: "waiting" });
    expect(JSON.parse(String(stdout.mock.calls[0][0])).isTimeBlocked).toBe(true);
  });

  it("calls clearTicketBlockedUntil for --clear", async () => {
    fetchMock.mockResolvedValue(
      new Response(
        JSON.stringify({
          data: {
            clearTicketBlockedUntil: {
              id: CUID, number: 868, title: "t", state: "REFINED",
              blockedUntil: null, blockedUntilZone: null, blockedUntilReason: null, isTimeBlocked: false, isBlocked: false,
            },
          },
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );
    const stdout = vi.spyOn(console, "log").mockImplementation(() => {});
    await program().parseAsync(["ticket", "block", CUID, "--clear"], { from: "user" });
    const body = JSON.parse(String((fetchMock.mock.calls[0][1] as RequestInit).body));
    expect(body.query).toContain("clearTicketBlockedUntil");
    expect(body.variables).toEqual({ id: CUID });
    expect(stdout.mock.calls.map((a) => a.join(" ")).join("\n")).toContain("#868 time block cleared");
  });
});
