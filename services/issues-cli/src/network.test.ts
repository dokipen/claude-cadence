import { describe, it, expect } from "vitest";
import { describeNetworkError } from "./network.js";

function withCause(cause: unknown): Error {
  return Object.assign(new TypeError("fetch failed"), { cause });
}

function netErr(fields: Record<string, unknown>): Error {
  return Object.assign(new Error("x"), fields);
}

describe("describeNetworkError", () => {
  it("formats code, address and port", () => {
    const err = withCause(netErr({ code: "EHOSTUNREACH", address: "192.168.86.28", port: 443 }));
    expect(describeNetworkError(err)).toBe("EHOSTUNREACH 192.168.86.28:443");
  });

  it("brackets an IPv6 address when there is a port", () => {
    const err = withCause(netErr({ code: "ECONNREFUSED", address: "::1", port: 4000 }));
    expect(describeNetworkError(err)).toBe("ECONNREFUSED [::1]:4000");
  });

  it("leaves an IPv6 address bare when there is no port", () => {
    const err = withCause(netErr({ code: "ENETUNREACH", address: "2001:db8::1" }));
    expect(describeNetworkError(err)).toBe("ENETUNREACH 2001:db8::1");
  });

  it("accepts a string port", () => {
    const err = withCause(netErr({ code: "ECONNREFUSED", address: "127.0.0.1", port: "4000" }));
    expect(describeNetworkError(err)).toBe("ECONNREFUSED 127.0.0.1:4000");
  });

  it("uses hostname when there is no address", () => {
    const err = withCause(netErr({ code: "ENOTFOUND", hostname: "issues.example" }));
    expect(describeNetworkError(err)).toBe("ENOTFOUND issues.example");
  });

  it("accepts EAI_AGAIN with a hostname", () => {
    const err = withCause(netErr({ code: "EAI_AGAIN", hostname: "issues.example" }));
    expect(describeNetworkError(err)).toBe("EAI_AGAIN issues.example");
  });

  it("accepts undici's UND_ERR_CONNECT_TIMEOUT", () => {
    const err = withCause(netErr({ code: "UND_ERR_CONNECT_TIMEOUT" }));
    expect(describeNetworkError(err)).toBe("UND_ERR_CONNECT_TIMEOUT");
  });

  it("returns only the code when there is no address or hostname", () => {
    expect(describeNetworkError(withCause(netErr({ code: "ENOTFOUND" })))).toBe("ENOTFOUND");
  });

  it("treats a code that is not an error-code token as absent", () => {
    for (const code of ["econnrefused", "E", "ECONN REFUSED", "1ABC", "EX)", 42]) {
      expect(describeNetworkError(withCause(netErr({ code, address: "1.2.3.4", port: 1 }))))
        .toBeNull();
    }
  });

  it("rejects Node ERR_* codes such as ERR_INVALID_URL, and ERROR", () => {
    for (const code of ["ERR_INVALID_URL", "ERR_SOCKET_CLOSED", "ERROR"]) {
      expect(describeNetworkError(withCause(netErr({ code, address: "1.2.3.4", port: 1 }))))
        .toBeNull();
    }
    expect(describeNetworkError(withCause(new AggregateError([
      netErr({ code: "ERR_INVALID_URL", address: "1.2.3.4", port: 1 }),
    ], "")))).toBeNull();
  });

  it("accepts EHOSTUNREACH, EAI_AGAIN and UND_ERR_* codes", () => {
    for (const code of ["EHOSTUNREACH", "EAI_AGAIN", "UND_ERR_CONNECT_TIMEOUT", "UND_ERR_SOCKET"]) {
      expect(describeNetworkError(withCause(netErr({ code })))).toBe(code);
    }
  });

  it("uses the first coded entry of an AggregateError", () => {
    const agg = new AggregateError([
      Object.assign(new Error("a"), { code: "ECONNREFUSED", address: "::1", port: 4000 }),
      Object.assign(new Error("b"), { code: "ECONNREFUSED", address: "127.0.0.1", port: 4000 }),
    ], "");
    expect(describeNetworkError(withCause(agg))).toBe("ECONNREFUSED [::1]:4000");
  });

  it("skips AggregateError entries whose code is invalid", () => {
    const agg = new AggregateError([
      Object.assign(new Error("a"), { code: "bogus", address: "10.0.0.1", port: 1 }),
      Object.assign(new Error("b"), { code: "ECONNREFUSED", address: "127.0.0.1", port: 4000 }),
    ], "");
    expect(describeNetworkError(withCause(agg))).toBe("ECONNREFUSED 127.0.0.1:4000");
  });

  it("uses an AggregateError's own code with the first entry's address", () => {
    const agg = Object.assign(new AggregateError([
      new Error("no code here"),
      Object.assign(new Error("a"), { address: "::1", port: 4000 }),
    ], ""), { code: "ECONNREFUSED" });
    expect(describeNetworkError(withCause(agg))).toBe("ECONNREFUSED [::1]:4000");
  });

  it("returns null with no cause, no code, or non-errors", () => {
    expect(describeNetworkError(new TypeError("fetch failed"))).toBeNull();
    expect(describeNetworkError(withCause(new Error("inner")))).toBeNull();
    expect(describeNetworkError(null)).toBeNull();
    expect(describeNetworkError("boom")).toBeNull();
  });
});
