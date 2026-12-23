// System: the daemon's runtime environment - daemon identity, the Craftwire
// hub, the JDK registry (install is admin-only), the configured provisioning
// providers, and config.toml settings (admin-only; secrets are write-only and
// never echoed).

import { useEffect, useState } from "react";
import { ApiError, type Client } from "../api/client";
import type {
  HubStatus,
  JavaRuntime,
  Provider,
  Settings,
  SettingsPatch,
  SystemInfo,
} from "../api/types";
import { CredentialsPanel } from "../components/CredentialsPanel";
import { Button } from "../components/ui/Button";
import { ConfirmDialog } from "../components/ui/ConfirmDialog";
import { Field } from "../components/ui/Field";
import { MetricCard } from "../components/ui/MetricCard";
import { Panel } from "../components/ui/Panel";
import { StatusBadge, type BadgeTone } from "../components/ui/StatusBadge";
import { Table, TBody, TD, TH, THead, TR } from "../components/ui/Table";
import { StateView } from "../ui/StateView";
import { classifyError, fromData, loading, type ViewState } from "../ui/state";
import { formatSeconds } from "./Overview";

type Tab = "java" | "downloads" | "settings";

const TABS: { id: Tab; label: string }[] = [
  { id: "java", label: "Java" },
  { id: "downloads", label: "Downloads info" },
  { id: "settings", label: "Settings" },
];

export interface SystemProps {
  client: Client;
  /** APIConfig Class: "admin" or "agent"; gates install, hub and settings writes. */
  credentialClass: string;
  /** Events-stream problem shown above the tabs. */
  stale?: string | null;
  /** Bumped on resync: refetch the open tab and the daemon/hub panels. */
  refreshKey?: number;
}

export function System({ client, credentialClass, stale, refreshKey = 0 }: SystemProps) {
  const [tab, setTab] = useState<Tab>("java");
  const isAdmin = credentialClass === "admin";
  return (
    <section className="page-stack">
      {stale && <p role="alert">{stale}</p>}
      <DaemonPanel client={client} refreshKey={refreshKey} />
      <HubPanel client={client} isAdmin={isAdmin} refreshKey={refreshKey} />
      <CredentialsPanel client={client} isAdmin={isAdmin} refreshKey={refreshKey} />
      <Panel title="Environment">
        <nav className="tab-bar" aria-label="System sections">
          {TABS.map((t) => (
            <button
              key={t.id}
              type="button"
              className={`tab${tab === t.id ? " is-active" : ""}`}
              onClick={() => setTab(t.id)}
              aria-pressed={tab === t.id}
            >
              {t.label}
            </button>
          ))}
        </nav>
        {tab === "java" && <JavaTab client={client} isAdmin={isAdmin} refreshKey={refreshKey} />}
        {tab === "downloads" && <DownloadsTab client={client} refreshKey={refreshKey} />}
        {tab === "settings" && (
          <SettingsTab client={client} isAdmin={isAdmin} refreshKey={refreshKey} />
        )}
      </Panel>
    </section>
  );
}

