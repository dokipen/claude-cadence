import { describe, it, expect, vi, beforeEach } from "vitest";

const { mockRequest } = vi.hoisted(() => ({ mockRequest: vi.fn() }));

vi.mock("./client.js", () => ({
  getClient: () => ({ request: mockRequest }),
}));

import { resolveUserId } from "./resolve-user.js";

const ME = { id: "cmmrvxhuh0000qy01brfrcipg", login: "dokipen" };

describe("resolveUserId", () => {
  beforeEach(() => {
    mockRequest.mockReset();
  });

  it("returns a CUID unchanged without calling me", async () => {
    const getMe = vi.fn();
    await expect(resolveUserId("cmx5tljhf04lrny014h9glvbh", getMe)).resolves.toBe(
      "cmx5tljhf04lrny014h9glvbh",
    );
    expect(getMe).not.toHaveBeenCalled();
  });

  it("trims whitespace before resolving", async () => {
    const getMe = vi.fn();
    await expect(resolveUserId("  cmx5tljhf04lrny014h9glvbh\n", getMe)).resolves.toBe(
      "cmx5tljhf04lrny014h9glvbh",
    );
    expect(getMe).not.toHaveBeenCalled();
    await expect(resolveUserId("  me  ", async () => ME)).resolves.toBe(ME.id);
    await expect(resolveUserId(" dokipen ", async () => ME)).resolves.toBe(ME.id);
    await expect(resolveUserId(" test-user-id-000 ", async () => ME)).resolves.toBe(
      "test-user-id-000",
    );
  });

  it("resolves the bare 'me' keyword to the caller's id", async () => {
    await expect(resolveUserId("me", async () => ME)).resolves.toBe(ME.id);
    await expect(resolveUserId("ME", async () => ME)).resolves.toBe(ME.id);
  });

  it("treats '@me' as a login, not the keyword", async () => {
    // `@me` and `@alice`-style values that don't match the caller are passed through deliberately, with the `@` kept.
    await expect(resolveUserId("@me", async () => ME)).resolves.toBe("@me");
    const userNamedMe = { id: "cmeuser00000qy01brfrcipgx", login: "me" };
    await expect(resolveUserId("@me", async () => userNamedMe)).resolves.toBe(userNamedMe.id);
  });

  it("resolves the caller's own login, with or without @, case-insensitively", async () => {
    await expect(resolveUserId("dokipen", async () => ME)).resolves.toBe(ME.id);
    await expect(resolveUserId("@Dokipen", async () => ME)).resolves.toBe(ME.id);
  });

  it("passes non-CUID ids through unchanged (e.g. seeded test users)", async () => {
    await expect(resolveUserId("test-user-id-000", async () => ME)).resolves.toBe(
      "test-user-id-000",
    );
  });

  it("passes another user's login through for the server to reject", async () => {
    await expect(resolveUserId("alice", async () => ME)).resolves.toBe("alice");
  });

  it("errors on 'me' when not authenticated", async () => {
    await expect(resolveUserId("me", async () => null)).rejects.toThrow(/Not authenticated/);
  });

  it("propagates a failing me lookup for the 'me' keyword", async () => {
    await expect(
      resolveUserId("me", async () => {
        throw new Error("network down");
      }),
    ).rejects.toThrow(/network down/);
  });

  it("does not let a null or failing me lookup block an explicit id", async () => {
    await expect(resolveUserId("test-user-id-000", async () => null)).resolves.toBe(
      "test-user-id-000",
    );
    await expect(
      resolveUserId("test-user-id-000", async () => {
        throw new Error("Authentication required");
      }),
    ).resolves.toBe("test-user-id-000");
  });

  describe("default fetchMe", () => {
    it("queries me via getClient and resolves 'me'", async () => {
      mockRequest.mockResolvedValueOnce({ me: ME });
      await expect(resolveUserId("me")).resolves.toBe(ME.id);
      expect(mockRequest).toHaveBeenCalledTimes(1);
    });

    it("resolves the caller's login via getClient", async () => {
      mockRequest.mockResolvedValueOnce({ me: ME });
      await expect(resolveUserId("@dokipen")).resolves.toBe(ME.id);
    });

    it("errors on 'me' when the server returns null", async () => {
      mockRequest.mockResolvedValueOnce({ me: null });
      await expect(resolveUserId("me")).rejects.toThrow(/Not authenticated/);
    });

    it("passes a non-me, non-CUID value through when the me request rejects", async () => {
      mockRequest.mockRejectedValueOnce(new Error("Authentication required"));
      await expect(resolveUserId("test-user-id-000")).resolves.toBe("test-user-id-000");
      expect(mockRequest).toHaveBeenCalledTimes(1);
    });

    it("does not call getClient for a CUID", async () => {
      await expect(resolveUserId("cmx5tljhf04lrny014h9glvbh")).resolves.toBe(
        "cmx5tljhf04lrny014h9glvbh",
      );
      expect(mockRequest).not.toHaveBeenCalled();
    });
  });
});
