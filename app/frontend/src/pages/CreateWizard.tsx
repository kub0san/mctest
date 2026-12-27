// CreateWizard: the ordered create-instance flow. It fetches providers,
// versions, builds and the Java registry through the typed client, then reviews
// and posts exactly the CreateRequest. Identity fields (Owner, CredentialID,
// SessionID, Migration) are never part of the payload: the wizard builds it
// from an allowlist and the daemon sets them from the authenticated principal.

import { useEffect, useMemo, useRef, useState } from "react";
import { isTerminalOperation, type Client } from "../api/client";
import type {
  Build,
  CreateRequest,
  JavaList,
  JsonObject,
  Operation,
  Provider,
  Version,
} from "../api/types";
import { Steps, WIZARD_STEPS } from "../components/wizard/Steps";
import { Button } from "../components/ui/Button";
import { Field } from "../components/ui/Field";
import { Panel } from "../components/ui/Panel";
import { classifyError } from "../ui/state";

/** WorldChoice is one selectable snapshot or baseline world source. */
export interface WorldChoice {
  id: string;
  name?: string;
}

export interface CreateWizardProps {
  client: Client;
  /** From the APIConfig binding's Class: admins get category and lifetime controls. */
  isAdmin: boolean;
  /** Bytecode floor of attached project jars; the daemon enforces the real one. */
  bytecodeFloor?: number;
  /** Named plugin sets the catalog offers (may be empty). */
  namedSets?: string[];
  /** Snapshot world sources (may be empty). */
  snapshots?: WorldChoice[];
  /** Baseline world sources (may be empty). */
  baselines?: WorldChoice[];
  /** Called with the accepted operation after a successful create. */
  onCreate?: (op: Operation) => void;
}

interface Draft {
  software: string;
  customJarPath: string;
  version: string;
  channel: string;
  build: string;
  heapMB: number;
  autostart: boolean;
  category: string;
  cleanupPolicy: string;
  ttlHours: number;
  pluginSets: string[];
  include: string;
  exclude: string;
  worldKind: string;
  seed: string;
  snapshotId: string;
  baselineId: string;
}

const INITIAL_DRAFT: Draft = {
  software: "",
  customJarPath: "",
  version: "",
  channel: "",
  build: "",
  heapMB: 2048,
  autostart: true,
  category: "temporary",
  cleanupPolicy: "",
  ttlHours: 0,
  pluginSets: [],
  include: "",
  exclude: "",
  worldKind: "fresh",
  seed: "",
  snapshotId: "",
  baselineId: "",
};

// The daemon currently accepts only a fresh world (instance/create.go); the
// other kinds stay out of the picker until the create API supports them.
const ACCEPTED_WORLD_KINDS = ["fresh"] as const;
const CLEANUP_POLICIES = ["", "immediate", "timeout", "preserve-on-failure", "preserve-manual"];

function field(o: JsonObject, names: string[]): string {
  for (const n of names) {
    const v = o[n];
    if (typeof v === "string" && v) return v;
  }
  return "";
}

function providerID(p: Provider | string): string {
  if (typeof p === "string") return p;
  return field(p, ["id", "ID", "name", "Name"]);
}

function providerName(p: Provider | string): string {
  if (typeof p === "string") return p;
  return field(p, ["name", "Name"]) || providerID(p);
}

function versionID(v: Version | string): string {
  if (typeof v === "string") return v;
  return field(v, ["version", "Version", "id", "ID", "name", "Name"]);
}

// The daemon's version metadata carries the server's Java minimum as
// {java: {minimum: N}} (§9.3). String entries (the API's plain version list)
// carry no metadata, so the minimum is unknown.
function javaMinimum(v: (Version | string) | undefined): number | null {
  if (!v || typeof v === "string") return null;
  const j = v["java"];
  if (typeof j !== "object" || j === null) return null;
  const min = (j as JsonObject)["minimum"];
  return typeof min === "number" ? min : null;
}

function splitList(s: string): string[] {
  return s
    .split(",")
    .map((v) => v.trim())
    .filter(Boolean);
}

function errorMessage(err: unknown): string {
  const state = classifyError(err);
  return "message" in state ? state.message : "request failed";
}

