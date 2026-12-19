// CreateWizard: the ordered create-instance flow. It fetches providers,
// versions, builds and the Java registry through the typed client, then reviews
// and posts exactly the CreateRequest. Identity fields (Owner, CredentialID,
// SessionID, Migration) are never part of the payload: the wizard builds it
// from an allowlist and the daemon sets them from the authenticated principal.

import { useEffect, useMemo, useState } from "react";
import type { Client } from "../api/client";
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

const WORLD_KINDS = ["fresh", "seed", "snapshot", "baseline"] as const;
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
  snapshots = [],
  baselines = [],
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

  async function submit() {
    setCreating(true);
    setCreateError(null);
    try {
      const op = await client.instances.create(payload);
      onCreate?.(op);
    } catch (err) {
      setCreateError(errorMessage(err));
    } finally {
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
            {selectedBuild && <p>Selected build {selectedBuild.Name || selectedBuild.id}.</p>}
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
            <label>
              World source{" "}
              <select value={draft.worldKind} onChange={(e) => set("worldKind", e.target.value)}>
                {WORLD_KINDS.map((k) => (
                  <option key={k} value={k}>
                    {k}
                  </option>
                ))}
              </select>
            </label>
            {draft.worldKind === "seed" && (
              <label>
                Seed <input value={draft.seed} onChange={(e) => set("seed", e.target.value)} />
              </label>
            )}
            {draft.worldKind === "snapshot" && (
              <label>
                Snapshot{" "}
                <select value={draft.snapshotId} onChange={(e) => set("snapshotId", e.target.value)}>
                  <option value="">(choose a snapshot)</option>
                  {snapshots.map((s) => (
                    <option key={s.id} value={s.id}>
                      {s.name ?? s.id}
                    </option>
                  ))}
                </select>
              </label>
            )}
            {draft.worldKind === "baseline" && (
              <label>
                Baseline{" "}
                <select value={draft.baselineId} onChange={(e) => set("baselineId", e.target.value)}>
                  <option value="">(choose a baseline)</option>
                  {baselines.map((b) => (
                    <option key={b.id} value={b.id}>
                      {b.name ?? b.id}
                    </option>
                  ))}
                </select>
              </label>
            )}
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
            <button onClick={() => void submit()} disabled={creating}>
              {creating ? "Creating…" : "Create instance"}
            </button>
          </div>
        );
    }
  }

  return (
    <section>
      <h2>Create instance</h2>
      <Steps steps={WIZARD_STEPS} current={step} />
      {loadError && <p role="alert">{loadError}</p>}
      {selectedBuild && selectedBuild.channel.toUpperCase() !== "STABLE" && (
        <p role="alert" data-testid="alpha-warning">
          {selectedBuild.channel} channel: this build is not STABLE and may be unstable.
        </p>
      )}
      <h3>{label}</h3>
      {renderStep()}
      <div style={{ display: "flex", gap: "0.5rem", marginTop: "0.75rem" }}>
        {step > 0 && (
          <button onClick={() => setStep((s) => s - 1)} disabled={creating}>
            Back
          </button>
        )}
        {step < WIZARD_STEPS.length - 1 && (
          <button onClick={() => setStep((s) => s + 1)} disabled={!canAdvance}>
            Next
          </button>
        )}
      </div>
    </section>
  );
}
