// EulaDialog: the blocking Minecraft EULA gate. Servers cannot start until the
// EULA is accepted, and only an admin credential may accept it (agents get
// FORBIDDEN_SCOPE from POST /eula/accept), so agents only see why they cannot.

import { useEffect, useRef, useState } from "react";
import type { Client } from "../api/client";
import type { EulaStatus } from "../api/types";

export const EULA_URL = "https://aka.ms/MinecraftEULA";

export interface EulaDialogProps {
  client: Client;
  /** From the APIConfig binding's Class: only admin may accept. */
  isAdmin: boolean;
  /** Fires once the EULA is accepted so the caller can unlock start/create. */
  onAccepted?: () => void;
}

export function EulaDialog({ client, isAdmin, onAccepted }: EulaDialogProps) {
  const [status, setStatus] = useState<EulaStatus | null>(null);
  const [accepted, setAccepted] = useState(false);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const notified = useRef(false);

  useEffect(() => {
    let cancelled = false;
    setError("");
    client.eula
      .status()
      .then((st) => {
        if (!cancelled) setStatus(st);
      })
      .catch((err: unknown) => {
        // Keep the gate closed on a failed fetch: only a retry may reopen it.
        if (!cancelled) setError(err instanceof Error ? err.message : String(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, attempt]);

  const open = !accepted && !(status?.Accepted ?? false);

  useEffect(() => {
    if (!open && !notified.current) {
      notified.current = true;
      onAccepted?.();
    }
  }, [open, onAccepted]);

  if (!open) return null;

  const accept = async () => {
    setBusy(true);
    setError("");
    try {
      await client.eula.accept();
      setAccepted(true);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div role="dialog" aria-modal="true" aria-labelledby="eula-title" data-testid="eula-dialog" style={backdrop}>
      <div style={panel}>
        <h2 id="eula-title" style={{ marginTop: 0 }}>
          Minecraft EULA not accepted
        </h2>
        <p>Servers cannot start until the Minecraft EULA is accepted.</p>
        <p>
          Read it at{" "}
          <a href={EULA_URL} target="_blank" rel="noreferrer">
            {EULA_URL}
          </a>
          .
        </p>
        <p data-testid="eula-reason">
          Status: {status?.Reason || "EULA_NOT_ACCEPTED"}
          {status?.Acceptance
            ? ` (last accepted ${status.Acceptance.accepted_at} by ${status.Acceptance.accepted_by})`
            : ""}
        </p>
        {isAdmin ? (
          <button onClick={accept} disabled={busy || !status}>
            {busy ? "Accepting..." : "Accept EULA"}
          </button>
        ) : (
          <p role="status" data-testid="eula-agent-note">
            Your agent credential cannot accept the Minecraft EULA (the daemon answers
            FORBIDDEN_SCOPE). Ask an admin to accept it, then start again.
          </p>
        )}
        {error && <p role="alert">{error}</p>}
        {!status && (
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
  maxWidth: 520,
  width: "100%",
};
