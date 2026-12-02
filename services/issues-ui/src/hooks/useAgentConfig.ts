import { useState, useEffect } from "react";
import { fetchAgentConfig, HubError } from "../api/agentHubClient";
import type { AgentConfigReport } from "../api/agentHubClient";

interface UseAgentConfigResult {
  report: AgentConfigReport | null;
  loading: boolean;
  error: string | null;
  /** True when the hub reports the agent as unknown/evicted (404). */
  notFound: boolean;
}

/** Fetches the redacted config for the named agent once per selection. */
export function useAgentConfig(name: string | null): UseAgentConfigResult {
  const [state, setState] = useState<{ name: string; result: Omit<UseAgentConfigResult, "loading"> } | null>(null);

  useEffect(() => {
    if (!name) return;
    let cancelled = false;
    fetchAgentConfig(name)
      .then((report) => {
        if (!cancelled) setState({ name, result: { report, error: null, notFound: false } });
      })
      .catch((err: unknown) => {
        if (cancelled) return;
        const notFound = err instanceof HubError && err.status === 404;
        setState({
          name,
          result: {
            report: null,
            notFound,
            error: notFound ? null : err instanceof Error ? err.message : "Failed to fetch agent config",
          },
        });
      });
    return () => {
      cancelled = true;
    };
  }, [name]);

  if (!name) return { report: null, loading: false, error: null, notFound: false };
  if (!state || state.name !== name) return { report: null, loading: true, error: null, notFound: false };
  return { ...state.result, loading: false };
}
