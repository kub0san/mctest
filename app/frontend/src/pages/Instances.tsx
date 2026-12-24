// Instances: the managed-server table with search, a state filter, lifecycle
// actions (start/stop/restart through the operation poller) and row navigation.
// Fetching goes through the typed client; the shared ViewState carries
// loading/denied/disconnected/stale.

import { useEffect, useState } from "react";
import { Server } from "lucide-react";
import type { Client } from "../api/client";
import type { Instance, Operation } from "../api/types";
import { OperationView, useOperationRun } from "../components/DeployControl";
import { formatUptime, lifecycleActions, portsOf } from "../components/InstanceCard";
import { Button } from "../components/ui/Button";
import { EmptyState } from "../components/ui/EmptyState";
import { Field } from "../components/ui/Field";
import { StatusBadge } from "../components/ui/StatusBadge";
import { Table, TBody, TD, TH, THead, TR } from "../components/ui/Table";
import { Toast } from "../components/ui/Toast";
import { useToast } from "../components/ui/useToast";
import { StateView } from "../ui/StateView";
import { classifyError, loading, type ViewState } from "../ui/state";

export interface InstancesProps {
  client: Client;
  /** Events-stream problem shown above the list. */
  stale?: string | null;
  /** Bumped on resync: refetch full state. */
  refreshKey?: number;
  /** Called when a row is clicked; the shell uses it to open instance detail. */
  onSelect?: (id: string) => void;
  /** Opens the create wizard; rendered as the page's primary action. */
  onCreate?: () => void;
}

/** lifecycleActions is the state gate for the row buttons: re-exported from
 * InstanceCard so the detail header and this table share one rule. */
export { lifecycleActions };

/** matches narrows a row by the free-text search over id and owner. */
function matches(instance: Instance, query: string): boolean {
  const q = query.trim().toLowerCase();
  if (!q) return true;
  return (
    instance.ID.toLowerCase().includes(q) || instance.Owner.toLowerCase().includes(q)
  );
}

export function Instances({
  client,
  stale,
  refreshKey = 0,
  onSelect,
  onCreate,
}: InstancesProps) {
  const [state, setState] = useState<ViewState<Instance[]>>(loading());
  const [filter, setFilter] = useState("all");
  const [search, setSearch] = useState("");
  const [attempt, setAttempt] = useState(0);
  const { run, start } = useOperationRun(client);
  const { toast, notify, dismiss } = useToast();
  const busy = run.kind === "running";

  useEffect(() => {
    let cancelled = false;
    // A refetch keeps the current rows on screen; only the first load is loading.
    setState((prev) => (prev.kind === "ready" ? prev : loading()));
    client.instances
      .list()
      .then((rows) => {
        if (!cancelled) setState({ kind: "ready", data: rows });
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, refreshKey, attempt]);

  // runAction polls the started operation to its terminal state, then refetches
  // so the row reflects what the daemon actually did.
  const runAction = async (label: string, starter: () => Promise<Operation>) => {
    const done = await start(starter);
    if (!done) return;
    if (done.State === "failed") {
      const error = done.Error;
      notify(
        `${label} failed: ${error ? `${error.Code}: ${error.Message}` : done.ID}`,
        "danger",
      );
    } else {
      notify(`${label} succeeded.`, "success");
    }
    setAttempt((n) => n + 1);
  };

  const rows = state.kind === "ready" ? state.data : [];
  const states = [...new Set(rows.map((i) => i.State))].sort();
  const shown = rows.filter((i) => (filter === "all" || i.State === filter) && matches(i, search));

  return (
    <section className="page-stack">
      {stale && <p role="alert">{stale}</p>}
      {state.kind === "ready" && (
        <div className="toolbar">
          <Field label="Search instances" htmlFor="instance-search">
            <input
              id="instance-search"
              type="search"
              placeholder="id or owner"
              value={search}
              onChange={(event) => setSearch(event.target.value)}
            />
          </Field>
          <Field label="Filter by state" htmlFor="instance-state-filter">
            <select
              id="instance-state-filter"
              value={filter}
              onChange={(event) => setFilter(event.target.value)}
            >
              <option value="all">all</option>
              {states.map((s) => (
                <option key={s} value={s}>
                  {s}
                </option>
              ))}
            </select>
          </Field>
          {onCreate && (
            <Button variant="primary" onClick={onCreate}>
              Create instance
            </Button>
          )}
        </div>
      )}
      <OperationView run={run} />
      {toast && <Toast message={toast.message} tone={toast.tone} onDismiss={dismiss} />}
      <StateView state={state} label="instances">
        {(list) => {
          if (list.length === 0) {
            return (
              <EmptyState
                icon={Server}
                title="No instances yet"
                description="Create an instance to get started."
              />
            );
          }
          if (shown.length === 0) {
            return <p role="status">No instances in state {filter}.</p>;
          }
          return (
            <Table>
              <THead>
                <TR>
                  <TH>Instance</TH>
                  <TH>State</TH>
                  <TH>Owner</TH>
                  <TH>Ports</TH>
                  <TH>Heap</TH>
                  <TH>Uptime</TH>
                  <TH>Actions</TH>
                </TR>
              </THead>
              <TBody>
                {shown.map((instance) => {
                  const ports = portsOf(instance.Slot);
                  const actions = lifecycleActions(instance.State);
                  return (
                    <TR
                      key={instance.ID}
                      data-testid="instance-card"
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
                      <TD>
                        <strong>{instance.ID}</strong>
                      </TD>
                      <TD>
                        <span data-testid="instance-state">
                          <StatusBadge state={instance.State} />
                        </span>
                      </TD>
                      <TD>{instance.Owner}</TD>
                      <TD>
                        <span data-testid="instance-ports">
                          game {ports.game}, mcp {ports.devMCP}, ws {ports.paperWS}
                        </span>
                      </TD>
                      <TD>
                        <span data-testid="instance-heap">{instance.HeapMB} MB</span>
                      </TD>
                      <TD>
                        <span data-testid="instance-uptime">
                          {instance.State.toUpperCase() === "READY"
                            ? formatUptime(instance.LastActivity)
                            : "not running"}
                        </span>
                      </TD>
                      <TD>
                        <div
                          className="row-actions"
                          onClick={(event) => event.stopPropagation()}
                          onKeyDown={(event) => event.stopPropagation()}
                        >
                          {actions.start && (
                            <Button
                              size="sm"
                              disabled={busy}
                              onClick={() =>
                                void runAction("Start", () => client.lifecycle.start(instance.ID))
                              }
                            >
                              Start
                            </Button>
                          )}
                          {actions.stop && (
                            <Button
                              size="sm"
                              disabled={busy}
                              onClick={() =>
                                void runAction("Stop", () => client.lifecycle.stop(instance.ID))
                              }
                            >
                              Stop
                            </Button>
                          )}
                          {actions.restart && (
                            <Button
                              size="sm"
                              disabled={busy}
                              onClick={() =>
                                void runAction("Restart", () =>
                                  client.lifecycle.restart(instance.ID),
                                )
                              }
                            >
                              Restart
                            </Button>
                          )}
                        </div>
                      </TD>
                    </TR>
                  );
                })}
              </TBody>
            </Table>
          );
        }}
      </StateView>
    </section>
  );
}
