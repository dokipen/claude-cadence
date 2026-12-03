// @vitest-environment jsdom
import { describe, it, expect } from "vitest";
import { create } from "@bufbuild/protobuf";
import { AgentSchema, AgentProfileSchema } from "../gen/hub/v1/hub_pb";
import { isClaudeProfile, pickClaudeProfileKey, repoBaseName } from "./claudeProfile";
import type { Agent } from "../types";

const REPO = "https://github.com/example/repandmate";

const profile = (repo: string, type = "agent", name?: string) =>
  create(AgentProfileSchema, { description: "", repo, type, name });

const agentWith = (profiles: Record<string, ReturnType<typeof profile>>): Agent =>
  create(AgentSchema, { name: "h", profiles, status: "online", lastSeen: "" }) as unknown as Agent;

describe("isClaudeProfile", () => {
  it.each([
    ["repandmate-claude", true],
    ["claude-reviewer", true],
    ["claude", true],
    ["repo_claude_opus", true],
    ["repandmate-claude4", true],
    ["Repandmate-Claude", true],
    ["repandmate-agy", false],
    ["repandmate-gemini", false],
    ["repandmate-codex", false],
    ["claudette", false],
    ["notclaude", false],
  ])("%s -> %s", (key, expected) => {
    expect(isClaudeProfile(key, profile(REPO))).toBe(expected);
  });

  it("matches on the display name when the key has no token", () => {
    expect(isClaudeProfile("opus", profile(REPO, "agent", "Claude Opus"))).toBe(true);
    expect(isClaudeProfile("opus", profile(REPO, "agent", "Gemini Pro"))).toBe(false);
  });

  it("never treats a shell profile as Claude", () => {
    expect(isClaudeProfile("repandmate-claude-shell", profile(REPO, "shell"))).toBe(false);
  });
});

describe("pickClaudeProfileKey", () => {
  it("picks <repo>-claude over agy, gemini, codex and shell profiles", () => {
    const agent = agentWith({
      "repandmate-agy": profile(REPO),
      "repandmate-codex": profile(REPO),
      "repandmate-gemini": profile(REPO),
      "repandmate-shell": profile(REPO, "shell"),
      "repandmate-claude": profile(REPO),
    });
    expect(pickClaudeProfileKey(agent, REPO)).toBe("repandmate-claude");
  });

  it("prefers <repo>-claude over other Claude profiles that sort first", () => {
    const agent = agentWith({
      "claude-reviewer": profile(REPO),
      "repandmate-claude": profile(`${REPO}.git`),
    });
    expect(pickClaudeProfileKey(agent, REPO)).toBe("repandmate-claude");
  });

  it("falls back to the first other Claude profile by key", () => {
    const agent = agentWith({
      "zz-claude": profile(REPO),
      "aa-claude": profile(REPO),
      "aa-agy": profile(REPO),
    });
    expect(pickClaudeProfileKey(agent, REPO)).toBe("aa-claude");
  });

  it("returns undefined when only non-Claude profiles are bound to the repo", () => {
    const agent = agentWith({
      "repandmate-agy": profile(REPO),
      "repandmate-gemini": profile(REPO),
      "repandmate-shell": profile(REPO, "shell"),
      "other-claude": profile("https://github.com/example/other"),
      "generic-claude": profile(""),
    });
    expect(pickClaudeProfileKey(agent, REPO)).toBeUndefined();
  });
});

describe("isClaudeProfile with a repo whose name contains claude", () => {
  const CC = "https://github.com/dokipen/claude-cadence";
  it.each([
    ["claude-cadence-claude", true],
    ["claude-cadence-agy", false],
    ["claude-cadence-gemini", false],
    ["claude-reviewer", true],
  ])("%s -> %s", (key, expected) => {
    expect(isClaudeProfile(key, profile(CC), CC)).toBe(expected);
  });

  it("still matches <repo>-claude for a repo named claude", () => {
    const C = "https://github.com/o/claude";
    expect(isClaudeProfile("claude-claude", profile(C), C)).toBe(true);
    expect(isClaudeProfile("claude-agy", profile(C), C)).toBe(false);
    expect(isClaudeProfile("claude", profile(C), C)).toBe(true);
    expect(isClaudeProfile("opus", profile(C, "agent", "Claude"), C)).toBe(true);
  });

  it.each(["c", "cl", "claud"])("repo %s does not strip part of key claude", (base) => {
    const url = `https://github.com/o/${base}`;
    expect(isClaudeProfile("claude", profile(url), url)).toBe(true);
    expect(isClaudeProfile(`${base}-claude`, profile(url), url)).toBe(true);
    expect(isClaudeProfile(`${base}-agy`, profile(url), url)).toBe(false);
  });

  it("picks nothing when claude-cadence has only agy/gemini profiles", () => {
    const agent = agentWith({ "claude-cadence-agy": profile(CC), "claude-cadence-gemini": profile(CC) });
    expect(pickClaudeProfileKey(agent, CC)).toBeUndefined();
  });

  it("picks claude-cadence-claude over claude-cadence-agy", () => {
    const agent = agentWith({ "claude-cadence-agy": profile(CC), "claude-cadence-claude": profile(CC) });
    expect(pickClaudeProfileKey(agent, CC)).toBe("claude-cadence-claude");
  });
});

describe("repoBaseName", () => {
  it.each([
    ["https://github.com/example/repandmate", "repandmate"],
    ["https://github.com/example/RepAndMate.git", "repandmate"],
    ["git@github.com:example/repandmate.git", "repandmate"],
    ["git@gitlab.com:o/repandmate.git", "repandmate"],
    ["https://gitlab.com/o/repandmate/", "repandmate"],
  ])("%s -> %s", (url, base) => {
    expect(repoBaseName(url)).toBe(base);
  });

  it("prefers <repo>-claude for an SSH, non-GitHub repo URL", () => {
    const SSH = "git@gitlab.com:o/repandmate.git";
    const agent = agentWith({ "claude-reviewer": profile(SSH), "repandmate-claude": profile(SSH) });
    expect(pickClaudeProfileKey(agent, SSH)).toBe("repandmate-claude");
  });
});
