import type { TicketState } from "../types";

/** Display names for ticket states, shared by the ticket page, Kanban and agent windows. */
export const TICKET_STATE_LABELS: Record<TicketState, string> = {
  BACKLOG: "Backlog",
  REFINED: "Refined",
  IN_PROGRESS: "In Progress",
  CLOSED: "Closed",
};

export function isTicketState(value: unknown): value is TicketState {
  return typeof value === "string" && Object.prototype.hasOwnProperty.call(TICKET_STATE_LABELS, value);
}
