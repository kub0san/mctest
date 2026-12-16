// Overview: one instance's state, reserved ports, heap and the daemon's Java
// runtimes. Everything comes from GET /instances/{id} and GET /java.

import { useEffect, useState } from "react";
import type { Client } from "../../api/client";
import type { Instance, JavaList } from "../../api/types";
import { StateView } from "../../ui/StateView";
import { classifyError, loading, type ViewState } from "../../ui/state";

export interface OverviewProps {
  client: Client;
  instanceId: string;
}

interface OverviewData {
  instance: Instance;
  java: JavaList;
}

export function Overview({ client, instanceId }: OverviewProps) {
  const [state, setState] = useState<ViewState<OverviewData>>(loading());

  useEffect(() => {
    let cancelled = false;
    setState(loading());
    Promise.all([client.instances.get(instanceId), client.java.list()])
      .then(([instance, java]) => {
        if (!cancelled) setState({ kind: "ready", data: { instance, java } });
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, instanceId]);

  return (
    <section>
      <h2>Overview</h2>
      <StateView state={state} label="instance">
        {({ instance, java }) => (
          <dl>
            <dt>State</dt>
            <dd data-testid="overview-state">{instance.State}</dd>
            <dt>Ports</dt>
            <dd data-testid="overview-ports">
              game {instance.Slot.Game} · developer MCP {instance.Slot.DevMCP} · PaperWS{" "}
              {instance.Slot.PaperWS}
            </dd>
            <dt>Heap</dt>
            <dd data-testid="overview-heap">{instance.HeapMB} MB</dd>
            <dt>Java</dt>
            <dd data-testid="overview-java">
              {java.runtimes.length === 0
                ? "no Java runtime installed"
                : java.runtimes
                    .map((runtime) => `Java ${runtime.Major} (${runtime.Version})`)
                    .join(", ")}
            </dd>
            <dt>Owner</dt>
            <dd>{instance.Owner}</dd>
            <dt>Directory</dt>
            <dd>{instance.Dir}</dd>
            <dt>Expires</dt>
            <dd>{instance.ExpiresAt}</dd>
          </dl>
        )}
      </StateView>
    </section>
  );
}
