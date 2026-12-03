import { describe, it, expect } from "vitest";
import { describeNetworkError } from "./network.js";

function withCause(cause: unknown): Error {
  return Object.assign(new TypeError("fetch failed"), { cause });
}

describe("describeNetworkError", () => {
  it("formats code, address and port", () => {
    const err = withCause(Object.assign(new Error("x"),
      { code: "EHOSTUNREACH", address: "192.168.86.28", port: 443 }));
    expect(describeNetworkError(err)).toBe("EHOSTUNREACH 192.168.86.28:443");
  });

  it("uses hostname when there is no address", () => {
    const err = withCause(Object.assign(new Error("x"),
      { code: "ENOTFOUND", hostname: "issues.example" }));
    expect(describeNetworkError(err)).toBe("ENOTFOUND issues.example");
  });

  it("returns only the code when there is no address or hostname", () => {
    expect(describeNetworkError(withCause(Object.assign(new Error("x"), { code: "ENOTFOUND" }))))
      .toBe("ENOTFOUND");
  });

  it("uses the first coded entry of an AggregateError", () => {
    const agg = new AggregateError([
      Object.assign(new Error("a"), { code: "ECONNREFUSED", address: "::1", port: 4000 }),
      Object.assign(new Error("b"), { code: "ECONNREFUSED", address: "127.0.0.1", port: 4000 }),
    ], "");
    expect(describeNetworkError(withCause(agg))).toBe("ECONNREFUSED ::1:4000");
  });

  it("uses an AggregateError's own code with the first entry's address", () => {
    const agg = Object.assign(new AggregateError([
      Object.assign(new Error("a"), { address: "::1", port: 4000 }),
    ], ""), { code: "ECONNREFUSED" });
    expect(describeNetworkError(withCause(agg))).toBe("ECONNREFUSED ::1:4000");
  });

  it("returns null with no cause, no code, or non-errors", () => {
    expect(describeNetworkError(new TypeError("fetch failed"))).toBeNull();
    expect(describeNetworkError(withCause(new Error("inner")))).toBeNull();
    expect(describeNetworkError(null)).toBeNull();
    expect(describeNetworkError("boom")).toBeNull();
  });
});