function DaemonPanel({ client, refreshKey }: { client: Client; refreshKey: number }) {
  const [state, setState] = useState<ViewState<SystemInfo>>(loading());

  useEffect(() => {
    let cancelled = false;
    setState(loading());
    client.systemInfo()
      .then((info) => {
        if (!cancelled) setState({ kind: "ready", data: info });
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, refreshKey]);

  return (
    <Panel title="Daemon">
      <StateView state={state} label="daemon info">
        {(info) => (
          <div className="metric-row">
            <MetricCard label="Version" value={info.version} hint={info.commit || undefined} />
            <MetricCard label="Platform" value={info.platform} />
            <MetricCard label="Go" value={info.go_version} />
            <MetricCard label="Uptime" value={formatSeconds(info.uptime_seconds)} />
            <MetricCard label="Daemon port" value={info.daemon_port} />
            <MetricCard label="Started" value={info.started_at} />
          </div>
        )}
      </StateView>
    </Panel>
  );
}

interface HubRow {
  port: number;
  endpoint: string;
  listening: boolean;
  healthy: boolean;
  compatible: boolean;
  owned: boolean;
  spawned: boolean;
  version: string;
  instances: number;
  detail: string;
}

/** hubRow narrows the hub status object; unknown fields are ignored. */
function hubRow(raw: HubStatus): HubRow {
  const record = raw as unknown as Record<string, unknown>;
  const str = (v: unknown) => (typeof v === "string" ? v : "");
  const num = (v: unknown) => (typeof v === "number" ? v : 0);
  const flag = (v: unknown) => v === true;
  return {
    port: num(record.port),
    endpoint: str(record.endpoint),
    listening: flag(record.listening),
    healthy: flag(record.healthy),
    compatible: flag(record.compatible),
    owned: flag(record.owned),
    spawned: flag(record.spawned),
    version: str(record.version),
    instances: num(record.instances),
    detail: str(record.detail),
  };
}

function hubBadge(row: HubRow): { tone: BadgeTone; label: string } {
  if (!row.listening) return { tone: "neutral", label: "Hub not running" };
  if (!row.compatible) return { tone: "warning", label: "Hub incompatible" };
  if (!row.healthy) return { tone: "warning", label: "Hub unhealthy" };
  if (!row.owned) return { tone: "info", label: "Hub external" };
  return { tone: "success", label: "Hub healthy" };
}

function HubPanel({
  client,
  isAdmin,
  refreshKey,
}: {
  client: Client;
  isAdmin: boolean;
  refreshKey: number;
}) {
  const [state, setState] = useState<ViewState<HubRow>>(loading());
  const [confirming, setConfirming] = useState(false);
  const [ensuring, setEnsuring] = useState(false);
  const [ensureError, setEnsureError] = useState<string | null>(null);

  useEffect(() => {
    let cancelled = false;
    setState(loading());
    client.hub
      .status()
      .then((raw) => {
        if (!cancelled) setState({ kind: "ready", data: hubRow(raw) });
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, refreshKey]);

  const ensure = async () => {
    setConfirming(false);
    setEnsuring(true);
    setEnsureError(null);
    try {
      setState({ kind: "ready", data: hubRow(await client.hub.ensure()) });
    } catch (err: unknown) {
      setEnsureError(
        err instanceof ApiError
          ? `${err.code}: ${err.message}`
          : err instanceof Error
            ? err.message
            : String(err),
      );
    } finally {
      setEnsuring(false);
    }
  };

  const badge = state.kind === "ready" ? hubBadge(state.data) : null;

  return (
    <Panel
      title="Craftwire hub"
      actions={
        <Button
          onClick={() => setConfirming(true)}
          disabled={!isAdmin || ensuring}
          loading={ensuring}
        >
          Ensure hub
        </Button>
      }
    >
      <StateView state={state} label="hub status">
        {(row) => (
          <>
            <div className="metric-row">
              <MetricCard
                label="Status"
                value={
                  <StatusBadge
                    state={row.listening ? "ready" : "stopped"}
                    tone={hubBadge(row).tone}
                    label={hubBadge(row).label}
                  />
                }
              />
              <MetricCard
                label="Endpoint"
                value={row.endpoint || "-"}
                hint={`port ${row.port}`}
              />
              <MetricCard label="Version" value={row.version || "-"} />
              <MetricCard label="Instances" value={row.instances} />
              <MetricCard
                label="Owned"
                value={row.owned ? "yes" : "no"}
                hint={row.spawned ? "spawned by this daemon" : undefined}
              />
            </div>
            {row.detail && <p>{row.detail}</p>}
          </>
        )}
      </StateView>
      {badge && !isAdmin && (
        <p role="status">Only an admin can start the hub; status above is read-only.</p>
      )}
      {ensureError && <p role="alert">{ensureError}</p>}
      <ConfirmDialog
        open={confirming}
        title="Start the Craftwire hub?"
        description="The daemon starts a hub on the configured port when it is free. A hub already listening is reported, never replaced."
        confirmLabel="Start hub"
        onConfirm={() => void ensure()}
        onCancel={() => setConfirming(false)}
      />
    </Panel>
  );
}

function JavaTab({
  client,
  isAdmin,
  refreshKey,
}: {
  client: Client;
  isAdmin: boolean;
  refreshKey: number;
}) {
  const [state, setState] = useState<ViewState<JavaRuntime[]>>(loading());
  const [major, setMajor] = useState("21");
  const [installing, setInstalling] = useState(false);
  const [installError, setInstallError] = useState<string | null>(null);
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    let cancelled = false;
    setState(loading());
    client.java
      .list()
      .then((list) => {
        if (!cancelled) setState(fromData(list.runtimes));
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, refreshKey, attempt]);

  const install = async () => {
    setInstalling(true);
    setInstallError(null);
    try {
      await client.java.install(Number(major));
      setAttempt((n) => n + 1);
    } catch (err) {
      setInstallError(err instanceof Error ? err.message : String(err));
    } finally {
      setInstalling(false);
    }
  };

  return (
    <div>
      <StateView state={state} label="Java runtimes">
        {(runtimes) => (
          <Table>
            <THead>
              <TR>
                <TH>Major</TH>
                <TH>Version</TH>
                <TH>Implementor</TH>
                <TH>Path</TH>
                <TH>Managed</TH>
              </TR>
            </THead>
            <TBody>
              {runtimes.map((rt) => (
                <TR key={rt.Path} data-testid={`java-runtime-${rt.Major}`}>
                  <TD>{rt.Major}</TD>
                  <TD>{rt.Version}</TD>
                  <TD>{rt.Implementor}</TD>
                  <TD>{rt.Path}</TD>
                  <TD>{rt.Managed ? "managed" : "external"}</TD>
                </TR>
              ))}
            </TBody>
          </Table>
        )}
      </StateView>
      <Field
        label="Java major version"
        htmlFor="java-major"
        hint={
          !isAdmin
            ? "Admin credential required to install Java runtimes; the list above is read-only."
            : undefined
        }
      >
        <input
          id="java-major"
          type="number"
          min={8}
          value={major}
          onChange={(e) => setMajor(e.target.value)}
          disabled={!isAdmin}
        />
      </Field>
      <Button
        onClick={() => void install()}
        disabled={!isAdmin || installing}
        loading={installing}
      >
        Install Java
      </Button>
      {installError && <p role="alert">{installError}</p>}
    </div>
  );
}

interface ProviderRow {
  id: string;
  name: string;
}

/** providerRow narrows one provider row; the daemon currently sends ids only. */
function providerRow(raw: Provider): ProviderRow | null {
  const value: unknown = raw;
  if (typeof value === "string") return { id: value, name: value };
  if (!value || typeof value !== "object") return null;
  const row = value as Record<string, unknown>;
  const id = typeof row.id === "string" ? row.id : "";
  if (!id) return null;
  return { id, name: typeof row.name === "string" ? row.name : id };
}

function DownloadsTab({ client, refreshKey }: { client: Client; refreshKey: number }) {
  const [state, setState] = useState<ViewState<ProviderRow[]>>(loading());

  useEffect(() => {
    let cancelled = false;
    setState(loading());
    client.provisioning
      .providers()
      .then((rows) => {
        if (cancelled) return;
        const providers = rows
          .map(providerRow)
          .filter((p): p is ProviderRow => p !== null);
        setState(fromData(providers));
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, refreshKey]);

  return (
    <div>
      <p>
        Read-only: the software providers configured for new instances. Downloads start from the
        create wizard.
      </p>
      <StateView state={state} label="provisioning providers">
        {(rows) => (
          <ul>
            {rows.map((p) => (
              <li key={p.id} data-testid={`provider-${p.id}`}>
                <strong>{p.id}</strong> · {p.name}
              </li>
            ))}
          </ul>
        )}
      </StateView>
    </div>
  );
}

// A field is write-only when its name looks secret or the daemon already
// redacted it; its value is never rendered.
const SECRET_KEY = /secret|token|password|passwd|credential|api[_-]?key|private[_-]?key/i;

function isSecret(key: string, value: unknown): boolean {
  if (SECRET_KEY.test(key)) return true;
  return typeof value === "string" && /^(REDACTED|\*{3,}|•+)$/.test(value);
}

/** fieldText renders a non-secret setting as editable text. */
function fieldText(value: unknown): string {
  if (value === null || value === undefined) return "";
  if (typeof value === "object") return JSON.stringify(value);
  return String(value);
}

/** parseField turns edited text back into the original value's type, so the
 * daemon's typed PATCH decoder accepts it. */
function parseField(original: unknown, raw: string): unknown {
  if (typeof original === "number") return Number(raw);
  if (typeof original === "boolean") return raw === "true";
  if (original !== null && typeof original === "object") {
    try {
      return JSON.parse(raw);
    } catch {
      return raw; // the daemon answers 400 with the field's validation error
    }
  }
  return raw;
}

/** draftOf maps settings to form text; secrets start blank and stay blank. */
function draftOf(data: Settings): Record<string, string> {
  const text: Record<string, string> = {};
  for (const [key, value] of Object.entries(data)) {
    text[key] = isSecret(key, value) ? "" : fieldText(value);
  }
  return text;
}

/**
 * fieldsNamed maps a daemon 400 message to the form fields it names. The
 * daemon reports config fields as toml keys ("daemon_port 70000 out of
 * range"), so compare ignoring case and underscores; an unparsable message
 * matches nothing and stays form-level.
 */
function fieldsNamed(message: string, keys: string[]): string[] {
  const normalized = message.toLowerCase().replace(/_/g, "");
  return keys.filter((key) => normalized.includes(key.toLowerCase().replace(/_/g, "")));
}

function SettingsTab({
  client,
  isAdmin,
  refreshKey,
}: {
  client: Client;
  isAdmin: boolean;
  refreshKey: number;
}) {
  const [state, setState] = useState<ViewState<Settings>>(loading());
  const [draft, setDraft] = useState<Record<string, string>>({});
  const [initial, setInitial] = useState<Record<string, string>>({});
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});
  const [patchError, setPatchError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);

  const apply = (data: Settings) => {
    const text = draftOf(data);
    setState({ kind: "ready", data });
    setInitial(text);
    setDraft(text);
    setFieldErrors({});
    setPatchError(null);
  };

  useEffect(() => {
    let cancelled = false;
    setState(loading());
    client.settings
      .get()
      .then((data) => {
        if (!cancelled) apply(data);
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
    // apply only sets state; the fetch is keyed by the fields below.
  }, [client, refreshKey]);

  const save = async () => {
    if (state.kind !== "ready") return;
    const changes: SettingsPatch = {};
    for (const [key, raw] of Object.entries(draft)) {
      if (raw === initial[key]) continue;
      // An untouched secret stays write-only: never send its placeholder back.
      if (raw === "" && isSecret(key, state.data[key])) continue;
      changes[key] = parseField(state.data[key], raw);
    }
    if (Object.keys(changes).length === 0) return;
    setSaving(true);
    setFieldErrors({});
    setPatchError(null);
    try {
      apply(await client.settings.patch(changes));
    } catch (err) {
      if (err instanceof ApiError && err.status === 400) {
        const named = fieldsNamed(err.message, Object.keys(draft));
        if (named.length > 0) {
          setFieldErrors(Object.fromEntries(named.map((key) => [key, err.message])));
        } else {
          setPatchError(err.message);
        }
      } else {
        const view = classifyError(err);
        const message = "message" in view ? view.message : String(err);
        setPatchError(view.kind === "denied" ? `Access denied: ${message}` : message);
      }
    } finally {
      setSaving(false);
    }
  };

  return (
    <div>
      {!isAdmin && (
        <p role="status">Settings are admin-only; an admin credential can change them.</p>
      )}
      <StateView state={state} label="settings">
        {(data) => {
          const keys = Object.keys(data);
          if (keys.length === 0) return <p role="status">No settings yet.</p>;
          return (
            <form
              onSubmit={(e) => {
                e.preventDefault();
                void save();
              }}
            >
              {keys.map((key) => {
                const value = data[key];
                const secret = isSecret(key, value);
                const id = `setting-${key}`;
                return (
                  <div key={key} data-testid={`setting-field-${key}`} className="field">
                    <label htmlFor={id} className="field-label">
                      {key}
                    </label>
                    <div className="field-control">
                      {typeof value === "boolean" ? (
                        <input
                          id={id}
                          type="checkbox"
                          checked={draft[key] === "true"}
                          onChange={(e) =>
                            setDraft((d) => ({ ...d, [key]: String(e.target.checked) }))
                          }
                          disabled={!isAdmin}
                        />
                      ) : (
                        <input
                          id={id}
                          type={typeof value === "number" ? "number" : "text"}
                          value={draft[key] ?? ""}
                          placeholder={secret ? "•••• (write-only; type to replace)" : undefined}
                          onChange={(e) => setDraft((d) => ({ ...d, [key]: e.target.value }))}
                          disabled={!isAdmin}
                        />
                      )}
                    </div>
                    {secret && <p className="field-hint">write-only; never shown.</p>}
                    {fieldErrors[key] && (
                      <p role="alert" data-testid={`field-error-${key}`} className="field-error">
                        {fieldErrors[key]}
                      </p>
                    )}
                  </div>
                );
              })}
              <Button type="submit" variant="primary" disabled={!isAdmin || saving} loading={saving}>
                Save settings
              </Button>
              {patchError && <p role="alert">{patchError}</p>}
            </form>
          );
        }}
      </StateView>
    </div>
  );
}
