// CredentialsPanel: admin-only credential management. Minted tokens live only
// in this component's state, are shown once in a dialog, and are never stored,
// logged or put in a URL.

import { useEffect, useState } from "react";
import { ApiError, type Client } from "../api/client";
import type { Credential, CredentialMinted } from "../api/types";
import { StateView } from "../ui/StateView";
import { classifyError, fromData, loading, type ViewState } from "../ui/state";
import { Button } from "./ui/Button";
import { ConfirmDialog } from "./ui/ConfirmDialog";
import { Field } from "./ui/Field";
import { Panel } from "./ui/Panel";
import { Table, TBody, TD, TH, THead, TR } from "./ui/Table";

export interface CredentialsPanelProps {
  client: Client;
  /** APIConfig Class: only admin may list or mutate credentials. */
  isAdmin: boolean;
  /** Bumped on resync: refetch the list. */
  refreshKey?: number;
}

type PendingAction = { kind: "revoke" | "rotate"; credential: Credential };

interface Minted {
  title: string;
  data: CredentialMinted;
}

function errorText(err: unknown): string {
  if (err instanceof ApiError) return `${err.code}: ${err.message}`;
  if (err instanceof Error) return err.message;
  return String(err);
}

export function CredentialsPanel({ client, isAdmin, refreshKey = 0 }: CredentialsPanelProps) {
  const [state, setState] = useState<ViewState<Credential[]>>(loading());
  const [attempt, setAttempt] = useState(0);
  const [name, setName] = useState("");
  const [creating, setCreating] = useState(false);
  const [pending, setPending] = useState<PendingAction | null>(null);
  const [busy, setBusy] = useState(false);
  const [actionError, setActionError] = useState<string | null>(null);
  const [minted, setMinted] = useState<Minted | null>(null);
  const [copied, setCopied] = useState(false);

  useEffect(() => {
    if (!isAdmin) return;
    let cancelled = false;
    setState(loading());
    client.auth
      .credentials()
      .then((page) => {
        if (!cancelled) setState(fromData(page.credentials));
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, isAdmin, refreshKey, attempt]);

  const refresh = () => setAttempt((n) => n + 1);

  const showMinted = (title: string, data: CredentialMinted) => {
    setCopied(false);
    setMinted({ title, data });
  };

  const create = async () => {
    const agentName = name.trim();
    if (!agentName) return;
    setCreating(true);
    setActionError(null);
    try {
      const data = await client.auth.createAgent({ name: agentName, allow_build: false });
      showMinted("Agent credential created", data);
      setName("");
      refresh();
    } catch (err) {
      setActionError(errorText(err));
    } finally {
      setCreating(false);
    }
  };

  const runPending = async () => {
    if (!pending) return;
    const { kind, credential } = pending;
    setBusy(true);
    setActionError(null);
    try {
      if (kind === "revoke") {
        await client.auth.revoke(credential.ID);
      } else {
        showMinted("Credential rotated", await client.auth.rotate(credential.ID));
      }
      refresh();
    } catch (err) {
      setActionError(errorText(err));
    } finally {
      setBusy(false);
      setPending(null);
    }
  };

  const copy = async () => {
    if (!minted) return;
    try {
      await navigator.clipboard.writeText(minted.data.Token);
      setCopied(true);
    } catch {
      // Keep the token on screen so it can still be selected by hand.
      setActionError("Could not copy; select the token and copy it manually.");
    }
  };

  return (
    <Panel title="Credentials">
      {!isAdmin ? (
        <p role="status">Only an admin can manage credentials.</p>
      ) : (
        <>
          <StateView state={state} label="credentials">
            {(credentials) => (
              <Table>
                <THead>
                  <TR>
                    <TH>Name</TH>
                    <TH>Class</TH>
                    <TH>Allow build</TH>
                    <TH>Expires</TH>
                    <TH>Actions</TH>
                  </TR>
                </THead>
                <TBody>
                  {credentials.map((c) => (
                    <TR key={c.ID} data-testid={`credential-${c.ID}`}>
                      <TD>{c.Name}</TD>
                      <TD>{c.Class}</TD>
                      <TD>{c.AllowBuild ? "yes" : "no"}</TD>
                      <TD>{c.ExpiresAt ?? "never"}</TD>
                      <TD>
                        <Button
                          size="sm"
                          aria-label={`Rotate ${c.Name}`}
                          disabled={busy}
                          onClick={() => setPending({ kind: "rotate", credential: c })}
                        >
                          Rotate
                        </Button>{" "}
                        <Button
                          size="sm"
                          variant="danger"
                          aria-label={`Revoke ${c.Name}`}
                          disabled={busy}
                          onClick={() => setPending({ kind: "revoke", credential: c })}
                        >
                          Revoke
                        </Button>
                      </TD>
                    </TR>
                  ))}
                </TBody>
              </Table>
            )}
          </StateView>

          <Field label="Agent name" htmlFor="agent-name">
            <input
              id="agent-name"
              type="text"
              value={name}
              onChange={(e) => setName(e.target.value)}
            />
          </Field>
          <Button
            variant="primary"
            disabled={!name.trim() || creating}
            loading={creating}
            onClick={() => void create()}
          >
            Create agent credential
          </Button>

          {actionError && <p role="alert">{actionError}</p>}

          <ConfirmDialog
            open={pending !== null}
            danger
            title={pending?.kind === "revoke" ? "Revoke credential?" : "Rotate credential?"}
            description={
              pending
                ? pending.kind === "revoke"
                  ? `"${pending.credential.Name}" stops working immediately. This cannot be undone.`
                  : `"${pending.credential.Name}" gets a new token; the old one stops working. The new token is shown once.`
                : undefined
            }
            confirmLabel={pending?.kind === "revoke" ? "Revoke" : "Rotate"}
            onConfirm={() => void runPending()}
            onCancel={() => setPending(null)}
          />

          {minted && (
            <div
              className="dialog-backdrop"
              onClick={(event) => {
                if (event.target === event.currentTarget) setMinted(null);
              }}
            >
              <div
                className="dialog"
                role="dialog"
                aria-modal="true"
                aria-labelledby="minted-title"
                data-testid="minted-dialog"
              >
                <h2 id="minted-title" className="dialog-title">
                  {minted.title}
                </h2>
                <div className="dialog-description">
                  <p role="alert">
                    Copy this token now. It is shown once and cannot be recovered.
                  </p>
                  <code data-testid="minted-token">{minted.data.Token}</code>
                </div>
                <div className="dialog-actions">
                  <Button variant="secondary" onClick={() => void copy()}>
                    {copied ? "Copied" : "Copy token"}
                  </Button>
                  <Button variant="primary" autoFocus onClick={() => setMinted(null)}>
                    Done
                  </Button>
                </div>
              </div>
            </div>
          )}
        </>
      )}
    </Panel>
  );
}
