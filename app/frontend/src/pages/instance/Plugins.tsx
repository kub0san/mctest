// Plugins: configured vs enabled per installed plugin, plus the readiness
// evidence the daemon recorded (instance.PluginSource). Read-only inventory.

import { useEffect, useState } from "react";
import type { Client } from "../../api/client";
import type { PluginStatus } from "../../api/types";
import { Panel } from "../../components/ui/Panel";
import { Table, TBody, TD, TH, THead, TR } from "../../components/ui/Table";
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
    <Panel title="Plugins">
      <StateView state={state} label="plugins">
        {(rows) => (
          <Table>
            <THead>
              <TR>
                <TH>Name</TH>
                <TH>Configured</TH>
                <TH>Enabled</TH>
                <TH>Readiness evidence</TH>
              </TR>
            </THead>
            <TBody>
              {rows.map((plugin) => (
                <TR key={plugin.name} data-testid={`plugin-${plugin.name}`}>
                  <TD>{plugin.name}</TD>
                  <TD data-testid={`configured-${plugin.name}`}>
                    {plugin.configured ? "configured" : "not configured"}
                  </TD>
                  <TD data-testid={`enabled-${plugin.name}`}>
                    {plugin.enabled ? "enabled" : "disabled"}
                  </TD>
                  <TD data-testid={`evidence-${plugin.name}`}>
                    {plugin.detail || "no readiness evidence"}
                  </TD>
                </TR>
              ))}
            </TBody>
          </Table>
        )}
      </StateView>
    </Panel>
  );
}
