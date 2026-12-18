// @vitest-environment jsdom
import { describe, it, expect } from "vitest";
import { create } from "@bufbuild/protobuf";
import { AgentSchema } from "../gen/hub/v1/hub_pb";
import type { Agent } from "../types";
import { harnessFromProfileName, sessionHarness } from "./sessionHarness";

const agent = (profiles: Record<string, { harness?: string; type?: string }>): Agent =>
  create(AgentSchema, {
    name: "host",
    profiles: Object.fromEntries(
      Object.entries(profiles).map(([k, p]) => [k, { description: "", repo: "", type: p.type ?? "", harness: p.harness }]),
    ),
    status: "online",
    lastSeen: "",
  }) as unknown as Agent;

describe("harnessFromProfileName", () => {
  it.each([
    ["agy", "agy"],
    ["AGY", "agy"],
    ["gridiot-app-agy", "agy"],
    ["claude-cadence-claude", "claude"],
    ["agyle", "claude"],
    ["default", "claude"],
  ])("%s → %s", (name, want) => {
    expect(harnessFromProfileName(name)).toBe(want);
  });
});

describe("sessionHarness", () => {
  it("uses the hub-reported harness first", () => {
    expect(sessionHarness(agent({ "x-agy": { harness: "claude" } }), "x-agy")).toBe("claude");
    expect(sessionHarness(agent({ plain: { harness: "agy" } }), "plain")).toBe("agy");
  });

  it("returns null for a harness it has no logo for", () => {
    expect(sessionHarness(agent({ "x-agy": { harness: "codex" } }), "x-agy")).toBeNull();
  });

  it("falls back to the name rule when the hub reports none", () => {
    expect(sessionHarness(agent({ "x-agy": {} }), "x-agy")).toBe("agy");
    expect(sessionHarness(agent({}), "x-claude")).toBe("claude");
    expect(sessionHarness(undefined, "agy")).toBe("agy");
  });

  it("shows nothing for a shell profile without a harness, or no profile", () => {
    expect(sessionHarness(agent({ shell: { type: "shell" } }), "shell")).toBeNull();
    expect(sessionHarness(agent({}), "")).toBeNull();
  });
});
