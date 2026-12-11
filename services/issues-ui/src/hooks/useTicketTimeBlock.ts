import { useState, useCallback } from "react";
import { getClient, isAuthError } from "../api/client";
import { useAuth } from "../auth/AuthContext";
import {
  SET_TICKET_BLOCKED_UNTIL_MUTATION,
  CLEAR_TICKET_BLOCKED_UNTIL_MUTATION,
} from "../api/queries";

interface UseTicketTimeBlockResult {
  setBlockedUntil: (id: string, until: string, reason?: string) => Promise<void>;
  clearBlockedUntil: (id: string) => Promise<void>;
  loading: boolean;
  error: string | null;
}

/** First GraphQL error message from a graphql-request error, if any. */
export function graphQLErrorMessage(err: unknown, fallback: string): string {
  const e = err as { response?: { errors?: Array<{ message?: string }> } };
  const msg = e?.response?.errors?.find((x) => x?.message)?.message;
  if (msg && !isAuthError(err)) return msg;
  return fallback;
}

export function useTicketTimeBlock(): UseTicketTimeBlockResult {
  const { logout } = useAuth();
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const run = useCallback(
    async (query: string, variables: Record<string, unknown>, fallback: string) => {
      setLoading(true);
      setError(null);
      try {
        await getClient(logout).request(query, variables);
      } catch (err) {
        setError(graphQLErrorMessage(err, fallback));
        throw err;
      } finally {
        setLoading(false);
      }
    },
    [logout],
  );

  const setBlockedUntil = useCallback(
    (id: string, until: string, reason?: string) =>
      run(
        SET_TICKET_BLOCKED_UNTIL_MUTATION,
        { id, until, reason: reason?.trim() ? reason.trim() : null },
        "Failed to set time block",
      ),
    [run],
  );

  const clearBlockedUntil = useCallback(
    (id: string) => run(CLEAR_TICKET_BLOCKED_UNTIL_MUTATION, { id }, "Failed to clear time block"),
    [run],
  );

  return { setBlockedUntil, clearBlockedUntil, loading, error };
}
