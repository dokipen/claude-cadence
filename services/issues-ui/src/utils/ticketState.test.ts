// @vitest-environment jsdom
import { describe, it, expect } from "vitest";
import { isTicketState, TICKET_STATE_LABELS } from "./ticketState";

describe("isTicketState", () => {
  it.each(["BACKLOG", "REFINED", "IN_PROGRESS", "CLOSED"])("accepts %s", (state) => {
    expect(isTicketState(state)).toBe(true);
    expect(TICKET_STATE_LABELS[state as keyof typeof TICKET_STATE_LABELS]).toBeTruthy();
  });

  it.each([
    ["an unknown state", "ARCHIVED"],
    ["a lower-case state", "closed"],
    ["an empty string", ""],
    ["a prototype key", "__proto__"],
    ["an inherited method", "toString"],
    ["undefined", undefined],
    ["null", null],
    ["a number", 1],
  ])("rejects %s", (_label, value) => {
    expect(isTicketState(value)).toBe(false);
  });
});
