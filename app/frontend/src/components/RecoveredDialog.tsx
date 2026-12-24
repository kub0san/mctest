// RecoveredDialog: the blocking RECOVERED gate. After a startup recovery the
// daemon holds starts until an admin confirms; RECOVERED (verified backup) and
// RECOVERED_REBUILD (mirrors + directory scan) are explained differently, and
// unresolved port conflicts are listed because they block starts too.

import { useEffect, useRef, useState } from "react";
import { ApiError, type Client } from "../api/client";
import type { RecoveryReport } from "../api/types";

const MODE_COPY: Record<string, { title: string; explanation: string }> = {
  RECOVERED: {
    title: "State recovered from a verified backup",
    explanation:
      "The database was missing or corrupt, so the daemon restored the newest verified backup. Review the report and any conflicts, then confirm to start instances.",
  },
  RECOVERED_REBUILD: {
    title: "State rebuilt from instance mirrors",
    explanation:
      "No verified backup was available, so the daemon rebuilt the database from each instance's instance.json mirror and a directory scan. Baselines or artifact references may be missing: review the report before starting anything.",
  },
};

export interface RecoveredDialogProps {
  client: Client;
  /** From the APIConfig binding's Class: only admin may confirm. */
  isAdmin: boolean;
  /** Fires once the recovery is confirmed so the caller can unlock start. */
  onConfirmed?: () => void;
}

export function RecoveredDialog({ client, isAdmin, onConfirmed }: RecoveredDialogProps) {
  const [report, setReport] = useState<RecoveryReport | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const notified = useRef(false);

  useEffect(() => {
    let cancelled = false;
    setError("");
    client.recovery
      .get()
      .then((r) => {
        if (!cancelled) setReport(r);
      })
      .catch((err: unknown) => {
        // A failed fetch keeps the gate closed; the operator retries instead.
        if (!cancelled) setError(err instanceof Error ? err.message : String(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, attempt]);

  const conflicts = report?.conflicts ?? [];
  const copy = report ? MODE_COPY[report.mode] : undefined;
  const title = !report
    ? "Checking recovery state"
    : (copy?.title ??
      (report.mode === "NORMAL"
        ? "Port conflicts block starting"
        : "Recovery state requires review"));
  const explanation =
    copy?.explanation ??
    (report?.mode === "NORMAL"
      ? "The daemon found ports held by another process; starts are refused until the conflicts are resolved."
      : "The daemon reported a recovery mode this UI does not know. Review the report and conflicts before starting anything.");
  // Fail closed: a failed fetch, an unconfirmed recovery, an unknown mode or
  // any unresolved port conflict keeps starts blocked (the daemon's Gate agrees).
  const open =
    !report || conflicts.length > 0 || (!report.confirmed && report.mode !== "NORMAL");

  useEffect(() => {
    if (!open && !notified.current) {
      notified.current = true;
      onConfirmed?.();
    }
  }, [open, onConfirmed]);

  if (!open) return null;

  const confirm = async () => {
    if (!report) return;
    setBusy(true);
    setError("");
    try {
      setReport(await client.recovery.confirm(report.report_path ?? ""));
    } catch (err) {
      if (err instanceof ApiError && err.code === "CONFLICT") {
        setError("Unresolved port conflicts remain; starting stays blocked.");
        try {
          setReport(await client.recovery.get());
        } catch {
          // Keep the previous report if the refresh also fails.
        }
      } else {
        setError(err instanceof Error ? err.message : String(err));
      }
    } finally {
      setBusy(false);
    }
  };

  const blocked = report?.blocked_instances ?? [];

  return (
    <div role="dialog" aria-modal="true" aria-labelledby="recovery-title" data-testid="recovery-dialog" style={backdrop}>
      <div style={panel}>
        <h2 id="recovery-title" data-testid="recovery-title" style={{ marginTop: 0 }}>
          {title}
        </h2>
        {report ? (
          <p data-testid="recovery-explanation">{explanation}</p>
        ) : (
          <p role="status">Checking recovery state...</p>
        )}
        {report?.report_path && (
          <p style={{ color: "#7f8bb5", fontSize: "0.85rem" }}>Report: {report.report_path}</p>
        )}
        {conflicts.length > 0 && (
          <div data-testid="recovery-conflicts">
            <h3>Unresolved port conflicts</h3>
            <ul>
              {conflicts.map((c) => (
                <li key={`${c.instance_id}:${c.port}:${c.role}`} data-testid="recovery-conflict">
                  {c.instance_id}: port {c.port} ({c.role})
                </li>
              ))}
            </ul>
          </div>
        )}
        {blocked.length > 0 && (
          <p data-testid="recovery-blocked">Blocked instances: {blocked.join(", ")}</p>
        )}
        {isAdmin ? (
          <button onClick={confirm} disabled={busy || !report}>
            {busy ? "Confirming..." : "Confirm recovery"}
          </button>
        ) : (
          <p role="status" data-testid="recovery-agent-note">
            An admin credential must confirm the recovery before anything can start.
          </p>
        )}
        {error && <p role="alert">{error}</p>}
        {!report && (
          <button onClick={() => setAttempt((n) => n + 1)} disabled={busy}>
            Retry status
          </button>
        )}
      </div>
    </div>
  );
}

const backdrop: React.CSSProperties = {
  position: "fixed",
  inset: 0,
  background: "rgba(3, 4, 10, 0.8)",
  display: "flex",
  alignItems: "center",
  justifyContent: "center",
  padding: "1rem",
};

const panel: React.CSSProperties = {
  background: "#0d1020",
  border: "1px solid #253052",
  borderRadius: 8,
  padding: "1.25rem",
  maxWidth: 560,
  width: "100%",
};
