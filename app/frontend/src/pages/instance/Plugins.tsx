// Plugins: configured vs enabled per installed plugin, plus the readiness
// evidence the daemon recorded (instance.PluginSource). Read-only inventory.

import { useEffect, useState } from "react";
import type { Client } from "../../api/client";
import type { PluginStatus } from "../../api/types";
import { StateView } from "../../ui/StateView";
import { classifyError, fromData, loading, type ViewState } from "../../ui/state";

export interface PluginsProps {
  client: Client;
  instanceId: string;
}

export function Plugins({ client, instanceId }: PluginsProps) {
  const [state, setState] = useState<ViewState<PluginStatus[]>>(loading());

  useEffect(() => {
    let cancelled = false;
    setState(loading());
    client
      .plugins(instanceId)
      .then((rows) => {
        if (!cancelled) setState(fromData(rows));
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
      <h2>Plugins</h2>
      <StateView state={state} label="plugins">
        {(rows) => (
          <table>
            <thead>
              <tr>
                <th>Name</th>
                <th>Configured</th>
                <th>Enabled</th>
                <th>Readiness evidence</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((plugin) => (
                <tr key={plugin.name} data-testid={`plugin-${plugin.name}`}>
                  <td>{plugin.name}</td>
                  <td data-testid={`configured-${plugin.name}`}>
                    {plugin.configured ? "configured" : "not configured"}
                  </td>
                  <td data-testid={`enabled-${plugin.name}`}>
                    {plugin.enabled ? "enabled" : "disabled"}
                  </td>
                  <td data-testid={`evidence-${plugin.name}`}>
                    {plugin.detail || "no readiness evidence"}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </StateView>
    </section>
  );
}
