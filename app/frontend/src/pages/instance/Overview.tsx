// Overview: one instance's real state (state, ports, heap, Java, owner,
// directory, expiry) plus the instance-scoped actions the daemon actually
// serves: snapshot, world reset (danger confirm) and baseline capture.
// Everything comes from GET /instances/{id}, GET /java and the typed client;
// a refused action keeps the daemon's code (INVALID_STATE included) visible.

import { useEffect, useState } from "react";
import { ApiError, operationError, type Client } from "../../api/client";
import type { Instance, JavaList, Operation } from "../../api/types";
import { Button } from "../../components/ui/Button";
import { ConfirmDialog } from "../../components/ui/ConfirmDialog";
import { Field } from "../../components/ui/Field";
import { MetricCard } from "../../components/ui/MetricCard";
import { Panel } from "../../components/ui/Panel";
import { StatusBadge } from "../../components/ui/StatusBadge";
import { Toast } from "../../components/ui/Toast";
import { useToast } from "../../components/ui/useToast";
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

/** errorText keeps the daemon's code next to its message. */
function errorText(err: unknown): string {
  if (err instanceof ApiError) return `${err.code}: ${err.message}`;
  return err instanceof Error ? err.message : String(err);
}

export function Overview({ client, instanceId }: OverviewProps) {
  const [state, setState] = useState<ViewState<OverviewData>>(loading());
  const [attempt, setAttempt] = useState(0);
  const [busy, setBusy] = useState<string | null>(null);
  const [confirmReset, setConfirmReset] = useState(false);
  const [baselineKind, setBaselineKind] = useState("baseline");
  const { toast, notify, dismiss } = useToast();

  useEffect(() => {
    let cancelled = false;
    // A refetch keeps the current data on screen; only the first load is loading.
    setState((previous) => (previous.kind === "ready" ? previous : loading()));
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
  }, [client, instanceId, attempt]);

  // runDirect reports the daemon's own answer for a synchronous route.
  const runDirect = async (label: string, call: () => Promise<unknown>) => {
    setBusy(label);
    try {
      await call();
      notify(`${label} succeeded.`, "success");
      setAttempt((n) => n + 1);
    } catch (err: unknown) {
      notify(`${label} failed: ${errorText(err)}`, "danger");
    } finally {
      setBusy(null);
    }
  };

  // runOperation waits for a detached operation: the 202 reply is only the
  // start, so success (and the refresh) waits for a terminal poll.
  const runOperation = async (label: string, call: () => Promise<Operation>) => {
    setBusy(label);
    try {
      const op = await call();
      const done = await client.operations.poll(op.ID);
      const failure = operationError(done);
      if (failure) {
        notify(`${label} failed: ${failure}`, "danger");
        return;
      }
      notify(`${label} succeeded.`, "success");
      setAttempt((n) => n + 1);
    } catch (err: unknown) {
      notify(`${label} failed: ${errorText(err)}`, "danger");
    } finally {
      setBusy(null);
    }
  };

  const reset = async () => {
    setConfirmReset(false);
    await runDirect("Reset", () => client.snapshots.reset(instanceId, { mode: "world" }));
  };

  return (
    <section className="page-stack">
      <StateView state={state} label="instance">
        {({ instance, java }) => {
          const stopped = instance.State.toUpperCase() === "STOPPED";
          return (
            <>
              <Panel title="Instance">
                <div className="metric-row">
                  <MetricCard
                    label="State"
                    value={
                      <span data-testid="overview-state">
                        <StatusBadge state={instance.State} />
                      </span>
                    }
                  />
                  <MetricCard
                    label="Ports"
                    value={
                      <span data-testid="overview-ports">
                        game {instance.Slot.Game} · developer MCP {instance.Slot.DevMCP} · PaperWS{" "}
                        {instance.Slot.PaperWS}
                      </span>
                    }
                  />
                  <MetricCard label="Heap" value={<span data-testid="overview-heap">{instance.HeapMB} MB</span>} />
                  <MetricCard
                    label="Java"
                    value={
                      <span data-testid="overview-java">
                        {java.runtimes.length === 0
                          ? "no Java runtime installed"
                          : java.runtimes
                              .map((runtime) => `Java ${runtime.Major} (${runtime.Version})`)
                              .join(", ")}
                      </span>
                    }
                  />
                  <MetricCard label="Owner" value={instance.Owner} />
                  <MetricCard label="Directory" value={instance.Dir} />
                  <MetricCard label="Expires" value={instance.ExpiresAt || "-"} />
                </div>
              </Panel>

              <Panel title="Snapshot">
                <p>
                  Captures the stopped instance's world, config and plugin data as a sanitized
                  snapshot. The daemon starts a detached operation and this page waits for it
                  to finish.
                </p>
                <Button
                  disabled={!stopped || busy !== null}
                  loading={busy === "Snapshot"}
                  onClick={() =>
                    void runOperation("Snapshot", () =>
                      client.snapshots.snapshot(instanceId, "snapshot"),
                    )
                  }
                >
                  Capture snapshot
                </Button>
                {!stopped && (
                  <p role="status">
                    The instance is {instance.State}: the daemon refuses capture unless it is
                    STOPPED (INVALID_STATE).
                  </p>
                )}
              </Panel>

              <Panel title="Reset world">
                <p>
                  Mode <code>world</code> is the only mode the daemon accepts. It deletes the
                  world and dimension directories and the logs, after taking a verified safety
                  snapshot. plugins/, config/, server.properties and ops.json are kept.
                </p>
                <Field label="Mode" htmlFor="reset-mode">
                  <select id="reset-mode" value="world" disabled>
                    <option value="world">world</option>
                  </select>
                </Field>
                <Button
                  variant="danger"
                  disabled={!stopped || busy !== null}
                  onClick={() => setConfirmReset(true)}
                >
                  Reset world
                </Button>
                {!stopped && (
                  <p role="status">
                    Reset requires a STOPPED instance; the daemon answers INVALID_STATE otherwise.
                  </p>
                )}
              </Panel>

              <Panel title="Baseline">
                <p>
                  Captures a reusable baseline of the stopped instance's server tree. The daemon
                  accepts kind <code>baseline</code> or <code>snapshot</code>.
                </p>
                <Field label="Kind" htmlFor="baseline-kind">
                  <select
                    id="baseline-kind"
                    value={baselineKind}
                    onChange={(event) => setBaselineKind(event.target.value)}
                  >
                    <option value="baseline">baseline</option>
                    <option value="snapshot">snapshot</option>
                  </select>
                </Field>
                <Button
                  disabled={!stopped || busy !== null}
                  loading={busy === "Baseline"}
                  onClick={() =>
                    void runOperation("Baseline", () =>
                      client.baselines.create({ instance_id: instanceId, kind: baselineKind }),
                    )
                  }
                >
                  Create baseline
                </Button>
              </Panel>
            </>
          );
        }}
      </StateView>

      {toast && <Toast message={toast.message} tone={toast.tone} onDismiss={dismiss} />}

      <ConfirmDialog
        open={confirmReset}
        danger
        title={`Reset ${instanceId}?`}
        description="This deletes the world and dimension directories and the logs of this instance. The daemon takes a safety snapshot first, but the deleted files are gone from the instance. The instance must be STOPPED."
        confirmLabel="Reset world now"
        onConfirm={() => void reset()}
        onCancel={() => setConfirmReset(false)}
      />
    </section>
  );
}
