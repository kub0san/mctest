// Baselines: the captured snapshot/baseline inventory and a detail panel served
// by GET /baselines/{id}. The list route returns summary rows only (no
// manifest), so manifest-derived fields are read from the detail fetch. The
// wire shape is baseline.Baseline; baselineRow reads only fields it can verify
// and ignores the rest, so a daemon adding fields never breaks the page.

import { useEffect, useState } from "react";
import { Layers } from "lucide-react";
import { ApiError, operationError, type Client } from "../api/client";
import type { Baseline, Instance } from "../api/types";
import { Button } from "../components/ui/Button";
import { ConfirmDialog } from "../components/ui/ConfirmDialog";
import { EmptyState } from "../components/ui/EmptyState";
import { Field } from "../components/ui/Field";
import { MetricCard } from "../components/ui/MetricCard";
import { Panel } from "../components/ui/Panel";
import { StatusBadge } from "../components/ui/StatusBadge";
import { Table, TBody, TD, TH, THead, TR } from "../components/ui/Table";
import { Toast } from "../components/ui/Toast";
import { StateView } from "../ui/StateView";
import { classifyError, loading, type ViewState } from "../ui/state";

/** BaselineRow is the slice of a baseline this page renders. */
export interface BaselineRow {
  id: string;
  kind: string;
  state: string;
  instanceId: string;
  owner: string;
  createdAt: string;
  dir: string;
  files: number;
  jars: number;
  sanitized: boolean | null;
  partiallySanitized: boolean | null;
  allowedIdentities: string[];
  sanitizedCategories: string[];
  unsanitizedCategories: string[];
  /** Only present when the daemon reports it; otherwise "". */
  retention: string;
}

const text = (v: unknown): string => (typeof v === "string" ? v : "");

function stringList(v: unknown): string[] {
  return Array.isArray(v) ? v.filter((entry): entry is string => typeof entry === "string") : [];
}

function identityNames(v: unknown): string[] {
  if (!Array.isArray(v)) return [];
  const names: string[] = [];
  for (const entry of v) {
    if (typeof entry === "string") {
      names.push(entry);
      continue;
    }
    if (entry && typeof entry === "object") {
      const name = text((entry as Record<string, unknown>).name);
      if (name) names.push(name);
    }
  }
  return names;
}

const count = (v: unknown): number => (Array.isArray(v) ? v.length : 0);
const bool = (v: unknown): boolean | null => (typeof v === "boolean" ? v : null);

/** baselineRow narrows one wire baseline; unknown fields are ignored. */
export function baselineRow(raw: Baseline): BaselineRow {
  const record = raw as unknown as Record<string, unknown>;
  const manifest: Record<string, unknown> =
    raw.manifest && typeof raw.manifest === "object"
      ? (raw.manifest as unknown as Record<string, unknown>)
      : {};
  const retention =
    text(record.retention) ||
    text(record.retention_max) ||
    text(record.expires_at) ||
    text(manifest.retention);
  return {
    id: text(raw.id),
    kind: text(raw.kind),
    state: text(raw.state),
    instanceId: text(raw.instance_id),
    owner: text(raw.owner),
    createdAt: text(raw.created_at),
    dir: text(raw.dir),
    files: count(manifest.files),
    jars: count(manifest.jars),
    sanitized: bool(manifest.sanitized),
    partiallySanitized: bool(manifest.partially_sanitized),
    allowedIdentities: identityNames(manifest.allowed_identities),
    sanitizedCategories: stringList(manifest.sanitized_categories),
    unsanitizedCategories: stringList(manifest.unsanitized_categories),
    retention,
  };
}

export interface BaselinesProps {
  client: Client;
  /** Events-stream problem shown above the inventory. */
  stale?: string | null;
  /** Bumped on resync: refetch the inventory. */
  refreshKey?: number;
}

interface RestoreState {
  busy: boolean;
  message: string | null;
  error: string | null;
}