/**
 * buildCreateRequest is the allowlist: only the fields the wizard collects are
 * copied, so owner/migration/credential/session fields can never leak in.
 */
export function buildCreateRequest(d: Draft, isAdmin: boolean): CreateRequest {
  const req: CreateRequest = {};
  const custom = d.software.toLowerCase() === "custom";
  if (d.software) req.Software = d.software;
  if (custom && d.customJarPath.trim()) req.CustomJarPath = d.customJarPath.trim();
  if (d.version) req.Version = d.version;
  if (d.build) req.Build = d.build;
  if (d.channel) req.Channel = d.channel;
  req.HeapMB = d.heapMB;
  req.Autostart = d.autostart;
  req.Category = isAdmin ? d.category : "temporary";
  if (isAdmin && d.cleanupPolicy) req.CleanupPolicy = d.cleanupPolicy;
  if (isAdmin && d.ttlHours > 0) req.TTLHours = d.ttlHours;
  if (d.pluginSets.length > 0) req.PluginSets = d.pluginSets;
  const include = splitList(d.include);
  if (include.length > 0) req.ExplicitPlugins = include;
  const exclude = splitList(d.exclude);
  if (exclude.length > 0) req.ExcludePlugins = exclude;
  if (d.worldKind === "seed" && d.seed.trim()) {
    req.WorldSource = { Kind: "seed", Path: d.seed.trim() };
  } else if (d.worldKind === "snapshot" && d.snapshotId) {
    req.WorldSource = { Kind: "snapshot", Path: d.snapshotId };
  } else if (d.worldKind === "baseline" && d.baselineId) {
    req.WorldSource = { Kind: "baseline", Path: d.baselineId };
  }
  return req;
}

