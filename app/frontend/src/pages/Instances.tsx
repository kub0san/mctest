// Instances: the managed-server list as cards, filtered by lifecycle state.
// Fetching goes through the typed client; the shared ViewState carries
// loading/empty/denied/disconnected/stale.

import { useEffect, useState } from "react";
import type { Client } from "../api/client";
import type { Instance } from "../api/types";
import { InstanceCard, formatUptime, portsOf } from "../components/InstanceCard";
import { StateView } from "../ui/StateView";
import { classifyError, fromData, loading, type ViewState } from "../ui/state";

export interface InstancesProps {
  client: Client;
  /** Events-stream problem shown above the list. */
  stale?: string | null;
  /** Bumped on resync: refetch full state. */
  refreshKey?: number;
  /** Called when a card is clicked; the shell uses it to open instance detail. */
  onSelect?: (id: string) => void;
}

export function Instances({ client, stale, refreshKey = 0, onSelect }: InstancesProps) {
  const [state, setState] = useState<ViewState<Instance[]>>(loading());
  const [filter, setFilter] = useState("all");

  useEffect(() => {
    let cancelled = false;
    setState(loading());
    client.instances
      .list()
      .then((rows) => {
        if (!cancelled) setState(fromData(rows));
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, refreshKey]);

  const states =
    state.kind === "ready" ? [...new Set(state.data.map((i) => i.State))].sort() : [];
  const shown =
    state.kind === "ready" && filter !== "all"
      ? state.data.filter((i) => i.State === filter)
      : state.kind === "ready"
        ? state.data
        : [];

  return (
    <section>
      <h2>Instances</h2>
      {stale && <p role="alert">{stale}</p>}
      {state.kind === "ready" && (
        <label>
          Filter by state{" "}
          <select value={filter} onChange={(e) => setFilter(e.target.value)}>
            <option value="all">all</option>
            {states.map((s) => (
              <option key={s} value={s}>
                {s}
              </option>
            ))}
          </select>
        </label>
      )}
      <StateView state={state} label="instances">
        {(rows) =>
          shown.length === 0 ? (
            <p role="status">No instances in state {filter}.</p>
          ) : (
            <div>
              {shown.map((i) => (
                <InstanceCard
                  key={i.ID}
                  id={i.ID}
                  state={i.State}
                  owner={i.Owner}
                  ports={portsOf(i.Slot)}
                  heapMB={i.HeapMB}
                  uptime={i.State === "READY" ? formatUptime(i.LastActivity) : "not running"}
                  onSelect={() => onSelect?.(i.ID)}
                />
              ))}
            </div>
          )
        }
      </StateView>
    </section>
  );
}
