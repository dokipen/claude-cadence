import { describe, it, expect } from "vitest";
import { isCuid } from "./cuid.js";

describe("isCuid", () => {
  it("accepts CUIDs", () => {
    expect(isCuid("cmx5tljhf04lrny014h9glvbh")).toBe(true);
    expect(isCuid("cmmrvxhuh0000qy01brfrcipg")).toBe(true);
    expect(isCuid("cmx606ipv04rnny012uv8ow1t")).toBe(true);
  });

  it("is lenient on length (25 or more characters)", () => {
    expect(isCuid("cmx5tljhf04lrny014h9glvbhxx")).toBe(true);
    expect(isCuid("cmx5tljhf04lrny014h9glvb")).toBe(false);
  });

  it("rejects logins and short strings", () => {
    expect(isCuid("dokipen")).toBe(false);
    expect(isCuid("me")).toBe(false);
    expect(isCuid("cabc")).toBe(false);
    expect(isCuid("test-user-id-000")).toBe(false);
  });
});
