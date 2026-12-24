// Overview: the first destination - daemon status, instance counts, the most
// recently active instances and the latest agent activity. Every value comes
// from a real client call; panels without data show an intentional empty state.

import { useEffect, useState } from "react";
import { Activity, Server } from "lucide-react";
import type { Client } from "../api/client";
import type { Event, Health, Instance, SystemInfo } from "../api/types";
import { EmptyState } from "../components/ui/EmptyState";
import { MetricCard } from "../components/ui/MetricCard";
import { Panel } from "../components/ui/Panel";
import { StatusBadge } from "../components/ui/StatusBadge";
import { Table, TBody, TD, TH, THead, TR } from "../components/ui/Table";
import { StateView } from "../ui/StateView";
import { classifyError, loading, type ViewState } from "../ui/state";

export interface OverviewPageProps {
  client: Client;
  /** Events-stream problem shown above the panels. */
  stale?: string | null;
  /** Bumped on resync: refetch full state. */
  refreshKey?: number;
  /** Called when a recently active instance is clicked. */
  onSelect?: (id: string) => void;
}

interface OverviewData {
  health: Health;
  info: SystemInfo;
  instances: Instance[];
  activity: Event[];
}

/** formatSeconds renders a daemon uptime without inventing extra precision. */
export function formatSeconds(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds < 0) return "unknown";
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  if (hours > 0) return `${hours}h ${minutes}m`;
  if (minutes > 0) return `${minutes}m`;
  return `${Math.floor(seconds)}s`;
}

const timestamp = (value: string): number => {
  const parsed = Date.parse(value);
  return Number.isFinite(parsed) ? parsed : 0;
};

export function OverviewPage({ client, stale, refreshKey = 0, onSelect }: OverviewPageProps) {
  const [state, setState] = useState<ViewState<OverviewData>>(loading());

  useEffect(() => {
    let cancelled = false;
    setState(loading());
    Promise.all([
      client.health(),
      client.systemInfo(),
      client.instances.list(),
      client.activity({ limit: 5 }),
    ])
      .then(([health, info, instances, activity]) => {
        if (!cancelled) {
          setState({
            kind: "ready",
            data: { health, info, instances, activity: activity.items },
          });
        }
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, refreshKey]);

  return (
    <section className="page-stack">
      {stale && <p role="alert">{stale}</p>}
      <StateView state={state} label="overview">
        {(data) => <OverviewPanels data={data} onSelect={onSelect} />}
      </StateView>
    </section>
  );
}

function OverviewPanels({
  data,
  onSelect,
}: {
  data: OverviewData;
  onSelect?: (id: string) => void;
}) {
  const count = (match: (instance: Instance) => boolean) =>
    data.instances.filter(match).length;
  const running = count((i) => i.State.toUpperCase() === "READY");
  const stopped = count((i) => i.State.toUpperCase() === "STOPPED");
  const other = data.instances.length - running - stopped;
  const recent = [...data.instances]
    .sort((a, b) => timestamp(b.LastActivity) - timestamp(a.LastActivity))
    .slice(0, 5);

  return (
    <>
      <Panel title="Daemon">
        <div className="metric-row">
          <MetricCard label="Status" value={data.health.status} />
          <MetricCard
            label="Version"
            value={data.info.version}
            hint={data.info.commit || undefined}
          />
          <MetricCard label="Platform" value={data.info.platform} />
          <MetricCard label="Uptime" value={formatSeconds(data.info.uptime_seconds)} />
        </div>
      </Panel>

      <Panel title="Instances">
        <div className="metric-row">
          <MetricCard label="Running" value={running} hint="READY" />
          <MetricCard label="Stopped" value={stopped} hint="STOPPED" />
          <MetricCard label="Other" value={other} hint="starting, failed, …" />
        </div>
      </Panel>

      <Panel title="Recently active">
        {recent.length === 0 ? (
          <EmptyState
            icon={Server}
            title="No instances yet"
            description="Create an instance to see it here."
          />
        ) : (
          <Table>
            <THead>
              <TR>
                <TH>Instance</TH>
                <TH>State</TH>
                <TH>Owner</TH>
                <TH>Last activity</TH>
              </TR>
            </THead>
            <TBody>
              {recent.map((instance) => (
                <TR
                  key={instance.ID}
                  className="is-clickable"
                  tabIndex={0}
                  onClick={() => onSelect?.(instance.ID)}
                  onKeyDown={(event) => {
                    if (event.key === "Enter" || event.key === " ") {
                      event.preventDefault();
                      onSelect?.(instance.ID);
                    }
                  }}
                >
                  <TD>{instance.ID}</TD>
                  <TD>
                    <StatusBadge state={instance.State} />
                  </TD>
                  <TD>{instance.Owner}</TD>
                  <TD>{instance.LastActivity}</TD>
                </TR>
              ))}
            </TBody>
          </Table>
        )}
      </Panel>

      <Panel title="Recent activity">
        {data.activity.length === 0 ? (
          <EmptyState
            icon={Activity}
            title="No activity yet"
            description="Agent actions appear here as they happen."
          />
        ) : (
          <Table>
            <THead>
              <TR>
                <TH>Owner</TH>
                <TH>Action</TH>
                <TH>Result</TH>
              </TR>
            </THead>
            <TBody>
              {data.activity.map((event) => (
                <TR key={event.seq}>
                  <TD>{event.owner || "unknown owner"}</TD>
                  <TD>{event.action || event.type}</TD>
                  <TD>{event.result || "event"}</TD>
                </TR>
              ))}
            </TBody>
          </Table>
        )}
      </Panel>
    </>
  );
}
