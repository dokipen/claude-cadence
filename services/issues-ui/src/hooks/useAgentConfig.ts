import { useState, useEffect, useCallback } from "react";
import { fetchAgentConfig, HubError } from "../api/agentHubClient";
import type { AgentConfigReport } from "../api/agentHubClient";

interface UseAgentConfigResult {
  report: AgentConfigReport | null;
  loading: boolean;
  error: string | null;
  /** True when the hub reports the agent as unknown/evicted (404). */
  notFound: boolean;
  /** True when the running agent-hub predates the config route (route-missing 404). */
  hubTooOld: boolean;
  /** Re-fetches the config (read-only). */
  refresh: () => void;
}

/** Fetches the redacted config for the named agent on selection and on refresh(). */
export function useAgentConfig(name: string | null): UseAgentConfigResult {
  const [state, setState] = useState<{ name: string; result: Omit<UseAgentConfigResult, "loading" | "refresh"> } | null>(null);
  const [tick, setTick] = useState(0);
  const refresh = useCallback(() => setTick((n) => n + 1), []);

  useEffect(() => {
    if (!name) return;
    let cancelled = false;
    fetchAgentConfig(name)
      .then((report) => {
        if (!cancelled) setState({ name, result: { report, error: null, notFound: false, hubTooOld: false } });
      })
      .catch((err: unknown) => {
        if (cancelled) return;
        const hubTooOld = err instanceof HubError && err.routeMissing;
        const notFound = !hubTooOld && err instanceof HubError && err.status === 404;
        setState({
          name,
          result: {
            report: null,
            notFound,
            hubTooOld,
            error: notFound || hubTooOld ? null : err instanceof Error ? err.message : "Failed to fetch agent config",
          },
        });
      });
    return () => {
      cancelled = true;
    };
  }, [name, tick]);

  if (!name) return { report: null, loading: false, error: null, notFound: false, hubTooOld: false, refresh };
  if (!state || state.name !== name) return { report: null, loading: true, error: null, notFound: false, hubTooOld: false, refresh };
  return { ...state.result, loading: false, refresh };
}
