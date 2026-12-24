// InstanceDetailHeader: the persistent header above the detail tabs. Identity
// (id, state, owner, ports) comes from GET /instances/{id}; lifecycle actions
// run through the shared operation poller, and destroy sits behind a danger
// confirmation that spells out what is deleted.

import { useEffect, useState } from "react";
import type { Client } from "../api/client";
import type { Instance, Operation } from "../api/types";
import { OperationView, useOperationRun } from "./DeployControl";
import { formatUptime, lifecycleActions, portsOf } from "./InstanceCard";
import { Button } from "./ui/Button";
import { ConfirmDialog } from "./ui/ConfirmDialog";
import { MetricCard } from "./ui/MetricCard";
import { Panel } from "./ui/Panel";
import { StatusBadge } from "./ui/StatusBadge";
import { Toast } from "./ui/Toast";
import { useToast } from "./ui/useToast";
import { StateView } from "../ui/StateView";
import { classifyError, loading, type ViewState } from "../ui/state";

export interface InstanceDetailHeaderProps {
  client: Client;
  instanceId: string;
  /** Returns to the Instances list (also used once a destroy succeeds). */
  onBack: () => void;
  /** Called after a lifecycle action so the open tab refetches. */
  onChanged?: () => void;
}

/** failureText keeps the daemon's code next to its message. */
function failureText(op: Operation): string {
  const error = op.Error;
  return error ? `${error.Code}: ${error.Message}` : `operation ${op.ID} failed`;
}

export function InstanceDetailHeader({
  client,
  instanceId,
  onBack,
  onChanged,
}: InstanceDetailHeaderProps) {
  const [state, setState] = useState<ViewState<Instance>>(loading());
  const [attempt, setAttempt] = useState(0);
  const [confirming, setConfirming] = useState(false);
  const { run, start } = useOperationRun(client);
  const { toast, notify, dismiss } = useToast();
  const busy = run.kind === "running";

  useEffect(() => {
    let cancelled = false;
    // A refetch keeps the header on screen; only the first load is loading.
    setState((previous) => (previous.kind === "ready" ? previous : loading()));
    client.instances
      .get(instanceId)
      .then((instance) => {
        if (!cancelled) setState({ kind: "ready", data: instance });
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, instanceId, attempt]);

  const runAction = async (label: string, starter: () => Promise<Operation>) => {
    const done = await start(starter);
    if (!done) return;
    if (done.State === "failed") notify(`${label} failed: ${failureText(done)}`, "danger");
    else notify(`${label} succeeded.`, "success");
    setAttempt((n) => n + 1);
    onChanged?.();
  };

  const destroy = async () => {
    setConfirming(false);
    const done = await start(() => client.instances.destroy(instanceId));
    if (!done) return;
    if (done.State === "failed") {
      notify(`Destroy failed: ${failureText(done)}`, "danger");
      setAttempt((n) => n + 1);
      return;
    }
    notify(`Instance ${instanceId} destroyed.`, "success");
    onBack();
  };

  return (
    <div className="page-stack">
      <StateView state={state} label="instance">
        {(instance) => {
          const actions = lifecycleActions(instance.State);
          const ports = portsOf(instance.Slot);
          return (
            <Panel
              title={<span data-testid="detail-instance-id">{instance.ID}</span>}
              actions={
                <div className="row-actions">
                  {actions.start && (
                    <Button
                      size="sm"
                      disabled={busy}
                      onClick={() => void runAction("Start", () => client.lifecycle.start(instance.ID))}
                    >
                      Start
                    </Button>
                  )}
                  {actions.stop && (
                    <Button
                      size="sm"
                      disabled={busy}
                      onClick={() => void runAction("Stop", () => client.lifecycle.stop(instance.ID))}
                    >
                      Stop
                    </Button>
                  )}
                  {actions.restart && (
                    <Button
                      size="sm"
                      disabled={busy}
                      onClick={() =>
                        void runAction("Restart", () => client.lifecycle.restart(instance.ID))
                      }
                    >
                      Restart
                    </Button>
                  )}
                  <Button size="sm" variant="danger" disabled={busy} onClick={() => setConfirming(true)}>
                    Destroy
                  </Button>
                </div>
              }
            >
              <div className="metric-row">
                <MetricCard
                  label="State"
                  value={
                    <span data-testid="detail-state">
                      <StatusBadge state={instance.State} />
                    </span>
                  }
                />
                <MetricCard label="Owner" value={instance.Owner} />
                <MetricCard
                  label="Ports"
                  value={
                    <span data-testid="detail-ports">
                      game {ports.game} · mcp {ports.devMCP} · ws {ports.paperWS}
                    </span>
                  }
                />
                <MetricCard label="Heap" value={`${instance.HeapMB} MB`} />
                <MetricCard
                  label="Uptime"
                  value={
                    instance.State.toUpperCase() === "READY"
                      ? formatUptime(instance.LastActivity)
                      : "not running"
                  }
                />
              </div>
            </Panel>
          );
        }}
      </StateView>
      <OperationView run={run} />
      {toast && <Toast message={toast.message} tone={toast.tone} onDismiss={dismiss} />}
      <ConfirmDialog
        open={confirming}
        danger
        title={`Destroy instance ${instanceId}?`}
        description="This permanently deletes the instance's server directory, its world, plugins, logs and every file it owns. It cannot be undone."
        confirmLabel="Destroy instance"
        onConfirm={() => void destroy()}
        onCancel={() => setConfirming(false)}
      />
    </div>
  );
}
