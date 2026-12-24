// Players: online players as the daemon reports them. The daemon's only source
// is the console `list` response it parses itself (instance.PlayerSource), so
// this tab names that source and turns INVALID_STATE into an explicit offline
// state instead of a generic denial.

import { useEffect, useState } from "react";
import { ApiError, type Client } from "../../api/client";
import type { Player } from "../../api/types";
import { Panel } from "../../components/ui/Panel";
import { Table, TBody, TD, TH, THead, TR } from "../../components/ui/Table";
import { StateView } from "../../ui/StateView";
import { classifyError, fromData, loading, type ViewState } from "../../ui/state";

export interface PlayersProps {
  client: Client;
  instanceId: string;
}

type PlayersState = ViewState<Player[]> | { kind: "offline"; message: string };

export function Players({ client, instanceId }: PlayersProps) {
  const [state, setState] = useState<PlayersState>(loading());

  useEffect(() => {
    let cancelled = false;
    setState(loading());
    client
      .players(instanceId)
      .then((rows) => {
        if (!cancelled) setState(fromData(rows));
      })
      .catch((err: unknown) => {
        if (cancelled) return;
        if (err instanceof ApiError && err.code === "INVALID_STATE") {
          setState({ kind: "offline", message: err.message });
        } else {
          setState(classifyError(err));
        }
      });
    return () => {
      cancelled = true;
    };
  }, [client, instanceId]);

  return (
    <Panel title="Players">
      <p>Source: console list output parsed by the daemon.</p>
      {state.kind === "offline" ? (
        <p role="alert">Server offline: {state.message}</p>
      ) : (
        <StateView state={state} label="players">
          {(rows) => (
            <Table>
              <THead>
                <TR>
                  <TH>Player</TH>
                </TR>
              </THead>
              <TBody>
                {rows.map((player) => (
                  <TR key={player.name}>
                    <TD>{player.name}</TD>
                  </TR>
                ))}
              </TBody>
            </Table>
          )}
        </StateView>
      )}
    </Panel>
  );
}
