// DeployControl: pick a registered build output and an instance the
// principal may deploy to, then run the deploy operation with live progress.
// The Projects page owns fetching; this control owns the operation run.

import { useCallback, useEffect, useRef, useState } from "react";
import { ApiError, type Client } from "../api/client";
import type { Instance, Operation } from "../api/types";
import { StateView } from "../ui/StateView";
import { classifyError, type ViewState } from "../ui/state";
import { Button } from "./ui/Button";
import { Panel } from "./ui/Panel";

/** BuildOutput is one registered project build artifact. */
export interface BuildOutput {
  /** Jar path handed to POST /instances/{id}/deploy. */
  path: string;
  /** Select label (falls back to the path). */
  label: string;
}

/**
 * deployTargets is the deploy authority matrix as a filter: an admin may
 * deploy to any instance; an agent only to its own temporary ones (the
 * instances list is already scoped to the caller).
 */
function deployTargets(instances: Instance[], credentialClass: string): Instance[] {
  if (credentialClass === "admin") return instances;
  return instances.filter((i) => i.Category === "temporary");
}

/** OperationRun is the state of one operation started from a control.
 * blocked keeps the API error code so callers can tell a scope denial from
 * any other 4xx the shared classifier maps to denied. */
export type OperationRun =
  | { kind: "idle" }
  | { kind: "running"; op: Operation }
  | { kind: "done"; op: Operation }
  | { kind: "blocked"; state: ViewState<never>; code?: string; status?: number };

/**
 * useOperationRun starts an operation and polls it through the typed client,
 * keeping the latest snapshot for progress rendering. It resolves with the
 * terminal operation, or null when the start/poll was blocked or aborted.
 */
export function useOperationRun(client: Client) {
  const [run, setRun] = useState<OperationRun>({ kind: "idle" });
  const abortRef = useRef<AbortController | null>(null);

  // Leaving the screen aborts the in-flight poll so the daemon stops being hit.
  useEffect(() => () => abortRef.current?.abort(), []);

  const start = useCallback(
    async (starter: () => Promise<Operation>): Promise<Operation | null> => {
      abortRef.current?.abort();
      const controller = new AbortController();
      abortRef.current = controller;
      try {
        const op = await starter();
        if (controller.signal.aborted) return null;
        setRun({ kind: "running", op });
        const done = await client.operations.poll(op.ID, {
          signal: controller.signal,
          onProgress: (snapshot) => {
            if (!controller.signal.aborted) setRun({ kind: "running", op: snapshot });
          },
        });
        if (controller.signal.aborted) return null;
        setRun({ kind: "done", op: done });
        return done;
      } catch (err: unknown) {
        // An aborted poll is a deliberate stop, not a failure to show.
        if (controller.signal.aborted) return null;
        setRun({
          kind: "blocked",
          state: classifyError(err),
          code: err instanceof ApiError ? err.code : undefined,
          status: err instanceof ApiError ? err.status : undefined,
        });
        return null;
      }
    },
    [client],
  );

  return { run, start };
}

/** percent clamps the daemon's integer progress to a bar width. */
function percent(op: Operation): number {
  return Math.max(0, Math.min(100, op.Progress));
}

/** OperationView renders one run: progress while it runs, failure detail
 * (code, message, diagnostics) when it fails, the shared state when blocked. */
export function OperationView({ run }: { run: OperationRun }) {
  switch (run.kind) {
    case "idle":
      return null;
    case "blocked":
      return (
        <StateView state={run.state} label="the operation">
          {() => null}
        </StateView>
      );
    case "running":
    case "done": {
      const { op } = run;
      return (
        <div data-testid="operation-run">
          <p role={op.State === "failed" ? "alert" : "status"}>
            Operation {op.ID}: {op.State} ({percent(op)}%)
          </p>
          <progress value={percent(op)} max={100} />
          {op.State === "failed" && op.Error && (
            <p role="alert">
              {op.Error.Code}: {op.Error.Message}
              {op.Error.Diagnostics && ` - ${op.Error.Diagnostics}`}
            </p>
          )}
        </div>
      );
    }
  }
}

export interface DeployControlProps {
  client: Client;
  /** Registered build outputs from the projects list. */
  artifacts: BuildOutput[];
  /** Instances visible to the principal. */
  instances: Instance[];
  /** APIConfig Class: "admin" or "agent". */
  credentialClass: string;
}

/** DeployControl is the artifact + target picker and its deploy action.
 * Deploy is synchronous on the daemon (restart + verify) and answers 204, so
 * there is no operation to poll: the control is busy until the call settles. */
export function DeployControl({ client, artifacts, instances, credentialClass }: DeployControlProps) {
  const targets = deployTargets(instances, credentialClass);
  const [artifact, setArtifact] = useState("");
  const [target, setTarget] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [done, setDone] = useState<string | null>(null);

  const deploy = async () => {
    setBusy(true);
    setError(null);
    setDone(null);
    try {
      await client.projects.deploy(target, artifact);
      setDone(`Deployed ${artifact} to ${target}.`);
    } catch (err: unknown) {
      setError(
        err instanceof ApiError
          ? `${err.code}: ${err.message}`
          : err instanceof Error
            ? err.message
            : String(err),
      );
    } finally {
      setBusy(false);
    }
  };

  return (
    <Panel title="Deploy">
      <label>
        Artifact{" "}
        <select value={artifact} onChange={(e) => setArtifact(e.target.value)} disabled={busy}>
          <option value="">Select a build output…</option>
          {artifacts.map((a) => (
            <option key={a.path} value={a.path}>
              {a.label}
            </option>
          ))}
        </select>
      </label>{" "}
      <label>
        Target instance{" "}
        <select value={target} onChange={(e) => setTarget(e.target.value)} disabled={busy}>
          <option value="">Select an instance…</option>
          {targets.map((i) => (
            <option key={i.ID} value={i.ID}>
              {i.ID} ({i.State})
            </option>
          ))}
        </select>
      </label>{" "}
      <Button
        variant="primary"
        onClick={() => void deploy()}
        disabled={busy || !artifact || !target}
        loading={busy}
      >
        Deploy
      </Button>
      {artifacts.length === 0 && <p role="status">No registered build outputs.</p>}
      {targets.length === 0 && <p role="status">No deployable instances.</p>}
      {done && <p role="status">{done}</p>}
      {error && <p role="alert">{error}</p>}
    </Panel>
  );
}
