import { describe, it, expect, beforeEach } from "vitest";
import { ConfigError, getBaseUrl, getHubConfig, getToken, sessionIdFromToken } from "./config.js";

const VARS = ["AGENT_HUB_URL", "CADENCE_API_URL", "HUB_API_TOKEN"];

describe("config", () => {
  beforeEach(() => {
    for (const v of VARS) delete process.env[v];
  });

  it("prefers AGENT_HUB_URL and strips trailing slashes", () => {
    process.env.AGENT_HUB_URL = "http://hub.local:4200/api/v1//";
    process.env.CADENCE_API_URL = "https://cadence.example.com";
    expect(getBaseUrl()).toBe("http://hub.local:4200/api/v1");
  });

  it("falls back to CADENCE_API_URL + /api/v1", () => {
    process.env.CADENCE_API_URL = "https://cadence.example.com/";
    expect(getBaseUrl()).toBe("https://cadence.example.com/api/v1");
  });

  it("treats blank AGENT_HUB_URL as unset", () => {
    process.env.AGENT_HUB_URL = "   ";
    process.env.CADENCE_API_URL = "https://cadence.example.com";
    expect(getBaseUrl()).toBe("https://cadence.example.com/api/v1");
  });

  it("throws a ConfigError naming both env vars when neither is set", () => {
    expect(() => getBaseUrl()).toThrow(ConfigError);
    expect(() => getBaseUrl()).toThrow(/AGENT_HUB_URL.*CADENCE_API_URL/);
  });

  it("rejects non-http(s) schemes", () => {
    process.env.AGENT_HUB_URL = "file:///etc/passwd";
    expect(() => getBaseUrl()).toThrow(/AGENT_HUB_URL must use http or https/);
    delete process.env.AGENT_HUB_URL;
    process.env.CADENCE_API_URL = "ftp://cadence.example.com";
    expect(() => getBaseUrl()).toThrow(/CADENCE_API_URL must use http or https/);
  });

  it("rejects unparseable URLs", () => {
    process.env.AGENT_HUB_URL = "not a url";
    expect(() => getBaseUrl()).toThrow(/not a valid URL/);
  });

  it("does not echo a malformed URL that may carry credentials", () => {
    process.env.AGENT_HUB_URL = "http://user:s3cret@[bad";
    expect(() => getBaseUrl()).toThrow(ConfigError);
    try {
      getBaseUrl();
    } catch (e) {
      expect((e as Error).message).not.toContain("s3cret");
    }
  });

  it("returns the hub token only when non-blank", () => {
    expect(getToken()).toBeUndefined();
    process.env.HUB_API_TOKEN = " ";
    expect(getToken()).toBeUndefined();
    process.env.HUB_API_TOKEN = "tok";
    expect(getToken()).toBe("tok");
  });

  it("sessionIdFromToken extracts the session id", () => {
    // "<session-id>.<base64url(agent-name)>.<secret>", parsed from the right.
    expect(sessionIdFromToken("sess-1.YWdlbnQtMQ.abc")).toBe("sess-1");
    expect(sessionIdFromToken("a.b.YWdlbnQtMQ.abc")).toBe("a.b");
    expect(sessionIdFromToken("sess-1.abc")).toBeUndefined(); // no agent part
    expect(sessionIdFromToken("nodot")).toBeUndefined();
    expect(sessionIdFromToken(".YWdlbnQtMQ.abc")).toBeUndefined();
    expect(sessionIdFromToken("sess-1..abc")).toBeUndefined(); // empty agent
    expect(sessionIdFromToken("sess-1.YWdlbnQtMQ.")).toBeUndefined(); // empty secret
  });

  it("getHubConfig combines base URL and token", () => {
    process.env.AGENT_HUB_URL = "https://hub.example.com/api/v1";
    process.env.HUB_API_TOKEN = "tok";
    expect(getHubConfig()).toEqual({ baseUrl: "https://hub.example.com/api/v1", token: "tok" });
  });
});
