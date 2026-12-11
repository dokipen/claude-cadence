import { describe, it, expect, vi, beforeEach } from "vitest";

const mockRequest = vi.fn();
vi.mock("graphql-request", () => {
  class MockGraphQLClient {
    request = mockRequest;
    constructor() {}
  }
  return {
    GraphQLClient: MockGraphQLClient,
    gql: (strings: TemplateStringsArray) => strings.join(""),
  };
});

vi.mock("../config.js", () => ({
  resolveApiUrl: () => ({ url: "http://localhost:4000/graphql", source: "default" }),
  getAuthToken: () => "test-token",
  getDefaultProjectId: () => "proj-default",
  getDefaultProjectName: () => undefined,
  setResolvedProjectId: vi.fn(),
}));

vi.mock("../projects.js", () => ({
  resolveProjectName: vi.fn(async () => "proj-resolved"),
}));

const { ticketBlockAdd, ticketBlockClear, ticketBlockRemove, ticketBlockUntil } = await import("./blocks.js");
const { resolveProjectName } = await import("../projects.js");

function text(result: { content: Array<{ type: string; text?: string }> }): string {
  return result.content[0].text ?? "";
}

describe("ticketBlockAdd", () => {
  beforeEach(() => {
    vi.resetAllMocks();
    vi.mocked(resolveProjectName).mockResolvedValue("proj-resolved");
  });

  it("passes CUIDs straight through and returns the updated ticket", async () => {
    mockRequest.mockResolvedValue({ addBlockRelation: { id: "b", blockedBy: [{ id: "a" }], blocks: [] } });

    const result = await ticketBlockAdd({ blockerId: "a", blockedId: "b" });

    expect(mockRequest).toHaveBeenCalledTimes(1);
    expect(mockRequest.mock.calls[0][1]).toEqual({ blockerId: "a", blockedId: "b" });
    expect(result.isError).toBeUndefined();
    expect(JSON.parse(text(result)).blockedBy).toEqual([{ id: "a" }]);
  });

  it("resolves ticket numbers using the default project", async () => {
    mockRequest
      .mockResolvedValueOnce({ ticketByNumber: { id: "id-147" } })
      .mockResolvedValueOnce({ ticketByNumber: { id: "id-148" } })
      .mockResolvedValueOnce({ addBlockRelation: { id: "id-148" } });

    await ticketBlockAdd({ blockerNumber: 147, blockedNumber: "148" });

    expect(mockRequest.mock.calls[0][1]).toEqual({ projectId: "proj-default", number: 147 });
    expect(mockRequest.mock.calls[1][1]).toEqual({ projectId: "proj-default", number: 148 });
    expect(mockRequest.mock.calls[2][1]).toEqual({ blockerId: "id-147", blockedId: "id-148" });
  });

  it("returns a clear error when a ticket number is not found", async () => {
    mockRequest.mockResolvedValueOnce({ ticketByNumber: null });

    const result = await ticketBlockAdd({ blockerNumber: 999, blockedId: "b" });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("Blocker ticket #999 not found");
    expect(mockRequest).toHaveBeenCalledTimes(1);
  });

  it("errors when neither id nor number is given", async () => {
    const result = await ticketBlockAdd({ blockedId: "b" });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("blockerId or blockerNumber is required");
    expect(mockRequest).not.toHaveBeenCalled();
  });

  it("errors when both id and number are given", async () => {
    const result = await ticketBlockAdd({ blockerId: "a", blockerNumber: 1, blockedId: "b" });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("not both");
  });

  it("errors on a non-integer number", async () => {
    const result = await ticketBlockAdd({ blockerNumber: "abc", blockedId: "b" });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("must be an integer");
  });

  it("surfaces API errors", async () => {
    mockRequest.mockRejectedValue(new Error("A ticket cannot block itself"));

    const result = await ticketBlockAdd({ blockerId: "a", blockedId: "a" });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("A ticket cannot block itself");
  });

  it("returns a clear error when the blocked ticket number is not found", async () => {
    mockRequest.mockResolvedValueOnce({ ticketByNumber: null });

    const result = await ticketBlockAdd({ blockerId: "a", blockedNumber: 998 });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("Blocked ticket #998 not found");
  });

  it("errors when the blocked side has neither id nor number", async () => {
    const result = await ticketBlockAdd({ blockerId: "a" });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("blockedId or blockedNumber is required");
    expect(mockRequest).not.toHaveBeenCalled();
  });

  it("errors when the blocked side has both id and number", async () => {
    const result = await ticketBlockAdd({ blockerId: "a", blockedId: "b", blockedNumber: 2 });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("blockedId OR blockedNumber");
    expect(mockRequest).not.toHaveBeenCalled();
  });

  it("rejects floats without calling the API", async () => {
    const result = await ticketBlockAdd({ blockerNumber: 1.5, blockedId: "b" });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("must be an integer");
    expect(mockRequest).not.toHaveBeenCalled();
  });

  it("rejects an empty id without calling the API", async () => {
    const result = await ticketBlockAdd({ blockerId: "", blockedId: "b" });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("blockerId must be a non-empty string");
    expect(mockRequest).not.toHaveBeenCalled();
  });

  it("uses an explicit projectId over the default", async () => {
    mockRequest
      .mockResolvedValueOnce({ ticketByNumber: { id: "x" } })
      .mockResolvedValueOnce({ addBlockRelation: {} });

    await ticketBlockAdd({ blockerNumber: 1, blockedId: "b", projectId: "proj-explicit" });

    expect(mockRequest.mock.calls[0][1]).toEqual({ projectId: "proj-explicit", number: 1 });
  });

  it("resolves projectName when projectId is absent", async () => {
    mockRequest
      .mockResolvedValueOnce({ ticketByNumber: { id: "x" } })
      .mockResolvedValueOnce({ addBlockRelation: {} });

    await ticketBlockAdd({ blockerNumber: 1, blockedId: "b", projectName: "my-proj" });

    expect(resolveProjectName).toHaveBeenCalledWith("my-proj");
    expect(mockRequest.mock.calls[0][1]).toEqual({ projectId: "proj-resolved", number: 1 });
  });

  it("stringifies non-Error rejections", async () => {
    mockRequest.mockRejectedValue("boom");

    const result = await ticketBlockAdd({ blockerId: "a", blockedId: "b" });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("boom");
  });

  // #812 review: a ClientError's message dumps the request (query, variables) and the raw response.
  it("returns a structured, sanitized description of a request error, never its dump", async () => {
    const response = {
      status: 400,
      errors: [{ message: "Cannot block a closed\x1b[2J ticket\u{202e}", extensions: { code: "BAD_USER_INPUT" } }],
    };
    const request = { query: "mutation AddBlockRelation($blockerId: ID!)", variables: { blockerId: "a", blockedId: "b" } };
    mockRequest.mockRejectedValue(
      Object.assign(new Error(`Cannot block: ${JSON.stringify({ response, request })}`), { response, request }),
    );

    const result = await ticketBlockAdd({ blockerId: "a", blockedId: "b" });

    expect(result.isError).toBe(true);
    expect(text(result)).toBe("Error: HTTP 400: Cannot block a closed ticket (BAD_USER_INPUT)");
  });

  it("keeps a tool-built message's line breaks but strips escape and control characters", async () => {
    mockRequest.mockRejectedValue(new Error("Blocker ticket #7 not found\x1b]0;x\x07\nCheck the number\x00."));

    const result = await ticketBlockAdd({ blockerId: "a", blockedId: "b" });

    expect(text(result)).toBe("Error: Blocker ticket #7 not found\nCheck the number .");
  });
});

