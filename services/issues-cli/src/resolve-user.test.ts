import { describe, it, expect, vi } from "vitest";
import { isCuid, resolveUserId } from "./resolve-user.js";

const ME = { id: "cmmrvxhuh0000qy01brfrcipg", login: "dokipen" };

describe("isCuid", () => {
  it("accepts a CUID", () => {
    expect(isCuid("cmx5tljhf04lrny014h9glvbh")).toBe(true);
  });

  it("rejects logins and short strings", () => {
    expect(isCuid("dokipen")).toBe(false);
    expect(isCuid("me")).toBe(false);
    expect(isCuid("cabc")).toBe(false);
  });
});

describe("resolveUserId", () => {
  it("returns a CUID unchanged without calling me", async () => {
    const getMe = vi.fn();
    await expect(resolveUserId("cmx5tljhf04lrny014h9glvbh", getMe)).resolves.toBe(
      "cmx5tljhf04lrny014h9glvbh",
    );
    expect(getMe).not.toHaveBeenCalled();
  });

  it("resolves 'me' to the caller's id", async () => {
    await expect(resolveUserId("me", async () => ME)).resolves.toBe(ME.id);
    await expect(resolveUserId("ME", async () => ME)).resolves.toBe(ME.id);
  });

  it("resolves the caller's own login, with or without @, case-insensitively", async () => {
    await expect(resolveUserId("dokipen", async () => ME)).resolves.toBe(ME.id);
    await expect(resolveUserId("@Dokipen", async () => ME)).resolves.toBe(ME.id);
  });

  it("rejects another user's login with a clear message", async () => {
    await expect(resolveUserId("alice", async () => ME)).rejects.toThrow(
      /Cannot resolve user "alice".*"dokipen".*CUID/,
    );
  });

  it("errors when not authenticated", async () => {
    await expect(resolveUserId("me", async () => null)).rejects.toThrow(/Not authenticated/);
  });
});
