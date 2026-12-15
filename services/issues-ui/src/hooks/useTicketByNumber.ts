import { useMemo } from "react";
import { TICKET_BY_NUMBER_QUERY } from "../api/queries";
import { usePollingQuery } from "./usePollingQuery";
import type { TicketState } from "../types";

export interface TicketSummary {
  id: string;
  number: number;
  title: string;
  /** Polled with the rest of the summary, so it follows state changes without a reload. */
  state?: TicketState;
}

interface TicketByNumberResponse {
  ticketByNumber: TicketSummary | null;
}

interface UseTicketByNumberResult {
  ticket: TicketSummary | null;
  loading: boolean;
  error: string | null;
}

// Faster than the 60s default so a window's state icon follows a move (e.g. to CLOSED on merge)
// soon after it happens. usePollingQuery pauses while the tab is hidden.
export const TICKET_BY_NUMBER_POLL_MS = 30_000;

const transformTicket = (result: TicketByNumberResponse): TicketSummary | null =>
  result.ticketByNumber;

export function useTicketByNumber(
  projectId: string | undefined,
  number: number | undefined
): UseTicketByNumberResult {
  const variables = useMemo(
    () =>
      projectId != null && number != null
        ? { projectId, number }
        : null,
    [projectId, number]
  );

  const { data, loading, error } = usePollingQuery<
    TicketByNumberResponse,
    TicketSummary | null
  >({
    query: TICKET_BY_NUMBER_QUERY,
    variables,
    transform: transformTicket,
    initialData: null,
    errorMessage: "Failed to load ticket",
    intervalMs: TICKET_BY_NUMBER_POLL_MS,
  });

  return { ticket: data, loading, error };
}