const IDLE_RESTORE: RestoreState = { busy: false, message: null, error: null };

export function Baselines({ client, stale, refreshKey = 0 }: BaselinesProps) {
  const [state, setState] = useState<ViewState<BaselineRow[]>>(loading());
  const [instances, setInstances] = useState<Instance[]>([]);
  const [instanceFilter, setInstanceFilter] = useState("");
  const [detail, setDetail] = useState<ViewState<BaselineRow> | null>(null);
  const [target, setTarget] = useState("");
  const [pending, setPending] = useState<BaselineRow | null>(null);
  const [restore, setRestore] = useState<RestoreState>(IDLE_RESTORE);
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    let cancelled = false;
    // A refetch keeps the current rows on screen; only the first load is loading.
    setState((prev) => (prev.kind === "ready" ? prev : loading()));
    Promise.all([client.baselines.list(), client.instances.list()])
      .then(([baselines, insts]) => {
        if (cancelled) return;
        setInstances(insts);
        setState({ kind: "ready", data: baselines.map(baselineRow) });
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, refreshKey, attempt]);

  const inspect = async (row: BaselineRow) => {
    setDetail(loading());
    setRestore(IDLE_RESTORE);
    try {
      const narrowed = baselineRow(await client.baselines.get(row.id));
      setDetail({ kind: "ready", data: narrowed });
      setTarget(narrowed.instanceId);
    } catch (err: unknown) {
      setDetail(classifyError(err));
    }
  };

  const restoreNow = async () => {
    const row = pending;
    if (!row || !target) return;
    setPending(null);
    setRestore({ busy: true, message: null, error: null });
    try {
      // The 202 is only the start: report the outcome of the terminal poll.
      const op = await client.baselines.restore(row.id, { instance_id: target });
      const done = await client.operations.poll(op.ID);
      const failure = operationError(done);
      if (failure) {
        setRestore({ busy: false, message: null, error: failure });
        return;
      }
      setRestore({ busy: false, message: `Baseline ${row.id} restored to ${target}.`, error: null });
      setAttempt((n) => n + 1);
    } catch (err: unknown) {
      // Surface the daemon's refusal verbatim: INVALID_STATE means the
      // instance was not STOPPED, and that is the operator's to fix.
      const error =
        err instanceof ApiError
          ? `${err.code}: ${err.message}`
          : err instanceof Error
            ? err.message
            : String(err);
      setRestore({ busy: false, message: null, error });
    }
  };

  const rows = state.kind === "ready" ? state.data : [];
  const query = instanceFilter.trim().toLowerCase();
  const shown = query
    ? rows.filter((row) => row.instanceId.toLowerCase().includes(query))
    : rows;

  return (
    <section className="page-stack">
      {stale && <p role="alert">{stale}</p>}

      <Panel
        title="Baselines"
        actions={
          state.kind === "ready" ? (
            <Field label="Filter by instance" htmlFor="baseline-instance-filter">
              <input
                id="baseline-instance-filter"
                type="search"
                placeholder="instance id"
                value={instanceFilter}
                onChange={(event) => setInstanceFilter(event.target.value)}
              />
            </Field>
          ) : undefined
        }
      >
        <StateView state={state} label="baselines">
          {() =>
            shown.length === 0 ? (
              <EmptyState
                icon={Layers}
                title={rows.length === 0 ? "No baselines yet" : "No baselines for this instance"}
                description={
                  rows.length === 0
                    ? "Baselines captured from stopped instances appear here."
                    : "Clear the filter to see every baseline."
                }
              />
            ) : (
              <Table>
                <THead>
                  <TR>
                    <TH>Baseline</TH>
                    <TH>Kind</TH>
                    <TH>State</TH>
                    <TH>Instance</TH>
                    <TH>Owner</TH>
                    <TH>Created</TH>
                  </TR>
                </THead>
                <TBody>
                  {shown.map((row) => (
                    <TR
                      key={row.id}
                      data-testid="baseline-row"
                      className="is-clickable"
                      tabIndex={0}
                      onClick={() => void inspect(row)}
                      onKeyDown={(event) => {
                        if (event.key === "Enter" || event.key === " ") {
                          event.preventDefault();
                          void inspect(row);
                        }
                      }}
                    >
                      <TD>
                        <strong>{row.id}</strong>
                      </TD>
                      <TD>{row.kind}</TD>
                      <TD>
                        <StatusBadge state={row.state} />
                      </TD>
                      <TD>{row.instanceId || "-"}</TD>
                      <TD>{row.owner}</TD>
                      <TD>{row.createdAt}</TD>
                    </TR>
                  ))}
                </TBody>
              </Table>
            )
          }
        </StateView>
      </Panel>

      {detail && (
        <Panel title="Baseline detail">
          <StateView state={detail} label="baseline">
            {(row) => (
              <>
                <div className="metric-row">
                  <MetricCard label="Kind" value={row.kind} />
                  <MetricCard label="State" value={<StatusBadge state={row.state} />} />
                  <MetricCard label="Instance" value={row.instanceId || "-"} />
                  <MetricCard label="Owner" value={row.owner} />
                  <MetricCard label="Created" value={row.createdAt} />
                  <MetricCard label="Retention" value={row.retention || "not reported"} />
                  <MetricCard label="Files" value={row.files} hint={`${row.jars} jars recorded`} />
                  <MetricCard
                    label="Sanitized"
                    value={
                      row.sanitized === null ? "not reported" : row.sanitized ? "yes" : "no"
                    }
                    hint={row.partiallySanitized ? "partially sanitized" : undefined}
                  />
                </div>
                {row.allowedIdentities.length > 0 && (
                  <p>Allowed identities: {row.allowedIdentities.join(", ")}</p>
                )}
                {row.sanitizedCategories.length > 0 && (
                  <p>Sanitized categories: {row.sanitizedCategories.join(", ")}</p>
                )}
                {row.unsanitizedCategories.length > 0 && (
                  <p>Unsanitized categories: {row.unsanitizedCategories.join(", ")}</p>
                )}

                <Field label="Restore into instance" htmlFor="baseline-restore-target">
                  <select
                    id="baseline-restore-target"
                    value={target}
                    onChange={(event) => setTarget(event.target.value)}
                    disabled={restore.busy}
                  >
                    <option value="">Select an instance…</option>
                    {target && !instances.some((i) => i.ID === target) && (
                      <option value={target}>{target} (from baseline)</option>
                    )}
                    {instances.map((instance) => (
                      <option key={instance.ID} value={instance.ID}>
                        {instance.ID} ({instance.State})
                      </option>
                    ))}
                  </select>
                </Field>
                <Button
                  variant="danger"
                  disabled={!target || restore.busy}
                  loading={restore.busy}
                  onClick={() => setPending(row)}
                >
                  Restore baseline
                </Button>
                {restore.message && (
                  <Toast
                    message={restore.message}
                    tone="success"
                    onDismiss={() => setRestore(IDLE_RESTORE)}
                  />
                )}
                {restore.error && (
                  <Toast
                    message={restore.error}
                    tone="danger"
                    onDismiss={() => setRestore(IDLE_RESTORE)}
                  />
                )}
              </>
            )}
          </StateView>
        </Panel>
      )}

      <ConfirmDialog
        open={pending !== null}
        danger
        title="Restore this baseline?"
        description={
          pending
            ? `Restoring ${pending.id} overwrites the world and server files of ${
                target || "the selected instance"
              }. The instance must be STOPPED - the daemon refuses to restore into a running instance.`
            : undefined
        }
        confirmLabel="Restore"
        onConfirm={() => void restoreNow()}
        onCancel={() => setPending(null)}
      />
    </section>
  );
}
