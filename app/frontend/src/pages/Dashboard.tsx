// Dashboard: summary cards (running/stopped counts, recent activity) over the
// same typed client as the other pages. Quota headroom is not exposed by the
// API yet, so that card is omitted rather than guessed.

import { useEffect, useState } from "react";
import type { Client } from "../api/client";
import type { Event, Instance } from "../api/types";
import { StateView } from "../ui/StateView";
import { classifyError, loading, type ViewState } from "../ui/state";

export interface DashboardProps {
  client: Client;
  stale?: string | null;
  refreshKey?: number;
}

interface Summary {
  instances: Instance[];
  recent: Event[];
}

export function Dashboard({ client, stale, refreshKey = 0 }: DashboardProps) {
  const [state, setState] = useState<ViewState<Summary>>(loading());

  useEffect(() => {
    let cancelled = false;
    setState(loading());
    Promise.all([client.instances.list(), client.activity({ limit: 5 })])
      .then(([instances, activity]) => {
        if (!cancelled) setState({ kind: "ready", data: { instances, recent: activity.items } });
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
      <h2>Dashboard</h2>
      {stale && <p role="alert">{stale}</p>}
      <StateView state={state} label="instances">
        {(summary) => {
          const running = summary.instances.filter((i) => i.State === "READY").length;
          const stopped = summary.instances.filter((i) => i.State === "STOPPED").length;
          return (
            <>
              <div style={{ display: "flex", gap: "0.75rem" }}>
                <Stat label="running" value={running} />
                <Stat label="stopped" value={stopped} />
                <Stat label="total" value={summary.instances.length} />
              </div>
              <h3>Recent activity</h3>
              {summary.recent.length === 0 ? (
                <p role="status">No activity yet.</p>
              ) : (
                <ul>
                  {summary.recent.map((ev) => (
                    <li key={ev.seq}>
                      {ev.owner || "unknown owner"} · {ev.action || ev.type} · {ev.result || "event"}
                    </li>
                  ))}
                </ul>
              )}
            </>
          );
        }}
      </StateView>
    </section>
  );
}

function Stat({ label, value }: { label: string; value: number }) {
  return (
    <div style={{ border: "1px solid #253052", borderRadius: 6, padding: "0.5rem 1rem", minWidth: 90 }}>
      <div style={{ color: "#7f8bb5", fontSize: "0.8rem" }}>{label}</div>
      <div style={{ fontSize: "1.4rem" }}>{value}</div>
    </div>
  );
}