export function CreateWizard({
  client,
  isAdmin,
  bytecodeFloor,
  namedSets = [],
  onCreate,
}: CreateWizardProps) {
  const [step, setStep] = useState(0);
  const [draft, setDraft] = useState<Draft>(INITIAL_DRAFT);

  const [providers, setProviders] = useState<Provider[]>([]);
  const [java, setJava] = useState<JavaList | null>(null);
  const [versions, setVersions] = useState<Version[]>([]);
  const [builds, setBuilds] = useState<Build[]>([]);
  const [loadingProviders, setLoadingProviders] = useState(true);
  const [loadingVersions, setLoadingVersions] = useState(false);
  const [loadingBuilds, setLoadingBuilds] = useState(false);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [createError, setCreateError] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  // The accepted create operation is kept until the user deliberately resets,
  // so a second click can never create a duplicate instance.
  const [operation, setOperation] = useState<Operation | null>(null);
  const [pollError, setPollError] = useState<string | null>(null);
  const pollAbort = useRef<AbortController | null>(null);
  const submitting = useRef(false);

  useEffect(() => () => pollAbort.current?.abort(), []);

  useEffect(() => {
    let cancelled = false;
    setLoadingProviders(true);
    Promise.all([client.provisioning.providers(), client.java.list()])
      .then(([ps, js]) => {
        if (cancelled) return;
        setProviders(ps);
        setJava(js);
        setLoadError(null);
      })
      .catch((err: unknown) => {
        if (!cancelled) setLoadError(errorMessage(err));
      })
      .finally(() => {
        if (!cancelled) setLoadingProviders(false);
      });
    return () => {
      cancelled = true;
    };
  }, [client]);

  useEffect(() => {
    if (!draft.software || draft.software.toLowerCase() === "custom") {
      setVersions([]);
      return;
    }
    let cancelled = false;
    setVersions([]);
    setLoadingVersions(true);
    client.provisioning
      .versions(draft.software)
      .then((vs) => {
        if (!cancelled) setVersions(vs);
      })
      .catch((err: unknown) => {
        if (!cancelled) setLoadError(errorMessage(err));
      })
      .finally(() => {
        if (!cancelled) setLoadingVersions(false);
      });
    return () => {
      cancelled = true;
    };
  }, [client, draft.software]);

  useEffect(() => {
    if (!draft.version) {
      setBuilds([]);
      return;
    }
    let cancelled = false;
    setBuilds([]);
    setLoadingBuilds(true);
    client.provisioning
      .builds(draft.software, draft.version)
      .then((bs) => {
        if (!cancelled) setBuilds(bs);
      })
      .catch((err: unknown) => {
        if (!cancelled) setLoadError(errorMessage(err));
      })
      .finally(() => {
        if (!cancelled) setLoadingBuilds(false);
      });
    return () => {
      cancelled = true;
    };
  }, [client, draft.software, draft.version]);

  const custom = draft.software.toLowerCase() === "custom";
  const channels = useMemo(() => [...new Set(builds.map((b) => b.channel))], [builds]);
  const selectedVersion = versions.find((v) => versionID(v) === draft.version);
  const serverMinimum = javaMinimum(selectedVersion);
  const selectedBuild = builds.find((b) => String(b.id) === draft.build);
  const payload = useMemo(() => buildCreateRequest(draft, isAdmin), [draft, isAdmin]);

  const set = <K extends keyof Draft>(key: K, value: Draft[K]) =>
    setDraft((d) => ({ ...d, [key]: value }));

  function chooseSoftware(id: string) {
    setDraft((d) => ({ ...d, software: id, version: "", channel: "", build: "" }));
  }

  function chooseVersion(v: string) {
    setDraft((d) => ({ ...d, version: v, channel: "", build: "" }));
  }

  function chooseChannel(channel: string) {
    // The build comes from the selected channel's list entry; /builds/latest
    // is never consulted.
    const build = builds.find((b) => b.channel === channel);
    setDraft((d) => ({ ...d, channel, build: build ? String(build.id) : "" }));
  }

  function chooseBuild(id: string) {
    // Picking an exact build also moves the channel to that build's channel so
    // the warning and the channel label never disagree.
    const build = builds.find((b) => String(b.id) === id);
    setDraft((d) => ({ ...d, build: id, channel: build ? build.channel : d.channel }));
  }

  function toggleSet(name: string, on: boolean) {
    setDraft((d) => ({
      ...d,
      pluginSets: on ? [...d.pluginSets, name] : d.pluginSets.filter((s) => s !== name),
    }));
  }

  // A non-fresh world source without its value would silently create a fresh
  // world, so the step is gated until the seed text or the id exists.
  const worldSourceReady =
    draft.worldKind === "fresh" ||
    (draft.worldKind === "seed" && draft.seed.trim() !== "") ||
    (draft.worldKind === "snapshot" && draft.snapshotId !== "") ||
    (draft.worldKind === "baseline" && draft.baselineId !== "");

  const canAdvance =
    step === 0
      ? draft.software !== "" && (!custom || draft.customJarPath.trim() !== "")
      : step === 1
        ? custom || draft.version !== ""
        : step === 2
          ? custom || draft.channel !== ""
          : WIZARD_STEPS[step] === "World source"
            ? worldSourceReady
            : true;

  async function trackOperation(id: string) {
    const controller = new AbortController();
    pollAbort.current?.abort();
    pollAbort.current = controller;
    setPollError(null);
    try {
      const final = await client.operations.poll(id, {
        signal: controller.signal,
        onProgress: (op) => setOperation(op),
      });
      setOperation(final);
    } catch (err) {
      if (!controller.signal.aborted) setPollError(errorMessage(err));
    } finally {
      if (pollAbort.current === controller) pollAbort.current = null;
    }
  }

  async function submit() {
    if (submitting.current || operation) return;
    submitting.current = true;
    setCreating(true);
    setCreateError(null);
    setPollError(null);
    try {
      const op = await client.instances.create(payload);
      setOperation(op);
      onCreate?.(op);
      await trackOperation(op.ID);
    } catch (err) {
      setCreateError(errorMessage(err));
    } finally {
      submitting.current = false;
      setCreating(false);
    }
  }

  const label = WIZARD_STEPS[step];

  function renderStep() {
    switch (label) {
      case "Software":
        return (
          <div>
            {loadingProviders && <p role="status">Loading provisioning providers…</p>}
            <label>
              Software{" "}
              <select
                value={draft.software}
                disabled={loadingProviders}
                onChange={(e) => chooseSoftware(e.target.value)}
              >
                <option value="">(choose software)</option>
                {providers.map((p) => (
                  <option key={providerID(p)} value={providerID(p)}>
                    {providerName(p)}
                  </option>
                ))}
              </select>
            </label>
            {custom && (
              <label>
                Custom jar path{" "}
                <input
                  value={draft.customJarPath}
                  onChange={(e) => set("customJarPath", e.target.value)}
                  placeholder="cache or approved-root jar"
                />
              </label>
            )}
          </div>
        );

      case "Version":
        if (custom) {
          return <p>A custom jar carries its own version; the daemon reads it at create.</p>;
        }
        return (
          <div>
            {loadingVersions && <p role="status">Loading versions…</p>}
            <label>
              Minecraft version{" "}
              <select value={draft.version} onChange={(e) => chooseVersion(e.target.value)}>
                <option value="">(choose a version)</option>
                {versions.map((v) => (
                  <option key={versionID(v)} value={versionID(v)}>
                    {versionID(v)}
                  </option>
                ))}
              </select>
            </label>
          </div>
        );

      case "Channel":
        if (custom) return <p>Build channels do not apply to custom jars.</p>;
        return (
          <div>
            {loadingBuilds && <p role="status">Loading builds…</p>}
            {!loadingBuilds && builds.length === 0 && <p>No builds were returned for this version.</p>}
            <label>
              Build channel{" "}
              <select value={draft.channel} onChange={(e) => chooseChannel(e.target.value)}>
                <option value="">(choose a channel)</option>
                {channels.map((c) => (
                  <option key={c} value={c}>
                    {c}
                  </option>
                ))}
              </select>
            </label>
            <label>
              Build{" "}
              <select
                data-testid="build-select"
                value={draft.build}
                disabled={draft.channel === ""}
                onChange={(e) => chooseBuild(e.target.value)}
              >
                {draft.build === "" && <option value="">(latest in channel)</option>}
                {builds.map((b) => (
                  <option key={b.id} value={String(b.id)}>
                    #{b.id} · {b.channel}
                    {b.sha256 ? ` · ${b.sha256.slice(0, 12)}` : ""}
                  </option>
                ))}
              </select>
            </label>
            {selectedBuild && (
              <p data-testid="selected-build">
                Selected build #{selectedBuild.id} ({selectedBuild.channel}
                {selectedBuild.sha256 ? `, sha256 ${selectedBuild.sha256.slice(0, 12)}` : ""}).
              </p>
            )}
          </div>
        );

      case "Java":
        return (
          <div>
            <p data-testid="java-server-minimum">
              {serverMinimum !== null
                ? `Server requires Java ${serverMinimum}.`
                : "The server metadata names no Java minimum."}
            </p>
            {bytecodeFloor !== undefined ? (
              <p data-testid="java-bytecode-floor">Java {bytecodeFloor} required by attached jars</p>
            ) : (
              <p data-testid="java-floor-unknown">
                No attached-jar bytecode floor is known; the daemon verifies it at create.
              </p>
            )}
            {java && java.runtimes.length > 0 && (
              <p>Detected runtimes: {java.runtimes.map((r) => `Java ${r.Major}`).join(", ")}.</p>
            )}
          </div>
        );

      case "Memory":
        return (
          <div>
            <label>
              Heap (MB){" "}
              <input
                type="number"
                min={512}
                value={draft.heapMB}
                onChange={(e) => set("heapMB", Number(e.target.value) || 0)}
              />
            </label>
            <label>
              <input
                type="checkbox"
                checked={draft.autostart}
                onChange={(e) => set("autostart", e.target.checked)}
              />{" "}
              Autostart after create
            </label>
          </div>
        );

      case "Port":
        return (
          <p data-testid="port-pool">
            Ports are allocated automatically from the pool: game 25566+slot, DeveloperMCP
            25374+slot, Paper WS 25575+slot. The wizard does not choose them.
          </p>
        );

      case "Plugin sets":
        return (
          <div>
            <fieldset>
              <legend>Named plugin sets</legend>
              {namedSets.length === 0 ? (
                <p>No named sets are available.</p>
              ) : (
                namedSets.map((name) => (
                  <label key={name} style={{ display: "block" }}>
                    <input
                      type="checkbox"
                      checked={draft.pluginSets.includes(name)}
                      onChange={(e) => toggleSet(name, e.target.checked)}
                    />{" "}
                    {name}
                  </label>
                ))
              )}
            </fieldset>
            <label>
              Include plugins{" "}
              <input
                value={draft.include}
                onChange={(e) => set("include", e.target.value)}
                placeholder="comma separated"
              />
            </label>
            <label>
              Exclude plugins{" "}
              <input
                value={draft.exclude}
                onChange={(e) => set("exclude", e.target.value)}
                placeholder="comma separated"
              />
            </label>
          </div>
        );

      case "World source":
        return (
          <div>
            <Field label="World source" htmlFor="world-source">
              <select
                id="world-source"
                value={draft.worldKind}
                onChange={(e) => set("worldKind", e.target.value)}
              >
                {ACCEPTED_WORLD_KINDS.map((k) => (
                  <option key={k} value={k}>
                    {k}
                  </option>
                ))}
              </select>
            </Field>
            <p role="status" data-testid="world-source-note">
              The daemon accepts only a fresh world today. Seed, snapshot and baseline sources
              are not offered until the create API supports them.
            </p>
          </div>
        );

      case "Lifetime":
        if (!isAdmin) {
          return (
            <p>Agent-created instances are temporary; the daemon applies their cleanup policy.</p>
          );
        }
        return (
          <div>
            <label>
              Category{" "}
              <select value={draft.category} onChange={(e) => set("category", e.target.value)}>
                <option value="temporary">temporary</option>
                <option value="persistent">persistent</option>
              </select>
            </label>
            <label>
              Cleanup policy{" "}
              <select
                value={draft.cleanupPolicy}
                onChange={(e) => set("cleanupPolicy", e.target.value)}
              >
                {CLEANUP_POLICIES.map((p) => (
                  <option key={p} value={p}>
                    {p || "daemon default"}
                  </option>
                ))}
              </select>
            </label>
            <label>
              TTL (hours){" "}
              <input
                type="number"
                min={0}
                value={draft.ttlHours}
                onChange={(e) => set("ttlHours", Number(e.target.value) || 0)}
              />
            </label>
          </div>
        );

      case "Review":
        return (
          <div>
            <p>POST /instances will receive:</p>
            <pre data-testid="review-json">{JSON.stringify(payload, null, 2)}</pre>
            {createError && <p role="alert">{createError}</p>}
            {operation && (
              <div data-testid="create-operation">
                <p>
                  Operation {operation.ID}: {operation.State} ({operation.Progress}%)
                </p>
                {operation.Error && (
                  <p role="alert">
                    {operation.Error.Code}: {operation.Error.Message}
                  </p>
                )}
              </div>
            )}
            {pollError && <p role="alert">{pollError}</p>}
            <Button
              variant="primary"
              onClick={() => void submit()}
              loading={creating}
              disabled={operation !== null}
            >
              Create instance
            </Button>
            {operation && !isTerminalOperation(operation) && pollError && (
              <Button variant="ghost" onClick={() => void trackOperation(operation.ID)}>
                Retry status
              </Button>
            )}
            {operation && isTerminalOperation(operation) && (
              <Button
                variant="ghost"
                onClick={() => {
                  setOperation(null);
                  setPollError(null);
                  setCreateError(null);
                }}
              >
                Start over
              </Button>
            )}
          </div>
        );
    }
  }

  return (
    <Panel title="Create instance">
      <Steps steps={WIZARD_STEPS} current={step} />
      {loadError && <p role="alert">{loadError}</p>}
      {selectedBuild && selectedBuild.channel.toUpperCase() !== "STABLE" && (
        <p role="alert" data-testid="alpha-warning">
          {selectedBuild.channel} channel: this build is not STABLE and may be unstable.
        </p>
      )}
      <h3>{label}</h3>
      {renderStep()}
      <div className="row-actions" style={{ marginTop: "0.75rem" }}>
        {step > 0 && (
          <Button variant="ghost" onClick={() => setStep((s) => s - 1)} disabled={creating}>
            Back
          </Button>
        )}
        {step < WIZARD_STEPS.length - 1 && (
          <Button variant="primary" onClick={() => setStep((s) => s + 1)} disabled={!canAdvance}>
            Next
          </Button>
        )}
      </div>
    </Panel>
  );
}
