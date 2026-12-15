import { useCallback, useMemo } from "react";
import { usePollingQuery } from "./usePollingQuery";
import { TICKET_BY_NUMBER_POLL_MS } from "./useTicketByNumber";
import type { TicketState } from "../types";

export interface TicketRef {
  projectId: string;
  number: number;
}

export function ticketRefKey(ref: TicketRef): string {
  return `${ref.projectId}:${ref.number}`;
}

type TicketStatesResponse = Record<string, { state: TicketState } | null>;

const EMPTY: ReadonlyMap<string, TicketState> = new Map();

/**
 * Builds one query with an aliased `ticketByNumber` field per ticket, so a list of
 * sessions costs one request per poll however many rows it has.
 */
export function buildTicketStatesQuery(count: number): string {
  const params: string[] = [];
  const fields: string[] = [];
  for (let i = 0; i < count; i++) {
    params.push(`$p${i}: ID!, $n${i}: Int!`);
    fields.push(`  t${i}: ticketByNumber(projectId: $p${i}, number: $n${i}) { state }`);
  }
  return `query TicketStates(${params.join(", ")}) {\n${fields.join("\n")}\n}`;
}

/**
 * Current state of each referenced ticket, keyed by `ticketRefKey`. Tickets that
 * don't exist are absent from the map. Polls at the same interval as the window
 * title bar's `useTicketByNumber`, and pauses while the tab is hidden.
 */
export function useTicketStates(refs: TicketRef[]): ReadonlyMap<string, TicketState> {
  // Dedupe and sort so the query and variables only change when the set of tickets
  // does, not when sessions are reordered or refreshed.
  const keysId = [...new Set(refs.map(ticketRefKey))].sort().join(",");

  const { query, variables } = useMemo(() => {
    if (keysId === "") return { query: "", variables: null };
    const keys = keysId.split(",");
    const vars: Record<string, unknown> = {};
    keys.forEach((key, i) => {
      const sep = key.lastIndexOf(":");
      vars[`p${i}`] = key.slice(0, sep);
      vars[`n${i}`] = Number(key.slice(sep + 1));
    });
    return { query: buildTicketStatesQuery(keys.length), variables: vars };
  }, [keysId]);

  const transform = useCallback(
    (result: TicketStatesResponse): ReadonlyMap<string, TicketState> => {
      const states = new Map<string, TicketState>();
      keysId.split(",").forEach((key, i) => {
        const ticket = result[`t${i}`];
        if (ticket?.state) states.set(key, ticket.state);
      });
      return states;
    },
    [keysId]
  );

  const { data } = usePollingQuery<TicketStatesResponse, ReadonlyMap<string, TicketState>>({
    query,
    variables,
    transform,
    initialData: EMPTY,
    errorMessage: "Failed to load ticket states",
    intervalMs: TICKET_BY_NUMBER_POLL_MS,
  });

  return keysId === "" ? EMPTY : data;
}
