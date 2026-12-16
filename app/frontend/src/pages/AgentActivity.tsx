// Agent Activity: the audited event feed. Each row names the owner, session,
// action and resulting state. The list is paged from GET /activity.

import { useEffect, useState } from "react";
import type { Client } from "../api/client";
import type { ActivityPage } from "../api/types";
import { StateView } from "../ui/StateView";
import { classifyError, fromData, loading, type ViewState } from "../ui/state";

export interface AgentActivityProps {
  client: Client;
  /** Events-stream problem shown above the feed. */
  stale?: string | null;
  /** Bumped on resync: refetch full state. */
  refreshKey?: number;
}

export function AgentActivity({ client, stale, refreshKey = 0 }: AgentActivityProps) {
  const [state, setState] = useState<ViewState<ActivityPage>>(loading());

  useEffect(() => {
    let cancelled = false;
    setState(loading());
    client
      .activity({ limit: 50 })
      .then((page) => {
        if (!cancelled) setState(fromData(page.items.length === 0 ? null : page));
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, refreshKey]);

  return (
    <section>
      <h2>Agent Activity</h2>
      {stale && <p role="alert">{stale}</p>}
      <StateView state={state} label="activity">
        {(page) => (
          <ol style={{ listStyle: "none", padding: 0 }}>
            {page.items.map((ev) => (
              <li
                key={ev.seq}
                data-testid="activity-row"
                style={{ display: "grid", gridTemplateColumns: "1.2fr 1fr 1fr 1fr", gap: "0.5rem", padding: "0.35rem 0", borderBottom: "1px solid #1a2340" }}
              >
                <span>{ev.owner || "unknown owner"}</span>
                <span>{ev.session_id || "-"}</span>
                <span>{ev.action || ev.type}</span>
                <span>{ev.result || "event"}</span>
              </li>
            ))}
          </ol>
        )}
      </StateView>
    </section>
  );
}
