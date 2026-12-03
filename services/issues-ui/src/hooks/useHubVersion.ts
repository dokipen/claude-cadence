import { useEffect, useState } from "react";
import { fetchHubVersion, HubError } from "../api/agentHubClient";

export type HubVersionState =
  | { status: "loading" }
  | { status: "ok"; version: string; commitTime: string }
  /** The running agent-hub predates GET /api/v1/version. */
  | { status: "too-old" }
  | { status: "error"; message: string };

/** Fetches the agent-hub build version once per mount. */
export function useHubVersion(): HubVersionState {
  const [state, setState] = useState<HubVersionState>({ status: "loading" });

  useEffect(() => {
    let cancelled = false;
    fetchHubVersion()
      .then(({ version, commitTime }) => {
        if (!cancelled) setState({ status: "ok", version, commitTime });
      })
      .catch((err: unknown) => {
        if (cancelled) return;
        if (err instanceof HubError && err.routeMissing) {
          setState({ status: "too-old" });
        } else {
          setState({ status: "error", message: err instanceof Error ? err.message : "Failed to fetch agent-hub version" });
        }
      });
    return () => {
      cancelled = true;
    };
  }, []);

  return state;
}