describe("ticketBlockRemove", () => {
  beforeEach(() => {
    vi.resetAllMocks();
    vi.mocked(resolveProjectName).mockResolvedValue("proj-resolved");
  });

  it("calls removeBlockRelation and returns the updated ticket", async () => {
    mockRequest.mockResolvedValue({ removeBlockRelation: { id: "b", blockedBy: [], blocks: [] } });

    const result = await ticketBlockRemove({ blockerId: "a", blockedId: "b" });

    expect(mockRequest.mock.calls[0][0]).toContain("removeBlockRelation");
    expect(JSON.parse(text(result)).blockedBy).toEqual([]);
  });

  it("resolves numbers and surfaces errors", async () => {
    mockRequest
      .mockResolvedValueOnce({ ticketByNumber: { id: "id-1" } })
      .mockResolvedValueOnce({ ticketByNumber: { id: "id-2" } })
      .mockRejectedValueOnce(new Error("Relation not found"));

    const result = await ticketBlockRemove({ blockerNumber: 1, blockedNumber: 2 });

    expect(mockRequest.mock.calls[2][1]).toEqual({ blockerId: "id-1", blockedId: "id-2" });
    expect(result.isError).toBe(true);
    expect(text(result)).toContain("Relation not found");
  });
});

describe("ticketBlockUntil", () => {
  beforeEach(() => {
    vi.resetAllMocks();
    vi.mocked(resolveProjectName).mockResolvedValue("proj-resolved");
  });

  it("sends the raw until string and reason for a CUID", async () => {
    mockRequest.mockResolvedValue({
      setTicketBlockedUntil: { id: "t", blockedUntil: "2026-12-10T15:00:00.000Z", isTimeBlocked: true, isBlocked: true },
    });

    const result = await ticketBlockUntil({ ticketId: "t", until: "2026-12-10 10:00 ET", reason: "waiting on review" });

    expect(mockRequest).toHaveBeenCalledTimes(1);
    expect(mockRequest.mock.calls[0][0]).toContain("setTicketBlockedUntil");
    expect(mockRequest.mock.calls[0][1]).toEqual({ id: "t", until: "2026-12-10 10:00 ET", reason: "waiting on review" });
    expect(result.isError).toBeUndefined();
    expect(JSON.parse(text(result)).isTimeBlocked).toBe(true);
  });

  it("resolves a number through projectName and omits an absent reason", async () => {
    mockRequest
      .mockResolvedValueOnce({ ticketByNumber: { id: "id-868" } })
      .mockResolvedValueOnce({ setTicketBlockedUntil: { id: "id-868" } });

    await ticketBlockUntil({ number: "868", projectName: "claude-cadence", until: "2026-12-10T15:00:00Z" });

    expect(resolveProjectName).toHaveBeenCalledWith("claude-cadence");
    expect(mockRequest.mock.calls[0][1]).toEqual({ projectId: "proj-resolved", number: 868 });
    expect(mockRequest.mock.calls[1][1]).toEqual({ id: "id-868", until: "2026-12-10T15:00:00Z" });
  });

  it("requires until", async () => {
    const result = await ticketBlockUntil({ ticketId: "t", until: "  " });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("until is required");
    expect(mockRequest).not.toHaveBeenCalled();
  });

  it("requires a ticket reference", async () => {
    const result = await ticketBlockUntil({ until: "2026-12-10T15:00:00Z" });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("ticketId or number is required");
    expect(mockRequest).not.toHaveBeenCalled();
  });

  it("reports an unknown ticket number", async () => {
    mockRequest.mockResolvedValueOnce({ ticketByNumber: null });

    const result = await ticketBlockUntil({ number: 5, until: "2026-12-10T15:00:00Z" });

    expect(text(result)).toContain("Ticket #5 not found");
  });

  it("surfaces the server's parse error", async () => {
    mockRequest.mockRejectedValue(new Error("Time needs a zone"));

    const result = await ticketBlockUntil({ ticketId: "t", until: "2026-12-10 10:00" });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("Time needs a zone");
  });
});

describe("ticketBlockClear", () => {
  beforeEach(() => {
    vi.resetAllMocks();
    vi.mocked(resolveProjectName).mockResolvedValue("proj-resolved");
  });

  it("calls clearTicketBlockedUntil with the resolved id", async () => {
    mockRequest
      .mockResolvedValueOnce({ ticketByNumber: { id: "id-9" } })
      .mockResolvedValueOnce({ clearTicketBlockedUntil: { id: "id-9", blockedUntil: null, isTimeBlocked: false } });

    const result = await ticketBlockClear({ number: 9 });

    expect(mockRequest.mock.calls[0][1]).toEqual({ projectId: "proj-default", number: 9 });
    expect(mockRequest.mock.calls[1][0]).toContain("clearTicketBlockedUntil");
    expect(mockRequest.mock.calls[1][1]).toEqual({ id: "id-9" });
    expect(JSON.parse(text(result)).blockedUntil).toBeNull();
  });

  it("rejects both ticketId and number", async () => {
    const result = await ticketBlockClear({ ticketId: "t", number: 9 });

    expect(result.isError).toBe(true);
    expect(text(result)).toContain("Provide ticketId OR number, not both");
  });
});
