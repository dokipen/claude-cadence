import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { Command } from "commander";

// Strip colors so stderr can be compared as plain text.
vi.mock("chalk", () => {
  const id = (s: string) => s;
  const c = Object.assign(id, { red: id, yellow: id, dim: id, bold: id, green: id, cyan: id });
  return { default: c };
});

// Silence the spinner; it would otherwise write to stderr.
vi.mock("ora", () => ({
  default: () => {
    const spinner = { start: () => spinner, stop: () => spinner, fail: () => spinner, succeed: () => spinner };
    return spinner;
  },
}));

const { registerTicketCommand } = await import("./ticket.js");

class ExitCalled extends Error {}

describe("ticket list on a network failure", () => {
  beforeEach(() => {
    vi.stubEnv("ISSUES_API_URL", "https://issues.example/graphql");
    vi.stubEnv("ISSUES_AUTH_TOKEN", "test-token");
  });

  afterEach(() => {
    vi.unstubAllEnvs();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("prints the socket-level cause from fetch", async () => {
    const fetchMock = vi.fn().mockRejectedValue(
      Object.assign(new TypeError("fetch failed"), {
        cause: { code: "EHOSTUNREACH", address: "192.168.86.28", port: 443 },
      }),
    );
    vi.stubGlobal("fetch", fetchMock);
    const stderr = vi.spyOn(console, "error").mockImplementation(() => {});
    vi.spyOn(process, "exit").mockImplementation(() => {
      throw new ExitCalled();
    });

    const program = new Command().exitOverride();
    registerTicketCommand(program);
    await expect(
      program.parseAsync(["ticket", "list", "--project", "c" + "a".repeat(24)], { from: "user" }),
    ).rejects.toBeInstanceOf(ExitCalled);

    expect(fetchMock).toHaveBeenCalled();
    const output = stderr.mock.calls.map((args) => args.join(" ")).join("\n");
    expect(output).toContain("fetch failed (EHOSTUNREACH 192.168.86.28:443)");
  });
});
